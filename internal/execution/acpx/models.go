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
	"strconv"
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
	option := adapterFor(backend).effort()
	var found execution.Models
	var session string
	asked := 0
	// next has the session use one model after the other, which shows what each
	// can do, and reports false when all were seen.
	next := func() (bool, error) {
		if option == "" || asked == len(found.Models) {
			return false, nil
		}
		line, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": firstModel + asked, "method": "session/set_config_option",
			"params": map[string]string{"sessionId": session, "configId": "model", "value": found.Models[asked].ID}})
		if err != nil {
			return false, err
		}
		asked++
		_, err = stdin.Write(append(line, '\n'))
		return true, err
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
		id, _ := strconv.Atoi(string(m.ID))
		if m.Error != nil && id < firstModel {
			return none, m.Error.asError(backend)
		}
		switch id {
		case 1:
			if _, err := stdin.Write(adapterFor(backend).opening(append(opening, '\n'))); err != nil {
				return none, err
			}
		case 2:
			if session, found, err = offered(m.Result); err != nil {
				return none, err
			}
			if more, err := next(); !more {
				return found, err
			}
		case firstModel + asked - 1:
			if m.Error == nil {
				found.Models[asked-1].Efforts, found.Models[asked-1].DefaultEffort = efforts(m.Result, option)
			}
			if more, err := next(); !more {
				return found, err
			}
		}
	}
}

// firstModel is the id of the request about the first model.
const firstModel = 10

// options are the settings of a session, as its answers list them.
type options struct {
	SessionID     string `json:"sessionId"`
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

// offered reads the models from the answer to session/new.
func offered(result json.RawMessage) (session string, out execution.Models, err error) {
	out.Models = []execution.Model{}
	var in options
	if err := json.Unmarshal(result, &in); err != nil {
		return "", out, errors.Join(errors.New("unexpected answer to session/new"), err)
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
	return in.SessionID, out, nil
}

// efforts reads how much the model that was selected can think.
func efforts(result json.RawMessage, option string) (levels []execution.Effort, current string) {
	var in options
	_ = json.Unmarshal(result, &in) // no levels then
	for _, o := range in.ConfigOptions {
		if o.ID != option {
			continue
		}
		_ = json.Unmarshal(o.CurrentValue, &current)
		for _, v := range o.Options {
			levels = append(levels, execution.Effort{ID: v.Value, Name: v.Name, Description: v.Description})
		}
	}
	return levels, current
}
