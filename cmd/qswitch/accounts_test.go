package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qswitch/internal/app"
	"qswitch/internal/quota"
)

var noon = time.Date(2026, 3, 2, 12, 0, 0, 0, time.FixedZone("", 8*3600))

func madeUpTool() app.ToolView {
	in := func(d time.Duration) int64 { return noon.Add(d).Unix() }
	return app.ToolView{Tool: "codex", LiveID: "id-live", NextID: "id-next", Auto: true, Accounts: []app.AccountView{
		{Tool: "codex", StableID: "id-live", Email: "ash@example.test", Plan: "plus", Class: "soft", UsedPct: 96, Buckets: []quota.Bucket{
			{ID: "5h", UsedPct: 96, Class: quota.Soft, ResetsAt: in(90 * time.Minute)}, {ID: "weekly", UsedPct: 40, Class: quota.OK, ResetsAt: in(80 * time.Hour)}}},
		{Tool: "codex", StableID: "id-next", Email: "birch@example.test", Plan: "plus", Class: "ok", UsedPct: 12, ResetsAt: in(72 * time.Hour)},
		{Tool: "codex", StableID: "id-team", Email: "birch@example.test", Plan: "team", Class: "exhausted", UsedPct: 100, CoolingUntil: in(5 * time.Hour), ResetsAt: in(5 * time.Hour)},
		{Tool: "codex", StableID: "id-ended", Email: "cedar@example.test", Plan: "-", Class: "expired", UsedPct: 30},
	}}
}

func TestListInATerminal(t *testing.T) {
	got := accountTable([]app.ToolView{madeUpTool(), {Tool: "grokbot", DerivedFrom: "cursor", Accounts: madeUpTool().Accounts}}, noon)
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 5 {
		t.Fatalf("%d lines:\n%s", len(lines), got)
	}
	for i, parts := range [][]string{
		{"工具", "额度", "重置", "套餐", "账号"},
		{"Codex", "在用", "5 小时 已用 96%", "03-02 13:30（2 小时后）", "ash@example.test"},
		{"下一个", "已用 12%", "03-05 12:00（3 天后）", "birch@example.test/"},
		{"已用 100%", "03-02 17:00（5 小时后）", "birch@example.test/"},
		{"登录已失效", "—", "cedar@example.test"},
	} {
		for _, part := range parts {
			if !strings.Contains(lines[i], part) {
				t.Errorf("line %d has no %q: %s", i, part, lines[i])
			}
		}
	}
	if strings.Contains(got, "id-") {
		t.Errorf("an id where the address and plan tell the accounts apart:\n%s", got)
	}
}

func TestStatusInATerminalSaysWhatToDo(t *testing.T) {
	tv := madeUpTool()
	tv.Busy, tv.BlockedPIDs = true, []int{71, 72}
	got := statusTable([]app.ToolView{tv, {Tool: "zcode"}}, noon)
	for _, part := range []string{"qswitch switch codex", "PID 71、72", "ZCode"} {
		if !strings.Contains(got, part) {
			t.Errorf("no %q in\n%s", part, got)
		}
	}
	tv.LiveID = "id-ended"
	if got := statusTable([]app.ToolView{tv}, noon); !strings.Contains(got, "qswitch login codex") {
		t.Errorf("does not say how to sign in again:\n%s", got)
	}
	// Plenty left: nothing to suggest.
	tv = madeUpTool()
	tv.LiveID, tv.NextID = "id-next", "id-live"
	if got := statusTable([]app.ToolView{tv}, noon); strings.Contains(got, "qswitch") {
		t.Errorf("suggests a switch nobody needs:\n%s", got)
	}
}

func TestNothingLeftSaysWhenAnAccountIsBack(t *testing.T) {
	tv := madeUpTool()
	tv.Accounts = append(tv.Accounts[:1:1], tv.Accounts[2:]...)
	got := nothingLeft(tv, noon)
	for _, part := range []string{"1 个额度用完", "03-02 17:00（5 小时后）恢复的是 birch@example.test", "1 个要重新登录"} {
		if !strings.Contains(got, part) {
			t.Errorf("no %q in %s", part, got)
		}
	}
	tv.Accounts = tv.Accounts[:1]
	if got := nothingLeft(tv, noon); !strings.Contains(got, "只收录了这一个账号") {
		t.Error(got)
	}
}

// Without an account named, a misspelt flag would otherwise switch at once.
func TestSwitchRejectsUnknownArguments(t *testing.T) {
	for _, args := range [][]string{{"switch"}, {"switch", "codex", "--help"}, {"switch", "codex", "--kil-cli"}, {"switch", "codex", "a", "b"}, {"switch", "codex", ""}} {
		dir := filepath.Join(t.TempDir(), "must-not-exist")
		t.Setenv("QSWITCH_DIR", dir)
		if code := run(args); code != 2 {
			t.Errorf("%q: exit %d", args, code)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%q opened the application", args)
		}
	}
	for _, args := range [][]string{{}, {"-"}, {"ash@example.test", "--kill-cli"}, {"--cli-only", "ash@example.test"}} {
		if _, _, _, err := switchArguments(args); err != nil {
			t.Errorf("%q: %v", args, err)
		}
	}
}
