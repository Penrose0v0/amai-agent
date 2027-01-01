package orchestration

import (
	"context"
	"errors"
	"sync"
	"time"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/state/store"
)

// warmTimeout bounds how long a prompt may have to wait for a backend that does
// not get ready.
const warmTimeout = time.Minute

// warming are the sessions whose backend this process is starting ahead of a prompt.
type warming struct {
	sync.Mutex
	sessions map[string]*warmup
}

type warmup struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Warm gets the backend of a session ready for a prompt that is likely to come.
// It does nothing if the session is in use, since its backend is running then.
// Turns that begin in the meantime wait for it.
func (a *Agent) Warm(ctx context.Context, sessionID string) error {
	ctx, cancel := context.WithTimeout(ctx, warmTimeout)
	defer cancel()
	a.warming.Lock()
	if a.warming.sessions[sessionID] != nil {
		a.warming.Unlock()
		return nil
	}
	lock, err := a.tryLock(sessionID)
	if err != nil {
		a.warming.Unlock()
		if errors.Is(err, ErrBusy) {
			return nil
		}
		return err
	}
	w := &warmup{cancel: cancel, done: make(chan struct{})}
	if a.warming.sessions == nil {
		a.warming.sessions = map[string]*warmup{}
	}
	a.warming.sessions[sessionID] = w
	a.warming.Unlock()
	defer func() {
		a.warming.Lock()
		defer a.warming.Unlock()
		lock.Unlock()
		delete(a.warming.sessions, sessionID)
		close(w.done)
	}()

	s, err := a.Store.Session(ctx, sessionID)
	if err != nil {
		return err
	}
	dir, err := home.CheckWorkspace(a.Home.Expand(s.Workspace))
	if err != nil {
		return err
	}
	native, err := a.Store.Native(ctx, s.ID, s.Backend)
	if err != nil {
		return err
	}
	warm := func() error {
		return a.Layer.Warm(ctx, execution.Session{
			Backend: s.Backend, Model: s.Model, Effort: s.Effort, Workspace: dir, Permissions: s.Permissions, Tag: s.ID, Scope: a.Scope(dir),
			Name: nativeName(s.ID, native),
		}, native.SessionID)
	}
	if err = warm(); !errors.Is(err, execution.ErrContextLost) {
		return err
	}
	// As in Turn: the next one hands over the conversation so far.
	native = store.Native{Generation: native.Generation + 1, Injected: map[string]string{}}
	if err := a.Store.SaveNative(ctx, s.ID, s.Backend, native); err != nil {
		return err
	}
	return warm()
}
