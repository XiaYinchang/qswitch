package app

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"qswitch/internal/adapter"
	"qswitch/internal/livefile"
	"qswitch/internal/quota"
	"qswitch/internal/state"
	"qswitch/internal/usage"
)

const (
	usageFirstScan = time.Minute // the start of the daemon belongs to the accounts
	usageScanEvery = time.Hour
	// usageFresh is how old the numbers may be before a reader has them brought
	// up to date in the background.
	usageFresh = 5 * time.Minute
)

// usageState is the usage history. It is opened when first needed, and nothing
// that goes wrong with it is more than a line in the log.
type usageState struct {
	mu     sync.Mutex
	store  *usage.Store
	closed bool
	told   string
	// wanted asks RunUsage to read the logs now.
	wanted chan struct{}
}

func (a *App) usageStore() (*usage.Store, error) {
	a.usage.mu.Lock()
	defer a.usage.mu.Unlock()
	switch {
	case a.usage.store != nil:
		return a.usage.store, nil
	case a.usage.closed || a.DataDir == "":
		return nil, errors.New("usage history is not available")
	}
	store, err := usage.Open(filepath.Join(a.DataDir, usage.FileName))
	if err != nil {
		return nil, err
	}
	a.usage.store = store
	return store, nil
}

func (a *App) closeUsage() {
	a.usage.mu.Lock()
	defer a.usage.mu.Unlock()
	a.usage.closed = true
	if a.usage.store != nil {
		_ = a.usage.store.Close()
		a.usage.store = nil
	}
}

// logUsage writes a failure once, not at every observation it repeats at.
func (a *App) logUsage(err error) {
	if err == nil || errors.Is(err, context.Canceled) || a.Log == nil {
		return
	}
	a.usage.mu.Lock()
	again := a.usage.told == err.Error()
	a.usage.told = err.Error()
	a.usage.mu.Unlock()
	if !again {
		a.Log("usage history: %v", err)
	}
}

func (a *App) withUsage(fn func(*usage.Store) error) {
	store, err := a.usageStore()
	if err == nil {
		err = fn(store)
	}
	a.logUsage(err)
}

// observeQuota adds a confirmed answer to the history, once the answer itself
// has been stored for switching to go by.
func (a *App) observeQuota(tool adapter.Tool, id string, r quota.Result, at time.Time) {
	switch r.Class {
	case quota.OK, quota.Soft, quota.Exhausted:
	default:
		return
	}
	o := usage.Observation{Tool: string(tool), Account: id, At: at, Exhausted: r.Class == quota.Exhausted, ResetsAt: r.ResetsAt}
	for _, b := range r.Buckets {
		switch b.Class {
		case quota.WindowDisabled, quota.Unknown, quota.Expired:
			continue
		}
		o.Windows = append(o.Windows, usage.Window{ID: b.ID, Used: b.UsedPct, ResetsAt: b.ResetsAt})
	}
	a.withUsage(func(s *usage.Store) error { return s.Observe(context.Background(), o) })
}

// observeLocalQuota does the same with a line of a client's log.
func (a *App) observeLocalQuota(tool adapter.Tool, id string, r quota.Result) {
	if tool == adapter.Codex {
		// Its log does not name the windows the way the provider's answer does.
		// That it ran out is certain; the numbers follow with the next answer.
		r.Buckets = nil
	}
	at := a.now()
	if r.Timestamped && r.ObservedAt.Before(at) {
		at = r.ObservedAt
	}
	a.observeQuota(tool, id, r, at)
}

// switchReason tells a queued switch from one the owner asked for.
func (a *App) switchReason(tool adapter.Tool, from, to string) string {
	if p, err := a.State.GetPending(string(tool)); err == nil && p.FromID == from && p.ToID == to && p.Reason != "" {
		return p.Reason
	}
	return usage.SwitchManual
}

func (a *App) recordSwitch(tool adapter.Tool, from, to, reason string) {
	if from == "" || to == "" || from == to {
		return
	}
	a.withUsage(func(s *usage.Store) error {
		return s.Switched(context.Background(), string(tool), from, to, reason, a.now())
	})
}

// pastLimits reads from the log of queries, which goes back 30 days, when
// accounts were used up before the usage history existed.
func (a *App) pastLimits() ([]usage.PastLimit, error) {
	var out []usage.PastLimit
	running := false
	var tool, id string
	err := a.State.EachConfirmedQuota(func(t, i string, p state.QuotaObservation) {
		if t != tool || i != id {
			tool, id, running = t, i, false
		}
		exhausted := quota.Class(p.Class) == quota.Exhausted
		switch {
		case exhausted && !running:
			out = append(out, usage.PastLimit{Tool: t, Account: i, From: p.Ts})
		case !exhausted && running:
			out[len(out)-1].Until = p.Ts
		}
		running = exhausted
	})
	if err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].Until > 0 {
			continue
		}
		if ac, err := a.State.GetAccount(out[i].Tool, out[i].Account); err == nil {
			out[i].ResetsAt = ac.LastResetsAt
		}
		if out[i].ResetsAt <= out[i].From {
			out[i].Until = out[i].From + 1 // nothing says when it was over
		}
	}
	return out, nil
}

// RunUsage keeps the token counts up to date: shortly after the start, every
// hour, and when somebody looks at them. It reads what was added to the logs
// at a fraction of the speed it could.
func (a *App) RunUsage(ctx context.Context) {
	a.withUsage(func(s *usage.Store) error { return s.ImportLimits(ctx, a.pastLimits) })
	timer := time.NewTimer(usageFirstScan)
	defer timer.Stop()
	var pruned time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.usage.wanted:
		case <-timer.C:
		}
		if err := a.scanUsage(ctx, true, nil); !errors.Is(err, livefile.ErrLocked) {
			a.logUsage(err)
		}
		if time.Since(pruned) >= 24*time.Hour {
			pruned = time.Now()
			a.withUsage(func(s *usage.Store) error { return s.Prune(ctx, a.now()) })
		}
		timer.Reset(usageScanEvery)
	}
}

func (a *App) usageTools() []string {
	var out []string
	for _, t := range a.ManagedTools() {
		out = append(out, string(t))
	}
	return out
}

func (a *App) scanUsage(ctx context.Context, gentle bool, progress func(usage.ScanStatus)) error {
	store, err := a.usageStore()
	if err != nil {
		return err
	}
	lock, err := livefile.TryAcquire(filepath.Join(a.DataDir, "locks", "usage-scan.lock"))
	if err != nil {
		return err // livefile.ErrLocked: another qswitch is at it
	}
	defer lock.Close()
	return store.Scan(ctx, usage.ScanOptions{Home: a.UserHome, Tools: a.usageTools(), Gentle: gentle, Progress: progress, Now: a.now})
}

// ScanUsage reads the logs at full speed, for a command somebody waits for.
func (a *App) ScanUsage(ctx context.Context, progress func(usage.ScanStatus)) error {
	return a.scanUsage(ctx, false, progress)
}

// refreshUsage has old numbers brought up to date without waiting for it.
func (a *App) refreshUsage(store *usage.Store) {
	if a.now().Sub(time.Unix(store.Status().LastAt, 0)) < usageFresh {
		return
	}
	select {
	case a.usage.wanted <- struct{}{}:
	default:
	}
}

func (a *App) usageQuery(days int, zone *time.Location) (usage.Query, error) {
	q := usage.LastDays(days, a.now(), zone)
	q.Tools = a.usageTools()
	accounts, err := a.State.ListAccounts("")
	if err != nil {
		return q, err
	}
	live := map[string]string{}
	for _, t := range q.Tools {
		if p, err := a.State.GetPointer(t); err == nil {
			live[t] = p.StableID
		}
	}
	for _, ac := range accounts {
		if !strings.HasPrefix(ac.StableID, "desktop:") {
			q.Accounts = append(q.Accounts, usage.Account{Tool: ac.Tool, ID: ac.StableID, Label: accountLabel(ac),
				Plan: quota.DisplayPlan(ac.Tool, ac.PlanHint), Live: live[ac.Tool] == ac.StableID})
		}
	}
	return q, nil
}

// Now is the clock everything here goes by.
func (a *App) Now() time.Time { return a.now() }

// Usage reports on the last days, today included, as counted in zone.
func (a *App) Usage(ctx context.Context, days int, zone *time.Location) (usage.Report, error) {
	store, err := a.usageStore()
	if err != nil {
		return usage.Report{}, err
	}
	q, err := a.usageQuery(days, zone)
	if err != nil {
		return usage.Report{}, err
	}
	a.refreshUsage(store)
	return store.Report(ctx, q)
}

// ExportUsage writes one table of the same days as csv or json.
func (a *App) ExportUsage(ctx context.Context, days int, zone *time.Location, kind, format string) (string, error) {
	store, err := a.usageStore()
	if err != nil {
		return "", err
	}
	q, err := a.usageQuery(days, zone)
	if err != nil {
		return "", err
	}
	return store.Export(ctx, q, kind, format)
}

// UsageDays tells what was used on this machine on each day between two
// midnights, for the review in Deck.
func (a *App) UsageDays(ctx context.Context, from, until time.Time, limit int) ([]usage.DayLine, error) {
	store, err := a.usageStore()
	if err != nil {
		return nil, err
	}
	a.refreshUsage(store)
	return store.DayLines(ctx, from, until, a.usageTools(), limit)
}
