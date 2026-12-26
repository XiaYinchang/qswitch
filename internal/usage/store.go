// Package usage keeps what quota observations and local session logs add up to:
// how far each account got in each quota window, when it hit a limit or was
// switched away from, and the tokens spent by hour, model and project.
//
// It has a database of its own. Nothing here can hold up or damage the state
// that switching depends on, and an older qswitch simply ignores the file.
package usage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
	_ "time/tzdata" // days are counted in the reader's zone, whatever this host has installed

	_ "modernc.org/sqlite"
)

// FileName is the database inside the data directory.
const FileName = "usage.db"

// writeWait bounds how long an observation waits for another writer. It is
// recorded while a tool's lock is held, so it gives up rather than queue.
const writeWait = time.Second

// Keep is how long anything here is kept.
func Keep(now time.Time) time.Time { return now.AddDate(0, -13, 0) }

type Store struct {
	db *sql.DB

	mu     sync.Mutex
	status ScanStatus
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// Writers take the lock when a transaction begins, so two of them wait for
	// each other instead of failing half way.
	dsn := fmt.Sprintf("file:%s?_txlock=immediate&_pragma=busy_timeout(%d)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)", path, writeWait.Milliseconds())
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// Reading a report must not wait for the logs to be read, or the reverse.
	db.SetMaxOpenConns(3)
	db.SetMaxIdleConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("usage database: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

const schema = `
CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL) WITHOUT ROWID;

-- Observations that differ from the one before; cycles hold the exact last one.
CREATE TABLE IF NOT EXISTS points (
  tool TEXT NOT NULL,
  account TEXT NOT NULL,
  win TEXT NOT NULL,
  ts INTEGER NOT NULL,
  used REAL NOT NULL,
  resets_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (tool, account, win, ts)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS points_ts ON points(ts);

-- One quota window from opening to reset. ended_at is 0 while it is open.
CREATE TABLE IF NOT EXISTS cycles (
  id INTEGER PRIMARY KEY,
  tool TEXT NOT NULL,
  account TEXT NOT NULL,
  win TEXT NOT NULL,
  starts_at INTEGER NOT NULL,
  resets_at INTEGER NOT NULL DEFAULT 0,
  last_ts INTEGER NOT NULL,
  used REAL NOT NULL,
  ended_at INTEGER NOT NULL DEFAULT 0,
  ended TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS cycles_open ON cycles(tool, account, win) WHERE ended_at = 0;
CREATE INDEX IF NOT EXISTS cycles_account ON cycles(tool, account, win, starts_at);

-- kind 'limit': the account was used up from ts until "until", 0 while it is.
-- kind 'switch': the tool went from account to other.
CREATE TABLE IF NOT EXISTS events (
  id INTEGER PRIMARY KEY,
  kind TEXT NOT NULL,
  tool TEXT NOT NULL,
  account TEXT NOT NULL,
  ts INTEGER NOT NULL,
  until INTEGER NOT NULL DEFAULT 0,
  resets_at INTEGER NOT NULL DEFAULT 0,
  win TEXT NOT NULL DEFAULT '',
  other TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS events_ts ON events(kind, ts);

-- Tokens by hour, which any time zone can turn into days. ctx is the prompt
-- size class (see contextClass) and fast the paid fast mode: both change prices.
CREATE TABLE IF NOT EXISTS tokens (
  id INTEGER PRIMARY KEY,
  hour INTEGER NOT NULL,
  tool TEXT NOT NULL,
  model TEXT NOT NULL,
  project TEXT NOT NULL,
  ctx INTEGER NOT NULL,
  fast INTEGER NOT NULL,
  input INTEGER NOT NULL DEFAULT 0,
  output INTEGER NOT NULL DEFAULT 0,
  cache_read INTEGER NOT NULL DEFAULT 0,
  cache_write INTEGER NOT NULL DEFAULT 0,
  cache_write_long INTEGER NOT NULL DEFAULT 0,
  requests INTEGER NOT NULL DEFAULT 0,
  UNIQUE (hour, tool, model, project, ctx, fast)
);

-- Requests already counted, by a hash of their ID. Logs repeat a request on
-- several lines, in copies of a session, and when a file is read again.
CREATE TABLE IF NOT EXISTS seen (
  id INTEGER PRIMARY KEY,
  tokens_id INTEGER NOT NULL,
  input INTEGER NOT NULL,
  output INTEGER NOT NULL,
  cache_read INTEGER NOT NULL,
  cache_write INTEGER NOT NULL,
  cache_write_long INTEGER NOT NULL
);

-- How far each log has been read. head is a hash of its first head_len bytes.
CREATE TABLE IF NOT EXISTS logs (
  path TEXT PRIMARY KEY,
  size INTEGER NOT NULL,
  mtime INTEGER NOT NULL,
  offset INTEGER NOT NULL,
  head_len INTEGER NOT NULL,
  head INTEGER NOT NULL,
  state TEXT NOT NULL DEFAULT ''
) WITHOUT ROWID;
`

// write runs fn in one transaction and gives up when ctx ends.
func (s *Store) write(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) meta(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

const setMeta = `INSERT INTO meta(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`

// Prune removes what is older than Keep.
func (s *Store) Prune(ctx context.Context, now time.Time) error {
	before := Keep(now).Unix()
	scans, err := s.lastScans()
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		for tool, at := range scans {
			if _, err := tx.Exec(`DELETE FROM seen WHERE tokens_id IN (SELECT id FROM tokens WHERE tool=? AND hour<?)`, tool, seenSince(now, at)/3600); err != nil {
				return err
			}
		}
		for _, step := range []struct {
			sql    string
			before int64
		}{
			{`DELETE FROM points WHERE ts < ?`, before},
			{`DELETE FROM cycles WHERE last_ts < ?`, before},
			{`DELETE FROM events WHERE ts < ?`, before},
			{`DELETE FROM seen WHERE tokens_id IN (SELECT id FROM tokens WHERE hour < ?)`, before / 3600},
			{`DELETE FROM tokens WHERE hour < ?`, before / 3600},
		} {
			if _, err := tx.Exec(step.sql, step.before); err != nil {
				return err
			}
		}
		return nil
	})
}
