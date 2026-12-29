package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/capability/mcp"
)

// Backends is what the execution layer lets a client arrange on this machine.
type Backends interface {
	State() []execution.Backend
	Install(ctx context.Context, backend string, log io.Writer) error
	SignIn(ctx context.Context, backend string, here bool, d execution.Dialog) error
	Models(ctx context.Context, backend string) (execution.Models, error)
}

// models remembers what each backend offers: asking means starting it.
type models struct {
	mu    sync.Mutex
	known map[string]offer
}

type offer struct {
	execution.Models
	at time.Time
}

const offerLasts = time.Hour

func (s *api) listModels(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.checkBackend(name); err != nil {
		fail(w, err)
		return
	}
	s.models.mu.Lock() // one at a time: each is a program of its own
	defer s.models.mu.Unlock()
	v, ok := s.models.known[name]
	if !ok || time.Since(v.at) > offerLasts {
		found, err := s.Backends.Models(r.Context(), name)
		if err != nil {
			fail(w, err)
			return
		}
		if s.models.known == nil {
			s.models.known = map[string]offer{}
		}
		v = offer{found, time.Now()}
		s.models.known[name] = v
	}
	reply(w, http.StatusOK, v.Models)
}

func (s *api) checkBackend(name string) error {
	if slices.ContainsFunc(s.Backends.State(), func(b execution.Backend) bool { return b.Name == name }) {
		return nil
	}
	return errors.Join(errBadRequest, errors.New("unknown backend"))
}

// forget is for when the account may be another one.
func (m *models) forget(backend string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.known, backend)
}

// amaiToken is where a token that a client sends for Amai is kept.
const amaiToken = "amai.token"

type settings struct {
	Version        string              `json:"version"`
	Machine        string              `json:"machine"`
	Platform       string              `json:"platform"`
	DefaultBackend string              `json:"default_backend"`
	Permissions    string              `json:"permissions"`
	Backends       []execution.Backend `json:"backends"`
	Remote         string              `json:"remote"` // address for other devices, empty: off
	Fingerprint    string              `json:"fingerprint"`
	Amai           amaiSettings        `json:"amai"`
}

type amaiSettings struct {
	Enabled     bool     `json:"enabled"`
	Command     []string `json:"command,omitempty"`
	URL         string   `json:"url,omitempty"`
	Fingerprint string   `json:"fingerprint,omitempty"`
	Token       string   `json:"token,omitempty"` // only ever sent to us
}

func (s *api) settings(w http.ResponseWriter, _ *http.Request) {
	cfg := s.Agent.Config
	reply(w, http.StatusOK, settings{
		Version: s.Version, Machine: s.Machine, Platform: runtime.GOOS + "/" + runtime.GOARCH,
		DefaultBackend: cfg.DefaultBackend, Permissions: cfg.Permissions, Backends: s.Backends.State(),
		Remote: cfg.Server.Remote, Fingerprint: s.fingerprint,
		Amai: amaiSettings{Enabled: cfg.Amai.Enabled, Command: cfg.Amai.Command, URL: cfg.Amai.URL, Fingerprint: cfg.Amai.Fingerprint},
	})
}

// changeSettings writes the given settings to config.toml and starts the
// service over with them, which disconnects clients for a moment.
func (s *api) changeSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		DefaultBackend *string           `json:"default_backend"`
		Permissions    *string           `json:"permissions"`
		Models         map[string]string `json:"models"` // by backend; empty: its default
		Remote         *string           `json:"remote"`
		Amai           *amaiSettings     `json:"amai"`
	}
	if err := read(w, r, maxBody, &in); err != nil {
		fail(w, err)
		return
	}
	if in.DefaultBackend != nil {
		if err := s.checkBackend(*in.DefaultBackend); err != nil {
			fail(w, err)
			return
		}
	}
	changes := map[string]any{}
	set := func(key string, value *string) {
		if value != nil {
			changes[key] = *value
		}
	}
	set("default_backend", in.DefaultBackend)
	set("permissions", in.Permissions)
	set("server.remote", in.Remote)
	for backend, model := range in.Models {
		if strings.ContainsAny(backend, ". \"'[]") {
			fail(w, errBadRequest)
			return
		}
		changes["backends."+backend+".model"] = model
	}
	if a := in.Amai; a != nil {
		changes["amai.enabled"] = a.Enabled
		if a.Enabled {
			for _, key := range []string{"command", "url", "fingerprint", "token_file"} {
				changes["amai."+key] = nil
			}
			if len(a.Command) > 0 {
				changes["amai.command"] = a.Command
			}
			if a.URL != "" {
				changes["amai.url"] = a.URL
			}
			if a.Fingerprint != "" {
				changes["amai.fingerprint"] = a.Fingerprint
			}
		}
	}
	running, err := s.Agent.Store.RunningRuns(r.Context())
	if err != nil {
		fail(w, err)
		return
	}
	if s.hub.Busy() || len(running) > 0 {
		reply(w, http.StatusConflict, map[string]any{"error": problem{Code: "busy", Message: "a task is running; change the settings when it is done"}})
		return
	}
	if in.Amai != nil && in.Amai.Enabled && in.Amai.Token != "" {
		if err := home.WriteFile(filepath.Join(s.Agent.Home.CredentialsDir(), amaiToken), []byte(in.Amai.Token+"\n"), 0o600); err != nil {
			fail(w, err)
			return
		}
		changes["amai.token_file"] = amaiToken
	}
	if err := s.Agent.Home.EditConfig(changes); err != nil {
		fail(w, errors.Join(errBadRequest, err))
		return
	}
	slog.Info("settings changed by a client")
	reply(w, http.StatusOK, map[string]bool{"restarting": true})
	s.restart()
}

// amaiState asks Amai which tools it offers right now.
func (s *api) amaiState(w http.ResponseWriter, r *http.Request) {
	out := struct {
		Enabled bool     `json:"enabled"`
		Tools   []string `json:"tools"`
		Error   string   `json:"error,omitempty"`
	}{Enabled: s.Agent.Config.Amai.Enabled, Tools: []string{}}
	if out.Enabled {
		up, err := mcp.Find(s.Agent.Home, s.Agent.Config, mcp.AmaiName)
		if err != nil {
			fail(w, err)
			return
		}
		if tools, err := up.Probe(r.Context()); err != nil {
			out.Error = err.Error()
		} else {
			out.Tools = tools
		}
	}
	reply(w, http.StatusOK, out)
}

// setup installs a backend if it is missing and, with ?login=1, lets the person
// at the client log in to it. It talks over a WebSocket: we send progress, pages
// to open and the outcome, the client may send {"code": "..."}. Hanging up ends
// it.
func (s *api) setup(w http.ResponseWriter, r *http.Request) {
	backend, login := r.PathValue("name"), r.URL.Query().Get("login") == "1"
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	type step struct {
		Type  string   `json:"type"` // progress, open, done or error
		Text  string   `json:"text,omitempty"`
		URL   string   `json:"url,omitempty"`
		Code  string   `json:"code,omitempty"`  // to be entered on that page
		Here  bool     `json:"here,omitempty"`  // the page was opened already, on this machine
		Paste bool     `json:"paste,omitempty"` // the page may show a code to be sent to us
		Error *problem `json:"error,omitempty"`
	}
	codes := make(chan string, 1)
	go func() {
		defer cancel()
		for {
			var in struct{ Code string }
			if wsjson.Read(ctx, conn, &in) != nil {
				return
			}
			select {
			case codes <- in.Code:
			default:
			}
		}
	}()
	send := func(v step) {
		limited, done := context.WithTimeout(ctx, writeTimeout)
		defer done()
		if wsjson.Write(limited, conn, v) != nil {
			cancel()
		}
	}
	err = s.Backends.Install(ctx, backend, lines(func(line string) { send(step{Type: "progress", Text: line}) }))
	if err == nil && login {
		here := r.TLS == nil
		err = s.Backends.SignIn(ctx, backend, here, execution.Dialog{
			Open: func(p execution.LoginPage) {
				send(step{Type: "open", URL: p.URL, Code: p.Code, Here: here, Paste: p.Paste})
			},
			Code: func(ctx context.Context) (string, error) {
				select {
				case code := <-codes:
					return code, nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			},
		})
	}
	if err != nil {
		slog.Warn("backend setup", "backend", backend, "error", err)
		send(step{Type: "error", Error: problemOf(err)})
	} else {
		s.models.forget(backend)
		send(step{Type: "done"})
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")
}

// lines calls a function for every line written.
type lines func(string)

func (l lines) Write(p []byte) (int, error) {
	for line := range strings.Lines(string(p)) { // our own log, written line by line
		l(strings.TrimRight(line, "\n"))
	}
	return len(p), nil
}
