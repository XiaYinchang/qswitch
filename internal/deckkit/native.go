package deckkit

import (
	"crypto/subtle"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"

	_ "embed"
)

//go:embed native.js
var nativeJS []byte

// Native lets the tool's own app for phones and computers sign in without a code
// to type (RFC 8252). The app makes a secret and opens
//
//	Base/deck/app?challenge=Challenge(secret)&device=<its name>
//
// in the browser of the system, which is signed in to Deck or signs in there. The
// owner lets the app in, and the browser hands it a code:
//
//	Scheme://signed-in?code=…
//
// The app then posts {"code": …, "secret": …} to Base/deck/app/exchange, once and
// within two minutes, and gets what Enroll answers. Another app that takes the
// code cannot use it: it does not have the secret.
type Native struct {
	Name   string // "MailDeck"
	Icon   string // a path in the tool, "/icon.svg"
	Scheme string // "maildeck"

	// Enroll makes a credential for the app and answers with it. It lasts as long
	// as the tool says, whatever becomes of the session in Deck.
	Enroll func(w http.ResponseWriter, r *http.Request, device string)

	mu   sync.Mutex
	open []admission
}

type admission struct {
	code, challenge, device string
	until                   time.Time
}

const (
	admissionTime = 2 * time.Minute
	maxAdmissions = 16
	maxDeviceName = 40
)

func (a *App) mountNative(m *http.ServeMux, p string) {
	m.HandleFunc("GET "+p+"app", a.nativePage)
	m.HandleFunc("POST "+p+"app", a.nativeLetIn)
	m.HandleFunc("POST "+p+"app/exchange", a.nativeExchange)
	m.HandleFunc("GET "+p+"native.js", asset("text/javascript; charset=utf-8", nativeJS))
}

func (a *App) nativePage(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	q := r.URL.Query()
	challenge, device := q.Get("challenge"), deviceName(q.Get("device"))
	if b, err := unb64(challenge); err != nil || len(b) != 32 {
		http.Error(w, "这个登录链接不完整。请回到 App 重新点登录。", http.StatusBadRequest)
		return
	}
	if a.Session(r) == nil {
		again := url.Values{"challenge": {challenge}, "device": {device}}
		http.Redirect(w, r, a.SignInPath(a.Base+"/deck/app?"+again.Encode()), http.StatusSeeOther)
		return
	}
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY") // nobody else gets to have the button clicked
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
	name, p := html.EscapeString(a.Native.Name), html.EscapeString(a.Base+"/deck/")
	icon := ""
	if a.Native.Icon != "" {
		icon = `<img src="` + html.EscapeString(a.Base+a.Native.Icon) + `" alt="">`
	}
	_, _ = io.WriteString(w, `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>登录 `+name+`</title>
<link rel="stylesheet" href="`+p+`theme.css">
<script src="`+p+`native.js" defer></script>
</head>
<body>
<main class="dk-login">
<form method="post" action="`+p+`app">
`+icon+`
<h1>让「`+html.EscapeString(device)+`」登录 `+name+`？</h1>
<input type="hidden" name="challenge" value="`+html.EscapeString(challenge)+`">
<input type="hidden" name="device" value="`+html.EscapeString(device)+`">
<button class="dk-btn primary">允许</button>
<p class="dk-small dk-fg3 center" role="status">不是你刚在 App 里点的登录，就关掉这个页面。</p>
</form>
</main>
</body>
</html>
`)
}

func (a *App) nativeLetIn(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !a.sameOrigin(r) {
		reply(w, http.StatusForbidden, map[string]string{"error": "请求来源不匹配"})
		return
	}
	if a.Session(r) == nil {
		reply(w, http.StatusUnauthorized, map[string]string{"error": "登录已经过期"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	challenge := r.PostFormValue("challenge")
	if b, err := unb64(challenge); err != nil || len(b) != 32 {
		reply(w, http.StatusBadRequest, map[string]string{"error": "请回到 App 重新点登录"})
		return
	}
	one := admission{random(24), challenge, deviceName(r.PostFormValue("device")), time.Now().Add(admissionTime)}
	n := a.Native
	n.mu.Lock()
	n.open = append(n.open[max(0, len(n.open)-maxAdmissions+1):len(n.open):len(n.open)], one)
	n.mu.Unlock()
	reply(w, http.StatusOK, map[string]string{"url": n.Scheme + "://signed-in?code=" + one.code})
}

func (a *App) nativeExchange(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// An app sends no origin, or that of the page of the tool it shows.
	if r.Header.Get("Origin") != "" && !a.sameOrigin(r) {
		reply(w, http.StatusForbidden, map[string]string{"error": "请求来源不匹配"})
		return
	}
	var in struct{ Code, Secret string }
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&in) != nil || in.Code == "" {
		reply(w, http.StatusBadRequest, map[string]string{"error": "请重新登录"})
		return
	}
	device, ok := a.Native.take(in.Code, in.Secret)
	if !ok {
		reply(w, http.StatusForbidden, map[string]string{"error": "这次登录已经过期，请重新登录"})
		return
	}
	a.Native.Enroll(w, r, device)
}

// take ends an admission, whether or not the secret is the right one.
func (n *Native) take(code, secret string) (device string, ok bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	var left []admission
	for _, one := range n.open {
		if subtle.ConstantTimeCompare([]byte(one.code), []byte(code)) != 1 {
			left = append(left, one)
		} else if time.Now().Before(one.until) && subtle.ConstantTimeCompare([]byte(one.challenge), []byte(Challenge(secret))) == 1 {
			device, ok = one.device, true
		}
	}
	n.open = left
	return device, ok
}

// deviceName keeps what an app calls itself to one short line.
func deviceName(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(c rune) bool { return unicode.IsSpace(c) || !unicode.IsPrint(c) }), " ")
	if c := []rune(s); len(c) > maxDeviceName {
		s = strings.TrimSpace(string(c[:maxDeviceName]))
	}
	if s == "" {
		return "这台设备"
	}
	return s
}
