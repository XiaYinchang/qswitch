package web

import (
	"bytes"
	"compress/gzip"
	"html"
	"net/http"
	"strings"
	"sync"
	"time"

	"qswitch/internal/deckkit"
)

// Opening the page takes one answer: its HTML, which carries the state it
// starts with. What stays the same between two visits is linked under an
// address that changes with the content, so a browser asks for it once.

const (
	scriptPath = "/app.js"
	shellPath  = deckPath + "shell.js"
	scriptKind = "text/javascript; charset=utf-8"
	styleKind  = "text/css; charset=utf-8"
)

// The page is one file in the source; its script is served apart.
type pageParts struct{ before, script, after string }

const scriptOpen, scriptClose = "<script>", "</script>"

var page = sync.OnceValue(func() pageParts {
	b, err := staticFS.ReadFile("static/index.html")
	if err != nil {
		return pageParts{}
	}
	before, rest, _ := strings.Cut(string(b), scriptOpen)
	script, after, _ := strings.Cut(rest, scriptClose)
	return pageParts{before, script, after}
})

// The kit hands out its files only through their handlers.
var (
	themeCSS = sync.OnceValue(func() []byte { return kitFile(deckkit.ThemeCSS()) })
	shellJS  = sync.OnceValue(func() []byte { return kitFile(deckkit.ShellJS()) })
)

type memoryResponse struct {
	bytes.Buffer
	header http.Header
}

func (m *memoryResponse) Header() http.Header { return m.header }
func (m *memoryResponse) WriteHeader(int)     {}

func kitFile(h http.HandlerFunc) []byte {
	r, err := http.NewRequest(http.MethodGet, "/", nil)
	if err != nil {
		return nil
	}
	m := &memoryResponse{header: http.Header{}}
	h(m, r)
	return m.Bytes()
}

func versionedURL(x external, path string, body []byte) string {
	return html.EscapeString(x.path(path) + "?v=" + contentHash(body))
}

// serveVersioned lets a browser keep the file for as long as its address names
// the content it has now; any other address of it is asked about every time.
func serveVersioned(w http.ResponseWriter, r *http.Request, kind string, body []byte) {
	version := contentHash(body)
	h := w.Header()
	h.Set("Content-Type", kind)
	h.Set("ETag", `"`+version+`"`)
	h.Set("Cache-Control", "public, max-age=0, must-revalidate")
	if r.URL.Query().Get("v") == version {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

func (s *Server) script(w http.ResponseWriter, r *http.Request) {
	serveVersioned(w, r, scriptKind, []byte(page().script))
}

// --- Compression ----------------------------------------------------------------

// A smaller answer fits one packet either way.
const compressFrom = 1400

var gzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(nil) }}

// compressed packs text for browsers that take it: the state of a few machines
// and a year of usage shrink to about an eighth.
func compressed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead || !acceptsGzip(r) {
			next.ServeHTTP(w, r)
			return
		}
		c := &compressWriter{ResponseWriter: w}
		defer c.finish()
		next.ServeHTTP(c, r)
	})
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(strings.Join(r.Header.Values("Accept-Encoding"), ","), ",") {
		name, weight, _ := strings.Cut(strings.ReplaceAll(part, " ", ""), ";")
		if strings.EqualFold(name, "gzip") {
			return strings.Trim(strings.TrimPrefix(weight, "q="), "0.") != "" || weight == ""
		}
	}
	return false
}

// compressWriter holds the status back until the first bytes show whether the
// answer is worth packing.
type compressWriter struct {
	http.ResponseWriter
	gz     *gzip.Writer
	status int
	sent   bool
}

func (c *compressWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *compressWriter) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *compressWriter) start(first int) {
	c.sent = true
	if c.status == 0 {
		c.status = http.StatusOK
	}
	h := c.Header()
	if packable(h.Get("Content-Type")) {
		h.Add("Vary", "Accept-Encoding")
		if c.status == http.StatusOK && first >= compressFrom && h.Get("Content-Encoding") == "" {
			h.Set("Content-Encoding", "gzip")
			h.Del("Content-Length")
			c.gz = gzipWriters.Get().(*gzip.Writer)
			c.gz.Reset(c.ResponseWriter)
		}
	}
	c.ResponseWriter.WriteHeader(c.status)
}

func (c *compressWriter) Write(b []byte) (int, error) {
	if !c.sent {
		c.start(len(b))
	}
	if c.gz != nil {
		return c.gz.Write(b)
	}
	return c.ResponseWriter.Write(b)
}

func (c *compressWriter) finish() {
	if !c.sent {
		c.start(0)
	}
	if c.gz != nil {
		_ = c.gz.Close()
		gzipWriters.Put(c.gz)
		c.gz = nil
	}
}

func packable(kind string) bool {
	kind, _, _ = strings.Cut(kind, ";")
	return strings.HasPrefix(kind, "text/") || strings.HasSuffix(kind, "json") || strings.HasSuffix(kind, "+xml")
}
