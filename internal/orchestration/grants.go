package orchestration

import (
	"context"
	"sync"

	"amai-agent/internal/execution"
)

// Decision is somebody's answer to whether an action may run.
type Decision int

const (
	Deny Decision = iota
	AllowOnce
	AllowSession // and everything else with the same grant, if it has one
)

// grants is what was allowed for the rest of a session. It is kept in memory
// only: a session continued later, or on another machine, asks again.
type grants struct {
	mu      sync.Mutex
	allowed map[string]map[string]bool // by session
}

func (g *grants) has(session, grant string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return grant != "" && g.allowed[session][grant]
}

func (g *grants) add(session, grant string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.allowed == nil {
		g.allowed = map[string]map[string]bool{}
	}
	if g.allowed[session] == nil {
		g.allowed[session] = map[string]bool{}
	}
	g.allowed[session][grant] = true
}

// Forget drops what was allowed for the rest of a session.
func (a *Agent) Forget(session string) {
	a.grants.mu.Lock()
	defer a.grants.mu.Unlock()
	delete(a.grants.allowed, session)
}

// approver is what the execution layer asks. Without anybody to ask it is nil,
// and earlier answers do not count either: they were given for a conversation
// with somebody present.
func (a *Agent) approver(session string, o TurnOptions) func(context.Context, execution.Permission) bool {
	if o.Approve == nil {
		return nil
	}
	return func(ctx context.Context, p execution.Permission) bool {
		if a.grants.has(session, p.Grant) {
			if o.Reused != nil {
				o.Reused(p)
			}
			return true
		}
		switch o.Approve(ctx, p) {
		case AllowOnce:
			return true
		case AllowSession:
			if p.Grant == "" {
				return false // not on offer
			}
			if ctx.Err() == nil {
				a.grants.add(session, p.Grant)
			}
			return true
		}
		return false
	}
}
