package store

import (
	"context"
	"strings"
	"unicode/utf8"
)

// Found is a session that a search found. Match is the place in its messages,
// if it is not only the title that has the words.
type Found struct {
	Session
	Match string `json:"match,omitempty"`
}

// Search returns the sessions that have every word in their title or messages,
// the last used one first.
func (s *Store) Search(ctx context.Context, query string, limit int) ([]Found, error) {
	words := strings.Fields(query)
	words = words[:min(len(words), 8)]
	if len(words) == 0 {
		return []Found{}, nil
	}
	const has = `text LIKE ? ESCAPE '\'`
	var where []string
	var args []any
	for _, w := range words {
		pattern := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(w) + "%"
		where = append(where, `(title LIKE ? ESCAPE '\' OR EXISTS (SELECT 1 FROM messages WHERE session_id=sessions.id AND `+has+`))`)
		args = append(args, pattern, pattern)
	}
	list, err := s.sessions(ctx, "WHERE "+strings.Join(where, " AND ")+" ORDER BY updated_at DESC, rowid DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, err
	}
	out := make([]Found, len(list))
	for i, v := range list {
		out[i].Session = v
		messages, err := s.Messages(ctx, v.ID, 0)
		if err != nil {
			return nil, err
		}
		for j := len(messages) - 1; j >= 0 && out[i].Match == ""; j-- {
			out[i].Match = around(messages[j].Text, words)
		}
	}
	return out, nil
}

// around cuts out the place where the first of the words is found.
func around(text string, words []string) string {
	const before, after = 24, 100 // characters
	text = strings.Join(strings.Fields(text), " ")
	folded := fold(text)
	for _, w := range words {
		at := strings.Index(folded, fold(w))
		if at < 0 {
			continue
		}
		start, end := at, at
		for n := 0; n < before && start > 0; n++ {
			_, size := utf8.DecodeLastRuneInString(text[:start])
			start -= size
		}
		for n := 0; n < after && end < len(text); n++ {
			_, size := utf8.DecodeRuneInString(text[end:])
			end += size
		}
		out := text[start:end]
		if start > 0 {
			out = "…" + out
		}
		if end < len(text) {
			out += "…"
		}
		return out
	}
	return ""
}

// fold ignores case as SQLite's LIKE does, which leaves every byte in its place.
func fold(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
