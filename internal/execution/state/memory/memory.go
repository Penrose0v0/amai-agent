package memory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution/state/store"
)

// ErrNotFound is returned when no entry has the given id.
var ErrNotFound = errors.New("memory not found")

const (
	indexVersion = 1   // bump when Tokens or the index layout changes
	minScore     = 0.1 // low on purpose: recall is capped and labelled as only possibly relevant
	halfLife     = 90 * 24 * time.Hour
)

// Memory is safe for use by several goroutines and several processes.
type Memory struct {
	dir  string
	lock *flock.Flock
	mu   sync.Mutex
	db   *sql.DB
}

// Open opens the entries under h's memory directory and their index.
func Open(h home.Home) (*Memory, error) {
	for _, dir := range []string{h.MemoryDir(), h.CacheDir(), h.RunDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	db, err := store.OpenDB(filepath.Join(h.CacheDir(), fmt.Sprintf("memory-index-v%d.db", indexVersion)))
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS files(path TEXT PRIMARY KEY, stamp TEXT NOT NULL, rowid_ INTEGER NOT NULL);
		CREATE VIRTUAL TABLE IF NOT EXISTS entries USING fts5(tokens, path UNINDEXED, scope UNINDEXED, tokenize="unicode61 remove_diacritics 0");`); err != nil {
		db.Close()
		return nil, fmt.Errorf("open memory index: %w", err)
	}
	return &Memory{dir: h.MemoryDir(), db: db, lock: flock.New(filepath.Join(h.RunDir(), "memory.lock"))}, nil
}

func (m *Memory) Close() error { return m.db.Close() }

func (m *Memory) path(scope, id string) string { return filepath.Join(m.dir, scope, id+".md") }

// exclusive serialises writers across goroutines and processes.
func (m *Memory) exclusive(fn func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.lock.Lock(); err != nil {
		return err
	}
	defer m.lock.Unlock()
	return fn()
}

// Add stores a new entry. If an entry that says the same in the same words is
// already visible from the scope, that one is returned with created=false.
// Similar wording does not count: "every Friday" and "every Monday" differ by one
// word in twenty, and a repeat does less harm than a change that is lost.
func (m *Memory) Add(e Entry) (saved Entry, created bool, err error) {
	if e.Scope == "" {
		e.Scope = Global
	}
	if e.Kind == "" {
		e.Kind = "fact"
	}
	if err := e.validate(); err != nil {
		return e, false, err
	}
	err = m.exclusive(func() error {
		existing, err := m.List(Global, e.Scope)
		if err != nil {
			return err
		}
		words := normalize(e.Text)
		for _, old := range existing {
			if normalize(old.Text) == words {
				saved = old
				return nil
			}
		}
		e.ID = home.NewID()
		e.Created = time.Now().Truncate(time.Second)
		e.Updated = e.Created
		saved, created = e, true
		return m.write(e)
	})
	return saved, created, err
}

// Update changes an entry in place. Nil arguments keep the current value.
func (m *Memory) Update(id string, text *string, pinned *bool) (Entry, error) {
	var e Entry
	err := m.exclusive(func() (err error) {
		if e, err = m.Get(id); err != nil {
			return err
		}
		if text != nil {
			e.Text = *text
		}
		if pinned != nil {
			e.Pinned = *pinned
		}
		if err := e.validate(); err != nil {
			return err
		}
		e.Updated = time.Now().Truncate(time.Second)
		return m.write(e)
	})
	return e, err
}

// Remove moves an entry to memory/.trash, so that a mistaken removal by an agent
// can be undone by moving the file back, and returns what it was.
func (m *Memory) Remove(id string) (Entry, error) {
	var e Entry
	err := m.exclusive(func() (err error) {
		if e, err = m.Get(id); err != nil {
			return err
		}
		trash := filepath.Join(m.dir, ".trash")
		if err := os.MkdirAll(trash, 0o700); err != nil {
			return err
		}
		return os.Rename(m.path(e.Scope, e.ID), filepath.Join(trash, e.ID+".md"))
	})
	return e, err
}

func (m *Memory) write(e Entry) error {
	data, err := e.marshal()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(m.dir, e.Scope), 0o700); err != nil {
		return err
	}
	return home.WriteFile(m.path(e.Scope, e.ID), data, 0o600)
}

// Get finds an entry by id in any scope.
func (m *Memory) Get(id string) (Entry, error) {
	if !idPattern.MatchString(id) {
		return Entry{}, fmt.Errorf("%q: %w", id, ErrNotFound)
	}
	scopes, err := os.ReadDir(m.dir)
	if err != nil {
		return Entry{}, err
	}
	for _, s := range scopes {
		if !s.IsDir() || !scopePattern.MatchString(s.Name()) {
			continue
		}
		e, err := m.read(s.Name(), id)
		if !errors.Is(err, fs.ErrNotExist) {
			return e, err
		}
	}
	return Entry{}, fmt.Errorf("%q: %w", id, ErrNotFound)
}

func (m *Memory) read(scope, id string) (Entry, error) {
	path := m.path(scope, id)
	data, err := os.ReadFile(path)
	if err != nil {
		return Entry{}, err
	}
	e, err := parse(data)
	if err != nil {
		return e, fmt.Errorf("%s: %w", path, err)
	}
	e.ID, e.Scope = id, scope
	if e.Updated.IsZero() {
		if info, err := os.Stat(path); err == nil {
			e.Updated = info.ModTime()
		}
	}
	return e, nil
}

// List returns the entries of the given scopes, or of all scopes if none are
// given, newest first. Unreadable files are logged and skipped, never deleted.
func (m *Memory) List(scopes ...string) ([]Entry, error) {
	files, err := m.files()
	if err != nil {
		return nil, err
	}
	out := []Entry{}
	for rel := range files {
		scope, id := split(rel)
		if len(scopes) > 0 && !slices.Contains(scopes, scope) {
			continue
		}
		e, err := m.read(scope, id)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			slog.Warn("skipping unreadable memory", "error", err)
			continue
		}
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b Entry) int {
		if c := b.Updated.Compare(a.Updated); c != 0 {
			return c
		}
		return strings.Compare(b.ID, a.ID)
	})
	return out, nil
}

// files maps "scope/id.md" to a stamp that changes when the file does.
func (m *Memory) files() (map[string]string, error) {
	out := map[string]string{}
	scopes, err := os.ReadDir(m.dir)
	if err != nil {
		return nil, err
	}
	for _, s := range scopes {
		if !s.IsDir() || !scopePattern.MatchString(s.Name()) {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(m.dir, s.Name()))
		if err != nil {
			return nil, err
		}
		for _, f := range entries {
			id, ok := strings.CutSuffix(f.Name(), ".md")
			if !ok || !f.Type().IsRegular() || !idPattern.MatchString(id) {
				continue
			}
			info, err := f.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			out[s.Name()+"/"+f.Name()] = fmt.Sprintf("%d-%d", info.ModTime().UnixNano(), info.Size())
		}
	}
	return out, nil
}

func split(rel string) (scope, id string) {
	scope, file, _ := strings.Cut(rel, "/")
	return scope, strings.TrimSuffix(file, ".md")
}

// sync brings the index up to date with the files, including manual edits.
func (m *Memory) sync(ctx context.Context) error {
	files, err := m.files()
	if err != nil {
		return err
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT path,stamp,rowid_ FROM files")
	if err != nil {
		return err
	}
	var stale []int64
	for rows.Next() {
		var path, stamp string
		var id int64
		if err := rows.Scan(&path, &stamp, &id); err != nil {
			rows.Close()
			return err
		}
		if files[path] == stamp {
			delete(files, path) // unchanged
		} else {
			stale = append(stale, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range stale {
		if _, err := tx.ExecContext(ctx, "DELETE FROM entries WHERE rowid=?", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM files WHERE rowid_=?", id); err != nil {
			return err
		}
	}
	for path, stamp := range files {
		scope, id := split(path)
		e, err := m.read(scope, id)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				slog.Warn("memory not indexed", "error", err)
			}
			continue
		}
		res, err := tx.ExecContext(ctx, "INSERT INTO entries(tokens,path,scope) VALUES(?,?,?)", strings.Join(Tokens(e.Text), " "), path, scope)
		if err != nil {
			return err
		}
		rowid, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO files(path,stamp,rowid_) VALUES(?,?,?)", path, stamp, rowid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Hit is a search result with a relevance score between 0 and 1.
type Hit struct {
	Entry
	Score float64 `json:"score"`
}

// Search ranks the entries of the given scopes (all scopes if none) against a
// query. FTS5 finds candidates; ranking is done here because bm25 is
// meaningless in the very small collections a personal agent starts with.
func (m *Memory) Search(ctx context.Context, query string, limit int, scopes ...string) ([]Hit, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.sync(ctx); err != nil {
		return nil, err
	}
	terms := tokenSet(query)
	if len(terms) == 0 {
		return nil, nil
	}
	quoted := make([]string, 0, len(terms))
	for t := range terms {
		quoted = append(quoted, `"`+t+`"`) // tokens are letters and digits only
	}
	slices.Sort(quoted)
	if len(quoted) > 400 {
		quoted = quoted[:400]
	}
	filter, args := "", []any{strings.Join(quoted, " OR ")}
	if len(scopes) > 0 {
		filter = " AND scope IN (?" + strings.Repeat(",?", len(scopes)-1) + ")"
		for _, s := range scopes {
			args = append(args, s)
		}
	}
	rows, err := m.db.QueryContext(ctx, "SELECT path FROM entries WHERE entries MATCH ?"+filter+" ORDER BY bm25(entries) LIMIT 200", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type candidate struct {
		entry  Entry
		tokens map[string]bool
	}
	var found []candidate
	frequency := map[string]int{}
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		e, err := m.read(split(path))
		if err != nil {
			continue
		}
		c := candidate{e, tokenSet(e.Text)}
		for t := range c.tokens {
			frequency[t]++
		}
		found = append(found, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var total float64
	if err := m.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM files").Scan(&total); err != nil {
		return nil, err
	}
	weight := func(set map[string]bool, only map[string]bool) (sum float64) {
		for t := range set {
			if only == nil || only[t] {
				sum += math.Log(1 + (total+1)/float64(frequency[t]+1))
			}
		}
		return sum
	}
	const floor = 2.0 // keeps one shared word from being a full match
	var hits []Hit
	for _, c := range found {
		// Overlap relative to the shorter side: prompts are often much longer
		// than the memory they should recall, and search queries much shorter.
		score := weight(c.tokens, terms) / max(min(weight(terms, nil), weight(c.tokens, nil)), floor)
		score = min(score, 1)
		if score < minScore {
			continue
		}
		if c.entry.Kind != "preference" && !c.entry.Pinned {
			age := time.Since(c.entry.Updated)
			score *= 0.8 + 0.2*math.Exp2(-float64(max(age, 0))/float64(halfLife))
		}
		hits = append(hits, Hit{c.entry, math.Round(score*100) / 100})
	}
	slices.SortStableFunc(hits, func(a, b Hit) int {
		if a.Score != b.Score {
			if a.Score > b.Score {
				return -1
			}
			return 1
		}
		return b.Updated.Compare(a.Updated)
	})
	return hits[:min(len(hits), limit)], nil
}

// Hash identifies the content of an entry, to notice later edits.
func (e Entry) Hash() string {
	sum := sha256.Sum256([]byte(e.Text))
	return hex.EncodeToString(sum[:6])
}
