package app

import (
	"testing"
	"time"

	"qswitch/internal/clock"
	"qswitch/internal/quota"
	"qswitch/internal/state"
)

func TestOverviewRetainsQuotaAndReportsLatestFailedObservation(t *testing.T) {
	a, _ := setup(t)
	ac := state.Account{Tool: "devin", StableID: "fixture", LastQuotaClass: "ok", LastUsedPct: 20, LastResetsAt: 1800000000}
	if err := a.State.UpsertAccount(ac); err != nil {
		t.Fatal(err)
	}
	if err := a.State.SetQuotaDetail(ac.Tool, ac.StableID, `[{"id":"weekly","used_pct":20}]`); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1790000000, 0)
	a.Clock = clock.Fixed{T: now}
	confirmedAt := now.Add(-time.Hour)
	if err := a.State.LogQuota(ac.Tool, ac.StableID, "ok", "http", 20, confirmedAt); err != nil {
		t.Fatal(err)
	}
	if err := a.State.LogQuota(ac.Tool, ac.StableID, "unknown", "http", 0, now); err != nil {
		t.Fatal(err)
	}
	view := func() AccountView {
		t.Helper()
		for _, tool := range a.Overview().Tools {
			if tool.Tool == ac.Tool && len(tool.Accounts) == 1 {
				return tool.Accounts[0]
			}
		}
		t.Fatal("fixture missing from overview")
		return AccountView{}
	}
	v := view()
	if v.Class != "ok" || v.UsedPct != 20 || len(v.Buckets) != 1 || v.Buckets[0].UsedPct != 20 || !v.QuotaStale || v.LastProbeClass != "unknown" || v.LastProbeSource != "http" || v.LastProbeAt != now.Unix() || v.LastQuotaAt != confirmedAt.Unix() {
		t.Fatalf("retained quota was not distinguished from failed observation: %+v", v)
	}
	if err := a.State.LogQuota(ac.Tool, ac.StableID, "ok", "http", 20, now); err != nil {
		t.Fatal(err)
	}
	v = view()
	if v.QuotaStale || v.LastProbeClass != "ok" || v.LastQuotaAt != now.Unix() {
		t.Fatal("later success in the same second did not clear the failed observation")
	}
	a.Clock = clock.Fixed{T: now.Add(32 * time.Minute)}
	v = view()
	if !v.QuotaStale || v.Class != "ok" || v.UsedPct != 20 || v.LastQuotaAt != now.Unix() {
		t.Fatal("old parked quota appeared current or lost its recorded usage")
	}
}

func TestDerivedBotPreservesUnconfirmedParentState(t *testing.T) {
	for _, class := range []string{"expired", "unknown"} {
		t.Run(class, func(t *testing.T) {
			parent := accountView(state.Account{Tool: "cursor", StableID: "fixture", LastQuotaClass: class, QuotaDetail: quota.EncodeBuckets([]quota.Bucket{{ID: "bot", UsedPct: 20}})}, "fixture", 1)
			_, bot := splitCursorBot(ToolView{Tool: "cursor", Accounts: []AccountView{parent}})
			if len(bot.Accounts) != 1 || bot.Accounts[0].Class != "unknown" || bot.Accounts[0].RemainingPct != nil || !bot.Accounts[0].QuotaStale {
				t.Fatal("derived Bot converted an unconfirmed parent into usable quota")
			}
		})
	}
}

func TestOverviewSaysSinceWhenAnAccountWaitsForItsOwner(t *testing.T) {
	a, _ := setup(t)
	now := time.Unix(1790000000, 0)
	a.Clock = clock.Fixed{T: now}
	out := now.Add(-50 * time.Hour)
	for _, ac := range []state.Account{
		{Tool: "devin", StableID: "out", LastQuotaClass: "exhausted", LastUsedPct: 100, LastResetsAt: now.Add(time.Hour).Unix()},
		{Tool: "devin", StableID: "gone", LastQuotaClass: "expired"},
		{Tool: "devin", StableID: "fine", LastQuotaClass: "ok", LastUsedPct: 20},
	} {
		if err := a.State.UpsertAccount(ac); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []struct {
		id, class string
		at        time.Time
	}{
		{"out", "ok", out.Add(-time.Hour)},
		{"out", "exhausted", out},
		{"out", "unknown", now.Add(-2 * time.Hour)},
		{"out", "exhausted", now.Add(-time.Minute)},
		{"gone", "ok", out},
		{"gone", "expired", out.Add(time.Hour)},
		{"gone", "expired", now.Add(-time.Minute)},
		{"fine", "exhausted", out},
		{"fine", "ok", now.Add(-time.Minute)},
	} {
		if err := a.State.LogQuota("devin", p.id, p.class, "http", 0, p.at); err != nil {
			t.Fatal(err)
		}
	}
	got := map[string]AccountView{}
	for _, tool := range a.Overview().Tools {
		if tool.Tool == "devin" {
			for _, ac := range tool.Accounts {
				got[ac.StableID] = ac
			}
		}
	}
	if v := got["out"]; v.Class != "exhausted" || v.ClassSince != out.Unix() || v.LastQuotaAt != now.Add(-time.Minute).Unix() {
		t.Fatalf("an account that ran out two days ago: %+v", v)
	}
	if v := got["gone"]; v.Class != "expired" || v.ClassSince != out.Add(time.Hour).Unix() {
		t.Fatalf("a login that lapsed two days ago: %+v", v)
	}
	if v, ok := got["fine"]; !ok || v.ClassSince != 0 {
		t.Fatalf("an account with quota left waits for nobody: %+v", v)
	}
}
