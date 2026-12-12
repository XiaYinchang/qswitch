package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"qswitch/internal/adapter"
	"qswitch/internal/livefile"
	"qswitch/internal/paths"
	"qswitch/internal/state"
)

const antigravityAppUsageHint = "桌面 App 可在「设置 → 模型配置」刷新当前登录的额度。"

// AntigravityNativeUsage is a user-requested observation. The official command
// does not identify the account, so this result never enters an account record.
func (a *App) AntigravityNativeUsage(ctx context.Context) string {
	accounts, _ := a.State.ListAccounts(string(adapter.Antigravity))
	desktop := antigravityDesktopUsage(a.UserHome, accounts, a.now())
	return strings.Join([]string{desktop, a.antigravityCLIUsage(ctx), antigravityAppUsageHint}, "\n")
}

func (a *App) antigravityCLIUsage(ctx context.Context) string {
	name := "agy"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin, err := exec.LookPath(filepath.Join(paths.DefaultBinDir(a.UserHome), name))
	if err != nil {
		bin, err = exec.LookPath(name)
	}
	if err != nil || !filepath.IsAbs(bin) {
		return "未找到本机 Antigravity CLI。"
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	// The CLI uses the live login throughout its read. Coordinate with
	// qswitch account changes without changing any credential or pointer.
	lock, err := livefile.AcquireContext(ctx, filepath.Join(a.DataDir, "locks", string(adapter.Antigravity)+".lock"))
	if err != nil {
		return "本次未能读取 CLI 当前登录的额度。"
	}
	defer lock.Close()
	cmd := exec.CommandContext(ctx, bin, "usage", "--json")
	cmd.Dir = a.UserHome
	cmd.WaitDelay = time.Second
	pipe, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err == nil {
		stop := context.AfterFunc(ctx, func() { _ = pipe.Close() })
		defer stop()
		const maxBytes = 1 << 20
		data, readErr := io.ReadAll(io.LimitReader(pipe, maxBytes+1))
		pipe.Close()
		if len(data) > maxBytes || readErr != nil {
			cancel()
		}
		if waitErr := cmd.Wait(); waitErr == nil && readErr == nil && len(data) <= maxBytes {
			if summary := antigravityUsageText(data); summary != "" {
				return summary
			}
		}
	}
	return "本机 CLI 未返回可识别的额度。"
}

func antigravityUsageText(data []byte) string {
	type limit struct {
		ID        string   `json:"id"`
		Window    string   `json:"window"`
		Fraction  *float64 `json:"remaining_fraction"`
		ResetTime string   `json:"reset_time"`
		Disabled  bool     `json:"disabled"`
	}
	var reply struct {
		Status  string `json:"status"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Groups []struct{ Buckets []limit }
			}
		}
	}
	if json.Unmarshal(data, &reply) != nil || reply.Status != "SUCCESS" || reply.Command.Name != "usage" {
		return ""
	}
	limits := map[string][]limit{}
	for _, group := range reply.Command.Data.Groups {
		for _, l := range group.Buckets {
			limits[l.ID] = append(limits[l.ID], l)
		}
	}
	var lines []string
	known := 0
	for _, group := range []struct{ id, name string }{{"gemini", "Gemini"}, {"3p", "Claude / GPT"}} {
		for _, w := range []struct{ id, name string }{{"5h", "5 小时"}, {"weekly", "周额度"}} {
			label := group.name + " " + w.name
			lines = append(lines, label+"余量未知")
			items := limits[group.id+"-"+w.id]
			if len(items) != 1 {
				continue
			}
			l := items[0]
			if l.Window != w.id {
				continue
			}
			if l.Disabled {
				lines[len(lines)-1] = label + "当前不适用"
				known++
				continue
			}
			if l.Fraction == nil || *l.Fraction < 0 || *l.Fraction > 1 {
				continue
			}
			remaining := *l.Fraction * 100
			line := label + "剩余 " + antigravityRemaining(remaining)
			if t, err := time.Parse(time.RFC3339Nano, l.ResetTime); err == nil && t.Unix() > 0 {
				line += "（重置 " + t.Local().Format("01-02 15:04 MST") + "）"
			}
			lines[len(lines)-1] = line
			known++
		}
	}
	if known == 0 {
		return ""
	}
	return "本机 Antigravity CLI 当前登录的额度\n" + strings.Join(lines, "\n")
}

// The desktop quota meter records a timestamped weekly observation for each
// email and model group. Read only enrolled emails and these display fields.
func antigravityDesktopUsage(home string, accounts []state.Account, now time.Time) string {
	const unavailable = "桌面 App 暂无可读取的已收录账号周额度记录。"
	path := filepath.Join(home, ".gemini", "antigravity", "quota_cycles_v1.json")
	info, err := os.Lstat(path)
	const maxSize = 8 << 20
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSize {
		return unavailable
	}
	file, err := os.Open(path)
	if err != nil {
		return unavailable
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxSize+1))
	if err != nil || len(data) > maxSize {
		return unavailable
	}
	var snapshot struct {
		Version  string
		Accounts map[string]struct {
			Groups map[string]struct {
				Window                string
				LastRemainingFraction *float64
				LastSeenAt            int64
				LastResetMs           int64
			}
		}
	}
	if json.Unmarshal(data, &snapshot) != nil || snapshot.Version != "1.0.0" {
		return unavailable
	}
	var rows []string
	for _, account := range accounts {
		record, ok := snapshot.Accounts[strings.ToLower(account.Email)]
		if !ok || account.Email == "" {
			continue
		}
		for _, group := range []struct{ key, label string }{{"gemini-models", "Gemini"}, {"claude-and-gpt-models", "Claude / GPT"}} {
			g := record.Groups[group.key]
			if g.Window != "weekly" || g.LastRemainingFraction == nil || *g.LastRemainingFraction < 0 || *g.LastRemainingFraction > 1 ||
				g.LastSeenAt <= 0 || g.LastSeenAt > now.UnixMilli() || (g.LastResetMs > 0 && g.LastResetMs <= g.LastSeenAt) {
				continue
			}
			line := fmt.Sprintf("%s · %s 周额度剩余 %s（记录于 %s", account.Email, group.label, antigravityRemaining(*g.LastRemainingFraction*100), time.UnixMilli(g.LastSeenAt).Format("01-02 15:04 MST"))
			if g.LastResetMs > 0 && g.LastResetMs <= now.UnixMilli() {
				line += "，该窗口已结束"
			}
			rows = append(rows, line+"）")
		}
	}
	if len(rows) == 0 {
		return unavailable
	}
	return "桌面 App 上次记录\n" + strings.Join(rows, "\n")
}

func antigravityRemaining(percent float64) string {
	switch {
	case percent > 0 && percent < 1:
		return "<1%"
	case percent > 99 && percent < 100:
		return ">99%"
	default:
		return fmt.Sprintf("%.0f%%", percent)
	}
}
