package usage

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"
)

// Observation is one confirmed answer about an account's quota.
type Observation struct {
	Tool, Account string
	At            time.Time
	// Exhausted means the account cannot be used until ResetsAt (0: unknown).
	Exhausted bool
	ResetsAt  int64
	Windows   []Window
}

// Window is how much of one quota window is used up.
type Window struct {
	ID       string
	Used     float64 // percent
	ResetsAt int64   // unix seconds, 0 when the provider does not say
}

// Period is the length class of a window.
type Period string

const (
	Hours Period = "5h"
	Day   Period = "day"
	Week  Period = "week"
	Month Period = "month"
)

// WindowPeriod tells from a window's ID how long it runs.
func WindowPeriod(id string) Period {
	switch {
	case strings.HasSuffix(id, "5h"):
		return Hours
	case id == "1d" || id == "daily":
		return Day
	case id == "bot" || strings.Contains(id, "weekly"):
		return Week
	case id == "auto" || id == "api" || id == "mcp" || strings.HasPrefix(id, "monthly"):
		return Month
	}
	return ""
}

// SideWindow marks windows that do not decide whether an account can be used.
func SideWindow(id string) bool {
	switch id {
	case "weekly_sonnet", "weekly_opus", "extra_usage", "monthly_code", "mcp", "bot":
		return true
	}
	return false
}

func (p Period) length() time.Duration {
	switch p {
	case Hours:
		return 5 * time.Hour
	case Day:
		return 24 * time.Hour
	case Week:
		return 7 * 24 * time.Hour
	case Month:
		return 31 * 24 * time.Hour
	}
	return 0
}

// opened is when a window that resets at reset began.
func (p Period) opened(reset int64) int64 {
	if p == Month {
		return time.Unix(reset, 0).UTC().AddDate(0, -1, 0).Unix()
	}
	return reset - int64(p.length()/time.Second)
}

// Why a window ended.
const (
	endedReset = "reset" // at its reset time
	endedEarly = "early" // the provider reset it before that
	endedIdle  = "idle"  // it was never used and only slid along
)

const (
	pointStep = 1.0  // percent; a smaller change adds no point
	earlyDrop = 10.0 // percent; falling this far means a reset, not a correction
)

type cycle struct {
	id                        int64
	startsAt, resetsAt, lastT int64
	used                      float64
}

// ended decides whether the open window c is over, given what was observed at
// ts. at is when it ended.
func (c cycle) ended(p Period, w Window, ts int64) (at int64, why string) {
	length := int64(p.length() / time.Second)
	// Providers round the reset time or compute it from the seconds left.
	slack := max(600, length/20)
	switch {
	case c.resetsAt > 0 && ts >= c.resetsAt:
		if w.ResetsAt > 0 && w.ResetsAt <= c.resetsAt+60 && w.Used > c.used-earlyDrop {
			return 0, "" // the provider has not caught up yet
		}
		return c.resetsAt, endedReset
	case w.Used <= c.used-earlyDrop:
		return ts, endedEarly
	case c.used < 1 || c.resetsAt == 0:
		// Without use, a window may slide along or have no reset time at all.
		if length > 0 && ts-c.startsAt >= length {
			if c.used < 1 {
				return c.startsAt + length, endedIdle
			}
			return c.startsAt + length, endedReset
		}
	case w.ResetsAt > c.resetsAt+slack:
		return ts, endedEarly
	}
	return 0, ""
}

// open is the window that w belongs to, after one that ended at prevEnd (0:
// none is known).
func open(p Period, w Window, ts, prevEnd int64) cycle {
	c := cycle{startsAt: ts, resetsAt: w.ResetsAt, lastT: ts, used: w.Used}
	length := int64(p.length() / time.Second)
	switch {
	case w.Used >= 1 && w.ResetsAt > 0 && length > 0:
		c.startsAt = p.opened(w.ResetsAt)
	case prevEnd > 0 && ts-prevEnd < length:
		c.startsAt = prevEnd
	}
	c.startsAt = min(max(c.startsAt, prevEnd), ts)
	return c
}

// Observe records an observation: a point where the percentage moved, the state
// of the open window, the settlement of one that ended, and limits hit.
func (s *Store) Observe(ctx context.Context, o Observation) error {
	if o.Tool == "" || o.Account == "" {
		return errors.New("usage: observation without an account")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*writeWait)
	defer cancel()
	return s.write(ctx, func(tx *sql.Tx) error {
		for _, w := range o.Windows {
			if err := observeWindow(tx, o, w); err != nil {
				return err
			}
		}
		return observeLimit(tx, o)
	})
}

func observeWindow(tx *sql.Tx, o Observation, w Window) error {
	ts, p := o.At.Unix(), WindowPeriod(w.ID)
	if w.ID == "" || math.IsNaN(w.Used) || math.IsInf(w.Used, 0) {
		return nil
	}
	w.Used = min(max(w.Used, 0), 100)
	if l := int64(p.length() / time.Second); l > 0 && w.ResetsAt > ts+l+l/10 {
		return nil // a window mislabelled by a log without its length
	}
	var c cycle
	err := tx.QueryRow(`SELECT id,starts_at,resets_at,last_ts,used FROM cycles WHERE tool=? AND account=? AND win=? AND ended_at=0`,
		o.Tool, o.Account, w.ID).Scan(&c.id, &c.startsAt, &c.resetsAt, &c.lastT, &c.used)
	known := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if known && ts < c.lastT {
		return nil // an older log line read after a newer answer
	}
	moved := false
	if known {
		if at, why := c.ended(p, w, ts); why != "" {
			if _, err := tx.Exec(`UPDATE cycles SET ended_at=?, ended=? WHERE id=?`, at, why, c.id); err != nil {
				return err
			}
			known = false
			c = open(p, w, ts, at)
		}
	} else {
		var prevEnd int64
		if err := tx.QueryRow(`SELECT IFNULL(MAX(ended_at),0) FROM cycles WHERE tool=? AND account=? AND win=?`, o.Tool, o.Account, w.ID).Scan(&prevEnd); err != nil {
			return err
		}
		c = open(p, w, ts, prevEnd)
	}
	if !known {
		moved = true
		if _, err := tx.Exec(`INSERT INTO cycles(tool,account,win,starts_at,resets_at,last_ts,used) VALUES(?,?,?,?,?,?,?)`,
			o.Tool, o.Account, w.ID, c.startsAt, w.ResetsAt, ts, w.Used); err != nil {
			return err
		}
	} else {
		if c.used < 1 && w.Used >= 1 && w.ResetsAt > 0 && p != "" {
			// Its first use is what starts such a window.
			c.startsAt = min(max(p.opened(w.ResetsAt), c.startsAt), ts)
		}
		if w.ResetsAt > 0 {
			c.resetsAt = w.ResetsAt
		}
		// Compared with the last point, not the last answer: slow creep counts.
		var last float64
		err := tx.QueryRow(`SELECT used FROM points WHERE tool=? AND account=? AND win=? ORDER BY ts DESC LIMIT 1`, o.Tool, o.Account, w.ID).Scan(&last)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		moved = err != nil || math.Abs(w.Used-last) >= pointStep || (w.Used >= 100) != (last >= 100)
		if _, err := tx.Exec(`UPDATE cycles SET starts_at=?, resets_at=?, last_ts=?, used=? WHERE id=?`, c.startsAt, c.resetsAt, ts, w.Used, c.id); err != nil {
			return err
		}
	}
	if !moved {
		return nil
	}
	_, err = tx.Exec(`INSERT INTO points(tool,account,win,ts,used,resets_at) VALUES(?,?,?,?,?,?)
ON CONFLICT(tool,account,win,ts) DO UPDATE SET used=excluded.used, resets_at=excluded.resets_at`,
		o.Tool, o.Account, w.ID, ts, w.Used, w.ResetsAt)
	return err
}

// blocking names the window that keeps an exhausted account from being used:
// the one among the full ones that resets last.
func blocking(windows []Window) string {
	id, at := "", int64(-1)
	for _, w := range windows {
		if w.Used >= 100 && !SideWindow(w.ID) && w.ResetsAt > at {
			id, at = w.ID, w.ResetsAt
		}
	}
	return id
}

func observeLimit(tx *sql.Tx, o Observation) error {
	ts := o.At.Unix()
	var id, since, resets int64
	err := tx.QueryRow(`SELECT id,ts,resets_at FROM events WHERE kind='limit' AND tool=? AND account=? AND until=0 ORDER BY ts DESC LIMIT 1`, o.Tool, o.Account).
		Scan(&id, &since, &resets)
	running := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if running && ts < since {
		return nil
	}
	// It was over at the reset, however much later the next answer came.
	over := ts
	if resets > since && resets < ts {
		over = resets
	}
	switch {
	case running && !o.Exhausted:
		_, err := tx.Exec(`UPDATE events SET until=? WHERE id=?`, max(over, since+1), id)
		return err
	case running && over < ts && o.ResetsAt > resets+600:
		// Used up again in the next window, with nothing observed in between.
		if _, err := tx.Exec(`UPDATE events SET until=? WHERE id=?`, over, id); err != nil {
			return err
		}
	case running:
		// A log says that it ran out, the provider then which window and until when.
		_, err := tx.Exec(`UPDATE events SET resets_at=CASE WHEN ?1>0 THEN ?1 ELSE resets_at END, win=CASE WHEN win='' THEN ?2 ELSE win END WHERE id=?3`, o.ResetsAt, blocking(o.Windows), id)
		return err
	case !o.Exhausted:
		return nil
	}
	_, err = tx.Exec(`INSERT INTO events(kind,tool,account,ts,resets_at,win) VALUES('limit',?,?,?,?,?)`, o.Tool, o.Account, ts, o.ResetsAt, blocking(o.Windows))
	return err
}

// Reasons for a switch. Others are those of a queued switch.
const (
	SwitchManual = "manual"
	SwitchLogin  = "login" // the owner signed in to another account in the client
)

// Switched records that tool went from one account to another.
func (s *Store) Switched(ctx context.Context, tool, from, to, reason string, at time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, 2*writeWait)
	defer cancel()
	_, err := s.db.ExecContext(ctx, `INSERT INTO events(kind,tool,account,other,reason,ts) VALUES('switch',?,?,?,?,?)`, tool, from, to, reason, at.Unix())
	return err
}

// Previous returns the account that tool was switched from last, other than
// current, or "" when no switch is recorded.
func (s *Store) Previous(ctx context.Context, tool, current string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT account FROM events WHERE kind='switch' AND tool=? AND account<>? ORDER BY ts DESC, id DESC LIMIT 1`, tool, current).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// PastLimit is a stretch an account was used up, known from an older record.
type PastLimit struct {
	Tool, Account         string
	From, Until, ResetsAt int64
}

// ImportLimits takes over, once, what was recorded before this database existed.
func (s *Store) ImportLimits(ctx context.Context, read func() ([]PastLimit, error)) error {
	const key = "limits-imported"
	if done, err := s.meta(key); err != nil || done != "" {
		return err
	}
	past, err := read()
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		for _, l := range past {
			end := l.Until
			if end == 0 {
				end = math.MaxInt64
			}
			// An observation may already have opened the one still running.
			if _, err := tx.Exec(`INSERT INTO events(kind,tool,account,ts,until,resets_at)
SELECT 'limit',?,?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM events WHERE kind='limit' AND tool=? AND account=? AND ts<=? AND (until=0 OR until>?))`,
				l.Tool, l.Account, l.From, l.Until, l.ResetsAt, l.Tool, l.Account, end, l.From); err != nil {
				return err
			}
		}
		_, err := tx.Exec(setMeta, key, "1")
		return err
	})
}
