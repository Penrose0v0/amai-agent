package acpx

import (
	"os"
	"path/filepath"
	"strings"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/capability/mcp"
)

type pi struct{ plain }

func (pi) launch(l *Layer, a *agent) error {
	a.Env["PI_CODING_AGENT_DIR"] = l.piDir()
	a.Env["PI_SKIP_VERSION_CHECK"] = "1"
	// The adapter keeps files in ~/.pi whatever PI_CODING_AGENT_DIR says, so
	// it gets another HOME, and a wrapper gives Pi the real one back.
	a.Env["HOME"] = l.piDir()
	a.Env["PI_ACP_PI_COMMAND"] = l.piWrapper()
	return l.script(a, "pi", "pi-acp", "dist", "index.js")
}

func (pi) session(l *Layer, _ execution.Session, servers []mcp.Server) ([]string, error) {
	if err := l.writePiWrapper(); err != nil || servers == nil {
		return nil, err
	}
	// Its adapter ignores ACP's server list.
	return nil, writeJSON(filepath.Join(l.piDir(), "mcp.json"), map[string]any{"mcpServers": piServers(servers)})
}

func (pi) effort() string { return "thought_level" }

func (pi) program(l *Layer) []string { return []string{modulePath(l.Home, "pi", ".bin", "pi")} }

func (pi) login() login {
	return login{known: true, manual: "pi can only be logged in to from its own interface: run `amai-agent login pi` on that machine",
		env: func(l *Layer) ([]string, error) { return []string{"PI_CODING_AGENT_DIR=" + l.piDir()}, nil }}
}

func (l *Layer) piWrapper() string { return filepath.Join(l.piDir(), "pi.sh") }

func (l *Layer) writePiWrapper() error {
	userHome, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
	if err := os.MkdirAll(l.piDir(), 0o700); err != nil {
		return err
	}
	return home.WriteFile(l.piWrapper(), []byte("#!/bin/sh\nHOME="+quote(userHome)+" exec "+quote(l.program("pi"))+" \"$@\" --no-skills\n"), 0o700)
}

func (l *Layer) piDir() string { return filepath.Join(l.Home.BackendsDir(), "pi") }

func piServers(servers []mcp.Server) map[string]any {
	out := map[string]any{}
	for _, s := range servers {
		// Shared by all Pi sessions, so nothing session-specific may go in. The
		// memory server falls back to its working directory for the scope, and
		// the address of the gate is in the environment that Pi hands on.
		out[s.Name] = map[string]any{"command": s.Command[0], "args": s.Command[1:], "exposure": "direct", "timeout": toolTimeout.Seconds()}
	}
	return out
}
