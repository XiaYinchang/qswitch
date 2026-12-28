// Package deckkit connects a self-hosted tool to Deck, the home of the suite:
// one sign-in for every tool, one switcher and search inside each of them, and
// a line about each on the home page.
//
// The directory is kept in the Deck repository (kit/) and copied into every tool
// by kit/sync. Change it there, never in a copy. It uses the standard library only.
//
// A tool creates one App, mounts Handler at Base+"/deck/" without its own
// authentication, and accepts a request when Session(r) is not nil, next to
// whatever sign-in it already has. When it wants somebody to sign in, it sends
// the browser to SignInPath(next).
package deckkit

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed shell.js
var shellJS []byte

//go:embed theme.css
var themeCSS []byte

// App is one tool. ID, Origin and Hub are required.
type App struct {
	ID      string // the name Deck knows the tool by, "maildeck"
	Origin  string // its public origin, "https://mail.example.com"
	Base    string // the path it is mounted at: "" or, say, "/ops"
	Hub     string // Deck's origin, "https://deck.example.com"
	Dial    string // connect to the hub here instead of looking it up, "127.0.0.1:443"
	Local   string // the tool's own sign-in page, used while Deck cannot be reached
	KeyFile string // keeps Deck's public key, so that a restart while Deck is away signs nobody out
	Version string

	// Summary is what the home page says about the tool and what in it waits for
	// the owner. Search looks for text in what the tool keeps. Both may be nil.
	Summary func(context.Context) (Summary, error)
	Search  func(ctx context.Context, query string) ([]Hit, error)

	// Takes is what the tool can make of something kept elsewhere: Deck and the
	// switcher in every tool offer it for a note, a page or a line just typed.
	Takes []Take

	// Days is what went on in the tool between two times, for the review of a day,
	// a week or a month: what was finished, sent, read or travelled, oldest first,
	// at most MaxDays lines. May be nil.
	Days func(ctx context.Context, from, until time.Time) ([]Hit, error)

	// Now is what the tool holds at the moment that a question may be about: which
	// sessions run, the latest mail, every subscription and when it is due. Detail
	// says the state in words. The most telling first, at most MaxNow lines. Deck
	// asks for it together with Summary, whose Items need not be repeated. May be nil.
	Now func(ctx context.Context) ([]Hit, error)

	// Act does one of the Actions of an item, chosen on Deck's home page. The text
	// of an error is shown to the owner. May be nil.
	Act func(ctx context.Context, item, action string) (Done, error)

	// Native lets the tool's own app for phones and computers sign in through the
	// browser. Nil if there is no such app.
	Native *Native

	// Packages are the tool's own apps that can be downloaded now, one for each
	// system. Deck lists those of all tools in one place. May be nil.
	Packages func(context.Context) []Package

	once   sync.Once
	client *http.Client
	mu     sync.Mutex
	key    ed25519.PublicKey
	known  map[string]*check // by session ID
	up     bool              // whether Deck answered when last asked for its key
	upAt   time.Time
	asking chan struct{} // closed when the request for the key under way ends
}

// Summary describes a tool in one line, with the things that wait for the owner.
type Summary struct {
	Status string `json:"status"`          // "2 封未读"
	Tone   string `json:"tone,omitempty"`  // "", "ok", "warn" or "bad"
	Badge  int    `json:"badge,omitempty"` // how many things wait
	Items  []Item `json:"items,omitempty"` // the most urgent of them first, ten at most
}

// Item is something that waits for the owner, in the tool that can settle it.
type Item struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	URL    string `json:"url"`              // a path in the tool, below Base
	At     int64  `json:"at,omitempty"`     // Unix seconds: since when, or until when for a deadline
	Due    bool   `json:"due,omitempty"`    // At is a deadline
	Urgent bool   `json:"urgent,omitempty"` // somebody or something is held up by it

	// What settles the item with one click and nothing to fill in.
	Actions []Action `json:"actions,omitempty"`
}

// Action is something Act can do with an item.
type Action struct {
	ID    string `json:"id"`
	Label string `json:"label"` // "已按期扣款"
}

// Take opens a page of the tool with a form that is filled in and not yet sent.
type Take struct {
	Label string `json:"label"` // "写成邮件"
	// URL is a path in the tool, below Base, with {title}, {text} and {url} where
	// they go. They belong behind the #, which no server gets to see. Each may
	// turn out empty; the text does not repeat the title.
	URL  string `json:"url"`
	Link bool   `json:"link,omitempty"` // of use only for something with an address
}

// Package is an app of the tool to install on a phone or a computer.
type Package struct {
	For     string `json:"for"` // "android", "macos", "windows" or "linux"
	Version string `json:"version,omitempty"`
	Size    int64  `json:"size,omitempty"` // in bytes
	At      int64  `json:"at,omitempty"`   // Unix seconds: when it was made
	// URL is a path in the tool, below Base. The owner's browser follows it like
	// any link: if it has to be signed in for the file, it is sent to sign in.
	URL string `json:"url"`
}

// Done is what came of an action. Undo is the action that takes it back, if any.
type Done struct {
	Text string `json:"text"`
	Undo string `json:"undo,omitempty"`
}

// Hit is one search result.
type Hit struct {
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	URL    string `json:"url"`            // a path in the tool, below Base
	Kind   string `json:"kind,omitempty"` // "邮件", "会话"
	At     int64  `json:"at,omitempty"`   // Unix seconds
}

// Session is a browser that signed in through Deck.
type Session struct {
	ID       string    // the same in every tool, until that browser signs out
	Browser  string    // "Chrome · Mac"
	Verified time.Time // when the owner last proved to be the owner
	Expires  time.Time
}

// claims is the signed part of a token. Kind is "s" for a browser session in
// App, "h" for a question of the hub to App, and "a" for something the owner does
// in App from the hub.
type claims struct {
	Kind     string `json:"k"`
	App      string `json:"a"`
	Session  string `json:"s,omitempty"`
	Browser  string `json:"b,omitempty"`
	Verified int64  `json:"t,omitempty"`
	Expires  int64  `json:"e"`
}

type check struct {
	at      time.Time     // of the last answer, or of the last try
	done    chan struct{} // closed when the check under way ends
	revoked bool
}

const (
	signature    = "deck1." // keeps the key from being used for anything else
	leftWindow   = 365 * 24 * time.Hour
	recheck      = time.Minute      // how soon signing out in Deck reaches a tool
	signInWindow = 24 * time.Hour   // to finish signing in: a tab may wait at Deck's page overnight
	wantedWindow = 10 * time.Minute // to get back to a page after Deck was away
	patience     = 15 * time.Second // for a hub far away; one that is down refuses at once
	maxBody      = 1 << 20
)

// Sign makes a token. Only the hub has the key.
func Sign(key ed25519.PrivateKey, kind, app string, s Session) string {
	b, err := json.Marshal(claims{Kind: kind, App: app, Session: s.ID, Browser: s.Browser, Verified: unix(s.Verified), Expires: s.Expires.Unix()})
	if err != nil {
		panic(err)
	}
	p := b64(b)
	return p + "." + b64(ed25519.Sign(key, []byte(signature+p)))
}

// Verify reads a token of the given kind made for app, or returns nil.
func Verify(key ed25519.PublicKey, kind, app, token string) *Session {
	p, sig, ok := strings.Cut(token, ".")
	if !ok || len(token) > 2048 || len(key) != ed25519.PublicKeySize {
		return nil
	}
	s, err := unb64(sig)
	if err != nil || !ed25519.Verify(key, []byte(signature+p), s) {
		return nil
	}
	b, err := unb64(p)
	var c claims
	if err != nil || json.Unmarshal(b, &c) != nil || c.Kind != kind || c.App != app || time.Now().Unix() >= c.Expires {
		return nil
	}
	return &Session{ID: c.Session, Browser: c.Browser, Verified: time.Unix(c.Verified, 0), Expires: time.Unix(c.Expires, 0)}
}

// Session returns who is signed in through Deck on this request, or nil.
func (a *App) Session(r *http.Request) *Session {
	s, _ := a.session(r)
	return s
}

func (a *App) session(r *http.Request) (*Session, string) {
	// Below a path the name has no __Host- prefix, and a neighbouring site could
	// put a cookie of its own in front of ours.
	for _, c := range r.CookiesNamed(a.cookie()) {
		if s := a.verify("s", c.Value); s != nil && !a.revoked(s.ID, c.Value) {
			return s, c.Value
		}
	}
	return nil, ""
}

// SignInPath is where to send a browser that has to sign in; next is the path to
// come back to.
func (a *App) SignInPath(next string) string {
	return a.Base + "/deck/signin?next=" + url.QueryEscape(next)
}

// Handler serves everything below Base+"/deck/".
func (a *App) Handler() http.Handler {
	m := http.NewServeMux()
	p := a.Base + "/deck/"
	m.HandleFunc("GET "+p+"signin", a.signIn)
	m.HandleFunc("GET "+p+"callback", a.callback)
	m.HandleFunc("POST "+p+"signout", a.signOut)
	m.HandleFunc("GET "+p+"summary", a.forHub("h", a.summary))
	m.HandleFunc("GET "+p+"search", a.forHub("h", a.search))
	m.HandleFunc("GET "+p+"days", a.forHub("h", a.days))
	m.HandleFunc("GET "+p+"now", a.forHub("h", a.now))
	m.HandleFunc("POST "+p+"act", a.forHub("a", a.act))
	m.HandleFunc("GET "+p+"home", a.relay("GET", "home"))
	m.HandleFunc("GET "+p+"find", a.relay("GET", "find"))
	m.HandleFunc("GET "+p+"read", a.relay("GET", "read"))
	m.HandleFunc("POST "+p+"capture", a.relay("POST", "capture"))
	m.HandleFunc("POST "+p+"ask", a.relay("POST", "ask"))
	m.HandleFunc("GET "+p+"ask", a.relay("GET", "ask"))
	m.HandleFunc("GET "+p+"shell.js", asset("text/javascript; charset=utf-8", shellJS))
	m.HandleFunc("GET "+p+"theme.css", asset("text/css; charset=utf-8", themeCSS))
	if a.Native != nil {
		a.mountNative(m, p)
	}
	return m
}

// ShellJS and ThemeCSS serve the switcher and the shared colours.
func ShellJS() http.HandlerFunc  { return asset("text/javascript; charset=utf-8", shellJS) }
func ThemeCSS() http.HandlerFunc { return asset("text/css; charset=utf-8", themeCSS) }

func asset(kind string, body []byte) http.HandlerFunc {
	sum := sha256.Sum256(body)
	tag := `"` + hex.EncodeToString(sum[:8]) + `"`
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", kind)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", tag)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	}
}

// --- Signing in -------------------------------------------------------------
//
// The browser goes to the hub with a hash of a secret it keeps in a cookie, and
// comes back with a code. Only the tool, which gets the cookie as well, can turn
// the code into a session.

func (a *App) signIn(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	fresh, quietly := q.Get("fresh") != "", q.Get("quiet") != ""
	next := cleanPath(q.Get("next"), a.Base+"/")
	if c, err := r.Cookie(wantedCookie); err == nil && !fresh && next == a.Base+"/" {
		b, _ := unb64(c.Value)
		next = cleanPath(string(b), next)
	}
	if !a.reachable(0) {
		if quietly {
			http.Redirect(w, r, next, http.StatusSeeOther)
			return
		}
		a.fallBack(w, r, next)
		return
	}
	state, secret := random(12), random(32)
	if q.Get("again") != "" {
		state = again + state
	}
	if quietly {
		state = quiet + state
	}
	// Those nobody came back for go before they make the request too long.
	var left []*http.Cookie
	for _, c := range r.Cookies() {
		if strings.HasPrefix(c.Name, signInCookie) {
			left = append(left, c)
		}
	}
	if len(left) >= maxSignIns {
		for _, c := range left {
			http.SetCookie(w, &http.Cookie{Name: c.Name, Path: a.Base + "/deck/", MaxAge: -1, HttpOnly: true, Secure: a.secure(), SameSite: http.SameSiteLaxMode})
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name: signInCookie + state, Value: secret + "." + b64([]byte(next)), Path: a.Base + "/deck/",
		MaxAge: int(signInWindow / time.Second), HttpOnly: true, Secure: a.secure(), SameSite: http.SameSiteLaxMode,
	})
	to := url.Values{"app": {a.ID}, "state": {state}, "challenge": {Challenge(secret)}}
	if fresh {
		to.Set("fresh", "1")
	}
	if quietly {
		to.Set("quiet", "1")
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, a.Hub+"/connect?"+to.Encode(), http.StatusSeeOther)
}

const (
	signInCookie = "deck_signin_" // and the state: what a sign-in under way needs to end here
	maxSignIns   = 16
)

// again marks the state of a second try, which is the last one: a browser that
// keeps no cookies would go round in circles.
const again = "again-"

// quiet marks the state of a sign-in nobody asked for: a browser that the tool let
// in by its own, older way passes by Deck to have the switcher too. Whatever comes
// of it, it ends at the page it came from, never at one to sign in.
const quiet = "quiet-"

func (a *App) callback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	q := r.URL.Query()
	quietly := strings.HasPrefix(q.Get("state"), quiet)
	fail := func(next string) {
		if quietly {
			http.Redirect(w, r, next, http.StatusSeeOther)
			return
		}
		a.fallBack(w, r, next)
	}
	retry := func(next string) {
		if quietly {
			fail(next)
			return
		}
		if strings.HasPrefix(q.Get("state"), again) {
			http.Error(w, "登录没有完成。请允许这个网站保存 Cookie，再重新打开页面。", http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, a.SignInPath(next)+"&again=1", http.StatusSeeOther)
	}
	name := signInCookie + q.Get("state")
	c, err := r.Cookie(name)
	if err != nil { // reloaded, or opened in another browser
		retry(a.Base + "/")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: name, Path: a.Base + "/deck/", MaxAge: -1, HttpOnly: true, Secure: a.secure(), SameSite: http.SameSiteLaxMode})
	secret, back, _ := strings.Cut(c.Value, ".")
	b, _ := unb64(back)
	next := cleanPath(string(b), a.Base+"/")
	if quietly && q.Get("code") == "" { // nobody is signed in to Deck there
		fail(next)
		return
	}
	var out struct {
		Token string `json:"token"`
	}
	body, _ := json.Marshal(map[string]string{"app": a.ID, "code": q.Get("code"), "secret": secret})
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := a.call(ctx, "POST", "exchange", "", bytes.NewReader(body), &out); err != nil {
		var status statusError
		if errors.As(err, &status) && status == http.StatusForbidden { // the code was used, by an answer that got lost
			retry(next)
			return
		}
		fail(next)
		return
	}
	s := a.verify("s", out.Token)
	if s == nil { // made with a new key a moment ago
		a.mu.Lock()
		a.upAt = time.Time{}
		a.mu.Unlock()
		s = a.verify("s", out.Token)
	}
	if s == nil {
		fail(next)
		return
	}
	a.mu.Lock()
	a.remember(s.ID).at = time.Now()
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{
		Name: a.cookie(), Value: out.Token, Path: a.path(), MaxAge: int(time.Until(s.Expires) / time.Second),
		HttpOnly: true, Secure: a.secure(), SameSite: http.SameSiteLaxMode,
	})
	for _, name := range []string{wantedCookie, leftCookie} {
		if _, err := r.Cookie(name); err == nil {
			http.SetCookie(w, &http.Cookie{Name: name, Path: a.Base + "/deck/", MaxAge: -1, HttpOnly: true, Secure: a.secure(), SameSite: http.SameSiteLaxMode})
		}
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// signOut ends the session in this tool; the other tools and Deck stay signed in.
func (a *App) signOut(w http.ResponseWriter, r *http.Request) {
	if !a.sameOrigin(r) {
		http.Error(w, "请求来源不匹配", http.StatusForbidden)
		return
	}
	a.ClearSession(w)
	w.WriteHeader(http.StatusNoContent)
}

// ClearSession removes the session cookie, for the tool's own way to sign out.
func (a *App) ClearSession(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: a.cookie(), Path: a.path(), MaxAge: -1, HttpOnly: true, Secure: a.secure(), SameSite: http.SameSiteLaxMode})
	http.SetCookie(w, &http.Cookie{Name: leftCookie, Value: "1", Path: a.Base + "/deck/", MaxAge: int(leftWindow / time.Second), HttpOnly: true, Secure: a.secure(), SameSite: http.SameSiteLaxMode})
}

// leftCookie remembers that somebody signed out here: only they sign in again.
const leftCookie = "deck_left"

// wantedCookie keeps, for a while, the page somebody was on the way to when Deck
// could not be reached. The next sign-in that names no page of its own goes there.
const wantedCookie = "deck_wanted"

func (a *App) fallBack(w http.ResponseWriter, r *http.Request, next string) {
	w.Header().Set("Cache-Control", "no-store")
	if a.Local != "" {
		http.SetCookie(w, &http.Cookie{
			Name: wantedCookie, Value: b64([]byte(next)), Path: a.Base + "/deck/",
			MaxAge: int(wantedWindow / time.Second), HttpOnly: true, Secure: a.secure(), SameSite: http.SameSiteLaxMode,
		})
		http.Redirect(w, r, a.Local, http.StatusSeeOther)
		return
	}
	http.Error(w, "连不上 Deck，暂时不能登录。请稍后再试。", http.StatusBadGateway)
}

// Challenge is what the hub gets to see of the secret.
func Challenge(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return b64(h[:])
}

// revoked asks the hub, about once a minute, whether the browser was signed out
// there. The page in use does not wait for the answer. After a restart or a long
// silence nobody knows, and every request waits, so that a browser signed out
// meanwhile does not get in once more. A hub that cannot be reached changes
// nothing: the token has its own end.
func (a *App) revoked(id, token string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.known[id]
	if c == nil {
		c = a.remember(id)
	}
	if c.done == nil && time.Since(c.at) > recheck {
		done := make(chan struct{})
		c.done = done
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), patience)
			defer cancel()
			err := a.call(ctx, "GET", "session", token, nil, nil)
			a.mu.Lock()
			defer a.mu.Unlock()
			var status statusError
			if err == nil {
				c.revoked = false
			} else if errors.As(err, &status) && status == http.StatusUnauthorized {
				c.revoked = true
			}
			c.at, c.done = time.Now(), nil
			close(done)
		}()
	}
	if done := c.done; done != nil && time.Since(c.at) > 2*recheck {
		a.mu.Unlock()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		a.mu.Lock()
	}
	return c.revoked
}

// remember is called with the lock held.
func (a *App) remember(id string) *check {
	if a.known == nil {
		a.known = map[string]*check{}
	}
	for k, c := range a.known {
		if time.Since(c.at) > 24*time.Hour && c.done == nil {
			delete(a.known, k)
		}
	}
	c := &check{}
	a.known[id] = c
	return c
}

// --- What the hub asks for ----------------------------------------------------

func (a *App) forHub(kind string, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || a.verify(kind, token) == nil {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}
}

func (a *App) summary(w http.ResponseWriter, r *http.Request) {
	out := struct {
		Summary
		Version  string    `json:"version"`
		Takes    []Take    `json:"takes,omitempty"`
		Packages []Package `json:"packages,omitempty"`
	}{Version: a.Version, Takes: a.Takes}
	if a.Packages != nil {
		out.Packages = a.Packages(r.Context())
	}
	if a.Summary != nil {
		s, err := a.Summary(r.Context())
		if err != nil {
			reply(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		out.Summary = s
	}
	reply(w, http.StatusOK, out)
}

func (a *App) search(w http.ResponseWriter, r *http.Request) {
	hits := []Hit{}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" && a.Search != nil {
		found, err := a.Search(r.Context(), q)
		if err != nil {
			reply(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		hits = append(hits, found...)
	}
	reply(w, http.StatusOK, map[string]any{"hits": hits})
}

// MaxDays is how many lines Deck takes of what a tool says about some days.
const MaxDays = 200

func (a *App) days(w http.ResponseWriter, r *http.Request) {
	from, e1 := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64)
	until, e2 := strconv.ParseInt(r.URL.Query().Get("until"), 10, 64)
	if a.Days == nil || e1 != nil || e2 != nil || until <= from {
		http.NotFound(w, r)
		return
	}
	lines, err := a.Days(r.Context(), time.Unix(from, 0), time.Unix(until, 0))
	if err != nil {
		reply(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	reply(w, http.StatusOK, map[string]any{"lines": append([]Hit{}, lines[:min(len(lines), MaxDays)]...)})
}

// MaxNow is how many lines Deck takes of what a tool holds at the moment.
const MaxNow = 40

func (a *App) now(w http.ResponseWriter, r *http.Request) {
	if a.Now == nil {
		http.NotFound(w, r)
		return
	}
	lines, err := a.Now(r.Context())
	if err != nil {
		reply(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	reply(w, http.StatusOK, map[string]any{"lines": append([]Hit{}, lines[:min(len(lines), MaxNow)]...)})
}

func (a *App) act(w http.ResponseWriter, r *http.Request) {
	var req struct{ Item, Action string }
	if err := json.NewDecoder(io.LimitReader(r.Body, maxBody)).Decode(&req); err != nil || req.Item == "" || req.Action == "" || a.Act == nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "这件事要到工具里处理"})
		return
	}
	done, err := a.Act(r.Context(), req.Item, req.Action)
	if err != nil {
		reply(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	reply(w, http.StatusOK, done)
}

// relay passes a request of the switcher on to the hub, so the page only ever
// talks to its own origin.
func (a *App) relay(method, name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		_, token := a.session(r)
		if token == "" {
			_, err := r.Cookie(leftCookie)
			reply(w, http.StatusUnauthorized, map[string]any{"error": "没有经 Deck 登录", "join": err != nil})
			return
		}
		if method != "GET" && !a.sameOrigin(r) {
			reply(w, http.StatusForbidden, map[string]string{"error": "请求来源不匹配"})
			return
		}
		var body io.Reader
		if method != "GET" {
			body = io.LimitReader(r.Body, maxBody)
		}
		if r.URL.RawQuery != "" {
			name := name + "?" + r.URL.RawQuery
			a.pass(w, r, method, name, token, body)
			return
		}
		a.pass(w, r, method, name, token, body)
	}
}

func (a *App) pass(w http.ResponseWriter, r *http.Request, method, name, token string, body io.Reader) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	res, err := a.do(ctx, method, name, token, body)
	if err != nil {
		reply(w, http.StatusBadGateway, map[string]string{"error": "连不上 Deck"})
		return
	}
	defer res.Body.Close()
	w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
	w.WriteHeader(res.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(res.Body, maxBody))
}

// --- Talking to the hub -------------------------------------------------------

type statusError int

func (e statusError) Error() string { return fmt.Sprintf("deck answered %d", int(e)) }

// Client makes requests to the public names of the suite. With dial set it
// connects there instead of where the name points, and still checks the name.
func Client(dial string) *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second}
	t := &http.Transport{
		TLSHandshakeTimeout: 10 * time.Second, IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: 4,
		ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	}
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dial != "" {
			addr = dial
		}
		return d.DialContext(ctx, network, addr)
	}
	return &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (a *App) start() {
	a.once.Do(func() {
		a.client = Client(a.Dial)
		if a.KeyFile != "" {
			b, _ := os.ReadFile(a.KeyFile)
			if key, _ := unb64(string(b)); len(key) == ed25519.PublicKeySize {
				a.key = key
			}
		}
	})
}

func (a *App) do(ctx context.Context, method, name, token string, body io.Reader) (*http.Response, error) {
	a.start()
	req, err := http.NewRequestWithContext(ctx, method, a.Hub+"/api/apps/"+name, body)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return a.client.Do(req)
}

func (a *App) call(ctx context.Context, method, name, token string, body io.Reader, out any) error {
	res, err := a.do(ctx, method, name, token, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 != 2 {
		return statusError(res.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, maxBody)).Decode(out)
}

// reachable reports whether Deck answers, and gets its key on the way. All who
// want to know at the same time share one request. keep is how old a good answer
// may be; a bad one is good for two seconds.
func (a *App) reachable(keep time.Duration) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.asking == nil {
		if !a.up {
			keep = 2 * time.Second
		}
		if time.Since(a.upAt) < keep {
			return a.up
		}
		done := make(chan struct{})
		a.asking = done
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), patience)
			defer cancel()
			err := a.fetchKey(ctx)
			a.mu.Lock()
			defer a.mu.Unlock()
			a.up, a.upAt, a.asking = err == nil, time.Now(), nil
			close(done)
		}()
	}
	done := a.asking
	a.mu.Unlock()
	<-done
	a.mu.Lock()
	return a.up
}

func (a *App) fetchKey(ctx context.Context) error {
	var out struct {
		Key []byte `json:"key"`
	}
	if err := a.call(ctx, "GET", "key", "", nil, &out); err != nil {
		return err
	}
	if len(out.Key) != ed25519.PublicKeySize {
		return errors.New("deck sent no key")
	}
	a.mu.Lock()
	changed := !bytes.Equal(a.key, out.Key)
	a.key = out.Key
	a.mu.Unlock()
	if changed && a.KeyFile != "" {
		// Without the file everything works until a restart while Deck is away.
		if os.WriteFile(a.KeyFile+".new", []byte(b64(out.Key)), 0o600) == nil {
			_ = os.Rename(a.KeyFile+".new", a.KeyFile)
		}
	}
	return nil
}

// verify asks for the hub's key when a token does not match the one it has.
func (a *App) verify(kind, token string) *Session {
	a.start()
	if s := Verify(a.hubKey(), kind, a.ID, token); s != nil || expired(token) {
		return s
	}
	a.reachable(10 * time.Second) // whoever makes tokens up must not keep us asking
	return Verify(a.hubKey(), kind, a.ID, token)
}

func (a *App) hubKey() ed25519.PublicKey {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.key
}

// expired reports whether a token is past its end or no token at all, whatever
// its signature: no new key can help it.
func expired(token string) bool {
	p, _, _ := strings.Cut(token, ".")
	b, err := unb64(p)
	var c claims
	return err != nil || json.Unmarshal(b, &c) != nil || time.Now().Unix() >= c.Expires
}

// --- Small things ---------------------------------------------------------------

func (a *App) secure() bool { return strings.HasPrefix(a.Origin, "https://") }

func (a *App) path() string {
	if a.Base == "" {
		return "/"
	}
	return a.Base
}

// cookie has the __Host- prefix where it can, so that no neighbouring name can
// plant one. Tools mounted below a path share a host and are told apart by name.
func (a *App) cookie() string {
	if a.secure() && a.Base == "" {
		return "__Host-deck_" + a.ID
	}
	return "deck_" + a.ID
}

func (a *App) sameOrigin(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Origin"), a.Origin)
}

// cleanPath keeps a path within the site: no scheme, no other host.
func cleanPath(p, otherwise string) string {
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.ContainsAny(p, "\\\r\n\t") {
		return otherwise
	}
	u, err := url.Parse(p)
	if err != nil || u.Host != "" || u.Scheme != "" {
		return otherwise
	}
	return p
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func random(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b64(b)
}

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func b64(b []byte) string            { return base64.RawURLEncoding.EncodeToString(b) }
func unb64(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }
