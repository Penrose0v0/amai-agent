// Package app puts the parts of the program together for one data root. It is
// the only place that knows which execution layer is in use.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/acpx"
	"amai-agent/internal/execution/capability/mcp"
	"amai-agent/internal/execution/state/memory"
	"amai-agent/internal/execution/state/store"
	"amai-agent/internal/orchestration"
)

// App is everything a command needs. Close must be called afterwards.
type App struct {
	*orchestration.Agent
	Backends *acpx.Layer // the same as Agent.Layer, to install and log in to backends
	version  string
}

// Commands that backends run, not people. The interaction layer has to offer
// them under these names.
const (
	RelayCommand = acpx.RelayCommand // see Relay
)

// ToolsCommand and then the name of a server: see ServeTools.
var ToolsCommand = []string{"mcp", "serve"}

// Installable are the backends that Setup knows.
var Installable = acpx.Backends

// Relay stands between ACPX and an agent.
func Relay(args []string) error { return acpx.Relay(args) }

// Open opens the data root in dir, or the default one, and creates it if needed.
func Open(version, dir string) (*App, error) {
	h, err := home.Resolve(dir)
	if err != nil {
		return nil, err
	}
	if err := h.Init(); err != nil {
		return nil, err
	}
	cfg, err := h.LoadConfig()
	if err != nil {
		return nil, err
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	st, err := store.Open(h.StateDB())
	if err != nil {
		return nil, err
	}
	mem, err := memory.Open(h)
	if err != nil {
		return nil, errors.Join(err, st.Close())
	}
	serve := append([]string{self, "--home", h.Root}, ToolsCommand...)
	layer := &acpx.Layer{Home: h, Config: cfg, Self: self, Servers: func(s execution.Session) []mcp.Server { return mcp.Servers(cfg, serve, s) }}
	return &App{version: version, Backends: layer,
		Agent: &orchestration.Agent{Home: h, Config: cfg, Machine: machineName(), Store: st, Memory: mem, Layer: layer}}, nil
}

// machineName is what people call this computer. Amai uses the same name for it.
func machineName() string {
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("/usr/sbin/scutil", "--get", "ComputerName").Output(); err == nil && len(out) > 1 {
			return strings.TrimSpace(string(out))
		}
	}
	name, err := os.Hostname()
	if err != nil {
		return "this machine"
	}
	return name
}

func (a *App) Close() {
	if err := errors.Join(a.Memory.Close(), a.Store.Close()); err != nil {
		slog.Warn("close", "error", err)
	}
}

// Setup installs backends into the data root.
func (a *App) Setup(ctx context.Context, backends []string, log io.Writer) error {
	return acpx.Setup(ctx, a.Home, backends, log)
}

// ServeTools serves the tools of one server to a backend over MCP on standard
// input and output.
func (a *App) ServeTools(ctx context.Context, name string) error {
	if name != mcp.MemoryName {
		up, err := mcp.Find(a.Home, a.Config, name)
		if err != nil {
			return err
		}
		return up.Proxy(ctx, func(ctx context.Context, tool string, arguments json.RawMessage, device string) bool {
			return acpx.AskTool(ctx, name, tool, arguments, device)
		})
	}
	scope := os.Getenv(mcp.ScopeVar)
	if scope == "" { // started by a backend that does not pass our environment on
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		scope = a.Scope(cwd)
	}
	srv := &mcp.MemoryServer{Memory: a.Memory, Store: a.Store, Scope: scope, Session: os.Getenv(mcp.SessionVar), Files: a.Home.FilesDir}
	return srv.Run(ctx, a.version)
}
