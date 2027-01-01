package server

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"amai-agent/internal/execution"
	"amai-agent/internal/orchestration"
)

// request is what a client can ask for over its connection.
type request struct {
	Session string            `json:"session"`
	Prompt  string            `json:"prompt"`
	Retry   bool              `json:"retry"`   // replace the last prompt and its answer
	Context string            `json:"context"` // what the user is looking at; for this turn only, not stored
	Images  []execution.Image `json:"images"`
	Files   []string          `json:"files"` // ids of files that were uploaded to the session
	Add     bool              `json:"add"`   // to the turn that is running, if there is one
	Cancel  bool              `json:"cancel"`

	Approval string `json:"approval"` // id
	Answer   string `json:"answer"`
}

func (r request) turn() orchestration.Request {
	return orchestration.Request{Session: r.Session, Prompt: r.Prompt, Retry: r.Retry, Context: r.Context, Images: r.Images, Files: r.Files, Add: r.Add}
}

// event is an event as clients see it.
type event struct {
	orchestration.Event
	Error *problem `json:"error,omitempty"`
}

func wire(e orchestration.Event) event {
	if e.Err != nil {
		return event{Event: e, Error: problemOf(e.Err)}
	}
	return event{Event: e}
}

// eventRejected tells one client that its request was not carried out.
const eventRejected execution.EventType = "rejected"

// client is one connection.
type client struct {
	out  chan any
	drop context.CancelFunc
}

func (c *client) Hear(e orchestration.Event) { c.send(wire(e)) }

// send never blocks. A client that cannot keep up is disconnected and gets
// everything it missed when it comes back.
func (c *client) send(v any) {
	select {
	case c.out <- v:
	default:
		c.drop()
	}
}

// stream is how an interactive client stays in touch. It is told everything
// that happens in all sessions, from where the running turns are now, and can
// start and cancel turns and answer questions. Turns go on without it.
func (s *api) stream(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil) // rejects cross-origin browsers
	if err != nil {
		return // Accept has already replied
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxPrompt)
	ctx, cancel := context.WithCancel(r.Context())
	c := &client{out: make(chan any, 256), drop: cancel}
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	s.hub.Join(c, func(turns map[string][]orchestration.Event) {
		running := map[string][]event{}
		for id, log := range turns {
			running[id] = []event{}
			for _, e := range log {
				running[id] = append(running[id], wire(e))
			}
		}
		c.send(map[string]any{"type": "hello", "version": s.Version, "machine": s.Machine, "running": running})
	})
	defer s.hub.Leave(c)
	wg.Go(func() {
		defer cancel()
		ping := time.NewTicker(pingEvery)
		defer ping.Stop()
		for err := error(nil); err == nil; {
			var do func(context.Context) error
			select {
			case <-ctx.Done():
				return
			case v := <-c.out:
				do = func(ctx context.Context) error { return wsjson.Write(ctx, conn, v) }
			case <-ping.C: // also how we learn that a sleeping client is gone
				do = conn.Ping
			}
			if !s.authorized(r, r.TLS != nil) {
				return // removed in the meantime
			}
			limited, done := context.WithTimeout(ctx, writeTimeout)
			err = do(limited)
			done()
		}
	})
	for {
		var in request
		if err := wsjson.Read(ctx, conn, &in); err != nil || !s.authorized(r, r.TLS != nil) {
			return
		}
		switch {
		case in.Approval != "":
			s.hub.Decide(in.Approval, in.Answer)
		case in.Cancel:
			s.hub.Cancel(in.Session)
		default:
			if _, err := s.hub.Start(in.turn()); err != nil {
				c.Hear(orchestration.Event{Type: eventRejected, Session: in.Session, Err: err})
			}
		}
	}
}
