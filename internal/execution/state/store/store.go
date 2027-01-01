// Package store persists sessions, messages and scheduled jobs in SQLite.
// It is the source of truth for conversations; vendor sessions are a cache.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

const schema = `
CREATE TABLE sessions (
  id TEXT PRIMARY KEY,
  title TEXT NOT NULL DEFAULT '',
  workspace TEXT NOT NULL,          -- portable form, see home.Portable
  backend TEXT NOT NULL,
  model TEXT NOT NULL DEFAULT '',
  permissions TEXT NOT NULL,
  origin TEXT NOT NULL DEFAULT 'chat',
  extracted_seq INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX sessions_updated ON sessions(updated_at DESC);

CREATE TABLE messages (
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  seq INTEGER NOT NULL,
  role TEXT NOT NULL CHECK (role IN ('user','assistant')),
  backend TEXT NOT NULL,
  text TEXT NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('pending','complete','interrupted','failed')),
  created_at INTEGER NOT NULL,
  PRIMARY KEY (session_id, seq)
);

-- One row per (session, backend): how far that backend's own session has seen
-- the conversation, and which memories it was already given.
CREATE TABLE native_sessions (
  session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  backend TEXT NOT NULL,
  generation INTEGER NOT NULL DEFAULT 1,
  native_id TEXT NOT NULL DEFAULT '',   -- the backend's session id once prompted
  last_seq INTEGER NOT NULL DEFAULT 0,
  injected TEXT NOT NULL DEFAULT '{}',
  PRIMARY KEY (session_id, backend)
);

CREATE TABLE jobs (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL UNIQUE,
  schedule TEXT NOT NULL,
  timezone TEXT NOT NULL,
  prompt TEXT NOT NULL,
  workspace TEXT NOT NULL,
  backend TEXT NOT NULL,
  model TEXT NOT NULL DEFAULT '',
  permissions TEXT NOT NULL,
  session_id TEXT NOT NULL DEFAULT '',  -- empty: a new session per run
  enabled INTEGER NOT NULL DEFAULT 1,
  next_run INTEGER NOT NULL DEFAULT 0,  -- 0: nothing scheduled
  failures INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL
);

CREATE TABLE job_runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  job_id TEXT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
  scheduled_for INTEGER NOT NULL,
  started_at INTEGER NOT NULL,
  finished_at INTEGER NOT NULL DEFAULT 0,
  status TEXT NOT NULL CHECK (status IN ('running','ok','failed','interrupted')),
  session_id TEXT NOT NULL DEFAULT '',
  detail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX job_runs_job ON job_runs(job_id, id DESC);
CREATE UNIQUE INDEX job_runs_active ON job_runs(job_id) WHERE status = 'running';
`

// migrations lead from one version of the database to the next. Those that were
// released do not change any more.
var migrations = []string{
	schema,
	"ALTER TABLE messages ADD COLUMN sources TEXT NOT NULL DEFAULT ''", // JSON
	`ALTER TABLE messages ADD COLUMN files TEXT NOT NULL DEFAULT ''; -- JSON
	ALTER TABLE sessions ADD COLUMN effort TEXT NOT NULL DEFAULT '';`,
}

type Store struct{ db *sql.DB }

// OpenDB opens a SQLite file with the pragmas used throughout the project.
func OpenDB(path string) (*sql.DB, error) {
	q := url.Values{"_pragma": {
		"busy_timeout(10000)", "journal_mode(WAL)", "synchronous(NORMAL)", "foreign_keys(ON)",
	}, "_txlock": {"immediate"}}
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	return db, nil
}

func Open(path string) (*Store, error) {
	db, err := OpenDB(path)
	if err != nil {
		return nil, err
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

func migrate(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch {
	case version == len(migrations):
		return nil
	case version > len(migrations):
		return fmt.Errorf("database schema %d is newer than this program supports (%d)", version, len(migrations))
	}
	for _, m := range migrations[version:] {
		if _, err := tx.Exec(m); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", len(migrations))); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

// Snapshot writes a consistent, compacted copy of the database to path.
func (s *Store) Snapshot(ctx context.Context, path string) error {
	_, err := s.db.ExecContext(ctx, "VACUUM INTO ?", path)
	return err
}

func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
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

func changed(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return ErrNotFound
}

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func fromUnix(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(v, 0)
}
