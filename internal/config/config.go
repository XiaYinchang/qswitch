package config

import (
	"fmt"
	"os"
	"strings"
	"time"

	"qswitch/internal/livefile"

	toml "github.com/pelletier/go-toml/v2"
)

const (
	HTTPIntervalFloor = 2 * time.Minute
	DefaultHTTPMin    = 5 * time.Minute
	DefaultHTTPMax    = 15 * time.Minute
	IdleQuotaInterval = 30 * time.Minute
	QuotaRetryMin     = 2 * time.Minute
	QuotaRetryMax     = 15 * time.Minute
	QuotaLogRetention = 30 * 24 * time.Hour
	DefaultETADivisor = 6.0
	DefaultJitter     = 2 * time.Minute
	DefaultBackoff    = 2 * time.Hour
	DefaultIdleGrace  = 30 * time.Second
	DefaultWriteback  = 60 * time.Second
	DefaultCursorPoll = 20 * time.Second
	// ChatGPT/Codex windows can reset before the advertised time.
	DefaultCodexRecover = 30 * time.Minute
	// A refresh of every account reuses a result at most this old instead of
	// asking the provider again.
	ManualRefreshSpacing = time.Minute
	// An exhausted account is re-checked this long after its advertised reset,
	// leaving room for clock skew between the provider and this host.
	ResetGrace = 10 * time.Second
)

type Config struct {
	Instance    Instance  `toml:"instance"`
	General     General   `toml:"general"`
	Quota       Quota     `toml:"quota"`
	Notify      Notify    `toml:"notify"`
	Codex       Tool      `toml:"codex"`
	Grok        Tool      `toml:"grok"`
	Cursor      Tool      `toml:"cursor"`
	Devin       Tool      `toml:"devin"`
	ZCode       Tool      `toml:"zcode"`
	Kimi        Tool      `toml:"kimi"`
	Claude      Tool      `toml:"claude"`
	Antigravity Tool      `toml:"antigravity"`
	Web         Web       `toml:"web"`
	Deck        Deck      `toml:"deck"`
	Reporting   Reporting `toml:"reporting"`
}

type Instance struct {
	Name string `toml:"name"`
}

type General struct {
	AutoSwitch      bool   `toml:"auto_switch"`
	IdleGrace       string `toml:"idle_grace"`
	WritebackWindow string `toml:"writeback_window"`
}

type Quota struct {
	IntervalMin       string  `toml:"interval_min"`
	IntervalMax       string  `toml:"interval_max"`
	ETAChecks         float64 `toml:"eta_checks"`
	Jitter            string  `toml:"jitter"`
	ProbeIdleAccounts bool    `toml:"probe_idle_accounts"`
	HTTPBackoff       string  `toml:"http_backoff"`
}

type Notify struct {
	Enabled bool `toml:"enabled"`
}

type Tool struct {
	Enabled bool `toml:"enabled"`
}

type Web struct {
	Enabled bool   `toml:"enabled"`
	Addr    string `toml:"addr"`
	// Token gates every request when the listener is not on loopback.
	// Required for a public bind; ignored on loopback.
	Token string `toml:"token"`
}

// Deck lets a browser that is signed in to Deck, the home of the suite, into
// the page without another login. Only the instance that serves the unified
// login has a use for it; the others are reached through the gateway with a
// token of their own and never see a browser session.
type Deck struct {
	// Hub is Deck's origin, "https://deck.example.com". Empty means no Deck.
	Hub string `toml:"hub"`
	// URL is this page as browsers see it. Default: <hub>/qswitch/.
	URL string `toml:"url"`
	// Dial connects to Deck here instead of looking its name up.
	Dial string `toml:"dial"`
}

// Reporting identifies the control-plane entrance and this node's dedicated
// write-only report credential. Timing is a protocol default, not a setting.
type Reporting struct {
	URL   string `toml:"url"`
	Token string `toml:"token"`
}

const DefaultWebAddr = "127.0.0.1:7432"

func Default() Config {
	return Config{
		General: General{
			AutoSwitch:      true,
			IdleGrace:       "30s",
			WritebackWindow: "60s",
		},
		Quota: Quota{
			IntervalMin:       "5m",
			IntervalMax:       "15m",
			ETAChecks:         DefaultETADivisor,
			Jitter:            "2m",
			ProbeIdleAccounts: true,
			HTTPBackoff:       "2h",
		},
		Notify:      Notify{Enabled: true},
		Codex:       Tool{Enabled: true},
		Grok:        Tool{Enabled: true},
		Cursor:      Tool{Enabled: true},
		Devin:       Tool{Enabled: true},
		ZCode:       Tool{Enabled: true},
		Kimi:        Tool{Enabled: true},
		Claude:      Tool{Enabled: true},
		Antigravity: Tool{Enabled: true},
		Web:         Web{Enabled: true, Addr: DefaultWebAddr},
	}
}

func (c Config) IdleGrace() time.Duration { return parseDur(c.General.IdleGrace, DefaultIdleGrace) }
func (c Config) Writeback() time.Duration {
	return parseDur(c.General.WritebackWindow, DefaultWriteback)
}
func (c Config) IntervalMin() time.Duration {
	d := parseDur(c.Quota.IntervalMin, DefaultHTTPMin)
	if d < HTTPIntervalFloor {
		return HTTPIntervalFloor
	}
	return d
}

func (c Config) IntervalMax() time.Duration {
	d := parseDur(c.Quota.IntervalMax, DefaultHTTPMax)
	if d < c.IntervalMin() {
		return c.IntervalMin()
	}
	return d
}

func (c Config) ETAChecks() float64 {
	if c.Quota.ETAChecks < 2 {
		return DefaultETADivisor
	}
	return c.Quota.ETAChecks
}
func (c Config) Jitter() time.Duration  { return parseDur(c.Quota.Jitter, DefaultJitter) }
func (c Config) Backoff() time.Duration { return parseDur(c.Quota.HTTPBackoff, DefaultBackoff) }
func (c Config) CursorPoll() time.Duration {
	return DefaultCursorPoll
}

func (c Config) WebAddr() string {
	if strings.TrimSpace(c.Web.Addr) == "" {
		return DefaultWebAddr
	}
	return c.Web.Addr
}

func parseDur(s string, fallback time.Duration) time.Duration {
	if s == "" {
		return fallback
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return fallback
	}
	return d
}

func Load(path string) (Config, error) {
	cfg := Default()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, err
	}
	if err := toml.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("config: %w", err)
	}
	return cfg, nil
}

func (c Config) Save(path string) error {
	b, err := toml.Marshal(c)
	if err != nil {
		return err
	}
	return livefile.AtomicWrite(path, b, 0o600)
}

func (c Config) ToolEnabled(name string) bool {
	switch name {
	case "codex":
		return c.Codex.Enabled
	case "grok":
		return c.Grok.Enabled
	case "cursor":
		return c.Cursor.Enabled
	case "devin":
		return c.Devin.Enabled
	case "zcode":
		return c.ZCode.Enabled
	case "kimi":
		return c.Kimi.Enabled
	case "claude":
		return c.Claude.Enabled
	case "antigravity":
		return c.Antigravity.Enabled
	default:
		return false
	}
}

func (c *Config) SetToolEnabled(name string, on bool) error {
	switch name {
	case "codex":
		c.Codex.Enabled = on
	case "grok":
		c.Grok.Enabled = on
	case "cursor":
		c.Cursor.Enabled = on
	case "devin":
		c.Devin.Enabled = on
	case "zcode":
		c.ZCode.Enabled = on
	case "kimi":
		c.Kimi.Enabled = on
	case "claude":
		c.Claude.Enabled = on
	case "antigravity":
		c.Antigravity.Enabled = on
	case "", "all":
		c.Codex.Enabled = on
		c.Grok.Enabled = on
		c.Cursor.Enabled = on
		c.Devin.Enabled = on
		c.ZCode.Enabled = on
		c.Kimi.Enabled = on
		c.Claude.Enabled = on
		c.Antigravity.Enabled = on
	default:
		return fmt.Errorf("unknown tool %q", name)
	}
	return nil
}
