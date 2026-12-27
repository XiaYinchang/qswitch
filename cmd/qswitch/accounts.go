package main

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"qswitch/internal/adapter"
	"qswitch/internal/app"
	"qswitch/internal/quota"
	"qswitch/internal/usage"
)

// terminal reports whether a person reads the output. Scripts keep getting the
// key=value lines of list and status.
func terminal() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// accountRef names an account the way switch and forget accept it, with as much
// as it takes to tell it from the others of its tool.
func accountRef(accounts []app.AccountView, ac app.AccountView) string {
	label := func(v app.AccountView) string {
		return app.IdentityLabel(adapter.Identity{Tool: adapter.Tool(v.Tool), StableID: v.StableID, Email: v.Email, Phone: v.Phone, DisplayName: v.DisplayName})
	}
	same := func(plan bool) bool {
		return slices.ContainsFunc(accounts, func(v app.AccountView) bool {
			return v.StableID != ac.StableID && label(v) == label(ac) && (!plan || v.Plan == ac.Plan)
		})
	}
	switch {
	case !same(false):
		return label(ac)
	case ac.Plan != "-" && !strings.Contains(ac.Plan, " ") && !same(true):
		return label(ac) + "/" + ac.Plan
	default:
		return ac.StableID
	}
}

// Windows for one model or for extra credit do not stop the account.
var sideWindows = []string{"weekly_sonnet", "weekly_opus", "extra_usage"}

func tightest(buckets []quota.Bucket) (quota.Bucket, bool) {
	var most quota.Bucket
	found := false
	for _, b := range buckets {
		if b.Class == quota.WindowDisabled || b.Class == quota.Unknown || slices.Contains(sideWindows, b.ID) {
			continue
		}
		if !found || b.UsedPct > most.UsedPct {
			most, found = b, true
		}
	}
	return most, found
}

// quotaCells is one account in two cells: the window that runs out first, as on
// the page, and when it starts again.
func quotaCells(ac app.AccountView, now time.Time) (string, string) {
	used := func(b quota.Bucket) string {
		return strings.TrimSpace(fmt.Sprintf("%s 已用 %.0f%%", usage.WindowName(b.ID), b.UsedPct))
	}
	switch quota.Class(ac.Class) {
	case quota.Expired:
		return "登录已失效", ""
	case quota.SubscriptionRequired:
		return "没有适用的订阅", ""
	}
	if ac.Tool == string(adapter.Antigravity) {
		var parts []string
		var resets int64
		for _, group := range []struct{ name, prefix string }{{"Gemini", "gemini_"}, {"第三方", "third_party_"}} {
			most, ok := tightest(slices.DeleteFunc(slices.Clone(ac.Buckets), func(b quota.Bucket) bool { return !strings.HasPrefix(b.ID, group.prefix) }))
			if !ok {
				continue
			}
			parts = append(parts, fmt.Sprintf("%s 已用 %.0f%%", group.name, most.UsedPct))
			if most.ResetsAt > now.Unix() && (resets == 0 || most.ResetsAt < resets) {
				resets = most.ResetsAt
			}
		}
		return cmp.Or(strings.Join(parts, "，"), "用量未知"), clock(resets, now)
	}
	if most, ok := tightest(ac.Buckets); ok {
		return used(most), clock(most.ResetsAt, now)
	}
	switch quota.Class(ac.Class) {
	case quota.OK, quota.Soft, quota.Exhausted:
		return used(quota.Bucket{UsedPct: ac.UsedPct}), clock(ac.ResetsAt, now)
	}
	return "用量未知", ""
}

// clock is a time to come, in the reader's zone and as a distance.
func clock(at int64, now time.Time) string {
	left := time.Unix(at, 0).Sub(now)
	if at == 0 || left <= 0 {
		return ""
	}
	away := fmt.Sprintf("%d 天后", int(left.Hours()/24+.5))
	switch {
	case left < time.Hour:
		away = fmt.Sprintf("%d 分钟后", int(left.Minutes())+1)
	case left < 48*time.Hour:
		away = fmt.Sprintf("%d 小时后", int(left.Hours()+.5))
	}
	return time.Unix(at, 0).In(now.Location()).Format("01-02 15:04") + "（" + away + "）"
}

// accountTable is what list shows in a terminal. The account comes last: some
// addresses are long, and there they push nothing aside.
func accountTable(tools []app.ToolView, now time.Time) string {
	rows := [][]string{{"工具", "", "额度", "重置", "套餐", "账号"}}
	for _, tv := range tools {
		if tv.DerivedFrom != "" {
			continue
		}
		name := usage.ToolName(tv.Tool)
		for _, ac := range tv.Accounts {
			mark := ""
			switch ac.StableID {
			case tv.LiveID:
				mark = "在用"
			case tv.NextID:
				mark = "下一个"
			}
			left, resets := quotaCells(ac, now)
			rows = append(rows, []string{name, mark, left, cmp.Or(resets, "—"), cmp.Or(quota.DisplayPlan(ac.Tool, ac.Plan), "—"), accountRef(tv.Accounts, ac)})
			name = ""
		}
	}
	if len(rows) == 1 {
		return "还没有收录账号。在客户端登录后运行 qswitch capture。\n"
	}
	return columns(rows, len(rows[0]))
}

// statusTable is what status shows in a terminal: a line for every tool, then
// what needs a hand.
func statusTable(tools []app.ToolView, now time.Time) string {
	rows := [][]string{{"工具", "额度", "重置", "自动切换", "在用账号"}}
	var notes strings.Builder
	for _, tv := range tools {
		if tv.DerivedFrom != "" {
			continue
		}
		name, auto := usage.ToolName(tv.Tool), "关"
		if tv.Auto {
			auto = "开"
		}
		note := func(format string, args ...any) {
			notes.WriteString(name + "：" + fmt.Sprintf(format, args...) + "\n")
		}
		at := slices.IndexFunc(tv.Accounts, func(ac app.AccountView) bool { return ac.StableID == tv.LiveID })
		if at < 0 {
			rows = append(rows, []string{name, "—", "—", auto, "—"})
			continue
		}
		live := tv.Accounts[at]
		left, resets := quotaCells(live, now)
		rows = append(rows, []string{name, left, cmp.Or(resets, "—"), auto, accountRef(tv.Accounts, live)})

		class := quota.Class(live.Class)
		if class == quota.Expired {
			note("当前账号要重新登录：%s", signIn(tv.Tool))
		}
		if next := slices.IndexFunc(tv.Accounts, func(ac app.AccountView) bool { return ac.StableID == tv.NextID }); next >= 0 && class != quota.OK {
			note("可以切到 %s：qswitch switch %s", accountRef(tv.Accounts, tv.Accounts[next]), tv.Tool)
		}
		if to := slices.IndexFunc(tv.Accounts, func(ac app.AccountView) bool { return ac.StableID == tv.PendingTo }); to >= 0 {
			note("等客户端退出后切到 %s", accountRef(tv.Accounts, tv.Accounts[to]))
		}
		if tv.Busy && len(tv.BlockedPIDs) > 0 {
			note("客户端在运行（PID %s），退出后才能切号", pids(tv.BlockedPIDs))
		}
		if tv.Desync {
			note("命令行和桌面 App 登录的不是同一个账号")
		}
	}
	out := columns(rows, len(rows[0]))
	if notes.Len() > 0 {
		out += "\n" + notes.String()
	}
	return out
}

func signIn(tool string) string {
	switch adapter.Tool(tool) {
	case adapter.Codex, adapter.Grok, adapter.Claude:
		return "qswitch login " + tool
	}
	return "在客户端登录后运行 qswitch capture --tool " + tool
}

func pids(list []int) string {
	return strings.Trim(strings.ReplaceAll(fmt.Sprint(list), " ", "、"), "[]")
}

const switchUsage = `用法：qswitch switch <工具> [账号|-] [--kill-cli] [--cli-only] [--allow-stale-cli] [--force-align]
  不写账号：切到自动切换会选的下一个；-：切回上一个
  账号写 qswitch list 里显示的那一串；同一邮箱有几个套餐时写成 邮箱/套餐
  --kill-cli  结束命令行客户端再切
  --cli-only  只写命令行的登录文件，不动桌面 App`

// switchArguments separates the account from the flags. An unknown flag is an
// error: without an account named, a misspelt one would still switch.
func switchArguments(args []string) (string, adapter.RestoreOpts, bool, error) {
	var opts adapter.RestoreOpts
	ref, kill := "", false
	for _, arg := range args {
		switch arg {
		case "--force-align":
			opts.ForceAlign = true
		case "--allow-stale-cli":
			opts.AllowStaleCLI = true
		case "--cli-only":
			opts.CLIOnly = true
		case "--kill-cli":
			kill = true
		default:
			if strings.HasPrefix(arg, "--") || ref != "" || arg == "" {
				return "", opts, false, fmt.Errorf("不认识的参数 %q\n%s", arg, switchUsage)
			}
			ref = arg
		}
	}
	return ref, opts, kill, nil
}

func switchCmd(a *app.App, tool adapter.Tool, args []string) int {
	ref, opts, kill, err := switchArguments(args)
	if err != nil {
		return bad(err)
	}
	name := usage.ToolName(string(tool))
	before, _ := a.State.GetPointer(string(tool))
	switch ref {
	case "":
		fmt.Fprintln(os.Stderr, "正在核对各账号的额度…")
		if ref, err = a.NextAccount(tool); err == nil && ref == "" {
			err = errors.New(nothingLeft(a.Overview().Tools[0], time.Now()))
		}
	case "-":
		if ref, err = a.PreviousAccount(tool); err == nil && ref == "" {
			err = fmt.Errorf("%s 没有切换记录，不知道上一个是谁；写明账号再切", name)
		}
	}
	if err != nil {
		return fail(err)
	}
	if err := a.Switch(tool, ref, opts, kill); err != nil {
		var busy *adapter.BusyError
		if errors.As(err, &busy) && len(busy.Holders.ManualPIDs()) > 0 {
			fmt.Fprintf(os.Stderr, "没有切换：%s 的客户端在运行（PID %s）。退出后再切", name, pids(busy.Holders.ManualPIDs()))
			if !kill {
				fmt.Fprint(os.Stderr, "，或加 --kill-cli 结束命令行客户端")
			}
			fmt.Fprintln(os.Stderr, "。")
		}
		return fail(err)
	}
	tv := a.Overview().Tools[0]
	who := func(id string) string {
		if at := slices.IndexFunc(tv.Accounts, func(ac app.AccountView) bool { return ac.StableID == id }); at >= 0 {
			return accountRef(tv.Accounts, tv.Accounts[at])
		}
		return ""
	}
	fmt.Printf("%s 已切到 %s", name, who(tv.LiveID))
	if from := who(before.StableID); from != "" && before.StableID != tv.LiveID {
		fmt.Printf("，之前是 %s\n切回：qswitch switch %s -", from, tool)
	}
	fmt.Println()
	if tool == adapter.Antigravity {
		fmt.Println("如果桌面 App 仍显示旧邮箱，请在 App 中选择 Reload。")
	}
	return 0
}

// nothingLeft says why no other account can take over, and when one can.
func nothingLeft(tv app.ToolView, now time.Time) string {
	var used, ended, unknown int
	var first app.AccountView
	var back int64
	for _, ac := range tv.Accounts {
		if ac.StableID == tv.LiveID {
			continue
		}
		class := quota.Class(ac.Class)
		switch {
		case class == quota.Exhausted || ac.CoolingUntil > now.Unix():
			used++
			if at := max(ac.CoolingUntil, ac.ResetsAt); at > now.Unix() && (back == 0 || at < back) {
				back, first = at, ac
			}
		case class == quota.Expired || class == quota.SubscriptionRequired:
			ended++
		default:
			unknown++
		}
	}
	var parts []string
	if used > 0 {
		part := fmt.Sprintf("%d 个额度用完", used)
		if back > 0 {
			part += fmt.Sprintf("，最早 %s恢复的是 %s", clock(back, now), accountRef(tv.Accounts, first))
		}
		parts = append(parts, part)
	}
	if ended > 0 {
		parts = append(parts, fmt.Sprintf("%d 个要重新登录或没有订阅", ended))
	}
	if unknown > 0 {
		parts = append(parts, fmt.Sprintf("%d 个查不到额度", unknown))
	}
	return "没有切换：" + usage.ToolName(tv.Tool) + " 没有别的号可用。" + cmp.Or(strings.Join(parts, "；"), "只收录了这一个账号") + "。"
}
