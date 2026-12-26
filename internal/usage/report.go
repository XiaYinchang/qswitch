package usage

import (
	"cmp"
	"context"
	"math"
	"slices"
	"time"
)

// Account is an enrolled account as the rest of qswitch shows it.
type Account struct {
	Tool  string `json:"tool"`
	ID    string `json:"id"`
	Label string `json:"label"`
	Plan  string `json:"plan,omitempty"`
	Live  bool   `json:"live,omitempty"`
}

// Query asks for the days from From up to Until, which begin at midnight in Zone.
type Query struct {
	From, Until time.Time
	Zone        *time.Location
	Now         time.Time
	Tools       []string // the tools to report on
	Accounts    []Account
}

// LastDays is the query for the last n days including today.
func LastDays(n int, now time.Time, zone *time.Location) Query {
	y, m, d := now.In(zone).Date()
	return Query{From: time.Date(y, m, d-n+1, 0, 0, 0, 0, zone), Until: time.Date(y, m, d+1, 0, 0, 0, 0, zone), Zone: zone, Now: now}
}

// Sum is tokens and what they would have cost by the public API prices.
type Sum struct {
	Tokens
	Requests int64   `json:"requests"`
	Cost     float64 `json:"cost"`
	// Unpriced counts the tokens of models without a public price.
	Unpriced int64 `json:"unpriced,omitempty"`
}

func (s Sum) Total() int64 { return s.Tokens.total() }

func (s *Sum) take(r tokenRow) {
	s.Tokens.add(r.Tokens)
	s.Requests += r.requests
	if c, ok := cost(r.model, r.ctx, r.fast, r.Tokens); ok {
		s.Cost += c
	} else {
		s.Unpriced += r.total()
	}
}

// DaySum is what one tool did on one day.
type DaySum struct {
	Day  string `json:"day"` // 2006-01-02
	Tool string `json:"tool"`
	Sum
	Limits   int `json:"limits,omitempty"`
	Switches int `json:"switches,omitempty"`
}

// Line is one model or project within one tool.
type Line struct {
	Tool string `json:"tool"`
	Name string `json:"name"`
	Sum
}

// Cycle is one quota window of an account from opening to reset.
type Cycle struct {
	Start int64   `json:"start"`
	End   int64   `json:"end"`
	Used  float64 `json:"used"`
	// Ended is reset, early or idle; open while it runs; none for a stretch
	// without any observation.
	Ended string `json:"ended"`
	// Unsure: the last observation was long before the end, more may have been used.
	Unsure   bool `json:"unsure,omitempty"`
	Limits   int  `json:"limits,omitempty"`
	Switches int  `json:"switches,omitempty"`
}

const (
	cycleOpen = "open"
	cycleNone = "none"
)

func (c Cycle) settled() bool { return c.Ended != cycleOpen && c.Ended != cycleNone }

// WindowHistory is one quota window of an account over time, oldest first.
type WindowHistory struct {
	Window string  `json:"window"`
	Name   string  `json:"name"`
	Period Period  `json:"period"`
	Side   bool    `json:"side,omitempty"`
	Cycles []Cycle `json:"cycles,omitempty"`
	// Of the settled ones. Short windows only have these.
	Settled int     `json:"settled"`
	Average float64 `json:"average"`
	Full    int     `json:"full"` // reached 100%
}

type AccountHistory struct {
	Account
	// Gone accounts are no longer enrolled; their history stays.
	Gone    bool            `json:"gone,omitempty"`
	Windows []WindowHistory `json:"windows"`
	// Within the days asked for.
	Limits     int   `json:"limits"`
	LimitedFor int64 `json:"limited_for"` // seconds
	Switches   int   `json:"switches"`    // away from it
}

// Limit is a stretch an account was used up.
type Limit struct {
	Tool    string `json:"tool"`
	Account string `json:"account"`
	Label   string `json:"label"`
	Window  string `json:"window,omitempty"`
	From    int64  `json:"from"`
	Until   int64  `json:"until"` // expected end while Running, 0 if unknown
	Running bool   `json:"running,omitempty"`
}

type Switch struct {
	At     int64  `json:"at"`
	Tool   string `json:"tool"`
	From   string `json:"from"`
	To     string `json:"to"`
	Reason string `json:"reason"`
}

type Report struct {
	From       int64            `json:"from"`
	Until      int64            `json:"until"`
	Zone       string           `json:"zone"`
	Days       []DaySum         `json:"days"` // only those with anything in them
	Models     []Line           `json:"models"`
	Projects   []Line           `json:"projects"`
	Before     []Line           `json:"before,omitempty"` // by tool, the same number of days earlier
	Accounts   []AccountHistory `json:"accounts"`
	Limits     []Limit          `json:"limits"` // newest first
	Switches   []Switch         `json:"switches"`
	Findings   []Finding        `json:"findings"`
	PricesAsOf string           `json:"prices_as_of"`
	Scan       ScanStatus       `json:"scan"`
}

type tokenRow struct {
	hour                 int64
	tool, model, project string
	ctx                  int
	fast                 bool
	requests             int64
	Tokens
}

func (s *Store) eachTokens(ctx context.Context, from, until int64, fn func(tokenRow)) error {
	rows, err := s.db.QueryContext(ctx, `SELECT hour,tool,model,project,ctx,fast,requests,input,output,cache_read,cache_write,cache_write_long
FROM tokens WHERE hour>=? AND hour<? AND requests>0 ORDER BY hour`, (from+3599)/3600, (until+3599)/3600)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var r tokenRow
		if err := rows.Scan(&r.hour, &r.tool, &r.model, &r.project, &r.ctx, &r.fast, &r.requests, &r.Input, &r.Output, &r.CacheRead, &r.CacheWrite, &r.CacheWriteLong); err != nil {
			return err
		}
		fn(r)
	}
	return rows.Err()
}

type sums map[[2]string]*Sum

func (m sums) at(tool, name string) *Sum {
	k := [2]string{tool, name}
	if m[k] == nil {
		m[k] = &Sum{}
	}
	return m[k]
}

// lines are sorted by cost, then by tokens for models that have no price.
func (m sums) lines() []Line {
	out := make([]Line, 0, len(m))
	for k, v := range m {
		v.Cost = roundCost(v.Cost)
		out = append(out, Line{Tool: k[0], Name: k[1], Sum: *v})
	}
	slices.SortFunc(out, func(a, b Line) int {
		return cmp.Or(cmp.Compare(b.Cost, a.Cost), cmp.Compare(b.Total(), a.Total()), cmp.Compare(a.Tool, b.Tool), cmp.Compare(a.Name, b.Name))
	})
	return out
}

func roundCost(v float64) float64 { return math.Round(v*1e4) / 1e4 }

// Report puts together what the usage page and the commands show.
func (s *Store) Report(ctx context.Context, q Query) (Report, error) {
	out := Report{From: q.From.Unix(), Until: q.Until.Unix(), Zone: q.Zone.String(), PricesAsOf: PricesAsOf, Scan: s.Status()}
	wanted := func(tool string) bool { return slices.Contains(q.Tools, tool) }
	day := func(unix int64) string { return time.Unix(unix, 0).In(q.Zone).Format(time.DateOnly) }

	days := map[[2]string]*DaySum{}
	dayOf := func(unix int64, tool string) *DaySum {
		k := [2]string{day(unix), tool}
		if days[k] == nil {
			days[k] = &DaySum{Day: k[0], Tool: tool}
		}
		return days[k]
	}
	models, projects, before := sums{}, sums{}, sums{}
	earlier := q.From.Add(-q.Until.Sub(q.From)).Unix()
	err := s.eachTokens(ctx, earlier, out.Until, func(r tokenRow) {
		switch {
		case !wanted(r.tool):
		case r.hour*3600 < out.From:
			before.at(r.tool, r.tool).take(r)
		default:
			dayOf(r.hour*3600, r.tool).take(r)
			models.at(r.tool, r.model).take(r)
			projects.at(r.tool, r.project).take(r)
		}
	})
	if err != nil {
		return out, err
	}
	out.Models, out.Projects = models.lines(), projects.lines()
	// Half a period to compare with would look like growth.
	var first int64
	if err := s.db.QueryRowContext(ctx, `SELECT IFNULL(MIN(hour),0)*3600 FROM tokens`).Scan(&first); err != nil {
		return out, err
	}
	if first > 0 && first < earlier+86400 {
		out.Before = before.lines()
	}

	h, err := s.histories(ctx, q)
	if err != nil {
		return out, err
	}
	out.Accounts, out.Limits, out.Switches = h.accounts, h.limits, h.switches
	for _, l := range out.Limits {
		if l.From >= out.From {
			dayOf(l.From, l.Tool).Limits++
		}
	}
	for _, sw := range out.Switches {
		dayOf(sw.At, sw.Tool).Switches++
	}
	out.Days = make([]DaySum, 0, len(days))
	for _, d := range days {
		d.Cost = roundCost(d.Cost)
		out.Days = append(out.Days, *d)
	}
	slices.SortFunc(out.Days, func(a, b DaySum) int { return cmp.Or(cmp.Compare(a.Day, b.Day), cmp.Compare(a.Tool, b.Tool)) })
	out.Findings = findings(q, h)
	return out, nil
}

// history is everything known about the quota of the accounts.
type history struct {
	accounts []AccountHistory
	limits   []Limit  // that touch the days asked for, newest first
	switches []Switch // within the days asked for, newest first
}

const (
	historyWeeks  = 12 // shown at least, whatever days are asked for
	historyMonths = 6
)

func (s *Store) histories(ctx context.Context, q Query) (history, error) {
	h := history{accounts: []AccountHistory{}, limits: []Limit{}, switches: []Switch{}}
	from, until, now := q.From.Unix(), q.Until.Unix(), q.Now.Unix()
	since := map[Period]int64{
		Hours: from, Day: from, "": from,
		Week:  min(from, q.Now.AddDate(0, 0, -7*historyWeeks).Unix()),
		Month: min(from, q.Now.AddDate(0, -historyMonths, 0).Unix()),
	}
	index := map[[2]string]int{}
	at := func(tool, id string) *AccountHistory {
		k := [2]string{tool, id}
		if i, ok := index[k]; ok {
			return &h.accounts[i]
		}
		index[k] = len(h.accounts)
		h.accounts = append(h.accounts, AccountHistory{Account: Account{Tool: tool, ID: id, Label: "已删除的账号 " + id[:min(len(id), 8)]}, Gone: true, Windows: []WindowHistory{}})
		return &h.accounts[len(h.accounts)-1]
	}
	for _, a := range q.Accounts {
		if slices.Contains(q.Tools, a.Tool) {
			ac := at(a.Tool, a.ID)
			ac.Account, ac.Gone = a, false
		}
	}

	type event struct {
		tool, account    string
		ts, until, reset int64
		win, other, why  string
		limit            bool
	}
	var events []event
	rows, err := s.db.QueryContext(ctx, `SELECT kind='limit',tool,account,ts,until,resets_at,win,other,reason FROM events WHERE ts>=? AND ts<? ORDER BY ts DESC,id DESC`, since[Month], until)
	if err != nil {
		return h, err
	}
	defer rows.Close()
	for rows.Next() {
		var e event
		if err := rows.Scan(&e.limit, &e.tool, &e.account, &e.ts, &e.until, &e.reset, &e.win, &e.other, &e.why); err != nil {
			return h, err
		}
		if slices.Contains(q.Tools, e.tool) {
			events = append(events, e)
		}
	}
	if err := rows.Err(); err != nil {
		return h, err
	}
	rows.Close()

	rows, err = s.db.QueryContext(ctx, `SELECT tool,account,win,starts_at,resets_at,last_ts,used,ended_at,ended FROM cycles
WHERE (ended_at=0 OR ended_at>=?) AND starts_at<? ORDER BY tool,account,win,starts_at`, since[Month], until)
	if err != nil {
		return h, err
	}
	defer rows.Close()
	for rows.Next() {
		var tool, account, win, ended string
		var c Cycle
		var resets, last, endedAt int64
		if err := rows.Scan(&tool, &account, &win, &c.Start, &resets, &last, &c.Used, &endedAt, &ended); err != nil {
			return h, err
		}
		if !slices.Contains(q.Tools, tool) {
			continue
		}
		p := WindowPeriod(win)
		length := int64(p.length() / time.Second)
		c.End, c.Ended = endedAt, ended
		if endedAt == 0 {
			c.End, c.Ended = resets, cycleOpen
			if resets > 0 && resets <= now {
				c.Ended = endedReset // nobody has looked since
			}
		}
		if c.settled() {
			if c.End < since[p] {
				continue
			}
			c.Unsure = last < c.End-length/7
		}
		ac := at(tool, account)
		if n := len(ac.Windows); n == 0 || ac.Windows[n-1].Window != win {
			ac.Windows = append(ac.Windows, WindowHistory{Window: win, Name: WindowName(win), Period: p, Side: SideWindow(win)})
		}
		w := &ac.Windows[len(ac.Windows)-1]
		if c.settled() {
			w.Average += c.Used
			w.Settled++
			if c.Used >= 100 {
				w.Full++
			}
		}
		if p == Week || p == Month {
			w.Cycles = append(w.Cycles, unobserved(w.Cycles, c, length)...)
			for _, e := range events {
				if !w.Side && e.tool == tool && e.account == account && e.ts >= c.Start && (e.ts < c.End || c.Ended == cycleOpen) {
					if e.limit {
						c.Limits++
					} else {
						c.Switches++
					}
				}
			}
			w.Cycles = append(w.Cycles, c)
		}
	}
	if err := rows.Err(); err != nil {
		return h, err
	}

	for _, e := range events {
		if !e.limit {
			if e.ts >= from {
				at(e.tool, e.account).Switches++
				h.switches = append(h.switches, Switch{At: e.ts, Tool: e.tool, From: at(e.tool, e.account).Label, To: at(e.tool, e.other).Label, Reason: e.why})
			}
			continue
		}
		l := Limit{Tool: e.tool, Account: e.account, From: e.ts, Until: e.until}
		if e.win != "" {
			l.Window = WindowName(e.win)
		}
		if l.Until == 0 {
			l.Until = e.reset
			l.Running = e.reset == 0 || e.reset > now
		}
		end := l.Until
		if l.Running {
			end = now
		}
		if end <= from {
			continue
		}
		ac := at(e.tool, e.account)
		l.Label = ac.Label
		if l.From >= from {
			ac.Limits++
		}
		ac.LimitedFor += end - max(l.From, from)
		h.limits = append(h.limits, l)
	}
	for i := range h.accounts {
		for j := range h.accounts[i].Windows {
			w := &h.accounts[i].Windows[j]
			if w.Settled > 0 {
				w.Average = math.Round(w.Average/float64(w.Settled)*10) / 10
			}
		}
		// The windows that decide come first, the longest of them leading.
		slices.SortStableFunc(h.accounts[i].Windows, func(a, b WindowHistory) int {
			return cmp.Or(compareBool(a.Side, b.Side), cmp.Compare(b.Period.length(), a.Period.length()))
		})
	}
	// Accounts that left are listed last, and only with something to show.
	h.accounts = slices.DeleteFunc(h.accounts, func(a AccountHistory) bool { return a.Gone && len(a.Windows) == 0 && a.Limits == 0 })
	slices.SortStableFunc(h.accounts, func(a, b AccountHistory) int { return compareBool(a.Gone, b.Gone) })
	return h, nil
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	}
	return 1
}

// unobserved fills the time between the last of had and next with empty
// windows, so weeks nobody looked are seen as such.
func unobserved(had []Cycle, next Cycle, length int64) []Cycle {
	if len(had) == 0 || length == 0 {
		return nil
	}
	from := had[len(had)-1].End
	n := (next.Start - from + length/3) / length
	var out []Cycle
	for i := range min(n, 60) {
		step := (next.Start - from) / n
		out = append(out, Cycle{Start: from + i*step, End: from + (i+1)*step, Ended: cycleNone})
	}
	return out
}
