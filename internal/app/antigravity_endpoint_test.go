package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"qswitch/internal/adapter"
	"qswitch/internal/quota"
	"qswitch/internal/state"
)

func TestAntigravityModelListNeedsVerifiedLiveQuota(t *testing.T) {
	for _, mode := range []string{"current", "parked", "other-client", "changed", "partial", "empty-cloud", "cloud-denial"} {
		t.Run(mode, func(t *testing.T) {
			a, now := antigravityPipelineFixture(t)
			ptr := state.Pointer{Tool: string(adapter.Antigravity), StableID: antigravityPipelineID, Gen: 2}
			if mode == "parked" {
				ptr.StableID = "other"
			}
			if err := a.State.SetPointer(ptr); err != nil {
				t.Fatal(err)
			}
			var reads, summaries atomic.Int32
			omit := -1
			if mode == "partial" {
				omit = 0
			}
			body := antigravityPipelineBody(t, now, [4]float64{1, 0.75, 0.5, 0.25}, omit, -1)
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch filepath.Base(r.URL.Path) {
				case "GetUserStatus":
					n := reads.Add(1)
					email := "pipeline@example.test"
					if mode == "other-client" || (mode == "changed" && n > 1) {
						email = "other@example.test"
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"userStatus": map[string]string{"email": email}})
				case "RetrieveUserQuotaSummary":
					summaries.Add(1)
					var req struct {
						ForceRefresh bool `json:"forceRefresh"`
					}
					if json.NewDecoder(r.Body).Decode(&req) != nil || !req.ForceRefresh {
						t.Error("did not ask for a fresh summary")
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"response": json.RawMessage(body)})
				default:
					t.Error("unexpected request")
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			path := filepath.Join(a.UserHome, ".gemini", "antigravity", "daemon", "synthetic_endpoint.json")
			raw, _ := json.Marshal(map[string]any{"pid": 43101, "httpsPort": srv.Listener.Addr().(*net.TCPAddr).Port, "csrfToken": "synthetic-local"})
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			antigravityPipelineHTTP(t, a, func() []byte {
				switch mode {
				case "empty-cloud":
					return []byte(`{"groups":[]}`)
				case "cloud-denial":
					return []byte(`{"error":{"message":"unavailable"}}`)
				}
				return []byte(`{"groups":[{"buckets":[{"bucketId":"example-model","remainingFraction":1}]}]}`)
			})
			got := a.ProbeAccount(context.Background(), adapter.Antigravity, antigravityPipelineID)
			if mode == "current" {
				if !QuotaResultUpdated(got) || got.Source != quota.AntigravityNativeSource || len(got.Buckets) != 4 || reads.Load() != 2 || summaries.Load() != 1 {
					t.Fatalf("unverified result: %s/%s reads=%d calls=%d", got.Source, got.Class, reads.Load(), summaries.Load())
				}
				return
			}
			if got.Class != quota.Unknown || len(got.Buckets) != 0 {
				t.Fatal("unverified windows escaped")
			}
			if mode != "changed" && mode != "partial" && summaries.Load() != 0 {
				t.Fatal("queried an unrelated client")
			}
			if mode == "parked" && (reads.Load() != 0 || got.Source != quota.AntigravityModelsSource) {
				t.Fatal("parked account did not stay independent")
			}
		})
	}
}

func antigravityNativeEndpointFixture(t *testing.T, a *App, endpoint string) {
	t.Helper()
	path := filepath.Join(a.UserHome, ".gemini", "antigravity", "daemon", "synthetic_endpoint.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"pid": 43101, "httpsPort": 43102, "csrfToken": "synthetic-private-record"})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	antigravityFixturePrivateFile(t, path)
	a.ListProcs = func() ([]adapter.Proc, error) {
		return []adapter.Proc{{PID: 43101, Command: "language_server --cloud_code_endpoint=" + endpoint}}, nil
	}
}

func TestAntigravityProbeUsesVerifiedRuntimeBackendAndPersistsBothGroups(t *testing.T) {
	for _, endpoint := range []string{"https://daily-cloudcode-pa.googleapis.com", "https://cloudcode-pa.googleapis.com"} {
		t.Run(endpoint, func(t *testing.T) {
			a, now := antigravityPipelineFixture(t)
			antigravityNativeEndpointFixture(t, a, endpoint)
			before := state.Pointer{Tool: "antigravity", StableID: antigravityPipelineID, Gen: 3}
			if err := a.State.SetPointer(before); err != nil {
				t.Fatal(err)
			}
			a.Cfg.General.AutoSwitch, a.Cfg.Antigravity.Enabled = true, true
			calls := 0
			a.HTTP.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != endpoint+"/v1internal:retrieveUserQuotaSummary" {
					t.Fatal("query ignored verified runtime origin")
				}
				body := antigravityPipelineBody(t, now, [4]float64{1, 1, .123, .456}, -1, -1)
				return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body))), Request: r}, nil
			})}
			result := a.ProbeAccount(context.Background(), adapter.Antigravity, antigravityPipelineID)
			if result.Class != quota.OK || !QuotaResultUpdated(result) || calls != 1 {
				t.Fatalf("result=%+v calls=%d", result, calls)
			}
			account, err := a.State.GetAccount("antigravity", antigravityPipelineID)
			if err != nil {
				t.Fatal(err)
			}
			buckets := quota.DecodeBuckets(account.QuotaDetail)
			if len(buckets) != 4 || math.Abs(buckets[2].UsedPct-87.7) > 1e-8 || math.Abs(buckets[3].UsedPct-54.4) > 1e-8 || buckets[0].UsedPct != 0 || account.LastQuotaClass != "ok" {
				t.Fatal("third-party values were lost or Gemini availability ignored")
			}
			after, err := a.State.GetPointer("antigravity")
			if err != nil || after != before {
				t.Fatal("observation changed current identity")
			}
			// Native clients may close after the endpoint has been verified. The
			// private remembered channel supports parked-account observations.
			a.ListProcs = func() ([]adapter.Proc, error) { return nil, nil }
			if result := a.ProbeAccount(context.Background(), adapter.Antigravity, antigravityPipelineID); result.Class != quota.OK || calls != 2 {
				t.Fatal("verified offline backend was not reused")
			}
		})
	}
}

func TestAntigravityProbeUnknownEndpointDoesNotSendCredentials(t *testing.T) {
	for _, mode := range []string{"never observed", "unverified native", "missing flag", "invalid host", "process list failed"} {
		t.Run(mode, func(t *testing.T) {
			a, _ := antigravityPipelineFixture(t)
			switch mode {
			case "never observed":
				a.ListProcs = func() ([]adapter.Proc, error) { return nil, nil }
			case "unverified native":
				a.ListProcs = func() ([]adapter.Proc, error) {
					return []adapter.Proc{{PID: 43103, Command: "language_server --cloud_code_endpoint=https://daily-cloudcode-pa.googleapis.com"}}, nil
				}
			case "missing flag":
				a.ListProcs = func() ([]adapter.Proc, error) {
					return []adapter.Proc{{PID: 43101, Command: "language_server --hub"}}, nil
				}
			case "invalid host":
				antigravityNativeEndpointFixture(t, a, "https://evil.invalid")
			case "process list failed":
				a.ListProcs = func() ([]adapter.Proc, error) { return nil, errors.New("synthetic process failure") }
			}
			a.HTTP.Client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("unconfirmed channel sent credentials")
				return nil, nil
			})}
			result := a.ProbeAccount(context.Background(), adapter.Antigravity, antigravityPipelineID)
			if result.Class != quota.Unknown || result.Source != "endpoint_unknown" || QuotaResultUpdated(result) {
				t.Fatalf("unknown channel=%+v", result)
			}
			latest, err := a.State.LatestQuota("antigravity", antigravityPipelineID)
			if err != nil || latest.Source != "endpoint_unknown" || latest.Class != "unknown" {
				t.Fatal("unknown channel was not visible in probe status")
			}
		})
	}
}
