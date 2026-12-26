package usage

import (
	"bytes"
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Kinds of export.
const (
	ExportTokens = "tokens"
	ExportCycles = "cycles"
	ExportLimits = "limits"
)

// Export writes one table of the days asked for as "csv" or "json".
func (s *Store) Export(ctx context.Context, q Query, kind, format string) (string, error) {
	var head []string
	var rows [][]any
	stamp := func(unix int64) string {
		if unix == 0 {
			return ""
		}
		return time.Unix(unix, 0).In(q.Zone).Format(time.RFC3339)
	}
	switch kind {
	case ExportTokens:
		head = []string{"day", "tool", "project", "model", "input", "output", "cache_read", "cache_write", "cache_write_long", "requests", "cost_usd"}
		type key struct{ day, tool, project, model string }
		sum := map[key]*Sum{}
		if err := s.eachTokens(ctx, q.From.Unix(), q.Until.Unix(), func(r tokenRow) {
			if !slices.Contains(q.Tools, r.tool) {
				return
			}
			k := key{time.Unix(r.hour*3600, 0).In(q.Zone).Format(time.DateOnly), r.tool, r.project, r.model}
			if sum[k] == nil {
				sum[k] = &Sum{}
			}
			sum[k].take(r)
		}); err != nil {
			return "", err
		}
		keys := make([]key, 0, len(sum))
		for k := range sum {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(a, b key) int {
			return cmp.Or(cmp.Compare(a.day, b.day), cmp.Compare(a.tool, b.tool), cmp.Compare(a.project, b.project), cmp.Compare(a.model, b.model))
		})
		for _, k := range keys {
			v := sum[k]
			var amount any // empty, not zero, where there is no price
			if v.Unpriced < v.Total() {
				amount = roundCost(v.Cost)
			}
			rows = append(rows, []any{k.day, k.tool, k.project, k.model, v.Input, v.Output, v.CacheRead, v.CacheWrite, v.CacheWriteLong, v.Requests, amount})
		}
	case ExportCycles, ExportLimits:
		h, err := s.histories(ctx, q)
		if err != nil {
			return "", err
		}
		if kind == ExportLimits {
			head = []string{"from", "until", "running", "tool", "account", "account_id", "window"}
			for _, l := range slices.Backward(h.limits) {
				rows = append(rows, []any{stamp(l.From), stamp(l.Until), l.Running, l.Tool, l.Label, l.Account, l.Window})
			}
			break
		}
		head = []string{"tool", "account", "account_id", "plan", "window", "start", "end", "used_pct", "ended", "unsure", "limits", "switches"}
		for _, a := range h.accounts {
			for _, w := range a.Windows {
				for _, c := range w.Cycles {
					if c.Ended != cycleNone {
						rows = append(rows, []any{a.Tool, a.Label, a.ID, a.Plan, w.Name, stamp(c.Start), stamp(c.End), c.Used, c.Ended, c.Unsure, c.Limits, c.Switches})
					}
				}
			}
		}
	default:
		return "", fmt.Errorf("不能导出 %q，可选 %s、%s、%s", kind, ExportTokens, ExportCycles, ExportLimits)
	}
	switch format {
	case "csv":
		return writeCSV(head, rows)
	case "json":
		list := make([]map[string]any, len(rows))
		for i, row := range rows {
			list[i] = map[string]any{}
			for j, name := range head {
				list[i][name] = row[j]
			}
		}
		b, err := json.MarshalIndent(list, "", "  ")
		return string(b) + "\n", err
	}
	return "", fmt.Errorf("不能导出成 %q，可选 csv、json", format)
}

func writeCSV(head []string, rows [][]any) (string, error) {
	var b bytes.Buffer
	w := csv.NewWriter(&b)
	_ = w.Write(head)
	for _, row := range rows {
		cells := make([]string, len(row))
		for i, v := range row {
			switch v := v.(type) {
			case nil:
			case float64:
				cells[i] = strconv.FormatFloat(v, 'f', -1, 64)
			case string:
				// A folder can be named like a formula; a spreadsheet would run it.
				if v != "" && strings.ContainsRune("=+-@\t\r", rune(v[0])) {
					v = "'" + v
				}
				cells[i] = v
			default:
				cells[i] = fmt.Sprint(v)
			}
		}
		_ = w.Write(cells)
	}
	w.Flush()
	return b.String(), w.Error()
}
