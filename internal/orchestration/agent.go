// Package orchestration runs conversations: it decides what context a backend
// needs for a turn, coordinates turns that run at the same time and whoever
// watches them, and keeps the agent's memory up to date. It depends on the
// execution interface, never on a particular backend.
package orchestration

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/gofrs/flock"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/state/memory"
	"amai-agent/internal/execution/state/store"
)

// ErrBusy means another process or request is running a turn in the session.
var ErrBusy = errors.New("this session is busy with another turn")

type Agent struct {
	Home    home.Home
	Config  home.Config
	Machine string // how people call this computer
	Store   *store.Store
	Memory  *memory.Memory
	Layer   execution.Layer

	grants  grants
	warming warming
}

// Options for a new session. Empty fields take configured defaults.
type Options struct {
	Workspace   string
	Backend     string
	Model       string
	Permissions string
	Origin      string
}

func (a *Agent) NewSession(ctx context.Context, o Options) (store.Session, error) {
	if o.Workspace == "" {
		o.Workspace = a.Home.Workspace()
	}
	dir, err := home.CheckWorkspace(a.Home.Expand(o.Workspace))
	if err != nil {
		return store.Session{}, err
	}
	s := store.Session{
		ID: home.NewID(), Workspace: a.Home.Portable(dir), Backend: o.Backend, Model: o.Model,
		Permissions: o.Permissions, Origin: o.Origin,
	}
	if s.Backend == "" {
		s.Backend = a.Config.DefaultBackend
	}
	if s.Model == "" {
		s.Model = a.Config.Backends[s.Backend].Model
	}
	if s.Permissions == "" {
		s.Permissions = a.Config.Permissions
	}
	if _, _, err := home.SplitPermissions(s.Permissions); err != nil {
		return s, err
	}
	if s.Origin == "" {
		s.Origin = "chat"
	}
	if err := a.Store.CreateSession(ctx, s); err != nil {
		return s, err
	}
	return a.Store.Session(ctx, s.ID)
}

// Scope is the memory scope of a workspace: the name of its project directory,
// or global for the agent's own default workspace.
func (a *Agent) Scope(workspace string) string {
	if a.Home.Portable(workspace) == a.Home.Portable(a.Home.Workspace()) {
		return memory.Global
	}
	return memory.ProjectScope(filepath.Base(home.ProjectRoot(workspace)))
}

// SwitchBackend moves a session to another backend. The next turn hands over
// whatever that backend has not seen yet.
func (a *Agent) SwitchBackend(ctx context.Context, s store.Session, backend, model string) (store.Session, error) {
	if model == "" {
		model = a.Config.Backends[backend].Model
	}
	s.Backend, s.Model = backend, model
	return s, a.Store.UpdateSession(ctx, s)
}

// SetPermissions changes what a session may do from its next turn on. What was
// allowed for the rest of it no longer counts.
func (a *Agent) SetPermissions(ctx context.Context, s store.Session, permissions string) (store.Session, error) {
	if _, _, err := home.SplitPermissions(permissions); err != nil {
		return s, err
	}
	a.Forget(s.ID)
	s.Permissions = permissions
	return s, a.Store.UpdateSession(ctx, s)
}

// DeleteSession removes a session that nobody is using.
func (a *Agent) DeleteSession(ctx context.Context, id string) error {
	lock, err := a.lock(ctx, id)
	if err != nil {
		return err
	}
	defer lock.Unlock()
	a.Forget(id)
	return a.Store.DeleteSession(ctx, id)
}

// lock keeps other processes and requests out of a session. It waits for this
// process to finish warming it up, or interrupts that when ctx ends.
func (a *Agent) lock(ctx context.Context, sessionID string) (*flock.Flock, error) {
	for {
		a.warming.Lock()
		w := a.warming.sessions[sessionID]
		if w == nil {
			defer a.warming.Unlock()
			return a.tryLock(sessionID)
		}
		a.warming.Unlock()
		select {
		case <-w.done:
		case <-ctx.Done():
			w.cancel()
			<-w.done
		}
	}
}

func (a *Agent) tryLock(sessionID string) (*flock.Flock, error) {
	lock := flock.New(filepath.Join(a.Home.RunDir(), "session-"+sessionID+".lock"))
	if ok, err := lock.TryLock(); err != nil {
		return nil, err
	} else if !ok {
		return nil, ErrBusy
	}
	return lock, nil
}

// TurnOptions say who is watching a turn. The zero value is an unattended turn.
type TurnOptions struct {
	Emit    func(execution.Event)
	Approve func(context.Context, execution.Permission) Decision
	// Reused, if set, hears of actions that an earlier answer allows.
	Reused func(execution.Permission)
	// Permissions, if set, are used instead of the session's own.
	Permissions string
	// Context and Images are what the user is looking at while asking. They go
	// to the backend with this prompt and are not stored here.
	Context string
	Images  []execution.Image
	// Retry replaces the last prompt and its answer.
	Retry bool
}

// Turn sends a prompt to the session's backend and records both sides.
func (a *Agent) Turn(ctx context.Context, sessionID, prompt string, o TurnOptions) (store.Message, error) {
	var none store.Message
	if strings.TrimSpace(prompt) == "" {
		return none, ErrNoPrompt
	}
	emit := o.Emit
	if emit == nil {
		emit = func(execution.Event) {}
	}
	lock, err := a.lock(ctx, sessionID)
	if err != nil {
		return none, err
	}
	defer lock.Unlock()
	// What was asked and what came of it are recorded even if the caller has gone away.
	record := context.WithoutCancel(ctx)

	s, err := a.Store.Session(record, sessionID)
	if err != nil {
		return none, err
	}
	dir, err := home.CheckWorkspace(a.Home.Expand(s.Workspace))
	if err != nil {
		return none, err
	}
	history, err := a.Store.Messages(record, s.ID, 0)
	if err != nil {
		return none, err
	}
	for i, m := range history {
		if m.Status == store.Pending { // we hold the lock, so its turn died
			history[i].Status = store.Interrupted
			if err := a.Store.SetStatus(record, s.ID, m.Seq, store.Interrupted); err != nil {
				return none, err
			}
		}
	}
	if o.Retry {
		if err := a.Store.Rewind(record, s.ID); err != nil {
			return none, err
		}
		if history, err = a.Store.Messages(record, s.ID, 0); err != nil {
			return none, err
		}
	}
	permissions := s.Permissions
	if o.Permissions != "" {
		permissions = o.Permissions
	}
	native, err := a.Store.Native(record, s.ID, s.Backend)
	if err != nil {
		return none, err
	}
	if s.Title == "" {
		s.Title = title(prompt)
		if err := a.Store.UpdateSession(record, s); err != nil {
			return none, err
		}
	}
	seq, err := a.Store.Append(record, s.ID, store.Message{Role: "user", Backend: s.Backend, Text: prompt, Status: store.Pending})
	if err != nil {
		return none, err
	}

	scope := a.Scope(dir)
	var sources []store.Source
	watch := func(e execution.Event) {
		if e.Tool != nil && e.Tool.Output != "" {
			sources = addSources(sources, e.Tool.Name, e.Tool.Output)
		}
		emit(e)
	}
	var result execution.Result
	for attempt := 0; ; attempt++ {
		text, injected, cerr := a.message(ctx, s, dir, scope, native, history, prompt, o.Context)
		if cerr != nil {
			return none, errors.Join(cerr, a.Store.SetStatus(record, s.ID, seq, store.Failed))
		}
		result, err = a.Layer.Prompt(ctx, execution.Session{
			Backend: s.Backend, Model: s.Model, Workspace: dir, Permissions: permissions, Tag: s.ID, Scope: scope,
			Name: nativeName(s.ID, native),
		}, execution.Turn{Text: text, Images: o.Images, Resume: native.SessionID, Emit: watch, Approve: a.approver(s.ID, o)})
		if errors.Is(err, execution.ErrContextLost) && attempt == 0 {
			if native.SessionID != "" { // otherwise it was only warmed up, and nothing is lost
				emit(execution.Event{Type: execution.EventNotice, Text: s.Backend + " no longer has this session; continuing in a new one from the saved conversation"})
			}
			native = store.Native{Generation: native.Generation + 1, Injected: map[string]string{}}
			continue
		}
		native.Injected = injected
		break
	}

	if err != nil && result.SessionID == "" { // the backend never received the prompt
		return none, errors.Join(err, a.Store.SetStatus(record, s.ID, seq, store.Failed))
	}
	status := store.Complete
	if err != nil || result.StopReason == "cancelled" {
		status = store.Interrupted
	}
	reply := store.Message{Role: "assistant", Backend: s.Backend, Text: result.Text, Status: status, Sources: sources}
	serr := a.Store.SetStatus(record, s.ID, seq, status)
	if reply.Seq, native.LastSeq = seq, seq; reply.Text != "" && serr == nil {
		reply.Seq, serr = a.Store.Append(record, s.ID, reply)
		native.LastSeq = reply.Seq
	}
	native.SessionID = result.SessionID
	if result.Compacted {
		native.Injected = map[string]string{} // compaction may have dropped the memories: give them again
	}
	return reply, errors.Join(err, serr, a.Store.SaveNative(record, s.ID, s.Backend, native))
}

// nativeName is what the execution layer knows a backend's session by.
func nativeName(id string, native store.Native) string {
	return fmt.Sprintf("amai-%s-g%d", id, native.Generation)
}

func title(prompt string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(prompt), "\n")
	return clip(line, 60)
}

// clip shortens text to n characters, keeping its beginning.
func clip(text string, n int) string {
	if utf8.RuneCountInString(text) <= n {
		return text
	}
	return string([]rune(text)[:n-1]) + "…"
}
