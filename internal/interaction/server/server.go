// Package server exposes the agent over HTTP and WebSocket for other clients.
// docs/api.md describes it.
//
// On this machine clients use the token in the data root. Clients on other
// devices only get in over TLS and after they were paired (pairing.go).
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/state/memory"
	"amai-agent/internal/execution/state/store"
	"amai-agent/internal/orchestration"
)

const (
	maxBody      = 1 << 20
	maxPrompt    = 24 << 20 // may contain a screenshot
	pingEvery    = 20 * time.Second
	writeTimeout = 10 * time.Second
)

// Token returns the token for clients on this machine, creating it on first use.
func Token(h home.Home) (string, error) {
	path := filepath.Join(h.CredentialsDir(), "api-token")
	data, err := os.ReadFile(path)
	if err == nil && len(strings.TrimSpace(string(data))) >= 16 {
		return strings.TrimSpace(string(data)), nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	token := rand.Text()
	return token, home.WriteFile(path, []byte(token+"\n"), 0o600)
}

// Server answers clients until its context ends.
type Server struct {
	Agent    *orchestration.Agent
	Backends Backends
	Version  string
	Machine  string // how people call this computer
	// ShowCode displays the code of a client that wants to be paired until ctx
	// ends, and reports if the user refused. May be nil.
	ShowCode func(ctx context.Context, name, code string) (refused bool)
}

// ErrRestart is what Serve returns when the settings have changed: everything
// that depends on them has to be opened anew.
var ErrRestart = errors.New("the settings have changed")

// Serve answers requests on this machine (local) and over TLS from other
// devices. Either may be nil. remote waits for its address if it has to, and
// returns nil when ctx ends.
func (v *Server) Serve(ctx context.Context, local net.Listener, remote func(context.Context) net.Listener) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	token, err := Token(v.Agent.Home)
	if err != nil {
		return err
	}
	cert, fingerprint, err := certificate(v.Agent.Home)
	if err != nil {
		return err
	}
	raw, err := hex.DecodeString(fingerprint)
	if err != nil {
		return err
	}
	s := &api{Server: v, token: token, fingerprint: fingerprint, turns: newTurns(ctx, v.Agent),
		// After the answer is out.
		restart: func() { time.AfterFunc(200*time.Millisecond, func() { cancel(ErrRestart) }) },
		pairing: &pairing{fingerprint: raw, clients: Clients{v.Agent.Home}, show: v.ShowCode}}

	var wg sync.WaitGroup
	serve := func(ln net.Listener, h http.Handler) {
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelDebug),
			BaseContext: func(net.Listener) context.Context { return ctx }} // connections end with the server
		wg.Go(func() {
			if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
				cancel(err)
			}
		})
		wg.Go(func() {
			<-ctx.Done()
			shut, done := context.WithTimeout(context.Background(), 20*time.Second)
			defer done()
			if err := srv.Shutdown(shut); err != nil {
				slog.Warn("server shutdown", "error", err)
			}
		})
	}
	if local != nil {
		serve(local, s.handler(false))
	}
	if remote != nil {
		wg.Go(func() {
			if ln := remote(ctx); ln != nil {
				serve(tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}}), s.handler(true))
			}
		})
	}
	wg.Go(func() { s.remember(ctx, time.Minute, 10*time.Minute) })
	<-ctx.Done()
	wg.Wait()
	s.turns.close()
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
		return cause
	}
	return nil
}

// Origin marks the sessions that clients create.
const Origin = "api"

// remember looks through conversations for something worth keeping once nobody
// has added to them for a while: unlike a chat in a terminal, they have no end.
func (s *api) remember(ctx context.Context, every, idle time.Duration) {
	if !s.Agent.Config.Memory.AutoExtract {
		return
	}
	tried := map[string]time.Time{} // when a session was last used, as of our attempt
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
		now := time.Now()
		list, err := s.Agent.Store.Finished(ctx, Origin, now.Add(-24*time.Hour), now.Add(-idle))
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Error("look for finished sessions", "error", err)
			continue
		}
		for _, v := range list {
			if tried[v.ID].Equal(v.UpdatedAt) {
				continue // it failed, or there was too little to go by
			}
			tried[v.ID] = v.UpdatedAt
			limited, done := context.WithTimeout(ctx, 3*time.Minute)
			saved, err := s.Agent.Extract(limited, v.ID)
			done()
			if err != nil {
				slog.Warn("no memories saved", "session", v.ID, "error", err)
			} else if len(saved) > 0 {
				slog.Info("memories saved", "session", v.ID, "count", len(saved))
			}
		}
	}
}

type api struct {
	*Server
	token       string // of clients on this machine
	fingerprint string
	turns       *turns
	pairing     *pairing
	restart     func()
}

func (s *api) handler(remote bool) http.Handler {
	v1 := http.NewServeMux()
	v1.HandleFunc("GET /v1/stream", s.stream)
	v1.HandleFunc("GET /v1/sessions", s.sessions)
	v1.HandleFunc("POST /v1/sessions", s.createSession)
	v1.HandleFunc("DELETE /v1/sessions/{id}", s.deleteSession)
	v1.HandleFunc("GET /v1/sessions/{id}/messages", s.messages)
	v1.HandleFunc("POST /v1/sessions/{id}/backend", s.switchBackend)
	v1.HandleFunc("POST /v1/sessions/{id}/turns", s.turn)
	v1.HandleFunc("GET /v1/memory", s.memory)
	v1.HandleFunc("GET /v1/jobs", s.jobs)
	v1.HandleFunc("GET /v1/settings", s.settings)
	v1.HandleFunc("PATCH /v1/settings", s.changeSettings)
	v1.HandleFunc("GET /v1/amai", s.amaiState)
	v1.HandleFunc("GET /v1/backends/{name}/setup", s.setup)
	v1.HandleFunc("GET /v1/clients", s.clients)
	v1.HandleFunc("DELETE /v1/clients/{id}", s.removeClient)
	if !remote { // whoever sees the codes can let clients in
		v1.HandleFunc("GET /v1/pairing", func(w http.ResponseWriter, _ *http.Request) { reply(w, http.StatusOK, s.pairing.list()) })
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, http.StatusOK, map[string]string{"status": "ok", "version": s.Version})
	})
	if remote {
		s.pairing.handle(mux)
	}
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r, remote) {
			reply(w, http.StatusUnauthorized, map[string]any{"error": problem{Code: "unauthorized", Message: "missing or wrong bearer token"}})
			return
		}
		v1.ServeHTTP(w, r)
	})
	return mux
}

// authorized reports whether a request may be answered. The token of this
// machine is of no use from another one, and the other way round.
func (s *api) authorized(r *http.Request, remote bool) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || got == "" {
		return false
	}
	if remote {
		return s.pairing.clients.allowed(got)
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Debug("write response", "error", err)
	}
}

// problem is an error as clients see it. The code is for programs.
type problem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

var errBadRequest = errors.New("invalid request")

var problems = []struct {
	err    error
	code   string
	status int
}{
	{store.ErrNotFound, "not_found", http.StatusNotFound},
	{orchestration.ErrBusy, "busy", http.StatusConflict},
	{errBadRequest, "bad_request", http.StatusBadRequest},
	{errPairingBusy, "busy", http.StatusTooManyRequests},
	{errPairingClosed, "closed", http.StatusGone},
	{execution.ErrTimeout, "timeout", http.StatusGatewayTimeout},
	{execution.ErrAuth, "login_required", http.StatusServiceUnavailable},
	{execution.ErrNotInstalled, "not_installed", http.StatusServiceUnavailable},
	{context.Canceled, "canceled", http.StatusServiceUnavailable},
}

func problemOf(err error) *problem {
	for _, p := range problems {
		if errors.Is(err, p.err) {
			return &problem{Code: p.code, Message: err.Error()}
		}
	}
	return &problem{Code: "failed", Message: err.Error()}
}

func fail(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	for _, p := range problems {
		if errors.Is(err, p.err) {
			status = p.status
			break
		}
	}
	reply(w, status, map[string]any{"error": problemOf(err)})
}

func read(w http.ResponseWriter, r *http.Request, limit int64, v any) error {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit)).Decode(v); err != nil {
		return errors.Join(errBadRequest, err)
	}
	return nil
}

func limit(r *http.Request, fallback int) int {
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= 500 {
		return n
	}
	return fallback
}

func (s *api) sessions(w http.ResponseWriter, r *http.Request) {
	list, err := s.Agent.Store.Sessions(r.Context(), limit(r, 50))
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, list)
}

func (s *api) createSession(w http.ResponseWriter, r *http.Request) {
	var in struct{ Workspace, Backend, Model, Permissions string }
	if err := read(w, r, maxBody, &in); err != nil {
		fail(w, err)
		return
	}
	v, err := s.Agent.NewSession(r.Context(), orchestration.Options{
		Workspace: in.Workspace, Backend: in.Backend, Model: in.Model, Permissions: in.Permissions, Origin: Origin})
	if err != nil {
		fail(w, errors.Join(errBadRequest, err))
		return
	}
	reply(w, http.StatusCreated, v)
}

func (s *api) deleteSession(w http.ResponseWriter, r *http.Request) {
	v, err := s.Agent.Store.Session(r.Context(), r.PathValue("id"))
	if err == nil {
		err = s.Agent.DeleteSession(r.Context(), v.ID)
	}
	if err != nil {
		fail(w, err)
		return
	}
	s.turns.forget(v.ID)
	w.WriteHeader(http.StatusNoContent)
}

func (s *api) messages(w http.ResponseWriter, r *http.Request) {
	v, err := s.Agent.Store.Session(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	after, _ := strconv.Atoi(r.URL.Query().Get("after")) // absent or invalid: from the start
	list, err := s.Agent.Store.Messages(r.Context(), v.ID, after)
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, list)
}

func (s *api) switchBackend(w http.ResponseWriter, r *http.Request) {
	var in struct{ Backend, Model string }
	if err := read(w, r, maxBody, &in); err != nil || in.Backend == "" {
		fail(w, errors.Join(errBadRequest, err))
		return
	}
	v, err := s.Agent.Store.Session(r.Context(), r.PathValue("id"))
	if err == nil {
		v, err = s.Agent.SwitchBackend(r.Context(), v, in.Backend, in.Model)
	}
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, v)
}

// turn runs a turn for a client that only wants the answer. The turn ends if
// the client goes away.
func (s *api) turn(w http.ResponseWriter, r *http.Request) {
	in := request{}
	if err := read(w, r, maxPrompt, &in); err != nil {
		fail(w, err)
		return
	}
	in.Session = r.PathValue("id")
	t, err := s.turns.start(in)
	if err != nil {
		fail(w, err)
		return
	}
	select {
	case <-t.done:
	case <-r.Context().Done():
		t.cancel()
		return
	}
	if t.err != nil {
		fail(w, t.err)
		return
	}
	reply(w, http.StatusOK, t.reply)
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
	s.turns.join(c, func(running map[string][]event) any {
		return map[string]any{"type": "hello", "version": s.Version, "machine": s.Machine, "running": running}
	})
	defer s.turns.leave(c)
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
			s.turns.decide(in.Approval, in.Answer)
		case in.Cancel:
			s.turns.cancel(in.Session)
		default:
			if _, err := s.turns.start(in); err != nil {
				c.send(event{Type: eventRejected, Session: in.Session, Error: problemOf(err)})
			}
		}
	}
}

func (s *api) memory(w http.ResponseWriter, r *http.Request) {
	var out any
	var err error
	if q := r.URL.Query().Get("q"); q != "" {
		var hits []memory.Hit
		hits, err = s.Agent.Memory.Search(r.Context(), q, limit(r, 20))
		if hits == nil {
			hits = []memory.Hit{}
		}
		out = hits
	} else {
		out, err = s.Agent.Memory.List()
	}
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, out)
}

func (s *api) jobs(w http.ResponseWriter, r *http.Request) {
	list, err := s.Agent.Store.Jobs(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, list)
}

func (s *api) clients(w http.ResponseWriter, _ *http.Request) {
	list, err := s.pairing.clients.List()
	if err != nil {
		fail(w, err)
		return
	}
	for i := range list {
		list[i].TokenHash = ""
	}
	reply(w, http.StatusOK, list)
}

func (s *api) removeClient(w http.ResponseWriter, r *http.Request) {
	if err := s.pairing.clients.Remove(r.PathValue("id")); err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
