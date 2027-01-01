package acpx

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"

	"amai-agent/internal/execution"
	"amai-agent/internal/execution/capability/mcp"
)

// Backends that this package can install itself.
var Backends = []string{"claude", "codex", "pi"}

// adapter is everything that sets a backend apart from the others. The rest of
// this package treats them all alike.
type adapter interface {
	// launch completes how ACPX starts the backend. This is written to disk:
	// what differs between sessions or is secret goes into session.
	launch(l *Layer, a *agent) error
	// session returns the environment that ACPX hands on from us to the agent,
	// and writes the files that the backend reads. Without tools servers is nil.
	session(l *Layer, s execution.Session, servers []mcp.Server) ([]string, error)
	// opening changes a message that opens a session on its way to the agent.
	opening(line []byte) []byte
	// modes are the backend's own modes, as in ACP's session/set_mode: one that
	// asks the gate about everything, and one in which it judges by itself what
	// is safe and asks about the rest. Empty: it has no such choice.
	modes() (asks, auto string)
	// effort is the session option for how much the model thinks. Empty: it has none.
	effort() string
	// judgesTools reports whether, in the second mode, it also judges calls of
	// our tools before it makes them, and not only its own actions.
	judgesTools() bool
	// program lists where the backend's own command line may be.
	program(l *Layer) []string
	login() login
	// smallModel is good enough for side jobs. Empty: the backend's default.
	smallModel() string
}

// login describes how a backend is logged in to for this data root only.
type login struct {
	known  bool
	args   []string
	device string                           // argument for a login with a code on another device
	logout []string                         // nil: the login is just our file
	env    func(l *Layer) ([]string, error) // so that the backend uses this data root
	file   string                           // below the data root; empty: unknown
	token  bool                             // it prints a token that we have to keep, after a code was pasted
	shared string                           // whose login it uses without one of its own; empty: nobody's
	manual string                           // why it only works in a terminal
}

func adapterFor(backend string) adapter {
	switch backend {
	case "claude":
		return claude{}
	case "codex":
		return codex{}
	case "pi":
		return pi{}
	}
	return plain{}
}

// plain is an agent that needs nothing special, such as one from the
// configuration. The others only say what is different.
type plain struct{}

func (plain) launch(*Layer, *agent) error                                       { return nil }
func (plain) session(*Layer, execution.Session, []mcp.Server) ([]string, error) { return nil, nil }
func (plain) opening(line []byte) []byte                                        { return line }
func (plain) modes() (asks, auto string)                                        { return "", "" }
func (plain) effort() string                                                    { return "" }
func (plain) judgesTools() bool                                                 { return false }
func (plain) program(*Layer) []string                                           { return nil }
func (plain) login() login                                                      { return login{} }
func (plain) smallModel() string                                                { return "" }

type agent struct {
	Argv []string          `json:"argv"`
	Env  map[string]string `json:"env"`
}

// agentFor builds the launch command and environment of a backend.
func (l *Layer) agentFor(backend string) (agent, error) {
	cfg := l.Config.Backends[backend]
	userHome, err := os.UserHomeDir()
	if err != nil {
		return agent{}, err
	}
	a := agent{Argv: cfg.Argv, Env: map[string]string{"HOME": userHome, "PATH": l.path()}}
	if len(cfg.Argv) == 0 {
		ad := adapterFor(backend)
		if ad == (plain{}) {
			return a, fmt.Errorf("unknown backend %q", backend)
		}
		err = ad.launch(l, &a)
	}
	maps.Copy(a.Env, cfg.Env)
	return a, err
}

// path finds our Node.js first.
func (l *Layer) path() string {
	return filepath.Dir(loadLocated(l.Home).Node) + string(os.PathListSeparator) + os.Getenv("PATH")
}

// script makes an agent run an installed Node.js program.
func (l *Layer) script(a *agent, backend string, parts ...string) error {
	node, path := loadLocated(l.Home).Node, modulePath(l.Home, backend, parts...)
	if !isFile(path) || !isFile(node) {
		return notInstalled(backend)
	}
	a.Argv = []string{node, path}
	return nil
}

// program is the backend's own command line, or "" if there is none.
func (l *Layer) program(backend string) string {
	for _, path := range append([]string{l.Config.Backends[backend].Executable}, adapterFor(backend).program(l)...) {
		if isFile(path) {
			return path
		}
	}
	return ""
}

// own runs a backend's command line as the user would, but with the settings
// and login of this data root.
func (l *Layer) own(ctx context.Context, backend string, args ...string) (*exec.Cmd, error) {
	program := l.program(backend)
	if program == "" {
		return nil, notInstalled(backend)
	}
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Env = append(cleanEnviron(), "PATH="+l.path())
	if env := adapterFor(backend).login().env; env != nil {
		more, err := env(l)
		if err != nil {
			return nil, err
		}
		cmd.Env = append(cmd.Env, more...)
	}
	return cmd, nil
}
