package acpx

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"time"

	"amai-agent/internal/execution"
)

// Models starts a backend, looks at what it offers for a new session, and ends
// it. No model is called, and nothing is kept of the session.
func (l *Layer) Models(ctx context.Context, backend string) (execution.Models, error) {
	none := execution.Models{Models: []execution.Model{}}
	a, err := l.agentFor(backend)
	if err != nil {
		return none, err
	}
	dir := l.Home.BackendsDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return none, err
	}
	env, err := adapterFor(backend).session(l, execution.Session{Backend: backend, Workspace: dir}, nil)
	if err != nil {
		return none, err
	}
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.Argv[0], a.Argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(cleanEnviron(), env...)
	for _, k := range slices.Sorted(maps.Keys(a.Env)) {
		cmd.Env = append(cmd.Env, k+"="+a.Env[k])
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // it starts the backend's own program
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return none, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return none, err
	}
	if err := cmd.Start(); err != nil {
		return none, err
	}
	defer func() {
		cancel()
		_ = cmd.Wait() // killed by us
	}()
	opening, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{
		"cwd": dir, "mcpServers": []any{}, "_meta": map[string]any{"codex": map[string]bool{"ephemeral": true}}}}) // the others ignore it
	if err != nil {
		return none, err
	}
	if _, err := stdin.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{}}}` + "\n")); err != nil {
		return none, err
	}
	out := bufio.NewReader(stdout)
	for {
		line, err := out.ReadBytes('\n')
		if err != nil {
			if ctx.Err() != nil {
				return none, execution.ErrTimeout
			}
			return none, fmt.Errorf("%s ended before it opened a session", backend)
		}
		var m struct {
			ID     json.RawMessage `json:"id"`
			Error  *rpcError       `json:"error"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(line, &m) != nil || m.Error == nil && m.Result == nil {
			continue
		}
		if m.Error != nil {
			return none, m.Error.asError(backend)
		}
		switch string(m.ID) {
		case "1":
			if _, err := stdin.Write(adapterFor(backend).opening(append(opening, '\n'))); err != nil {
				return none, err
			}
		case "2":
			return offered(m.Result)
		}
	}
}

// offered reads the models from the answer to session/new.
func offered(result json.RawMessage) (execution.Models, error) {
	out := execution.Models{Models: []execution.Model{}}
	var in struct {
		ConfigOptions []struct {
			ID           string          `json:"id"`
			CurrentValue json.RawMessage `json:"currentValue"` // a bool for some
			Options      []struct {
				Value       string `json:"value"`
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"configOptions"`
	}
	if err := json.Unmarshal(result, &in); err != nil {
		return out, errors.Join(errors.New("unexpected answer to session/new"), err)
	}
	for _, o := range in.ConfigOptions {
		if o.ID != "model" {
			continue
		}
		_ = json.Unmarshal(o.CurrentValue, &out.Default)
		for _, m := range o.Options {
			out.Models = append(out.Models, execution.Model{ID: m.Value, Name: m.Name, Description: m.Description})
		}
	}
	return out, nil
}
