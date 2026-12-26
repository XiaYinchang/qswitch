package usage

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Finding is something the numbers say that is worth acting on.
type Finding struct {
	Kind    string `json:"kind"`
	Tone    string `json:"tone,omitempty"` // warn when work was held up
	Tool    string `json:"tool"`
	Account string `json:"account,omitempty"`
	Text    string `json:"text"`
}

const (
	lowUse     = 20.0 // percent of a window that counts as hardly used
	lowWeeks   = 3    // in a row before it is worth saying
	lowMonths  = 2
	spareWeeks = 4    // compared before an account is called one too many
	spareRoom  = 90.0 // percent the remaining accounts may be filled to
)

func findings(q Query, h history) []Finding {
	out := []Finding{}
	for _, tool := range q.Tools {
		var enrolled []AccountHistory
		for _, a := range h.accounts {
			if a.Tool == tool && !a.Gone {
				enrolled = append(enrolled, a)
			}
		}
		out = append(out, allLimited(q, tool, enrolled, h.limits)...)
		out = append(out, spareAccount(tool, enrolled)...)
		for _, a := range enrolled {
			out = append(out, hardlyUsed(a)...)
		}
		out = append(out, sameDay(q, tool, enrolled, h.limits)...)
		out = append(out, busyHours(q, tool, h.limits)...)
	}
	slices.SortStableFunc(out, func(a, b Finding) int { return compareBool(a.Tone == "", b.Tone == "") })
	return out
}

// lately returns the last settled windows, newest first, as far back as they
// are complete: a stretch nobody observed could hold anything.
func lately(w WindowHistory) []float64 {
	var out []float64
	for _, c := range slices.Backward(w.Cycles) {
		if c.Ended == cycleOpen {
			continue
		}
		if c.Ended == cycleNone || c.Unsure {
			break
		}
		out = append(out, c.Used)
	}
	return out
}

func mean(v []float64) float64 {
	var sum float64
	for _, x := range v {
		sum += x
	}
	return sum / float64(max(len(v), 1))
}

// hardlyUsed holds for an account when each of its long windows stayed nearly
// empty: one busy model group is a use of the subscription.
func hardlyUsed(a AccountHistory) []Finding {
	runs, unit, average := 0, "", 0.0
	for _, w := range a.Windows {
		if w.Side || w.Period != Week && w.Period != Month {
			continue
		}
		used := lately(w)
		if i := slices.IndexFunc(used, func(v float64) bool { return v >= lowUse }); i >= 0 {
			used = used[:i]
		}
		need, name := lowWeeks, "周"
		if w.Period == Month {
			need, name = lowMonths, "个月"
		}
		if len(used) < need {
			return nil
		}
		// Weeks come last and say more than months.
		runs, unit, average = len(used), name, mean(used)
	}
	if runs == 0 {
		return nil
	}
	return []Finding{{Kind: "low", Tool: a.Tool, Account: a.ID,
		Text: fmt.Sprintf("%s 的 %s 连续 %d %s用不到 %d%%，平均 %d%%", ToolName(a.Tool), a.Label, runs, unit, int(lowUse), int(average))}}
}

// spareAccount compares accounts of the same plan: when even the busiest week
// of each of them, taken together, fits into one account fewer, one is spare.
func spareAccount(tool string, accounts []AccountHistory) []Finding {
	if len(accounts) < 2 {
		return nil
	}
	weekly := func(w WindowHistory) bool { return !w.Side && w.Period == Week }
	busiest := 0.0
	for _, a := range accounts {
		i := slices.IndexFunc(a.Windows, weekly)
		// No week to compare, or several that cannot be added up.
		if a.Plan != accounts[0].Plan || i < 0 || slices.ContainsFunc(a.Windows[i+1:], weekly) {
			return nil
		}
		used := lately(a.Windows[i])
		if len(used) < spareWeeks {
			return nil
		}
		busiest += slices.Max(used[:spareWeeks])
	}
	rest := len(accounts) - 1
	if busiest > float64(rest)*spareRoom {
		return nil
	}
	return []Finding{{Kind: "spare", Tool: tool,
		Text: fmt.Sprintf("%s 的 %d 个号近 %d 周各自最忙的一周加起来只有 %d%%，%d 个号就够", ToolName(tool), len(accounts), spareWeeks, int(busiest), rest)}}
}

// sameDay tells on which days every account ran out.
func sameDay(q Query, tool string, accounts []AccountHistory, limits []Limit) []Finding {
	if len(accounts) < 2 {
		return nil
	}
	days := map[string]map[string]bool{}
	for _, l := range limits {
		if l.Tool == tool && l.From >= q.From.Unix() {
			d := time.Unix(l.From, 0).In(q.Zone).Format(time.DateOnly)
			if days[d] == nil {
				days[d] = map[string]bool{}
			}
			days[d][l.Account] = true
		}
	}
	last, times := "", 0
	for day, hit := range days {
		if !slices.ContainsFunc(accounts, func(a AccountHistory) bool { return !hit[a.ID] }) {
			times++
			last = max(last, day)
		}
	}
	if times == 0 {
		return nil
	}
	day, _ := time.Parse(time.DateOnly, last)
	text := fmt.Sprintf("%s 的 %d 个号在 %s同一天用满", ToolName(tool), len(accounts), day.Format("1 月 2 日"))
	if times > 1 {
		text += fmt.Sprintf("，这样的日子共 %d 天", times)
	}
	return []Finding{{Kind: "same-day", Tool: tool, Text: text}}
}

// allLimited adds up the time during which no account could be used.
func allLimited(q Query, tool string, accounts []AccountHistory, limits []Limit) []Finding {
	if len(accounts) == 0 {
		return nil
	}
	type edge struct {
		at      int64
		account string
		open    bool
	}
	running := map[string]int{}
	for _, a := range accounts {
		running[a.ID] = 0
	}
	var edges []edge
	for _, l := range limits {
		if _, ok := running[l.Account]; !ok || l.Tool != tool {
			continue
		}
		end := l.Until
		if l.Running {
			end = q.Now.Unix()
		}
		edges = append(edges, edge{max(l.From, q.From.Unix()), l.Account, true}, edge{end, l.Account, false})
	}
	// One that ends as another begins leaves no gap between them.
	slices.SortFunc(edges, func(a, b edge) int { return cmp.Or(cmp.Compare(a.at, b.at), compareBool(!a.open, !b.open)) })
	var total, longest, longestAt, since int64
	limited := 0
	for _, e := range edges {
		if e.open {
			if running[e.account]++; running[e.account] == 1 {
				if limited++; limited == len(accounts) {
					since = e.at
				}
			}
			continue
		}
		if running[e.account]--; running[e.account] == 0 {
			if limited == len(accounts) {
				total += e.at - since
				if e.at-since > longest {
					longest, longestAt = e.at-since, since
				}
			}
			limited--
		}
	}
	if total < 3600 {
		return nil
	}
	who := "唯一的号"
	if len(accounts) > 1 {
		who = fmt.Sprintf("%d 个号同时", len(accounts))
	}
	text := fmt.Sprintf("%s %s用尽共 %s", ToolName(tool), who, span(time.Duration(total)*time.Second))
	if longest < total {
		text += fmt.Sprintf("，最长一次从 %s起 %s", time.Unix(longestAt, 0).In(q.Zone).Format("1 月 2 日 15:04 "), span(time.Duration(longest)*time.Second))
	}
	return []Finding{{Kind: "blocked", Tone: "warn", Tool: tool, Text: text}}
}

// busyHours names the four hours of the day in which most limits were hit.
func busyHours(q Query, tool string, limits []Limit) []Finding {
	const wide = 4
	var hours [24]int
	all := 0
	for _, l := range limits {
		if l.Tool == tool && l.From >= q.From.Unix() {
			hours[time.Unix(l.From, 0).In(q.Zone).Hour()]++
			all++
		}
	}
	best, at := 0, 0
	for h := range 24 {
		n := 0
		for i := range wide {
			n += hours[(h+i)%24]
		}
		if n > best {
			best, at = n, h
		}
	}
	if all < 5 || best*10 < all*6 {
		return nil
	}
	return []Finding{{Kind: "hours", Tool: tool, Text: fmt.Sprintf("%s 多在 %d–%d 点撞限额，%d 次里有 %d 次", ToolName(tool), at, (at+wide-1)%24+1, all, best)}}
}

// DayLine is one tool on one day, for the review in Deck.
type DayLine struct {
	Title, Detail string
	At            time.Time
}

// DayLines tells what was used on each day between from and until, which are
// midnights of the reader. At most limit lines: when there is no room for each
// tool to have its own, the tools of a day share one.
func (s *Store) DayLines(ctx context.Context, from, until time.Time, tools []string, limit int) ([]DayLine, error) {
	type key struct {
		day  int64
		tool string
	}
	type did struct {
		Sum
		projects map[string]bool
		switches int
		last     int64
	}
	lines := map[key]*did{}
	at := func(ts int64, tool string) *did {
		k := key{(ts - from.Unix()) / 86400, tool}
		if lines[k] == nil {
			lines[k] = &did{projects: map[string]bool{}}
		}
		lines[k].last = max(lines[k].last, ts)
		return lines[k]
	}
	if err := s.eachTokens(ctx, from.Unix(), until.Unix(), func(r tokenRow) {
		if slices.Contains(tools, r.tool) {
			d := at(r.hour*3600, r.tool)
			d.take(r)
			d.projects[r.project] = true
		}
	}); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT tool,ts FROM events WHERE kind='switch' AND ts>=? AND ts<?`, from.Unix(), until.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var tool string
		var ts int64
		if err := rows.Scan(&tool, &ts); err != nil {
			return nil, err
		}
		if slices.Contains(tools, tool) {
			at(ts, tool).switches++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	keys := make([]key, 0, len(lines))
	for k := range lines {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b key) int {
		return cmp.Or(cmp.Compare(a.day, b.day), cmp.Compare(lines[b].Cost, lines[a].Cost), cmp.Compare(lines[b].Total(), lines[a].Total()), cmp.Compare(a.tool, b.tool))
	})
	var out []DayLine
	share := len(keys) > limit
	for i := 0; i < len(keys); {
		day, names := did{projects: map[string]bool{}}, []string{}
		first := keys[i].day
		for ; i < len(keys) && keys[i].day == first && (share || len(names) == 0); i++ {
			d := lines[keys[i]]
			names = append(names, ToolName(keys[i].tool))
			day.Tokens.add(d.Tokens)
			day.Cost += d.Cost
			day.Unpriced += d.Unpriced
			day.switches += d.switches
			day.last = max(day.last, d.last)
			for p := range d.projects {
				day.projects[p] = true
			}
		}
		var detail []string
		if day.Total() > 0 {
			detail = append(detail, day.amount(), fmt.Sprintf("%d 个项目", len(day.projects)))
		}
		if day.switches > 0 {
			detail = append(detail, fmt.Sprintf("切号 %d 次", day.switches))
		}
		out = append(out, DayLine{Title: "用 " + strings.Join(names, "、"), Detail: strings.Join(detail, "，"), At: time.Unix(day.last, 0)})
	}
	return out, nil
}
