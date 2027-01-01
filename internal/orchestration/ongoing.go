package orchestration

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"amai-agent/internal/execution"
	"amai-agent/internal/execution/state/store"
)

// steerTimeout bounds how long the end of a turn can wait for a message that is
// being added to it.
const steerTimeout = 15 * time.Second

// ongoing are the turns of this process that a backend is answering, by session.
type ongoing struct {
	mu    sync.Mutex
	turns map[string]*running
}

// running is such a turn. What the user adds to it splits it: the answer so far
// belongs to what was asked before, and what follows to what was added.
type running struct {
	store   *store.Store
	id      string // of our session
	session execution.Session
	backend string
	emit    func(execution.Event)

	adding sync.Mutex // held while something is added, and to end the turn
	ended  bool

	mu      sync.Mutex // guards the following, and the order of events
	asked   int        // the last message of the user
	split   bool
	text    strings.Builder // of the answer to it
	sources []store.Source
	coming  *addition // was given to the backend, which has not said yet that it took it
}

type addition struct {
	prompt string
	files  []store.File
	added  func()
	taken  chan struct{} // closed when err is set
	err    error
}

func (o *ongoing) begin(session string, r *running) {
	r.ended = false
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.turns == nil {
		o.turns = map[string]*running{}
	}
	o.turns[session] = r
}

// end waits for what is being added.
func (o *ongoing) end(session string, r *running) {
	r.adding.Lock()
	r.ended = true
	r.adding.Unlock()
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.turns, session)
}

func (r *running) hear(e execution.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e.Type == execution.EventAdded {
		r.take()
		return
	}
	if e.Type == execution.EventText {
		r.text.WriteString(e.Text)
	}
	if e.Tool != nil && e.Tool.Output != "" {
		r.sources = addSources(r.sources, e.Tool.Name, e.Tool.Output)
	}
	r.emit(e)
}

// take splits the turn here if something is coming. It needs r.mu.
func (r *running) take() {
	n := r.coming
	if n == nil {
		return
	}
	r.coming = nil
	defer close(n.taken)
	ctx := context.Background() // it is recorded even if the turn is being cancelled
	n.err = r.store.SetStatus(ctx, r.id, r.asked, store.Complete)
	if text := strings.TrimSpace(r.text.String()); text != "" {
		_, err := r.store.Append(ctx, r.id, store.Message{Role: "assistant", Backend: r.backend, Text: text, Status: store.Complete, Sources: r.sources})
		n.err = errors.Join(n.err, err)
	}
	seq, err := r.store.Append(ctx, r.id, store.Message{Role: "user", Backend: r.backend, Text: n.prompt, Files: n.files, Status: store.Pending})
	if err == nil {
		r.asked = seq
	}
	if n.err = errors.Join(n.err, err); n.err != nil {
		n.err = errors.Join(errNotKept, n.err)
	}
	r.split, r.sources = true, nil
	r.text.Reset()
	n.added()
}

// answer is the part of the whole answer that belongs to the last message.
func (r *running) answer(whole string) string {
	if !r.split {
		return whole
	}
	return strings.TrimSpace(r.text.String())
}

// Add gives the backend another message of the user while it answers one. It
// returns execution.ErrNoTurn if there is no turn, or none that takes messages
// yet. added is called at the place in the order of events where it belongs.
func (a *Agent) Add(ctx context.Context, sessionID, prompt string, o TurnOptions, added func()) error {
	a.ongoing.mu.Lock()
	r := a.ongoing.turns[sessionID]
	a.ongoing.mu.Unlock()
	if r == nil {
		return execution.ErrNoTurn
	}
	r.adding.Lock()
	defer r.adding.Unlock()
	if r.ended || ctx.Err() != nil {
		return execution.ErrNoTurn
	}
	var sent strings.Builder
	if !strings.HasPrefix(prompt, "/") {
		sent.WriteString(duringText)
	}
	a.writeSent(&sent, sessionID, o)
	limited, cancel := context.WithTimeout(ctx, steerTimeout)
	defer cancel()
	n := &addition{prompt: prompt, files: o.Files, added: added, taken: make(chan struct{})}
	r.mu.Lock()
	r.coming = n
	r.mu.Unlock()
	err := a.Layer.Steer(limited, r.session, withContext(sent.String(), prompt), append(a.pictures(sessionID, o.Files), o.Images...))
	if err == nil { // the turn says itself where that was, but may be a little behind
		select {
		case <-n.taken:
		case <-time.After(2 * time.Second):
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		r.take()
	}
	r.coming = nil
	select {
	case <-n.taken:
		return n.err
	default:
		return err
	}
}

// errNotKept means that the backend was given a message that could not be saved.
var errNotKept = errors.New("the message was sent but not saved")
