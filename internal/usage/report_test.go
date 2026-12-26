package usage

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"
)

func TestPrices(t *testing.T) {
	million := Tokens{Input: 1e6, Output: 1e6, CacheRead: 1e6, CacheWrite: 1e6, CacheWriteLong: 1e6}
	for _, c := range []struct {
		model string
		ctx   int
		fast  bool
		want  float64 // -1: none
	}{
		{"claude-opus-5-6", 0, false, 4 + 20 + 0.2 + 5 + 8},
		{"claude-opus-5-6", 272, false, 4 + 20 + 0.2 + 5 + 8}, // one price for every length
		{"claude-opus-5-6", 0, true, 2 * (4 + 20 + 0.2 + 5 + 8)},
		{"claude-opus-4-8", 0, true, -1}, // no published price for fast mode
		{"claude-haiku-5-5", 0, false, 0.1 + 0.5 + 0.01 + 0.125 + 0.2},
		{"claude-haiku-5-5", 100, false, 0.5 + 2.5 + 0.05 + 0.625 + 1},
		{"gpt-6.3-astra", 200, false, 8 + 40 + 0.4 + 10 + 20},
		{"gpt-6.3-astra", 272, false, 16 + 60 + 0.8 + 20 + 40},
		{"grok-4.7-build", 0, false, -1},
		{"", 0, false, -1},
	} {
		got, ok := cost(c.model, c.ctx, c.fast, million)
		if ok != (c.want >= 0) || ok && math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s ctx %d fast %v: %v %v, want %v", c.model, c.ctx, c.fast, got, ok, c.want)
		}
	}
	for model, p := range prices {
		if p.in <= 0 || p.out <= p.in || p.read >= p.in || (p.long == nil) != (p.over == 0) || modelName(model) != model {
			t.Errorf("%s: %+v", model, p)
		}
	}
	for prompt, want := range map[int64]int{0: 0, 100_000: 0, 100_001: 100, 199_999: 100, 200_000: 200, 272_000: 200, 272_001: 272} {
		if got := contextClass(prompt); got != want {
			t.Errorf("prompt of %d: class %d, want %d", prompt, got, want)
		}
	}
}

func TestModelNames(t *testing.T) {
	for raw, want := range map[string]string{
		"claude-opus-5-6":                   "claude-opus-5-6",
		"gateway/team/claude-opus-5.6":      "claude-opus-5-6",
		"claude-opus-4-5-20251101":          "claude-opus-4-5",
		"us.anthropic.claude-opus-4-6-v1:0": "claude-opus-4-6",
		"claude-sonnet-4-5@20250929":        "claude-sonnet-4-5",
		"claude-fable-5-2[1m]":              "claude-fable-5-2",
		"gpt-5.4-2026-03-05":                "gpt-5.4",
		"openai/GPT-6.3-astra":              "gpt-6.3-astra",
		"glm-5.4":                           "glm-5.4",
		"":                                  "",
	} {
		if got := modelName(raw); got != want {
			t.Errorf("%q: %q, want %q", raw, got, want)
		}
	}
}

func TestDaysFollowTheReadersZone(t *testing.T) {
	s := openStore(t)
	// 20:00 UTC on the first is the second of the month in Shanghai.
	at := time.Date(2026, 5, 1, 20, 0, 0, 0, time.UTC)
	addTokens(t, s, "claude", at, "claude-opus-5", "p", Tokens{Input: 1e6})
	addTokens(t, s, "claude", at, "mystery-1", "p", Tokens{Input: 500})
	shanghai, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	for zone, want := range map[*time.Location]string{time.UTC: "2026-05-01", shanghai: "2026-05-02"} {
		q := LastDays(7, at.Add(hour), zone)
		q.Tools = []string{"claude"}
		r, err := s.Report(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Days) != 1 || r.Days[0].Day != want || r.Days[0].Cost != 5 || r.Days[0].Unpriced != 500 || r.Days[0].Requests != 2 {
			t.Errorf("%s: %+v", zone, r.Days)
		}
		if len(r.Before) != 0 {
			t.Errorf("compared with days nothing is known of: %+v", r.Before)
		}
	}
	q := LastDays(7, at.Add(hour), time.UTC)
	q.Tools = []string{"codex"}
	if r, err := s.Report(ctx, q); err != nil || len(r.Days)+len(r.Models) != 0 || r.Accounts == nil {
		t.Errorf("another tool, without accounts: %v %+v %+v", err, r.Days, r.Accounts)
	}
}

// weeks makes the history of an account whose week ends every Monday.
func weeks(used ...float64) []WindowHistory {
	w := WindowHistory{Window: "weekly", Period: Week}
	for i, u := range used {
		at := start.Add(time.Duration(i) * week)
		w.Cycles = append(w.Cycles, Cycle{Start: at.Unix(), End: at.Add(week).Unix(), Used: u, Ended: "reset"})
	}
	return []WindowHistory{w}
}

func texts(list []Finding) string {
	var out []string
	for _, f := range list {
		out = append(out, f.Text)
	}
	return strings.Join(out, "\n")
}

func TestFindings(t *testing.T) {
	q := Query{From: start, Until: start.Add(30 * day), Now: start.Add(30 * day), Zone: time.UTC, Tools: []string{"claude", "codex"}}
	account := func(tool, id, plan string, w []WindowHistory) AccountHistory {
		return AccountHistory{Account: Account{Tool: tool, ID: id, Label: id, Plan: plan}, Windows: w}
	}
	limit := func(id string, from, until time.Duration) Limit {
		return Limit{Tool: "claude", Account: id, From: start.Add(from).Unix(), Until: start.Add(until).Unix()}
	}
	h := history{
		accounts: []AccountHistory{
			account("claude", "busy", "Max", weeks(90, 100, 100, 95)),
			account("claude", "lazy", "Max", weeks(50, 10, 5, 12, 9)),
			account("codex", "x", "pro", weeks(30, 40, 20, 35)),
			account("codex", "y", "pro", weeks(10, 45, 30, 25)),
		},
		limits: []Limit{
			limit("busy", 14*hour, 18*hour), limit("lazy", 15*hour, 17*hour+30*time.Minute),
			limit("busy", day+14*hour, day+15*hour), limit("busy", 2*day+15*hour, 2*day+16*hour),
			limit("busy", 3*day+16*hour, 3*day+17*hour), limit("busy", 4*day+3*hour, 4*day+4*hour),
		},
	}
	got := findings(q, h)
	want := []string{
		"Claude Code 2 个号同时用尽共 2.5 小时",
		"Claude Code 的 lazy 连续 4 周用不到 20%，平均 9%",
		"Claude Code 的 2 个号在 3 月 2 日同一天用满",
		"Claude Code 多在 13–17 点撞限额，6 次里有 5 次",
		"Codex 的 2 个号近 4 周各自最忙的一周加起来只有 85%，1 个号就够",
	}
	if texts(got) != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", texts(got), strings.Join(want, "\n"))
	}
	if got[0].Tone != "warn" || got[1].Account != "lazy" {
		t.Errorf("%+v", got[:2])
	}

	// What was not observed supports no conclusion.
	gap := weeks(5, 5, 5, 5)
	gap[0].Cycles[2].Ended, gap[0].Cycles[2].Used = cycleNone, 0
	unsure := weeks(5, 5, 5, 5)
	unsure[0].Cycles[3].Unsure = true
	for name, w := range map[string][]WindowHistory{"gap": gap, "unsure": unsure, "short": weeks(5, 5)} {
		if got := hardlyUsed(account("codex", name, "", w)); len(got) != 0 {
			t.Errorf("%s: %s", name, texts(got))
		}
	}
	// Different plans cannot be added up.
	if got := spareAccount("codex", []AccountHistory{account("codex", "x", "pro", weeks(1, 1, 1, 1)), account("codex", "y", "plus", weeks(1, 1, 1, 1))}); len(got) != 0 {
		t.Error(texts(got))
	}
	if got := findings(q, history{}); got == nil || len(got) != 0 {
		t.Errorf("without any data: %+v", got)
	}
}

func TestDayLines(t *testing.T) {
	s := openStore(t)
	// Midnight in Shanghai, as Deck asks from there.
	from := time.Date(2026, 5, 1, 16, 0, 0, 0, time.UTC)
	addTokens(t, s, "claude", from.Add(hour), "claude-opus-5", "shop", Tokens{Input: 2e6})
	addTokens(t, s, "claude", from.Add(23*hour), "claude-opus-5", "api", Tokens{Input: 460e3})
	addTokens(t, s, "claude", from.Add(-hour), "claude-opus-5", "before", Tokens{Input: 1e6})
	addTokens(t, s, "claude", from.Add(48*hour), "claude-opus-5", "third-day", Tokens{Input: 40e6})
	addTokens(t, s, "claude", from.Add(72*hour), "claude-opus-5", "after", Tokens{Input: 1e6})
	addTokens(t, s, "kimi", from.Add(2*hour), "k9", "shop", Tokens{Input: 1234e4})
	for _, at := range []time.Duration{hour, 5 * hour} {
		if err := s.Switched(ctx, "claude", "a", "b", "exhausted", from.Add(at)); err != nil {
			t.Fatal(err)
		}
	}
	all := []string{"claude", "kimi"}
	got, err := s.DayLines(ctx, from, from.Add(72*hour), all, 200)
	if err != nil {
		t.Fatal(err)
	}
	show := func(lines []DayLine) string {
		var out []string
		for _, l := range lines {
			out = append(out, fmt.Sprintf("%d %s：%s", int(l.At.Sub(from)/(24*hour)), l.Title, l.Detail))
		}
		return strings.Join(out, "\n")
	}
	// The second day had nothing and is left out.
	if want := "0 用 Claude Code：折算 $12.3，2 个项目，切号 2 次\n0 用 Kimi Code：1234 万 token，1 个项目\n2 用 Claude Code：折算 $200，1 个项目"; show(got) != want {
		t.Errorf("got\n%s\nwant\n%s", show(got), want)
	}
	if got, err = s.DayLines(ctx, from, from.Add(72*hour), all, 2); err != nil || show(got) != "0 用 Claude Code、Kimi Code：折算 $12.3，2 个项目，切号 2 次\n2 用 Claude Code：折算 $200，1 个项目" {
		t.Errorf("%v with room for two lines:\n%s", err, show(got))
	}
	if got, err = s.DayLines(ctx, from, from.Add(72*hour), []string{"codex"}, 200); err != nil || len(got) != 0 {
		t.Errorf("%v %+v", err, got)
	}
}

func TestExport(t *testing.T) {
	s := openStore(t)
	addTokens(t, s, "claude", start, "claude-opus-5", "=cmd,\"x\"", Tokens{Input: 1e6, Output: 2})
	addTokens(t, s, "kimi", start, "k9", "shop", Tokens{Input: 5})
	see(t, s, "a", start.Add(day), 33.5, start.Add(week))
	q := Query{From: start, Until: start.Add(10 * day), Zone: time.UTC, Now: start.Add(8 * day), Tools: []string{"claude", "kimi", "codex"},
		Accounts: []Account{{Tool: "codex", ID: "a", Label: "a@example.test", Plan: "pro"}}}
	text, err := s.Export(ctx, q, ExportTokens, "csv")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(strings.NewReader(text)).ReadAll()
	if err != nil || len(rows) != 3 {
		t.Fatalf("%v %q", err, text)
	}
	if rows[1][2] != `'=cmd,"x"` || rows[1][10] != "5.0001" || rows[2][10] != "" {
		t.Errorf("%q", rows)
	}
	text, err = s.Export(ctx, q, ExportCycles, "json")
	var cycles []map[string]any
	if err != nil || json.Unmarshal([]byte(text), &cycles) != nil || len(cycles) != 1 || cycles[0]["used_pct"] != 33.5 || cycles[0]["unsure"] != true || cycles[0]["ended"] != "reset" {
		t.Errorf("%v %s", err, text)
	}
	if text, err = s.Export(ctx, q, ExportLimits, "json"); err != nil || strings.TrimSpace(text) != "[]" {
		t.Errorf("%v %q", err, text)
	}
	for _, bad := range [][2]string{{"secrets", "csv"}, {ExportTokens, "xlsx"}} {
		if _, err := s.Export(ctx, q, bad[0], bad[1]); err == nil {
			t.Errorf("exported %v", bad)
		}
	}
}

func TestWording(t *testing.T) {
	for v, want := range map[float64]string{0: "$0", 0.04: "不到 $0.1", 12.34: "$12.3", 99.96: "$100", 1234.5: "$1,235", 1234567: "$1,234,567"} {
		if got := Money(v); got != want {
			t.Errorf("%v: %s, want %s", v, got, want)
		}
	}
	for v, want := range map[int64]string{999: "999", 10000: "1 万", 12345: "1.2 万", 1234567: "123 万", 250000000: "2.5 亿"} {
		if got := Count(v); got != want {
			t.Errorf("%d: %s, want %s", v, got, want)
		}
	}
}
