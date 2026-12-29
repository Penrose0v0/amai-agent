package orchestration

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"amai-agent/internal/execution"
	"amai-agent/internal/execution/state/store"
)

// RunJob runs a scheduled job once and returns its session and answer.
func (a *Agent) RunJob(ctx context.Context, j store.Job) (session, answer string, err error) {
	id := j.SessionID
	if id == "" {
		s, err := a.NewSession(ctx, Options{Workspace: j.Workspace, Backend: j.Backend, Model: j.Model, Permissions: j.Permissions, Origin: "job"})
		if err != nil {
			return "", "", err
		}
		id = s.ID
	}
	// The job's own permissions apply even when it continues a session in which
	// somebody allowed more, and nobody is there to ask.
	var refused []string
	m, err := a.Turn(ctx, id, j.Prompt, TurnOptions{Permissions: j.Permissions, Emit: func(e execution.Event) {
		if e.Type == execution.EventDenied {
			refused = append(refused, e.Text)
		}
	}})
	if err == nil && m.Status != store.Complete {
		err = errors.New("the turn was interrupted")
	}
	text := m.Text
	if len(refused) > 0 {
		text = fmt.Sprintf("[refused: %s] %s", strings.Join(refused, "; "), text)
	}
	return id, text, err
}
