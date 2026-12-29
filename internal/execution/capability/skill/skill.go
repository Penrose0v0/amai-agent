// Package skill finds the skills (https://agentskills.io) that a session may
// use. Every backend is given the same list as text and reads a skill's file
// when it needs it. The backends' own ways to load skills are not used: they
// look in different places, and Claude Code would let a skill run commands
// without asking.
package skill

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/goccy/go-yaml"

	"amai-agent/internal/app/home"
)

const (
	file           = "SKILL.md"
	maxDescription = 1024  // characters, as in the specification
	maxList        = 16000 // characters of all descriptions together
)

// projectDirs are where projects keep skills. The first one wins.
var projectDirs = []string{".agents/skills", ".claude/skills"}

type Skill struct {
	Name        string
	Description string
	Path        string // of its SKILL.md
}

// Dir is what the skill consists of.
func (s Skill) Dir() string { return filepath.Dir(s.Path) }

// Catalog is what a workspace has to offer.
type Catalog struct {
	Skills    []Skill
	LeftOut   []LeftOut
	Untrusted []string // directories of the project that hold skills but are not trusted
}

// LeftOut is a skill that cannot be used, and why.
type LeftOut struct {
	Path string
	Err  error
}

// Find returns the skills of the project around a workspace, if the user trusts
// it, and those of the agent. The closest one with a name wins.
func Find(h home.Home, cfg home.Config, workspace string) Catalog {
	var c Catalog
	root := home.ProjectRoot(workspace)
	for dir := workspace; ; dir = filepath.Dir(dir) {
		for _, name := range projectDirs {
			skills := filepath.Join(dir, name)
			if trusted := h.Trusted(cfg, dir); trusted != "" {
				c.add(skills, trusted)
			} else if found, _ := filepath.Glob(filepath.Join(skills, "*", file)); len(found) > 0 {
				c.Untrusted = append(c.Untrusted, skills)
			}
		}
		if dir == root || dir == filepath.Dir(dir) {
			break
		}
	}
	c.add(h.SkillsDir(), "")
	return c
}

// add collects the skills in dir. What they consist of has to be inside of
// within, if that is given: a link in a project may lead anywhere.
func (c *Catalog) add(dir, within string) {
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.LeftOut = append(c.LeftOut, LeftOut{dir, err})
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name(), file)
		if info, err := os.Stat(path); strings.HasPrefix(e.Name(), ".") || err != nil || !info.Mode().IsRegular() {
			continue
		}
		name := oneLine(e.Name())
		if slices.ContainsFunc(c.Skills, func(s Skill) bool { return s.Name == name }) {
			continue
		}
		description, err := describe(path)
		if err == nil && within != "" && !(home.Inside(within, filepath.Dir(path)) && home.Inside(within, path)) {
			err = errors.New("it is a link to outside of the project")
		}
		if err != nil {
			c.LeftOut = append(c.LeftOut, LeftOut{path, err})
			continue
		}
		c.Skills = append(c.Skills, Skill{Name: name, Description: description, Path: path})
	}
}

var descriptionLine = regexp.MustCompile(`(?m)^description:[ \t]*(\S.*)$`)

// describe reads what a skill says it is for.
func describe(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return "", err
	}
	text := strings.ReplaceAll(strings.TrimPrefix(string(data), "\ufeff"), "\r\n", "\n")
	rest, ok := strings.CutPrefix(text, "---\n")
	head, _, closed := strings.Cut(rest, "\n---")
	if !ok || !closed {
		return "", errors.New("it has no front matter")
	}
	var meta struct {
		Description string `yaml:"description"`
		Manual      bool   `yaml:"disable-model-invocation"`
	}
	if err := yaml.Unmarshal([]byte(head), &meta); err != nil {
		// Often only a colon in a description without quotes.
		m := descriptionLine.FindStringSubmatch(head)
		if m == nil {
			return "", fmt.Errorf("its front matter is not valid: %w", err)
		}
		meta.Description = m[1]
		meta.Manual = regexp.MustCompile(`(?m)^disable-model-invocation:\s*true\b`).MatchString(head)
	}
	switch description := oneLine(meta.Description); {
	case meta.Manual:
		return "", errors.New("it is not for the model to choose (disable-model-invocation)")
	case description == "":
		return "", errors.New("it has no description")
	default:
		return description, nil
	}
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// Text is the list as the backends get it.
func (c Catalog) Text() string {
	if len(c.Skills) == 0 {
		return ""
	}
	limit := maxDescription
	for ; limit > 64; limit /= 2 {
		total := 0
		for _, s := range c.Skills {
			total += min(limit, utf8.RuneCountInString(s.Description))
		}
		if total <= maxList {
			break
		}
	}
	var b strings.Builder
	for _, s := range c.Skills {
		description := s.Description
		if r := []rune(description); len(r) > limit {
			description = string(r[:limit-1]) + "…"
		}
		fmt.Fprintf(&b, "- %s: %s (%s)\n", s.Name, description, s.Path)
	}
	return b.String()
}
