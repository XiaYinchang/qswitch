package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"qswitch/internal/adapter"
	"qswitch/internal/adapter/antigravity"
	"qswitch/internal/app"
	"qswitch/internal/buildinfo"
	"qswitch/internal/managed"
	"qswitch/internal/paths"
	"qswitch/internal/quota"
	"qswitch/internal/web"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 1 && (args[0] == "version" || args[0] == "--version") {
		fmt.Println(buildinfo.Version)
		return 0
	}
	if len(args) == 0 {
		help()
		return 2
	}
	selected, err := validateArguments(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	home, _ := os.UserHomeDir()
	if args[0] == "web" {
		return webCmd(paths.DataDir(home), args[1:])
	}
	bins := []string{lookSelf(), lookSibling("qswitchd")}
	a, err := app.Open(home, os.Getenv("QSWITCH_DIR"), nil, bins, nil, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer a.Close()
	if selected != "" {
		if err := a.SetManagedTools([]adapter.Tool{selected}); err != nil {
			return fail(err)
		}
	}

	cmd := args[0]
	rest := args[1:]
	switch cmd {
	case "run":
		if err := a.CheckAction(selected, "run"); err != nil {
			return fail(err)
		}
		if len(rest) > 0 && (rest[0] == "antigravity" || rest[0] == "agy") {
			bin, err := exec.LookPath("agy")
			if err != nil {
				return fail(fmt.Errorf("antigravity: official agy CLI not found: %w", err))
			}
			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP)
			defer stop()
			err = antigravity.RunCLI(ctx, a.DataDir, bin, rest[1:])
			var exited *exec.ExitError
			if errors.As(err, &exited) && exited.ExitCode() >= 0 {
				return exited.ExitCode()
			}
			return fail(err)
		}
		if len(rest) == 0 || rest[0] != "claude" {
			fmt.Fprintln(os.Stderr, "usage: qswitch run antigravity [agy arguments...] | qswitch run claude [--resume-continuation=idle|continue] [Claude arguments...]")
			return 2
		}
		bin, err := exec.LookPath("claude")
		if err != nil {
			return fail(fmt.Errorf("claude: official CLI not found: %w", err))
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGHUP)
		defer stop()
		initial := ""
		claudeArgs := make([]string, 0, len(rest)-1)
		for i := 1; i < len(rest); i++ {
			arg := rest[i]
			if arg == "--" {
				claudeArgs = append(claudeArgs, rest[i:]...)
				break
			}
			if arg == "--resume-continuation" || strings.HasPrefix(arg, "--resume-continuation=") {
				if initial != "" {
					return fail(fmt.Errorf("--resume-continuation may be specified only once"))
				}
				if arg == "--resume-continuation" {
					i++
					if i == len(rest) {
						return fail(fmt.Errorf("--resume-continuation requires idle or continue"))
					}
					initial = rest[i]
				} else {
					initial = strings.TrimPrefix(arg, "--resume-continuation=")
				}
				if initial != "idle" && initial != "continue" {
					return fail(fmt.Errorf("--resume-continuation requires idle or continue"))
				}
				continue
			}
			claudeArgs = append(claudeArgs, arg)
		}
		return fail(managed.Run(ctx, managed.Options{DataDir: a.DataDir, ClaudeBin: bin, Args: claudeArgs, InitialContinuation: initial}))
	case "sessions":
		if id, ok := flagVal(rest, "--forget"); ok || has(rest, "--forget") {
			if id == "" {
				fmt.Fprintln(os.Stderr, "usage: qswitch sessions --forget <runner>")
				return 2
			}
			// A record whose child was never seen to exit may belong to a
			// Claude that still runs; the process list decides, and a
			// failure to read it keeps the record.
			ad := a.Adapters[adapter.Claude]
			running := func(pid int) bool {
				h, err := ad.ManualBlockers(a.UserHome)
				if err != nil {
					return true
				}
				for _, p := range h.Manual {
					if p.PID == pid {
						return true
					}
				}
				return false
			}
			s, err := managed.Forget(a.DataDir, id, running)
			if err != nil {
				return fail(err)
			}
			fmt.Printf("forgot the record of session %s (runner %s)\n", s.SessionID, s.ID[:min(12, len(s.ID))])
			return 0
		}
		sessions, err := managed.Status(a.DataDir)
		if err != nil {
			return fail(err)
		}
		if has(rest, "--json") {
			return fail(json.NewEncoder(os.Stdout).Encode(sessions))
		}
		for _, session := range sessions {
			// The runner id names the record's directory under managed-claude,
			// which manual recovery removes; the first 12 characters find it.
			fmt.Printf("claude session=%s runner=%s pid=%d ready=%v continue=%v exited=%v reason=%s recovery=%s\n", session.SessionID, session.ID[:min(12, len(session.ID))], session.ChildPID, session.Ready, session.NeedsContinue, session.Exited, session.Reason, session.Recovery)
		}
		return 0
	case "init":
		return fail(a.Init())
	case "capture":
		failed := false
		tools := a.ManagedTools()
		if t, ok := flagTool(rest); ok {
			tools = []adapter.Tool{t}
		}
		for _, t := range tools {
			blobs, warn, err := a.Capture(t)
			if err != nil {
				fmt.Fprintf(os.Stderr, "%s: %v\n", t, err)
				failed = true
				continue
			}
			for _, b := range blobs {
				fmt.Printf("captured %s %s %s incomplete=%v stale_cli=%v\n", t, app.IdentityLabel(b.Identity), b.Identity.StableID, b.Incomplete, b.StaleCLI)
			}
			for _, w := range warn {
				fmt.Fprintf(os.Stderr, "warning: %s\n", w)
			}
		}
		if failed {
			return 1
		}
		return 0
	case "list":
		tool := ""
		if t, ok := flagTool(rest); ok {
			tool = string(t)
		}
		fmt.Print(a.List(tool))
		return 0
	case "status":
		return printStatus(a, selected, has(rest, "--json"))
	case "usage":
		return usageCmd(a, rest)
	case "history":
		return historyCmd(a, rest)
	case "doctor":
		if selected != "" {
			fmt.Print(a.DoctorTool(context.Background(), selected))
			return 0
		}
		fmt.Print(a.Doctor())
		return 0
	case "serve":
		addr := a.Cfg.WebAddr()
		if v, ok := flagVal(rest, "--addr"); ok {
			a.Cfg.Web.Addr = v
			addr = v
		}
		if existing, err := web.ServingInstance(addr); err == nil {
			if existing.ID != a.Instance().ID {
				return fail(errors.New("address is serving a different qswitch instance; select this instance’s configured address"))
			}
			fmt.Printf("页面已经在跑：http://%s\n（一般是 qswitchd 占着这个端口，直接打开即可）\n", addr)
			return 0
		}
		fmt.Printf("qswitch web http://%s\n", addr)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go a.RunUsage(ctx)
		err := web.New(a, addr).Run(ctx)
		if err != nil && strings.Contains(err.Error(), "address already in use") {
			fmt.Printf("端口 %s 被占用，未能核实目标实例，请检查该实例的监听地址。\n", addr)
			return 1
		}
		return fail(err)
	case "probe":
		tools := a.ManagedTools()
		if t, ok := flagTool(rest); ok {
			tools = []adapter.Tool{t}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		if ref, ok := flagVal(rest, "--account"); ok {
			res, err := a.ProbeAccountRef(ctx, selected, ref)
			if err != nil {
				return fail(err)
			}
			return fail(json.NewEncoder(os.Stdout).Encode(res))
		}
		for _, t := range tools {
			a.KeepAlive(ctx, t)
			a.ProbeLocal(t)
			a.ProbeHTTP(ctx, t, true)
			a.ProbeRecovered(ctx, t, true)
		}
		return printStatus(a, selected, has(rest, "--json"))
	case "switch":
		if len(rest) < 2 {
			fmt.Fprintln(os.Stderr, "usage: qswitch switch <tool> <id|account> [--force-align] [--allow-stale-cli] [--kill-cli] [--cli-only]")
			fmt.Fprintln(os.Stderr, "  桌面空闲无法确认时阻止切换；请先退出关联桌面 App")
			fmt.Fprintln(os.Stderr, "  --cli-only 只写 CLI 登录文件，不动桌面 App")
			fmt.Fprintln(os.Stderr, "  same email with personal+team workspaces: pass chatgpt_account_id")
			return 2
		}
		t, err := adapter.ParseTool(rest[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		opts := adapter.RestoreOpts{
			ForceAlign:    has(rest, "--force-align"),
			AllowStaleCLI: has(rest, "--allow-stale-cli"),
			CLIOnly:       has(rest, "--cli-only"),
		}
		err = a.Switch(t, rest[1], opts, has(rest, "--kill-cli"))
		if t == adapter.Antigravity && err == nil {
			fmt.Println("Antigravity 账号已切换。如果桌面 App 仍显示旧邮箱，请在 App 中选择 Reload。")
		}
		return fail(err)
	case "apply":
		var t adapter.Tool
		if x, ok := flagTool(rest); ok {
			t = x
		}
		return fail(a.Apply(t, has(rest, "--kill-cli")))
	case "enable-auto":
		return setAuto(a, rest, true)
	case "disable-auto":
		return setAuto(a, rest, false)
	case "login":
		if len(rest) < 1 {
			fmt.Fprintln(os.Stderr, "usage: qswitch login codex|grok|claude")
			fmt.Fprintln(os.Stderr, "  codex/grok: 走官方 Device Code，不登出当前会话。")
			fmt.Fprintln(os.Stderr, "  claude: 当前终端完成官方 OAuth，隔离登录并自动收录。")
			return 2
		}
		t, err := adapter.ParseTool(rest[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		ctx, cancel := context.WithTimeout(context.Background(), 16*time.Minute)
		defer cancel()
		var (
			id   adapter.Identity
			lerr error
		)
		switch t {
		case adapter.Codex:
			fmt.Fprintln(os.Stderr, "加号使用官方 Codex Device Code。不要在 ChatGPT.app 里换号，不要跑 codex logout。")
			id, lerr = a.LoginCodex(ctx, func(code, url string) {
				fmt.Printf("\nFollow these steps to sign in with ChatGPT using device code authorization:\n\n1. Open this link in your browser and sign in to your account\n   %s\n\n2. Enter this one-time code (expires in 15 minutes)\n   %s\n\nContinue only if you started this login in qswitch. If a website or another person gave you this code, cancel.\n", url, code)
			})
		case adapter.Grok:
			fmt.Fprintln(os.Stderr, "加号使用官方 Grok Device Code。不要在当前 grok 里换号，不要跑 grok logout。")
			id, lerr = a.LoginGrok(ctx, func(code, url string) {
				fmt.Printf("\nTo sign in, open this URL in your browser:\n   %s\n\nThen enter this code:\n   %s\n\nContinue only if you started this login in qswitch. If a website or another person gave you this code, cancel.\n", url, code)
			})
		case adapter.Claude:
			loginCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
			defer stop()
			id, lerr = a.LoginClaude(loginCtx, func(msg string) {
				fmt.Printf("\n%s\n", msg)
			})
		default:
			fmt.Fprintln(os.Stderr, "only `qswitch login codex`, `qswitch login grok`, and `qswitch login claude` are implemented")
			return 2
		}
		if lerr != nil {
			return fail(lerr)
		}
		fmt.Printf("enrolled %s %s %s (%s)\n", t, id.Email, id.StableID, loginEffect(a, t, id.StableID))
		return 0
	case "forget":
		if len(rest) < 2 {
			fmt.Fprintln(os.Stderr, "usage: qswitch forget <tool> <id|account>")
			return 2
		}
		t, err := adapter.ParseTool(rest[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 2
		}
		return fail(a.Forget(t, rest[1]))
	case "web":
		return webCmd(a.DataDir, rest)
	case "version", "--version":
		fmt.Println("qswitch 0.1.0")
		return 0
	default:
		help()
		return 2
	}
}

// loginEffect says what signing in changed for the client itself.
func loginEffect(a *app.App, tool adapter.Tool, id string) string {
	p, err := a.State.GetPointer(string(tool))
	if err != nil || p.StableID != id {
		return "current login unchanged"
	}
	if ac, err := a.State.GetAccount(string(tool), id); err == nil && ac.LastQuotaClass == string(quota.Expired) {
		return "the running client still uses the login that ended; quit it and sign in once more"
	}
	return "the account in use"
}

// webCmd sets the page login. The password is asked twice with echo off, or
// read as one line from stdin with --stdin for scripts.
func webCmd(dataDir string, rest []string) int {
	if len(rest) < 2 || rest[0] != "set-password" {
		fmt.Fprintln(os.Stderr, "usage: qswitch web set-password <用户名> [--stdin]")
		return 2
	}
	user := rest[1]
	var password string
	if len(rest) > 2 && rest[2] == "--stdin" {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fail(err)
		}
		password = strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	} else {
		first, err := readSecret("新密码：")
		if err != nil {
			return fail(err)
		}
		again, err := readSecret("再输一次：")
		if err != nil {
			return fail(err)
		}
		if first != again {
			return fail(errors.New("两次输入不一致"))
		}
		password = first
	}
	if err := web.SetPassword(dataDir, user, password); err != nil {
		return fail(err)
	}
	fmt.Printf("已设置页面登录：用户 %s。所有已登录的浏览器需要重新登录。\n", user)
	return 0
}

func setAuto(a *app.App, rest []string, on bool) int {
	var tool adapter.Tool
	if t, ok := flagTool(rest); ok {
		tool = t
	}
	if err := a.SetAuto(tool, on); err != nil {
		return fail(err)
	}
	for _, tv := range a.Overview().Tools {
		if tool == "" || tv.Tool == string(tool) {
			fmt.Printf("%s auto=%v configured=%v\n", tv.Tool, tv.Auto, tv.Enabled)
			if on && !tv.Auto {
				fmt.Println("自动切换尚未生效：全局开关已关闭，或当前平台不支持此操作")
			}
		}
	}
	return 0
}

func flagVal(args []string, name string) (string, bool) {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return args[i+1], true
		}
		if strings.HasPrefix(a, name+"=") {
			return strings.TrimPrefix(a, name+"="), true
		}
	}
	return "", false
}

func flagTool(args []string) (adapter.Tool, bool) {
	for i, a := range args {
		if a == "--tool" && i+1 < len(args) {
			t, err := adapter.ParseTool(args[i+1])
			return t, err == nil
		}
		if strings.HasPrefix(a, "--tool=") {
			t, err := adapter.ParseTool(strings.TrimPrefix(a, "--tool="))
			return t, err == nil
		}
	}
	return "", false
}

func has(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}

func fail(err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(os.Stderr, err)
	return 1
}

func lookSelf() string {
	p, err := os.Executable()
	if err != nil {
		return ""
	}
	p, _ = filepath.EvalSymlinks(p)
	return p
}

func lookSibling(name string) string {
	dir := filepath.Dir(lookSelf())
	p := filepath.Join(dir, name)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

func printStatus(a *app.App, selected adapter.Tool, asJSON bool) int {
	var native string
	if selected == adapter.Antigravity {
		native = a.AntigravityNativeUsage(context.Background())
	}
	if asJSON {
		view := a.Overview()
		view.NativeUsage = native
		return fail(json.NewEncoder(os.Stdout).Encode(view))
	}
	fmt.Print(a.Status())
	if native != "" {
		fmt.Println(native)
	}
	return 0
}

func help() {
	fmt.Fprintf(os.Stderr, `qswitch — 多账号配额轮换器

  qswitch init
  qswitch capture [--tool codex|grok|cursor|devin|zcode|kimi|claude|antigravity]
  qswitch login codex          # Device Code 加号，不登出当前 ChatGPT 会话
  qswitch login grok           # Device Code 加号，不登出当前 Grok 会话
  qswitch login claude         # 当前终端授权并自动收录，不改变当前登录
  qswitch run claude [args...] # 受管会话：安全切号后恢复原会话
  qswitch run antigravity [args...] # 启动原生 agy，会话空闲时与桌面共用账号切换
  qswitch sessions [--json] [--forget <runner>]  # 查看受管会话及切换阻塞原因；删掉已结束会话留下的记录
  qswitch list [--tool ...]
  qswitch status [--tool ...] [--json]  # JSON 含账号额度明细
  qswitch probe [--tool ...] [--account <id|account>] [--json]
  qswitch usage [--by day|project|model] [--days 30] [--tool ...] [--json|--csv]  # 本机 token 用量，按公开 API 价折算
  qswitch history [--limits] [--days 90] [--tool ...] [--json|--csv]  # 每个号各周期用掉多少、撞限额的时段
  qswitch switch <tool> <id|account> [--force-align] [--allow-stale-cli] [--kill-cli]
  qswitch apply [--tool ...] [--kill-cli]
  qswitch enable-auto [--tool ...]
  qswitch disable-auto [--tool ...]
  qswitch forget <tool> <id|account>
  qswitch doctor [--tool ...]
  qswitch serve [--tool ...] [--addr 127.0.0.1:7432]
  qswitch web set-password <用户名> [--stdin]   # 页面登录密码；改密码后所有浏览器重新登录

Antigravity：统一管理本机桌面 App 和 CLI 账号，等待会话空闲后切换。
只有 Gemini 与第三方模型两组额度都耗尽时才自动切号；单组耗尽时保留当前账号。
`)
}
