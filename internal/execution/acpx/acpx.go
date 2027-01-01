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

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/capability/mcp"
)

// Layer runs turns through ACPX.
type Layer struct {
	Home    home.Home
	Config  home.Config
	Self    string // this program, to be started as the relay
	Servers func(execution.Session) []mcp.Server
}

var _ execution.Layer = (*Layer)(nil)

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

// startTimeout is how long a tool server may take to start. Ours answer sooner,
// whatever stands behind them.
const startTimeout = 30 * time.Second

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
	var servers []mcp.Server
	if withTools {
		servers = l.Servers(s)
		for i := range servers { // they ask our gate before they do anything
			env := maps.Clone(servers[i].Env)
			if env == nil {
				env = map[string]string{}
			}
			env[gateVar] = l.gatePath(s)
			servers[i].Env = env
		}
	}
	a, err := l.agentFor(s.Backend)
	if err != nil {
		return nil, nil, err
	}
	if env, err = adapterFor(s.Backend).session(l, s, servers); err != nil {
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
	if !withTools {
		return append(args, "--deny-all", s.Backend), env, nil
	}
	mcpFile := filepath.Join(l.Home.BackendsDir(), "mcp", s.Name+"-"+s.Backend+".json")
	if err := writeJSON(mcpFile, map[string]any{"mcpServers": acpServers(servers)}); err != nil {
		return nil, nil, err
	}
	mode, _, err := home.SplitPermissions(s.Permissions)
	if err != nil {
		return nil, nil, err
	}
	if mode == home.Auto {
		mode = home.ApproveReads
	}
	// The mode only governs what agents ask ACPX itself to do (its fs methods).
	// Permission requests never reach it: the relay brings them to our gate.
	return append(args, "--mcp-config", mcpFile, "--"+mode, s.Backend), env, nil
}

func acpServers(servers []mcp.Server) []map[string]any {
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
	return l.send(ctx, s, env, args, t.Resume, promptInput(t, gate.turn), emit)
}

// send prompts a session that ACPX knows.
func (l *Layer) send(ctx context.Context, s execution.Session, env, args []string, resume, input string, emit func(execution.Event)) (execution.Result, error) {
	args = append(args, "prompt", "-s", s.Name, "--file", "-")
	for attempt := 0; ; attempt++ {
		result, err := l.run(ctx, s.Backend, l.acpxHome(s.Backend, true), env, args, resume, input, emit)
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

// Warm sends a prompt that our relay answers in place of the agent: ACPX has no
// command that only starts one.
func (l *Layer) Warm(ctx context.Context, s execution.Session, resume string) error {
	args, env, err := l.prepare(s, true)
	if err != nil {
		return err
	}
	// The process stays for the prompts that follow, and this is where they are heard.
	env = append(env, gateVar+"="+l.gatePath(s))
	created, err := l.ensure(ctx, s, env, args)
	if err != nil {
		return err
	}
	if created && resume != "" {
		return execution.ErrContextLost
	}
	input, err := json.Marshal([]map[string]any{{"type": "text", "text": "warm up", "_meta": map[string]bool{warmKey: true}}})
	if err != nil {
		return err
	}
	_, err = l.send(ctx, s, env, args, resume, string(input), func(execution.Event) {})
	return err
}

// promptInput is what ACPX reads a prompt from: a JSON array of ACP content
// blocks, which it passes on as they are. It leaves optional images out if the
// backend does not take any.
func promptInput(t execution.Turn, turn string) string {
	blocks := []map[string]any{{"type": "text", "text": t.Text, "_meta": map[string]string{turnKey: turn}}}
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
	if s.Model == "" {
		s.Model = adapterFor(s.Backend).smallModel()
	}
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
