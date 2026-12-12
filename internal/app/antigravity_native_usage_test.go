package app

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"qswitch/internal/state"
	"testing"
)

func TestAntigravityNativeUsageShowsOnlyExplicitMatchingWindows(t *testing.T) {
	data := `{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"buckets":[
		{"id":"gemini-5h","window":"5h","remaining_fraction":0,"reset_time":"2040-05-01T12:00:00Z"},
		{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.001},
		{"id":"3p-5h","window":"5h","remaining_fraction":1,"reset_time":"1970-01-01T00:00:00Z"},
		{"id":"3p-weekly","window":"weekly"},
		{"id":"credits","window":"weekly","remaining_fraction":0.7}
	]}]}}}`
	got := antigravityUsageText([]byte(data))
	for _, want := range []string{"Gemini 5 小时剩余 0%", "Gemini 周额度剩余 <1%", "Claude / GPT 5 小时剩余 100%"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %q", want, got)
		}
	}
	if strings.Contains(got, "1970") || strings.Contains(got, "Claude / GPT 周额度剩余 0%") || strings.Contains(got, "credits") {
		t.Fatal(got)
	}
	disabled := strings.Replace(data, `"remaining_fraction":1,`, `"remaining_fraction":1,"disabled":true,`, 1)
	if got := antigravityUsageText([]byte(disabled)); !strings.Contains(got, "Claude / GPT 5 小时当前不适用") || strings.Contains(got, "剩余 100%") {
		t.Fatal(got)
	}
	if got := antigravityUsageText([]byte(strings.Replace(data, "SUCCESS", "ERROR", 1))); got != "" {
		t.Fatal(got)
	}
}

func TestAntigravityDesktopUsageShowsOnlyEnrolledTimestampedObservations(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".gemini", "antigravity")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	body := `{"version":"1.0.0","accounts":{
	  "reader@example.test":{"groups":{"gemini-models":{"window":"weekly","lastSeenAt":10000,"lastResetMs":20000,"lastRemainingFraction":0.37},"claude-and-gpt-models":{"window":"weekly","lastSeenAt":99000,"lastRemainingFraction":0.9}}},
	  "private@example.test":{"groups":{"gemini-models":{"window":"weekly","lastSeenAt":11000,"lastRemainingFraction":0.55}}}
	}}`
	if err := os.WriteFile(filepath.Join(dir, "quota_cycles_v1.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	got := antigravityDesktopUsage(home, []state.Account{{Email: "reader@example.test"}}, time.UnixMilli(30000))
	if !strings.Contains(got, "Gemini 周额度剩余 37%") || !strings.Contains(got, "该窗口已结束") || strings.Contains(got, "private@") || strings.Contains(got, "Claude") {
		t.Fatal(got)
	}
}
