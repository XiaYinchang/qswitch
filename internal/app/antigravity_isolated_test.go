//go:build linux || darwin

package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qswitch/internal/adapter"
	"qswitch/internal/adapter/antigravity"
	"qswitch/internal/quota"
	"qswitch/internal/state"
)

func TestAntigravityIsolatedAccountUsage(t *testing.T) {
	for _, mode := range []string{"parked", "no-client", "wrong-before", "wrong-after", "other-scope", "not-read", "unsafe-executable", "endpoint-denied", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			a, _ := antigravityPipelineFixture(t)
			ptr := state.Pointer{Tool: "antigravity", StableID: "another", Gen: 4}
			if mode == "no-client" {
				ptr.StableID = antigravityPipelineID
			}
			if err := a.State.SetPointer(ptr); err != nil {
				t.Fatal(err)
			}
			a.ListProcs = func() ([]adapter.Proc, error) { return nil, nil }
			if err := os.WriteFile(filepath.Join(a.DataDir, "antigravity-cloud-endpoint.json"), []byte(`{"source":"native_process","observed_at":1,"endpoint":"https://daily-cloudcode-pa.googleapis.com"}`), 0600); err != nil {
				t.Fatal(err)
			}
			blob, err := a.loadBlob(adapter.Antigravity, antigravityPipelineID)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := antigravity.CredentialsFromBlob(blob)
			c, _ := antigravity.ParseCredential(raw)
			c.Unified = true
			raw, _ = json.Marshal(c)
			blob, err = antigravity.NewBlob(raw, blob.Identity)
			if err != nil || a.saveBlob(blob) != nil {
				t.Fatal("synthetic login not saved")
			}
			bin := filepath.Join(a.UserHome, ".local", "bin", "agy")
			if err := os.MkdirAll(filepath.Dir(bin), 0700); err != nil {
				t.Fatal(err)
			}
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			t.Setenv("UNRELATED_TEST_ENV", "must-not-pass")
			const script = `#!/bin/sh
set -eu
[ -z "${UNRELATED_TEST_ENV:-}" ] && [ "$AGY_CLI_DISABLE_AUTO_UPDATE" = true ] || exit 3
[ "$PWD" = "$HOME" ] || [ "$(cd "$HOME" && pwd -P)" = "$(pwd -P)" ] || exit 4
[ "$CLOUD_CODE_URL" = https://daily-cloudcode-pa.googleapis.com ] || exit 5
case "$ANTIGRAVITY_CREDENTIAL_SCOPE" in qswitch-usage-*) ;; *) exit 6 ;; esac
if [ "$*" = "login --status" ]; then
  if [ "@MODE@" = other-scope ];then exit 0;fi
  echo "Error: not signed in; run login" >&2;exit 1
fi
[ "$*" = "usage --json" ] || exit 7
f=$HOME/.gemini/antigravity-cli/antigravity-oauth-token-unified
[ -L "$f" ] && [ -f "$HOME/.gemini/antigravity-unified-session" ] || exit 8
if [ "@MODE@" != not-read ];then
  body=$(cat "$f")
  case "$body" in *refresh_token*|*id_token_email*) exit 9 ;; *synthetic-pipeline-access-token*) ;; *) exit 10 ;; esac
fi
echo '{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"buckets":[{"id":"gemini-5h","window":"5h","remaining_fraction":1},{"id":"gemini-weekly","window":"weekly","remaining_fraction":0.25},{"id":"3p-5h","window":"5h","remaining_fraction":1},{"id":"3p-weekly","window":"weekly","remaining_fraction":1}]}]}}}'
`
			if err := os.WriteFile(bin, []byte(strings.ReplaceAll(script, "@MODE@", mode)), 0700); err != nil {
				t.Fatal(err)
			}
			if mode == "unsafe-executable" {
				if err := os.Chmod(bin, 0777); err != nil {
					t.Fatal(err)
				}
			}
			reads := 0
			a.HTTP.Client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("Authorization") != "Bearer "+antigravityPipelineAccess {
					t.Fatal("wrong login")
				}
				var body string
				status := 200
				switch req.URL.String() {
				case quota.AntigravityQuotaURL:
					body = `{"groups":[{"buckets":[{"bucketId":"synthetic-model","remainingFraction":0.25}]}]}`
					if mode == "endpoint-denied" {
						status = 429
					}
				case "https://www.googleapis.com/oauth2/v2/userinfo":
					reads++
					id := antigravityPipelineID
					if (mode == "wrong-before" && reads == 1) || (mode == "wrong-after" && reads == 2) {
						id = "other"
					}
					body = fmt.Sprintf(`{"id":%q,"verified_email":true,"email":"pipeline@example.test"}`, id)
				default:
					t.Fatal("unexpected host")
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if mode == "cancelled" {
				cancel()
			}
			got := a.ProbeAccount(ctx, adapter.Antigravity, antigravityPipelineID)
			if mode == "parked" || mode == "no-client" {
				if reads != 2 || got.Class != quota.OK || got.Source != quota.AntigravityNativeSource || len(got.Buckets) != 4 || got.Buckets[1].UsedPct != 75 {
					t.Fatalf("isolated observation %+v reads=%d", got, reads)
				}
				acc, _ := a.State.GetAccount("antigravity", antigravityPipelineID)
				if _, ok, err := a.cachedAutomaticQuota(adapter.Antigravity, acc); !ok || err != nil {
					t.Fatal("verified windows were not usable", err)
				}
			} else if got.Class != quota.Unknown || len(got.Buckets) > 0 {
				t.Fatal("accepted unverified quota")
			}
			if (mode == "endpoint-denied" || mode == "unsafe-executable" || mode == "cancelled") && reads != 0 {
				t.Fatal("unauthorized fallback")
			}
			if mode == "wrong-after" && reads != 2 {
				t.Fatal("missing second check")
			}
			if after, err := a.State.GetPointer("antigravity"); err != nil || after != ptr {
				t.Fatal("live pointer changed")
			}
			if files, err := os.ReadDir(tmp); err != nil || len(files) != 0 {
				t.Fatal("isolated state not cleaned")
			}
		})
	}
}
