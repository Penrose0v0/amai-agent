package orchestration

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"amai-agent/internal/execution"
	"amai-agent/internal/execution/state/store"
)

// approvalTimeout is how long a question waits for somebody to answer it.
const approvalTimeout = 5 * time.Minute

// ErrNoPrompt means there is nothing to send.
var ErrNoPrompt = errors.New("the prompt is empty")

// Event is what listeners are told about a session.
type Event struct {
	Type     execution.EventType `json:"type"`
	Session  string              `json:"session"`
	Text     string              `json:"text,omitempty"`
	Tool     *execution.Tool     `json:"tool,omitempty"`
	Approval *Approval           `json:"approval,omitempty"`
	Message  *store.Message      `json:"message,omitempty"`
	Err      error               `json:"-"` // why a turn failed; for people, whoever shows it words it
}

// Events of the hub itself, besides those of the execution layer.
const (
	EventStarted  execution.EventType = "started"  // a turn began; text is the prompt
	EventApproval execution.EventType = "approval" // a question, and later its answer
	EventDone     execution.EventType = "done"     // the turn is over
)

// Approval asks whether an action may run.
type Approval struct {
	ID      string    `json:"id"`
	Title   string    `json:"title"`
	Detail  string    `json:"detail,omitempty"`
	Kind    string    `json:"kind,omitempty"`
	Machine string    `json:"machine,omitempty"` // the user's device where it would happen; empty: the agent's computer
	Grant   string    `json:"grant,omitempty"`   // what allowing it for the session would cover; empty: not possible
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

// Request starts a turn.
type Request struct {
	Session string
	Prompt  string
	Retry   bool
	Context string
	Images  []execution.Image
}

// Listener hears everything that happens in all sessions. Hear must not block.
type Listener interface{ Hear(Event) }

// Hub runs turns and tells everybody who listens about them. A turn belongs to
// the hub and not to whoever started it.
type Hub struct {
	agent *Agent
	ctx   context.Context // ends the turns
	wg    sync.WaitGroup

	mu        sync.Mutex
	closed    bool
	listeners map[Listener]bool
	running   map[string]*Running // by session
}

// Running is a turn that was started.
type Running struct {
	Cancel context.CancelFunc
	Done   chan struct{} // closed when the fields below are set
	Reply  store.Message
	Err    error

	log  []Event                // since the turn began, for those who join later
	open map[string]chan string // questions waiting for an answer, by id
}

func NewHub(ctx context.Context, a *Agent) *Hub {
	return &Hub{agent: a, ctx: ctx, listeners: map[Listener]bool{}, running: map[string]*Running{}}
}

// Close waits for turns to end; the context of the hub ends them.
func (h *Hub) Close() {
	h.mu.Lock()
	h.closed = true
	h.mu.Unlock()
	h.wg.Wait()
}

// Join adds a listener. first is given what has happened in the running turns so
// far; everything after that follows as single events.
func (h *Hub) Join(l Listener, first func(running map[string][]Event)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	running := map[string][]Event{}
	for id, r := range h.running {
		running[id] = slices.Clone(r.log)
	}
	first(running)
	h.listeners[l] = true
}

func (h *Hub) Leave(l Listener) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.listeners, l)
	if len(h.listeners) > 0 {
		return
	}
	for _, r := range h.running { // nobody is left to answer
		for id := range r.open {
			r.answer(id, expired)
		}
	}
}

// publish needs h.mu.
func (h *Hub) publish(session string, e Event) {
	e.Session = session
	if r := h.running[session]; r != nil {
		if last := len(r.log) - 1; e.Type == execution.EventText && last >= 0 && r.log[last].Type == execution.EventText {
			r.log[last].Text += e.Text
		} else {
			r.log = append(r.log, e)
		}
	}
	for l := range h.listeners {
		l.Hear(e)
	}
}

// Busy reports whether any turn is running.
func (h *Hub) Busy() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.running) > 0
}

// Start begins a turn and returns without waiting for it.
func (h *Hub) Start(in Request) (*Running, error) {
	if strings.TrimSpace(in.Prompt) == "" {
		return nil, ErrNoPrompt
	}
	s, err := h.agent.Store.Session(h.ctx, in.Session)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, context.Canceled
	}
	if h.running[s.ID] != nil {
		return nil, ErrBusy
	}
	ctx, cancel := context.WithCancel(h.ctx)
	r := &Running{Cancel: cancel, open: map[string]chan string{}, Done: make(chan struct{})}
	h.running[s.ID] = r
	h.publish(s.ID, Event{Type: EventStarted, Text: in.Prompt})
	h.wg.Go(func() {
		defer cancel()
		r.Reply, r.Err = h.agent.Turn(ctx, s.ID, in.Prompt, TurnOptions{
			Context: in.Context, Images: in.Images, Retry: in.Retry,
			Emit: func(e execution.Event) {
				h.mu.Lock()
				defer h.mu.Unlock()
				h.publish(s.ID, Event{Type: e.Type, Text: e.Text, Tool: e.Tool})
			},
			Approve: func(ctx context.Context, p execution.Permission) Decision { return h.ask(ctx, s.ID, r, p) },
		})
		end := Event{Type: EventDone, Err: r.Err}
		if r.Reply.Seq > 0 {
			end.Message = &r.Reply
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		h.publish(s.ID, end)
		delete(h.running, s.ID)
		close(r.Done)
	})
	return r, nil
}

// Warm gets the backend of a session ready and returns without waiting for it.
// If that fails, so will the next turn, and it says why.
func (h *Hub) Warm(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.wg.Go(func() {
		if err := h.agent.Warm(h.ctx, session); err != nil && h.ctx.Err() == nil {
			slog.Warn("the backend was not warmed up", "session", session, "error", err)
		}
	})
}

// Cancel ends the turn that runs in a session, if there is one.
func (h *Hub) Cancel(session string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r := h.running[session]; r != nil {
		r.Cancel()
	}
}

// ask puts a question to everybody who listens and waits for the first answer.
// Without one the action is refused.
func (h *Hub) ask(ctx context.Context, session string, r *Running, p execution.Permission) Decision {
	h.mu.Lock()
	if len(h.listeners) == 0 {
		h.mu.Unlock()
		return Deny
	}
	q := Approval{ID: rand.Text(), Title: execution.Visible(p.Title), Detail: execution.VisibleLines(p.Detail), Kind: p.Kind,
		Machine: execution.Visible(p.Machine), Grant: execution.Visible(p.Grant), Expires: time.Now().Add(approvalTimeout)}
	reply := make(chan string, 1)
	r.open[q.ID] = reply
	h.publish(session, Event{Type: EventApproval, Approval: &q})
	h.mu.Unlock()

	timer := time.NewTimer(approvalTimeout)
	defer timer.Stop()
	answer := expired
	select {
	case answer = <-reply:
	case <-timer.C:
	case <-ctx.Done():
	}

	decision := Deny
	switch {
	case answer == allowOnce:
		decision = AllowOnce
	case answer == allowSession && p.Grant != "": // otherwise it is not on offer
		decision = AllowSession
	case answer != expired:
		answer = deny
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(r.open, q.ID)
	decided := q
	decided.Answer = answer
	h.publish(session, Event{Type: EventApproval, Approval: &decided})
	return decision
}

// Decide answers a question. One that is not open any more is ignored.
func (h *Hub) Decide(id, answer string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.running {
		r.answer(id, answer)
	}
}

// answer needs the lock of the hub. Only the first answer counts.
func (r *Running) answer(id, answer string) {
	if reply, ok := r.open[id]; ok {
		reply <- answer
		delete(r.open, id)
	}
}
