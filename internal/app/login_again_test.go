package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qswitch/internal/adapter"
	"qswitch/internal/adapter/codex"
	"qswitch/internal/adapter/grok"
	"qswitch/internal/quota"
)

// The account in use has to sign in again. Its new login went to the vault
// only: the client kept the dead one, the account stayed marked expired, and
// the next switch saved the dead login over the new one.
func TestSigningInAgainRevivesTheAccountInUse(t *testing.T) {
	grokAuth := func(id, key string) []byte {
		return []byte(`{"https://auth.x.ai::abc":{"principal_id":"` + id + `","email":"` + id + `@example.test","key":"` + key + `","refresh_token":"rt-` + key + `"}}`)
	}
	codexAuth := func(id, key string) []byte {
		b, _ := json.Marshal(map[string]any{"auth_mode": "chatgpt", "tokens": map[string]any{
			"account_id": id, "access_token": key, "id_token": jwtWS(id+"@example.test", "user-"+id, id, "plus"), "refresh_token": "rt-" + key}})
		return b
	}
	for _, tool := range []struct {
		name   adapter.Tool
		file   string
		auth   func(id, key string) []byte
		enroll func(*App, []byte) error
		stored func(adapter.Blob) string
		cli    string
	}{
		{adapter.Grok, ".grok/auth.json", grokAuth, func(a *App, b []byte) error {
			_, err := a.enrollGrokAuthJSON(context.Background(), b)
			return err
		}, func(b adapter.Blob) string { v, _ := grok.ReadAuth(b); return v.Key }, "/usr/local/bin/grok"},
		{adapter.Codex, ".codex/auth.json", codexAuth, func(a *App, b []byte) error {
			_, err := a.enrollCodexAuthJSON(context.Background(), b)
			return err
		}, func(b adapter.Blob) string { v, _ := codex.ReadAuth(b); return v.Access }, "/usr/local/bin/codex"},
	} {
		for _, tc := range []struct {
			name          string
			class         quota.Class // of the account in use before
			signIn, live  string
			running       bool
			client, after string // the login the client has, the class of the account in use
		}{
			{"ended", quota.Expired, "one", "one", false, "new", "ok"},
			{"still works", quota.OK, "one", "one", false, "old", "ok"},
			{"another account", quota.Expired, "two", "one", false, "old", "expired"},
			{"the client signed in elsewhere", quota.Expired, "one", "other", false, "old", ""},
			{"the client runs", quota.Expired, "one", "one", true, "old", "expired"},
		} {
			t.Run(string(tool.name)+" "+tc.name, func(t *testing.T) {
				a, _ := setup(t)
				live := filepath.Join(a.UserHome, tool.file)
				if err := os.MkdirAll(filepath.Dir(live), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(live, tool.auth("one", "old"), 0o600); err != nil {
					t.Fatal(err)
				}
				if _, _, err := a.Capture(tool.name); err != nil {
					t.Fatal(err)
				}
				if err := a.State.UpdateQuota(string(tool.name), "one", string(tc.class), 20, 0, 1, 1, 0); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(live, tool.auth(tc.live, "old"), 0o600); err != nil {
					t.Fatal(err)
				}
				before, _ := os.ReadFile(live)
				// The provider refuses the old login of an account that expired.
				a.HTTP.Client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					status, body := 200, `{"rate_limit":{"primary_window":{"used_percent":20},"secondary_window":{"used_percent":0}},"config":{"creditUsagePercent":20}}`
					if strings.Contains(req.URL.Path, "token") || tc.class == quota.Expired && strings.HasSuffix(req.Header.Get("Authorization"), " old") {
						status, body = 401, `{"error":"invalid_grant"}`
					}
					return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
				})}
				if tc.running {
					procs := func() ([]adapter.Proc, error) {
						return []adapter.Proc{{PID: 4242, Command: tool.cli}}, nil
					}
					a.Adapters[adapter.Grok], a.Adapters[adapter.Codex] = grok.Adapter{List: procs}, codex.Adapter{List: procs}
				}
				if err := tool.enroll(a, tool.auth(tc.signIn, "new")); err != nil {
					t.Fatal(err)
				}
				written, _ := os.ReadFile(live)
				if replaced := !bytes.Equal(before, written); replaced != (tc.client == "new") || replaced && !bytes.Contains(written, []byte(`"new"`)) {
					t.Fatalf("client has %s, want the %s login", written, tc.client)
				}
				if p, _ := a.State.GetPointer(string(tool.name)); p.StableID != "one" {
					t.Fatalf("pointer moved to %q", p.StableID)
				}
				if ac, _ := a.State.GetAccount(string(tool.name), "one"); tc.after != "" && ac.LastQuotaClass != tc.after {
					t.Fatalf("account in use is %q, want %q", ac.LastQuotaClass, tc.after)
				}
				if tc.client != "new" {
					return
				}
				// Leaving and coming back keeps the new login.
				if err := tool.enroll(a, tool.auth("two", "second")); err != nil {
					t.Fatal(err)
				}
				if err := a.Switch(tool.name, "two", adapter.RestoreOpts{}, false); err != nil {
					t.Fatal(err)
				}
				if b, err := a.loadBlob(tool.name, "one"); err != nil || tool.stored(b) != "new" {
					t.Fatalf("stored login %q %v", tool.stored(b), err)
				}
			})
		}
	}
}
