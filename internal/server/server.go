// Package server exposes the agent over HTTP and WebSocket for other clients.
// Every request except /healthz needs the bearer token from the data root.
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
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

	"amai-agent/internal/execution"
	"amai-agent/internal/home"
	"amai-agent/internal/memory"
	"amai-agent/internal/orchestrator"
	"amai-agent/internal/store"
)

const maxBody = 1 << 20

// Token returns the API token, creating it on first use.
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

// Serve answers requests until ctx ends.
func Serve(ctx context.Context, a *orchestrator.Agent, version, token string, ln net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	srv := &http.Server{
		Handler:           Handler(a, version, token),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx }, // turns stop with the server
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	wg.Go(func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := srv.Shutdown(shut); err != nil {
			slog.Warn("server shutdown", "error", err)
		}
	})
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

type api struct {
	agent *orchestrator.Agent
}

// Handler returns the HTTP API.
func Handler(a *orchestrator.Agent, version, token string) http.Handler {
	s := &api{agent: a}
	v1 := http.NewServeMux()
	v1.HandleFunc("GET /v1/sessions", s.sessions)
	v1.HandleFunc("POST /v1/sessions", s.createSession)
	v1.HandleFunc("GET /v1/sessions/{id}/messages", s.messages)
	v1.HandleFunc("POST /v1/sessions/{id}/backend", s.switchBackend)
	v1.HandleFunc("POST /v1/sessions/{id}/turns", s.turn)
	v1.HandleFunc("GET /v1/sessions/{id}/stream", s.stream)
	v1.HandleFunc("GET /v1/memory", s.memory)
	v1.HandleFunc("GET /v1/jobs", s.jobs)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		reply(w, http.StatusOK, map[string]string{"status": "ok", "version": version})
	})
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			reply(w, http.StatusUnauthorized, map[string]string{"error": "missing or wrong bearer token"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		v1.ServeHTTP(w, r)
	})
	return mux
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Debug("write response", "error", err)
	}
}

func fail(w http.ResponseWriter, err error) {
	reply(w, statusOf(err), map[string]string{"error": err.Error()})
}

var errBadRequest = errors.New("invalid request")

func statusOf(err error) int {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, orchestrator.ErrBusy):
		return http.StatusConflict
	case errors.Is(err, errBadRequest):
		return http.StatusBadRequest
	case errors.Is(err, execution.ErrTimeout):
		return http.StatusGatewayTimeout
	case errors.Is(err, execution.ErrAuth), errors.Is(err, execution.ErrNotInstalled):
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

func read(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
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
	list, err := s.agent.Store.Sessions(r.Context(), limit(r, 50))
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, list)
}

func (s *api) createSession(w http.ResponseWriter, r *http.Request) {
	var in struct{ Workspace, Backend, Model, Permissions string }
	if err := read(r, &in); err != nil {
		fail(w, err)
		return
	}
	v, err := s.agent.NewSession(r.Context(), orchestrator.Options{
		Workspace: in.Workspace, Backend: in.Backend, Model: in.Model, Permissions: in.Permissions, Origin: "api"})
	if err != nil {
		fail(w, errors.Join(errBadRequest, err))
		return
	}
	reply(w, http.StatusCreated, v)
}

func (s *api) messages(w http.ResponseWriter, r *http.Request) {
	v, err := s.agent.Store.Session(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	after, _ := strconv.Atoi(r.URL.Query().Get("after")) // absent or invalid: from the start
	list, err := s.agent.Store.Messages(r.Context(), v.ID, after)
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, list)
}

func (s *api) switchBackend(w http.ResponseWriter, r *http.Request) {
	var in struct{ Backend, Model string }
	if err := read(r, &in); err != nil || in.Backend == "" {
		fail(w, errors.Join(errBadRequest, err))
		return
	}
	v, err := s.agent.Store.Session(r.Context(), r.PathValue("id"))
	if err == nil {
		v, err = s.agent.SwitchBackend(r.Context(), v, in.Backend, in.Model)
	}
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, v)
}

func (s *api) turn(w http.ResponseWriter, r *http.Request) {
	var in struct{ Prompt string }
	if err := read(r, &in); err != nil || strings.TrimSpace(in.Prompt) == "" {
		fail(w, errors.Join(errBadRequest, err))
		return
	}
	v, err := s.agent.Store.Session(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	m, err := s.agent.Turn(r.Context(), v.ID, in.Prompt, orchestrator.TurnOptions{})
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, m)
}

// stream runs turns over a WebSocket. The client sends {"prompt": "..."} and
// receives events, then {"type":"done","message":{...}} or {"type":"error"}.
// Sending {"cancel": true} during a turn cancels it, as does disconnecting.
func (s *api) stream(w http.ResponseWriter, r *http.Request) {
	v, err := s.agent.Store.Session(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	conn, err := websocket.Accept(w, r, nil) // rejects cross-origin browsers
	if err != nil {
		return // Accept has already replied
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxBody)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	type request struct {
		Prompt string `json:"prompt"`
		Cancel bool   `json:"cancel"`
	}
	type event struct {
		Type    execution.EventType `json:"type"`
		Text    string              `json:"text,omitempty"`
		Message *store.Message      `json:"message,omitempty"`
	}
	send := func(e event) {
		wctx, done := context.WithTimeout(ctx, 10*time.Second)
		defer done()
		if err := wsjson.Write(wctx, conn, e); err != nil {
			cancel() // the client is gone
		}
	}

	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	var mu sync.Mutex
	var stop context.CancelFunc // non-nil while a turn runs
	for {
		var in request
		if err := wsjson.Read(ctx, conn, &in); err != nil {
			return
		}
		mu.Lock()
		switch {
		case in.Cancel && stop != nil:
			stop()
		case in.Cancel:
		case stop != nil:
			send(event{Type: "error", Text: orchestrator.ErrBusy.Error()})
		default:
			var turn context.Context
			turn, stop = context.WithCancel(ctx)
			wg.Go(func() {
				m, err := s.agent.Turn(turn, v.ID, in.Prompt, orchestrator.TurnOptions{Emit: func(e execution.Event) { send(event{Type: e.Type, Text: e.Text}) }})
				mu.Lock()
				stop()
				stop = nil
				mu.Unlock()
				if err != nil {
					send(event{Type: "error", Text: err.Error()})
					return
				}
				send(event{Type: "done", Message: &m})
			})
		}
		mu.Unlock()
	}
}

func (s *api) memory(w http.ResponseWriter, r *http.Request) {
	var out any
	var err error
	if q := r.URL.Query().Get("q"); q != "" {
		var hits []memory.Hit
		hits, err = s.agent.Memory.Search(r.Context(), q, limit(r, 20))
		if hits == nil {
			hits = []memory.Hit{}
		}
		out = hits
	} else {
		out, err = s.agent.Memory.List()
	}
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, out)
}

func (s *api) jobs(w http.ResponseWriter, r *http.Request) {
	list, err := s.agent.Store.Jobs(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	reply(w, http.StatusOK, list)
}
