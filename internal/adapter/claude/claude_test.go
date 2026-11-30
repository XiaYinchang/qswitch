package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"qswitch/internal/adapter"
	"qswitch/internal/quota"
)

func writeCreds(t *testing.T, home string, oauth map[string]any) string {
	t.Helper()
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"claudeAiOauth": oauth})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, ".credentials.json")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func validOAuth() map[string]any {
	return map[string]any{
		"accessToken":  "sk-ant-oat-access",
		"refreshToken": "sk-ant-ort-refresh",
		"expiresAt":    time.Now().Add(time.Hour).UnixMilli(),
		"scopes":       []string{"user:inference"},
	}
}

func TestParseCreds(t *testing.T) {
	raw, _ := json.Marshal(map[string]any{"claudeAiOauth": validOAuth()})
	c, err := ParseCreds(raw)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != "sk-ant-oat-access" || c.RefreshToken != "sk-ant-ort-refresh" {
		t.Fatalf("unexpected creds %+v", c)
	}
	if c.NeedsRefresh(time.Now()) {
		t.Fatal("fresh token should not need refresh")
	}
	expired := validOAuth()
	expired["expiresAt"] = time.Now().Add(-time.Minute).UnixMilli()
	raw, _ = json.Marshal(map[string]any{"claudeAiOauth": expired})
	c, err = ParseCreds(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !c.NeedsRefresh(time.Now()) {
		t.Fatal("expired token should need refresh")
	}
	for _, bad := range [][]byte{
		[]byte(`{}`),
		[]byte(`{"claudeAiOauth":{}}`),
		[]byte(`{"claudeAiOauth":{"accessToken":"a"}}`),
		[]byte(`not json`),
	} {
		if _, err := ParseCreds(bad); err == nil || errors.Is(err, ErrLoginEnded) {
			t.Fatalf("expected an invalid-credentials error for %s, got %v", bad, err)
		}
	}
}

// Claude Code empties both tokens when a login can no longer be renewed, and
// adds loginEnded when the login reached its time limit.
func TestParseCredsTellsAnEndedLoginFromInvalidCredentials(t *testing.T) {
	for _, ended := range []string{
		`{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0,"refreshTokenExpiresAt":1795994643705,"scopes":["user:inference"],"loginEnded":"time_limit"}}`,
		`{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0,"scopes":["user:inference"]}}`,
	} {
		if _, err := ParseCreds([]byte(ended)); !errors.Is(err, ErrLoginEnded) {
			t.Fatalf("ended login %s parsed as %v", ended, err)
		}
	}
	home := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	if LiveLoginEnded(home) {
		t.Fatal("a missing credentials file is not an ended login")
	}
	path := credentialsPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"claudeAiOauth":{"accessToken":"","refreshToken":"","expiresAt":0}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if !LiveLoginEnded(home) {
		t.Fatal("emptied live credentials not reported as an ended login")
	}
}

func TestCaptureRestoreRoundtrip(t *testing.T) {
	home := t.TempDir()
	writeCreds(t, home, validOAuth())
	meta := `{"userID":"u","oauthAccount":{"accountUuid":"uuid-1","emailAddress":"a@example.com"}}`
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	a := Adapter{DataDir: t.TempDir(), List: func() ([]adapter.Proc, error) { return nil, nil }}
	blobs, warn, err := a.Capture(home)
	if err != nil || len(blobs) != 1 {
		t.Fatalf("capture: %v %v", blobs, err)
	}
	if len(warn) != 0 {
		t.Fatalf("warnings: %v", warn)
	}
	id, err := a.IdentityOf(blobs[0])
	if err != nil {
		t.Fatal(err)
	}
	if id.StableID != "uuid-1" || id.Email != "a@example.com" {
		t.Fatalf("identity not seeded from ~/.claude.json: %+v", id)
	}

	// Switch away, then restore the snapshot.
	other := validOAuth()
	other["accessToken"] = "sk-ant-oat-other"
	writeCreds(t, home, other)
	if err := a.Restore(home, blobs[0], adapter.RestoreOpts{}); err != nil {
		t.Fatal(err)
	}
	c, err := ReadLiveCreds(home)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != "sk-ant-oat-access" {
		t.Fatalf("restore wrote %q", c.AccessToken)
	}
}

func TestRestoreIgnoresUnmanagedCLI(t *testing.T) {
	home := t.TempDir()
	writeCreds(t, home, validOAuth())
	a := Adapter{DataDir: t.TempDir(), List: func() ([]adapter.Proc, error) {
		return []adapter.Proc{{PID: 42, Command: "/home/u/.local/bin/claude chat"}}, nil
	}}
	blobs, _, err := a.Capture(home)
	if err != nil {
		t.Fatal(err)
	}
	other := validOAuth()
	other["accessToken"] = "sk-ant-oat-other"
	writeCreds(t, home, other)
	if err := a.Restore(home, blobs[0], adapter.RestoreOpts{}); err != nil {
		t.Fatal(err)
	}
	c, _ := ReadLiveCreds(home)
	if c.AccessToken != "sk-ant-oat-access" {
		t.Fatal("restore did not write credentials with an unmanaged CLI running")
	}
}

func TestIsClaudeCLI(t *testing.T) {
	yes := []string{
		"claude",
		"/home/u/.local/bin/claude --resume",
		"node /home/u/.npm-global/lib/node_modules/@anthropic-ai/claude-code/cli.js",
		"bun --smol /opt/claude",
	}
	no := []string{
		"",
		"vim",
		"/usr/bin/claude-manage",
		"node server.js",
		"grep claude",
	}
	for _, c := range yes {
		if !isClaudeCLI(c) {
			t.Errorf("want claude cli: %q", c)
		}
	}
	for _, c := range no {
		if isClaudeCLI(c) {
			t.Errorf("not a claude cli: %q", c)
		}
	}
}

func TestApplyRefresh(t *testing.T) {
	home := t.TempDir()
	writeCreds(t, home, validOAuth())
	a := Adapter{DataDir: t.TempDir(), List: func() ([]adapter.Proc, error) { return nil, nil }}
	blobs, _, err := a.Capture(home)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	updated, err := ApplyRefresh(blobs[0], quota.ClaudeTokens{
		AccessToken: "new-access", RefreshToken: "new-refresh", ExpiresIn: 3600,
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	c, err := CredsFromBlob(updated)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != "new-access" || c.RefreshToken != "new-refresh" {
		t.Fatalf("refresh not applied: %+v", c)
	}
	if want := (now.Unix() + 3600) * 1000; c.ExpiresAt != want {
		t.Fatalf("expiresAt=%d want %d", c.ExpiresAt, want)
	}
	// Scopes survive rotation.
	if len(c.Scopes) != 1 || c.Scopes[0] != "user:inference" {
		t.Fatalf("scopes lost: %+v", c.Scopes)
	}
	if _, err := ApplyRefresh(blobs[0], quota.ClaudeTokens{AccessToken: "", RefreshToken: "r", ExpiresIn: 1}, now); err == nil {
		t.Fatal("empty access token must be rejected")
	}
}

func TestMergeOAuthAccountPreservesOtherKeys(t *testing.T) {
	meta := []byte(`{"userID":"u","oauthAccount":{"accountUuid":"old"},"numStartups":7}`)
	out, err := mergeOAuthAccount(meta, `{"accountUuid":"new","emailAddress":"b@example.com"}`)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if string(doc["numStartups"]) != "7" {
		t.Fatalf("unrelated key lost: %s", out)
	}
	var acct OAuthAccount
	if err := json.Unmarshal(doc["oauthAccount"], &acct); err != nil {
		t.Fatal(err)
	}
	if acct.AccountUUID != "new" || acct.Email != "b@example.com" {
		t.Fatalf("oauthAccount not replaced: %+v", acct)
	}
}

func TestVerifiedIdentityRestoresMatchingMetadata(t *testing.T) {
	for _, sourceMeta := range []string{"missing", "wrong-account", "saved-before-fix"} {
		for _, destinationMeta := range []string{"missing", "existing", "null"} {
			t.Run(sourceMeta+"/"+destinationMeta, func(t *testing.T) {
				t.Setenv("CLAUDE_CONFIG_DIR", "")
				home := t.TempDir()
				writeCreds(t, home, validOAuth())
				metaPath := filepath.Join(home, ".claude.json")
				if sourceMeta == "wrong-account" {
					if err := os.WriteFile(metaPath, []byte(`{"oauthAccount":{"accountUuid":"wrong","emailAddress":"wrong@example.test"}}`), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				a := Adapter{DataDir: t.TempDir(), List: func() ([]adapter.Proc, error) { return nil, nil }}
				blobs, _, err := a.Capture(home)
				if err != nil {
					t.Fatal(err)
				}
				verified := adapter.Identity{Tool: adapter.Claude, StableID: "verified", Email: "verified@example.test"}
				blob, err := WriteIdentity(blobs[0], verified)
				if err != nil {
					t.Fatal(err)
				}
				if sourceMeta == "saved-before-fix" {
					p, err := readPayload(blob)
					if err != nil {
						t.Fatal(err)
					}
					p.OAuthAccount = `{"accountUuid":"obsolete","emailAddress":"obsolete@example.test"}`
					blob.Payload, err = json.Marshal(p)
					if err != nil {
						t.Fatal(err)
					}
				}
				dest := t.TempDir()
				destMeta := filepath.Join(dest, ".claude.json")
				if destinationMeta != "missing" {
					data := `{"numStartups":7,"oauthAccount":{"accountUuid":"other"}}`
					if destinationMeta == "null" {
						data = "null"
					}
					if err := os.WriteFile(destMeta, []byte(data), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if err := a.Restore(dest, blob, adapter.RestoreOpts{}); err != nil {
					t.Fatal(err)
				}
				acct, err := readLiveAccount(dest)
				if err != nil || acct.AccountUUID != verified.StableID || acct.Email != verified.Email {
					t.Fatalf("restored metadata does not match verified credentials: %+v, %v", acct, err)
				}
				if destinationMeta == "existing" {
					raw, _ := os.ReadFile(destMeta)
					var doc map[string]json.RawMessage
					if err := json.Unmarshal(raw, &doc); err != nil || string(doc["numStartups"]) != "7" {
						t.Fatal("restore lost unrelated settings")
					}
				}
			})
		}
	}
}

func TestRestoreCredentialFailureRollsBackMetadata(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint(existing), func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			source := t.TempDir()
			writeCreds(t, source, validOAuth())
			a := Adapter{DataDir: t.TempDir(), List: func() ([]adapter.Proc, error) { return nil, nil }}
			blobs, _, err := a.Capture(source)
			if err != nil {
				t.Fatal(err)
			}
			blob, err := WriteIdentity(blobs[0], adapter.Identity{Tool: adapter.Claude, StableID: "verified", Email: "verified@example.test"})
			if err != nil {
				t.Fatal(err)
			}
			dest := t.TempDir()
			metaPath := filepath.Join(dest, ".claude.json")
			original := `{"oauthAccount":{"accountUuid":"original"}}`
			if existing {
				if err := os.WriteFile(metaPath, []byte(original), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// A directory at the credential destination forces atomic rename failure.
			if err := os.MkdirAll(credentialsPath(dest), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := a.Restore(dest, blob, adapter.RestoreOpts{}); err == nil {
				t.Fatal("expected credential write failure")
			}
			raw, err := os.ReadFile(metaPath)
			if existing && (err != nil || string(raw) != original) {
				t.Fatal("original metadata not restored")
			}
			if !existing && !os.IsNotExist(err) {
				t.Fatal("new metadata not removed after failure")
			}
		})
	}
}
