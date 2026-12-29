package web

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"qswitch/internal/adapter"
	"qswitch/internal/app"
	"qswitch/internal/config"
	"qswitch/internal/deckkit"
)

// fakeHub answers what the kit asks of Deck, with a real signing key.
type fakeHub struct {
	*httptest.Server
	key       ed25519.PrivateKey
	challenge string
	delay     atomic.Int64 // of every answer
	asked     atomic.Int32 // how often a session was checked
	revoked   atomic.Bool
}

func newFakeHub(t *testing.T) *fakeHub {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHub{key: key}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/apps/key", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"key": []byte(key.Public().(ed25519.PublicKey))})
	})
	mux.HandleFunc("POST /api/apps/exchange", func(w http.ResponseWriter, r *http.Request) {
		var req struct{ App, Code, Secret string }
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.App != deckID || req.Code != "synthetic-code" || deckkit.Challenge(req.Secret) != h.challenge {
			writeErr(w, 403, "refused")
			return
		}
		writeJSON(w, 200, map[string]string{"token": h.session()})
	})
	mux.HandleFunc("GET /api/apps/session", func(w http.ResponseWriter, r *http.Request) {
		h.asked.Add(1)
		if h.revoked.Load() {
			writeErr(w, 401, "signed out")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Duration(h.delay.Load()))
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *fakeHub) session() string {
	return deckkit.Sign(h.key, "s", deckID, deckkit.Session{ID: "synthetic-session", Browser: "Test", Verified: time.Now(), Expires: time.Now().Add(time.Hour)})
}

func (h *fakeHub) cookie() *http.Cookie {
	return &http.Cookie{Name: "deck_qswitch", Value: h.session()}
}

// deckPortal is the control plane with a page login, Deck and one more node.
func deckPortal(t *testing.T) (*app.App, *Server, *fakeHub) {
	t.Helper()
	hub := newFakeHub(t)
	a, _, _ := reportReceiver(t)
	a.Cfg.Deck = config.Deck{Hub: hub.URL, URL: deckOrigin + "/qswitch/"}
	if err := SetPassword(a.DataDir, testUser, testPass); err != nil {
		t.Fatal(err)
	}
	return a, New(a, "127.0.0.1:7432"), hub
}

func with(r *http.Request, cookies ...*http.Cookie) *http.Request {
	for _, c := range cookies {
		r.AddCookie(c)
	}
	return r
}

func TestWithoutDeckOnlyTheSharedColoursAreNew(t *testing.T) {
	s, _, _ := passwordServer(t, "127.0.0.1:7432", "")
	h := s.Handler()
	if w := do(h, proxied(http.MethodGet, "/")); w.Header().Get("Location") != "/qswitch/login" {
		t.Fatalf("sign-in moved to %q", w.Header().Get("Location"))
	}
	if w := do(h, proxied(http.MethodGet, "/login")); strings.Contains(w.Body.String(), "用 Deck 登录") || !strings.Contains(w.Body.String(), " autofocus") {
		t.Fatal("the login page offers a Deck that is not configured")
	}
	page := do(h, with(proxied(http.MethodGet, "/"), sessionCookieOf(t, do(h, loginForm(testUser, testPass)))))
	if page.Code != 200 || strings.Contains(page.Body.String(), "data-deck ") || strings.Contains(page.Body.String(), "shell.js") || strings.Contains(page.Header().Get("Content-Security-Policy"), "' 'self'; style-src") {
		t.Fatalf("page carries the switcher: %d", page.Code)
	}
	for _, r := range []*http.Request{proxied(http.MethodGet, "/deck/theme.css"), local(http.MethodGet, "/deck/theme.css")} {
		if w := do(h, r); w.Code != 200 || !strings.Contains(w.Body.String(), "--dk-bg") {
			t.Fatalf("colours: %d", w.Code)
		}
	}
	for _, path := range []string{"/deck/shell.js", "/deck/signin", "/deck/summary"} {
		if w := do(h, proxied(http.MethodGet, path)); w.Code != http.StatusUnauthorized {
			t.Fatalf("%s is open: %d", path, w.Code)
		}
	}
}

func TestDeckSignInReturnsToThePage(t *testing.T) {
	_, s, hub := deckPortal(t)
	h := s.Handler()
	target := "/?env=" + remoteEnvironmentID
	w := do(h, proxied(http.MethodGet, target))
	if want := "/qswitch/deck/signin?next=" + url.QueryEscape("/qswitch"+target); w.Code != http.StatusSeeOther || w.Header().Get("Location") != want {
		t.Fatalf("visitor sent to %d %q, want %q", w.Code, w.Header().Get("Location"), want)
	}
	if w := do(h, proxied(http.MethodGet, "/api/overview")); w.Code != http.StatusUnauthorized {
		t.Fatalf("api without a session: %d", w.Code)
	}

	w = do(h, proxied(http.MethodGet, strings.TrimPrefix(w.Header().Get("Location"), "/qswitch")))
	connect, err := url.Parse(w.Header().Get("Location"))
	if err != nil || connect.Path != "/connect" || connect.Query().Get("app") != deckID {
		t.Fatalf("not sent to Deck: %d %q", w.Code, w.Header().Get("Location"))
	}
	hub.challenge = connect.Query().Get("challenge")
	back := proxied(http.MethodGet, "/deck/callback?code=synthetic-code&state="+connect.Query().Get("state"))
	w = do(h, with(back, w.Result().Cookies()...))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/qswitch"+target {
		t.Fatalf("callback: %d %q", w.Code, w.Header().Get("Location"))
	}
	var session *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == "deck_qswitch" {
			session = c
		}
	}
	if session == nil || session.Path != "/qswitch" || !session.HttpOnly || !session.Secure || session.SameSite != http.SameSiteLaxMode {
		t.Fatalf("session cookie %+v", session)
	}

	page := do(h, with(proxied(http.MethodGet, target), session))
	csp := page.Header().Get("Content-Security-Policy")
	if page.Code != 200 || !strings.Contains(page.Body.String(), `id="brand" href="#" data-deck`) || !strings.Contains(page.Body.String(), `src="/qswitch/deck/shell.js?v=`+contentHash(shellJS())+`" data-app="qswitch" data-k`) {
		t.Fatalf("page without the switcher: %d", page.Code)
	}
	if !strings.Contains(csp, "' 'self'; style-src 'self'") {
		t.Fatalf("CSP blocks the switcher: %s", csp)
	}
	if w := do(h, proxied(http.MethodGet, "/deck/shell.js")); w.Code != 200 {
		t.Fatalf("shell.js: %d", w.Code)
	}
	// The gateway asks this before it lets a request through to another machine.
	if w := do(h, with(proxied(http.MethodGet, "/api/session"), session)); w.Code != 200 {
		t.Fatalf("gateway check: %d", w.Code)
	}
	if w := do(h, with(proxied(http.MethodGet, "/login?env="+remoteEnvironmentID), session)); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/qswitch"+target {
		t.Fatalf("login page for a signed-in browser: %d %q", w.Code, w.Header().Get("Location"))
	}
}

func TestLoginPageOffersDeckFirstAndKeepsARefusedLoginInView(t *testing.T) {
	_, s, _ := deckPortal(t)
	h := s.Handler()
	page := do(h, proxied(http.MethodGet, "/login")).Body.String()
	if !strings.Contains(page, `<a class="dk-btn primary" href="/qswitch/deck/signin`) || !strings.Contains(page, "<details><summary>") || strings.Count(page, "primary") != 1 {
		t.Fatal("Deck is not the main way in")
	}
	refused := do(h, loginForm(testUser, "wrong"))
	if refused.Code != http.StatusUnauthorized || !strings.Contains(refused.Body.String(), "<details open><summary>") || !strings.Contains(refused.Body.String(), `id="loginError"`) {
		t.Fatalf("a refused login is out of view: %d", refused.Code)
	}
}

func TestDeckSessionCountsOnlyAtItsAddressAndWithAPageLogin(t *testing.T) {
	a, s, hub := deckPortal(t)
	h := s.Handler()
	other := proxied(http.MethodGet, "/api/session")
	other.Header.Set("X-Forwarded-Host", "other.example.test")
	unmounted := proxied(http.MethodGet, "/api/session")
	unmounted.Header.Del("X-Forwarded-Prefix")
	for name, r := range map[string]*http.Request{"another host": other, "another mount point": unmounted} {
		if w := do(h, with(r, hub.cookie())); w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: %d", name, w.Code)
		}
	}
	expired := deckkit.Sign(hub.key, "s", deckID, deckkit.Session{ID: "old", Expires: time.Now().Add(-time.Minute)})
	foreign := deckkit.Sign(hub.key, "s", "maildeck", deckkit.Session{ID: "mail", Expires: time.Now().Add(time.Hour)})
	for name, token := range map[string]string{"expired": expired, "of another tool": foreign, "altered": "x" + hub.session()} {
		if w := do(h, with(proxied(http.MethodGet, "/api/session"), &http.Cookie{Name: "deck_qswitch", Value: token})); w.Code != http.StatusUnauthorized {
			t.Fatalf("session %s: %d", name, w.Code)
		}
	}
	if w := do(h, with(proxied(http.MethodGet, "/api/session"), hub.cookie())); w.Code != 200 {
		t.Fatalf("valid session: %d", w.Code)
	}
	// Scripts and nodes keep their own way in.
	r := proxied(http.MethodGet, "/api/session")
	r.Header.Set("Authorization", "Bearer "+a.WebToken())
	if w := do(h, r); w.Code != 200 {
		t.Fatalf("bearer: %d", w.Code)
	}

	bare := setupApp(t)
	bare.Cfg.Deck = a.Cfg.Deck
	for _, path := range []string{"/api/session", "/deck/signin", "/deck/shell.js"} {
		if w := do(New(bare, "127.0.0.1:7432").Handler(), with(proxied(http.MethodGet, path), hub.cookie())); w.Code != http.StatusForbidden {
			t.Fatalf("Deck opened %s of a page that has no login of its own: %d", path, w.Code)
		}
	}
}

func TestDeckSessionWritesNeedTheirOrigin(t *testing.T) {
	a, s, hub := deckPortal(t)
	h := s.Handler()
	for _, tc := range []struct {
		name, origin string
		status       int
	}{
		{"none", "", http.StatusForbidden},
		{"another site", "https://other.example.test", http.StatusForbidden},
		{"a neighbouring name", "https://mail.xiayinchang.top", http.StatusForbidden},
		{"this page", deckOrigin, http.StatusBadRequest}, // reaches the handler, which misses the tool
	} {
		r := with(proxied(http.MethodPost, "/api/auto"), hub.cookie())
		r.Header.Set(instanceHeader, a.Instance().ID)
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if w := do(h, r); w.Code != tc.status {
			t.Fatalf("origin %s: %d, want %d", tc.name, w.Code, tc.status)
		}
	}
	r := with(proxied(http.MethodPost, "/deck/signout"), hub.cookie())
	if w := do(h, r); w.Code != http.StatusForbidden {
		t.Fatalf("sign-out without an origin: %d", w.Code)
	}
}

func TestLogoutEndsBothSessionsAndStaysOnTheLoginPage(t *testing.T) {
	_, s, hub := deckPortal(t)
	h := s.Handler()
	r := with(proxied(http.MethodPost, "/logout"), hub.cookie())
	r.Header.Set("Origin", deckOrigin)
	w := do(h, r)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/qswitch/login" {
		t.Fatalf("logout: %d %q", w.Code, w.Header().Get("Location"))
	}
	ended := map[string]bool{}
	for _, c := range w.Result().Cookies() {
		ended[c.Name] = c.MaxAge < 0 && c.Path == "/qswitch"
	}
	if !ended["deck_qswitch"] || !ended[sessionCookie] {
		t.Fatalf("sessions left: %v", w.Result().Cookies())
	}
	page := do(h, proxied(http.MethodGet, "/login"))
	body := page.Body.String()
	deck, password := strings.Index(body, `href="/qswitch/deck/signin?next=%2Fqswitch%2F">用 Deck 登录</a>`), strings.Index(body, `action="/qswitch/login"`)
	if page.Code != 200 || deck < 0 || password < deck {
		t.Fatalf("login page: %d, Deck at %d, form at %d", page.Code, deck, password)
	}
}

func TestDeckOutageLeavesThePageLoginAndOpenSessions(t *testing.T) {
	_, s, hub := deckPortal(t)
	h := s.Handler()
	if w := do(h, with(proxied(http.MethodGet, "/"), hub.cookie())); w.Code != 200 {
		t.Fatalf("before: %d", w.Code)
	}
	cookie := hub.cookie()
	hub.Close()
	if w := do(h, with(proxied(http.MethodGet, "/"), cookie)); w.Code != 200 {
		t.Fatalf("open session: %d", w.Code)
	}
	if w := do(h, proxied(http.MethodGet, "/deck/signin?next=%2Fqswitch%2F")); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/qswitch/login" {
		t.Fatalf("new visitor: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := do(h, loginForm(testUser, testPass)); w.Header().Get("Location") != "/qswitch/" {
		t.Fatalf("page login: %d %q", w.Code, w.Header().Get("Location"))
	}
}

func TestRestartWhileDeckIsAwayKeepsOpenSessions(t *testing.T) {
	a, s, hub := deckPortal(t)
	cookie := hub.cookie()
	if w := do(s.Handler(), with(proxied(http.MethodGet, "/"), cookie)); w.Code != 200 {
		t.Fatalf("before: %d", w.Code)
	}
	hub.Close()
	h := New(a, "127.0.0.1:7432").Handler()
	if w := do(h, with(proxied(http.MethodGet, "/"), cookie)); w.Code != 200 {
		t.Fatalf("open session after a restart: %d", w.Code)
	}
	other := newFakeHub(t)
	if w := do(h, with(proxied(http.MethodGet, "/api/session"), other.cookie())); w.Code != http.StatusUnauthorized {
		t.Fatalf("session signed with another key: %d", w.Code)
	}
}

// The line to Deck is slow where the unified login runs. Only the first request
// after a start may wait for it; a page that is open must not feel it.
func TestSlowDeckDoesNotSlowSignedInRequests(t *testing.T) {
	_, s, hub := deckPortal(t)
	h := s.Handler()
	hub.delay.Store(int64(time.Second))
	if w := do(h, with(proxied(http.MethodGet, "/"), hub.cookie())); w.Code != 200 {
		t.Fatalf("first request: %d", w.Code)
	}
	start := time.Now()
	for range 50 {
		if w := do(h, with(proxied(http.MethodGet, "/api/session"), hub.cookie())); w.Code != 200 {
			t.Fatalf("status %d", w.Code)
		}
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("50 requests took %v", took)
	}
	if n := hub.asked.Load(); n != 1 {
		t.Fatalf("Deck was asked %d times", n)
	}
}

func TestDeckSignOutThereReachesThisPage(t *testing.T) {
	_, s, hub := deckPortal(t)
	hub.revoked.Store(true)
	if w := do(s.Handler(), with(proxied(http.MethodGet, "/api/session"), hub.cookie())); w.Code != http.StatusUnauthorized {
		t.Fatalf("browser signed out in Deck: %d", w.Code)
	}
}

func TestDeckConfigurationRejectsAddressesThatLeakSessions(t *testing.T) {
	for _, cfg := range []config.Deck{
		{Hub: "deck.example.test"}, {Hub: "http://deck.example.test"}, {Hub: "https://deck.example.test/home"},
		{Hub: "https://deck.example.test", URL: "http://deck.example.test/qswitch/"}, {Hub: "https://deck.example.test", URL: "/qswitch/"},
	} {
		if d, err := newDeck(cfg); err == nil || d != nil {
			t.Fatalf("accepted %+v", cfg)
		}
	}
	d, err := newDeck(config.Deck{Hub: "https://deck.example.test/"})
	if err != nil || d.Hub != "https://deck.example.test" || d.Origin != d.Hub || d.Base != "/qswitch" || d.Local != "/qswitch/login" {
		t.Fatalf("default address: %+v %v", d, err)
	}
	if d, err := newDeck(config.Deck{}); d != nil || err != nil {
		t.Fatal("Deck without a hub")
	}
}

// --- What Deck shows ------------------------------------------------------------

func deckAccount(tool, id, class string, used float64) app.AccountView {
	left := 100 - used
	ac := app.AccountView{Tool: tool, StableID: id, Email: id + "@example.test", Class: class, UsedPct: used, LastQuotaAt: 1800000000 - 3600}
	if class == "ok" || class == "soft" || class == "exhausted" {
		ac.RemainingPct = &left
	}
	return ac
}

func current(ac app.AccountView) app.AccountView { ac.Live = true; return ac }

func deckTool(tool string, accounts ...app.AccountView) app.ToolView {
	return app.ToolView{Tool: tool, Switchable: true, Accounts: accounts}
}

func acceptTools(t *testing.T, a *app.App, id string, tools ...app.ToolView) {
	t.Helper()
	at := a.ReportServerTime()
	if err := a.AcceptReport(id, app.Report{ObservedAt: at, Overview: app.Overview{Instance: app.InstanceInfo{ID: id, ManagedTools: []adapter.Tool{adapter.Codex}}, Tools: tools}}); err != nil {
		t.Fatal(err)
	}
}

// askDeck asks the way Deck does, through the same address as a browser.
func askDeck(t *testing.T, s *Server, hub *fakeHub, path string, out any) {
	t.Helper()
	r := proxied(http.MethodGet, path)
	r.Header.Set("Authorization", "Bearer "+deckkit.Sign(hub.key, "h", deckID, deckkit.Session{Expires: time.Now().Add(time.Minute)}))
	w := do(s.Handler(), r)
	if w.Code != 200 {
		t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
	}
	if err := json.NewDecoder(w.Body).Decode(out); err != nil {
		t.Fatal(err)
	}
}

func TestDeckSummaryNamesTheToolClosestToItsLimit(t *testing.T) {
	stale := deckAccount("codex", "stale", "ok", 10)
	stale.QuotaStale = true
	monitor := deckTool("zcode", current(deckAccount("zcode", "a", "exhausted", 100)))
	monitor.Switchable = false
	onDemand := deckTool("cursor", current(deckAccount("cursor", "a", "soft", 100)))
	for _, tc := range []struct {
		name   string
		tools  []app.ToolView
		status string
		tone   string
		items  int
	}{
		{"nothing yet", nil, "暂无额度记录", "", 0},
		{"plenty", []app.ToolView{deckTool("codex", current(deckAccount("codex", "a", "ok", 0)))}, "额度充足", "", 0},
		{"lowest tool", []app.ToolView{deckTool("codex", current(deckAccount("codex", "a", "ok", 30))), deckTool("claude", current(deckAccount("claude", "a", "ok", 55.5)))}, "Claude 剩45%", "", 0},
		{"nearly used up", []app.ToolView{deckTool("antigravity", current(deckAccount("antigravity", "a", "soft", 88)))}, "Antigravity 剩12%", "warn", 0},
		{"another account has more, not the sum", []app.ToolView{deckTool("codex", current(deckAccount("codex", "a", "soft", 95)), deckAccount("codex", "b", "ok", 40))}, "Codex 剩60%", "", 0},
		{"used up", []app.ToolView{deckTool("antigravity", current(deckAccount("antigravity", "a", "exhausted", 100)), deckAccount("antigravity", "b", "exhausted", 100))}, "Antigravity 已用尽", "warn", 1},
		{"used up but another may have some", []app.ToolView{deckTool("codex", current(deckAccount("codex", "a", "exhausted", 100)), stale)}, "暂无额度记录", "", 0},
		{"used up, nothing to switch in qswitch", []app.ToolView{monitor}, "ZCode 已用尽", "warn", 0},
		{"on-demand use goes on", []app.ToolView{onDemand}, "Cursor 剩0%", "warn", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, s, hub := deckPortal(t)
			acceptTools(t, a, remoteEnvironmentID, tc.tools...)
			var got deckkit.Summary
			askDeck(t, s, hub, "/deck/summary", &got)
			if got.Status != tc.status || got.Tone != tc.tone || len(got.Items) != tc.items || got.Badge != tc.items {
				t.Fatalf("got %+v", got)
			}
			if n := utf8.RuneCountInString(got.Status); n > 16 {
				t.Fatalf("%q has %d characters", got.Status, n)
			}
		})
	}
}

func TestDeckSummaryListsWhatOnlyTheOwnerCanSettle(t *testing.T) {
	a, s, hub := deckPortal(t)
	exhausted := current(deckAccount("codex", "used", "exhausted", 100))
	exhausted.ResetsAt = a.ReportServerTime() + 3*3600
	codex := deckTool("codex", exhausted, deckAccount("codex", "gone/1", "expired", 0))
	codex.Busy = true
	acceptTools(t, a, remoteEnvironmentID, codex, deckTool("kimi", app.AccountView{Tool: "kimi", StableID: "k", Email: "hidden@example.test", DisplayName: "Shown", Class: "expired"}))
	acceptTools(t, a, a.Instance().ID, deckTool("codex", current(deckAccount("codex", "used", "ok", 50))))
	var got deckkit.Summary
	askDeck(t, s, hub, "/deck/summary", &got)
	page := "/qswitch/?env=" + remoteEnvironmentID
	want := []deckkit.Item{
		{Title: "Codex 额度用尽，没有可切换的账号", Detail: "Node · 约 3 小时后恢复", URL: page + "#codex", Urgent: true},
		{Title: "重新登录 Codex 账号", Detail: "gone/1@example.test · Node", URL: page + "#codex/gone/1"},
		{Title: "重新登录 Kimi 账号", Detail: "Shown · Node", URL: page + "#kimi/k"},
	}
	if len(got.Items) != len(want) || got.Badge != len(want) || got.Status != "Codex 已用尽" {
		t.Fatalf("got %+v", got)
	}
	for i, w := range want {
		g := got.Items[i]
		if g.ID == "" || g.Title != w.Title || g.Detail != w.Detail || g.URL != w.URL || g.Urgent != w.Urgent {
			t.Fatalf("item %d: %+v, want %+v", i, g, w)
		}
	}
	if raw, _ := json.Marshal(got); strings.Contains(string(raw), "hidden@") {
		t.Fatal("a name the page does not show left the page")
	}
}

// The reading is repeated every few minutes; what waits for the owner has
// waited since it began.
func TestDeckSummarySaysSinceWhenAnItemWaits(t *testing.T) {
	a, s, hub := deckPortal(t)
	now := a.ReportServerTime()
	out := func(id string, since int64) app.AccountView {
		ac := deckAccount("codex", id, "exhausted", 100)
		ac.LastQuotaAt, ac.ClassSince = now-60, since
		return ac
	}
	gone := deckAccount("codex", "gone", "expired", 0)
	gone.LastQuotaAt, gone.ClassSince = now-9*3600, now-8*3600
	parked := out("parked", now-2*3600)
	parked.Incomplete = true // not one to switch to: when it ran out changes nothing
	old := deckAccount("grok", "old", "expired", 0)
	old.LastQuotaAt = now - 5*3600 // from an instance that does not say since when
	acceptTools(t, a, remoteEnvironmentID,
		deckTool("codex", current(out("first", now-50*3600)), out("last", now-30*3600), parked, gone),
		deckTool("grok", current(deckAccount("grok", "a", "ok", 10)), old))
	var got deckkit.Summary
	askDeck(t, s, hub, "/deck/summary", &got)
	want := map[string]int64{
		"Codex 额度用尽，没有可切换的账号": now - 30*3600,
		"重新登录 Codex 账号":       now - 8*3600,
		"重新登录 Grok 账号":        now - 5*3600,
	}
	if len(got.Items) != len(want) {
		t.Fatalf("got %+v", got.Items)
	}
	for _, it := range got.Items {
		if at, ok := want[it.Title]; !ok || it.At != at {
			t.Fatalf("%s: since %d, want %d", it.Title, it.At-now, at-now)
		}
	}
}

func TestDeckSummaryLeavesOutAMachineThatStoppedReporting(t *testing.T) {
	a, s, hub := deckPortal(t)
	var got deckkit.Summary
	askDeck(t, s, hub, "/deck/summary", &got)
	if got.Status != "没有新的状态上报" || got.Tone != "warn" || got.Badge != 0 {
		t.Fatalf("no reports: %+v", got)
	}
	acceptTools(t, a, remoteEnvironmentID, deckTool("codex", deckAccount("codex", "x", "expired", 0)))
	a.Clock = laterClock{a.Clock.Now().Add(app.ReportMaxAge)}
	got = deckkit.Summary{}
	askDeck(t, s, hub, "/deck/summary", &got)
	if len(got.Items) != 0 || got.Tone != "warn" {
		t.Fatalf("old report: %+v", got)
	}
}

type laterClock struct{ t time.Time }

func (c laterClock) Now() time.Time { return c.t }

func TestDeckSearchFindsAccountsAndMachines(t *testing.T) {
	a, s, hub := deckPortal(t)
	many := make([]app.AccountView, 12)
	for i := range many {
		many[i] = deckAccount("grok", fmt.Sprintf("many%02d", i), "ok", 1)
	}
	acceptTools(t, a, remoteEnvironmentID, deckTool("codex", deckAccount("codex", "alpha", "ok", 1)), deckTool("claude", deckAccount("claude", "alpha", "ok", 1)), deckTool("grok", many...))
	for query, want := range map[string][]string{
		"ALPHA":       {"alpha@example.test Codex · Node", "alpha@example.test Claude · Node"},
		"claude node": {"alpha@example.test Claude · Node"},
		"node":        {"Node "},
		"control":     {"Control "},
		"nobody":      {},
	} {
		var got struct{ Hits []deckkit.Hit }
		askDeck(t, s, hub, "/deck/search?q="+url.QueryEscape(query), &got)
		found := []string{}
		for _, hit := range got.Hits {
			found = append(found, hit.Title+" "+hit.Detail)
		}
		if strings.Join(found, "|") != strings.Join(want, "|") {
			t.Fatalf("%q found %q, want %q", query, found, want)
		}
	}
	var got struct{ Hits []deckkit.Hit }
	askDeck(t, s, hub, "/deck/search?q=alpha", &got)
	if got.Hits[0].URL != "/qswitch/?env="+remoteEnvironmentID+"#codex/alpha" {
		t.Fatalf("hit opens %q", got.Hits[0].URL)
	}
	askDeck(t, s, hub, "/deck/search?q=many", &got)
	if len(got.Hits) != 10 {
		t.Fatalf("%d hits", len(got.Hits))
	}
}

func TestDeckSummaryAndSearchAnswerOnlyDeck(t *testing.T) {
	a, s, hub := deckPortal(t)
	acceptTools(t, a, remoteEnvironmentID, deckTool("codex", deckAccount("codex", "alpha", "ok", 1)))
	h := s.Handler()
	for _, path := range []string{"/deck/summary", "/deck/search?q=alpha", "/deck/now"} {
		for name, change := range map[string]func(*http.Request){
			"nobody":        func(*http.Request) {},
			"a browser":     func(r *http.Request) { r.AddCookie(hub.cookie()) },
			"a session":     func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+hub.session()) },
			"the web token": func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+a.WebToken()) },
		} {
			r := proxied(http.MethodGet, path)
			change(r)
			if w := do(h, r); w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "alpha") {
				t.Fatalf("%s answered %s: %d", path, name, w.Code)
			}
		}
	}
}

func TestDashboardOpensTheAccountDeckLinksTo(t *testing.T) {
	dashboardScript(t, controlPlaneFixtures+`
globalThis.window={};
(async()=>{
 const catalog=controlCatalog();
 catalog.environments[1].snapshot.overview.tools[0].accounts.push({stable_id:'team/second',email:'second@example.test'});
 location.href='https://manage.example.test/qswitch/?env='+B+'#antigravity/team%2Fsecond';
 await startPortal(catalog);
 assert.equal(state.envID,B);assert.equal(state.selected.get('antigravity'),'team/second');assert.equal(location.hash,'#antigravity/team%2Fsecond','a reload stays with the account');
 location.href='https://manage.example.test/qswitch/?env='+B+'#antigravity/'+B+'-account';
 await routeFromURL();assert.equal(state.selected.get('antigravity'),B+'-account');
 location.href='https://manage.example.test/qswitch/?env='+B+'#antigravity/unknown';
 await routeFromURL();assert.equal(state.selected.get('antigravity'),B+'-account','an unknown account must not change the choice');
 const names=deckCommands().map(c=>c.title);assert(names.includes('切到 Alpha'));assert(!names.includes('切到 Beta'));
 await deckCommands().find(c=>c.title==='切到 Alpha').run();assert.equal(state.envID,A);
 clearTimeout(ui.overviewTimer);clearTimeout(ui.snapshotExpiryTimer);
})().catch(e=>{console.error(e);process.exitCode=1});
`)
}

func TestDashboardSignsInThroughDeckWhereItIsMarked(t *testing.T) {
	dashboardScript(t, environmentFixtures+`
(async()=>{
 const here=location.pathname+location.search+location.hash;
 setFetch(async()=>response({},401,{'X-Qswitch-Login-Required':'1'}));
 await assert.rejects(api('api/overview'));assert(location.redirect.includes('/qswitch/login'));
 $('brand').dataset.deck='';
 await assert.rejects(api('api/overview'));
 const to=new URL(location.redirect);assert.equal(to.pathname,'/qswitch/deck/signin');assert.equal(to.searchParams.get('next'),here);
})().catch(e=>{console.error(e);process.exitCode=1});
`)
}

func TestDeckIsToldWhatIsLeftOfEveryAccount(t *testing.T) {
	a, s, hub := deckPortal(t)
	soon := deckAccount("codex", "empty", "exhausted", 100)
	soon.ResetsAt = a.ReportServerTime() + 3*3600
	stale := deckAccount("codex", "stale", "ok", 90)
	stale.QuotaStale = true
	stale.ResetsAt = soon.ResetsAt
	acceptTools(t, a, remoteEnvironmentID,
		deckTool("codex", stale, deckAccount("codex", "spare", "ok", 30), soon, current(deckAccount("codex", "used", "ok", 60))),
		deckTool("claude", deckAccount("claude", "old", "expired", 0)),
		deckTool("antigravity", deckAccount("antigravity", "sub", "subscription_required", 0), deckAccount("antigravity", "unknown", "unknown", 0)))
	var got struct{ Lines []deckkit.Hit }
	askDeck(t, s, hub, "/deck/now", &got)
	found := []string{}
	for _, l := range got.Lines {
		if l.Kind == "账号" {
			found = append(found, l.Title+" "+l.Detail)
		}
	}
	want := []string{
		"used@example.test Codex · Node · 正在用 · 剩 40%",
		"empty@example.test Codex · Node · 剩 0% · 约 3 小时后恢复",
		"spare@example.test Codex · Node · 剩 70%",
		"stale@example.test Codex · Node · 额度记录已过期，当前余量未知",
		"old@example.test Claude · Node · 要重新登录",
		"sub@example.test Antigravity · Node · 需要订阅",
		"unknown@example.test Antigravity · Node · 剩多少不清楚",
	}
	if strings.Join(found, "|") != strings.Join(want, "|") {
		t.Fatalf("got %q", found)
	}
}
