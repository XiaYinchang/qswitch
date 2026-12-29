package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"qswitch/internal/adapter"
	"qswitch/internal/adapter/antigravity"
	"qswitch/internal/adapter/claude"
	"qswitch/internal/adapter/codex"
	"qswitch/internal/adapter/cursoradp"
	"qswitch/internal/adapter/devin"
	"qswitch/internal/adapter/grok"
	"qswitch/internal/adapter/kimi"
	"qswitch/internal/adapter/zcode"
	"qswitch/internal/busy"
	"qswitch/internal/clock"
	"qswitch/internal/config"
	"qswitch/internal/hostapp"
	"qswitch/internal/livefile"
	"qswitch/internal/managed"
	"qswitch/internal/notify"
	"qswitch/internal/paths"
	"qswitch/internal/quota"
	"qswitch/internal/secutil"
	"qswitch/internal/state"
	"qswitch/internal/usage"
	"qswitch/internal/vault"
)

type App struct {
	instanceID    string
	scopeMu       sync.RWMutex
	managedTools  []adapter.Tool
	captureErrors map[adapter.Tool]string
	UserHome      string
	DataDir       string
	Cfg           config.Config
	Vault         *vault.Store
	State         *state.DB
	Adapters      map[adapter.Tool]adapter.Adapter
	HTTP          quota.HTTP
	Notify        notify.Notifier
	Clock         clock.Clock
	Bins          []string
	ListProcs     func() ([]adapter.Proc, error)
	Host          hostapp.Controller

	cfgMu                   sync.RWMutex
	fpMu                    sync.Mutex
	deskMu                  sync.Mutex
	lastFP                  map[adapter.Tool][32]byte
	deskFP                  [32]byte
	deskFPOk                bool
	lastDeskAt              time.Time
	captureRetryAt          map[adapter.Tool]time.Time
	zcodeCapturePaused      bool
	zcodePauseRevision      int64
	zcodePauseRevisionKnown bool
	antigravityCaptureError string
	claudeWriteLive         func(string, []byte, os.FileMode) error
	reportMu                sync.Mutex
	reportRequests          chan reportRequest
	reportDone              chan struct{}

	// Log, when set, gets a line each time a switch's progress changes.
	Log       func(format string, args ...any)
	logMu     sync.Mutex
	switchLog map[adapter.Tool]string

	usage usageState
}

func Open(userHome, dataDir string, keys secutil.KeyProvider, bins []string, n notify.Notifier, list func() ([]adapter.Proc, error)) (*App, error) {
	if userHome == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		userHome = h
	}
	if dataDir == "" {
		dataDir = paths.DataDir(userHome)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	instanceID, err := persistentInstanceID(dataDir)
	if err != nil {
		return nil, err
	}
	cfg, err := initialConfig(dataDir)
	if err != nil {
		return nil, err
	}
	st, err := state.Open(filepath.Join(dataDir, "state.db"))
	if err != nil {
		return nil, err
	}
	if keys == nil {
		if secutil.InTest() {
			keys = &secutil.Memory{}
		} else if runtime.GOOS == "darwin" {
			keys = &secutil.Cached{Provider: secutil.Darwin{}}
		} else {
			keys = secutil.File{Path: filepath.Join(dataDir, "wrap.key")}
		}
	}
	if n == nil {
		n = notify.OS{Enabled: cfg.Notify.Enabled}
	}
	if list == nil {
		list = func() ([]adapter.Proc, error) { return (busy.PS{}).List() }
	}
	a := &App{
		instanceID:     instanceID,
		UserHome:       userHome,
		DataDir:        dataDir,
		Cfg:            cfg,
		Vault:          &vault.Store{Dir: dataDir, Keys: keys, Bins: bins},
		State:          st,
		HTTP:           quota.HTTP{},
		Notify:         n,
		Clock:          clock.Real{},
		Bins:           bins,
		ListProcs:      list,
		Host:           hostapp.Default(),
		lastFP:         map[adapter.Tool][32]byte{},
		captureRetryAt: map[adapter.Tool]time.Time{},
		usage:          usageState{wanted: make(chan struct{}, 1)},
	}
	a.Adapters = map[adapter.Tool]adapter.Adapter{
		adapter.Codex:       codex.Adapter{List: list},
		adapter.Grok:        grok.Adapter{List: list},
		adapter.Cursor:      cursoradp.Adapter{List: list},
		adapter.Devin:       devin.Adapter{List: list},
		adapter.Kimi:        kimi.Adapter{List: list},
		adapter.ZCode:       zcode.Adapter{},
		adapter.Claude:      claude.Adapter{List: list, DataDir: dataDir},
		adapter.Antigravity: &antigravity.Adapter{List: list, DataDir: dataDir},
	}
	return a, nil
}

func (a *App) Close() error {
	a.closeUsage()
	if a.State != nil {
		return a.State.Close()
	}
	return nil
}

func (a *App) now() time.Time {
	if a.Clock == nil {
		return time.Now()
	}
	return a.Clock.Now()
}

func (a *App) Init() error {
	for _, dir := range []string{paths.VaultDir(a.DataDir), paths.LocksDir(a.DataDir), paths.LogsDir(a.UserHome)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	if _, err := a.Vault.Keys.GetOrCreate(a.Bins); err != nil {
		return err
	}
	if runtime.GOOS != "darwin" {
		// launchd is macOS-only; Linux deployments use systemd (contrib/systemd).
		return nil
	}
	bin := filepath.Join(paths.DefaultBinDir(a.UserHome), paths.DefaultBin)
	for _, b := range a.Bins {
		if filepath.Base(b) == paths.DefaultBin && b != "" {
			bin = b
			break
		}
	}
	return paths.WriteLaunchdPlist(
		paths.GeneratedPlistPath(a.DataDir),
		bin,
		a.DataDir,
		paths.LogPath(a.UserHome),
		paths.ErrLogPath(a.UserHome),
	)
}

func (a *App) Capture(tool adapter.Tool) (blobs []adapter.Blob, warn []adapter.Warning, captureErr error) {
	defer func() {
		if tool == adapter.ZCode && captureErr != nil {
			a.setCaptureError(tool, captureErr)
		}
	}()
	if err := a.CheckAction(tool, "capture"); err != nil {
		return nil, nil, err
	}
	lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", string(tool)+".lock"))
	if err != nil {
		return nil, nil, err
	}
	defer lock.Close()
	var zcodeFP [32]byte
	if tool == adapter.ZCode {
		zcodeFP, err = a.liveFingerprint(tool)
		if err != nil {
			return nil, nil, err
		}
	}
	blobs, warn, err = a.captureBlobs(tool)
	if err != nil {
		return nil, warn, err
	}
	if tool == adapter.ZCode && len(blobs) == 0 {
		return nil, warn, errors.New("zcode: 未收录到有效账号，请重试")
	}
	desync := len(blobs) > 1
	for _, b := range blobs {
		if err := a.saveBlob(b); err != nil {
			return blobs, warn, err
		}
		if tool == adapter.Kimi {
			if err := a.recordRefreshResult(tool, b.Identity.StableID, false, nil); err != nil {
				return blobs, warn, err
			}
		}
	}
	if tool == adapter.Claude {
		for _, b := range blobs {
			a.clearRenewedClaudeExpiry(blobs, b.Identity.StableID)
		}
	}
	p, _ := a.State.GetPointer(string(tool))
	p.Tool = string(tool)
	if tool == adapter.Cursor {
		p.Desync = desync
	}
	before := p.StableID
	if id := liveCLIIdentity(blobs); id != "" && p.StableID != id {
		p.StableID = id
		p.Gen++
	}
	if err := a.State.SetPointer(p); err != nil {
		return blobs, warn, err
	}
	a.recordSwitch(tool, before, p.StableID, usage.SwitchLogin)
	if tool == adapter.ZCode {
		after, err := a.liveFingerprint(tool)
		if err != nil {
			return blobs, warn, err
		}
		if after != zcodeFP {
			return blobs, warn, errors.New("zcode: 登录状态在收录期间发生变化，请重新收录")
		}
		if err := a.State.RememberSelfWrite("capture:zcode", zcodeFP, a.now()); err != nil {
			return blobs, warn, err
		}
		a.completeZCodeCapture(zcodeFP)
	}
	return blobs, warn, nil
}

func (a *App) captureBlobs(tool adapter.Tool) (result []adapter.Blob, warnings []adapter.Warning, captureErr error) {
	defer func() { a.setCaptureError(tool, captureErr) }()
	if tool == adapter.Kimi {
		if err := a.recoverKimiLocked(nil); err != nil {
			return nil, nil, err
		}
	}
	if tool == adapter.Claude {
		if err := a.recoverClaudeLocked(nil); err != nil {
			return nil, nil, err
		}
	}
	blobs, warn, err := a.Adapters[tool].Capture(a.UserHome)
	if tool == adapter.Antigravity {
		a.setAntigravityCaptureError(err)
	}
	if err != nil {
		return blobs, warn, err
	}
	if tool == adapter.Kimi {
		return a.enrichKimiCapture(blobs, warn)
	}
	if tool == adapter.Claude {
		return a.enrichClaudeCapture(blobs, warn)
	}
	if tool == adapter.Devin {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		for i := range blobs {
			blobs[i], err = a.enrichDevin(ctx, blobs[i])
			if err != nil {
				return nil, warn, err
			}
		}
	}
	return blobs, warn, nil
}

func (a *App) enrichDevin(ctx context.Context, b adapter.Blob) (adapter.Blob, error) {
	c, err := devin.CredsFromBlob(b)
	if err != nil {
		return b, errors.New("devin: invalid credential snapshot")
	}
	raw, status, err := a.HTTP.DevinBody(ctx, c.APIKey, c.Server)
	if err == nil && status == 200 {
		id := devin.EnrichIdentity(adapter.Identity{Tool: adapter.Devin}, raw)
		if id.StableID != "" {
			if _, err := a.State.GetAccount(string(adapter.Devin), id.StableID); err == nil {
				if err := a.recordRefreshResult(adapter.Devin, id.StableID, false, nil); err != nil {
					return b, err
				}
			}
			return devin.WriteIdentity(b, id)
		}
	}
	// Capture's key hash is temporary. Reuse an identity established earlier
	// only when its encrypted snapshot contains the same key and API server.
	accounts, err := a.State.ListAccounts(string(adapter.Devin))
	if err != nil {
		return b, fmt.Errorf("devin: read saved identities: %w", err)
	}
	var known adapter.Identity
	for _, ac := range accounts {
		if ac.StableID == "" || ac.StableID == b.Identity.StableID {
			continue
		}
		saved, err := a.loadBlob(adapter.Devin, ac.StableID)
		if err != nil || saved.Identity.StableID != ac.StableID {
			continue
		}
		previous, err := devin.CredsFromBlob(saved)
		if err != nil || previous.APIKey != c.APIKey || strings.TrimRight(previous.Server, "/") != strings.TrimRight(c.Server, "/") {
			continue
		}
		if known.StableID != "" && known.StableID != saved.Identity.StableID {
			return b, errors.New("devin: saved identities conflict; retry capture when the service is available")
		}
		known = saved.Identity
	}
	if known.StableID != "" {
		return devin.WriteIdentity(b, known)
	}
	return b, errors.New("devin: cannot verify account identity; retry capture when the service is available")
}

func liveCLIIdentity(blobs []adapter.Blob) string {
	for _, b := range blobs {
		if b.Incomplete || b.Identity.StableID == "" || strings.HasPrefix(b.Identity.StableID, "desktop:") {
			continue
		}
		return b.Identity.StableID
	}
	return ""
}

func (a *App) saveBlob(b adapter.Blob) error {
	if b.Tool == adapter.Kimi {
		return a.saveKimiBlob(b)
	}
	if b.Tool == adapter.Claude {
		return a.saveClaudeBlob(b)
	}
	if err := a.saveBlobUnchecked(b); err != nil {
		return err
	}
	if b.Tool == adapter.Antigravity {
		// Native login/renewal supplies verified fresh credentials. Do not
		// keep a previous authentication failure's long retry delay.
		if raw, err := antigravity.CredentialsFromBlob(b); err == nil {
			if c, err := antigravity.ParseCredential(raw); err == nil && c.Token.Expiry.After(a.now().Add(5*time.Minute)) {
				return a.recordRefreshResult(b.Tool, b.Identity.StableID, false, nil)
			}
		}
	}
	return nil
}

func (a *App) saveBlobUnchecked(b adapter.Blob) error {
	id, err := a.Adapters[b.Tool].IdentityOf(b)
	if err != nil {
		return err
	}
	if strings.TrimSpace(id.StableID) == "" {
		return errors.New("account identity must be verified before saving")
	}
	if err := a.Vault.Put(string(b.Tool), id.StableID, b.Payload); err != nil {
		return err
	}
	old, _ := a.State.GetAccount(string(b.Tool), id.StableID)
	plan := quota.MergePlan(old.PlanHint, quota.DisplayPlan(string(b.Tool), id.PlanHint))
	return a.State.UpsertAccount(state.Account{
		Tool:           string(b.Tool),
		StableID:       id.StableID,
		Email:          id.Email,
		Phone:          id.Phone,
		DisplayName:    id.DisplayName,
		PlanHint:       plan,
		Incomplete:     b.Incomplete,
		StaleCLI:       b.StaleCLI,
		LastCapturedAt: a.now().Unix(),
		VaultGen:       1,
	})
}

func (a *App) loadBlob(tool adapter.Tool, ref string) (adapter.Blob, error) {
	id, err := a.resolveAccount(string(tool), ref)
	if err != nil {
		return adapter.Blob{}, err
	}
	raw, err := a.Vault.Get(string(tool), id)
	if _, unknown := a.State.GetAccount(string(tool), id); unknown != nil && errors.Is(err, os.ErrNotExist) {
		return adapter.Blob{}, fmt.Errorf("没有收录这个 %s 账号：%s（运行 qswitch list --tool %s 查看有哪些）", usage.ToolName(string(tool)), ref, tool)
	}
	if err != nil {
		return adapter.Blob{}, fmt.Errorf("account %s/%s: %w", tool, ref, err)
	}
	ac, _ := a.State.GetAccount(string(tool), id)
	ad := a.Adapters[tool]
	b := adapter.Blob{Tool: tool, Payload: raw, Incomplete: ac.Incomplete, StaleCLI: ac.StaleCLI}
	ident, err := ad.IdentityOf(b)
	if err != nil {
		return b, err
	}
	b.Identity = ident
	return b, nil
}

func (a *App) resolveAccount(tool, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("empty account ref")
	}
	accs, err := a.State.ListAccounts(tool)
	if err != nil {
		return "", err
	}
	for _, ac := range accs {
		if ac.StableID == ref {
			return ac.StableID, nil
		}
	}
	if len(ref) >= 8 {
		var pref []state.Account
		for _, ac := range accs {
			if strings.HasPrefix(ac.StableID, ref) {
				pref = append(pref, ac)
			}
		}
		if len(pref) == 1 {
			return pref[0].StableID, nil
		}
		if len(pref) > 1 {
			return "", ambiguousRef(tool, ref, pref)
		}
	}
	var hits []state.Account
	for _, ac := range accs {
		if accountRefMatch(ac, ref) {
			hits = append(hits, ac)
		}
	}
	if len(hits) == 1 {
		return hits[0].StableID, nil
	}
	if len(hits) > 1 {
		return "", ambiguousRef(tool, ref, hits)
	}
	return ref, nil
}

func accountRefMatch(ac state.Account, ref string) bool {
	if ac.PlanHint != "" && strings.EqualFold(ac.PlanHint, ref) {
		return true
	}
	for _, label := range []string{ac.Email, ac.Phone, ac.DisplayName} {
		if label == "" {
			continue
		}
		if label == ref {
			return true
		}
		if ac.PlanHint != "" {
			if strings.EqualFold(label+"/"+quota.DisplayPlan(ac.Tool, ac.PlanHint), ref) {
				return true // as list and the page write it
			}
			label += "/" + ac.PlanHint
			if label == ref || (len(ac.StableID) >= 8 && ref == label+"/"+ac.StableID[:8]) {
				return true
			}
		}
	}
	return false
}

func ambiguousRef(tool, ref string, hits []state.Account) error {
	var b strings.Builder
	fmt.Fprintf(&b, "ambiguous %s %q; pass a stable_id from these accounts:\n", tool, ref)
	for _, ac := range hits {
		fmt.Fprintf(&b, "  %s  plan=%s  %s\n", accountLabel(ac), ac.PlanHint, ac.StableID)
	}
	return errors.New(b.String())
}

func (a *App) Switch(tool adapter.Tool, ref string, opts adapter.RestoreOpts, killCLI bool) (retErr error) {
	if err := a.CheckAction(tool, "switch"); err != nil {
		return err
	}
	lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", string(tool)+".lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	if tool != adapter.Claude {
		return a.switchLocked(tool, ref, opts, killCLI, nil)
	}
	if !killCLI {
		h, err := a.switchBlockers(tool)
		if err != nil {
			return err
		}
		if h.ManualBusy() {
			return &adapter.BusyError{Holders: h}
		}
	}
	p, err := a.State.GetPointer(string(tool))
	if err != nil {
		return err
	}
	blob, err := a.loadBlob(tool, ref)
	if err != nil {
		return err
	}
	generation := fmt.Sprintf("manual:%s:%s:%d", p.StableID, blob.Identity.StableID, a.now().UnixNano())
	committed := false
	defer func() {
		retErr = errors.Join(retErr, managed.Release(a.DataDir, generation, committed))
	}()
	var ready bool
	prepare := func() bool {
		var h adapter.Holders
		h, err = a.switchBlockers(tool)
		if err != nil {
			return true
		}
		ready, _, err = managed.Prepare(a.DataDir, generation, h.ManualPIDs())
		return err != nil || ready
	}
	var waitErr error
	if killCLI {
		waitErr = a.Host.WaitUntil(prepare)
	} else {
		prepare()
	}
	if err != nil {
		return err
	}
	if waitErr != nil || !ready {
		h, blockerErr := a.switchBlockers(tool)
		if blockerErr != nil {
			return errors.Join(waitErr, blockerErr)
		}
		if h.ManualBusy() {
			return &adapter.BusyError{Holders: h}
		}
		if waitErr != nil {
			return waitErr
		}
		return errors.New("managed Claude sessions are not ready")
	}
	retErr = a.switchLocked(tool, ref, opts, false, nil)
	committed = retErr == nil
	return retErr
}

func (a *App) switchBlockers(tool adapter.Tool) (adapter.Holders, error) {
	if tool == adapter.Claude {
		return a.Adapters[tool].AutoBlockers(a.UserHome)
	}
	return a.Adapters[tool].ManualBlockers(a.UserHome)
}

// The caller holds the tool lock through validation and credential restore.
func (a *App) switchLocked(tool adapter.Tool, ref string, opts adapter.RestoreOpts, killCLI bool, automatic *state.Pending) (retErr error) {
	if tool == adapter.ZCode {
		return errors.New("zcode: subscription monitoring only; switch accounts in ZCode")
	}
	cfg := a.cfgSnapshot()
	ad := a.Adapters[tool]
	if tool == adapter.Cursor && !a.cursorDesktopSync() {
		opts.CLIOnly = true
		opts.ForceAlign = false
	}
	blob, err := a.loadBlob(tool, ref)
	if err != nil {
		return err
	}
	if tool == adapter.Cursor && !a.cursorDesktopSync() && blob.Incomplete {
		id, err := a.resolveAccount(string(tool), ref)
		if err != nil {
			return err
		}
		ac, err := a.State.GetAccount(string(tool), id)
		if err != nil {
			return err
		}
		ac, err = a.recheckCursorCLILocked(ac)
		if err != nil {
			return err
		}
		blob.Incomplete = ac.Incomplete
	}
	if tool == adapter.Cursor && !opts.CLIOnly {
		opts.ForceAlign = true
	}
	if tool == adapter.Cursor && blob.Incomplete && !opts.CLIOnly && !opts.ForceAlign {
		return errors.New("cursor blob incomplete; quit Cursor.app then: qswitch switch cursor <desktop-id> --force-align")
	}
	// Check CLI blockers separately. A supported desktop must already be
	// closed; unsupported desktop storage is never part of a CLI-only switch.
	preflight, err := a.switchBlockers(tool)
	if err != nil {
		return err
	}
	if tool == adapter.Cursor {
		preflight = stripCursorApp(preflight)
	}
	if preflight.ManualBusy() {
		if !killCLI {
			return &adapter.BusyError{Holders: preflight}
		}
		if !ad.Idle(a.UserHome, cfg.IdleGrace()) {
			return fmt.Errorf("not idle (idle_grace=%s); blocked_by_pid=%v", cfg.IdleGrace(), preflight.ManualPIDs())
		}
	}

	relaunch := ""
	if !opts.CLIOnly {
		relaunch, err = a.quitDesktop(tool)
		if err != nil {
			return err
		}
	}
	defer func() {
		if retErr != nil && relaunch != "" {
			if err := a.Host.Launch(relaunch); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("%s relaunch failed: %w", appLabel(relaunch), err))
				a.Notify.Send("qswitch", fmt.Sprintf("切换失败，%s 未能重新打开。", appLabel(relaunch)))
			}
		}
	}()

	h, err := a.switchBlockers(tool)
	if err != nil {
		return err
	}
	if opts.CLIOnly && tool == adapter.Cursor {
		h = stripCursorApp(h)
	}

	if h.ManualBusy() {
		if killCLI {
			if !ad.Idle(a.UserHome, cfg.IdleGrace()) {
				return fmt.Errorf("not idle (idle_grace=%s); blocked_by_pid=%v", cfg.IdleGrace(), h.ManualPIDs())
			}
			if err := ad.KillCLI(a.UserHome); err != nil {
				return err
			}
			if err := a.waitManualClear(ad, tool, opts.CLIOnly); err != nil {
				return err
			}
			h, _ = a.switchBlockers(tool)
			if opts.CLIOnly && tool == adapter.Cursor {
				h = stripCursorApp(h)
			}
		}
		if h.ManualBusy() {
			return &adapter.BusyError{Holders: h}
		}
	}

	var sourceFP [32]byte
	if automatic != nil {
		if tool != adapter.Antigravity {
			return errors.New("automatic native write guard is only supported for Antigravity")
		}
		sourceFP, err = ad.Fingerprint(a.UserHome)
		if err != nil {
			return fmt.Errorf("%w: cannot read current native credentials", adapter.ErrRestorePrecondition)
		}
	}
	blobs, _, captureErr := a.captureBlobs(tool)
	// Claude Code and Kimi rotate refresh tokens; losing the current account's
	// latest credentials would strand it. A Claude login that ended left none
	// to lose, and refusing the switch kept every session on the dead login.
	if (tool == adapter.Kimi || tool == adapter.Claude || tool == adapter.Antigravity) && captureErr != nil && !errors.Is(captureErr, os.ErrNotExist) && !errors.Is(captureErr, claude.ErrLoginEnded) {
		return fmt.Errorf("save current %s account before switch: %w", tool, captureErr)
	}
	if captureErr == nil {
		for _, b := range blobs {
			if err := a.saveBlob(b); err != nil {
				return fmt.Errorf("save current account before switch: %w", err)
			}
			// Claude Code and the official Kimi CLI rotate refresh tokens.
			// Switching to the current account must use the credentials just
			// captured, not the older target snapshot loaded before that capture.
			if (tool == adapter.Kimi || tool == adapter.Claude || tool == adapter.Antigravity) && b.Identity.StableID == blob.Identity.StableID {
				blob = b
			}
		}
	}
	if automatic != nil {
		if captureErr != nil || liveCLIIdentity(blobs) != automatic.FromID || len(blobs) == 0 || blobs[0].Identity.Email == "" {
			return fmt.Errorf("%w: the verified native account changed", adapter.ErrRestorePrecondition)
		}
		opts.ExpectedCurrentEmail = blobs[0].Identity.Email
		opts.BeforeWrite = a.antigravityWriteGuard(*automatic, sourceFP)
	}

	if tool == adapter.Codex {
		if live, err := os.ReadFile(filepath.Join(a.UserHome, ".codex", "auth.json")); err == nil {
			blob = codex.MergeLiveTokens(blob, live)
		}
	}
	if tool == adapter.Grok {
		if live, err := os.ReadFile(filepath.Join(a.UserHome, ".grok", "auth.json")); err == nil {
			blob = grok.MergeLiveTokens(blob, live)
		}
	}
	var undo func() error
	if transactional, ok := ad.(interface {
		RestoreWithRollback(string, adapter.Blob, adapter.RestoreOpts) (func() error, error)
	}); ok {
		undo, err = transactional.RestoreWithRollback(a.UserHome, blob, opts)
	} else {
		err = ad.Restore(a.UserHome, blob, opts)
	}
	if err != nil {
		return err
	}
	desync := blob.Incomplete && !opts.CLIOnly
	if tool == adapter.Cursor {
		if blobs, _, err := ad.Capture(a.UserHome); err == nil {
			for _, b := range blobs {
				_ = a.saveBlob(b)
			}
			desync = len(blobs) > 1
		}
	}
	a.rememberFP(tool)
	p := state.Pointer{
		Tool:             string(tool),
		StableID:         blob.Identity.StableID,
		Gen:              1,
		LastApplyAt:      a.now().Unix(),
		LastApplyTo:      blob.Identity.StableID,
		WritebackRetries: 0,
		Desync:           desync,
	}
	previous, _ := a.State.GetPointer(string(tool))
	if err := a.State.SetPointer(p); err != nil {
		if undo != nil {
			err = errors.Join(err, undo())
			a.rememberFP(tool)
		}
		return err
	}
	reason := a.switchReason(tool, previous.StableID, p.StableID)
	_ = a.State.ClearPending(string(tool))
	a.recordSwitch(tool, previous.StableID, p.StableID, reason)
	if relaunch != "" {
		name := relaunch
		relaunch = "" // One launch attempt; a failure is reported to the caller.
		time.Sleep(200 * time.Millisecond)
		if err := a.Host.Launch(name); err != nil {
			a.Notify.Send("qswitch", fmt.Sprintf("switched %s -> %s, but failed to relaunch %s: %v", tool, IdentityLabel(blob.Identity), appLabel(name), err))
			return fmt.Errorf("credentials written, %s relaunch failed: %w", appLabel(name), err)
		}
		a.Notify.Send("qswitch", fmt.Sprintf("switched %s -> %s (%s). 已重启 %s。", tool, IdentityLabel(blob.Identity), blob.Identity.StableID, appLabel(name)))
		return nil
	}
	if tool != adapter.Antigravity {
		a.Notify.Send("qswitch", fmt.Sprintf("switched %s -> %s (%s). 新进程才会用新号。", tool, IdentityLabel(blob.Identity), blob.Identity.StableID))
	}
	return nil
}

func appLabel(name string) string {
	if name == "" || strings.HasSuffix(name, ".app") {
		return name
	}
	return name + ".app"
}

func desktopApp(tool adapter.Tool) (string, func([]adapter.Proc) []adapter.Proc) {
	switch tool {
	case adapter.Codex:
		return "ChatGPT", busy.ChatGPTApp
	case adapter.Cursor:
		return "Cursor", busy.CursorApp
	case adapter.Grok:
		return "Grok Bot", busy.GrokBotApp
	default:
		return "", nil
	}
}

func stripCursorApp(h adapter.Holders) adapter.Holders {
	var ag []adapter.Proc
	for _, p := range h.Manual {
		if !strings.Contains(p.Command, "Cursor.app/Contents/MacOS/Cursor") {
			ag = append(ag, p)
		}
	}
	h.Manual = ag
	h.CursorApp = false
	return h
}

func (a *App) quitDesktop(tool adapter.Tool) (string, error) {
	if tool == adapter.Grok {
		return "", nil
	}
	name, pick := desktopApp(tool)
	if name == "" || pick == nil {
		return "", nil
	}
	list, err := a.ListProcs()
	if err != nil {
		return "", err
	}
	if len(pick(list)) > 0 {
		return "", fmt.Errorf("%s is running; close it before switching because desktop idleness cannot be verified", appLabel(name))
	}
	return "", nil
}

func (a *App) waitManualClear(ad adapter.Adapter, tool adapter.Tool, cliOnly bool) error {
	if err := a.Host.WaitUntil(func() bool {
		h, err := ad.ManualBlockers(a.UserHome)
		if err != nil {
			return false
		}
		if cliOnly && tool == adapter.Cursor {
			h = stripCursorApp(h)
		}
		return !h.ManualBusy()
	}); err != nil {
		return fmt.Errorf("CLI 未能退出，取消切换")
	}
	return nil
}

func (a *App) Forget(tool adapter.Tool, ref string) error {
	if err := a.CheckScope(tool); err != nil {
		return err
	}
	lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", string(tool)+".lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	b, err := a.loadBlob(tool, ref)
	if err != nil {
		return err
	}
	p, _ := a.State.GetPointer(string(tool))
	if p.StableID == b.Identity.StableID {
		return errors.New("refusing to forget the live account; switch away first or pass after --forget-live via forget after switch")
	}
	if err := a.Vault.Delete(string(tool), b.Identity.StableID); err != nil {
		return err
	}
	return a.State.DeleteAccount(string(tool), b.Identity.StableID)
}

func accountUsedText(ac state.Account) string {
	if ac.LastQuotaClass == string(quota.SubscriptionRequired) {
		return "-"
	}
	return fmt.Sprintf("%.1f%%", ac.LastUsedPct)
}

func (a *App) Status() string {
	cfg := a.cfgSnapshot()
	var b strings.Builder
	for _, t := range a.ManagedTools() {
		p, _ := a.State.GetPointer(string(t))
		acc, _ := a.State.GetAccount(string(t), p.StableID)
		ad := a.Adapters[t]
		man, _ := ad.ManualBlockers(a.UserHome)
		aut, _ := ad.AutoBlockers(a.UserHome)
		if t == adapter.Claude {
			man = aut
		}
		pend, _ := a.State.GetPending(string(t))
		label := accountLabel(acc)
		if label == "" {
			label = p.StableID
		}
		class := acc.LastQuotaClass
		if class == "" {
			class = "unknown"
		}
		plan := quota.DisplayPlan(acc.Tool, acc.PlanHint)
		if plan == "" {
			plan = "-"
		}
		fmt.Fprintf(&b, "%s  active=%s plan=%s id=%s class=%s used=%s auto=%v desync=%v busy=%v blocked_by_pid=%v queued_since=%s chatgpt_app=%v\n",
			t, label, plan, p.StableID, class, accountUsedText(acc), cfg.General.AutoSwitch && cfg.ToolEnabled(string(t)) && a.Capabilities(t)["auto_switch"].Available, (p.Desync && (t != adapter.Cursor || a.cursorDesktopSync())), man.ManualBusy(), man.ManualPIDs(), queued(pend), aut.ChatGPTApp)
		if t == adapter.Antigravity {
			fmt.Fprintf(&b, "  %s\n", AntigravityQuotaSummary(acc))
		}
	}
	return b.String()
}

func queued(p state.Pending) string {
	if p.QueuedAt == 0 {
		return "-"
	}
	return time.Unix(p.QueuedAt, 0).UTC().Format(time.RFC3339)
}

func (a *App) List(tool string) string {
	var b strings.Builder
	accs, _ := a.State.ListAccounts(tool)
	for _, ac := range accs {
		if a.CheckScope(adapter.Tool(ac.Tool)) != nil {
			continue
		}
		p, _ := a.State.GetPointer(ac.Tool)
		mark := " "
		if p.StableID == ac.StableID {
			mark = "*"
		}
		cool := "-"
		if until := visibleCooling(ac, a.now().Unix()); until > 0 {
			cool = time.Unix(until, 0).UTC().Format(time.RFC3339)
		}
		reset := "-"
		if ac.LastResetsAt > 0 {
			reset = time.Unix(ac.LastResetsAt, 0).UTC().Format(time.RFC3339)
		}
		plan := quota.DisplayPlan(ac.Tool, ac.PlanHint)
		if plan == "" {
			plan = "-"
		}
		fmt.Fprintf(&b, "%s %s  %s  plan=%s  %s  class=%s used=%s reset=%s cool=%s incomplete=%v stale_cli=%v\n", mark, ac.Tool, accountLabel(ac), plan, ac.StableID, ac.LastQuotaClass, accountUsedText(ac), reset, cool, ac.Incomplete, ac.StaleCLI)
		if ac.Tool == string(adapter.Antigravity) {
			fmt.Fprintf(&b, "  %s\n", AntigravityQuotaSummary(ac))
		}
	}
	return b.String()
}

func (a *App) SaveConfig() error {
	lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", "config.lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	return a.Cfg.Save(filepath.Join(a.DataDir, "config.toml"))
}

func (a *App) liveFingerprint(tool adapter.Tool) ([32]byte, error) {
	if tool != adapter.Cursor || !a.cursorDesktopSync() {
		return a.Adapters[tool].Fingerprint(a.UserHome)
	}
	cfg := a.cfgSnapshot()
	a.deskMu.Lock()
	defer a.deskMu.Unlock()
	cli, cliErr := cursoradp.HashCLI(a.UserHome)
	if a.lastDeskAt.IsZero() || a.now().Sub(a.lastDeskAt) >= cfg.CursorPoll() {
		if d, err := cursoradp.HashDesktop(a.UserHome); err == nil {
			a.deskFP = d
			a.deskFPOk = true
			a.lastDeskAt = a.now()
		} else if !a.deskFPOk {
			return cursoradp.CombineFP(cli, cliErr, [32]byte{}, err)
		}
	}
	if a.deskFPOk {
		return cursoradp.CombineFP(cli, cliErr, a.deskFP, nil)
	}
	return cli, cliErr
}

func (a *App) rememberFP(tool adapter.Tool) {
	fp, err := a.liveFingerprint(tool)
	if err != nil {
		return
	}
	a.setLastFP(tool, fp)
	_ = a.State.RememberSelfWrite("fingerprint:"+string(tool), fp, a.now().Add(2*time.Second))
}

func (a *App) Ingest(tool adapter.Tool) error {
	if a.backgroundCapturePaused(tool) {
		return nil
	}
	if tool == adapter.Kimi || tool == adapter.Devin || tool == adapter.Claude || tool == adapter.Antigravity {
		a.fpMu.Lock()
		deferAt := a.captureRetryAt[tool]
		a.fpMu.Unlock()
		if a.now().Before(deferAt) {
			return nil
		}
	}
	cfg := a.cfgSnapshot()
	ad := a.Adapters[tool]
	fp, err := a.liveFingerprint(tool)
	if err != nil {
		a.setCaptureError(tool, err)
		if tool == adapter.Antigravity {
			captureErr := err
			if errors.Is(err, antigravity.ErrCredentialNotFound) {
				captureErr = nil
			}
			a.setAntigravityCaptureError(captureErr)
		}
		return nil
	}
	if a.sameLastFP(tool, fp) && a.captureStatus(tool) == "" {
		return nil
	}
	self, err := a.State.IsSelfWrite("fingerprint:"+string(tool), fp, a.now())
	if err != nil {
		return err
	}
	if self && tool != adapter.ZCode {
		a.setLastFP(tool, fp)
		return nil
	}
	lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", string(tool)+".lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	// A manual capture may have failed while this background tick waited
	// for the tool lock. Do not immediately reopen the same system prompt.
	if a.backgroundCapturePaused(tool) {
		return nil
	}
	blobs, _, err := a.captureBlobs(tool)
	if tool == adapter.Kimi || tool == adapter.Devin || tool == adapter.Claude || tool == adapter.Antigravity {
		a.fpMu.Lock()
		if a.captureRetryAt == nil {
			a.captureRetryAt = make(map[adapter.Tool]time.Time)
		}
		a.captureRetryAt[tool] = time.Time{}
		if err != nil {
			a.captureRetryAt[tool] = a.now().Add(time.Minute)
		}
		a.fpMu.Unlock()
	}
	if err != nil {
		return err
	}
	if len(blobs) == 0 {
		return nil
	}
	var added int
	for _, b := range blobs {
		ident, ierr := ad.IdentityOf(b)
		isNew := false
		if ierr == nil && ident.StableID != "" && !strings.HasPrefix(ident.StableID, "desktop:") {
			if _, gerr := a.State.GetAccount(string(tool), ident.StableID); gerr != nil {
				isNew = true
			}
		}
		if err := a.saveBlob(b); err != nil {
			return err
		}
		if tool == adapter.Kimi {
			if err := a.recordRefreshResult(tool, b.Identity.StableID, false, nil); err != nil {
				return err
			}
		}
		if isNew {
			added++
			a.Notify.Send("qswitch", fmt.Sprintf("收录新账号 %s %s", tool, IdentityLabel(ident)))
		}
	}
	id := liveCLIIdentity(blobs)
	if id == "" {
		a.setLastFP(tool, fp)
		return nil
	}
	p, _ := a.State.GetPointer(string(tool))
	prevID := p.StableID
	now := a.now().Unix()
	switch {
	case p.StableID == "" || p.StableID == id:
		p.Tool = string(tool)
		if p.StableID == "" {
			p.StableID = id
		}
		if tool == adapter.Cursor {
			p.Desync = len(blobs) > 1
		}
		_ = a.State.SetPointer(p)
		if tool == adapter.Claude {
			a.clearRenewedClaudeExpiry(blobs, id)
		}
	case tool != adapter.Antigravity && p.LastApplyAt > 0 && now-p.LastApplyAt < int64(cfg.Writeback().Seconds()) && p.WritebackRetries == 0:
		target, err := a.loadBlob(tool, p.LastApplyTo)
		if err != nil {
			_ = a.disableTool(tool)
			a.Notify.Send("qswitch", "writeback restore failed; auto disabled")
			return err
		}
		if err := ad.Restore(a.UserHome, target, adapter.RestoreOpts{}); err != nil {
			_ = a.disableTool(tool)
			a.Notify.Send("qswitch", "writeback restore failed; auto disabled")
			return err
		}
		p.WritebackRetries = 1
		_ = a.State.SetPointer(p)
		a.rememberFP(tool)
		a.Notify.Send("qswitch", "reverted writeback once")
		return nil
	case tool != adapter.Antigravity && p.LastApplyAt > 0 && now-p.LastApplyAt < int64(cfg.Writeback().Seconds()) && p.WritebackRetries >= 1:
		_ = a.disableTool(tool)
		a.Notify.Send("qswitch", "旧进程仍在回写; auto disabled")
	default:
		p.StableID = id
		p.WritebackRetries = 0
		p.Desync = tool != adapter.Antigravity && len(blobs) > 1
		_ = a.State.SetPointer(p)
		_ = a.State.ClearPending(string(tool))
		a.recordSwitch(tool, prevID, id, usage.SwitchLogin)
		if added == 0 {
			label := id
			if ac, err := a.State.GetAccount(string(tool), id); err == nil {
				label = accountLabel(ac)
			}
			a.Notify.Send("qswitch", fmt.Sprintf("当前 %s 换成已收录账号 %s", tool, label))
		}
	}
	if tool == adapter.Codex && prevID != "" && prevID != id {
		// Refresh takes the same tool lock; release the ingest transaction first.
		if err := lock.Close(); err != nil {
			return err
		}
		a.refreshParkedCodex(prevID)
	}
	a.setLastFP(tool, fp)
	return nil
}

func (a *App) refreshParkedCodex(id string) {
	blob, err := a.loadBlob(adapter.Codex, id)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, _, _, _ = a.keepAliveCodex(ctx, blob, true)
}

func (a *App) quotaInterval(tool, id string) time.Duration {
	cfg := a.cfgSnapshot()
	pts, err := a.State.RecentQuota(tool, id, 16)
	var samples []quota.Sample
	if err == nil {
		for _, p := range pts {
			samples = append(samples, quota.Sample{
				T:       time.Unix(p.Ts, 0),
				UsedPct: p.UsedPct,
				Class:   quota.Class(p.Class),
			})
		}
	}
	return quota.Interval(samples, cfg.IntervalMin(), cfg.IntervalMax(), cfg.ETAChecks())
}

func (a *App) ProbeLocal(tool adapter.Tool) {
	lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", string(tool)+".lock"))
	if err != nil {
		return
	}
	defer lock.Close()
	p, _ := a.State.GetPointer(string(tool))
	if p.StableID == "" {
		return
	}
	r, ok := a.tailLocal(tool)
	if !ok {
		return
	}
	if tool == adapter.Grok && r.Class == quota.Exhausted && r.Source == "jsonl_402" {
		acc, err := a.State.GetAccount(string(tool), p.StableID)
		if err == nil {
			switch quota.Class(acc.LastQuotaClass) {
			case quota.OK, quota.Soft:
				if acc.LastUsedPct < 90 && acc.LastHTTPAt > 0 {
					return
				}
			}
		}
	}
	_ = a.State.UpdateQuotaSnapshot(string(tool), p.StableID, string(r.Class), r.UsedPct, r.ResetsAt, a.now().Unix())
	if tool == adapter.Grok && r.Source == "jsonl_billing" {
		_ = a.State.SetQuotaDetail(string(tool), p.StableID, quota.EncodeBuckets(r.Buckets))
	}
	if r.Plan != "" {
		acc, _ := a.State.GetAccount(string(tool), p.StableID)
		_ = a.State.SetPlanHint(string(tool), p.StableID, quota.MergePlan(acc.PlanHint, r.Plan))
	}
	_ = a.State.LogQuota(string(tool), p.StableID, string(r.Class), r.Source, r.UsedPct, a.now())
	a.observeLocalQuota(tool, p.StableID, r)
	if r.Class == quota.Exhausted {
		a.setCooling(string(tool), p.StableID, r.ResetsAt)
		_ = lock.Close()
		a.considerSwitch(tool)
	}
}

func (a *App) tailLocal(tool adapter.Tool) (quota.Result, bool) {
	kind := quota.Kind(tool)
	p, err := a.State.GetPointer(string(tool))
	if err != nil {
		return quota.Result{}, false
	}
	ac, err := a.State.GetAccount(string(tool), p.StableID)
	if err != nil {
		return quota.Result{}, false
	}
	cutoff := ac.LastProbedAt
	if p.LastApplyAt > cutoff {
		cutoff = p.LastApplyAt
	}
	var best quota.Result
	hit := false
	for _, path := range a.localQuotaFiles(tool) {
		r, ok := quota.Tail(kind, path)
		if !ok {
			continue
		}
		// An unrelated append cannot refresh an old quota event. Untimestamped
		// legacy logs are only a bootstrap hint before any switch or quota probe.
		if cutoff > 0 && (!r.Timestamped || r.ObservedAt.Unix() <= cutoff) {
			continue
		}
		if r.ObservedAt.Before(time.Unix(ac.LastCapturedAt, 0)) {
			continue
		}
		if !hit {
			best, hit = r, true
			continue
		}
		best = quota.Prefer(best, r)
	}
	return best, hit
}

func (a *App) localQuotaFiles(tool adapter.Tool) []string {
	home := a.UserHome
	switch tool {
	case adapter.Codex:
		p, _, err := quota.NewestJSONL(filepath.Join(home, ".codex", "sessions"))
		if err != nil || p == "" {
			return nil
		}
		return []string{p}
	case adapter.Grok:
		u := filepath.Join(home, ".grok", "logs", "unified.jsonl")
		if st, err := os.Stat(u); err == nil && !st.IsDir() && st.Size() > 0 {
			return []string{u}
		}
		return nil
	case adapter.Cursor:
		p, _, err := quota.NewestJSONLMatch(filepath.Join(home, ".cursor", "projects"), func(path string) bool {
			return strings.Contains(path, "agent-transcripts")
		})
		if err != nil || p == "" {
			return nil
		}
		return []string{p}
	default:
		return nil
	}
}

func (a *App) ProbeHTTP(ctx context.Context, tool adapter.Tool, force bool) {
	p, _ := a.State.GetPointer(string(tool))
	if p.StableID == "" || strings.HasPrefix(p.StableID, "desktop:") {
		return
	}
	before, _ := a.State.GetAccount(string(tool), p.StableID)
	if force {
		if skip, known := a.refreshSkips(tool, before); skip {
			if known {
				a.considerSwitch(tool)
			}
			return
		}
	}
	res := a.probeAccount(ctx, tool, p.StableID, !force)
	exhausted := res.Class == quota.Exhausted && res.Source != "backoff"
	if res.Source == "backoff" {
		// A failed request does not withdraw a confirmed exhaustion; keep
		// queueing the switch while the request waits out its backoff.
		if ac, err := a.State.GetAccount(string(tool), p.StableID); err == nil {
			exhausted, _ = a.knownExhausted(tool, ac)
		}
	}
	if exhausted {
		a.considerSwitch(tool)
	}
}

// continueInterrupted asks managed sessions still waiting after a usage-limit
// failure to continue while the live account has quota and no switch is
// queued. Claude Code continues such a session by itself unless it restarted
// during the wait: a cancelled switch, a runner upgrade, or a takeover with
// --resume-continuation=continue cancels that. It runs every tick instead of
// on the recovery, which a daemon restart, a probe from the web page, or a
// restart that happened later misses. On 11-03 a session restarted at 09:56
// then waited for the 12:16 switch. Runners refuse busy, preparing and
// uninterrupted sessions, and the plugin continues a restarted session at
// most once, so asking every tick sends no second continuation.
func (a *App) continueInterrupted(tool adapter.Tool) {
	if tool != adapter.Claude || !a.Capabilities(tool)["continuation"].Available {
		return
	}
	if pend, err := a.State.GetPending(string(tool)); err != nil || (pend.ToID != "" && pend.Reason != reasonExpiring) {
		return // the switch restarts these sessions with their continuation
	}
	p, err := a.State.GetPointer(string(tool))
	if err != nil || p.StableID == "" || strings.HasPrefix(p.StableID, "desktop:") || !a.usableAccount(tool, p.StableID) {
		return
	}
	_, _ = managed.Resume(a.DataDir)
}

func (a *App) usableAccount(tool adapter.Tool, id string) bool {
	ac, err := a.State.GetAccount(string(tool), id)
	return err == nil && (quota.Class(ac.LastQuotaClass) == quota.OK || quota.Class(ac.LastQuotaClass) == quota.Soft)
}

// ProbeLimitHit re-checks the current account as soon as a managed session
// reports a usage-limit failure. It skips the scheduled interval but still
// honours HTTP and refresh backoff, and exhaustion is confirmed by the
// official quota endpoint before a switch is queued. Sessions sharing an
// account hit its limit one after another; once a successful observation
// shows the account exhausted, later hits queue the switch without another
// request, which would only spend the provider's rate limit.
func (a *App) ProbeLimitHit(ctx context.Context, tool adapter.Tool) {
	p, _ := a.State.GetPointer(string(tool))
	if p.StableID == "" || strings.HasPrefix(p.StableID, "desktop:") {
		return
	}
	ac, err := a.State.GetAccount(string(tool), p.StableID)
	if err != nil {
		return
	}
	if known, err := a.knownExhausted(tool, ac); err == nil && known {
		a.considerSwitch(tool)
		return
	}
	if ac.HTTPBackoffUntil > a.now().Unix() || ac.RefreshBackoffUntil > a.now().Unix() {
		return
	}
	if res := a.probeAccount(ctx, tool, p.StableID, false); res.Class == quota.Exhausted {
		a.considerSwitch(tool)
	}
}

func (a *App) ProbeRecovered(ctx context.Context, tool adapter.Tool, force bool) {
	cfg := a.cfgSnapshot()
	p, _ := a.State.GetPointer(string(tool))
	accs, err := a.State.ListAccounts(string(tool))
	if err != nil {
		return
	}
	limit := 1
	if force {
		limit = 8
	}
	// Oldest attempts first so a repeatedly failing account cannot monopolize
	// the bounded parked-account request budget.
	sort.SliceStable(accs, func(i, j int) bool {
		return max(accs[i].LastHTTPAt, accs[i].LastProbedAt) < max(accs[j].LastHTTPAt, accs[j].LastProbedAt)
	})
	n := 0
	for _, ac := range accs {
		if n >= limit {
			return
		}
		if ac.StableID == p.StableID || ac.Incomplete || ac.StaleCLI || strings.HasPrefix(ac.StableID, "desktop:") {
			continue
		}
		if force {
			if skip, _ := a.refreshSkips(tool, ac); skip {
				continue
			}
		}
		recovering := quota.Class(ac.LastQuotaClass) == quota.Exhausted
		if recovering {
			if !force && !a.recoverDue(tool, ac) {
				continue
			}
		} else if !cfg.Quota.ProbeIdleAccounts || (!force && !a.idleQuotaDue(ac)) {
			continue
		}
		res := a.probeAccount(ctx, tool, ac.StableID, false)
		if res.Source != "" { // Unreadable snapshots did not spend the HTTP budget.
			n++
		}
		if recovering && (res.Class == quota.OK || res.Class == quota.Soft) {
			_ = a.State.SetCooling(string(tool), ac.StableID, 0)
			label := accountLabel(ac)
			if ac.PlanHint != "" {
				label += "/" + ac.PlanHint
			}
			a.Notify.Send("qswitch", fmt.Sprintf("%s %s quota recovered (%.0f%% used)", tool, label, res.UsedPct))
			cur, _ := a.State.GetAccount(string(tool), p.StableID)
			if quota.Class(cur.LastQuotaClass) == quota.Exhausted {
				a.considerSwitch(tool)
			}
		}
	}
}

func (a *App) recoverDue(tool adapter.Tool, ac state.Account) bool {
	now := a.now().Unix()
	if ac.HTTPBackoffUntil > now || ac.RefreshBackoffUntil > now {
		return false
	}
	if ac.HTTPBackoffUntil > 0 {
		return true
	}
	// The re-check interval counts from the last request, but a request made
	// before the advertised reset says nothing about the window after it.
	if tool == adapter.Codex {
		wait := a.codexRecoverInterval(ac)
		if !a.resetDue(ac) && ac.LastHTTPAt > 0 && now-ac.LastHTTPAt < int64(wait.Seconds()) {
			return false
		}
		return true
	}
	if ac.CoolingUntil > now || ac.LastResetsAt > now {
		return false
	}
	if !a.resetDue(ac) && ac.LastHTTPAt > 0 && now-ac.LastHTTPAt < int64(a.cfgSnapshot().IntervalMin().Seconds()) {
		return false
	}
	return true
}

// resetDue reports an exhausted account whose advertised reset passed, plus a
// grace for clock skew, with no request since.
func (a *App) resetDue(ac state.Account) bool {
	return quota.Class(ac.LastQuotaClass) == quota.Exhausted && ac.LastResetsAt > ac.LastHTTPAt &&
		ac.LastResetsAt+int64(config.ResetGrace.Seconds()) <= a.now().Unix()
}

// ProbeReset re-checks an exhausted account as soon as its advertised reset
// passes rather than at the next scheduled check, so sessions waiting for it
// resume promptly. Backoff still applies.
func (a *App) ProbeReset(ctx context.Context, tool adapter.Tool) {
	p, _ := a.State.GetPointer(string(tool))
	accs, err := a.State.ListAccounts(string(tool))
	if err != nil {
		return
	}
	now := a.now().Unix()
	current, parked := false, false
	for _, ac := range accs {
		if ac.Incomplete || ac.StaleCLI || strings.HasPrefix(ac.StableID, "desktop:") || !a.resetDue(ac) {
			continue
		}
		if ac.StableID != p.StableID {
			parked = parked || a.recoverDue(tool, ac)
		} else if ac.HTTPBackoffUntil <= now && ac.RefreshBackoffUntil <= now {
			current = true
		}
	}
	if current {
		a.ProbeHTTP(ctx, tool, false)
	}
	if parked {
		a.ProbeRecovered(ctx, tool, false)
	}
}

// refreshSkips reports whether a refresh of every account can show an
// account's record without a request: a confirmed exhaustion holds until its
// reset, and a result from the last minute is current. known reports the
// former. A refresh of the single account still asks.
func (a *App) refreshSkips(tool adapter.Tool, ac state.Account) (skip, known bool) {
	known, _ = a.knownExhausted(tool, ac)
	age := a.now().Unix() - ac.LastHTTPAt
	recent := ac.LastHTTPAt > 0 && age >= 0 && age < int64(config.ManualRefreshSpacing.Seconds())
	return known || recent, known
}

func (a *App) codexRecoverInterval(ac state.Account) time.Duration {
	now := a.now().Unix()
	advertised := ac.LastResetsAt
	if ac.CoolingUntil > advertised {
		advertised = ac.CoolingUntil
	}
	if advertised > 0 && advertised <= now {
		return a.cfgSnapshot().IntervalMin()
	}
	return config.DefaultCodexRecover
}

func (a *App) KeepAlive(ctx context.Context, tool adapter.Tool) {
	switch tool {
	case adapter.Codex:
		a.keepAliveCodexAccounts(ctx)
	case adapter.Grok:
		a.keepAliveGrokAccounts(ctx)
	case adapter.Kimi:
		a.keepAliveKimiAccounts(ctx)
	case adapter.Claude:
		a.keepAliveClaudeAccounts(ctx)
	case adapter.Antigravity:
		a.keepAliveAntigravityAccounts(ctx)
	}
}

func (a *App) keepAliveCodexAccounts(ctx context.Context) {
	p, _ := a.State.GetPointer(string(adapter.Codex))
	accs, err := a.State.ListAccounts(string(adapter.Codex))
	if err != nil {
		return
	}
	n := 0
	for _, ac := range accs {
		if ac.StableID == p.StableID || strings.HasPrefix(ac.StableID, "desktop:") {
			continue
		}
		if ac.RefreshBackoffUntil > a.now().Unix() {
			continue
		}
		blob, err := a.loadBlob(adapter.Codex, ac.StableID)
		if err != nil {
			continue
		}
		stored, err := codex.ReadAuth(blob)
		if err != nil || stored.Refresh == "" {
			continue
		}
		liveRaw, _ := os.ReadFile(filepath.Join(a.UserHome, ".codex", "auth.json"))
		if live, err := codex.ReadAuthBytes(liveRaw); err == nil && codex.SameOAuthUser(stored, live) {
			continue
		}
		force := quota.Class(ac.LastQuotaClass) == quota.Expired
		if !force && !stored.NeedsRefresh(a.now()) {
			continue
		}
		_, _, _, _ = a.keepAliveCodex(ctx, blob, false)
		n++
		if n >= 1 {
			return
		}
	}
}

func (a *App) keepAliveGrokAccounts(ctx context.Context) {
	accs, err := a.State.ListAccounts(string(adapter.Grok))
	if err != nil {
		return
	}
	n := 0
	for _, ac := range accs {
		if strings.HasPrefix(ac.StableID, "desktop:") {
			continue
		}
		if ac.RefreshBackoffUntil > a.now().Unix() {
			continue
		}
		blob, err := a.loadBlob(adapter.Grok, ac.StableID)
		if err != nil {
			continue
		}
		stored, err := grok.ReadAuth(blob)
		if err != nil || !stored.Refreshable() {
			continue
		}
		force := quota.Class(ac.LastQuotaClass) == quota.Expired
		if !force && !stored.NeedsRefresh(a.now()) {
			continue
		}
		_, _, _ = a.keepAliveGrok(ctx, blob, false)
		n++
		if n >= 1 {
			return
		}
	}
}

func (a *App) keepAliveCodex(ctx context.Context, blob adapter.Blob, force bool) (adapter.Blob, string, string, error) {
	previous, err := codex.ReadAuth(blob)
	if err != nil {
		return blob, "", "", err
	}
	lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", string(adapter.Codex)+".lock"))
	if err != nil {
		return blob, "", "", err
	}
	defer lock.Close()
	blob, err = a.loadBlob(adapter.Codex, blob.Identity.StableID)
	if err != nil {
		return blob, "", "", err
	}
	latest, err := codex.ReadAuth(blob)
	if err != nil {
		return blob, "", "", err
	}
	ac, err := a.State.GetAccount(string(adapter.Codex), blob.Identity.StableID)
	if err != nil {
		return blob, "", "", err
	}
	force = force || ac.LastQuotaClass == string(quota.Expired)
	if latest.Access != previous.Access || latest.Refresh != previous.Refresh || !latest.LastRefresh.Equal(previous.LastRefresh) {
		force = false
	}
	return a.keepAliveCodexLocked(ctx, blob, force, false)
}

// The caller holds the tool lock and has loaded blob while holding that lock.
func (a *App) keepAliveCodexLocked(ctx context.Context, blob adapter.Blob, force, bypassBackoff bool) (adapter.Blob, string, string, error) {
	stored, err := codex.ReadAuth(blob)
	if err != nil {
		return blob, "", "", err
	}
	liveRaw, _ := os.ReadFile(filepath.Join(a.UserHome, ".codex", "auth.json"))
	if live, err := codex.ReadAuthBytes(liveRaw); err == nil && live.Access != "" && codex.SameOAuthUser(stored, live) {
		acct := stored.AccountID
		if acct == "" {
			acct = live.AccountID
		}
		return blob, live.Access, acct, nil
	}
	if !force && stored.Access != "" && !stored.NeedsRefresh(a.now()) {
		return blob, stored.Access, stored.AccountID, nil
	}
	if stored.Refresh == "" {
		if stored.Access == "" {
			return blob, "", stored.AccountID, a.recordRefreshResult(adapter.Codex, blob.Identity.StableID, true, errors.New("codex: no refresh_token"))
		}
		return blob, stored.Access, stored.AccountID, nil
	}
	if !bypassBackoff {
		ac, err := a.State.GetAccount(string(adapter.Codex), blob.Identity.StableID)
		if err != nil {
			return blob, "", stored.AccountID, err
		}
		if ac.RefreshBackoffUntil > a.now().Unix() {
			return blob, "", stored.AccountID, errors.New("codex: refresh is in backoff")
		}
	}
	if a.HTTP.Client == nil && secutil.InTest() {
		return blob, "", stored.AccountID, errors.New("codex: refresh HTTP client is required in tests")
	}
	tok, err := a.HTTP.CodexRefresh(ctx, stored.Refresh)
	if err != nil {
		return blob, "", stored.AccountID, a.recordRefreshResult(adapter.Codex, blob.Identity.StableID, tok.Permanent, err)
	}
	nb, aerr := codex.ApplyRefresh(blob, tok, a.now())
	if aerr != nil {
		return blob, "", stored.AccountID, a.recordRefreshResult(adapter.Codex, blob.Identity.StableID, false, aerr)
	}
	if err := a.saveBlob(nb); err != nil {
		return nb, "", stored.AccountID, a.recordRefreshResult(adapter.Codex, blob.Identity.StableID, false, err)
	}
	if err := a.recordRefreshResult(adapter.Codex, blob.Identity.StableID, false, nil); err != nil {
		return nb, "", stored.AccountID, err
	}
	access := tok.AccessToken
	acct := stored.AccountID
	if na, err := codex.ReadAuth(nb); err == nil {
		if na.Access != "" {
			access = na.Access
		}
		if na.AccountID != "" {
			acct = na.AccountID
		}
	}
	return nb, access, acct, nil
}

func (a *App) keepAliveGrok(ctx context.Context, blob adapter.Blob, force bool) (adapter.Blob, string, error) {
	previous, err := grok.ReadAuth(blob)
	if err != nil {
		return blob, "", err
	}
	lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", string(adapter.Grok)+".lock"))
	if err != nil {
		return blob, "", err
	}
	defer lock.Close()
	blob, err = a.loadBlob(adapter.Grok, blob.Identity.StableID)
	if err != nil {
		return blob, "", err
	}
	latest, err := grok.ReadAuth(blob)
	if err != nil {
		return blob, "", err
	}
	ac, err := a.State.GetAccount(string(adapter.Grok), blob.Identity.StableID)
	if err != nil {
		return blob, "", err
	}
	force = force || ac.LastQuotaClass == string(quota.Expired)
	if latest.Key != previous.Key || latest.Refresh != previous.Refresh || !latest.ExpiresAt.Equal(previous.ExpiresAt) {
		force = false
	}
	return a.keepAliveGrokLocked(ctx, blob, force, false)
}

// The caller holds the tool lock and has loaded blob while holding that lock.
func (a *App) keepAliveGrokLocked(ctx context.Context, blob adapter.Blob, force, bypassBackoff bool) (adapter.Blob, string, error) {
	stored, err := grok.ReadAuth(blob)
	if err != nil {
		return blob, "", err
	}
	liveRaw, liveErr := os.ReadFile(filepath.Join(a.UserHome, ".grok", "auth.json"))
	if liveErr != nil && !os.IsNotExist(liveErr) {
		return blob, "", errors.New("grok: cannot read live credentials")
	}
	if liveErr == nil {
		live, err := grok.ReadAuthForIdentity(liveRaw, blob.Identity.StableID)
		if errors.Is(err, grok.ErrIdentityNotFound) {
			live, err = grok.ReadAuthBytes(liveRaw)
			if err == nil && grok.SameOIDCUser(stored, live) {
				return blob, "", errors.New("grok: inconsistent live account identity")
			}
		}
		if err != nil {
			return blob, "", errors.New("grok: cannot establish live identity")
		}
		if live.Key != "" && grok.SameOIDCUser(stored, live) {
			return a.keepAliveLiveGrokLocked(ctx, blob, live, force, bypassBackoff)
		}
	}
	if !force && stored.Key != "" && !stored.NeedsRefresh(a.now()) {
		return blob, stored.Key, nil
	}
	if !stored.Refreshable() {
		if stored.Key == "" {
			return blob, "", a.recordRefreshResult(adapter.Grok, blob.Identity.StableID, true, errors.New("grok: no refresh_token"))
		}
		return blob, stored.Key, nil
	}
	if !bypassBackoff {
		ac, err := a.State.GetAccount(string(adapter.Grok), blob.Identity.StableID)
		if err != nil {
			return blob, "", err
		}
		if ac.RefreshBackoffUntil > a.now().Unix() {
			return blob, "", errors.New("grok: refresh is in backoff")
		}
	}
	if a.HTTP.Client == nil && secutil.InTest() {
		return blob, "", errors.New("grok: refresh HTTP client is required in tests")
	}
	tok, err := a.HTTP.GrokRefresh(ctx, stored.Refresh, stored.ClientID)
	if err != nil {
		return blob, "", a.recordRefreshResult(adapter.Grok, blob.Identity.StableID, tok.Permanent, err)
	}
	nb, aerr := grok.ApplyRefresh(blob, tok, a.now())
	if aerr != nil {
		return blob, "", a.recordRefreshResult(adapter.Grok, blob.Identity.StableID, false, aerr)
	}
	if err := a.saveBlob(nb); err != nil {
		return nb, "", a.recordRefreshResult(adapter.Grok, blob.Identity.StableID, false, err)
	}
	if err := a.recordRefreshResult(adapter.Grok, blob.Identity.StableID, false, nil); err != nil {
		return nb, "", err
	}
	access := tok.AccessToken
	if na, err := grok.ReadAuth(nb); err == nil && na.Key != "" {
		access = na.Key
	}
	return nb, access, nil
}

func (a *App) recordRefreshResult(tool adapter.Tool, id string, permanent bool, refreshErr error) error {
	ac, err := a.State.GetAccount(string(tool), id)
	if err != nil {
		return errors.Join(refreshErr, err)
	}
	class := ac.LastQuotaClass
	backoff := ac.HTTPBackoffUntil
	var refreshBackoff int64
	if refreshErr != nil {
		refreshBackoff = a.now().Add(a.refreshRetryDelay(permanent)).Unix()
		if permanent {
			class = string(quota.Expired)
		}
	} else if class == string(quota.Expired) {
		class = string(quota.Unknown)
		backoff = 0
	}
	lastHTTP := ac.LastHTTPAt
	if refreshErr == nil && ac.LastQuotaClass == string(quota.Expired) {
		lastHTTP = 0
		err = a.State.LogQuota(string(tool), id, string(quota.Unknown), "credentials", ac.LastUsedPct, a.now())
	}
	probedAt := ac.LastProbedAt
	if refreshErr != nil {
		probedAt = a.now().Unix()
		failedClass := quota.Unknown
		if permanent {
			failedClass = quota.Expired
		}
		err = a.State.LogQuota(string(tool), id, string(failedClass), "refresh", 0, a.now())
	}
	updateErr := a.State.UpdateQuota(string(tool), id, class, ac.LastUsedPct, ac.LastResetsAt, probedAt, lastHTTP, backoff)
	refreshErrState := a.State.SetRefreshBackoff(string(tool), id, refreshBackoff)
	return errors.Join(refreshErr, err, updateErr, refreshErrState)
}

func (a *App) refreshFailureResult(tool adapter.Tool, id string) quota.Result {
	class := quota.Unknown
	if ac, err := a.State.GetAccount(string(tool), id); err == nil && ac.LastQuotaClass == string(quota.Expired) {
		class = quota.Expired
	}
	last, err := a.State.LatestQuota(string(tool), id)
	if err != nil || last.Ts != a.now().Unix() || last.Source != "refresh" || last.Class != string(class) {
		_ = a.State.LogQuota(string(tool), id, string(class), "refresh", 0, a.now())
	}
	return quota.Result{Class: class, Source: "refresh"}
}

func (a *App) probeAccount(ctx context.Context, tool adapter.Tool, id string, gateInterval bool) quota.Result {
	if id == "" || strings.HasPrefix(id, "desktop:") {
		return quota.Result{Class: quota.Unknown}
	}
	lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", string(tool)+".lock"))
	if err != nil {
		return quota.Result{Class: quota.Unknown}
	}
	defer lock.Close()
	return a.probeAccountLocked(ctx, tool, id, gateInterval)
}

func (a *App) serverThrottled(tool adapter.Tool, id string) bool {
	last, err := a.State.LatestQuota(string(tool), id)
	return err == nil && last.Source == "http_throttled"
}

// The caller holds the tool lock through credential refresh and quota storage.
func (a *App) probeAccountLocked(ctx context.Context, tool adapter.Tool, id string, gateInterval bool) quota.Result {
	cfg := a.cfgSnapshot()
	if a.HTTP.Client == nil && secutil.InTest() {
		acc, _ := a.State.GetAccount(string(tool), id)
		return quota.Result{Class: quota.Class(acc.LastQuotaClass), UsedPct: acc.LastUsedPct, ResetsAt: acc.LastResetsAt}
	}
	acc, err := a.State.GetAccount(string(tool), id)
	if err != nil {
		return quota.Result{Class: quota.Unknown}
	}
	now := a.now()
	if acc.HTTPBackoffUntil > now.Unix() && (gateInterval || a.serverThrottled(tool, id)) {
		// Manual refreshes may retry an ordinary failure at once, but not
		// before a throttling server's retry deadline: that extends the limit.
		return quota.Result{Class: quota.Class(acc.LastQuotaClass), UsedPct: acc.LastUsedPct, ResetsAt: acc.LastResetsAt, Source: "backoff"}
	}
	if gateInterval && acc.RefreshBackoffUntil > now.Unix() {
		return quota.Result{Class: quota.Unknown, Source: "refresh_backoff"}
	}
	if gateInterval && acc.HTTPBackoffUntil == 0 {
		if tool == adapter.Codex && acc.LastQuotaClass == string(quota.Exhausted) {
			// The current account needs the same early recovery checks as parked accounts.
			if !a.recoverDue(tool, acc) {
				return quota.Result{Class: quota.Exhausted, UsedPct: acc.LastUsedPct, ResetsAt: acc.LastResetsAt, Source: "cached"}
			}
		} else {
			interval := a.quotaInterval(string(tool), id)
			exhausted := acc.LastQuotaClass == string(quota.Exhausted)
			if exhausted && acc.LastResetsAt > now.Unix() {
				return quota.Result{Class: quota.Exhausted, UsedPct: acc.LastUsedPct, ResetsAt: acc.LastResetsAt, Source: "cached"}
			}
			// Antigravity also expires usable accounts at the first boundary
			// of either group. Never return a cache entry already rejected by observedQuota.
			resetPassed := (exhausted || tool == adapter.Antigravity) && acc.LastResetsAt > 0 &&
				acc.LastResetsAt > acc.LastHTTPAt && acc.LastResetsAt <= now.Unix()
			if !resetPassed && acc.LastHTTPAt > 0 && now.Unix()-acc.LastHTTPAt < int64(interval.Seconds()) {
				return quota.Result{Class: quota.Class(acc.LastQuotaClass), UsedPct: acc.LastUsedPct, ResetsAt: acc.LastResetsAt, Source: "cached"}
			}
		}
	}
	if tool == adapter.Antigravity && ctx.Err() != nil {
		// A slow earlier query consumed the budget. Leave unattempted accounts intact.
		return quota.Result{Class: quota.Unknown}
	}
	blob, err := a.loadBlob(tool, id)
	if err != nil {
		return quota.Result{Class: quota.Unknown}
	}
	if tool == adapter.Cursor && !a.cursorDesktopSync() && blob.Incomplete {
		acc, err = a.recheckCursorCLILocked(acc)
		if err != nil {
			return quota.Result{Class: quota.Unknown}
		}
		blob.Incomplete = acc.Incomplete
	}
	var res quota.Result
	switch tool {
	case adapter.Antigravity:
		res = a.probeAntigravityLocked(ctx, blob)
	case adapter.Codex:
		forced := acc.LastQuotaClass == string(quota.Expired)
		nb, tok, acct, kerr := a.keepAliveCodexLocked(ctx, blob, forced, !gateInterval)
		if kerr != nil {
			return a.refreshFailureResult(tool, id)
		}
		res, _ = a.HTTP.Codex(ctx, tok, acct)
		if res.Class == quota.Expired && !forced {
			_, tok2, acct2, rerr := a.keepAliveCodexLocked(ctx, nb, true, !gateInterval)
			if rerr != nil {
				return a.refreshFailureResult(tool, id)
			}
			if rerr == nil && tok2 != "" && tok2 != tok {
				res, _ = a.HTTP.Codex(ctx, tok2, acct2)
			}
		}
	case adapter.Grok:
		forced := acc.LastQuotaClass == string(quota.Expired)
		nb, tok, kerr := a.keepAliveGrokLocked(ctx, blob, forced, !gateInterval)
		if kerr != nil {
			return a.refreshFailureResult(tool, id)
		}
		res, _ = a.HTTP.Grok(ctx, tok)
		if res.Class == quota.Expired && !forced {
			_, tok2, rerr := a.keepAliveGrokLocked(ctx, nb, true, !gateInterval)
			if rerr != nil {
				return a.refreshFailureResult(tool, id)
			}
			if rerr == nil && tok2 != "" && tok2 != tok {
				res, _ = a.HTTP.Grok(ctx, tok2)
			}
		}
	case adapter.Cursor:
		var tok string
		if a.cursorDesktopSync() {
			tok, err = cursoradp.AccessToken(blob, now)
		} else {
			tok, err = cursoradp.CLIAccessToken(blob)
		}
		switch {
		case errors.Is(err, cursoradp.ErrSealed):
			// Nothing to ask with, and nothing changes until the next login.
			res = quota.Result{Class: quota.Unknown, Source: quota.SealedSource, RetryAfter: cfg.Backoff()}
		case err != nil:
			return quota.Result{Class: quota.Unknown}
		default:
			res, _ = a.HTTP.Cursor(ctx, tok)
		}
	case adapter.Kimi:
		forced := acc.LastQuotaClass == string(quota.Expired)
		nb, tok, kerr := a.keepAliveKimiLocked(ctx, blob, forced, !gateInterval)
		if kerr != nil {
			return a.refreshFailureResult(tool, id)
		}
		res, _ = a.HTTP.Kimi(ctx, tok)
		if res.Class == quota.Expired && !forced {
			_, next, err := a.keepAliveKimiLocked(ctx, nb, true, !gateInterval)
			if err != nil {
				return a.refreshFailureResult(tool, id)
			}
			if next != "" && next != tok {
				res, _ = a.HTTP.Kimi(ctx, next)
			}
		}
		// The coding /usages response carries no monthly window any more;
		// the desktop app reads it from the membership gateway instead.
		if !quota.KimiHasBucket(res.Buckets, "monthly") {
			if s, host, ok := a.kimiWebSessionToken(); ok && s.Sub == id {
				wctx, cancel := context.WithTimeout(ctx, 6*time.Second)
				if wres, werr := a.HTTP.KimiWebStats(wctx, host, s); werr == nil {
					res = quota.MergeKimiWebStats(res, wres)
				}
				cancel()
			}
		}
	case adapter.Claude:
		forced := acc.LastQuotaClass == string(quota.Expired)
		nb, tok, kerr := a.keepAliveClaudeLocked(ctx, blob, forced, !gateInterval)
		if kerr != nil {
			return a.refreshFailureResult(tool, id)
		}
		res, _ = a.HTTP.Claude(ctx, tok)
		if res.Class == quota.Expired && !forced {
			_, next, err := a.keepAliveClaudeLocked(ctx, nb, true, !gateInterval)
			if err != nil {
				return a.refreshFailureResult(tool, id)
			}
			if next != "" && next != tok {
				res, _ = a.HTTP.Claude(ctx, next)
			}
		}
	case adapter.ZCode:
		c, err := zcode.CredsFromBlob(blob)
		if err != nil {
			return quota.Result{Class: quota.Unknown}
		}
		if c.APIKey != "" {
			res, _ = a.HTTP.ZCode(ctx, c.APIKey, c.Provider)
		} else if c.ProjectKeyLocation != nil {
			p := c.ProjectKeyLocation
			res, _ = a.HTTP.ZCodeOAuth(ctx, c.OAuthAccessToken, c.Provider, p.OrganizationID, p.ProjectID, p.APIKeyID)
		}
	case adapter.Devin:
		c, err := devin.CredsFromBlob(blob)
		if err != nil {
			return quota.Result{Class: quota.Unknown}
		}
		res, _ = a.HTTP.Devin(ctx, c.APIKey, c.Server)
	default:
		return quota.Result{Class: quota.Unknown}
	}
	// Refresh can change an expired authentication state before the quota request.
	now = a.now()
	acc, err = a.State.GetAccount(string(tool), id)
	if err != nil {
		return quota.Result{Class: quota.Unknown}
	}
	if tool == adapter.Antigravity {
		// Use the same observation instant for the windows and quota log.
		// Credential-only events can advance the log without new readings.
		for i := range res.Buckets {
			res.Buckets[i].ObservedAt = now.Unix()
		}
	}
	if res.Class == quota.Unknown {
		backoff := now.Add(quotaRetryDelay(acc, res.RetryAfter)).Unix()
		class := acc.LastQuotaClass
		pct := acc.LastUsedPct
		resets := acc.LastResetsAt
		if tool == adapter.Antigravity {
			// Both groups must be known in the latest response. A missing
			// window or failed request revokes automatic-switch evidence.
			class, pct, resets = string(quota.Unknown), 0, 0
			_ = a.State.SetQuotaDetail(string(tool), id, quota.EncodeBuckets(res.Buckets))
		}
		// Missing quota fields do not invalidate a successful authentication,
		// and a sealed login was never put to the test: an earlier "expired"
		// came of sending its ciphertext.
		if class == string(quota.Expired) && (res.Authenticated || res.Source == quota.SealedSource) {
			class = string(quota.Unknown)
		}
		if class == "" {
			class = string(quota.Unknown)
		}
		_ = a.State.UpdateQuota(string(tool), id, class, pct, resets, now.Unix(), now.Unix(), backoff)
		if tool != adapter.Antigravity && len(res.Buckets) > 0 {
			merged := quota.MergeBuckets(quota.DecodeBuckets(acc.QuotaDetail), res.Buckets)
			_ = a.State.SetQuotaDetail(string(tool), id, quota.EncodeBuckets(merged))
		}
		if res.Plan != "" {
			_ = a.State.SetPlanHint(string(tool), id, quota.MergePlan(acc.PlanHint, res.Plan))
		}
		_ = a.State.LogQuota(string(tool), id, string(res.Class), res.Source, res.UsedPct, now)
		return res
	}
	var backoff int64
	if res.Class == quota.SubscriptionRequired {
		// Clear any previous "expired" diagnosis and old usage. Only back
		// off quota checks; a token refresh cannot grant a subscription.
		backoff = now.Add(cfg.Backoff()).Unix()
		_ = a.State.SetRefreshBackoff(string(tool), id, 0)
		_ = a.State.SetQuotaDetail(string(tool), id, "")
		_ = a.State.SetCooling(string(tool), id, 0)
	}
	if res.Class == quota.Expired {
		backoff = now.Add(cfg.Backoff()).Unix()
		_ = a.State.SetRefreshBackoff(string(tool), id, backoff)
	}
	_ = a.State.UpdateQuota(string(tool), id, string(res.Class), res.UsedPct, res.ResetsAt, now.Unix(), now.Unix(), backoff)
	if (tool == adapter.Grok || tool == adapter.Devin || tool == adapter.Kimi || tool == adapter.ZCode || tool == adapter.Claude || tool == adapter.Antigravity) && (res.Class == quota.OK || res.Class == quota.Soft || res.Class == quota.Exhausted) {
		// These providers return complete snapshots; remove obsolete windows after plan changes.
		_ = a.State.SetQuotaDetail(string(tool), id, quota.EncodeBuckets(res.Buckets))
	} else if len(res.Buckets) > 0 {
		_ = a.State.SetQuotaDetail(string(tool), id, quota.EncodeBuckets(quota.MergeBuckets(quota.DecodeBuckets(acc.QuotaDetail), res.Buckets)))
	}
	if res.Plan != "" {
		_ = a.State.SetPlanHint(string(tool), id, quota.MergePlan(acc.PlanHint, res.Plan))
	}
	_ = a.State.LogQuota(string(tool), id, string(res.Class), res.Source, res.UsedPct, now)
	a.observeQuota(tool, id, res, now)
	switch res.Class {
	case quota.Exhausted:
		a.setCooling(string(tool), id, res.ResetsAt)
	case quota.OK, quota.Soft:
		_ = a.State.SetCooling(string(tool), id, 0)
	}
	return res
}

func (a *App) setCooling(tool, id string, resetsAt int64) {
	until := resetsAt
	if until <= a.now().Unix() {
		until = a.now().Add(5 * time.Hour).Unix()
	}
	_ = a.State.SetCooling(tool, id, until)
}

func (a *App) considerSwitch(tool adapter.Tool) {
	if a.CheckAction(tool, "auto_switch") != nil {
		return
	}
	if tool == adapter.ZCode {
		return
	}
	cfg := a.cfgSnapshot()
	if !cfg.General.AutoSwitch || !cfg.ToolEnabled(string(tool)) {
		return
	}
	p, _ := a.State.GetPointer(string(tool))
	next := a.pickNext(tool, p.StableID)
	if next == "" {
		a.Notify.Send("qswitch", fmt.Sprintf("%s all accounts exhausted", tool))
		return
	}
	ad := a.Adapters[tool]
	auto, _ := ad.AutoBlockers(a.UserHome)
	// Re-probing an exhausted account must not restart a queued switch: the
	// managed Claude generation is keyed by QueuedAt and spans daemon ticks.
	if prev, err := a.State.GetPending(string(tool)); err == nil && prev.Reason == "exhausted" && prev.FromID == p.StableID && prev.ToID == next {
		a.TryApply(tool, false)
		return
	}
	pend := state.Pending{Tool: string(tool), FromID: p.StableID, ToID: next, QueuedAt: a.now().Unix(), Reason: "exhausted", BlockedByPID: joinPIDs(auto.AllPIDs())}
	_ = a.State.SetPending(pend)
	a.logSwitch(tool, pendingKey(pend)+" queued", "%s is used up; switching to %s%s", a.accountName(tool, pend.FromID), a.accountName(tool, next), a.expiryNote(tool, next))
	a.Notify.Send("qswitch", fmt.Sprintf("%s quota exhausted; will switch to %s", tool, next))
	a.TryApply(tool, false)
}

// switchToEnrolled queues a switch when a just-enrolled account has quota
// and the current account is exhausted. Without it the switch waits for the
// next scheduled probe of the current account, which can be 30 minutes for
// a Codex account parked on its recovery checks.
func (a *App) switchToEnrolled(tool adapter.Tool, enrolled quota.Result) {
	if enrolled.Class != quota.OK && enrolled.Class != quota.Soft {
		return
	}
	p, err := a.State.GetPointer(string(tool))
	if err != nil || p.StableID == "" {
		return
	}
	cur, err := a.State.GetAccount(string(tool), p.StableID)
	if err != nil || quota.Class(cur.LastQuotaClass) != quota.Exhausted {
		return
	}
	a.considerSwitch(tool)
}

// candidate orders usable accounts by when their remaining quota is lost:
// the account whose longest window resets first is used first, even one near
// its limit, so quota about to be forfeited is spent. Equal or unknown resets
// fall back to OK before Soft, then the least used.
type candidate struct {
	rank      int
	usedPct   float64
	expiresAt int64 // reset of the longest quota window; 0 if unknown
}

func (c candidate) better(o candidate) bool {
	if c.expiresAt != o.expiresAt {
		// A known expiry beats an unknown one; otherwise the sooner wins.
		return o.expiresAt == 0 || (c.expiresAt != 0 && c.expiresAt < o.expiresAt)
	}
	if c.rank != o.rank {
		return c.rank < o.rank
	}
	return c.usedPct < o.usedPct
}

// quotaExpiry is the reset time of the longest window still open: unused
// quota in that window is forfeited when it resets. Short windows (5 hours)
// refill continually and do not mark quota as expiring.
func quotaExpiry(buckets []quota.Bucket, now int64) int64 {
	var latest int64
	for _, b := range buckets {
		if b.ResetsAt > now && b.ResetsAt > latest {
			latest = b.ResetsAt
		}
	}
	return latest
}

func (a *App) pickNext(tool adapter.Tool, current string) string {
	accs, _ := a.State.ListAccounts(string(tool))
	var best string
	var bestCandidate candidate
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	now := a.now().Unix()
	for _, ac := range accs {
		if ac.StableID == current || (ac.Incomplete && (tool != adapter.Cursor || a.cursorDesktopSync())) || ac.StaleCLI || strings.HasPrefix(ac.StableID, "desktop:") {
			continue
		}
		if ac.CoolingUntil > now {
			continue
		}
		c := a.candidateRank(ctx, tool, ac)
		if c.rank >= 2 {
			continue
		}
		if best == "" || c.better(bestCandidate) {
			bestCandidate = c
			best = ac.StableID
		}
	}
	return best
}

func (a *App) candidateRank(ctx context.Context, tool adapter.Tool, ac state.Account) candidate {
	unusable := candidate{rank: 9}
	lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", string(tool)+".lock"))
	if err != nil {
		return unusable
	}
	defer lock.Close()
	ac, err = a.State.GetAccount(string(tool), ac.StableID)
	if err != nil {
		return unusable
	}
	ac, err = a.recheckCursorCLILocked(ac)
	if err != nil || ac.Incomplete || ac.StaleCLI || ac.CoolingUntil > a.now().Unix() {
		return unusable
	}
	res, err := a.automaticQuotaLocked(ctx, tool, ac.StableID)
	if err != nil || (res.Class != quota.OK && res.Class != quota.Soft) {
		return unusable
	}
	c := candidate{rank: 1, usedPct: res.UsedPct}
	if res.Class == quota.OK {
		c.rank = 0
	}
	// The accepted observation and its windows are written together by a probe.
	if latest, err := a.State.GetAccount(string(tool), ac.StableID); err == nil {
		c.expiresAt = quotaExpiry(quota.DecodeBuckets(latest.QuotaDetail), a.now().Unix())
	}
	return c
}

func (a *App) TryApply(tool adapter.Tool, killCLI bool) (retErr error) {
	if err := a.CheckScope(tool); err != nil {
		return err
	}
	if tool == adapter.ZCode {
		return a.State.ClearPending(string(tool))
	}
	if !a.Capabilities(tool)["switch"].Available {
		return nil
	}
	lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", string(tool)+".lock"))
	if err != nil {
		return err
	}
	defer lock.Close()
	// A pending rotation spans daemon ticks. Cancellation releases admission
	// gates; only a completed credential switch authorizes task continuation.
	releaseManaged, committed := true, false
	managedGeneration := ""
	if tool == adapter.Claude {
		defer func() {
			if releaseManaged {
				retErr = errors.Join(retErr, managed.Release(a.DataDir, managedGeneration, committed))
			}
		}()
	}
	cfg := a.cfgSnapshot()
	pend, err := a.State.GetPending(string(tool))
	if err != nil || pend.ToID == "" {
		return err
	}
	if pend.Reason == "exhausted" {
		if !cfg.General.AutoSwitch || !cfg.ToolEnabled(string(tool)) {
			return a.cancelSwitch(tool, pend, "automatic switching is off")
		}
		p, err := a.State.GetPointer(string(tool))
		if err != nil {
			return err
		}
		if p.StableID != pend.FromID {
			return a.cancelSwitch(tool, pend, "the live account changed")
		}
		ac, err := a.State.GetAccount(string(tool), pend.FromID)
		if err != nil {
			return err
		}
		if quota.Class(ac.LastQuotaClass) != quota.Exhausted {
			return a.cancelSwitch(tool, pend, "the used-up account has quota again")
		}
		target, err := a.State.GetAccount(string(tool), pend.ToID)
		if err != nil {
			return err
		}
		target, err = a.recheckCursorCLILocked(target)
		if err != nil {
			return a.cancelSwitch(tool, pend, err.Error())
		}
		if target.Incomplete || target.StaleCLI || target.CoolingUntil > a.now().Unix() {
			return a.cancelSwitch(tool, pend, "the next account cannot be used now")
		}
		if quota.Class(target.LastQuotaClass) != quota.OK && quota.Class(target.LastQuotaClass) != quota.Soft {
			return a.cancelSwitch(tool, pend, "the next account has no quota left")
		}
	}
	if pend.Reason == reasonExpiring {
		if why, err := a.expiringStillDue(tool, pend); err != nil || why != "" {
			if err != nil {
				return err
			}
			return a.cancelSwitch(tool, pend, why)
		}
		// Nothing is used up, so nothing waits for this switch. It starts only
		// when every session is idle, and never holds a turn or a message.
		busy, err := busySessions(a.DataDir)
		if err != nil {
			return err
		}
		if len(busy) > 0 {
			a.logSwitch(tool, pendingKey(pend)+" idle", "switch from %s to %s waits until every session is idle", a.accountName(tool, pend.FromID), a.accountName(tool, pend.ToID))
			return nil
		}
	}
	ad := a.Adapters[tool]
	auto, err := ad.AutoBlockers(a.UserHome)
	if err != nil {
		if errors.Is(err, managed.ErrRunnerUnavailable) {
			// A runner that did not answer is no reason to cancel the switch;
			// cancelling restarts every session that already exited without
			// its continuation. Retry on the next tick.
			releaseManaged = false
		}
		return err
	}
	if auto.ManualBusy() && tool != adapter.Claude {
		if !ad.Idle(a.UserHome, cfg.IdleGrace()) {
			return nil
		}
		killCLI = true
	}
	if pend.Reason == "exhausted" {
		// A pending switch may wait for the CLI for hours. Validate quota only
		// when it can proceed, before closing an app or terminating a process.
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		exhausted, err := a.sourceExhaustedLocked(ctx, tool, pend.FromID)
		if err != nil {
			return err
		}
		if !exhausted {
			return a.cancelSwitch(tool, pend, "the used-up account has quota again")
		}
		to, err := a.automaticQuotaLocked(ctx, tool, pend.ToID)
		if err != nil {
			return err
		}
		if to.Class != quota.OK && to.Class != quota.Soft {
			return a.cancelSwitch(tool, pend, "the next account has no quota left")
		}
		// The target request can cross the source's recovery deadline, and
		// configuration can be reloaded while HTTP is in flight.
		cfg = a.cfgSnapshot()
		if !cfg.General.AutoSwitch || !cfg.ToolEnabled(string(tool)) {
			return a.cancelSwitch(tool, pend, "automatic switching is off")
		}
		from, err := a.State.GetAccount(string(tool), pend.FromID)
		if err != nil {
			return err
		}
		if exhausted, err = a.knownExhausted(tool, from); err != nil {
			return err
		}
		target, err := a.State.GetAccount(string(tool), pend.ToID)
		if err != nil {
			return err
		}
		res, fresh, err := a.cachedAutomaticQuota(tool, target)
		if err != nil {
			return err
		}
		if !exhausted || !fresh || (res.Class != quota.OK && res.Class != quota.Soft) {
			return a.cancelSwitch(tool, pend, "the latest quota check no longer supports it")
		}
	}
	if pend.Reason == reasonExpiring {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		to, err := a.automaticQuotaLocked(ctx, tool, pend.ToID)
		if err != nil {
			return err
		}
		if to.Class != quota.OK && to.Class != quota.Soft {
			return a.cancelSwitch(tool, pend, "the next account has no quota left")
		}
		if why, err := a.expiringStillDue(tool, pend); err != nil || why != "" {
			if err != nil {
				return err
			}
			return a.cancelSwitch(tool, pend, why)
		}
	}
	if pend.Reason == reasonLoginEnded {
		why, err := a.loginEndedStillDue(tool, pend)
		if err != nil {
			return err
		}
		if why != "" {
			return a.cancelSwitch(tool, pend, why)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		to, err := a.automaticQuotaLocked(ctx, tool, pend.ToID)
		if err != nil {
			return err
		}
		if to.Class != quota.OK && to.Class != quota.Soft {
			return a.cancelSwitch(tool, pend, "the next account cannot be used now")
		}
	}
	if tool == adapter.Claude {
		managedGeneration = fmt.Sprintf("%s:%s:%d", pend.FromID, pend.ToID, pend.QueuedAt)
		ready, waiting, err := managed.Prepare(a.DataDir, managedGeneration, auto.ManualPIDs())
		if err != nil {
			if errors.Is(err, managed.ErrRunnerUnavailable) {
				releaseManaged = false
			}
			return err
		}
		if !ready {
			if pend.Reason == reasonExpiring && !anyExiting(waiting) {
				// A session got busy after the idle check. Release it rather
				// than hold its input, and try again when every one is idle.
				return nil
			}
			a.logWaiting(tool, pend, waiting)
			releaseManaged = false
			return nil
		}
		killCLI = false // Managed sessions exit through Claude's own command.
	}
	var automatic *state.Pending
	if tool == adapter.Antigravity {
		automatic = &pend
	}
	retErr = a.switchLocked(tool, pend.ToID, adapter.RestoreOpts{}, killCLI, automatic)
	if errors.Is(retErr, adapter.ErrRestorePrecondition) {
		return a.cancelSwitch(tool, pend, retErr.Error())
	}
	committed = retErr == nil
	if committed {
		a.logSwitch(tool, pendingKey(pend)+" done", "switched from %s to %s, %s after the switch was queued", a.accountName(tool, pend.FromID), a.accountName(tool, pend.ToID), a.since(pend.QueuedAt))
	}
	return retErr
}

// logSwitch writes a line about a switch to the daemon log. key names the
// state the line describes, and nothing is written while it stays the same,
// so a switch that waits for minutes logs each change once, not every tick.
// Until 11-04 nothing was logged, and finding out why a switch waited from
// 05:17 to 05:50 took reading every session's transcript.
func (a *App) logSwitch(tool adapter.Tool, key, format string, args ...any) {
	if a.Log == nil {
		return
	}
	a.logMu.Lock()
	defer a.logMu.Unlock()
	if a.switchLog[tool] == key {
		return
	}
	if a.switchLog == nil {
		a.switchLog = make(map[adapter.Tool]string)
	}
	a.switchLog[tool] = key
	a.Log("%s: %s", tool, fmt.Sprintf(format, args...))
}

func pendingKey(p state.Pending) string {
	return fmt.Sprintf("%s>%s@%d", p.FromID, p.ToID, p.QueuedAt)
}

// logWaiting names the sessions a queued switch waits for and why. A busy
// session's reason changes every few seconds, so only a change in which
// sessions it waits for, or in whether they are exiting or overdue, makes a
// new line.
func (a *App) logWaiting(tool adapter.Tool, p state.Pending, waiting []managed.Waiting) {
	keys := make([]string, 0, len(waiting))
	parts := make([]string, 0, len(waiting))
	for _, w := range waiting {
		id := w.SessionID
		if len(id) > 8 {
			id = id[:8]
		}
		if id == "" {
			id = "a starting session"
		}
		state := "busy"
		if managed.Exiting(w.Reason) {
			state = w.Reason
		}
		keys = append(keys, id+"/"+state)
		parts = append(parts, fmt.Sprintf("%s (%s)", id, w.Reason))
	}
	sort.Strings(keys)
	a.logSwitch(tool, pendingKey(p)+" waits "+strings.Join(keys, ","), "switch from %s to %s waits for %s", a.accountName(tool, p.FromID), a.accountName(tool, p.ToID), strings.Join(parts, "; "))
}

// cancelSwitch drops a queued switch and logs why.
func (a *App) cancelSwitch(tool adapter.Tool, p state.Pending, why string) error {
	a.logSwitch(tool, pendingKey(p)+" cancelled", "switch from %s to %s cancelled %s after it was queued: %s", a.accountName(tool, p.FromID), a.accountName(tool, p.ToID), a.since(p.QueuedAt), why)
	return a.State.ClearPending(string(tool))
}

// logSwitchError logs an error that holds up a queued switch.
func (a *App) logSwitchError(tool adapter.Tool, err error) {
	p, perr := a.State.GetPending(string(tool))
	if perr != nil || p.ToID == "" {
		return
	}
	a.logSwitch(tool, pendingKey(p)+" error "+err.Error(), "switch from %s to %s held up: %v", a.accountName(tool, p.FromID), a.accountName(tool, p.ToID), err)
}

// accountName is a short account ID with the account's label.
func (a *App) accountName(tool adapter.Tool, id string) string {
	short := id
	if len(short) > 8 {
		short = short[:8]
	}
	if ac, err := a.State.GetAccount(string(tool), id); err == nil {
		if label := accountLabel(ac); label != "" && label != id {
			return short + " (" + label + ")"
		}
	}
	return short
}

// expiryNote tells when an account's remaining quota expires, if known.
func (a *App) expiryNote(tool adapter.Tool, id string) string {
	ac, err := a.State.GetAccount(string(tool), id)
	if err != nil {
		return ""
	}
	if at := quotaExpiry(quota.DecodeBuckets(ac.QuotaDetail), a.now().Unix()); at > 0 {
		return ", whose quota expires " + time.Unix(at, 0).Format("01-02 15:04")
	}
	return ""
}

func (a *App) since(unix int64) time.Duration {
	return a.now().Sub(time.Unix(unix, 0)).Round(time.Second)
}

func (a *App) Apply(tool adapter.Tool, killCLI bool) error {
	if tool == "" {
		var first error
		for _, t := range a.ManagedTools() {
			if err := a.TryApply(t, killCLI); err != nil && first == nil {
				first = err
			}
		}
		return first
	}
	if err := a.CheckAction(tool, "switch"); err != nil {
		return err
	}
	return a.TryApply(tool, killCLI)
}

func (a *App) Doctor() string { return a.doctorTools(a.ManagedTools()) }

func (a *App) DoctorTool(ctx context.Context, tool adapter.Tool) string {
	if err := a.CheckScope(tool); err != nil {
		return err.Error()
	}
	report := a.doctorTools([]adapter.Tool{tool})
	if tool == adapter.Antigravity {
		report += a.AntigravityNativeUsage(ctx) + "\n"
	}
	return report
}

func (a *App) doctorTools(tools []adapter.Tool) string {
	cfg := a.cfgSnapshot()
	var b strings.Builder
	fmt.Fprintf(&b, "data=%s home=%s test=%v daemon=%v\n", a.DataDir, a.UserHome, secutil.InTest(), a.daemonRunning())
	for _, t := range tools {
		for action, capability := range a.Capabilities(t) {
			if !capability.Available {
				fmt.Fprintf(&b, "%s %s unavailable: %s\n", t, action, capability.Reason)
			}
		}
		ad := a.Adapters[t]
		h, _ := ad.ManualBlockers(a.UserHome)
		au, _ := ad.AutoBlockers(a.UserHome)
		if t == adapter.Claude {
			h = au
		}
		p, _ := a.State.GetPointer(string(t))
		fmt.Fprintf(&b, "%s live=%s desync=%v manual_busy=%v auto_busy=%v chatgpt=%v cursor_app=%v pids=%v enabled=%v\n",
			t, p.StableID, (p.Desync && (t != adapter.Cursor || a.cursorDesktopSync())), h.ManualBusy(), au.AutoBusy(), au.ChatGPTApp, h.CursorApp, h.ManualPIDs(), cfg.ToolEnabled(string(t)))
		for _, pth := range ad.LivePaths(a.UserHome) {
			st, err := os.Stat(pth)
			if err != nil {
				fmt.Fprintf(&b, "  missing %s\n", pth)
				continue
			}
			fmt.Fprintf(&b, "  %s size=%d mode=%s\n", pth, st.Size(), st.Mode())
		}
	}
	vsc := filepath.Join(a.UserHome, "Library", "Application Support", "Cursor", "User", "globalStorage", "state.vscdb")
	if containsTool(tools, adapter.Cursor) && a.cursorDesktopSync() {
		if st, err := os.Stat(vsc); err == nil {
			fmt.Fprintf(&b, "cursor vscdb size=%d (read-only doctor; tests must not open live db)\n", st.Size())
		}
	}
	return b.String()
}

func (a *App) daemonRunning() bool {
	if a.ListProcs == nil {
		return false
	}
	list, err := a.ListProcs()
	if err != nil {
		return false
	}
	self := os.Getpid()
	for _, p := range list {
		base := p.Command
		if i := strings.IndexByte(base, ' '); i >= 0 {
			base = base[:i]
		}
		if filepath.Base(base) == "qswitchd" && p.PID != self {
			return true
		}
	}
	return false
}

func (a *App) RunDaemon(ctx context.Context) error {
	return a.RunDaemonTools(ctx, adapter.AllTools())
}

// RunDaemonTools scopes a dedicated installation without capturing credentials
// for other products on the same machine. The default daemon still manages all.
func (a *App) RunDaemonTools(ctx context.Context, tools []adapter.Tool) error {
	if err := a.SetManagedTools(tools); err != nil {
		return err
	}
	// Reload separately so slow provider requests cannot delay an auto-off change.
	var lastConfigError string
	reload := func() {
		err := a.ReloadConfig()
		if err == nil {
			lastConfigError = ""
			return
		}
		if msg := err.Error(); msg != lastConfigError {
			fmt.Fprintln(os.Stderr, "config reload failed; keeping previous settings:", msg)
			lastConfigError = msg
		}
	}
	reload()
	// Housekeeping shares the config goroutine so no tool worker waits on it.
	prune := func() {
		if _, err := a.State.PruneQuotaLog(a.now().Add(-config.QuotaLogRetention)); err != nil {
			fmt.Fprintln(os.Stderr, "quota log prune failed:", err)
		}
	}
	prune()
	configCtx, cancelConfig := context.WithCancel(ctx)
	configDone := make(chan struct{})
	go func() {
		defer close(configDone)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		daily := time.NewTicker(24 * time.Hour)
		defer daily.Stop()
		for {
			select {
			case <-configCtx.Done():
				return
			case <-ticker.C:
				reload()
			case <-daily.C:
				prune()
			}
		}
	}()
	defer func() {
		cancelConfig()
		<-configDone
	}()
	a.Notify.Send("qswitch", "daemon started")
	// One worker per tool: a slow provider request delays only its own tool.
	// Steps for one tool stay serialized, and each step still takes the tool's
	// credential lock, so manual web/CLI operations remain mutually exclusive.
	var workers sync.WaitGroup
	for _, t := range tools {
		workers.Go(func() { a.runToolWorker(ctx, t) })
	}
	workers.Wait()
	return nil
}

func (a *App) runToolWorker(ctx context.Context, tool adapter.Tool) {
	tIngest := time.NewTicker(2 * time.Second)
	tLocal := time.NewTicker(30 * time.Second)
	tHTTP := time.NewTicker(2 * time.Minute) // actual HTTP still gated by min_http_interval
	tApply := time.NewTicker(5 * time.Second)
	defer tIngest.Stop()
	defer tLocal.Stop()
	defer tHTTP.Stop()
	defer tApply.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tIngest.C:
			_ = a.Ingest(tool)
		case <-tLocal.C:
			a.ProbeLocal(tool)
		case <-tHTTP.C:
			if a.HTTP.Client == nil && secutil.InTest() {
				continue
			}
			a.KeepAlive(ctx, tool)
			a.ProbeHTTP(ctx, tool, false)
			a.ProbeRecovered(ctx, tool, false)
			a.considerLoginEnded(ctx, tool)
			a.considerExpiring(tool)
		case <-tApply.C:
			if tool == adapter.Claude && managed.TakeLimitHit(a.DataDir) {
				a.ProbeLimitHit(ctx, tool)
			}
			if a.HTTP.Client != nil || !secutil.InTest() {
				a.ProbeReset(ctx, tool)
			}
			if err := a.TryApply(tool, false); err != nil {
				a.logSwitchError(tool, err)
			}
			a.continueInterrupted(tool)
		}
	}
}

func joinPIDs(p []int) string {
	var s []string
	for _, n := range p {
		s = append(s, strconv.Itoa(n))
	}
	return strings.Join(s, ",")
}

func Fingerprint(b []byte) [32]byte { return sha256.Sum256(b) }
