package web

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"qswitch/internal/deckkit"
)

const usageMostDays = 400 // a little more than is kept

// usageRange reads how many days are asked for and in whose time zone.
func usageRange(w http.ResponseWriter, r *http.Request) (days int, zone *time.Location, ok bool) {
	days, zone = 30, time.Local
	if v := r.URL.Query().Get("days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > usageMostDays {
			writeErr(w, http.StatusBadRequest, "days 要在 1 到 400 之间")
			return 0, nil, false
		}
		days = n
	}
	if v := r.URL.Query().Get("tz"); v != "" {
		z, err := time.LoadLocation(v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "不认识的时区")
			return 0, nil, false
		}
		zone = z
	}
	return days, zone, true
}

func (s *Server) getUsage(w http.ResponseWriter, r *http.Request) {
	days, zone, ok := usageRange(w, r)
	if !ok {
		return
	}
	report, err := s.App.Usage(r.Context(), days, zone)
	if err != nil {
		s.logf("usage: %v", err)
		writeErr(w, http.StatusInternalServerError, "用量历史暂时读不出来，详见这台机器的 qswitchd 日志")
		return
	}
	writeJSON(w, http.StatusOK, report)
}

// getUsageExport answers with JSON around the file: the page asks with the
// header that names the instance, which a plain download link cannot send.
func (s *Server) getUsageExport(w http.ResponseWriter, r *http.Request) {
	days, zone, ok := usageRange(w, r)
	if !ok {
		return
	}
	kind, format := r.URL.Query().Get("kind"), r.URL.Query().Get("format")
	text, err := s.App.ExportUsage(r.Context(), days, zone, kind, format)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	name := "qswitch-" + kind + "-" + s.App.Now().In(zone).Format("20060102") + "." + format
	writeJSON(w, http.StatusOK, map[string]string{"name": name, "text": text})
}

// deckDays tells Deck what was used on this machine on each day. The logs of
// the other machines stay there, and asking them would keep Deck waiting.
func (s *Server) deckDays(ctx context.Context, from, until time.Time) ([]deckkit.Hit, error) {
	lines, err := s.App.UsageDays(ctx, from, until, deckkit.MaxDays)
	if err != nil {
		return nil, err
	}
	page := s.deckPage(s.App.Instance().ID, "usage", "")
	hits := make([]deckkit.Hit, 0, len(lines))
	for _, l := range lines {
		hits = append(hits, deckkit.Hit{Title: l.Title, Detail: l.Detail, Kind: "用量", URL: page, At: l.At.Unix()})
	}
	return hits, nil
}
