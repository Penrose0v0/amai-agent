package server

import (
	"context"
	"crypto/rand"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"amai-agent/internal/execution"
	"amai-agent/internal/execution/state/store"
	"amai-agent/internal/orchestration"
)

// approvalTimeout is how long a question waits for somebody to answer it.
const approvalTimeout = 5 * time.Minute

// event is what connected clients are told about a session.
type event struct {
	Type     execution.EventType `json:"type"`
	Session  string              `json:"session"`
	Text     string              `json:"text,omitempty"`
	Tool     *execution.Tool     `json:"tool,omitempty"`
	Approval *approval           `json:"approval,omitempty"`
	Message  *store.Message      `json:"message,omitempty"`
	Error    *problem            `json:"error,omitempty"`
}

// Events of the server itself, besides those of the execution layer.
const (
	eventStarted  execution.EventType = "started"  // a turn began; text is the prompt
	eventApproval execution.EventType = "approval" // a question, and later its answer
	eventDone     execution.EventType = "done"     // the turn is over
	eventRejected execution.EventType = "rejected" // this client's request was not carried out
)

// approval asks whether an action may run.
type approval struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	Detail  string    `json:"detail,omitempty"`
	Kind    string    `json:"kind,omitempty"`
	Grant   string    `json:"grant,omitempty"` // what allowing it for the session would cover; empty: not possible
	Expires time.Time `json:"expires"`
	Answer  string    `json:"answer,omitempty"` // once it is decided
}

// Answers to an approval. Whatever is not one of the first two refuses.
const (
	allowOnce    = "once"
	allowSession = "session"
	deny         = "deny"
	expired      = "expired" // nobody answered, or nobody was there any more
)

// request is what a client can ask for over its connection.
type request struct {
	Session string            `json:"session"`
	Prompt  string            `json:"prompt"`
	Retry   bool              `json:"retry"`   // replace the last prompt and its answer
	Context string            `json:"context"` // what the user is looking at; for this turn only, not stored
	Images  []execution.Image `json:"images"`
	Cancel  bool              `json:"cancel"`

	Approval string `json:"approval"` // id
	Answer   string `json:"answer"`
}

// client is one connection.
type client struct {
	out  chan any
	drop context.CancelFunc
}

// send never blocks. A client that cannot keep up is disconnected and gets
// everything it missed when it comes back.
func (c *client) send(v any) {
	select {
	case c.out <- v:
	default:
		c.drop()
	}
}

// turns runs turns and tells all connected clients about them. A turn belongs
// to the server and not to the connection that started it.
type turns struct {
	agent *orchestration.Agent
	ctx   context.Context // ends with the server
	wg    sync.WaitGroup

	mu      sync.Mutex
	closed  bool
	clients map[*client]bool
	running map[string]*turn           // by session
	granted map[string]map[string]bool // allowed for the rest of a session; forgotten on restart
}

type turn struct {
	cancel context.CancelFunc
	log    []event                // since the turn began, for clients that connect later
	open   map[string]chan string // questions waiting for an answer, by id

	done  chan struct{} // closed when the fields below are set
	reply store.Message
	err   error
}

func newTurns(ctx context.Context, a *orchestration.Agent) *turns {
	return &turns{agent: a, ctx: ctx, clients: map[*client]bool{}, running: map[string]*turn{}, granted: map[string]map[string]bool{}}
}

// close waits for turns to end; the context of the server ends them.
func (t *turns) close() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	t.wg.Wait()
}

// join adds a client. first builds its first message from what has happened in
// the running turns so far; everything after that follows as single events.
func (t *turns) join(c *client, first func(running map[string][]event) any) {
	t.mu.Lock()
	defer t.mu.Unlock()
	running := map[string][]event{}
	for id, r := range t.running {
		running[id] = slices.Clone(r.log)
	}
	c.send(first(running))
	t.clients[c] = true
}

func (t *turns) leave(c *client) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.clients, c)
	if len(t.clients) > 0 {
		return
	}
	for _, r := range t.running { // nobody is left to answer
		for id := range r.open {
			r.answer(id, expired)
		}
	}
}

// publish needs t.mu.
func (t *turns) publish(session string, e event) {
	e.Session = session
	if r := t.running[session]; r != nil {
		if last := len(r.log) - 1; e.Type == execution.EventText && last >= 0 && r.log[last].Type == execution.EventText {
			r.log[last].Text += e.Text
		} else {
			r.log = append(r.log, e)
		}
	}
	for c := range t.clients {
		c.send(e)
	}
}

func (t *turns) busy() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.running) > 0
}

// start begins a turn and returns without waiting for it.
func (t *turns) start(in request) (*turn, error) {
	if strings.TrimSpace(in.Prompt) == "" {
		return nil, errors.Join(errBadRequest, errors.New("the prompt is empty"))
	}
	s, err := t.agent.Store.Session(t.ctx, in.Session)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return nil, context.Canceled
	}
	if t.running[s.ID] != nil {
		return nil, orchestration.ErrBusy
	}
	ctx, cancel := context.WithCancel(t.ctx)
	r := &turn{cancel: cancel, open: map[string]chan string{}, done: make(chan struct{})}
	t.running[s.ID] = r
	t.publish(s.ID, event{Type: eventStarted, Text: in.Prompt})
	t.wg.Go(func() {
		defer cancel()
		r.reply, r.err = t.agent.Turn(ctx, s.ID, in.Prompt, orchestration.TurnOptions{
			Context: in.Context, Images: in.Images, Retry: in.Retry,
			Emit: func(e execution.Event) {
				t.mu.Lock()
				defer t.mu.Unlock()
				t.publish(s.ID, event{Type: e.Type, Text: e.Text, Tool: e.Tool})
			},
			Approve: func(ctx context.Context, p execution.Permission) bool { return t.ask(ctx, s.ID, r, p) },
		})
		end := event{Type: eventDone}
		if r.reply.Seq > 0 {
			end.Message = &r.reply
		}
		if r.err != nil {
			end.Error = problemOf(r.err)
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		t.publish(s.ID, end)
		delete(t.running, s.ID)
		close(r.done)
	})
	return r, nil
}

func (t *turns) cancel(session string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if r := t.running[session]; r != nil {
		r.cancel()
	}
}

// ask puts a question to everybody who is connected and waits for the first
// answer. Without one the action is refused.
func (t *turns) ask(ctx context.Context, session string, r *turn, p execution.Permission) bool {
	t.mu.Lock()
	if p.Grant != "" && t.granted[session][p.Grant] {
		t.mu.Unlock()
		return true
	}
	if len(t.clients) == 0 {
		t.mu.Unlock()
		return false
	}
	q := approval{ID: rand.Text(), Title: execution.Visible(p.Title), Detail: execution.VisibleLines(p.Detail), Kind: p.Kind,
		Grant: execution.Visible(p.Grant), Expires: time.Now().Add(approvalTimeout)}
	reply := make(chan string, 1)
	r.open[q.ID] = reply
	t.publish(session, event{Type: eventApproval, Approval: &q})
	t.mu.Unlock()

	timer := time.NewTimer(approvalTimeout)
	defer timer.Stop()
	answer := expired
	select {
	case answer = <-reply:
	case <-timer.C:
	case <-ctx.Done():
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	delete(r.open, q.ID)
	if answer == allowSession {
		if p.Grant == "" {
			answer = deny // not on offer
		} else {
			if t.granted[session] == nil {
				t.granted[session] = map[string]bool{}
			}
			t.granted[session][p.Grant] = true
		}
	}
	allowed := answer == allowOnce || answer == allowSession
	if !allowed && answer != expired {
		answer = deny
	}
	decided := q
	decided.Answer = answer
	t.publish(session, event{Type: eventApproval, Approval: &decided})
	return allowed
}

// decide answers a question. One that is not open any more is ignored.
func (t *turns) decide(id, answer string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, r := range t.running {
		r.answer(id, answer)
	}
}

// answer needs the lock of the turns. Only the first answer counts.
func (r *turn) answer(id, answer string) {
	if reply, ok := r.open[id]; ok {
		reply <- answer
		delete(r.open, id)
	}
}

// forget drops what was allowed in a session.
func (t *turns) forget(session string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.granted, session)
}
