package app

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qswitch/internal/adapter"
	"qswitch/internal/clock"
	"qswitch/internal/quota"
	"qswitch/internal/state"
	"qswitch/internal/usage"
)

// twoCodex has the accounts a and b, b being the current one.
func twoCodex(t *testing.T) *App {
	t.Helper()
	for _, name := range []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "KIMI_CODE_HOME", "GROK_HOME"} {
		t.Setenv(name, "")
	}
	a, _ := setup(t)
	for _, id := range []string{"a", "b"} {
		writeCodex(t, a.UserHome, "acc-"+id, id+"@example.test")
		if _, _, err := a.Capture(adapter.Codex); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

func codexAnswer(a *App, short, long float64, resets time.Time) {
	a.HTTP.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := fmt.Sprintf(`{"rate_limit":{"primary_window":{"used_percent":%v,"limit_window_seconds":18000,"reset_at":%d},"secondary_window":{"used_percent":%v,"limit_window_seconds":604800,"reset_at":%d}}}`,
			short, a.now().Add(time.Hour).Unix(), long, resets.Unix())
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}, nil
	})}
}

func report(t *testing.T, a *App) usage.Report {
	t.Helper()
	r, err := a.Usage(context.Background(), 30, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAnswersAboutQuotaBecomeHistory(t *testing.T) {
	a := twoCodex(t)
	now := time.Now()
	a.Clock = clock.Fixed{T: now}
	codexAnswer(a, 100, 40, now.Add(3*24*time.Hour))
	if r := a.ProbeAccount(context.Background(), adapter.Codex, "acc-b"); r.Class != quota.Exhausted {
		t.Fatalf("%+v", r)
	}
	// A failed request says nothing about the quota.
	a.HTTP.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header), Request: r}, nil
	})}
	a.ProbeAccount(context.Background(), adapter.Codex, "acc-a")
	r := report(t, a)
	var got usage.AccountHistory
	for _, ac := range r.Accounts {
		switch ac.ID {
		case "acc-b":
			got = ac
		case "acc-a":
			if len(ac.Windows) != 0 {
				t.Errorf("a failed request left a history: %+v", ac)
			}
		}
	}
	if got.Label != "b@example.test" || !got.Live || len(got.Windows) != 2 || got.Windows[0].Window != "weekly" || len(got.Windows[0].Cycles) != 1 || got.Windows[0].Cycles[0].Used != 40 {
		t.Fatalf("%+v", got)
	}
	if len(r.Limits) != 1 || !r.Limits[0].Running || r.Limits[0].Window != "5 小时" {
		t.Errorf("limits: %+v", r.Limits)
	}
}

func TestALogOnlyTellsThatAnAccountRanOut(t *testing.T) {
	a := twoCodex(t)
	at := a.now().Add(-time.Hour)
	a.observeLocalQuota(adapter.Codex, "acc-b", quota.Result{Class: quota.Exhausted, UsedPct: 100, ObservedAt: at, Timestamped: true,
		Buckets: []quota.Bucket{{ID: "5h", UsedPct: 100}}})
	r := report(t, a)
	if len(r.Limits) != 1 || r.Limits[0].From != at.Unix() {
		t.Errorf("limits: %+v", r.Limits)
	}
	for _, ac := range r.Accounts {
		if len(ac.Windows) != 0 {
			t.Errorf("windows from a log: %+v", ac.Windows)
		}
	}
}

func TestSwitchesAreRecordedWithTheirReason(t *testing.T) {
	a := twoCodex(t)
	if err := a.Switch(adapter.Codex, "acc-a", adapter.RestoreOpts{CLIOnly: true}, false); err != nil {
		t.Fatal(err)
	}
	// The same account again is no switch.
	if err := a.Switch(adapter.Codex, "acc-a", adapter.RestoreOpts{CLIOnly: true}, false); err != nil {
		t.Fatal(err)
	}
	if err := a.State.SetPending(state.Pending{Tool: "codex", FromID: "acc-a", ToID: "acc-b", QueuedAt: 1, Reason: "exhausted"}); err != nil {
		t.Fatal(err)
	}
	if err := a.Switch(adapter.Codex, "acc-b", adapter.RestoreOpts{CLIOnly: true}, false); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range report(t, a).Switches {
		got = append(got, s.From[:1]+">"+s.To[:1]+" "+s.Reason)
	}
	// setup itself signed in to b after a.
	if want := "a>b exhausted, b>a manual, a>b login"; strings.Join(got, ", ") != want {
		t.Errorf("got %s, want %s", strings.Join(got, ", "), want)
	}
}

func TestBrokenHistoryDoesNotTouchSwitching(t *testing.T) {
	t.Setenv("QSWITCH_IN_TEST", "1")
	a, _ := setup(t)
	var lines []string
	a.Log = func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	// A folder where the database should be cannot be opened as one.
	if err := os.MkdirAll(filepath.Join(a.DataDir, usage.FileName), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		writeCodex(t, a.UserHome, "acc-"+id, id+"@example.test")
		if _, _, err := a.Capture(adapter.Codex); err != nil {
			t.Fatal(err)
		}
	}
	codexAnswer(a, 10, 40, a.now().Add(24*time.Hour))
	if r := a.ProbeAccount(context.Background(), adapter.Codex, "acc-b"); r.Class != quota.OK {
		t.Fatalf("%+v", r)
	}
	if err := a.Switch(adapter.Codex, "acc-a", adapter.RestoreOpts{CLIOnly: true}, false); err != nil {
		t.Fatal(err)
	}
	if p, err := a.State.GetPointer("codex"); err != nil || p.StableID != "acc-a" {
		t.Fatalf("%+v %v", p, err)
	}
	if ac, err := a.State.GetAccount("codex", "acc-b"); err != nil || ac.LastQuotaClass != "ok" {
		t.Fatalf("%+v %v", ac, err)
	}
	if len(lines) != 1 || !strings.Contains(lines[0], "usage history") {
		t.Errorf("one line about it, not one for each failure: %q", lines)
	}
}

func TestEarlierLimitsComeFromTheQueryLog(t *testing.T) {
	a := twoCodex(t)
	at := time.Now().Add(-10 * 24 * time.Hour).Truncate(time.Second)
	for i, class := range []string{"ok", "exhausted", "unknown", "exhausted", "soft", "exhausted"} {
		if err := a.State.LogQuota("codex", "acc-a", class, "http", 0, at.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	past, err := a.pastLimits()
	if err != nil || len(past) != 2 {
		t.Fatalf("%v %+v", err, past)
	}
	if past[0].From != at.Add(time.Hour).Unix() || past[0].Until != at.Add(4*time.Hour).Unix() || past[1].Until == 0 {
		t.Errorf("%+v", past)
	}
}

func TestLogsAreReadWhenSomebodyLooks(t *testing.T) {
	a := twoCodex(t)
	dir := filepath.Join(a.UserHome, ".claude", "projects", "-work-shop")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf(`{"type":"assistant","timestamp":%q,"cwd":"/work/shop","message":{"id":"m1","model":"claude-opus-5","usage":{"input_tokens":1000000,"output_tokens":0}}}`+"\n", time.Now().UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.RunUsage(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for len(report(t, a).Projects) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop")
	}
	r := report(t, a)
	if len(r.Projects) != 1 || r.Projects[0].Name != "shop" || r.Projects[0].Cost != 5 || r.Scan.LastAt == 0 {
		t.Errorf("%+v %+v", r.Projects, r.Scan)
	}
	// A tool this instance does not manage is not read or shown.
	if err := a.SetManagedTools([]adapter.Tool{adapter.Codex}); err != nil {
		t.Fatal(err)
	}
	if r := report(t, a); len(r.Projects) != 0 {
		t.Errorf("out of scope: %+v", r.Projects)
	}
}
