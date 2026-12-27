package app

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"qswitch/internal/adapter"
	"qswitch/internal/quota"
	"qswitch/internal/state"
)

func TestNextAccountFollowsTheOrderOfAutomaticSwitching(t *testing.T) {
	a, _ := setup(t)
	const now, day = int64(1800000000), int64(86400)
	view := func(id string, class quota.Class, used float64, resets int64) AccountView {
		return AccountView{Tool: "claude", StableID: id, Class: string(class), UsedPct: used,
			Buckets: []quota.Bucket{{ID: "5h", ResetsAt: now + 3600}, {ID: "weekly", UsedPct: used, ResetsAt: resets}}}
	}
	live := view("live", quota.Soft, 96, now+day)
	live.Live = true
	// Sooner than any other, but none of them can be switched to.
	var refused []AccountView
	for id, change := range map[string]func(*AccountView){
		"exhausted":  func(v *AccountView) { v.Class = string(quota.Exhausted) },
		"expired":    func(v *AccountView) { v.Class = string(quota.Expired) },
		"unknown":    func(v *AccountView) { v.Class = string(quota.Unknown) },
		"old":        func(v *AccountView) { v.QuotaStale = true },
		"cooling":    func(v *AccountView) { v.CoolingUntil = now + 60 },
		"incomplete": func(v *AccountView) { v.Incomplete = true },
		"stale-cli":  func(v *AccountView) { v.StaleCLI = true },
		"desktop":    func(v *AccountView) { v.Desktop = true },
	} {
		v := view(id, quota.OK, 1, now+2*3600)
		change(&v)
		refused = append(refused, v)
	}
	for _, tc := range []struct {
		name     string
		accounts []AccountView
		want     string
	}{
		{"quota that is lost first", []AccountView{view("later", quota.OK, 0, now+5*day), view("sooner", quota.Soft, 90, now+2*day)}, "sooner"},
		{"then the one with more left", []AccountView{view("b", quota.OK, 40, now+day), view("a", quota.OK, 10, now+day), view("c", quota.Soft, 85, now+day)}, "a"},
		{"none left", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := a.nextAccount(adapter.Claude, append(append([]AccountView{live}, refused...), tc.accounts...), now); got != tc.want {
				t.Fatalf("next %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSwitchToTheNextAccountAndBack(t *testing.T) {
	a, _ := setup(t)
	for _, id := range []string{"acc-b", "acc-a"} { // acc-a is in use at last
		writeCodex(t, a.UserHome, id, id+"@example.test")
		if _, _, err := a.Capture(adapter.Codex); err != nil {
			t.Fatal(err)
		}
	}
	status := http.StatusOK
	a.HTTP.Client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"rate_limit":{"primary_window":{"used_percent":12},"secondary_window":{"used_percent":0}}}`
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: req}, nil
	})}
	next, err := a.NextAccount(adapter.Codex)
	if err != nil || next != "acc-b" {
		t.Fatalf("next %q, %v", next, err)
	}
	if err := a.Switch(adapter.Codex, next, adapter.RestoreOpts{}, false); err != nil {
		t.Fatal(err)
	}
	if back, err := a.PreviousAccount(adapter.Codex); err != nil || back != "acc-a" {
		t.Fatalf("previous %q, %v", back, err)
	}
	if back, err := a.PreviousAccount(adapter.Grok); err != nil || back != "" {
		t.Fatalf("previous of a tool that never switched: %q, %v", back, err)
	}
	if _, err := a.NextAccount(adapter.ZCode); err == nil {
		t.Fatal("offers to switch a tool that cannot")
	}
}

func TestAccountsByTheNameTheyAreShownWith(t *testing.T) {
	ac := state.Account{Tool: "codex", StableID: "ws-1", Email: "ash@example.test", PlanHint: "team"}
	if shown := "ash@example.test/" + quota.DisplayPlan("codex", "team"); !accountRefMatch(ac, shown) || accountRefMatch(ac, "ash@example.test/Plus") {
		t.Errorf("%s does not find the account", shown)
	}
	a, _ := setup(t)
	if err := a.Switch(adapter.Codex, "nobody@example.test", adapter.RestoreOpts{}, false); err == nil || !strings.Contains(err.Error(), "没有收录这个 Codex 账号") || strings.Contains(err.Error(), "vault") {
		t.Errorf("a name nobody has: %v", err)
	}
}
