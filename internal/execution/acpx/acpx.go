// Package acpx implements execution.Layer by driving the ACPX command line.
//
// Isolation: ACPX derives its state directory from HOME, so it runs with HOME
// pointing into the data root while each agent process gets the user's real HOME
// back. The user's ~/.acpx is never used, and the user's Claude Code and Codex
// logins work without their configuration being changed.
package acpx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"amai-agent/internal/execution"
	"amai-agent/internal/home"
)

// MCPServer is a stdio tool server offered to the agent.
type MCPServer struct {
	Name    string
	Command []string
	Env     map[string]string
	Tools   []string // tools approved without asking
}

// Layer runs turns through ACPX.
type Layer struct {
	Home    home.Home
	Config  home.Config
	Self    string // this program, to be started as the relay
	Servers func(execution.Session) []MCPServer
}

var _ execution.Layer = (*Layer)(nil)

type agent struct {
	Argv []string          `json:"argv"`
	Env  map[string]string `json:"env"`
}

// agentFor builds the launch command and environment of a backend. This is the
// only place that knows how individual backends differ.
//
// The result is written to disk. What differs between sessions or is secret
// goes into sessionEnv.
func (l *Layer) agentFor(backend string) (agent, error) {
	h, cfg, loc := l.Home, l.Config.Backends[backend], loadLocated(l.Home)
	userHome, err := os.UserHomeDir()
	if err != nil {
		return agent{}, err
	}
	a := agent{Env: map[string]string{
		"HOME": userHome,
		"PATH": filepath.Dir(loc.Node) + string(os.PathListSeparator) + os.Getenv("PATH"),
	}}
	script := func(path string) error {
		if !isFile(path) || !isFile(loc.Node) {
			return notInstalled(backend)
		}
		a.Argv = []string{loc.Node, path}
		return nil
	}
	switch {
	case len(cfg.Argv) > 0:
		a.Argv = cfg.Argv
	case backend == "claude":
		err = script(modulePath(h, "claude", "@agentclientprotocol", "claude-agent-acp", "dist", "index.js"))
		a.Env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] = "1"
		if a.Env["CLAUDE_CODE_EXECUTABLE"] = l.program("claude"); a.Env["CLAUDE_CODE_EXECUTABLE"] == "" {
			err = notInstalled("claude")
		}
	case backend == "codex":
		err = script(modulePath(h, "codex", "@agentclientprotocol", "codex-acp", "dist", "index.js"))
		a.Env["CODEX_HOME"] = codexHome(h)
		a.Env["INITIAL_AGENT_MODE"] = "read-only" // otherwise it changes the workspace without asking
		a.Env["NO_BROWSER"] = "1"                 // never open a login page from a background run
		if cfg.Executable != "" {
			a.Env["CODEX_PATH"] = cfg.Executable
		}
	case backend == "pi":
		err = script(modulePath(h, "pi", "pi-acp", "dist", "index.js"))
		a.Env["PI_CODING_AGENT_DIR"] = l.piDir()
		a.Env["PI_SKIP_VERSION_CHECK"] = "1"
		// The adapter keeps files in ~/.pi whatever PI_CODING_AGENT_DIR says, so
		// it gets another HOME, and a wrapper gives Pi the real one back.
		a.Env["HOME"] = l.piDir()
		a.Env["PI_ACP_PI_COMMAND"] = l.piWrapper()
	default:
		return a, fmt.Errorf("unknown backend %q", backend)
	}
	maps.Copy(a.Env, cfg.Env)
	return a, err
}

// sessionEnv is the environment ACPX hands on from us to the agent.
func (l *Layer) sessionEnv(s execution.Session, servers []MCPServer) ([]string, error) {
	switch s.Backend {
	case "claude":
		token, err := claudeToken(l.Home)
		if err != nil || token == "" {
			return nil, err
		}
		return []string{"CLAUDE_CODE_OAUTH_TOKEN=" + token}, nil
	case "codex":
		if err := writeCodexConfig(l.Home); err != nil {
			return nil, err
		}
		return []string{"CODEX_CONFIG=" + codexConfig(s.Workspace, servers)}, nil
	}
	return nil, nil
}

// program is the backend's own command line, or "" if there is none.
func (l *Layer) program(backend string) string {
	paths := []string{l.Config.Backends[backend].Executable}
	switch backend {
	case "claude":
		bundled, _ := filepath.Glob(modulePath(l.Home, "claude", "@anthropic-ai", "claude-agent-sdk-*", "claude"))
		paths = append(append(paths, loadLocated(l.Home).Claude), bundled...)
	default:
		paths = append(paths, modulePath(l.Home, backend, ".bin", backend))
	}
	for _, path := range paths {
		if isFile(path) {
			return path
		}
	}
	return ""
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
	return home.WriteFile(l.piWrapper(), []byte("#!/bin/sh\nHOME="+quote(userHome)+" exec "+quote(l.program("pi"))+" \"$@\"\n"), 0o700)
}

func (l *Layer) piDir() string { return filepath.Join(l.Home.BackendsDir(), "pi") }

// acpxHome is ACPX's HOME. ACPX reads the agent's environment from its
// configuration there, so uses with different environments need different homes.
func (l *Layer) acpxHome(backend string, withTools bool) string {
	if !withTools {
		backend += "-exec"
	}
	return filepath.Join(l.Home.BackendsDir(), "acpx", backend)
}

// toolTimeout is how long a tool may take. Some wait until the user approves
// what they are asked to do on another device, and then for a command there.
const toolTimeout = 15 * time.Minute

// codexConfig turns Codex's own memory off and approves our tools, whose
// approval requests carry no tool name that could be matched. The adapter would
// trust a workspace it does not know, and so the project's own Codex settings.
func codexConfig(workspace string, servers []MCPServer) string {
	settings := map[string]any{}
	for _, s := range servers {
		tools := map[string]any{}
		for _, tool := range s.Tools {
			tools[tool] = map[string]string{"approval_mode": "approve"}
		}
		settings[s.Name] = map[string]any{"tools": tools, "tool_timeout_sec": toolTimeout.Seconds()}
	}
	cfg := map[string]any{
		"features": map[string]bool{"memories": false},
		"memories": map[string]bool{"generate_memories": false, "use_memories": false},
		"projects": map[string]any{workspace: map[string]string{"trust_level": "untrusted"}},
	}
	if len(settings) > 0 {
		cfg["mcp_servers"] = settings
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		panic(err) // only strings, numbers and bools
	}
	return string(data)
}

// Available reports whether a backend can be started on this machine.
func (l *Layer) Available(backend string) error {
	if !isFile(l.acpxScript()) || !isFile(loadLocated(l.Home).Node) {
		return notInstalled("acpx")
	}
	_, err := l.agentFor(backend)
	return err
}

func (l *Layer) acpxScript() string { return modulePath(l.Home, "acpx", "acpx", "dist", "cli.js") }

// prepare writes the machine-local files ACPX reads and returns the arguments
// shared by all commands for this session, and their environment.
func (l *Layer) prepare(s execution.Session, withTools bool) (args, env []string, err error) {
	if err := l.Available(s.Backend); err != nil {
		return nil, nil, err
	}
	var servers []MCPServer
	if withTools {
		servers = l.Servers(s)
	}
	a, err := l.agentFor(s.Backend)
	if err != nil {
		return nil, nil, err
	}
	if env, err = l.sessionEnv(s, servers); err != nil {
		return nil, nil, err
	}
	kind := s.Backend
	if len(l.Config.Backends[kind].Argv) > 0 {
		kind = "custom"
	}
	a.Argv = append([]string{l.Self, RelayCommand, kind, "--"}, a.Argv...)
	if err := writeJSON(filepath.Join(l.acpxHome(s.Backend, withTools), ".acpx", "config.json"), map[string]any{
		"agents": map[string]agent{s.Backend: a},
	}); err != nil {
		return nil, nil, err
	}
	args = []string{l.acpxScript(), "--cwd", s.Workspace, "--format", "json", "--json-strict",
		"--ttl", fmt.Sprint(int(time.Duration(l.Config.WarmTTL).Seconds())), "--no-terminal"}
	if model := s.Model; model != "" {
		args = append(args, "--model", model)
	}
	if s.Backend == "pi" {
		if err := l.writePiWrapper(); err != nil {
			return nil, nil, err
		}
	}
	if !withTools {
		return append(args, "--deny-all", s.Backend), env, nil
	}
	mcpFile := filepath.Join(l.Home.BackendsDir(), "mcp", s.Name+"-"+s.Backend+".json")
	if err := writeJSON(mcpFile, map[string]any{"mcpServers": acpServers(servers)}); err != nil {
		return nil, nil, err
	}
	if s.Backend == "pi" { // its adapter ignores ACP's server list
		if err := writeJSON(filepath.Join(l.piDir(), "mcp.json"), map[string]any{"mcpServers": piServers(servers)}); err != nil {
			return nil, nil, err
		}
	}
	mode, _, err := home.SplitPermissions(s.Permissions)
	if err != nil {
		return nil, nil, err
	}
	// The mode only governs what agents ask ACPX itself to do (its fs methods).
	// Permission requests never reach it: the relay brings them to our gate.
	return append(args, "--mcp-config", mcpFile, "--"+mode, s.Backend), env, nil
}

func acpServers(servers []MCPServer) []map[string]any {
	pairs := func(m map[string]string) []map[string]string {
		out := []map[string]string{}
		for _, k := range slices.Sorted(maps.Keys(m)) {
			out = append(out, map[string]string{"name": k, "value": m[k]})
		}
		return out
	}
	out := []map[string]any{}
	for _, s := range servers {
		out = append(out, map[string]any{"name": s.Name, "type": "stdio", "command": s.Command[0], "args": s.Command[1:], "env": pairs(s.Env)})
	}
	return out
}

func piServers(servers []MCPServer) map[string]any {
	out := map[string]any{}
	for _, s := range servers {
		// Shared by all Pi sessions, so nothing session-specific may go in; the
		// memory server falls back to its working directory for the scope.
		out[s.Name] = map[string]any{"command": s.Command[0], "args": s.Command[1:], "exposure": "direct"}
	}
	return out
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return home.WriteFile(path, data, 0o600)
}

// cleanEnviron is the user's environment without the traces of an enclosing
// agent session, which would make a nested Claude Code misbehave.
func cleanEnviron() []string {
	keep := []string{"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CONFIG_DIR"}
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if name != "CLAUDECODE" && (!strings.HasPrefix(name, "CLAUDE_") || slices.Contains(keep, name)) {
			env = append(env, kv)
		}
	}
	return env
}

func (l *Layer) command(ctx context.Context, acpxHome string, env, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, loadLocated(l.Home).Node, args...)
	cmd.Env = append(append(cleanEnviron(), "HOME="+acpxHome), env...)
	// Its own process group: Ctrl-C reaches us, and we ask ACPX to cancel.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGINT) }
	cmd.WaitDelay = 15 * time.Second
	return cmd
}

func (l *Layer) Prompt(ctx context.Context, s execution.Session, t execution.Turn) (execution.Result, error) {
	var mu sync.Mutex // events come from the message stream and from the gate
	emit := func(e execution.Event) {
		mu.Lock()
		defer mu.Unlock()
		t.Emit(e)
	}
	args, env, err := l.prepare(s, true)
	if err != nil {
		return execution.Result{}, err
	}
	env = append(env, gateVar+"="+l.gatePath(s))
	ctx, cancel := context.WithTimeoutCause(ctx, time.Duration(l.Config.TurnTimeout), execution.ErrTimeout)
	defer cancel()
	ensured, err := l.ensure(ctx, s, env, args)
	if err != nil {
		return execution.Result{}, err
	}
	if ensured && t.Resume != "" {
		return execution.Result{}, execution.ErrContextLost // ACPX has no record: new machine, or its state was cleared
	}
	gate, err := l.newGate(s, t.Approve, t.Emit, &mu)
	if err != nil {
		return execution.Result{}, err
	}
	closeGate, err := gate.listen(ctx, l.gatePath(s))
	if err != nil {
		return execution.Result{}, err
	}
	defer closeGate()
	args = append(args, "prompt", "-s", s.Name, "--file", "-")
	for attempt := 0; ; attempt++ {
		result, err := l.run(ctx, s.Backend, l.acpxHome(s.Backend, true), env, args, t.Resume, promptInput(t), emit)
		if !errors.Is(err, errExiting) || attempt == 20 {
			return result, err
		}
		select {
		case <-ctx.Done():
			return result, context.Cause(ctx)
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// promptInput is what ACPX reads a prompt from: plain text, or a JSON array of
// ACP content blocks. Text that looks like such an array is wrapped in one.
// ACPX leaves optional images out if the backend does not take any.
func promptInput(t execution.Turn) string {
	if len(t.Images) == 0 && !strings.HasPrefix(strings.TrimSpace(t.Text), "[") {
		return t.Text
	}
	blocks := []map[string]any{{"type": "text", "text": t.Text}}
	for _, image := range t.Images {
		blocks = append(blocks, map[string]any{"type": "image", "mimeType": image.MIME, "data": image.Data,
			"_meta": map[string]bool{"ai.openclaw/optional": true}})
	}
	data, err := json.Marshal(blocks)
	if err != nil {
		panic(err) // only strings and bytes
	}
	return string(data)
}

func (l *Layer) Exec(ctx context.Context, s execution.Session, text string) (execution.Result, error) {
	args, env, err := l.prepare(s, false)
	if err != nil {
		return execution.Result{}, err
	}
	ctx, cancel := context.WithTimeoutCause(ctx, time.Duration(l.Config.TurnTimeout), execution.ErrTimeout)
	defer cancel()
	return l.run(ctx, s.Backend, l.acpxHome(s.Backend, false), env, append(args, "exec", "--file", "-"), "", text, func(execution.Event) {})
}

// ensure makes sure ACPX has a record for the session and reports whether it
// had to create one.
func (l *Layer) ensure(ctx context.Context, s execution.Session, env, args []string) (created bool, err error) {
	cmd := l.command(ctx, l.acpxHome(s.Backend, true), env, append(slices.Clone(args), "sessions", "ensure", "--name", s.Name))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return false, context.Cause(ctx)
	}
	var reply struct {
		Action  string    `json:"action"`
		Created bool      `json:"created"`
		Error   *rpcError `json:"error"`
	}
	for line := range bytes.Lines(out) {
		_ = json.Unmarshal(line, &reply)
	}
	switch {
	case reply.Error != nil:
		return false, reply.Error.asError(s.Backend)
	case err != nil:
		return false, fmt.Errorf("acpx sessions ensure: %w: %s", err, tail(stderr.Bytes(), 500))
	case reply.Action != "session_ensured":
		return false, fmt.Errorf("acpx sessions ensure: unexpected output: %s", tail(out, 300))
	}
	return reply.Created, nil
}

// run executes a prompt command and interprets its ACP message stream.
func (l *Layer) run(ctx context.Context, backend, acpxHome string, env, args []string, resume, text string, emit func(execution.Event)) (execution.Result, error) {
	ctx, abort := context.WithCancelCause(ctx)
	defer abort(nil)
	cmd := l.command(ctx, acpxHome, env, args)
	cmd.Stdin = strings.NewReader(text)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return execution.Result{}, err
	}
	if err := cmd.Start(); err != nil {
		return execution.Result{}, err
	}
	st := stream{resume: resume, emit: emit, tools: map[string]string{}}
	reader := bufio.NewReader(stdout)
	for {
		line, rerr := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 && context.Cause(ctx) == nil {
			if serr := st.handle(line); serr != nil {
				abort(serr) // interrupts ACPX, which cancels the turn
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				slog.Debug("acpx output", "error", rerr)
			}
			break
		}
	}
	err = cmd.Wait()
	if cause := context.Cause(ctx); cause != nil {
		return st.result(), cause
	}
	if st.failure != nil {
		return st.result(), st.failure.asError(backend)
	}
	if err != nil {
		return st.result(), fmt.Errorf("acpx: %w: %s", err, tail(stderr.Bytes(), 500))
	}
	if st.stop == "" {
		return st.result(), errors.New("acpx ended without a result")
	}
	return st.result(), nil
}
