// Package server exposes the agent over HTTP and WebSocket for other clients.
// docs/api.md describes it.
//
// On this machine clients use the token in the data root. Clients on other
// devices only get in over TLS and after they were paired (pairing.go).
package server

import (
	"cmp"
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
	s := &api{Server: v, token: token, fingerprint: fingerprint, hub: orchestration.NewHub(ctx, v.Agent),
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
	wg.Go(func() { s.Agent.ExtractIdle(ctx, Origin, time.Minute, 10*time.Minute) })
	<-ctx.Done()
	wg.Wait()
	s.hub.Close()
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
		return cause
	}
	return nil
}

// Origin marks the sessions that clients create.
const Origin = "api"

type api struct {
	*Server
	token       string // of clients on this machine
	fingerprint string
	hub         *orchestration.Hub
	pairing     *pairing
	restart     func()
	models      models
}

func (s *api) handler(remote bool) http.Handler {
	v1 := http.NewServeMux()
	v1.HandleFunc("GET /v1/stream", s.stream)
	v1.HandleFunc("GET /v1/sessions", s.sessions)
	v1.HandleFunc("POST /v1/sessions", s.createSession)
	v1.HandleFunc("DELETE /v1/sessions/{id}", s.deleteSession)
	v1.HandleFunc("GET /v1/sessions/{id}/messages", s.messages)
	v1.HandleFunc("PATCH /v1/sessions/{id}", s.changeSession)
	v1.HandleFunc("POST /v1/sessions/{id}/backend", s.switchBackend)
	v1.HandleFunc("POST /v1/sessions/{id}/turns", s.turn)
	v1.HandleFunc("POST /v1/sessions/{id}/files", s.addFile)
	v1.HandleFunc("GET /v1/sessions/{id}/files/{file}", s.file)
	v1.HandleFunc("GET /v1/sessions/{id}/picture", s.picture)
	v1.HandleFunc("POST /v1/warm", s.warm)
	v1.HandleFunc("GET /v1/memory", s.memory)
	v1.HandleFunc("GET /v1/jobs", s.jobs)
	v1.HandleFunc("GET /v1/settings", s.settings)
	v1.HandleFunc("PATCH /v1/settings", s.changeSettings)
	v1.HandleFunc("GET /v1/amai", s.amaiState)
	v1.HandleFunc("GET /v1/backends/{name}/models", s.listModels)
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
	{orchestration.ErrNoPrompt, "bad_request", http.StatusBadRequest},
	{orchestration.ErrNoFile, "no_file", http.StatusNotFound},
	{orchestration.ErrFiles, "too_many_files", http.StatusBadRequest},
	{errTooLarge, "too_large", http.StatusRequestEntityTooLarge},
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
	if q := r.URL.Query().Get("q"); q != "" {
		found, err := s.Agent.Store.Search(r.Context(), q, limit(r, 50))
		if err != nil {
			fail(w, err)
			return
		}
		reply(w, http.StatusOK, found)
		return
	}
	list, err := s.Agent.Store.Sessions(r.Context(), limit(r, 50))
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, list)
}

// newSession is what a client can choose for a new session.
type newSession struct{ Workspace, Backend, Model, Effort, Permissions string }

func (s *api) create(ctx context.Context, in newSession) (store.Session, error) {
	if in.Backend != "" {
		if err := s.checkBackend(in.Backend); err != nil {
			return store.Session{}, err
		}
	}
	v, err := s.Agent.NewSession(ctx, orchestration.Options{
		Workspace: in.Workspace, Backend: in.Backend, Model: in.Model, Effort: in.Effort, Permissions: in.Permissions, Origin: Origin})
	if err != nil {
		return v, errors.Join(errBadRequest, err)
	}
	return v, nil
}

func (s *api) createSession(w http.ResponseWriter, r *http.Request) {
	var in newSession
	err := read(w, r, maxBody, &in)
	var v store.Session
	if err == nil {
		v, err = s.create(r.Context(), in)
	}
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusCreated, v)
}

// warm gets ready for a prompt that the client expects, in a session or in a new
// one. It is one request, so that no session is left behind where it is unknown.
func (s *api) warm(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Session string
		newSession
	}
	err := read(w, r, maxBody, &in)
	var v store.Session
	switch {
	case err != nil:
	case in.Session != "":
		v, err = s.Agent.Store.Session(r.Context(), in.Session)
	default:
		v, err = s.create(r.Context(), in.newSession)
	}
	if err != nil {
		fail(w, err)
		return
	}
	s.hub.Warm(v.ID)
	reply(w, http.StatusAccepted, v)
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
	if err := errors.Join(read(w, r, maxBody, &in), s.checkBackend(in.Backend)); err != nil {
		fail(w, err)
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

// changeSession changes the title of a session, and from the next turn on who
// answers in it and what they may do. A backend without a model gets the
// configured one.
func (s *api) changeSession(w http.ResponseWriter, r *http.Request) {
	var in struct {
		orchestration.Settings
		Backend, Model, Permissions string
	}
	if err := read(w, r, maxBody, &in); err != nil {
		fail(w, err)
		return
	}
	if in.Backend != "" {
		if err := s.checkBackend(in.Backend); err != nil {
			fail(w, err)
			return
		}
	}
	v, err := s.Agent.Store.Session(r.Context(), r.PathValue("id"))
	if err == nil && in.Permissions != "" {
		if v, err = s.Agent.SetPermissions(r.Context(), v, in.Permissions); err != nil {
			err = errors.Join(errBadRequest, err)
		}
	}
	if err == nil && (in.Backend != "" || in.Model != "") {
		v, err = s.Agent.SwitchBackend(r.Context(), v, cmp.Or(in.Backend, v.Backend), in.Model)
	}
	if err == nil && in.Settings != (orchestration.Settings{}) {
		v, err = s.Agent.Change(r.Context(), v, in.Settings)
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
	in.Session, in.Add = r.PathValue("id"), false // whoever waits for the answer needs a turn of their own
	t, err := s.hub.Start(in.turn())
	if err != nil {
		fail(w, err)
		return
	}
	select {
	case <-t.Done:
	case <-r.Context().Done():
		t.Cancel()
		return
	}
	if t.Err != nil {
		fail(w, t.Err)
		return
	}
	reply(w, http.StatusOK, t.Reply)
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
