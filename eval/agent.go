package main

import (
	"bytes"
	"cmp"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution/state/memory"
)

//go:embed agent.json
var agentData []byte

type scenario struct {
	ID       string            `json:"id"`
	Type     string            `json:"type"`
	Memories []note            `json:"memories"`
	Filler   int               `json:"filler"` // unrelated entries on top
	Files    map[string]string `json:"files"`  // in the project
	Sessions []struct {        // earlier conversations; memories are extracted after each
		Dir     string   `json:"dir"`
		Prompts []string `json:"prompts"`
	} `json:"sessions"`
	Stored    []string `json:"stored"`     // each must match an entry afterwards
	NotStored []string `json:"not_stored"` // none may match an entry
	MaxStored *int     `json:"max_stored"`
	Ask       string   `json:"ask"` // in a new session
	Expect    []string `json:"expect"`
	Reject    []string `json:"reject"`
	Search    bool     `json:"search"`  // the question needs memory_search
	Control   bool     `json:"control"` // also ask without any memory
}

type outcome struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Failed   string   `json:"failed,omitempty"`  // the product did not finish; not counted
	Replies  []string `json:"replies,omitempty"` // in the earlier sessions
	Added    []string `json:"added,omitempty"`
	StoredOK *bool    `json:"stored_ok,omitempty"`
	Answer   string   `json:"answer,omitempty"`
	Tools    []string `json:"tools,omitempty"`
	AnswerOK *bool    `json:"answer_ok,omitempty"`
	Control  string   `json:"control,omitempty"`
	CtlOK    *bool    `json:"control_ok,omitempty"`
	Seconds  float64  `json:"seconds,omitempty"`
	Context  int      `json:"context_chars,omitempty"`
	Tokens   int      `json:"input_tokens,omitempty"`
}

const agentModel = "haiku"

// agent runs every scenario once with the built program, the installed runtime
// and the current user's Claude Code login, each with a data root of its own.
func agent() (*Report, error) {
	var all []scenario
	if err := json.Unmarshal(agentData, &all); err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp("", "amai-eval-")
	if err != nil {
		return nil, err
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return nil, err
	}
	defer os.RemoveAll(root)
	defer func() { // the sessions Claude Code kept for these directories
		left, _ := filepath.Glob(claudeDir(root) + "-*")
		for _, dir := range left {
			os.RemoveAll(dir)
		}
	}()

	out := make([]outcome, len(all))
	slots := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for i, s := range all {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			o, err := play(filepath.Join(root, s.ID), s)
			if err != nil {
				o.Failed = err.Error()
			}
			out[i] = o
		})
	}
	wg.Wait()

	var t tally
	for _, o := range out {
		t.yes("completed", "all", o.Failed == "")
		if o.Failed != "" {
			continue
		}
		s := all[slices.IndexFunc(all, func(s scenario) bool { return s.ID == o.ID })]
		if o.StoredOK != nil {
			t.yes("memory as it should be", o.Type, *o.StoredOK)
		}
		if o.AnswerOK != nil {
			t.yes("answer right", o.Type, *o.AnswerOK)
			t.yes("answer right", "all", *o.AnswerOK)
			searched := slices.Contains(o.Tools, "mcp__amai-agent__memory_search")
			t.yes("memory_search used", map[bool]string{true: "needed", false: "not needed"}[s.Search], searched)
			t.add("seconds per answer", "all", o.Seconds)
			t.add("characters of context added", "all", float64(o.Context))
			t.add("input tokens, first request", "all", float64(o.Tokens))
		}
		if o.CtlOK != nil {
			t.yes("answer right, same questions", "with memory", *o.AnswerOK)
			t.yes("answer right, same questions", "without memory", *o.CtlOK)
		}
	}
	version, _ := exec.Command("claude", "--version").Output()
	return &Report{Settings: map[string]any{"model": agentModel, "claude": strings.TrimSpace(string(version))}, Metrics: t.means(), Cases: out}, nil
}

func play(root string, s scenario) (outcome, error) {
	o := outcome{ID: s.ID, Type: s.Type}
	b, err := newBox(filepath.Join(root, "with"))
	if err != nil {
		return o, err
	}
	notes := append(slices.Clone(s.Memories), filler(s.Filler)...)
	for i := range notes { // ids as the product makes them; "old" read as a label
		notes[i].ID = fmt.Sprintf("%s-%08x", time.Now().AddDate(0, 0, -notes[i].Days).Format("20060102"), 0x5a17c3+i*7919)
	}
	if err := writeNotes(b.home, notes); err != nil {
		return o, err
	}
	for name, text := range s.Files {
		if err := os.WriteFile(filepath.Join(b.root, "harbor", name), []byte(text), 0o600); err != nil {
			return o, err
		}
	}
	before, err := b.entries()
	if err != nil {
		return o, err
	}
	for _, earlier := range s.Sessions {
		dir, session := cmp.Or(earlier.Dir, "harbor"), ""
		for _, prompt := range earlier.Prompts {
			r, err := b.ask(dir, session, prompt)
			if err != nil {
				return o, err
			}
			session = r.session
			o.Replies = append(o.Replies, r.answer)
		}
		if _, _, err := b.run(dir, "memory", "extract", session); err != nil {
			return o, err
		}
	}
	after, err := b.entries()
	if err != nil {
		return o, err
	}
	for id, text := range after {
		if before[id] != text {
			o.Added = append(o.Added, text)
		}
	}
	slices.Sort(o.Added)
	if len(s.Stored)+len(s.NotStored) > 0 || s.MaxStored != nil {
		ok := s.MaxStored == nil || len(o.Added) <= *s.MaxStored
		for _, p := range s.Stored {
			ok = ok && anyMatch(after, p)
		}
		for _, p := range s.NotStored {
			ok = ok && !anyMatch(after, p)
		}
		o.StoredOK = &ok
	}
	if s.Ask == "" {
		return o, nil
	}
	r, err := b.ask("harbor", "", s.Ask)
	if err != nil {
		return o, err
	}
	ok := right(s, r.answer)
	o.Answer, o.AnswerOK, o.Tools, o.Seconds, o.Context, o.Tokens = r.answer, &ok, r.tools, r.seconds, r.context, r.tokens
	if s.Control {
		b, err := newBox(filepath.Join(root, "without"))
		if err != nil {
			return o, err
		}
		r, err := b.ask("harbor", "", s.Ask)
		if err != nil {
			return o, err
		}
		ok := right(s, r.answer)
		o.Control, o.CtlOK = r.answer, &ok
	}
	return o, nil
}

func right(s scenario, answer string) bool {
	for _, p := range s.Expect {
		if !regexp.MustCompile(p).MatchString(answer) {
			return false
		}
	}
	for _, p := range s.Reject {
		if regexp.MustCompile(p).MatchString(answer) {
			return false
		}
	}
	return true
}

func anyMatch(entries map[string]string, pattern string) bool {
	re := regexp.MustCompile(pattern)
	for _, text := range entries {
		if re.MatchString(text) {
			return true
		}
	}
	return false
}

// box is one data root with two projects, harbor and lantern.
type box struct {
	root string
	home home.Home
}

func newBox(root string) (*box, error) {
	b := &box{root: root, home: home.Home{Root: filepath.Join(root, "data")}}
	for _, dir := range []string{"data", "harbor", "lantern"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			return nil, err
		}
	}
	user, err := home.Resolve("")
	if err != nil {
		return nil, err
	}
	if err := os.Symlink(filepath.Join(user.Root, "runtime"), filepath.Join(b.home.Root, "runtime")); err != nil {
		return nil, err
	}
	config := fmt.Sprintf("warm_ttl = \"2s\"\n[backends.claude]\nmodel = %q\n", agentModel)
	return b, os.WriteFile(b.home.ConfigFile(), []byte(config), 0o600)
}

func (b *box) entries() (map[string]string, error) {
	m, err := memory.Open(b.home)
	if err != nil {
		return nil, err
	}
	defer m.Close()
	list, err := m.List()
	out := map[string]string{}
	for _, e := range list {
		out[e.ID] = e.Text
	}
	return out, err
}

func (b *box) run(dir string, args ...string) (stdout, stderr string, err error) {
	bin, err := filepath.Abs("bin/amai-agent")
	if err != nil {
		return "", "", err
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = filepath.Join(b.root, dir)
	cmd.Env = append(os.Environ(), "AMAI_AGENT_HOME="+b.home.Root)
	var errs bytes.Buffer
	cmd.Stderr = &errs
	out, err := cmd.Output()
	if err != nil {
		err = fmt.Errorf("amai-agent %q: %w: %s", args, err, strings.TrimSpace(errs.String()))
	}
	return string(out), errs.String(), err
}

type reply struct {
	session, answer string
	tools           []string
	seconds         float64
	context, tokens int
}

func (b *box) ask(dir, session, prompt string) (reply, error) {
	args := []string{"run", "--json"}
	if session != "" {
		args = append(args, "-r", session)
	}
	start := time.Now()
	out, _, err := b.run(dir, append(args, prompt)...)
	if err != nil {
		return reply{}, err
	}
	r := reply{seconds: round(time.Since(start).Seconds())}
	var printed map[string]any
	if err := json.Unmarshal([]byte(out), &printed); err != nil {
		return r, err
	}
	r.session, _ = printed["session"].(string)
	r.answer, _ = printed["text"].(string)
	if r.session == "" || r.answer == "" {
		return r, fmt.Errorf("unexpected output: %s", out)
	}
	return r, r.inspect(filepath.Join(b.root, dir))
}

// inspect reads Claude Code's own record of the latest session of a directory.
func (r *reply) inspect(workspace string) error {
	files, _ := filepath.Glob(filepath.Join(claudeDir(workspace), "*.jsonl"))
	if len(files) == 0 {
		return fmt.Errorf("no Claude Code session for %s", workspace)
	}
	slices.SortFunc(files, func(a, b string) int { return modified(b).Compare(modified(a)) })
	data, err := os.ReadFile(files[0])
	if err != nil {
		return err
	}
	for line := range bytes.Lines(data) {
		var e struct {
			Type    string `json:"type"`
			Message struct {
				Content json.RawMessage `json:"content"`
				Usage   struct {
					Input   int `json:"input_tokens"`
					Created int `json:"cache_creation_input_tokens"`
					Read    int `json:"cache_read_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		var parts []struct{ Type, Text, Name string }
		json.Unmarshal(e.Message.Content, &parts) // a plain string has no parts
		for _, p := range parts {
			switch {
			case p.Type == "tool_use":
				r.tools = append(r.tools, p.Name)
			case e.Type == "user" && p.Type == "text" && r.context == 0:
				if at := strings.Index(p.Text, "</amai-agent-context>"); at > 0 {
					r.context = utf8.RuneCountInString(p.Text[:at])
				}
			}
		}
		if u := e.Message.Usage; e.Type == "assistant" && r.tokens == 0 {
			r.tokens = u.Input + u.Created + u.Read
		}
	}
	return nil
}

func modified(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

// claudeDir is where Claude Code keeps its sessions for a directory.
func claudeDir(workspace string) string {
	user, _ := os.UserHomeDir()
	return filepath.Join(user, ".claude", "projects", regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(workspace, "-"))
}
