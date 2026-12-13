package antigravity

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"qswitch/internal/livefile"
)

type dualKeyring struct {
	*memoryCredentialBackend
	unified credentialBackend
}

func (k dualKeyring) unifiedKeyring() credentialBackend { return k.unified }

func TestUnifiedPersonalLoginRetainsItsOAuthApplication(t *testing.T) {
	legacy, err := parseConsumerCredential(syntheticCredential("legacy"))
	if err != nil {
		t.Fatal(err)
	}
	legacyID, _ := nativeOAuthApplication(legacy)
	legacy.Unified = true
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	active := &memoryCredentialBackend{}
	keys := dualKeyring{&memoryCredentialBackend{}, active}
	home := t.TempDir()
	putSyntheticCredential(t, filepath.Join(home, ".gemini", unifiedMarker), nil)
	if err := writeCredential(home, raw, keys, livefile.AtomicWrite); err != nil {
		t.Fatal(err)
	}
	got, err := parseConsumerCredential(active.raw)
	if err != nil || !got.Unified {
		t.Fatal("lost the unified personal login flag")
	}
	id, hash := nativeOAuthApplication(got)
	if legacyID != consumerClientID || id != gcpClientID || hash != gcpSecretHash || legacyID == id {
		t.Fatal("wrong OAuth application selected for renewal")
	}
	got.AuthMethod = "gcp"
	raw, _ = json.Marshal(got)
	if _, err := parseConsumerCredential(raw); err == nil {
		t.Fatal("unified flag changed account eligibility")
	}
}

func TestUnifiedSessionSelectsCurrentLoginAndRestoresOnlyItsSlot(t *testing.T) {
	for _, migrated := range []bool{false, true} {
		t.Run(map[bool]string{false: "item-only", true: "with-marker"}[migrated], func(t *testing.T) {
			home := t.TempDir()
			file := CredentialPaths(home)[0]
			putSyntheticCredential(t, file, syntheticCredential("fallback"))
			if migrated {
				putSyntheticCredential(t, filepath.Join(home, ".gemini", unifiedMarker), nil)
			}
			legacy := &memoryCredentialBackend{raw: syntheticCredential("legacy")}
			active := &memoryCredentialBackend{raw: syntheticCredential("current")}
			keys := dualKeyring{legacy, active}
			got, err := readCredentials(home, keys)
			if err != nil || len(got) != 1 || got[0].Credential.IDTokenEmail != "current@example.invalid" || got[0].Source != "keyring:gemini/antigravity-unified" {
				t.Fatalf("wrong active session: count=%d err=%v", len(got), err)
			}
			var undo func() error
			if err := writeCredentialTransaction(home, syntheticCredential("saved"), keys, livefile.AtomicWrite, &undo, nil); err != nil {
				t.Fatal(err)
			}
			got, err = readCredentials(home, keys)
			if err != nil || len(got) != 1 || got[0].Credential.IDTokenEmail != "saved@example.invalid" || bytes.Contains(active.raw, []byte(`"unified":true`)) {
				t.Fatal("restoring a saved login changed its identity or authorization mode")
			}
			if err := undo(); err != nil || !bytes.Equal(active.raw, syntheticCredential("current")) {
				t.Fatal("failed to restore unified login")
			}
			if raw, err := os.ReadFile(file); err != nil || !bytes.Equal(raw, syntheticCredential("fallback")) || legacy.writes != 0 {
				t.Fatal("unified operation touched retired credentials")
			}
		})
	}
}

func TestUnifiedLoginDoesNotResurrectStaleAccounts(t *testing.T) {
	home := t.TempDir()
	legacy := &memoryCredentialBackend{raw: syntheticCredential("legacy")}
	active := &memoryCredentialBackend{}
	keys := dualKeyring{legacy, active}
	got, err := readCredentials(home, keys)
	if err != nil || len(got) != 1 || got[0].Credential.IDTokenEmail != "legacy@example.invalid" {
		t.Fatal("legacy-only macOS session unavailable")
	}
	active.readErr = os.ErrPermission
	if _, err := readCredentials(home, keys); !errors.Is(err, os.ErrPermission) {
		t.Fatal("locked unified item allowed fallback")
	}
	active.readErr = nil
	putSyntheticCredential(t, filepath.Join(home, ".gemini", unifiedMarker), nil)
	putSyntheticCredential(t, CredentialPaths(home)[0], syntheticCredential("file"))
	if _, err := readCredentials(home, keys); !errors.Is(err, ErrCredentialNotFound) {
		t.Fatal("signed-out session resurrected a retired login")
	}
	active.raw = syntheticCredentialMethod("unsupported", "gcp")
	if err := writeCredential(home, syntheticCredential("saved"), keys, livefile.AtomicWrite); err == nil || legacy.writes+active.writes != 0 {
		t.Fatal("replaced an unsupported session")
	}
}

func TestNativeSessionMigrationDuringSwitch(t *testing.T) {
	home := t.TempDir()
	legacy := &memoryCredentialBackend{raw: syntheticCredential("legacy")}
	active := &memoryCredentialBackend{}
	reads := 0
	keys := dualKeyring{legacy, &interceptedCredentialBackend{credentialBackend: active, readHook: func() {
		reads++
		if reads == 2 {
			active.raw = syntheticCredential("external")
		}
	}}}
	if err := writeCredential(home, syntheticCredential("target"), keys, livefile.AtomicWrite); err == nil || legacy.writes+active.writes != 0 {
		t.Fatal("new login during switch preparation was ignored")
	}
	active.writeThenFail = true
	if err := writeCredential(home, syntheticCredential("target"), keys, livefile.AtomicWrite); err == nil || !bytes.Equal(active.raw, syntheticCredential("external")) || legacy.writes != 0 {
		t.Fatal("failed unified write did not roll back to the correct item")
	}
}
