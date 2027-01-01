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

// addAgain is how long to wait before a backend that was not ready for a message
// is given it again.
const addAgain = time.Second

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
	Files    []store.File        `json:"files,omitempty"` // that come with the prompt in text
	Err      error               `json:"-"`               // why a turn failed; for people, whoever shows it words it
}

// Events of the hub itself, besides those of the execution layer. With
// execution.EventAdded it says what was added: that which has waited longest.
const (
	EventStarted  execution.EventType = "started"  // a turn began; text is the prompt
	EventWaiting  execution.EventType = "waiting"  // text is to be added to the turn, or becomes the next one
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
	// Add lets the prompt go to the turn that is running in the session.
	// Otherwise the request fails if there is one.
	Add     bool
	Context string
	Images  []execution.Image
	Files   []string // ids
}

// prompt is a request that was accepted.
type prompt struct {
	text    string
	options TurnOptions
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

	waiting []prompt // to be added, or to follow
	adding  bool     // somebody is at it
	ended   context.Context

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

// Start begins a turn and returns without waiting for it. What is added to a
// running one is accepted at once and waits until the backend takes it; if it
// does not before the end of the turn, it is the next one.
func (h *Hub) Start(in Request) (*Running, error) {
	s, err := h.agent.Store.Session(h.ctx, in.Session)
	if err != nil {
		return nil, err
	}
	files, err := h.agent.files(h.ctx, s.ID, in.Files)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Prompt) == "" && len(files) == 0 {
		return nil, ErrNoPrompt
	}
	p := prompt{in.Prompt, TurnOptions{Context: in.Context, Images: in.Images, Files: files, Retry: in.Retry}}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, context.Canceled
	}
	r := h.running[s.ID]
	if r == nil {
		return h.start(s.ID, p), nil
	}
	if !in.Add || in.Retry {
		return nil, ErrBusy
	}
	r.waiting = append(r.waiting, p)
	h.publish(s.ID, Event{Type: EventWaiting, Text: p.text, Files: files})
	if !r.adding {
		r.adding = true
		h.wg.Go(func() { h.add(s.ID, r) })
	}
	return r, nil
}

// start needs h.mu, and that nothing runs in the session.
func (h *Hub) start(session string, p prompt) *Running {
	ctx, cancel := context.WithCancel(h.ctx)
	ended, end := context.WithCancel(context.Background())
	r := &Running{Cancel: cancel, open: map[string]chan string{}, Done: make(chan struct{}), ended: ended}
	h.running[session] = r
	h.publish(session, Event{Type: EventStarted, Text: p.text, Files: p.options.Files})
	o := p.options
	o.Emit = func(e execution.Event) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.publish(session, Event{Type: e.Type, Text: e.Text, Tool: e.Tool})
	}
	o.Approve = func(ctx context.Context, p execution.Permission) Decision { return h.ask(ctx, session, r, p) }
	h.wg.Go(func() {
		defer cancel()
		r.Reply, r.Err = h.agent.Turn(ctx, session, p.text, o)
		over := Event{Type: EventDone, Err: r.Err}
		if r.Reply.Seq > 0 {
			over.Message = &r.Reply
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		end()
		h.publish(session, over)
		delete(h.running, session)
		close(r.Done)
		if len(r.waiting) == 0 {
			return
		}
		next := h.start(session, r.waiting[0])
		for _, p := range r.waiting[1:] {
			next.waiting = append(next.waiting, p)
			h.publish(session, Event{Type: EventWaiting, Text: p.text, Files: p.options.Files})
		}
		if next.adding = len(next.waiting) > 0; next.adding {
			h.wg.Go(func() { h.add(session, next) })
		}
	})
	return r
}

// add gives the backend what is waiting, one after the other, for as long as the
// turn runs.
func (h *Hub) add(session string, r *Running) {
	for {
		h.mu.Lock()
		if len(r.waiting) == 0 || r.ended.Err() != nil {
			r.adding = false
			h.mu.Unlock()
			return
		}
		p := r.waiting[0]
		h.mu.Unlock()
		err := h.agent.Add(r.ended, session, p.text, p.options, func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			r.waiting = r.waiting[1:]
			h.publish(session, Event{Type: execution.EventAdded, Text: p.text, Files: p.options.Files})
		})
		wait := time.After(0)
		switch {
		case err == nil:
		case errors.Is(err, errNotKept):
			slog.Error("a message of the user is missing in the conversation", "session", session, "error", err)
		case errors.Is(err, execution.ErrNoTurn):
			wait = time.After(addAgain)
		default: // then it has to wait for the end
			if !errors.Is(err, errors.ErrUnsupported) {
				slog.Warn("a message was not added to the turn", "session", session, "error", err)
			}
			wait = nil
		}
		select {
		case <-wait:
		case <-r.ended.Done():
		}
	}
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
