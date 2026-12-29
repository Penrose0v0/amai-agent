// Package app puts the parts of the program together for one data root. It is
// the only place that knows which execution layer is in use.
package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"slices"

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
	ToolsCommand = "mcp"             // see ServeTools
)

// Environment of ToolsCommand: which conversation the tools are for.
const (
	sessionVar = "AMAI_AGENT_SESSION"
	scopeVar   = "AMAI_AGENT_SCOPE"
)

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
	layer := &acpx.Layer{Home: h, Config: cfg, Self: self, Servers: func(s execution.Session) []acpx.MCPServer { return servers(h, cfg, self, s) }}
	return &App{version: version, Backends: layer,
		Agent: &orchestration.Agent{Home: h, Config: cfg, Store: st, Memory: mem, Layer: layer}}, nil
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

// servers are the tool servers a session gets.
func servers(h home.Home, cfg home.Config, self string, s execution.Session) []acpx.MCPServer {
	list := []acpx.MCPServer{{
		Name:    mcp.MemoryName,
		Command: []string{self, "--home", h.Root, ToolsCommand},
		Env:     map[string]string{sessionVar: s.Tag, scopeVar: s.Scope},
		Tools:   mcp.MemoryTools,
	}}
	if cfg.Amai.Enabled {
		tools := mcp.AmaiTools
		if mode, _, _ := home.SplitPermissions(s.Permissions); mode != home.DenyAll { // invalid ones are refused later
			tools = slices.Concat(tools, mcp.AmaiDeviceTools)
		}
		list = append(list, acpx.MCPServer{Name: mcp.AmaiName, Command: []string{self, "--home", h.Root, ToolsCommand, "--amai"}, Tools: tools})
	}
	return list
}

// ServeTools serves the agent's memory to a backend over MCP on standard input
// and output, or what Amai offers.
func (a *App) ServeTools(ctx context.Context, amai bool) error {
	if amai {
		up, err := mcp.Configured(a.Home, a.Config.Amai)
		if err != nil {
			return err
		}
		if up == nil {
			return errors.New("the Amai integration is off")
		}
		return up.Proxy(ctx)
	}
	scope := os.Getenv(scopeVar)
	if scope == "" { // started by a backend that does not pass our environment on
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		scope = a.Scope(cwd)
	}
	srv := &mcp.MemoryServer{Memory: a.Memory, Store: a.Store, Scope: scope, Session: os.Getenv(sessionVar)}
	return srv.Run(ctx, a.version)
}
