package usage

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Tokens of one or more requests. Input is what was neither read from nor
// written to the cache; Output includes reasoning.
type Tokens struct {
	Input          int64 `json:"input"`
	Output         int64 `json:"output"`
	CacheRead      int64 `json:"cache_read"`
	CacheWrite     int64 `json:"cache_write"`      // kept for minutes
	CacheWriteLong int64 `json:"cache_write_long"` // kept for an hour
}

func (t Tokens) total() int64 {
	return t.Input + t.Output + t.CacheRead + t.CacheWrite + t.CacheWriteLong
}

func (t Tokens) prompt() int64 { return t.total() - t.Output }

func (t *Tokens) add(o Tokens) {
	t.Input += o.Input
	t.Output += o.Output
	t.CacheRead += o.CacheRead
	t.CacheWrite += o.CacheWrite
	t.CacheWriteLong += o.CacheWriteLong
}

// request is one counted answer of a model.
type request struct {
	id      string // the same wherever a log repeats it
	at      time.Time
	model   string
	project string
	ctx     int
	fast    bool
	Tokens
}

// logState is what has to be remembered of a log between two readings.
type logState struct {
	Project string `json:"project,omitempty"`
	Session string `json:"session,omitempty"`
	Model   string `json:"model,omitempty"`
	Fast    bool   `json:"fast,omitempty"`
	// Codex reports running totals: input, cached, written, output.
	Totals *[4]int64 `json:"totals,omitempty"`
}

// source is where one tool keeps its session logs, and how to read them.
type source struct {
	tool  string
	home  string
	root  string
	match func(rel string) bool
	// A line is only decoded when it contains one of these.
	marks [][]byte
	read  func(s source, rel string, line []byte, st *logState) (request, bool)
}

func marks(words ...string) [][]byte {
	out := make([][]byte, len(words))
	for i, w := range words {
		out[i] = []byte(w)
	}
	return out
}

func (s source) wants(line []byte) bool {
	for _, m := range s.marks {
		if bytes.Contains(line, m) {
			return true
		}
	}
	return false
}

// sources lists the logs of the given tools under home. getenv finds the
// directories the official clients can be pointed at.
func sources(home string, tools []string, getenv func(string) string) []source {
	jsonl := func(rel string) bool { return strings.HasSuffix(rel, ".jsonl") }
	var out []source
	add := func(s source, roots ...string) {
		seen := map[string]bool{"": true}
		for _, root := range roots {
			if !seen[root] {
				seen[root] = true
				s.home, s.root = home, root
				out = append(out, s)
			}
		}
	}
	under := func(dir string, rest ...string) string {
		if dir = strings.TrimSpace(dir); dir == "" {
			return ""
		}
		return filepath.Clean(filepath.Join(append([]string{dir}, rest...)...))
	}
	for _, tool := range tools {
		switch tool {
		case "claude":
			add(source{tool: tool, match: jsonl, marks: marks(`"usage"`), read: readClaude},
				under(getenv("CLAUDE_CONFIG_DIR"), "projects"), under(home, ".claude", "projects"), under(home, ".config", "claude", "projects"))
		case "codex":
			dir := getenv("CODEX_HOME")
			if dir == "" {
				dir = under(home, ".codex")
			}
			add(source{tool: tool, match: jsonl, marks: marks(`"token_count"`, `"turn_context"`, `"session_meta"`), read: readCodex},
				under(dir, "sessions"), under(dir, "archived_sessions"))
		case "kimi":
			dir := getenv("KIMI_CODE_HOME")
			if dir == "" {
				dir = under(home, ".kimi-code")
			}
			add(source{tool: tool, marks: marks(`"usage.record"`), read: readKimi, match: func(rel string) bool { return filepath.Base(rel) == "wire.jsonl" }},
				under(dir, "sessions"))
		case "grok":
			dir := getenv("GROK_HOME")
			if dir == "" {
				dir = under(home, ".grok")
			}
			add(source{tool: tool, marks: marks(`"modelUsage"`), read: readGrok, match: func(rel string) bool { return filepath.Base(rel) == "updates.jsonl" }},
				under(dir, "sessions"))
		}
	}
	return out
}

// --- Claude Code ----------------------------------------------------------------

func readClaude(s source, rel string, line []byte, st *logState) (request, bool) {
	var l struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		CWD       string    `json:"cwd"`
		UUID      string    `json:"uuid"`
		Message   struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage *struct {
				Input      int64  `json:"input_tokens"`
				Output     int64  `json:"output_tokens"`
				CacheRead  int64  `json:"cache_read_input_tokens"`
				CacheWrite int64  `json:"cache_creation_input_tokens"`
				Speed      string `json:"speed"`
				Creation   struct {
					Long int64 `json:"ephemeral_1h_input_tokens"`
				} `json:"cache_creation"`
			} `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &l) != nil || l.Type != "assistant" || l.Message.Usage == nil || l.Timestamp.IsZero() {
		return request{}, false
	}
	if st.Project == "" && l.CWD != "" {
		st.Project = s.claudeProject(rel, l.CWD)
	}
	u := l.Message.Usage
	long := min(u.Creation.Long, u.CacheWrite)
	r := request{id: l.Message.ID, at: l.Timestamp, model: l.Message.Model, project: st.Project, fast: u.Speed == "fast",
		Tokens: Tokens{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite - long, CacheWriteLong: long}}
	if r.id == "" {
		r.id = l.UUID
	}
	r.ctx = contextClass(r.prompt())
	return r, r.id != ""
}

// claudeProject names the directory a session was started in. The log only has
// the directory of the moment, which moves with cd; the folder of the log is
// the first one with everything but letters and digits turned into dashes.
func (s source) claudeProject(rel, cwd string) string {
	folder, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	for dir := cwd; dir != ""; {
		if claudeFolder(dir) == folder {
			return s.projectName(dir)
		}
		i := strings.LastIndexAny(dir, `/\`)
		if i < 0 {
			break
		}
		dir = dir[:i]
	}
	return s.projectName(cwd)
}

func claudeFolder(dir string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, dir)
}

// projectName is the last part of a path: enough to tell projects apart, and
// nothing about where they are kept. Work trees made by the clients count
// toward the project they belong to.
func (s source) projectName(dir string) string {
	slashed := func(p string) string { return strings.TrimRight(strings.ReplaceAll(p, `\`, "/"), "/") }
	dir = slashed(dir)
	for _, mark := range []string{"/.claude/worktrees/", "/.worktrees/"} {
		if i := strings.Index(dir, mark); i > 0 {
			dir = dir[:i]
		}
	}
	if dir == slashed(s.home) {
		return "~"
	}
	return dir[strings.LastIndexByte(dir, '/')+1:]
}

// --- Codex ------------------------------------------------------------------------

type codexTokens struct {
	Input      int64 `json:"input_tokens"` // includes the two below
	Cached     int64 `json:"cached_input_tokens"`
	CacheWrite int64 `json:"cache_write_input_tokens"`
	Output     int64 `json:"output_tokens"`
}

func (t codexTokens) fields() [4]int64 { return [4]int64{t.Input, t.Cached, t.CacheWrite, t.Output} }

func readCodex(s source, _ string, line []byte, st *logState) (request, bool) {
	var l struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Payload   struct {
			Type  string `json:"type"`
			ID    string `json:"id"`
			CWD   string `json:"cwd"`
			Model string `json:"model"`
			Info  *struct {
				Total codexTokens `json:"total_token_usage"`
				Last  codexTokens `json:"last_token_usage"`
			} `json:"info"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &l) != nil {
		return request{}, false
	}
	p := l.Payload
	switch l.Type {
	case "session_meta":
		// A forked session copies the header of the one it came from; its own is first.
		if st.Session == "" {
			st.Session = p.ID
			if p.CWD != "" {
				st.Project = s.projectName(p.CWD)
			}
		}
		return request{}, false
	case "turn_context":
		if p.Model != "" {
			st.Model = p.Model
		}
		if st.Project == "" && p.CWD != "" {
			st.Project = s.projectName(p.CWD)
		}
		return request{}, false
	}
	if p.Type != "token_count" || p.Info == nil || l.Timestamp.IsZero() {
		return request{}, false
	}
	// The event also comes when only the limits changed, with the same totals.
	now, before := p.Info.Total.fields(), [4]int64{}
	if st.Totals != nil {
		before = *st.Totals
	}
	if now == before {
		return request{}, false
	}
	st.Totals = &now
	var used [4]int64
	for i := range now {
		if used[i] = now[i] - before[i]; used[i] < 0 {
			used = p.Info.Last.fields() // the totals started again
			break
		}
	}
	t := Tokens{Input: max(used[0]-used[1]-used[2], 0), CacheRead: used[1], CacheWrite: used[2], Output: used[3]}
	return request{id: st.Session + "|" + l.Timestamp.Format(time.RFC3339Nano), at: l.Timestamp, model: st.Model, project: st.Project,
		ctx: contextClass(p.Info.Last.Input), Tokens: t}, true
}

// --- Kimi Code ----------------------------------------------------------------------

func readKimi(s source, rel string, line []byte, st *logState) (request, bool) {
	var l struct {
		Type  string `json:"type"`
		Time  int64  `json:"time"`
		Model string `json:"model"`
		Usage *struct {
			Input      int64 `json:"inputOther"`
			CacheRead  int64 `json:"inputCacheRead"`
			CacheWrite int64 `json:"inputCacheCreation"`
			Output     int64 `json:"output"`
		} `json:"usage"`
	}
	if json.Unmarshal(line, &l) != nil || l.Type != "usage.record" || l.Usage == nil || l.Time <= 0 {
		return request{}, false
	}
	if st.Project == "" {
		st.Project = s.kimiProject(rel)
	}
	u := l.Usage
	t := Tokens{Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite}
	// Without an ID of its own, a record is known by its millisecond and sizes.
	id, _ := json.Marshal([]any{l.Time, l.Model, t})
	return request{id: string(id), at: time.UnixMilli(l.Time), model: l.Model, project: st.Project, ctx: contextClass(t.prompt()), Tokens: t}, true
}

// kimiProject reads the directory from the state next to the session, or takes
// the name out of its folder, wd_<name>_<hash>.
func (s source) kimiProject(rel string) string {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 2 {
		return ""
	}
	path := filepath.Join(s.root, parts[0], parts[1], "state.json")
	if st, err := os.Stat(path); err == nil && st.Size() < 1<<20 {
		var state struct {
			CWD string `json:"cwd"`
		}
		if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &state) == nil && state.CWD != "" {
			return s.projectName(state.CWD)
		}
	}
	name := strings.TrimPrefix(parts[0], "wd_")
	if i := strings.LastIndexByte(name, '_'); i > 0 {
		name = name[:i]
	}
	return name
}

// --- Grok CLI -------------------------------------------------------------------------

func readGrok(s source, rel string, line []byte, st *logState) (request, bool) {
	var l struct {
		Params struct {
			Meta struct {
				Event string `json:"eventId"`
				At    int64  `json:"agentTimestampMs"`
			} `json:"_meta"`
			Update struct {
				Kind  string `json:"sessionUpdate"`
				Usage struct {
					Models map[string]struct {
						Input      int64 `json:"inputTokens"` // includes the two below
						CacheRead  int64 `json:"cachedReadTokens"`
						CacheWrite int64 `json:"cacheCreationTokens"`
						Output     int64 `json:"outputTokens"`
						Calls      int64 `json:"modelCalls"`
					} `json:"modelUsage"`
				} `json:"usage"`
			} `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &l) != nil || l.Params.Update.Kind != "turn_completed" || l.Params.Meta.At <= 0 || l.Params.Meta.Event == "" {
		return request{}, false
	}
	if st.Project == "" {
		folder, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		if dir, err := url.PathUnescape(folder); err == nil {
			folder = dir
		}
		st.Project = s.projectName(folder)
	}
	// A turn is reported as a whole. It has used one model in every log seen; a
	// second one would be counted under the name of the larger.
	r := request{id: l.Params.Meta.Event, at: time.UnixMilli(l.Params.Meta.At), project: st.Project}
	var most, calls int64
	for name, u := range l.Params.Update.Usage.Models {
		t := Tokens{Input: max(u.Input-u.CacheRead-u.CacheWrite, 0), CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, Output: u.Output}
		r.add(t)
		calls += u.Calls
		if n := t.total(); n > most || n == most && name < r.model || r.model == "" {
			most, r.model = n, name
		}
	}
	if calls == 1 {
		// The size of a single prompt is only known when there was just one.
		r.ctx = contextClass(r.prompt())
	}
	return r, r.model != ""
}
