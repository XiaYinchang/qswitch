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

func TestSSHLoginMigratesIndependentlyOfDesktop(t *testing.T) {
	for _, desktop := range []string{"legacy", "unified"} {
		t.Run(desktop, func(t *testing.T) {
			h := newAdapterHarness(t)
			cli := filepath.Join(h.home, ".gemini", "antigravity-cli", "antigravity-oauth-token")
			ssh := cli + "-unified"
			original := syntheticCredential("remote")
			putSyntheticCredential(t, cli, syntheticCredential("retired"))
			putSyntheticCredential(t, ssh, original)
			putSyntheticCredential(t, ssh+"-session", nil)
			active := h.backend
			key := &memoryCredentialBackend{}
			keys := dualKeyring{active, key}
			if desktop == "unified" {
				keys = dualKeyring{key, active}
			}
			h.adapter.deps.read = func(home string) ([]Candidate, error) { return readCredentials(home, keys) }
			h.nativeClient(t, 101, "old@example.invalid", syntheticIdleActivity)
			blobs, warnings, err := h.adapter.Capture(h.home)
			if err != nil || len(warnings) > 0 || len(blobs) != 2 || blobs[0].Identity.Email != "old@example.invalid" || blobs[1].Identity.Email != "remote@example.invalid" {
				t.Fatalf("desktop and remote login not both captured: count=%d err=%v", len(blobs), err)
			}
			before := bytes.Clone(active.raw)
			var undo func() error
			if err := writeCredentialTransaction(h.home, syntheticCredential("target"), keys, livefile.AtomicWrite, &undo, nil); err != nil {
				t.Fatal(err)
			}
			now, err := os.ReadFile(ssh)
			if err != nil || !bytes.Equal(now, active.raw) || bytes.Equal(now, original) || key.writes != 0 {
				t.Fatal("desktop and SSH did not switch together")
			}
			if err := undo(); err != nil {
				t.Fatal(err)
			}
			old, err := os.ReadFile(ssh)
			if err != nil || !bytes.Equal(old, original) || !bytes.Equal(active.raw, before) {
				t.Fatal("rollback did not restore distinct logins")
			}
			if retired, err := os.ReadFile(cli); err != nil || !bytes.Equal(retired, syntheticCredential("retired")) {
				t.Fatal("retired login changed")
			}
			if err := os.Remove(ssh); err != nil {
				t.Fatal(err)
			}
			got, err := readCredentials(h.home, keys)
			if err != nil || len(got) != 1 || got[0].Credential.IDTokenEmail != "old@example.invalid" {
				t.Fatal("SSH logout restored a retired account")
			}
		})
	}
}

func TestSSHLoginChangedDuringPreparation(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, ".gemini", "antigravity-cli", unifiedCLIFile)
	bk := &memoryCredentialBackend{raw: syntheticCredential("desktop")}
	reads := 0
	intercepted := &interceptedCredentialBackend{credentialBackend: bk, readHook: func() {
		reads++
		if reads == 1 {
			putSyntheticCredential(t, file, syntheticCredential("remote"))
		}
	}}
	if err := writeCredential(home, syntheticCredential("target"), intercepted, livefile.AtomicWrite); err == nil || bk.writes != 0 {
		t.Fatal("ignored SSH login during switch preparation")
	}
	if raw, err := os.ReadFile(file); err != nil || !bytes.Equal(raw, syntheticCredential("remote")) {
		t.Fatal("overwrote external SSH login")
	}
}

type keyringWithLoginHook struct {
	*memoryCredentialBackend
	onFirstWrite func()
}

func (k *keyringWithLoginHook) Write(raw []byte) error {
	if k.writes == 0 {
		k.onFirstWrite()
	}
	return k.memoryCredentialBackend.Write(raw)
}

func TestSSHChangesDuringKeyringWriteArePreserved(t *testing.T) {
	for _, mode := range []string{"created", "replaced", "removed"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			file := filepath.Join(home, ".gemini", "antigravity-cli", unifiedCLIFile)
			putSyntheticCredential(t, file+"-session", nil)
			if mode != "created" {
				putSyntheticCredential(t, file, syntheticCredential("original"))
			}
			remote := syntheticCredential("external")
			bk := &keyringWithLoginHook{&memoryCredentialBackend{raw: syntheticCredential("desktop")}, func() {
				if mode == "removed" {
					if err := os.Remove(file); err != nil {
						t.Fatal(err)
					}
				} else {
					putSyntheticCredential(t, file, remote)
				}
			}}
			if err := writeCredential(home, syntheticCredential("target"), bk, livefile.AtomicWrite); err == nil || !bytes.Equal(bk.raw, syntheticCredential("desktop")) {
				t.Fatal("desktop login did not roll back")
			}
			got, err := os.ReadFile(file)
			if mode == "removed" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("recreated a signed-out login")
				}
			} else if err != nil || !bytes.Equal(got, remote) {
				t.Fatal("external login was replaced")
			}
		})
	}
}
