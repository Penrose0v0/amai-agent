// Package memory is the agent's own long-term memory. Every entry is one
// Markdown file, which is the source of truth; the SQLite index is a cache that
// can be deleted at any time. It knows nothing about execution backends.
package memory

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/goccy/go-yaml"
)

// Kinds of memory.
var Kinds = []string{"preference", "project", "experience", "fact"}

// Sources of memory, by who decided to keep it.
const (
	SourceUser    = "user"
	SourceAgent   = "agent"
	SourceExtract = "extraction"
)

// Global is the scope visible everywhere; every other scope is a project name.
const Global = "global"

// MaxText bounds one entry. Longer knowledge belongs in a workspace file.
const MaxText = 2000

type Entry struct {
	ID      string    `yaml:"-" json:"id"`
	Scope   string    `yaml:"-" json:"scope"`
	Kind    string    `yaml:"kind" json:"kind"`
	Pinned  bool      `yaml:"pinned,omitempty" json:"pinned,omitempty"`
	Source  string    `yaml:"source" json:"source"`
	Session string    `yaml:"session,omitempty" json:"session,omitempty"`
	Created time.Time `yaml:"created" json:"created"`
	Updated time.Time `yaml:"updated" json:"updated"`
	Text    string    `yaml:"-" json:"text"`
}

var (
	scopePattern = regexp.MustCompile(`^[\p{L}\p{N}][\p{L}\p{N}._-]{0,63}$`)
	idPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	slugStrip    = regexp.MustCompile(`[^\p{L}\p{N}._-]+`)
	secret       = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----|\b(sk-[A-Za-z0-9_-]{20,}|gh[pousr]_[A-Za-z0-9]{30,}|github_pat_\w{30,}|AKIA[0-9A-Z]{16}|xox[abprs]-[A-Za-z0-9-]{10,}|AIza[\w-]{30,}|eyJ[\w-]{10,}\.eyJ[\w-]{10,}\.[\w-]{10,})`)
)

// ErrSecret is returned when text looks like it contains a credential.
var ErrSecret = errors.New("refusing to store text that looks like a credential")

// ProjectScope turns a project directory name into a scope name.
func ProjectScope(name string) string {
	s := strings.Trim(slugStrip.ReplaceAllString(strings.ToLower(name), "-"), "-._")
	if r := []rune(s); len(r) > 64 {
		s = string(r[:64])
	}
	if s == "" || s == Global {
		return "project"
	}
	return s
}

func (e *Entry) validate() error {
	e.Text = strings.TrimSpace(strings.ReplaceAll(e.Text, "\r\n", "\n"))
	switch {
	case e.Text == "":
		return errors.New("memory text is empty")
	case utf8.RuneCountInString(e.Text) > MaxText:
		return fmt.Errorf("memory text is longer than %d characters; keep one fact per entry", MaxText)
	case !slices.Contains(Kinds, e.Kind):
		return fmt.Errorf("unknown memory kind %q (want one of %s)", e.Kind, strings.Join(Kinds, ", "))
	case !scopePattern.MatchString(e.Scope):
		return fmt.Errorf("invalid memory scope %q", e.Scope)
	case secret.MatchString(e.Text):
		return ErrSecret
	}
	return nil
}

func (e Entry) marshal() ([]byte, error) {
	head, err := yaml.Marshal(e)
	if err != nil {
		return nil, err
	}
	return fmt.Appendf(nil, "---\n%s---\n\n%s\n", head, e.Text), nil
}

// parse reads an entry file. Hand-written files may omit the front matter.
func parse(data []byte) (Entry, error) {
	e := Entry{Kind: "fact", Source: SourceUser}
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	if rest, ok := bytes.CutPrefix(data, []byte("---\n")); ok {
		head, body, ok := bytes.Cut(rest, []byte("\n---\n"))
		if !ok {
			return e, errors.New("front matter is not closed")
		}
		if err := yaml.Unmarshal(head, &e); err != nil {
			return e, err
		}
		data = body
	}
	e.Text = strings.TrimSpace(string(data))
	return e, nil
}
