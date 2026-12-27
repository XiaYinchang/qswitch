package usage

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"
)

var (
	ctx   = context.Background()
	start = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC) // a Monday
)

const (
	hour = time.Hour
	day  = 24 * hour
	week = 7 * day
)

func openStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), FileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// see observes the weekly window of one account.
func see(t *testing.T, s *Store, account string, at time.Time, used float64, resets time.Time) {
	t.Helper()
	w := Window{ID: "weekly", Used: used}
	if !resets.IsZero() {
		w.ResetsAt = resets.Unix()
	}
	if err := s.Observe(ctx, Observation{Tool: "codex", Account: account, At: at, Windows: []Window{w}}); err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

type settled struct {
	used       float64
	why        string
	start, end time.Duration // since start
}

func cyclesOf(t *testing.T, s *Store, account string) []settled {
	t.Helper()
	rows, err := s.db.Query(`SELECT used,ended,starts_at,CASE ended_at WHEN 0 THEN resets_at ELSE ended_at END FROM cycles WHERE account=? ORDER BY id`, account)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []settled
	for rows.Next() {
		var c settled
		var from, to int64
		if err := rows.Scan(&c.used, &c.why, &from, &to); err != nil {
			t.Fatal(err)
		}
		c.start, c.end = time.Unix(from, 0).Sub(start), time.Unix(to, 0).Sub(start)
		out = append(out, c)
	}
	return out
}

func expect(t *testing.T, got []settled, want ...settled) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d windows %+v, want %d %+v", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("window %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestPointsAreOnlyKeptWhereTheNumberMoves(t *testing.T) {
	s := openStore(t)
	reset := start.Add(week)
	// 0.3% every ten minutes: every fourth answer is a whole point further.
	for i := range 101 {
		see(t, s, "a", start.Add(time.Duration(i)*10*time.Minute), 0.3*float64(i), reset)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM points`); n < 24 || n > 27 {
		t.Errorf("%d points for 101 observations of a slow rise to 30%%", n)
	}
	for i := range 50 {
		see(t, s, "a", start.Add(day+time.Duration(i)*time.Minute), 30.2, reset)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM points`); n > 27 {
		t.Errorf("an unchanged number added points: %d", n)
	}
	// The window itself knows the exact last answer.
	expect(t, cyclesOf(t, s, "a"), settled{30.2, "", 0, week})
	see(t, s, "a", start.Add(2*day), 99.6, reset)
	see(t, s, "a", start.Add(2*day+hour), 100, reset)
	if n := count(t, s, `SELECT COUNT(*) FROM points WHERE used>=100`); n != 1 {
		t.Error("reaching 100% left no point")
	}
}

func TestWindowSettlesAtItsReset(t *testing.T) {
	s := openStore(t)
	see(t, s, "a", start.Add(day), 10, start.Add(week))
	see(t, s, "a", start.Add(6*day), 64, start.Add(week))
	// Just after the reset the provider may still give the old answer.
	see(t, s, "a", start.Add(week+time.Minute), 64, start.Add(week))
	see(t, s, "a", start.Add(week+hour), 2, start.Add(2*week))
	expect(t, cyclesOf(t, s, "a"), settled{64, "reset", 0, week}, settled{2, "", week, 2 * week})
}

func TestEarlyResetSettlesTheWindow(t *testing.T) {
	s := openStore(t)
	see(t, s, "a", start.Add(day), 80, start.Add(week))
	// The provider starts everybody over on the third day.
	see(t, s, "a", start.Add(3*day), 1, start.Add(3*day+week-hour))
	expect(t, cyclesOf(t, s, "a"), settled{80, "early", 0, 3 * day}, settled{1, "", 3 * day, 10*day - hour})

	// Used further than before by the time anybody looks: only the reset time tells.
	see(t, s, "b", start.Add(day), 5, start.Add(week))
	see(t, s, "b", start.Add(4*day), 9, start.Add(10*day))
	expect(t, cyclesOf(t, s, "b"), settled{5, "early", 0, 4 * day}, settled{9, "", 4 * day, 10 * day})

	// The reset time stays although the number starts over.
	see(t, s, "c", start.Add(day), 70, start.Add(week))
	see(t, s, "c", start.Add(2*day), 0, start.Add(week))
	if got := cyclesOf(t, s, "c"); len(got) != 2 || got[0].why != "early" || got[0].used != 70 {
		t.Errorf("a number that starts over: %+v", got)
	}

	// A correction by a few percent, or a reset time rounded differently, is no reset.
	see(t, s, "d", start.Add(day), 50, start.Add(week))
	see(t, s, "d", start.Add(2*day), 46, start.Add(week+20*time.Minute))
	expect(t, cyclesOf(t, s, "d"), settled{46, "", 0, week + 20*time.Minute})
}

func TestUnusedWindowSettlesEmpty(t *testing.T) {
	s := openStore(t)
	// Without use, the reset time moves along with every answer.
	for i := range 16 {
		at := start.Add(time.Duration(i) * day)
		see(t, s, "a", at, 0, at.Add(week))
	}
	got := cyclesOf(t, s, "a")
	if len(got) != 3 || got[0] != (settled{0, "idle", 0, week}) || got[1] != (settled{0, "idle", week, 2 * week}) {
		t.Fatalf("two idle weeks and the running one: %+v", got)
	}
	// The first use starts the window that counts.
	first := start.Add(15*day + 5*hour)
	see(t, s, "a", first.Add(hour), 3, first.Add(week))
	if got = cyclesOf(t, s, "a"); len(got) != 3 || got[2].start != first.Sub(start) || got[2].used != 3 {
		t.Errorf("the window after an idle time: %+v", got)
	}

	// Some providers give no reset time at all until a window is used.
	for i := range 9 {
		see(t, s, "b", start.Add(time.Duration(i)*day), 0, time.Time{})
	}
	if got := cyclesOf(t, s, "b"); len(got) != 2 || got[0] != (settled{0, "idle", 0, week}) {
		t.Errorf("idle without a reset time: %+v", got)
	}
}

func TestMissedObservations(t *testing.T) {
	s := openStore(t)
	see(t, s, "a", start.Add(day), 40, start.Add(week))
	// This machine is off for more than three weeks.
	at := start.Add(30 * day)
	see(t, s, "a", at, 12, start.Add(33*day))
	expect(t, cyclesOf(t, s, "a"), settled{40, "reset", 0, week}, settled{12, "", 26 * day, 33 * day})

	r, err := s.Report(ctx, Query{From: start, Until: start.Add(31 * day), Zone: time.UTC, Now: at, Tools: []string{"codex"},
		Accounts: []Account{{Tool: "codex", ID: "a", Label: "a@example.test"}}})
	if err != nil {
		t.Fatal(err)
	}
	cycles := r.Accounts[0].Windows[0].Cycles
	var kinds []string
	for _, c := range cycles {
		kinds = append(kinds, c.Ended)
	}
	if len(cycles) != 5 || cycles[1].Ended != "none" || cycles[3].Ended != "none" || !cycles[0].Unsure || cycles[4].Unsure {
		t.Errorf("weeks nobody looked must show as such: %v %+v", kinds, cycles)
	}
	if w := r.Accounts[0].Windows[0]; w.Settled != 1 || w.Average != 40 {
		t.Errorf("weeks without observation entered the average: %+v", w)
	}

	// A window whose reset has passed is settled for the reader, even before
	// the next answer.
	see(t, s, "b", start.Add(6*day+20*hour), 55, start.Add(week))
	r, err = s.Report(ctx, Query{From: start, Until: start.Add(31 * day), Zone: time.UTC, Now: start.Add(8 * day), Tools: []string{"codex"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range r.Accounts {
		if a.ID == "b" && (a.Windows[0].Cycles[0].Ended != "reset" || a.Windows[0].Cycles[0].Unsure || !a.Gone) {
			t.Errorf("passed reset: %+v", a)
		}
	}
}

func TestAccountsAreSettledApart(t *testing.T) {
	s := openStore(t)
	// The tool goes back and forth between two accounts.
	for i := range 6 {
		at := start.Add(time.Duration(i) * day)
		see(t, s, "a", at, float64(10*i), start.Add(week))
		see(t, s, "b", at.Add(time.Minute), float64(90-2*i), start.Add(3*week/2-3*day))
	}
	if err := s.Switched(ctx, "codex", "a", "b", "exhausted", start.Add(2*day)); err != nil {
		t.Fatal(err)
	}
	if err := s.Switched(ctx, "codex", "b", "a", SwitchManual, start.Add(3*day)); err != nil {
		t.Fatal(err)
	}
	see(t, s, "a", start.Add(week+hour), 0, start.Add(2*week))
	if got := cyclesOf(t, s, "a"); len(got) != 2 || got[0] != (settled{50, "reset", 0, week}) {
		t.Errorf("a: %+v", got)
	}
	if got := cyclesOf(t, s, "b"); len(got) != 1 || got[0].used != 80 {
		t.Errorf("b: %+v", got)
	}
	r, err := s.Report(ctx, Query{From: start, Until: start.Add(8 * day), Zone: time.UTC, Now: start.Add(week + 2*hour), Tools: []string{"codex"},
		Accounts: []Account{{Tool: "codex", ID: "a", Label: "a@example.test"}, {Tool: "codex", ID: "b", Label: "b@example.test"}}})
	if err != nil {
		t.Fatal(err)
	}
	if c := r.Accounts[0].Windows[0].Cycles[0]; c.Switches != 1 || r.Accounts[0].Switches != 1 {
		t.Errorf("switches away from a: %+v", r.Accounts[0])
	}
	if len(r.Switches) != 2 || r.Switches[1].From != "a@example.test" || r.Switches[1].To != "b@example.test" {
		t.Errorf("switches: %+v", r.Switches)
	}
}

func TestOddObservationsAreIgnored(t *testing.T) {
	s := openStore(t)
	see(t, s, "a", start.Add(2*day), 40, start.Add(week))
	see(t, s, "a", start.Add(day), 90, start.Add(week)) // a log line read late
	see(t, s, "a", start.Add(2*day+hour), math.NaN(), start.Add(week))
	// A weekly number under the name of the short window.
	if err := s.Observe(ctx, Observation{Tool: "codex", Account: "a", At: start.Add(3 * day), Windows: []Window{{ID: "5h", Used: 40, ResetsAt: start.Add(week).Unix()}}}); err != nil {
		t.Fatal(err)
	}
	expect(t, cyclesOf(t, s, "a"), settled{40, "", 0, week})
	if s.Observe(ctx, Observation{Tool: "codex", At: start}) == nil {
		t.Error("an observation without an account was accepted")
	}
}

func limitsOf(t *testing.T, s *Store, now time.Time) []Limit {
	t.Helper()
	r, err := s.Report(ctx, Query{From: start, Until: start.Add(30 * day), Zone: time.UTC, Now: now, Tools: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	return r.Limits
}

func TestLimitsHaveABeginningAndAnEnd(t *testing.T) {
	s := openStore(t)
	at := func(d time.Duration, exhausted bool, used float64, resets time.Duration) {
		t.Helper()
		o := Observation{Tool: "claude", Account: "a", At: start.Add(d), Exhausted: exhausted, ResetsAt: start.Add(resets).Unix()}
		if used >= 0 {
			o.Windows = []Window{{ID: "5h", Used: used, ResetsAt: start.Add(resets).Unix()}, {ID: "weekly_opus", Used: 100, ResetsAt: start.Add(week).Unix()}}
		}
		if err := s.Observe(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	at(3*hour, true, -1, 5*hour) // a log says so, without the window
	at(3*hour+time.Minute, true, 100, 5*hour)
	got := limitsOf(t, s, start.Add(4*hour))
	if len(got) != 1 || !got[0].Running || got[0].Window != "5 小时" || got[0].Until != start.Add(5*hour).Unix() {
		t.Fatalf("while it lasts: %+v", got)
	}
	// Nobody looked until long after the reset.
	at(9*hour, false, 10, 13*hour)
	got = limitsOf(t, s, start.Add(9*hour))
	if len(got) != 1 || got[0].Running || got[0].Until != start.Add(5*hour).Unix() {
		t.Fatalf("over at the reset, not at the next answer: %+v", got)
	}
	// Two in a row without anything between them.
	at(12*hour, true, 100, 13*hour)
	at(17*hour, true, 100, 18*hour)
	at(17*hour+time.Minute, true, 100, 18*hour)
	got = limitsOf(t, s, start.Add(19*hour))
	if len(got) != 3 || got[0].From != start.Add(17*hour).Unix() || got[1].Until != start.Add(13*hour).Unix() || got[0].Running {
		t.Fatalf("one after another: %+v", got)
	}
	// A window for a single model group does not hold the account up.
	r, err := s.Report(ctx, Query{From: start, Until: start.Add(week), Zone: time.UTC, Now: start.Add(19 * hour), Tools: []string{"claude"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range r.Accounts[0].Windows {
		if w.Window == "weekly_opus" && (!w.Side || len(w.Cycles) != 1 || w.Cycles[0].Limits != 0) {
			t.Errorf("limits put down to a window that caused none: %+v", w)
		}
	}
}

func TestPastLimitsAreTakenOverOnce(t *testing.T) {
	s := openStore(t)
	if err := s.Observe(ctx, Observation{Tool: "claude", Account: "a", At: start.Add(5 * hour), Exhausted: true, ResetsAt: start.Add(6 * hour).Unix()}); err != nil {
		t.Fatal(err)
	}
	reads := 0
	read := func() ([]PastLimit, error) {
		reads++
		return []PastLimit{
			{Tool: "claude", Account: "a", From: start.Unix(), Until: start.Add(hour).Unix()},
			{Tool: "claude", Account: "a", From: start.Add(4 * hour).Unix(), ResetsAt: start.Add(6 * hour).Unix()}, // the one above
		}, nil
	}
	for range 2 {
		if err := s.ImportLimits(ctx, read); err != nil {
			t.Fatal(err)
		}
	}
	if got := limitsOf(t, s, start.Add(day)); reads != 1 || len(got) != 2 {
		t.Errorf("%d reads, %+v", reads, got)
	}
}

func TestPruneKeepsThirteenMonths(t *testing.T) {
	s := openStore(t)
	now := start.AddDate(0, 14, 0)
	for _, at := range []time.Time{start, now.AddDate(0, -12, 0)} {
		see(t, s, "a", at, 50, at.Add(6*day))
		see(t, s, "a", at.Add(day), 60, at.Add(6*day))
		if err := s.Switched(ctx, "codex", "a", "b", SwitchManual, at); err != nil {
			t.Fatal(err)
		}
		addTokens(t, s, "claude", at, "claude-opus-5", "p", Tokens{Input: 1})
	}
	if err := s.Prune(ctx, now); err != nil {
		t.Fatal(err)
	}
	for table, want := range map[string]int{"points": 2, "cycles": 1, "events": 1, "tokens": 1, "seen": 1} {
		if n := count(t, s, `SELECT COUNT(*) FROM `+table); n != want {
			t.Errorf("%s: %d rows left, want %d", table, n, want)
		}
	}
}

func TestRecordingGivesUpInsteadOfWaiting(t *testing.T) {
	s := openStore(t)
	tx, err := s.db.BeginTx(ctx, nil) // somebody else is writing
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	began := time.Now()
	err = s.Observe(ctx, Observation{Tool: "codex", Account: "a", At: start, Windows: []Window{{ID: "weekly", Used: 1}}})
	if took := time.Since(began); err == nil || took > 4*time.Second {
		t.Errorf("waited %v for a busy database: %v", took, err)
	}
}

func TestPreviousAccount(t *testing.T) {
	s := openStore(t)
	previous := func(tool, current, want string) {
		t.Helper()
		if got, err := s.Previous(ctx, tool, current); err != nil || got != want {
			t.Errorf("before %s: %q, %v, want %q", current, got, err, want)
		}
	}
	previous("codex", "a", "")
	for i, to := range []string{"b", "c", "b"} {
		from := []string{"a", "b", "c"}[i]
		if err := s.Switched(ctx, "codex", from, to, SwitchManual, start); err != nil { // within one second
			t.Fatal(err)
		}
		previous("codex", to, from)
	}
	previous("grok", "b", "")
}
