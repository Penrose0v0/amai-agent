package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

type Session struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	Workspace    string    `json:"workspace"`
	Backend      string    `json:"backend"`
	Model        string    `json:"model,omitempty"`
	Effort       string    `json:"effort,omitempty"`
	Permissions  string    `json:"permissions"`
	Origin       string    `json:"origin"`
	ExtractedSeq int       `json:"-"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// Message statuses.
const (
	Pending     = "pending"
	Complete    = "complete"
	Interrupted = "interrupted"
	Failed      = "failed"
)

type Message struct {
	Seq       int       `json:"seq"`
	Role      string    `json:"role"`
	Backend   string    `json:"backend"`
	Text      string    `json:"text"`
	Status    string    `json:"status"`
	Sources   []Source  `json:"sources,omitempty"` // of an answer
	Files     []File    `json:"files,omitempty"`   // that the user sent along
	CreatedAt time.Time `json:"created_at"`
}

// File is something the user sent along. What is in it is in home.FilesDir.
type File struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"` // MIME
	Size int64  `json:"size"`
}

// Source is a place in the user's personal memory that was read for an answer.
type Source struct {
	Category string `json:"category"`
	Section  string `json:"section,omitempty"`
	Date     string `json:"date,omitempty"` // YYYY-MM-DD
}

// Native tracks one backend's own session for a conversation.
type Native struct {
	Generation int
	SessionID  string // the backend's session id, empty until prompted
	LastSeq    int
	Injected   map[string]string // what the backend was given: key -> content hash
}

const sessionCols = "id,title,workspace,backend,model,effort,permissions,origin,extracted_seq,created_at,updated_at"

func scanSession(row interface{ Scan(...any) error }) (Session, error) {
	var s Session
	var created, updated int64
	err := row.Scan(&s.ID, &s.Title, &s.Workspace, &s.Backend, &s.Model, &s.Effort, &s.Permissions, &s.Origin, &s.ExtractedSeq, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	s.CreatedAt, s.UpdatedAt = fromUnix(created), fromUnix(updated)
	return s, err
}

func (s *Store) CreateSession(ctx context.Context, v Session) error {
	now := time.Now().Unix()
	_, err := s.db.ExecContext(ctx, "INSERT INTO sessions("+sessionCols+") VALUES(?,?,?,?,?,?,?,?,0,?,?)",
		v.ID, v.Title, v.Workspace, v.Backend, v.Model, v.Effort, v.Permissions, v.Origin, now, now)
	return err
}

// Session finds a session by id or unique id suffix/prefix.
func (s *Store) Session(ctx context.Context, ref string) (Session, error) {
	v, err := scanSession(s.db.QueryRowContext(ctx, "SELECT "+sessionCols+" FROM sessions WHERE id=?", ref))
	if !errors.Is(err, ErrNotFound) {
		return v, err
	}
	if len(ref) < 4 || strings.ContainsAny(ref, "%_") {
		return v, fmt.Errorf("session %q: %w", ref, ErrNotFound)
	}
	rows, err := s.sessions(ctx, "WHERE id LIKE ? OR id LIKE ? LIMIT 2", ref+"%", "%"+ref)
	if err != nil {
		return v, err
	}
	switch len(rows) {
	case 0:
		return v, fmt.Errorf("session %q: %w", ref, ErrNotFound)
	case 1:
		return rows[0], nil
	}
	return v, fmt.Errorf("session %q is ambiguous", ref)
}

// Sessions returns those in which something was asked, the last used one first.
// A client may have prepared others without using them yet.
func (s *Store) Sessions(ctx context.Context, limit int) ([]Session, error) {
	return s.sessions(ctx, "WHERE EXISTS (SELECT 1 FROM messages WHERE session_id=sessions.id) ORDER BY updated_at DESC, rowid DESC LIMIT ?", limit)
}

func (s *Store) sessions(ctx context.Context, tail string, args ...any) ([]Session, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+sessionCols+" FROM sessions "+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Session{}
	for rows.Next() {
		v, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// UpdateSession saves the user-adjustable settings of a session.
func (s *Store) UpdateSession(ctx context.Context, v Session) error {
	return changed(s.db.ExecContext(ctx,
		"UPDATE sessions SET title=?,workspace=?,backend=?,model=?,effort=?,permissions=? WHERE id=?",
		v.Title, v.Workspace, v.Backend, v.Model, v.Effort, v.Permissions, v.ID))
}

// Rewind removes the last message of the user and everything after it. The
// backends' own sessions still contain it, so they are given up: the next turn
// starts new ones from what is left.
func (s *Store) Rewind(ctx context.Context, id string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := changed(tx.ExecContext(ctx, `DELETE FROM messages WHERE session_id=?1 AND seq >=
			(SELECT MAX(seq) FROM messages WHERE session_id=?1 AND role='user')`, id)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET extracted_seq=MIN(extracted_seq,
			(SELECT COALESCE(MAX(seq),0) FROM messages WHERE session_id=?1)) WHERE id=?1`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE native_sessions SET generation=generation+1,native_id='',last_seq=0,injected='{}' WHERE session_id=?", id)
		return err
	})
}

// Finished returns sessions of an origin that were last used between the given
// times and have messages that were not examined for memories yet.
func (s *Store) Finished(ctx context.Context, origin string, from, to time.Time) ([]Session, error) {
	return s.sessions(ctx, `WHERE origin=? AND updated_at BETWEEN ? AND ? AND EXISTS
		(SELECT 1 FROM messages WHERE session_id=sessions.id AND seq>extracted_seq AND status IN ('complete','interrupted'))`,
		origin, from.Unix(), to.Unix())
}

func (s *Store) DeleteSession(ctx context.Context, id string) error {
	return changed(s.db.ExecContext(ctx, "DELETE FROM sessions WHERE id=?", id))
}

func (s *Store) SetExtracted(ctx context.Context, id string, seq int) error {
	return changed(s.db.ExecContext(ctx, "UPDATE sessions SET extracted_seq=? WHERE id=?", seq, id))
}

// Append adds a message and returns its sequence number.
func (s *Store) Append(ctx context.Context, session string, m Message) (int, error) {
	var seq int
	var sources, files []byte
	var err error
	if len(m.Sources) > 0 {
		if sources, err = json.Marshal(m.Sources); err != nil {
			return 0, err
		}
	}
	if len(m.Files) > 0 {
		if files, err = json.Marshal(m.Files); err != nil {
			return 0, err
		}
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		now := time.Now().Unix()
		if err := changed(tx.ExecContext(ctx, "UPDATE sessions SET updated_at=? WHERE id=?", now, session)); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `INSERT INTO messages(session_id,seq,role,backend,text,status,sources,files,created_at)
			VALUES(?1,(SELECT COALESCE(MAX(seq),0)+1 FROM messages WHERE session_id=?1),?2,?3,?4,?5,?6,?7,?8) RETURNING seq`,
			session, m.Role, m.Backend, m.Text, m.Status, string(sources), string(files), now).Scan(&seq)
	})
	return seq, err
}

func (s *Store) SetStatus(ctx context.Context, session string, seq int, status string) error {
	return changed(s.db.ExecContext(ctx, "UPDATE messages SET status=? WHERE session_id=? AND seq=?", status, session, seq))
}

// Messages returns messages with seq > after, oldest first.
func (s *Store) Messages(ctx context.Context, session string, after int) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT seq,role,backend,text,status,sources,files,created_at FROM messages WHERE session_id=? AND seq>? ORDER BY seq", session, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		var m Message
		var sources, files string
		var at int64
		if err := rows.Scan(&m.Seq, &m.Role, &m.Backend, &m.Text, &m.Status, &sources, &files, &at); err != nil {
			return nil, err
		}
		if sources != "" {
			if err := json.Unmarshal([]byte(sources), &m.Sources); err != nil {
				return nil, err
			}
		}
		if files != "" {
			if err := json.Unmarshal([]byte(files), &m.Files); err != nil {
				return nil, err
			}
		}
		m.CreatedAt = fromUnix(at)
		out = append(out, m)
	}
	return out, rows.Err()
}

// Native returns the state of a backend's own session, zero if there is none.
func (s *Store) Native(ctx context.Context, session, backend string) (Native, error) {
	n := Native{Generation: 1, Injected: map[string]string{}}
	var injected string
	err := s.db.QueryRowContext(ctx,
		"SELECT generation,native_id,last_seq,injected FROM native_sessions WHERE session_id=? AND backend=?", session, backend).
		Scan(&n.Generation, &n.SessionID, &n.LastSeq, &injected)
	if errors.Is(err, sql.ErrNoRows) {
		return n, nil
	}
	if err != nil {
		return n, err
	}
	return n, json.Unmarshal([]byte(injected), &n.Injected)
}

func (s *Store) SaveNative(ctx context.Context, session, backend string, n Native) error {
	injected, err := json.Marshal(n.Injected)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO native_sessions(session_id,backend,generation,native_id,last_seq,injected)
		VALUES(?,?,?,?,?,?) ON CONFLICT(session_id,backend) DO UPDATE SET
		generation=excluded.generation, native_id=excluded.native_id, last_seq=excluded.last_seq, injected=excluded.injected`,
		session, backend, n.Generation, n.SessionID, n.LastSeq, string(injected))
	return err
}

// Relocate rewrites the workspace prefix of every session and job.
func (s *Store) Relocate(ctx context.Context, from, to string) (int64, error) {
	var total int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		for _, table := range []string{"sessions", "jobs"} {
			res, err := tx.ExecContext(ctx, "UPDATE "+table+` SET workspace = ?2 || substr(workspace, length(?1)+1)
				WHERE workspace = ?1 OR substr(workspace, 1, length(?1)+1) = ?1 || '/'`, from, to)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			total += n
		}
		return nil
	})
	return total, err
}
