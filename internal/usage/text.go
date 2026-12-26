package usage

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

var toolNames = map[string]string{
	"codex": "Codex", "grok": "Grok", "cursor": "Cursor", "devin": "Devin CLI", "zcode": "ZCode",
	"kimi": "Kimi Code", "claude": "Claude Code", "antigravity": "Antigravity",
}

func ToolName(tool string) string {
	if name := toolNames[tool]; name != "" {
		return name
	}
	return tool
}

var windowNames = map[string]string{
	"5h": "5 小时", "1d": "日额度", "daily": "日额度", "weekly": "周额度", "monthly": "月额度",
	"monthly_code": "月度编程", "mcp": "月度 MCP", "auto": "Auto", "api": "高级模型", "bot": "Bot",
	"weekly_sonnet": "Sonnet 周额度", "weekly_opus": "Opus 周额度", "extra_usage": "额外用量",
	"gemini_5h": "Gemini 5 小时", "gemini_weekly": "Gemini 周额度",
	"third_party_5h": "第三方 5 小时", "third_party_weekly": "第三方周额度",
}

// WindowName is what the page calls a window.
func WindowName(id string) string {
	if name := windowNames[id]; name != "" {
		return name
	}
	return id
}

// ReasonName says why an account was switched.
func ReasonName(reason string) string {
	switch reason {
	case "exhausted":
		return "额度用尽"
	case "expiring":
		return "先用快重置的号"
	case "login_ended":
		return "登录失效"
	case SwitchManual:
		return "手动切换"
	case SwitchLogin:
		return "在客户端换号"
	}
	return reason
}

// Money writes an amount in USD short enough for one line.
func Money(v float64) string {
	switch {
	case v <= 0:
		return "$0"
	case v < 0.1:
		return "不到 $0.1"
	case v < 99.95:
		return fmt.Sprintf("$%.1f", v)
	}
	return "$" + grouped(int64(v+0.5))
}

func grouped(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// Count writes a number of tokens in 万 and 亿.
func Count(n int64) string {
	short := func(v float64, unit string) string {
		digits := 1
		if v >= 100 {
			digits = 0
		}
		return strings.TrimSuffix(strconv.FormatFloat(v, 'f', digits, 64), ".0") + " " + unit
	}
	switch {
	case n >= 1e8:
		return short(float64(n)/1e8, "亿")
	case n >= 1e4:
		return short(float64(n)/1e4, "万")
	}
	return strconv.FormatInt(n, 10)
}

// amount is the cost, or the tokens where there is no price for any of them.
func (s Sum) amount() string {
	if s.Cost == 0 && s.Unpriced > 0 {
		return Count(s.Total()) + " token"
	}
	return "折算 " + Money(s.Cost)
}

func span(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟", max(1, int(d.Minutes()+0.5)))
	case d < 48*time.Hour:
		return strings.TrimSuffix(strconv.FormatFloat(d.Hours(), 'f', 1, 64), ".0") + " 小时"
	}
	return strings.TrimSuffix(strconv.FormatFloat(d.Hours()/24, 'f', 1, 64), ".0") + " 天"
}
