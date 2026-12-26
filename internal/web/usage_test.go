package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qswitch/internal/app"
	"qswitch/internal/deckkit"
	"qswitch/internal/usage"
)

// useClaude writes a session log with one answer for a million tokens at each
// of the times, and has it counted.
func useClaude(t *testing.T, a *app.App, at ...time.Time) {
	t.Helper()
	for _, name := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "KIMI_CODE_HOME", "GROK_HOME"} {
		t.Setenv(name, "")
	}
	dir := filepath.Join(a.UserHome, ".claude", "projects", "-work-shop")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var lines strings.Builder
	for i, x := range at {
		fmt.Fprintf(&lines, `{"type":"assistant","timestamp":%q,"cwd":"/work/shop","message":{"id":"m%d","model":"claude-opus-5","usage":{"input_tokens":1000000,"output_tokens":0}}}`+"\n", x.UTC().Format(time.RFC3339), i)
	}
	if err := os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte(lines.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.ScanUsage(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
}

func TestUsageReport(t *testing.T) {
	a := setupApp(t)
	useClaude(t, a, a.Now())
	h := New(a, "127.0.0.1:7432").Handler()
	w := do(h, local(http.MethodGet, "/api/usage?days=7&tz=Asia/Shanghai"))
	var got usage.Report
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || len(got.Days) != 1 || got.Days[0].Cost != 5 || got.Zone != "Asia/Shanghai" || got.PricesAsOf == "" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	// Lists are lists even without anything in them.
	for _, part := range []string{`"limits":[]`, `"findings":[]`, `"switches":[]`} {
		if !strings.Contains(w.Body.String(), part) {
			t.Errorf("no %s in %s", part, w.Body.String())
		}
	}
	w = do(h, local(http.MethodGet, "/api/usage/export?kind=tokens&format=csv&days=7&tz=UTC"))
	var file struct{ Name, Text string }
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &file) != nil || !strings.HasSuffix(file.Name, ".csv") || !strings.Contains(file.Text, ",claude,shop,claude-opus-5,1000000,") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"/api/usage?days=0", "/api/usage?days=9999", "/api/usage?days=x", "/api/usage?tz=Nowhere/City", "/api/usage?tz=../../etc/passwd", "/api/usage/export?kind=vault&format=csv", "/api/usage/export?kind=tokens&format=exe"} {
		if w := do(h, local(http.MethodGet, path)); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"error"`) {
			t.Errorf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	// Through the proxy it is behind the login like everything else.
	s, _, _ := passwordServer(t, "127.0.0.1:7432", "")
	if w := do(s.Handler(), proxied(http.MethodGet, "/api/usage")); w.Code != http.StatusUnauthorized {
		t.Errorf("open to anybody: %d", w.Code)
	}
}

func TestDeckLearnsWhatWasUsedOnEachDay(t *testing.T) {
	a, s, hub := deckPortal(t)
	midnight := a.Now().Add(-5 * 24 * time.Hour).Truncate(24 * time.Hour)
	useClaude(t, a, midnight.Add(time.Hour), midnight.Add(2*time.Hour), midnight.Add(50*time.Hour))
	var got struct{ Lines []deckkit.Hit }
	askDeck(t, s, hub, fmt.Sprintf("/deck/days?from=%d&until=%d", midnight.Unix(), midnight.Add(72*time.Hour).Unix()), &got)
	if len(got.Lines) != 2 {
		t.Fatalf("%+v", got.Lines)
	}
	first := got.Lines[0]
	if first.Title != "用 Claude Code" || first.Detail != "折算 $10.0，1 个项目" || first.At != midnight.Add(2*time.Hour).Unix() || first.URL != "/qswitch/?env="+a.Instance().ID+"#usage" {
		t.Errorf("%+v", first)
	}
	askDeck(t, s, hub, fmt.Sprintf("/deck/days?from=%d&until=%d", midnight.Add(-72*time.Hour).Unix(), midnight.Unix()), &got)
	if len(got.Lines) != 0 {
		t.Errorf("days without anything: %+v", got.Lines)
	}
	if w := do(s.Handler(), proxied(http.MethodGet, fmt.Sprintf("/deck/days?from=%d&until=%d", midnight.Unix(), midnight.Add(time.Hour).Unix()))); w.Code != http.StatusNotFound {
		t.Errorf("answered somebody else: %d", w.Code)
	}
}
