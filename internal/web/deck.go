package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"qswitch/internal/app"
	"qswitch/internal/buildinfo"
	"qswitch/internal/config"
	"qswitch/internal/deckkit"
	"qswitch/internal/quota"
)

// Deck is the home of the suite this page belongs to. With a [deck] hub in the
// configuration, a browser that is signed in there gets in here without the
// page login, which stays as the way in while Deck cannot be reached. That
// takes a page login to fall back to, and a request that arrives at the address
// Deck knows: the loopback listener asks nobody to sign in, and the instances
// behind the gateway trust their own token instead of a browser.
type deckLink struct {
	*deckkit.App
	routes http.Handler
}

const (
	deckID    = "qswitch"
	deckPath  = "/deck/"
	themePath = deckPath + "theme.css"
)

func (s *Server) openDeck(cfg config.Deck) {
	d, err := newDeck(cfg)
	if err != nil {
		// The page login still works; a typo here must not take the page down.
		s.logf("deck: %v", err)
	}
	if d == nil {
		return
	}
	d.Summary, d.Search, d.Days, d.Now = s.deckSummary, s.deckSearch, s.deckDays, s.deckNow
	if s.App.DataDir != "" {
		// Only the public key. The line to Deck may be slow or down at a
		// restart, which must not sign anybody out.
		d.KeyFile = filepath.Join(s.App.DataDir, "deck.key")
	}
	s.deck = d
	if c, err := s.credentials(); err == nil && c == nil {
		s.logf("deck: not in use until a page login is set (qswitch web)")
	}
}

func newDeck(cfg config.Deck) (*deckLink, error) {
	hub := strings.TrimRight(strings.TrimSpace(cfg.Hub), "/")
	if hub == "" {
		return nil, nil
	}
	if u, err := publicURL(hub); err != nil || u.Path != "" {
		return nil, errors.New("hub must be the origin of Deck, like https://deck.example.com")
	}
	page := strings.TrimSpace(cfg.URL)
	if page == "" {
		page = hub + "/qswitch/"
	}
	u, err := publicURL(page)
	if err != nil {
		return nil, errors.New("url must be the address of this page, like https://deck.example.com/qswitch/")
	}
	base := cleanPrefix(u.Path)
	d := &deckLink{App: &deckkit.App{
		ID: deckID, Origin: u.Scheme + "://" + u.Host, Base: base, Hub: hub,
		Dial: strings.TrimSpace(cfg.Dial), Local: base + "/login", Version: buildinfo.Version,
	}}
	d.routes = d.Handler()
	return d, nil
}

// publicURL reads an address browsers use. Sessions travel over it, so plain
// HTTP is for a trial on one machine only.
func publicURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, err
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		u.Scheme != "https" && (u.Scheme != "http" || !loopbackHost(u.Host)) {
		return nil, errors.New("not a public address")
	}
	return u, nil
}

// deckFor returns the connection to Deck if this request can use it.
func (s *Server) deckFor(r *http.Request) *deckLink {
	x := externalOf(r)
	if s.deck == nil || x.prefix != s.deck.Base || !strings.EqualFold(x.scheme+"://"+x.host, s.deck.Origin) {
		return nil
	}
	if _, need := s.loginRequired(r); !need {
		return nil
	}
	return s.deck
}

func (s *Server) deckSessionOK(r *http.Request) bool {
	d := s.deckFor(r)
	return d != nil && d.Session(r) != nil
}

// publicDeckRequest names what is served before the login: the shared colours,
// which the login page uses too, and the routes of the kit, each of which
// checks for itself who is asking.
func (s *Server) publicDeckRequest(r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, deckPath) {
		return false
	}
	return r.URL.Path == themePath && (r.Method == http.MethodGet || r.Method == http.MethodHead) || s.deckFor(r) != nil
}

func (s *Server) deckRoutes(w http.ResponseWriter, r *http.Request) {
	d := s.deckFor(r)
	read := r.Method != http.MethodPost
	switch {
	case read && r.URL.Path == themePath:
		serveVersioned(w, r, styleKind, themeCSS())
	case d != nil && read && r.URL.Path == shellPath:
		serveVersioned(w, r, scriptKind, shellJS())
	case d != nil:
		// The proxy takes the mount point off the path; the kit expects it.
		u := *r.URL
		u.Path, u.RawPath = d.Base+u.Path, ""
		mounted := *r
		mounted.URL = &u
		d.routes.ServeHTTP(w, &mounted)
	default:
		http.NotFound(w, r)
	}
}

func themeLink(x external) string {
	return `<link rel="stylesheet" href="` + versionedURL(x, themePath, themeCSS()) + `">`
}

// withSwitcher turns the name of the page into the button that opens the
// switcher. The page itself reads from that mark that it signs in through Deck.
func withSwitcher(page string, x external) string {
	page = strings.Replace(page, `id="brand" href="#" aria-label="qswitch 首页"`, `id="brand" href="#" data-deck aria-label="qswitch，切换工具"`, 1)
	return strings.Replace(page, "</head>", `<script src="`+versionedURL(x, shellPath, shellJS())+`" data-app="`+deckID+`" data-k defer></script>
  </head>`, 1)
}

// --- What Deck shows ------------------------------------------------------------

// deckEnvironment is one machine as the control plane last heard from it.
type deckEnvironment struct {
	app.Environment
	fresh bool
	tools []app.ToolView
}

// deckEnvironments reads the stored reports, like the page does, and never
// contacts a node. A broken or missing report only leaves its machine empty.
// Without a directory this instance is the only machine.
func (s *Server) deckEnvironments() ([]deckEnvironment, error) {
	items, err := s.App.Environments()
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		own := s.App.Overview()
		return []deckEnvironment{{app.Environment{ID: own.Instance.ID, Name: own.Instance.Name}, true, own.Tools}}, nil
	}
	out := make([]deckEnvironment, 0, len(items))
	for _, item := range items {
		env := deckEnvironment{Environment: item}
		if snapshot, err := s.App.ReportSnapshot(item.ID); err == nil && snapshot.Overview != nil {
			env.fresh, env.tools = !snapshot.Stale, snapshot.Overview.Tools
		}
		out = append(out, env)
	}
	return out, nil
}

// Short enough for the one line Deck has.
var deckToolNames = map[string]string{
	"codex": "Codex", "grok": "Grok", "cursor": "Cursor", "grokbot": "Grok Bot", "devin": "Devin",
	"zcode": "ZCode", "kimi": "Kimi", "claude": "Claude", "antigravity": "Antigravity",
}

func deckToolName(tool string) string {
	if name := deckToolNames[tool]; name != "" {
		return name
	}
	return tool
}

// deckAccountLabel is the name the page lists the account by.
func deckAccountLabel(ac app.AccountView) string {
	label := ac.Email
	if ac.Tool == "kimi" {
		label = firstOf(ac.Phone, ac.DisplayName, ac.Email)
	}
	return firstOf(label, ac.DisplayName, ac.Phone, "未提供账号名称")
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// deckBest finds the account that keeps a tool going the longest on one
// machine: the current one, or one qswitch can switch to. Quota of different
// accounts or machines is never added up. It returns nil when that cannot be
// told, because an account that could still have some was not confirmed lately.
func deckBest(tool app.ToolView) *app.AccountView {
	var best *app.AccountView
	unsure := false
	for i := range tool.Accounts {
		ac := &tool.Accounts[i]
		if !deckUsable(tool, ac) {
			continue
		}
		switch class := quota.Class(ac.Class); {
		case class == quota.Expired || class == quota.SubscriptionRequired:
		case ac.QuotaStale || ac.RemainingPct == nil:
			unsure = true
		case best == nil || deckLeft(ac) > deckLeft(best) || class != quota.Exhausted && best.Class == string(quota.Exhausted):
			best = ac
		}
	}
	if unsure && (best == nil || best.Class == string(quota.Exhausted)) {
		return nil
	}
	return best
}

// deckUsable tells whether a tool can run on this account: it is the current
// one, or one qswitch can switch to.
func deckUsable(tool app.ToolView, ac *app.AccountView) bool {
	return !ac.Desktop && (ac.Live || tool.Switchable && !ac.Incomplete)
}

// deckSince is when an account ran out or lost its login. An instance that
// does not report it yet leaves the time of its last reading.
func deckSince(ac *app.AccountView) int64 {
	if ac.ClassSince > 0 {
		return ac.ClassSince
	}
	return ac.LastQuotaAt
}

// deckOutSince is when the last account of a tool ran out: until then the tool
// went on working.
func deckOutSince(tool app.ToolView) int64 {
	var at int64
	for i := range tool.Accounts {
		if ac := &tool.Accounts[i]; deckUsable(tool, ac) && ac.Class == string(quota.Exhausted) {
			at = max(at, deckSince(ac))
		}
	}
	return at
}

// deckLeft matches the page, which rounds the used part down.
func deckLeft(ac *app.AccountView) int { return int(math.Ceil(*ac.RemainingPct)) }

// deckSummary puts the tool that is closest to its limit into the status line.
// Two things wait for the owner: an account that has to sign in again, and a
// tool with nothing left to switch to. A machine that stopped reporting is left
// out, since nothing can be done about it on the page either.
func (s *Server) deckSummary(context.Context) (deckkit.Summary, error) {
	envs, err := s.deckEnvironments()
	if err != nil {
		return deckkit.Summary{}, err
	}
	now := time.Unix(s.App.ReportServerTime(), 0)
	var out deckkit.Summary
	var lowest *app.AccountView
	var lowestTool string
	fresh := false
	for _, env := range envs {
		if !env.fresh {
			continue
		}
		fresh = true
		for _, tool := range env.tools {
			name := deckToolName(tool.Tool)
			// Sessions are open on that machine: they are what is held up.
			inUse := tool.Busy && !tool.BlockersUnavailable
			for _, ac := range tool.Accounts {
				if ac.Class != string(quota.Expired) || ac.Derived || ac.Desktop {
					continue
				}
				out.Items = append(out.Items, deckkit.Item{
					ID: "login:" + env.ID + ":" + tool.Tool + ":" + ac.StableID, Title: "重新登录 " + name + " 账号",
					Detail: deckAccountLabel(ac) + " · " + env.Name, URL: s.deckPage(env.ID, tool.Tool, ac.StableID), At: deckSince(&ac),
					Urgent: ac.Live && inUse,
				})
			}
			best := deckBest(tool)
			if best == nil {
				continue
			}
			if lowest == nil || deckLeft(best) < deckLeft(lowest) || best.Class == string(quota.Exhausted) && lowest.Class != best.Class {
				lowest, lowestTool = best, name
			}
			if best.Class == string(quota.Exhausted) && tool.Switchable {
				out.Items = append(out.Items, deckkit.Item{
					ID: "exhausted:" + env.ID + ":" + tool.Tool, Title: name + " 额度用尽，没有可切换的账号",
					Detail: strings.Join(append([]string{env.Name}, deckRecovery(tool, now)...), " · "),
					URL:    s.deckPage(env.ID, tool.Tool, ""), At: deckOutSince(tool),
					Urgent: inUse,
				})
			}
		}
	}
	out.Badge = len(out.Items)
	slices.SortStableFunc(out.Items, func(a, b deckkit.Item) int {
		switch {
		case a.Urgent == b.Urgent:
			return 0
		case a.Urgent:
			return -1
		}
		return 1
	})
	switch {
	case !fresh:
		out.Status, out.Tone = "没有新的状态上报", "warn"
	case lowest == nil:
		out.Status = "暂无额度记录"
	case lowest.Class == string(quota.Exhausted):
		out.Status, out.Tone = lowestTool+" 已用尽", "warn"
	case deckLeft(lowest) >= 100:
		out.Status = "额度充足"
	default:
		out.Status = fmt.Sprintf("%s 剩%d%%", lowestTool, deckLeft(lowest))
		// The page calls the same accounts nearly used up.
		if lowest.Class == string(quota.Soft) {
			out.Tone = "warn"
		}
	}
	return out, nil
}

// deckRecovery says when the first exhausted account comes back. It is a span,
// not a time of day: the reader may live in another time zone than this host.
func deckRecovery(tool app.ToolView, now time.Time) []string {
	var first int64
	for _, ac := range tool.Accounts {
		if ac.Class == string(quota.Exhausted) && ac.ResetsAt > now.Unix() && (first == 0 || ac.ResetsAt < first) {
			first = ac.ResetsAt
		}
	}
	if first == 0 {
		return nil
	}
	return []string{deckAfter(first, now) + "恢复"}
}

func deckAfter(at int64, now time.Time) string {
	left := time.Unix(at, 0).Sub(now)
	switch {
	case left < time.Hour:
		return fmt.Sprintf("约 %d 分钟后", int(math.Ceil(left.Minutes())))
	case left < 48*time.Hour:
		return fmt.Sprintf("约 %d 小时后", int(math.Round(left.Hours())))
	}
	return fmt.Sprintf("约 %d 天后", int(math.Round(left.Hours()/24)))
}

// deckNow lists the accounts of every machine with what is left of their quota,
// those in use first, then those with the least left.
func (s *Server) deckNow(context.Context) ([]deckkit.Hit, error) {
	envs, err := s.deckEnvironments()
	if err != nil {
		return nil, err
	}
	now := time.Unix(s.App.ReportServerTime(), 0)
	type line struct {
		deckkit.Hit
		live bool
		left int
	}
	var lines []line
	var silent []deckkit.Hit
	for _, env := range envs {
		if !env.fresh {
			silent = append(silent, deckkit.Hit{Title: env.Name, Detail: "没有新的状态上报", Kind: "环境", URL: s.deckPage(env.ID, "", "")})
			continue
		}
		for _, tool := range env.tools {
			for i := range tool.Accounts {
				ac := &tool.Accounts[i]
				l := line{live: ac.Live, left: 101}
				parts := []string{deckToolName(tool.Tool), env.Name}
				if ac.Live {
					parts = append(parts, "正在用")
				}
				switch {
				case ac.Class == string(quota.Expired):
					parts = append(parts, "要重新登录")
				case ac.Class == string(quota.SubscriptionRequired):
					parts = append(parts, "需要订阅")
				case ac.RemainingPct == nil:
					parts = append(parts, "剩多少不清楚")
				case ac.QuotaStale:
					parts = append(parts, "额度记录已过期，当前余量未知")
				default:
					l.left = deckLeft(ac)
					parts = append(parts, fmt.Sprintf("剩 %d%%", l.left))
					if ac.ResetsAt > now.Unix() {
						parts = append(parts, deckAfter(ac.ResetsAt, now)+"恢复")
					}
				}
				l.Hit = deckkit.Hit{Title: deckAccountLabel(*ac), Detail: strings.Join(parts, " · "), Kind: "账号", URL: s.deckPage(env.ID, tool.Tool, ac.StableID), At: ac.LastQuotaAt}
				lines = append(lines, l)
			}
		}
	}
	slices.SortStableFunc(lines, func(a, b line) int {
		if a.live != b.live {
			if a.live {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.left, b.left)
	})
	hits := silent
	for _, l := range lines {
		hits = append(hits, l.Hit)
	}
	return hits[:min(len(hits), deckkit.MaxNow)], nil
}

// deckSearch finds machines by name and accounts by the name the page shows. A
// word may also name the tool or the machine, but not alone the machine: that
// would list all it has.
func (s *Server) deckSearch(_ context.Context, query string) ([]deckkit.Hit, error) {
	envs, err := s.deckEnvironments()
	if err != nil {
		return nil, err
	}
	words := strings.Fields(strings.ToLower(query))
	var machines, accounts []deckkit.Hit
	for _, env := range envs {
		machine := strings.ToLower(env.Name)
		if containsAll(machine, words) {
			machines = append(machines, deckkit.Hit{Title: env.Name, Kind: "环境", URL: s.deckPage(env.ID, "", "")})
		}
		for _, tool := range env.tools {
			for _, ac := range tool.Accounts {
				label := deckAccountLabel(ac)
				own := strings.ToLower(label + " " + tool.Tool + " " + deckToolName(tool.Tool))
				if !containsAny(own, words) || !containsAll(own+" "+machine, words) {
					continue
				}
				accounts = append(accounts, deckkit.Hit{
					Title: label, Detail: deckToolName(tool.Tool) + " · " + env.Name, Kind: "账号", URL: s.deckPage(env.ID, tool.Tool, ac.StableID),
				})
			}
		}
	}
	hits := append(machines, accounts...)
	return hits[:min(len(hits), 10)], nil
}

func containsAll(text string, words []string) bool {
	for _, w := range words {
		if !strings.Contains(text, w) {
			return false
		}
	}
	return true
}

func containsAny(text string, words []string) bool {
	for _, w := range words {
		if strings.Contains(text, w) {
			return true
		}
	}
	return false
}

// deckPage is the address of a machine, of a tool on it, or of one account. The
// account stays in the fragment, which no proxy on the way writes to its log.
func (s *Server) deckPage(env, tool, account string) string {
	u := url.URL{Path: s.deck.Base + "/", RawQuery: url.Values{"env": {env}}.Encode(), Fragment: tool}
	if account != "" {
		u.Fragment += "/" + account
	}
	return u.String()
}
