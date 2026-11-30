package app

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qswitch/internal/adapter"
	"qswitch/internal/adapter/claude"
	"qswitch/internal/clock"
	"qswitch/internal/livefile"
)

// emptiedClaudeLive is what Claude Code leaves in the credentials file once
// the login can no longer be renewed.
const emptiedClaudeLive = `{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0,"refreshTokenExpiresAt":1795994643705,"scopes":["user:inference","user:profile"],"subscriptionType":"pro","loginEnded":"time_limit"}}`

// loginEndedSetup has the live account "source" with quota left and its
// login ended, and "target" stored with quota. Renewing source's stored login
// is refused, as it is for a login past its time limit.
func loginEndedSetup(t *testing.T) *App {
	t.Helper()
	a := pendingClaudeSwitch(t)
	if err := a.State.ClearPending("claude"); err != nil {
		t.Fatal(err)
	}
	seedClaudeQuota(t, a, "source", "ok", 0)
	a.HTTP.Client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/oauth/token":
			return claudeRecoveryResponse(req, 400, `{"error":"invalid_grant"}`), nil
		case "/api/oauth/profile":
			id := "source"
			if req.Header.Get("Authorization") == "Bearer target-access" {
				id = "target"
			}
			return claudeRecoveryResponse(req, 200, `{"account":{"uuid":"`+id+`"}}`), nil
		}
		t.Errorf("unexpected HTTP path %s", req.URL.Path)
		return claudeRecoveryResponse(req, 500, `{}`), nil
	})}
	emptyClaudeLive(t, a)
	return a
}

func emptyClaudeLive(t *testing.T, a *App) {
	t.Helper()
	if err := livefile.AtomicWrite(a.Adapters[adapter.Claude].LivePaths(a.UserHome)[0], []byte(emptiedClaudeLive), 0o600); err != nil {
		t.Fatal(err)
	}
}

func liveClaudeAccess(t *testing.T, a *App) string {
	t.Helper()
	c, err := claude.ReadLiveCreds(a.UserHome)
	if err != nil {
		t.Fatal(err)
	}
	return c.AccessToken
}

// On novix the live account's login reached its time limit on 11-29. The
// account kept showing as usable, nothing queued a switch, and eight sessions
// sat at "Please run /login" for five hours.
func TestEndedLiveLoginSwitchesToTheNextAccount(t *testing.T) {
	a := loginEndedSetup(t)
	lines := captureLog(a)
	s := &fakeRunner{ready: true, exitWorks: true}
	startFakeRunner(t, a, 1, s)
	a.considerLoginEnded(context.Background(), adapter.Claude)
	if ac, _ := a.State.GetAccount("claude", "source"); ac.LastQuotaClass != "expired" {
		t.Fatalf("the account whose login ended is still shown as %q", ac.LastQuotaClass)
	}
	if pend, _ := a.State.GetPending("claude"); pend.FromID != "source" || pend.ToID != "target" || pend.Reason != reasonLoginEnded {
		t.Fatalf("no switch queued for the ended login: %+v", pend)
	}
	if err := applyTick(a); err != nil {
		t.Fatal(err)
	}
	if p, _ := a.State.GetPointer("claude"); p.StableID != "target" {
		t.Fatalf("live account is still %s", p.StableID)
	}
	if got := liveClaudeAccess(t, a); got != "target-access" {
		t.Fatalf("live credentials hold %q", got)
	}
	s.mu.Lock()
	committed := s.committed
	s.mu.Unlock()
	if !committed {
		t.Fatal("the session was not restarted for the switch")
	}
	got := *lines
	if len(got) < 2 || !strings.Contains(got[0], "source's login has ended; switching to target") || !strings.Contains(got[len(got)-1], "switched from source to target") {
		t.Fatalf("switch logged as %q", got)
	}
}

// Sessions wait on a dead login either way, so the switch does not wait for
// the daemon to be asked twice, and it is queued once.
func TestEndedLiveLoginKeepsOneQueuedSwitch(t *testing.T) {
	a := loginEndedSetup(t)
	s := &fakeRunner{reason: "model turn running", exitWorks: true}
	startFakeRunner(t, a, 1, s)
	a.considerLoginEnded(context.Background(), adapter.Claude)
	first, _ := a.State.GetPending("claude")
	if err := applyTick(a); err != nil {
		t.Fatal(err)
	}
	a.Clock = clock.Fixed{T: a.now().Add(time.Minute)}
	a.considerLoginEnded(context.Background(), adapter.Claude)
	if again, _ := a.State.GetPending("claude"); again != first || first.Reason != reasonLoginEnded {
		t.Fatalf("queued switch changed from %+v to %+v", first, again)
	}
	if p, _ := a.State.GetPointer("claude"); p.StableID != "source" {
		t.Fatal("switched while a session was still in its turn")
	}
}

// With nowhere to go the daemon says what to do, once, and signing in to an
// account is what starts the switch.
func TestEndedLiveLoginWithNoOtherAccountSaysSoOnce(t *testing.T) {
	a := loginEndedSetup(t)
	seedClaudeQuota(t, a, "target", "exhausted", 100)
	lines := captureLog(a)
	for range 3 {
		a.considerLoginEnded(context.Background(), adapter.Claude)
	}
	if pend, _ := a.State.GetPending("claude"); pend.ToID != "" {
		t.Fatalf("queued a switch to an account without quota: %+v", pend)
	}
	if got := *lines; len(got) != 1 || !strings.Contains(got[0], "no other account can be used; sign in again with `qswitch login claude`") {
		t.Fatalf("logged %q", got)
	}
	seedClaudeQuota(t, a, "target", "ok", 10)
	a.considerLoginEnded(context.Background(), adapter.Claude)
	if pend, _ := a.State.GetPending("claude"); pend.ToID != "target" || pend.Reason != reasonLoginEnded {
		t.Fatalf("no switch once an account could be used: %+v", pend)
	}
}

// Running /login in a session repairs the live account in place; the queued
// switch must not then move every session to another account.
func TestSwitchFromEndedLoginIsCancelledOnceSignedInAgain(t *testing.T) {
	a := loginEndedSetup(t)
	lines := captureLog(a)
	s := &fakeRunner{ready: true, exitWorks: true}
	startFakeRunner(t, a, 1, s)
	a.considerLoginEnded(context.Background(), adapter.Claude)
	writeClaudeRecoveryLive(t, a, "new-access", "new-refresh", a.now().Add(time.Hour))
	if err := applyTick(a); err != nil {
		t.Fatal(err)
	}
	if pend, _ := a.State.GetPending("claude"); pend.ToID != "" {
		t.Fatalf("switch still queued: %+v", pend)
	}
	if p, _ := a.State.GetPointer("claude"); p.StableID != "source" {
		t.Fatalf("live account moved to %s", p.StableID)
	}
	if got := liveClaudeAccess(t, a); got != "new-access" {
		t.Fatalf("the new login was replaced by %q", got)
	}
	if got := *lines; !strings.Contains(got[len(got)-1], "the live account is signed in again") {
		t.Fatalf("cancellation logged as %q", got)
	}
}

// Automatic switching off keeps the live account, but the account is still
// shown as expired, not as usable.
func TestEndedLiveLoginIsShownExpiredWithAutomaticSwitchingOff(t *testing.T) {
	a := loginEndedSetup(t)
	a.Cfg.General.AutoSwitch = false
	a.considerLoginEnded(context.Background(), adapter.Claude)
	if ac, _ := a.State.GetAccount("claude", "source"); ac.LastQuotaClass != "expired" {
		t.Fatalf("shown as %q", ac.LastQuotaClass)
	}
	if pend, _ := a.State.GetPending("claude"); pend.ToID != "" {
		t.Fatalf("queued a switch with automatic switching off: %+v", pend)
	}
}

// A manual switch used to be refused with "save current claude account
// before switch": the emptied credentials could not be saved, and there was
// nothing in them to save.
func TestManualSwitchLeavesAnEndedLogin(t *testing.T) {
	a := loginEndedSetup(t)
	if err := a.Switch(adapter.Claude, "target", adapter.RestoreOpts{}, false); err != nil {
		t.Fatal(err)
	}
	if p, _ := a.State.GetPointer("claude"); p.StableID != "target" {
		t.Fatalf("live account is still %s", p.StableID)
	}
	if got := liveClaudeAccess(t, a); got != "target-access" {
		t.Fatalf("live credentials hold %q", got)
	}
}

// Credentials that are merely unreadable still stop a switch: the current
// account's latest tokens may be in them.
func TestSwitchStillRefusesUnreadableLiveCredentials(t *testing.T) {
	a := loginEndedSetup(t)
	if err := os.WriteFile(a.Adapters[adapter.Claude].LivePaths(a.UserHome)[0], []byte(`{"claudeAiOauth":{"accessToken":"half","refreshToken":""}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	err := a.Switch(adapter.Claude, "target", adapter.RestoreOpts{}, false)
	if err == nil || !strings.Contains(err.Error(), "save current claude account before switch") {
		t.Fatalf("switch over unreadable credentials: %v", err)
	}
}

// While the live login was ended every stored account's renewal was refused
// with "cannot read live credentials", so an account signed in again to get
// out of that state stayed marked expired.
func TestStoredAccountRenewsWhileLiveLoginEnded(t *testing.T) {
	a := loginEndedSetup(t)
	raw, _ := json.Marshal(map[string]any{"claudeAiOauth": claude.Creds{AccessToken: "target-access", RefreshToken: "target-refresh", ExpiresAt: a.now().Add(-time.Hour).UnixMilli()}})
	stale, err := claudeBlobFromRaw(raw, claude.OAuthAccount{AccountUUID: "target"}, a.now())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.saveBlob(stale); err != nil {
		t.Fatal(err)
	}
	a.HTTP.Client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/oauth/token" {
			t.Errorf("unexpected HTTP path %s", req.URL.Path)
		}
		return claudeRecoveryResponse(req, 200, `{"access_token":"renewed-access","refresh_token":"renewed-refresh","expires_in":3600}`), nil
	})}
	lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", "claude.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	b, err := a.loadBlob(adapter.Claude, "target")
	if err != nil {
		t.Fatal(err)
	}
	if _, access, err := a.keepAliveClaudeLocked(context.Background(), b, false, false); err != nil || access != "renewed-access" {
		t.Fatalf("renewal while the live login is ended: access=%q err=%v", access, err)
	}
	assertClaudeRecoveryTokens(t, a, "target", "renewed-access", "renewed-refresh")
	if !claude.LiveLoginEnded(a.UserHome) {
		t.Fatal("renewing a stored account wrote the live credentials")
	}
}
