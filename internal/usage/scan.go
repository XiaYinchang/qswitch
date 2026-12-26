package usage

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	batchBytes = 8 << 20 // read between two transactions
	longLine   = 8 << 20 // a longer line is skipped; requests are far shorter
	headBytes  = 1024
	// seenFor is how long a request is remembered to recognise a repetition.
	// An older one in a log that was already read is taken for a repetition.
	seenFor = 45 * 24 * time.Hour
)

// ScanStatus tells how far reading the logs has got.
type ScanStatus struct {
	Running   bool  `json:"running"`
	Files     int   `json:"files"` // with something new to read
	FilesDone int   `json:"files_done"`
	Bytes     int64 `json:"bytes"`
	BytesDone int64 `json:"bytes_done"`
	// LastAt is up to when the logs of every tool have been read; 0 means never.
	LastAt int64 `json:"last_at"`
	// Skipped counts logs that could not be read the last time.
	Skipped int `json:"skipped,omitempty"`
}

func (s *Store) Status() ScanStatus {
	st := s.setStatus(func(*ScanStatus) {})
	if scans, err := s.lastScans(); err == nil {
		for _, at := range scans {
			if st.LastAt == 0 || at < st.LastAt {
				st.LastAt = at
			}
		}
	}
	return st
}

func (s *Store) setStatus(change func(*ScanStatus)) ScanStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(&s.status)
	return s.status
}

const lastScanKey = "last-scan:"

// lastScans is when the logs of each tool were last read to the end. Tools are
// kept apart because a command can be limited to one of them.
func (s *Store) lastScans() (map[string]int64, error) {
	rows, err := s.db.Query(`SELECT substr(key,?),value FROM meta WHERE key LIKE ?`, len(lastScanKey)+1, lastScanKey+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var tool string
		var at int64
		if err := rows.Scan(&tool, &at); err != nil {
			return nil, err
		}
		out[tool] = at
	}
	return out, rows.Err()
}

// seenSince is the oldest time a request must be remembered for.
func seenSince(now time.Time, lastScan int64) int64 {
	return min(now.Add(-seenFor).Unix(), lastScan)
}

type ScanOptions struct {
	Home  string
	Tools []string
	// Gentle leaves most of the time to others, for a daemon in the background.
	Gentle   bool
	Progress func(ScanStatus)
	Now      func() time.Time
	Getenv   func(string) string
}

// Scan reads what was added to the logs since the last time. It holds one line
// of a log in memory at a time, and can be stopped after any batch. Only one
// caller may scan at a time.
func (s *Store) Scan(ctx context.Context, o ScanOptions) (err error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	started := o.Now()
	last, err := s.lastScans()
	if err != nil {
		return err
	}
	s.setStatus(func(st *ScanStatus) { *st = ScanStatus{Running: true} })
	defer s.setStatus(func(st *ScanStatus) { st.Running = false })
	srcs := sources(o.Home, o.Tools, o.Getenv)
	logs, err := s.changedLogs(ctx, srcs)
	if err != nil {
		return err
	}
	s.setStatus(func(st *ScanStatus) {
		st.Files = len(logs)
		for _, l := range logs {
			st.Bytes += l.size - l.offset
		}
	})
	for _, l := range logs {
		oldest := Keep(started).Unix()
		if at := last[l.tool]; at > 0 {
			oldest = max(oldest, seenSince(started, at))
		}
		if err := s.readLog(ctx, l, oldest, o); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var broken *os.PathError
			if !errors.As(err, &broken) {
				return err // the database, not this log
			}
			s.setStatus(func(st *ScanStatus) { st.Skipped++ })
		}
		s.setStatus(func(st *ScanStatus) { st.FilesDone++ })
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		for _, tool := range o.Tools {
			if _, err := tx.Exec(setMeta, lastScanKey+tool, strconv.FormatInt(started.Unix(), 10)); err != nil {
				return err
			}
		}
		return nil
	})
}

// logFile is a log with something new in it.
type logFile struct {
	source
	key, rel    string
	size, mtime int64
	offset      int64
	headLen     int64
	head        int64
	state       logState
}

func (l logFile) path() string { return filepath.Join(l.root, l.rel) }

// changedLogs lists the logs whose size or time differ from the last reading,
// and forgets those that are gone.
func (s *Store) changedLogs(ctx context.Context, srcs []source) ([]logFile, error) {
	known := map[string]logFile{}
	rows, err := s.db.QueryContext(ctx, `SELECT path,size,mtime,offset,head_len,head,state FROM logs`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var l logFile
		var state string
		if err := rows.Scan(&l.key, &l.size, &l.mtime, &l.offset, &l.headLen, &l.head, &state); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(state), &l.state)
		known[l.key] = l
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	var out []logFile
	for _, src := range srcs {
		prefix := src.tool + ":" + src.root + ":"
		present := map[string]bool{}
		complete := true
		err := filepath.WalkDir(src.root, func(path string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				complete = false
				return nil
			}
			rel, rerr := filepath.Rel(src.root, path)
			if rerr != nil || !d.Type().IsRegular() || !src.match(rel) {
				return nil
			}
			info, ierr := d.Info()
			if ierr != nil {
				return nil
			}
			key := prefix + filepath.ToSlash(rel)
			present[key] = true
			l := known[key]
			if l.key != "" && l.size == info.Size() && l.mtime == info.ModTime().UnixNano() {
				return nil
			}
			l.source, l.key, l.rel, l.size, l.mtime = src, key, rel, info.Size(), info.ModTime().UnixNano()
			if l.offset > l.size {
				l.offset, l.state = 0, logState{} // cut short: read it again
			}
			out = append(out, l)
			return nil
		})
		if err != nil {
			return nil, err
		}
		if !complete {
			continue // an unreadable or missing folder is no proof of anything
		}
		for key := range known {
			if strings.HasPrefix(key, prefix) && !present[key] {
				if _, err := s.db.ExecContext(ctx, `DELETE FROM logs WHERE path=?`, key); err != nil {
					return nil, err
				}
			}
		}
	}
	return out, nil
}

// headOf identifies the beginning of a log, to notice another file in its place.
func headOf(f *os.File, n int64) (int64, error) {
	b := make([]byte, n)
	if _, err := f.ReadAt(b, 0); err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	h := fnv.New64a()
	h.Write(b)
	return int64(h.Sum64()), nil
}

func (s *Store) readLog(ctx context.Context, l logFile, oldest int64, o ScanOptions) error {
	f, err := os.Open(l.path())
	if err != nil {
		return err
	}
	defer f.Close()
	if l.offset > 0 {
		if head, err := headOf(f, l.headLen); err != nil {
			return err
		} else if head != l.head {
			l.offset, l.state = 0, logState{}
		}
	}
	if _, err := f.Seek(l.offset, io.SeekStart); err != nil {
		return err
	}
	r := bufio.NewReaderSize(f, 256<<10)
	for done := false; !done; {
		if err := ctx.Err(); err != nil {
			return err
		}
		began, from := time.Now(), l.offset
		var found []request
		found, done, err = l.readBatch(r, oldest)
		if err != nil {
			return err
		}
		l.headLen = min(l.offset, headBytes)
		if l.head, err = headOf(f, l.headLen); err != nil {
			return err
		}
		if err := s.save(ctx, l, done, found); err != nil {
			return err
		}
		st := s.setStatus(func(st *ScanStatus) { st.BytesDone += l.offset - from })
		if o.Progress != nil {
			o.Progress(st)
		}
		if o.Gentle {
			// A quarter of one core at most, and room for other readers of the disk.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(3 * time.Since(began)):
			}
		}
	}
	return nil
}

// readBatch reads complete lines up to the size of a batch. A line without its
// end is still being written and is left for the next time.
func (l *logFile) readBatch(r *bufio.Reader, oldest int64) (found []request, done bool, err error) {
	var long []byte
	var pending int64
	tooLong := false
	for start := l.offset; l.offset-start < batchBytes; {
		part, err := r.ReadSlice('\n')
		pending += int64(len(part))
		if errors.Is(err, bufio.ErrBufferFull) {
			if tooLong = tooLong || len(long)+len(part) > longLine; !tooLong {
				long = append(long, part...)
			}
			continue
		}
		if errors.Is(err, io.EOF) {
			return found, true, nil
		}
		if err != nil {
			return found, false, err
		}
		line := part
		if len(long) > 0 {
			long = append(long, part...)
			line = long
		}
		if !tooLong && l.wants(line) {
			if q, ok := l.read(l.source, l.rel, line, &l.state); ok && q.at.Unix() >= oldest && q.total() > 0 {
				q.model = modelName(q.model)
				found = append(found, q)
			}
		}
		l.offset += pending
		pending, tooLong = 0, false
		if cap(long) > 1<<20 {
			long = nil
		}
		long = long[:0]
	}
	return found, false, nil
}

func requestID(tool, id string) int64 {
	h := fnv.New64a()
	io.WriteString(h, tool)
	h.Write([]byte{0})
	io.WriteString(h, id)
	// FNV mixes its last bytes poorly; IDs often differ only there.
	x := h.Sum64()
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	return int64(x)
}

// save adds the requests and moves the log's mark in one transaction, so a
// request is counted once however the reading is interrupted.
func (s *Store) save(ctx context.Context, l logFile, done bool, found []request) error {
	state, err := json.Marshal(l.state)
	if err != nil {
		return err
	}
	size, mtime := l.size, l.mtime
	if !done {
		size, mtime = 0, 0 // there is more: look at it again whatever happens
	}
	try := func() error {
		return s.write(ctx, func(tx *sql.Tx) error {
			c := counter{tx: tx, tool: l.tool, rows: map[string]int64{}}
			for _, q := range found {
				if err := c.count(q); err != nil {
					return err
				}
			}
			_, err := tx.Exec(`INSERT INTO logs(path,size,mtime,offset,head_len,head,state) VALUES(?,?,?,?,?,?,?)
ON CONFLICT(path) DO UPDATE SET size=excluded.size, mtime=excluded.mtime, offset=excluded.offset, head_len=excluded.head_len, head=excluded.head, state=excluded.state`,
				l.key, size, mtime, l.offset, l.headLen, l.head, string(state))
			return err
		})
	}
	// The lock is only ever held for moments; reading can wait for it.
	for i := 0; ; i++ {
		if err = try(); err == nil || i == 4 || ctx.Err() != nil {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

type counter struct {
	tx   *sql.Tx
	tool string
	rows map[string]int64 // IDs of tokens rows by their key
}

func (c *counter) count(q request) error {
	id := requestID(c.tool, q.id)
	var row int64
	var had Tokens
	err := c.tx.QueryRow(`SELECT tokens_id,input,output,cache_read,cache_write,cache_write_long FROM seen WHERE id=?`, id).
		Scan(&row, &had.Input, &had.Output, &had.CacheRead, &had.CacheWrite, &had.CacheWriteLong)
	first := errors.Is(err, sql.ErrNoRows)
	if err != nil && !first {
		return err
	}
	// A repetition may know more: the first line can be written mid-answer.
	now := Tokens{max(q.Input, had.Input), max(q.Output, had.Output), max(q.CacheRead, had.CacheRead), max(q.CacheWrite, had.CacheWrite), max(q.CacheWriteLong, had.CacheWriteLong)}
	if !first && now == had {
		return nil
	}
	requests := 0
	if first {
		requests = 1
		if row, err = c.row(q); err != nil {
			return err
		}
	}
	if _, err := c.tx.Exec(`INSERT INTO seen(id,tokens_id,input,output,cache_read,cache_write,cache_write_long) VALUES(?,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET input=excluded.input, output=excluded.output, cache_read=excluded.cache_read, cache_write=excluded.cache_write, cache_write_long=excluded.cache_write_long`,
		id, row, now.Input, now.Output, now.CacheRead, now.CacheWrite, now.CacheWriteLong); err != nil {
		return err
	}
	_, err = c.tx.Exec(`UPDATE tokens SET input=input+?, output=output+?, cache_read=cache_read+?, cache_write=cache_write+?, cache_write_long=cache_write_long+?, requests=requests+? WHERE id=?`,
		now.Input-had.Input, now.Output-had.Output, now.CacheRead-had.CacheRead, now.CacheWrite-had.CacheWrite, now.CacheWriteLong-had.CacheWriteLong, requests, row)
	return err
}

func (c *counter) row(q request) (int64, error) {
	hour := q.at.Unix() / 3600
	key := fmt.Sprintf("%d|%s|%s|%d|%t", hour, q.model, q.project, q.ctx, q.fast)
	if id, ok := c.rows[key]; ok {
		return id, nil
	}
	var id int64
	err := c.tx.QueryRow(`INSERT INTO tokens(hour,tool,model,project,ctx,fast) VALUES(?,?,?,?,?,?)
ON CONFLICT(hour,tool,model,project,ctx,fast) DO UPDATE SET hour=excluded.hour RETURNING id`,
		hour, c.tool, q.model, q.project, q.ctx, q.fast).Scan(&id)
	if err == nil {
		c.rows[key] = id
	}
	return id, err
}
