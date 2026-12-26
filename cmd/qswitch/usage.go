package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"qswitch/internal/app"
	"qswitch/internal/livefile"
	"qswitch/internal/usage"
)

// options reads "--name value", "--name=value" and "--name" for those whose
// default is "false". --tool has been read and checked before.
func options(args []string, known map[string]string) (map[string]string, error) {
	got := map[string]string{"--tool": ""}
	for k, v := range known {
		got[k] = v
	}
	for i := 0; i < len(args); i++ {
		name, value, given := strings.Cut(args[i], "=")
		old, ok := got[name]
		switch {
		case !ok:
			return nil, fmt.Errorf("不认识的参数 %s", args[i])
		case given:
		case old == "false" || old == "true":
			value = "true"
		case i+1 == len(args):
			return nil, fmt.Errorf("%s 后面缺一个值", name)
		default:
			i++
			value = args[i]
		}
		got[name] = value
	}
	return got, nil
}

func period(opt map[string]string) (int, *time.Location, error) {
	days, err := strconv.Atoi(opt["--days"])
	if err != nil || days < 1 || days > 400 {
		return 0, nil, errors.New("--days 要在 1 到 400 之间")
	}
	zone := time.Local
	if opt["--tz"] != "" {
		if zone, err = time.LoadLocation(opt["--tz"]); err != nil {
			return 0, nil, fmt.Errorf("不认识的时区 %s", opt["--tz"])
		}
	}
	return days, zone, nil
}

func bad(err error) int {
	fmt.Fprintln(os.Stderr, err)
	return 2
}

// scanLogs brings the counts up to date before they are shown.
func scanLogs(ctx context.Context, a *app.App) error {
	told, shown := time.Now(), false
	err := a.ScanUsage(ctx, func(st usage.ScanStatus) {
		if time.Since(told) < time.Second || st.Bytes == 0 {
			return
		}
		told, shown = time.Now(), true
		fmt.Fprintf(os.Stderr, "\r正在读取会话日志 %d%%（%d MB）", st.BytesDone*100/st.Bytes, st.Bytes>>20)
	})
	if shown {
		fmt.Fprint(os.Stderr, "\r\033[K")
	}
	if errors.Is(err, livefile.ErrLocked) {
		fmt.Fprintln(os.Stderr, "后台正在读取会话日志，以下是目前已有的统计。")
		return nil
	}
	return err
}

func usageCmd(a *app.App, args []string) int {
	opt, err := options(args, map[string]string{"--by": "day", "--days": "30", "--tz": "", "--json": "false", "--csv": "false"})
	if err != nil {
		return bad(err)
	}
	days, zone, err := period(opt)
	if err != nil {
		return bad(err)
	}
	if !slices.Contains([]string{"day", "project", "model"}, opt["--by"]) {
		return bad(errors.New("--by 可选 day、project、model"))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := scanLogs(ctx, a); err != nil {
		return fail(err)
	}
	if opt["--csv"] == "true" {
		return export(ctx, a, days, zone, usage.ExportTokens)
	}
	r, err := a.Usage(ctx, days, zone)
	if err != nil {
		return fail(err)
	}
	if opt["--json"] == "true" {
		return fail(json.NewEncoder(os.Stdout).Encode(r))
	}
	if len(r.Models) == 0 {
		fmt.Printf("近 %d 天没有读到会话日志里的用量。\n", days)
		return 0
	}
	fmt.Print(usageTable(r, opt["--by"], days))
	return 0
}

func export(ctx context.Context, a *app.App, days int, zone *time.Location, kind string) int {
	text, err := a.ExportUsage(ctx, days, zone, kind, "csv")
	if err != nil {
		return fail(err)
	}
	fmt.Print(text)
	return 0
}

func usageTable(r usage.Report, by string, days int) string {
	type row struct {
		name []string
		sum  usage.Sum
	}
	var rows []row
	var total usage.Sum
	add := func(to *usage.Sum, s usage.Sum) {
		to.Input += s.Input
		to.Output += s.Output
		to.CacheRead += s.CacheRead
		to.CacheWrite += s.CacheWrite
		to.CacheWriteLong += s.CacheWriteLong
		to.Requests += s.Requests
		to.Cost += s.Cost
		to.Unpriced += s.Unpriced
	}
	head := []string{"日期"}
	switch by {
	case "day":
		for _, d := range r.Days {
			if d.Total() == 0 {
				continue
			}
			if len(rows) == 0 || rows[len(rows)-1].name[0] != d.Day {
				rows = append(rows, row{name: []string{d.Day}})
			}
			add(&rows[len(rows)-1].sum, d.Sum)
		}
	default:
		head = []string{"工具", "项目"}
		lines := r.Projects
		if by == "model" {
			head[1], lines = "模型", r.Models
		}
		for _, l := range lines {
			rows = append(rows, row{name: []string{usage.ToolName(l.Tool), cmp.Or(l.Name, "（未知）")}, sum: l.Sum})
		}
	}
	table := [][]string{append(head, "折算", "输入", "输出", "缓存读", "缓存写", "请求")}
	line := func(name []string, s usage.Sum) {
		amount := usage.Money(s.Cost)
		switch {
		case s.Unpriced == s.Total():
			amount = "—"
		case s.Unpriced > 0:
			amount += "+"
		}
		table = append(table, append(slices.Clone(name), amount, usage.Count(s.Input), usage.Count(s.Output), usage.Count(s.CacheRead), usage.Count(s.CacheWrite+s.CacheWriteLong), strconv.FormatInt(s.Requests, 10)))
	}
	for _, x := range rows {
		add(&total, x.sum)
		line(x.name, x.sum)
	}
	name := make([]string, len(head))
	name[0] = "合计"
	line(name, total)
	out := fmt.Sprintf("近 %d 天，按公开 API 价折算（%s 的价格），不是账单\n\n%s", days, r.PricesAsOf, columns(table, len(head)))
	if total.Unpriced > 0 {
		out += fmt.Sprintf("\n%s token 来自没有公开价格的模型，只计数量，没有算进金额。\n", usage.Count(total.Unpriced))
	}
	return out
}

func historyCmd(a *app.App, args []string) int {
	opt, err := options(args, map[string]string{"--limits": "false", "--days": "90", "--tz": "", "--json": "false", "--csv": "false"})
	if err != nil {
		return bad(err)
	}
	days, zone, err := period(opt)
	if err != nil {
		return bad(err)
	}
	ctx := context.Background()
	limits := opt["--limits"] == "true"
	if opt["--csv"] == "true" {
		kind := usage.ExportCycles
		if limits {
			kind = usage.ExportLimits
		}
		return export(ctx, a, days, zone, kind)
	}
	r, err := a.Usage(ctx, days, zone)
	if err != nil {
		return fail(err)
	}
	switch {
	case opt["--json"] == "true" && limits:
		return fail(json.NewEncoder(os.Stdout).Encode(r.Limits))
	case opt["--json"] == "true":
		return fail(json.NewEncoder(os.Stdout).Encode(map[string]any{"accounts": r.Accounts, "switches": r.Switches, "findings": r.Findings}))
	case limits:
		fmt.Print(limitTable(r, days, zone))
	default:
		fmt.Print(historyText(r, days, zone))
	}
	return 0
}

func limitTable(r usage.Report, days int, zone *time.Location) string {
	if len(r.Limits) == 0 {
		return fmt.Sprintf("近 %d 天没有撞限额的记录。\n", days)
	}
	table := [][]string{{"开始", "恢复", "工具", "账号", "窗口"}}
	for _, l := range r.Limits {
		until := "未知"
		if l.Until > 0 {
			until = time.Unix(l.Until, 0).In(zone).Format("01-02 15:04")
		}
		if l.Running {
			until = "还没恢复，预计 " + until
		}
		table = append(table, []string{time.Unix(l.From, 0).In(zone).Format("01-02 15:04"), until, usage.ToolName(l.Tool), l.Label, l.Window})
	}
	return columns(table, len(table[0]))
}

func historyText(r usage.Report, days int, zone *time.Location) string {
	var b strings.Builder
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "· %s\n", f.Text)
	}
	if len(r.Findings) > 0 {
		b.WriteString("\n")
	}
	seen := false
	for _, ac := range r.Accounts {
		if len(ac.Windows) == 0 {
			continue
		}
		seen = true
		fmt.Fprintf(&b, "%s  %s", usage.ToolName(ac.Tool), ac.Label)
		if ac.Plan != "" {
			fmt.Fprintf(&b, "  %s", ac.Plan)
		}
		fmt.Fprintf(&b, "\n  近 %d 天撞限额 %d 次，切走 %d 次\n", days, ac.Limits, ac.Switches)
		for _, w := range ac.Windows {
			fmt.Fprintf(&b, "  %s：", w.Name)
			if w.Settled == 0 {
				b.WriteString("还没有结算过的周期")
			} else {
				fmt.Fprintf(&b, "%d 个周期平均用掉 %.0f%%，浪费 %.0f%%，用满 %d 个", w.Settled, w.Average, 100-w.Average, w.Full)
			}
			b.WriteString("\n")
			if w.Side {
				continue // --json and --csv have each of its periods
			}
			for _, c := range w.Cycles {
				from, to := time.Unix(c.Start, 0).In(zone).Format("01-02"), "进行中"
				if c.End > 0 {
					to = time.Unix(c.End, 0).In(zone).Format("01-02")
				}
				if c.Ended == "none" {
					fmt.Fprintf(&b, "    %s – %s  没有观测\n", from, to)
					continue
				}
				var notes []string
				if c.Ended == "open" {
					notes = append(notes, "进行中")
				}
				if c.Ended == "early" {
					notes = append(notes, "提前重置")
				}
				if c.Unsure {
					notes = append(notes, "最后一段没有观测，可能更多")
				}
				if c.Limits > 0 {
					notes = append(notes, fmt.Sprintf("撞限额 %d 次", c.Limits))
				}
				if c.Switches > 0 {
					notes = append(notes, fmt.Sprintf("切走 %d 次", c.Switches))
				}
				fmt.Fprintf(&b, "    %s – %s  %3d%%", from, to, int(c.Used))
				if len(notes) > 0 {
					b.WriteString("  " + strings.Join(notes, "，"))
				}
				b.WriteString("\n")
			}
		}
		b.WriteString("\n")
	}
	if !seen {
		return "还没有额度记录。qswitchd 每次查到额度时会记下，第一个周期重置后开始有结算。\n"
	}
	return b.String()
}

// columns lines up cells by the room they take in a terminal, where Chinese
// characters are twice as wide. The first left columns are names, the rest numbers.
func columns(rows [][]string, left int) string {
	width := func(s string) int {
		n := 0
		for _, r := range s {
			n++
			if r >= 0x2E80 && r <= 0xFFEF {
				n++
			}
		}
		return n
	}
	room := make([]int, len(rows[0]))
	for _, row := range rows {
		for i, cell := range row {
			room[i] = max(room[i], width(cell))
		}
	}
	var b strings.Builder
	for _, row := range rows {
		var line strings.Builder
		for i, cell := range row {
			pad := strings.Repeat(" ", room[i]-width(cell))
			if i >= left {
				cell, pad = pad, cell
			}
			if i > 0 {
				line.WriteString("  ")
			}
			line.WriteString(cell + pad)
		}
		b.WriteString(strings.TrimRight(line.String(), " ") + "\n")
	}
	return b.String()
}
