package web

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"qswitch/internal/app"
)

func gzipped(r *http.Request) *http.Request {
	r.Header.Set("Accept-Encoding", "gzip, deflate, br")
	return r
}

func unpacked(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	if w.Header().Get("Content-Encoding") != "gzip" || w.Header().Get("Content-Length") != "" || !strings.Contains(w.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("not packed: %v", w.Header())
	}
	z, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestOpeningThePageAgainTakesOneAnswer(t *testing.T) {
	a, s, report := reportReceiver(t)
	report.Overview.Tools[0].Accounts[0].DisplayName = "</script><script>bad()"
	if err := a.AcceptReport(remoteEnvironmentID, report); err != nil {
		t.Fatal(err)
	}
	ask := func(target string) *http.Request {
		r := gzipped(proxied(http.MethodGet, target))
		r.Header.Set("X-Qswitch-Portal", "1")
		r.Header.Set("Authorization", "Bearer "+a.WebToken())
		return r
	}
	w := do(s.Handler(), ask("/"))
	page := unpacked(t, w)
	if w.Header().Get("Cache-Control") != "no-store" || strings.Contains(page, "<script>bad") {
		t.Fatalf("page: %v", w.Header())
	}
	// The state it starts with is what the page would otherwise ask for.
	first := regexp.MustCompile(`(?s)<script type="application/json" id="firstCatalog">(.*?)</script>`).FindStringSubmatch(page)
	if first == nil {
		t.Fatal("the page does not carry its first catalog")
	}
	var carried, asked struct {
		ControlPlane bool  `json:"control_plane"`
		ServerTime   int64 `json:"server_time"`
		Environments []struct {
			Snapshot app.ReportSnapshot `json:"snapshot"`
		} `json:"environments"`
	}
	if err := json.Unmarshal([]byte(first[1]), &carried); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(unpackedOrPlain(t, do(s.Handler(), ask("/api/environments")))), &asked); err != nil {
		t.Fatal(err)
	}
	if !carried.ControlPlane || carried.ServerTime != asked.ServerTime || len(carried.Environments) != 2 || carried.Environments[1].Snapshot.Overview.Tools[0].Accounts[0].DisplayName != report.Overview.Tools[0].Accounts[0].DisplayName {
		t.Fatalf("carried %+v", carried)
	}
	// The rest is kept by the browser until its content changes.
	links := regexp.MustCompile(`(?:src|href)="/qswitch(/(?:app\.js|deck/theme\.css)\?v=[0-9a-f]+)"`).FindAllStringSubmatch(page, -1)
	if len(links) != 2 {
		t.Fatalf("links: %v", links)
	}
	for _, link := range links {
		file := do(s.Handler(), ask(link[1]))
		if file.Code != 200 || !strings.Contains(file.Header().Get("Cache-Control"), "immutable") || len(unpacked(t, file)) < compressFrom {
			t.Fatalf("%s: %d %v", link[1], file.Code, file.Header())
		}
		stable, _, _ := strings.Cut(link[1], "?")
		if old := do(s.Handler(), ask(stable+"?v=0000")); old.Code != 200 || strings.Contains(old.Header().Get("Cache-Control"), "immutable") {
			t.Fatalf("an address of another version is kept: %v", old.Header())
		}
		again := ask(stable)
		again.Header.Set("If-None-Match", file.Header().Get("ETag"))
		if same := do(s.Handler(), again); same.Code != http.StatusNotModified || same.Body.Len() != 0 {
			t.Fatalf("%s sent again: %d", stable, same.Code)
		}
	}
}

func unpackedOrPlain(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	if w.Header().Get("Content-Encoding") == "" {
		return w.Body.String()
	}
	return unpacked(t, w)
}

func TestTheScriptNeedsTheSameLoginAsThePage(t *testing.T) {
	s, _, _ := passwordServer(t, "127.0.0.1:7432", "")
	if w := do(s.Handler(), proxied(http.MethodGet, scriptPath)); w.Code == http.StatusOK {
		t.Fatal("the script is served without a login")
	}
}

func TestOnlyLongTextIsPackedAndOnlyWhenAsked(t *testing.T) {
	long := strings.Repeat("state ", 1000)
	answer := func(kind string, status int, body string) http.Handler {
		return compressed(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", kind)
			w.WriteHeader(status)
			if body != "" {
				_, _ = io.WriteString(w, body)
			}
		}))
	}
	const text = "application/json; charset=utf-8"
	if got := unpacked(t, do(answer(text, 200, long), gzipped(local(http.MethodGet, "/")))); got != long {
		t.Fatal("content changed on the way")
	}
	for name, w := range map[string]*httptest.ResponseRecorder{
		"short":      do(answer(text, 200, "{}"), gzipped(local(http.MethodGet, "/"))),
		"image":      do(answer("image/png", 200, long), gzipped(local(http.MethodGet, "/"))),
		"error":      do(answer(text, 409, long), gzipped(local(http.MethodGet, "/"))),
		"no content": do(answer(text, 204, ""), gzipped(local(http.MethodGet, "/"))),
		"not asked":  do(answer(text, 200, long), local(http.MethodGet, "/")),
	} {
		if w.Header().Get("Content-Encoding") != "" {
			t.Fatalf("%s was packed", name)
		}
	}
	if w := do(answer(text, 409, long), gzipped(local(http.MethodGet, "/"))); w.Code != 409 || w.Body.String() != long {
		t.Fatalf("status lost: %d", w.Code)
	}
	for accept, want := range map[string]bool{"gzip": true, "br, GZIP;q=0.5": true, "gzip;q=0": false, "gzip; q=0.0": false, "br": false, "": false} {
		r := local(http.MethodGet, "/")
		r.Header.Set("Accept-Encoding", accept)
		if acceptsGzip(r) != want {
			t.Fatalf("%q: want %v", accept, want)
		}
	}
}
