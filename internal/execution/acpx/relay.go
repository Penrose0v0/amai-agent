package acpx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// RelayCommand is the hidden command that runs Relay.
const RelayCommand = "acp-relay"

// gateVar tells the relay where to find the gate of its session. ACPX passes
// its environment on to the agent.
const gateVar = "AMAI_AGENT_GATE"

// rpcLine is what the relay needs to know about a JSON-RPC message.
type rpcLine struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// relay stands between ACPX and an agent and passes messages through, except
// for permission requests, which it takes to the gate of the running turn.
//
// ACPX's command line cannot forward these requests: without a terminal of its
// own it decides by itself, and its tool rules match the first word of a title,
// which for a shell command is text chosen by the model.
type relay struct {
	gate   string // socket path
	claude bool

	agentMu sync.Mutex
	agent   io.Writer
	acpx    io.Writer

	mu    sync.Mutex
	open  map[string]context.CancelFunc // permission requests being decided, by id
	turns map[string]net.Conn           // to the gate, for prompts being answered, by id
	wg    sync.WaitGroup
}

// Relay runs an agent and relays its messages until either side is finished.
// Its arguments are the backend, "--", and the agent's command.
func Relay(args []string) error {
	if len(args) < 3 || args[1] != "--" {
		return errors.New("usage: " + RelayCommand + " <backend> -- <agent command>")
	}
	backend, argv := args[0], args[2:]
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	r := &relay{gate: os.Getenv(gateVar), claude: backend == "claude", agent: stdin, acpx: os.Stdout, open: map[string]context.CancelFunc{}, turns: map[string]net.Conn{}}
	go func() {
		r.fromACPX(os.Stdin)
		stdin.Close() // ends the agent; so does our own death, whatever the cause
	}()
	r.fromAgent(stdout)
	return cmd.Wait()
}

func eachLine(in io.Reader, fn func([]byte) error) {
	br := bufio.NewReader(in)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 && fn(line) != nil {
			return
		}
		if err != nil {
			return
		}
	}
}

func (r *relay) toAgent(line []byte) error {
	r.agentMu.Lock()
	defer r.agentMu.Unlock()
	_, err := r.agent.Write(line)
	return err
}

func (r *relay) fromACPX(in io.Reader) {
	eachLine(in, func(line []byte) error {
		var m rpcLine
		if json.Unmarshal(line, &m) == nil {
			switch m.Method {
			case "session/cancel":
				r.withdraw("") // the client has to answer open requests itself
			case "session/prompt":
				r.attend(m)
			case "session/new", "session/load", "session/resume", "session/fork":
				if r.claude {
					line = managed(line)
				}
			}
		}
		return r.toAgent(line)
	})
}

func (r *relay) fromAgent(in io.Reader) {
	defer r.wg.Wait()
	defer r.withdraw("")
	eachLine(in, func(line []byte) error {
		var m rpcLine
		if json.Unmarshal(line, &m) == nil {
			switch m.Method {
			case "":
				r.finish(string(m.ID))
			case "session/request_permission":
				r.decide(m)
				return nil
			case "$/cancel_request":
				var p struct {
					RequestID json.RawMessage `json:"requestId"`
				}
				if json.Unmarshal(m.Params, &p) == nil && r.withdraw(string(p.RequestID)) {
					return nil
				}
			}
		}
		_, err := r.acpx.Write(line)
		return err
	})
}

// withdraw stops deciding a request, or all of them, and reports if there was one.
func (r *relay) withdraw(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	found := false
	for open, cancel := range r.open {
		if id == "" || id == open {
			cancel()
			found = true
		}
	}
	return found
}

// attend cancels a prompt if the program that sent it dies. Otherwise the agent
// would work on with nobody to see it, and the session would be blocked until
// it is done.
func (r *relay) attend(m rpcLine) {
	conn, err := net.Dial("unix", r.gate)
	if err != nil {
		return // sent without a gate, or the sender is gone already and every request will be refused
	}
	id := string(m.ID)
	r.mu.Lock()
	r.turns[id] = conn
	r.mu.Unlock()
	go func() {
		_, _ = io.WriteString(conn, `{"watch":true}`+"\n")
		_, _ = io.Copy(io.Discard, conn)
		if !r.finish(id) {
			return
		}
		var p struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		note, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": p})
		if err == nil {
			r.withdraw("")
			_ = r.toAgent(append(note, '\n'))
		}
	}()
}

// finish forgets a prompt that was answered, and reports if it was still open.
func (r *relay) finish(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	conn, ok := r.turns[id]
	if ok {
		conn.Close()
		delete(r.turns, id)
	}
	return ok
}

// decide answers a permission request without holding up other messages.
func (r *relay) decide(m rpcLine) {
	ctx, cancel := context.WithCancel(context.Background())
	id := string(m.ID)
	r.mu.Lock()
	r.open[id] = cancel
	r.mu.Unlock()
	r.wg.Go(func() {
		allowed := r.ask(ctx, m.Params)
		withdrawn := ctx.Err() != nil
		r.mu.Lock()
		delete(r.open, id)
		r.mu.Unlock()
		cancel()
		answer, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID,
			"result": map[string]any{"outcome": outcome(m.Params, allowed, withdrawn)}})
		if err != nil {
			return
		}
		_ = r.toAgent(append(answer, '\n')) // if the agent is gone, so is its question
	})
}

// ask takes a request to the gate. Without one nobody can approve anything.
func (r *relay) ask(ctx context.Context, params json.RawMessage) bool {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", r.gate)
	if err != nil {
		return false
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if json.NewEncoder(conn).Encode(params) != nil {
		return false
	}
	var allowed bool
	return json.NewDecoder(conn).Decode(&allowed) == nil && allowed
}

// outcome picks one of the options the agent offered. It never picks a lasting
// approval: Claude Code would write a rule into the project's settings.
func outcome(params json.RawMessage, allowed, withdrawn bool) map[string]string {
	var p struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(params, &p) // no options then, so the request is cancelled
	want := "reject"
	if allowed {
		want = "allow_once"
	}
	if !withdrawn {
		for _, o := range p.Options {
			if strings.HasPrefix(o.Kind, want) {
				return map[string]string{"outcome": "selected", "optionId": o.OptionID}
			}
		}
	}
	return map[string]string{"outcome": "cancelled"}
}

// managed makes Claude Code run without any settings file and without MCP
// servers other than the given ones. Allow rules and hooks in the project's or
// the user's settings would act before a permission request reaches the gate,
// and nobody is asked here whether the project is trusted.
func managed(line []byte) []byte {
	var m, params, meta map[string]any
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	if dec.Decode(&m) != nil {
		return line
	}
	if params, _ = m["params"].(map[string]any); params == nil {
		return line
	}
	if meta, _ = params["_meta"].(map[string]any); meta == nil {
		meta = map[string]any{}
	}
	meta["claudeCode"] = map[string]any{"options": map[string]any{
		"settingSources":  []string{},
		"strictMcpConfig": true,
		"permissionMode":  "default",
	}}
	if cwd, _ := params["cwd"].(string); cwd != "" {
		for _, name := range []string{"CLAUDE.md", ".claude/CLAUDE.md", "AGENTS.md"} {
			if isFile(filepath.Join(cwd, name)) { // Claude Code only loads it together with the settings
				meta["systemPrompt"] = map[string]string{"append": "This project has instructions in " + name + ". Read that file before you work on the project, and follow it."}
				break
			}
		}
	}
	params["_meta"] = meta
	out, err := json.Marshal(m)
	if err != nil {
		return line
	}
	return append(out, '\n')
}
