package app

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"qswitch/internal/adapter"
	"qswitch/internal/adapter/claude"
	"qswitch/internal/livefile"
	"qswitch/internal/quota"
	"qswitch/internal/state"
)

// reasonLoginEnded marks a switch away from a live Claude account whose login
// ended, queued whatever quota that account has left.
const reasonLoginEnded = "login_ended"

// A sign-in has a time limit. On novix the live account reached its limit on
// 11-29 at 15:24 and Claude Code emptied the credentials at 18:50. The quota
// check could no longer read them and kept showing the account as usable, a
// switch was queued only for a used-up account, and a manual one was refused
// because the emptied credentials could not be saved first. Eight sessions
// sat at "Please run /login" until the file was moved away by hand five
// hours later. Now the live account's stored login is checked at once, and
// the sessions move to the next account as they do when quota runs out.

// considerLoginEnded queues a switch to the next usable account when the
// live Claude login has ended. With no such account it says so once; signing
// in to any account with `qswitch login claude` then starts the switch.
func (a *App) considerLoginEnded(ctx context.Context, tool adapter.Tool) {
	if tool != adapter.Claude || !claude.LiveLoginEnded(a.UserHome) {
		return
	}
	p, err := a.State.GetPointer(string(tool))
	if err != nil || p.StableID == "" || strings.HasPrefix(p.StableID, "desktop:") {
		return
	}
	a.expireEndedLogin(ctx, p.StableID)
	if a.CheckAction(tool, "auto_switch") != nil {
		return
	}
	cfg := a.cfgSnapshot()
	if !cfg.General.AutoSwitch || !cfg.ToolEnabled(string(tool)) {
		return
	}
	// A switch for used-up quota or an earlier one for this login leaves the
	// account as well. One for expiring quota waits for idle sessions and
	// keeps them on the dead login until then, so this one replaces it.
	if prev, err := a.State.GetPending(string(tool)); err != nil || (prev.ToID != "" && prev.Reason != reasonExpiring) {
		return
	}
	next := a.pickNext(tool, p.StableID)
	if next == "" {
		a.logSwitch(tool, p.StableID+" login ended, no account", "%s's login has ended and no other account can be used; sign in again with `qswitch login claude`", a.accountName(tool, p.StableID))
		return
	}
	// pickNext waited on requests; the user may have signed in meanwhile.
	if !claude.LiveLoginEnded(a.UserHome) {
		return
	}
	pend := state.Pending{Tool: string(tool), FromID: p.StableID, ToID: next, QueuedAt: a.now().Unix(), Reason: reasonLoginEnded}
	if err := a.State.SetPending(pend); err != nil {
		return
	}
	a.logSwitch(tool, pendingKey(pend)+" queued", "%s's login has ended; switching to %s%s", a.accountName(tool, p.StableID), a.accountName(tool, next), a.expiryNote(tool, next))
}

// expireEndedLogin settles whether the stored login of the account in the
// emptied live slot is dead too, by renewing it once. The stored tokens are
// the ones Claude Code found dead or older, so the renewal is refused and the
// account is marked expired: it is shown as such, and is not picked again
// until someone signs in to it. A stored access token that had not run out
// yet used to keep the account looking usable.
func (a *App) expireEndedLogin(ctx context.Context, id string) {
	ac, err := a.State.GetAccount(string(adapter.Claude), id)
	if err != nil || quota.Class(ac.LastQuotaClass) == quota.Expired || ac.RefreshBackoffUntil > a.now().Unix() {
		return
	}
	lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", "claude.lock"))
	if err != nil {
		return
	}
	defer lock.Close()
	b, err := a.loadBlob(adapter.Claude, id)
	if err != nil {
		return
	}
	refreshCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	_, _, _ = a.keepAliveClaudeLocked(refreshCtx, b, true, false)
}

// loginEndedStillDue reports why a queued switch away from an ended login no
// longer makes sense, or "" when it still does.
func (a *App) loginEndedStillDue(tool adapter.Tool, pend state.Pending) (string, error) {
	cfg := a.cfgSnapshot()
	if !cfg.General.AutoSwitch || !cfg.ToolEnabled(string(tool)) {
		return "automatic switching is off", nil
	}
	p, err := a.State.GetPointer(string(tool))
	if err != nil {
		return "", err
	}
	if p.StableID != pend.FromID {
		return "the live account changed", nil
	}
	if !claude.LiveLoginEnded(a.UserHome) {
		return "the live account is signed in again", nil
	}
	return "", nil
}

// replaceEndedLogin gives the client the login its owner just made for the
// account in use, whose own one has ended. Left there, the dead login would
// go on being used and asked about, and the next switch would save it over the
// new one. Nothing else that signs in touches the client: not another account,
// not a login that still works, and not a client that runs, which Restore
// refuses; the account then stays marked expired. The caller holds the tool lock.
func (a *App) replaceEndedLogin(blob adapter.Blob) {
	p, err := a.State.GetPointer(string(blob.Tool))
	if err != nil || p.StableID != blob.Identity.StableID {
		return
	}
	live, _, err := a.captureBlobs(blob.Tool)
	if err != nil || liveCLIIdentity(live) != blob.Identity.StableID {
		return // signed out, or in to another account, in the client itself
	}
	if err := a.Adapters[blob.Tool].Restore(a.UserHome, blob, adapter.RestoreOpts{}); err != nil {
		a.logSwitch(blob.Tool, blob.Identity.StableID+" keeps its ended login", "%s signed in again, but the client keeps the login that ended: %v", a.accountName(blob.Tool, blob.Identity.StableID), err)
		return
	}
	a.rememberFP(blob.Tool)
}
