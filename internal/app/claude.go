package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"qswitch/internal/adapter"
	"qswitch/internal/adapter/claude"
	"qswitch/internal/livefile"
	"qswitch/internal/quota"
	"qswitch/internal/secutil"
)

// Claude OAuth tokens carry no durable account identifier. Enroll only after
// /api/oauth/profile confirms the identity, and reject credentials rotated
// during that request.
func (a *App) enrichClaudeCapture(blobs []adapter.Blob, warnings []adapter.Warning) ([]adapter.Blob, []adapter.Warning, error) {
	if a.HTTP.Client == nil && secutil.InTest() {
		return nil, warnings, errors.New("claude: profile HTTP client is required in tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	for i, b := range blobs {
		c, err := claude.CredsFromBlob(b)
		if err != nil {
			return nil, warnings, err
		}
		raw, status, err := a.HTTP.ClaudeProfile(ctx, c.AccessToken)
		if err == nil && status == 401 {
			// Only a definitive authentication rejection justifies spending a
			// one-time refresh token. Transient profile failures never renew.
			b, err = a.renewClaudeCapture(ctx, b, c)
			if err != nil {
				return nil, warnings, err
			}
			c, err = claude.CredsFromBlob(b)
			if err != nil {
				return nil, warnings, err
			}
			raw, status, err = a.HTTP.ClaudeProfile(ctx, c.AccessToken)
		}
		if err != nil || status != 200 {
			return nil, warnings, errors.New("claude: unable to verify account identity; retry capture when the service is available")
		}
		uuid, _, _, _ := quota.ClaudeIdentity(raw)
		if uuid == "" {
			return nil, warnings, errors.New("claude: profile missing account uuid")
		}
		ident := claude.EnrichIdentity(adapter.Identity{Tool: adapter.Claude}, raw)
		live, err := claude.ReadLiveCreds(a.UserHome)
		if err != nil || !sameClaudeTokens(c, live) {
			return nil, warnings, errors.New("claude: credentials changed while checking account; retry capture")
		}
		blobs[i], err = claude.WriteIdentity(b, ident)
		if err != nil {
			return nil, warnings, err
		}
	}
	return blobs, warnings, nil
}

func sameClaudeTokens(a, b claude.Creds) bool {
	return a.AccessToken == b.AccessToken && a.RefreshToken == b.RefreshToken
}

func (a *App) keepAliveClaudeAccounts(ctx context.Context) {
	accounts, err := a.State.ListAccounts(string(adapter.Claude))
	if err != nil {
		return
	}
	for _, account := range accounts {
		if account.RefreshBackoffUntil > a.now().Unix() {
			continue
		}
		lock, err := livefile.Acquire(filepath.Join(a.DataDir, "locks", "claude.lock"))
		if err != nil {
			return
		}
		// Reload inside the tool lock; each refresh token may be used only once.
		b, err := a.loadBlob(adapter.Claude, account.StableID)
		if err == nil {
			err = a.recoverClaudeLocked(&b)
		}
		if err == nil {
			c, readErr := claude.CredsFromBlob(b)
			current, _ := a.State.GetAccount("claude", account.StableID)
			if readErr == nil && c.RefreshToken != "" && (c.NeedsRefresh(a.now()) || current.LastQuotaClass == string(quota.Expired)) {
				_, _, _ = a.keepAliveClaudeLocked(ctx, b, current.LastQuotaClass == string(quota.Expired), false)
				lock.Close()
				return
			}
		}
		lock.Close()
	}
}

// claudeLiveAbsent reports a live slot that holds no account's tokens: the
// file is missing, or Claude Code emptied it when the login ended. Neither
// leaves a native process able to spend a stored refresh token, so stored
// accounts renew as usual. Until 11-29 an emptied file counted as unreadable:
// every renewal was refused, and an account signed in again to get out of
// that state stayed marked expired.
func claudeLiveAbsent(err error) bool {
	return os.IsNotExist(err) || errors.Is(err, claude.ErrLoginEnded)
}

// Caller holds the Claude tool lock. A running CLI owns live renewal; with no
// CLI running, qswitch renews a verified live account itself. Claude Code has
// no official refresh lockfile, so every write is gated on a manual-blocker
// check and a re-read of the live file.
func (a *App) keepAliveClaudeLocked(ctx context.Context, b adapter.Blob, force, bypassBackoff bool) (adapter.Blob, string, error) {
	previous, err := claude.CredsFromBlob(b)
	if err != nil {
		return b, "", err
	}
	if err := a.recoverClaudeLocked(&b); err != nil {
		return b, "", err
	}
	c, err := claude.CredsFromBlob(b)
	if err != nil {
		return b, "", err
	}
	if !sameClaudeTokens(previous, c) {
		force = false // Recovery already replaced the rejected token pair.
	}
	live, liveErr := claude.ReadLiveCreds(a.UserHome)
	if liveErr == nil && sameClaudeTokens(c, live) {
		return a.keepAliveLiveClaudeLocked(ctx, b, live, force, bypassBackoff)
	}
	// Reading quota with a fresh stored token cannot rotate live credentials.
	if !force && !c.NeedsRefresh(a.now()) {
		return b, c.AccessToken, nil
	}
	if liveErr == nil {
		// Different opaque tokens do not prove different accounts: the native
		// CLI may already have rotated this account's one-time refresh token.
		if a.HTTP.Client == nil && secutil.InTest() {
			return b, "", errors.New("claude: profile HTTP client is required in tests")
		}
		raw, status, err := a.HTTP.ClaudeProfile(ctx, live.AccessToken)
		if err != nil || status != 200 {
			return b, "", a.recordRefreshResult(adapter.Claude, b.Identity.StableID, false, errors.New("claude: cannot establish live account identity"))
		}
		liveID, _, _, _ := quota.ClaudeIdentity(raw)
		if liveID == "" {
			return b, "", a.recordRefreshResult(adapter.Claude, b.Identity.StableID, false, errors.New("claude: live profile missing account uuid"))
		}
		if liveID == b.Identity.StableID {
			raw, readErr := os.ReadFile(a.Adapters[adapter.Claude].LivePaths(a.UserHome)[0])
			current, parseErr := claude.ParseCreds(raw)
			if readErr != nil || parseErr != nil || !sameClaudeTokens(live, current) {
				return b, "", errors.New("claude: live credentials changed during identity verification")
			}
			var env map[string]json.RawMessage
			if err := json.Unmarshal(b.Payload, &env); err != nil {
				return b, "", err
			}
			env["credentials_json"], _ = json.Marshal(string(raw))
			b.Payload, err = json.Marshal(env)
			if err != nil {
				return b, "", err
			}
			if err := a.saveBlob(b); err != nil {
				return b, "", err
			}
			force = false // The rejected stored token has already been replaced.
			return a.keepAliveLiveClaudeLocked(ctx, b, live, force, bypassBackoff)
		}
	} else if !claudeLiveAbsent(liveErr) {
		return b, "", a.recordRefreshResult(adapter.Claude, b.Identity.StableID, false, errors.New("claude: cannot read live credentials"))
	}
	if c.RefreshToken == "" {
		return b, c.AccessToken, nil
	}
	if !bypassBackoff {
		ac, err := a.State.GetAccount("claude", b.Identity.StableID)
		if err != nil {
			return b, "", err
		}
		if ac.RefreshBackoffUntil > a.now().Unix() {
			return b, "", errors.New("claude: refresh is in backoff")
		}
	}
	if a.HTTP.Client == nil && secutil.InTest() {
		return b, "", errors.New("claude: refresh HTTP client is required in tests")
	}
	// A login or rotation during the checks may have moved this parked account
	// into the live slot. Re-read immediately before spending its refresh token.
	currentLive, currentErr := claude.ReadLiveCreds(a.UserHome)
	if (liveErr == nil && (currentErr != nil || !sameClaudeTokens(live, currentLive))) ||
		(claudeLiveAbsent(liveErr) && !claudeLiveAbsent(currentErr)) {
		return b, "", a.recordRefreshResult(adapter.Claude, b.Identity.StableID, false, errors.New("claude: live credentials changed before refresh"))
	}
	recovery, err := a.beginClaudeRecovery(b, "")
	if err != nil {
		return b, "", err
	}
	tok, err := a.HTTP.ClaudeRefresh(ctx, c.RefreshToken)
	if err != nil {
		return b, "", a.recordRefreshResult(adapter.Claude, b.Identity.StableID, tok.Permanent, err)
	}
	updated, err := claude.ApplyRefresh(b, tok, a.now())
	if err != nil {
		return b, "", a.recordRefreshResult(adapter.Claude, b.Identity.StableID, false, err)
	}
	recovery.Updated = &updated
	if err := a.putClaudeRecovery(recovery); err != nil {
		return updated, "", err
	}
	if err := a.recoverClaudeLocked(&updated); err != nil {
		return updated, "", a.recordRefreshResult(adapter.Claude, b.Identity.StableID, false, err)
	}
	if err := a.recordRefreshResult(adapter.Claude, b.Identity.StableID, false, nil); err != nil {
		return updated, "", err
	}
	return updated, tok.AccessToken, nil
}

// Caller holds the Claude tool lock and has matched the blob's credentials to
// the live file. Refreshes the live account and writes the rotated tokens to
// both the live file and the vault.
func (a *App) keepAliveLiveClaudeLocked(ctx context.Context, b adapter.Blob, live claude.Creds, force, bypassBackoff bool) (adapter.Blob, string, error) {
	if !force && !live.NeedsRefresh(a.now()) {
		return b, live.AccessToken, nil
	}
	h, err := a.Adapters[adapter.Claude].ManualBlockers(a.UserHome)
	if err != nil {
		return b, "", err
	}
	if h.ManualBusy() {
		// A running CLI refreshes itself.
		return b, live.AccessToken, nil
	}
	if !bypassBackoff {
		ac, err := a.State.GetAccount("claude", b.Identity.StableID)
		if err != nil {
			return b, "", err
		}
		if ac.RefreshBackoffUntil > a.now().Unix() {
			return b, "", errors.New("claude: refresh is in backoff")
		}
	}
	path := a.Adapters[adapter.Claude].LivePaths(a.UserHome)[0]
	raw, err := os.ReadFile(path)
	if err != nil {
		return b, "", err
	}
	current, err := claude.ParseCreds(raw)
	if err != nil {
		return b, "", err
	}
	if !sameClaudeTokens(live, current) {
		return b, "", errors.New("claude: live credentials changed before refresh")
	}
	if !force && !current.NeedsRefresh(a.now()) {
		return b, current.AccessToken, nil
	}
	h, err = a.Adapters[adapter.Claude].ManualBlockers(a.UserHome)
	if err != nil {
		return b, "", err
	}
	if h.ManualBusy() {
		return b, current.AccessToken, nil
	}
	if a.HTTP.Client == nil && secutil.InTest() {
		return b, "", errors.New("claude: refresh HTTP client is required in tests")
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(b.Payload, &env); err != nil {
		return b, "", err
	}
	env["credentials_json"], err = json.Marshal(string(raw))
	if err != nil {
		return b, "", err
	}
	b.Payload, err = json.Marshal(env)
	if err != nil {
		return b, "", err
	}
	beforeExchange, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(raw, beforeExchange) {
		return b, "", errors.New("claude: live credentials changed before exchange")
	}
	recovery, err := a.beginClaudeRecovery(b, path)
	if err != nil {
		return b, "", err
	}
	refreshCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tok, err := a.HTTP.ClaudeRefresh(refreshCtx, current.RefreshToken)
	if err != nil {
		return b, "", a.claudeRefreshResult(b, tok.Permanent, err)
	}
	updated, err := claude.ApplyRefresh(b, tok, a.now())
	if err != nil {
		return b, "", a.claudeRefreshResult(b, false, err)
	}
	// The renewed credentials become durable before profile verification or
	// either account/live write. A failed writeback cannot resurrect the old
	// refresh token during the next capture, save, or refresh.
	recovery.Updated = &updated
	if err := a.putClaudeRecovery(recovery); err != nil {
		return updated, "", err
	}
	if err := a.recoverClaudeLocked(&updated); err != nil {
		return updated, "", a.claudeRefreshResult(b, false, err)
	}
	if err := a.claudeRefreshResult(b, false, nil); err != nil {
		return updated, "", err
	}
	return updated, tok.AccessToken, nil
}

func (a *App) claudeRefreshResult(b adapter.Blob, permanent bool, err error) error {
	if b.Identity.StableID == "" {
		return err // Unverified captures are never written to the account table.
	}
	return a.recordRefreshResult(adapter.Claude, b.Identity.StableID, permanent, err)
}

// clearRenewedClaudeExpiry withdraws an expired verdict on the live account
// once a capture carries a token that has not expired. A running Claude Code
// renews the live account itself, so a quota request made with the token it
// left behind while every session sat idle is rejected. That marks the
// account expired and backs it off for hours, which also stops limit-hit
// checks and switching after the sessions renew the token and go back to
// work. The caller holds the Claude tool lock.
func (a *App) clearRenewedClaudeExpiry(blobs []adapter.Blob, id string) {
	ac, err := a.State.GetAccount(string(adapter.Claude), id)
	if err != nil || quota.Class(ac.LastQuotaClass) != quota.Expired {
		return
	}
	for _, b := range blobs {
		if b.Identity.StableID != id {
			continue
		}
		if c, err := claude.CredsFromBlob(b); err == nil && c.AccessToken != "" && !c.NeedsRefresh(a.now()) {
			_ = a.recordRefreshResult(adapter.Claude, id, false, nil)
		}
		return
	}
}
