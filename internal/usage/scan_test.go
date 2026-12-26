package usage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type logs struct {
	t    *testing.T
	home string
	s    *Store
	now  time.Time
}

func newLogs(t *testing.T) *logs {
	return &logs{t: t, home: t.TempDir(), s: openStore(t), now: start.Add(2 * day)}
}

func (l *logs) path(rel string) string { return filepath.Join(l.home, filepath.FromSlash(rel)) }

func (l *logs) write(rel string, lines ...string) {
	l.t.Helper()
	path := l.path(rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		l.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o600); err != nil {
		l.t.Fatal(err)
	}
}

func (l *logs) append(rel, text string) {
	l.t.Helper()
	f, err := os.OpenFile(l.path(rel), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		l.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		l.t.Fatal(err)
	}
}

func (l *logs) scan(tools ...string) {
	l.t.Helper()
	if len(tools) == 0 {
		tools = []string{"claude", "codex", "kimi", "grok"}
	}
	if err := l.s.Scan(ctx, ScanOptions{Home: l.home, Tools: tools, Now: func() time.Time { return l.now }, Getenv: func(string) string { return "" }}); err != nil {
		l.t.Fatal(err)
	}
}

// sum adds up everything counted for a tool.
func (l *logs) sum(tool string) (t Tokens, requests int64) {
	l.t.Helper()
	if err := l.s.eachTokens(ctx, 0, l.now.AddDate(1, 0, 0).Unix(), func(r tokenRow) {
		if r.tool == tool {
			t.add(r.Tokens)
			requests += r.requests
		}
	}); err != nil {
		l.t.Fatal(err)
	}
	return t, requests
}

func (l *logs) expect(tool string, want Tokens, requests int64) {
	l.t.Helper()
	if got, n := l.sum(tool); got != want || n != requests {
		l.t.Errorf("%s: got %+v in %d requests, want %+v in %d", tool, got, n, want, requests)
	}
}

func addTokens(t *testing.T, s *Store, tool string, at time.Time, model, project string, tokens Tokens) {
	t.Helper()
	q := request{id: fmt.Sprint(at.UnixNano(), model, project), at: at, model: model, project: project, Tokens: tokens}
	if err := s.save(ctx, logFile{source: source{tool: tool}, key: "test"}, true, []request{q}); err != nil {
		t.Fatal(err)
	}
}

const claudeLog = ".claude/projects/-work-shop/one.jsonl"

func claudeLine(id string, at time.Time, model string, in, read, write, long, out int) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"cwd":"/work/shop/web","uuid":"u","message":{"id":%q,"model":%q,"usage":{"input_tokens":%d,"cache_read_input_tokens":%d,"cache_creation_input_tokens":%d,"cache_creation":{"ephemeral_1h_input_tokens":%d},"output_tokens":%d,"speed":"standard"}}}`+"\n",
		at.Format(time.RFC3339Nano), id, model, in, read, write, long, out)
}

func TestClaudeRequestsAreCountedOnce(t *testing.T) {
	l := newLogs(t)
	// One answer takes a line for each block; the first may be written mid-answer.
	l.write(claudeLog,
		`{"type":"user","message":{"content":"\"usage\""}}`+"\n",
		claudeLine("m1", start, "claude-opus-5", 10, 1000, 300, 200, 5),
		claudeLine("m1", start, "claude-opus-5", 10, 1000, 300, 200, 80),
		"not json \"usage\"\n",
		claudeLine("m2", start.Add(hour), "gateway/claude-opus-5.6", 1, 0, 0, 0, 1))
	// A copy of the session goes on elsewhere.
	l.write(".claude/projects/-work-shop/copy.jsonl", claudeLine("m1", start, "claude-opus-5", 10, 1000, 300, 200, 80), claudeLine("m3", start.Add(hour), "claude-opus-5", 2, 0, 0, 0, 2))
	l.scan()
	want := Tokens{Input: 13, Output: 83, CacheRead: 1000, CacheWrite: 100, CacheWriteLong: 200}
	l.expect("claude", want, 3)
	l.scan()
	l.expect("claude", want, 3)

	q := LastDays(3, l.now, time.UTC)
	q.Tools = []string{"claude"}
	r, err := l.s.Report(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	// The session was started one directory above where it is now.
	if len(r.Projects) != 1 || r.Projects[0].Name != "shop" {
		t.Errorf("projects: %+v", r.Projects)
	}
	if len(r.Models) != 2 || r.Models[0].Name != "claude-opus-5" || r.Models[1].Name != "claude-opus-5-6" {
		t.Errorf("models: %+v", r.Models)
	}
}

func TestLogsAreReadFromWhereTheyWereLeft(t *testing.T) {
	l := newLogs(t)
	l.write(claudeLog, claudeLine("m1", start, "claude-opus-5", 1, 0, 0, 0, 1))
	l.scan()
	half := claudeLine("m2", start, "claude-opus-5", 10, 0, 0, 0, 10)
	l.append(claudeLog, half[:40]) // still being written
	l.scan()
	l.expect("claude", Tokens{Input: 1, Output: 1}, 1)
	l.append(claudeLog, half[40:])
	l.scan()
	l.expect("claude", Tokens{Input: 11, Output: 11}, 2)
	var offset int64
	if err := l.s.db.QueryRow(`SELECT offset FROM logs`).Scan(&offset); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(l.path(claudeLog)); st.Size() != offset {
		t.Errorf("read up to %d of %d", offset, st.Size())
	}
	// Nothing new: nothing is opened.
	if err := os.Chmod(l.path(claudeLog), 0); err != nil {
		t.Fatal(err)
	}
	l.scan()
	if st := l.s.Status(); st.Files != 0 || st.Skipped != 0 || st.Running || st.LastAt != l.now.Unix() {
		t.Errorf("status: %+v", st)
	}
}

func TestShortenedAndReplacedLogs(t *testing.T) {
	l := newLogs(t)
	one, two, three := claudeLine("m1", start, "claude-opus-5", 1, 0, 0, 0, 1), claudeLine("m2", start, "claude-opus-5", 2, 0, 0, 0, 2), claudeLine("m3", start, "claude-opus-5", 4, 0, 0, 0, 4)
	l.write(claudeLog, one, two)
	l.scan()
	// Cut to its first line and continued: what is still there is not counted again.
	l.write(claudeLog, one)
	l.scan()
	l.expect("claude", Tokens{Input: 3, Output: 3}, 2)
	l.append(claudeLog, three)
	l.scan()
	l.expect("claude", Tokens{Input: 7, Output: 7}, 3)
	// Another file in its place, longer than what had been read.
	fresh := []string{}
	for i := range 6 {
		fresh = append(fresh, claudeLine(fmt.Sprint("n", i), start, "claude-opus-5", 10, 0, 0, 0, 0))
	}
	l.write(claudeLog, fresh...)
	l.scan()
	l.expect("claude", Tokens{Input: 67, Output: 7}, 9)
	// Moved to another name, as when a log is rotated or a session archived.
	if err := os.Rename(l.path(claudeLog), l.path(".claude/projects/-work-shop/old.jsonl")); err != nil {
		t.Fatal(err)
	}
	l.scan()
	l.expect("claude", Tokens{Input: 67, Output: 7}, 9)
	if n := count(t, l.s, `SELECT COUNT(*) FROM logs`); n != 1 {
		t.Errorf("%d logs remembered", n)
	}
}

func TestOldRequestsComeInOnlyAtFirst(t *testing.T) {
	l := newLogs(t)
	old, ancient := l.now.AddDate(0, -3, 0), l.now.AddDate(0, -20, 0)
	l.write(claudeLog, claudeLine("m0", ancient, "claude-opus-5", 100, 0, 0, 0, 0), claudeLine("m1", old, "claude-opus-5", 1, 0, 0, 0, 0))
	l.scan("claude")
	l.expect("claude", Tokens{Input: 1}, 1)
	// The next day the IDs of old requests are forgotten, and copies of them
	// must not count again.
	l.now = l.now.Add(day)
	if err := l.s.Prune(ctx, l.now); err != nil {
		t.Fatal(err)
	}
	if n := count(t, l.s, `SELECT COUNT(*) FROM seen`); n != 0 {
		t.Fatalf("%d IDs remembered", n)
	}
	l.write(".claude/projects/-work-shop/copy.jsonl", claudeLine("m1", old, "claude-opus-5", 1, 0, 0, 0, 0), claudeLine("m2", l.now, "claude-opus-5", 2, 0, 0, 0, 0))
	l.scan("claude")
	l.expect("claude", Tokens{Input: 3}, 2)
	// A tool read for the first time still brings all it has.
	l.write(".codex/sessions/2026/a.jsonl", codexHead("s1", "/work/api"), codexTurn("gpt-6-sol"), codexCount(old, [4]int{10, 0, 0, 1}, [4]int{10, 0, 0, 1}))
	l.scan("claude", "codex")
	l.expect("codex", Tokens{Input: 10, Output: 1}, 1)
	// After two months without a scan, what was added since is new however old.
	added := l.now.Add(5 * day)
	l.now = l.now.Add(80 * day)
	l.append(claudeLog, claudeLine("m3", added, "claude-opus-5", 4, 0, 0, 0, 0))
	l.scan("claude")
	l.expect("claude", Tokens{Input: 7}, 3)
}

func codexHead(id, cwd string) string {
	return fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-03-02T00:00:00Z","payload":{"id":%q,"cwd":%q}}`+"\n", id, cwd)
}

func codexTurn(model string) string {
	return fmt.Sprintf(`{"type":"turn_context","timestamp":"2026-03-02T00:00:00Z","payload":{"cwd":"/work/other","model":%q}}`+"\n", model)
}

func codexCount(at time.Time, total, last [4]int) string {
	usage := func(v [4]int) string {
		return fmt.Sprintf(`{"input_tokens":%d,"cached_input_tokens":%d,"cache_write_input_tokens":%d,"output_tokens":%d}`, v[0], v[1], v[2], v[3])
	}
	return fmt.Sprintf(`{"type":"event_msg","timestamp":%q,"payload":{"type":"token_count","info":{"total_token_usage":%s,"last_token_usage":%s}}}`+"\n", at.Format(time.RFC3339Nano), usage(total), usage(last))
}

func TestCodexTotalsBecomeRequests(t *testing.T) {
	l := newLogs(t)
	const log = ".codex/sessions/2026/03/02/rollout-a.jsonl"
	at := start
	next := func() time.Time { at = at.Add(time.Minute); return at }
	l.write(log, codexHead("s1", "/work/api"), codexHead("parent", "/work/parent"), codexTurn("gpt-6-sol"),
		`{"type":"event_msg","timestamp":"2026-03-02T00:00:30Z","payload":{"type":"token_count","info":null}}`+"\n",
		codexCount(next(), [4]int{100, 60, 10, 5}, [4]int{100, 60, 10, 5}),
		codexCount(next(), [4]int{100, 60, 10, 5}, [4]int{100, 60, 10, 5})) // only the limits changed
	l.scan()
	l.expect("codex", Tokens{Input: 30, CacheRead: 60, CacheWrite: 10, Output: 5}, 1)
	// The totals go on from what was remembered of the earlier part.
	l.append(log, codexCount(next(), [4]int{300, 200, 10, 25}, [4]int{200, 140, 0, 20}))
	l.append(log, codexCount(next(), [4]int{50, 0, 0, 1}, [4]int{50, 0, 0, 1})) // started over
	l.scan()
	l.expect("codex", Tokens{Input: 140, CacheRead: 200, CacheWrite: 10, Output: 26}, 3)
	q := LastDays(3, l.now, time.UTC)
	q.Tools = []string{"codex"}
	r, err := l.s.Report(ctx, q)
	if err != nil || len(r.Projects) != 1 || r.Projects[0].Name != "api" || r.Models[0].Name != "gpt-6-sol" {
		t.Errorf("%v %+v %+v", err, r.Projects, r.Models)
	}
}

func TestKimiAndGrokLogs(t *testing.T) {
	l := newLogs(t)
	ms := start.UnixMilli()
	record := func(ms int64, in, out int) string {
		return fmt.Sprintf(`{"type":"usage.record","time":%d,"model":"kimi-code/k9","usageScope":"turn","usage":{"inputOther":%d,"inputCacheRead":7,"inputCacheCreation":1,"output":%d}}`+"\n", ms, in, out)
	}
	l.write(".kimi-code/sessions/wd_old_name_ab12/s1/state.json", `{"cwd":"/work/garden"}`)
	l.write(".kimi-code/sessions/wd_old_name_ab12/s1/agents/main/wire.jsonl", record(ms, 10, 2), record(ms+1, 10, 2), `{"type":"step.end","usage.record":1}`+"\n")
	l.write(".kimi-code/sessions/wd_old_name_ab12/s2/agents/main/wire.jsonl", record(ms, 10, 2), record(ms+2, 5, 1)) // s2 began as a copy
	l.write(".grok/sessions/%2Fwork%2Fshop/s1/updates.jsonl",
		fmt.Sprintf(`{"method":"x","params":{"_meta":{"eventId":"e1","agentTimestampMs":%d},"update":{"sessionUpdate":"turn_completed","usage":{"modelUsage":{"grok-9-build":{"inputTokens":100,"cachedReadTokens":80,"cacheCreationTokens":0,"outputTokens":9,"modelCalls":3}}}}}}`+"\n", ms))
	l.scan()
	l.expect("kimi", Tokens{Input: 25, CacheRead: 21, CacheWrite: 3, Output: 5}, 3)
	l.expect("grok", Tokens{Input: 20, CacheRead: 80, Output: 9}, 1)
	q := LastDays(3, l.now, time.UTC)
	q.Tools = []string{"kimi", "grok"}
	r, err := l.s.Report(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, p := range r.Projects {
		names[p.Tool+"/"+p.Name] = true
	}
	for _, want := range []string{"kimi/garden", "kimi/old_name", "grok/shop"} {
		if !names[want] {
			t.Errorf("no project %s in %v", want, names)
		}
	}
	// Neither model has a public price: the tokens count, no amount is made up.
	for _, m := range r.Models {
		if m.Cost != 0 || m.Unpriced != m.Total() || m.Total() == 0 {
			t.Errorf("a price was guessed: %+v", m)
		}
	}
}

func TestLongLinesAndSmallMemory(t *testing.T) {
	l := newLogs(t)
	filler := strings.Repeat("x", longLine+10)
	l.write(claudeLog,
		`{"type":"assistant","usage":"`+filler+`"}`+"\n",
		claudeLine("m1", start, "claude-opus-5", 1, 0, 0, 0, 1),
		// Longer than the buffer, and still a request.
		strings.Replace(claudeLine("m2", start, "claude-opus-5", 2, 0, 0, 0, 2), `"uuid"`, `"text":"`+filler[:1<<20]+`","uuid"`, 1),
		claudeLine("m3", start, "claude-opus-5", 4, 0, 0, 0, 4))
	l.scan()
	l.expect("claude", Tokens{Input: 7, Output: 7}, 3)
}

func TestScanStopsAndGoesOn(t *testing.T) {
	l := newLogs(t)
	l.write(claudeLog, claudeLine("m1", start, "claude-opus-5", 1, 0, 0, 0, 1))
	l.write(".claude/projects/-work-shop/two.jsonl", claudeLine("m2", start, "claude-opus-5", 2, 0, 0, 0, 2))
	stopped, cancel := context.WithCancel(ctx)
	err := l.s.Scan(stopped, ScanOptions{Home: l.home, Tools: []string{"claude"}, Progress: func(ScanStatus) { cancel() }})
	if !errors.Is(err, context.Canceled) || l.s.Status().LastAt != 0 {
		t.Fatalf("stopped: %v %+v", err, l.s.Status())
	}
	l.expect("claude", Tokens{Input: 1, Output: 1}, 1)
	l.scan()
	l.expect("claude", Tokens{Input: 3, Output: 3}, 2)
}
