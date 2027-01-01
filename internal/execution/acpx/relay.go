package acpx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"sync"
	"time"
)

// RelayCommand is the hidden command that runs Relay.
const RelayCommand = "acp-relay"

// gateVar tells the relay where to find the gate of its session. ACPX passes
// its environment on to the agent.
const gateVar = "AMAI_AGENT_GATE"

// turnKey marks a prompt with the turn it belongs to. The gate's address is that
// of the session, so it does not tell whose prompt this is.
const turnKey = "amai-agent/turn"

// warmKey marks a prompt that is only there to start the agent.
const warmKey = "amai-agent/warm"

// rpcLine is what the relay needs to know about a JSON-RPC message.
type rpcLine struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Error  json.RawMessage `json:"error"`
}

// relay stands between ACPX and an agent and passes messages through, except
// for permission requests, which it takes to the gate of the running turn.
//
// ACPX's command line cannot forward these requests: without a terminal of its
// own it decides by itself, and its tool rules match the first word of a title,
// which for a shell command is text chosen by the model.
type relay struct {
	gate    string // socket path
	backend adapter

	agent, acpx *peer

	mu    sync.Mutex
	open  map[string]context.CancelFunc // permission requests being decided, by id
	own   chan bool                     // whether our own request worked; nil: none is open
	turns map[string]net.Conn           // to the gate, for prompts being answered, by id
	wg    sync.WaitGroup
}

// peer is one side of the relay. Its messages come from several goroutines.
type peer struct {
	mu sync.Mutex
	w  io.Writer
}

func (p *peer) send(line []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, err := p.w.Write(line)
	return err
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
	r := &relay{gate: os.Getenv(gateVar), backend: adapterFor(backend), agent: &peer{w: stdin}, acpx: &peer{w: os.Stdout}, open: map[string]context.CancelFunc{}, turns: map[string]net.Conn{}}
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

func (r *relay) fromACPX(in io.Reader) {
	eachLine(in, func(line []byte) error {
		var m rpcLine
		if json.Unmarshal(line, &m) == nil {
			switch m.Method {
			case "session/cancel":
				r.withdraw("") // the client has to answer open requests itself
			case "session/prompt":
				return r.prompt(m, line)
			case "session/new", "session/load", "session/resume", "session/fork":
				line = r.backend.opening(line)
			}
		}
		return r.agent.send(line)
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
				if r.answered(m) {
					return nil
				}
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
		return r.acpx.send(line)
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

// prompt passes a prompt on if the program that sent it is still there, and
// cancels it if that program dies later. Otherwise the agent would work with
// nobody to see it, and the session would be blocked until it is done.
// The agent may still be running from an earlier turn, so every prompt also
// says how it is to treat what it wants to do.
func (r *relay) prompt(m rpcLine, line []byte) error {
	var p struct {
		SessionID string `json:"sessionId"`
		Prompt    []struct {
			Meta map[string]any `json:"_meta"`
		} `json:"prompt"`
	}
	_ = json.Unmarshal(m.Params, &p)
	if len(p.Prompt) > 0 && p.Prompt[0].Meta[warmKey] != nil {
		return r.acpx.send(fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}`+"\n", m.ID))
	}
	if len(p.Prompt) == 0 || p.Prompt[0].Meta[turnKey] == nil {
		return r.agent.send(line) // sent without a gate
	}
	conn, auto, effort, err := r.attend(p.Prompt[0].Meta[turnKey])
	if err == nil && !r.setMode(p.SessionID, auto) {
		conn.Close()
		return r.acpx.send(fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32603,"message":"the backend did not go back to asking for permission"}}`+"\n", m.ID))
	}
	if err != nil {
		return r.acpx.send(fmt.Appendf(nil, `{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}`+"\n", m.ID))
	}
	if option := r.backend.effort(); option != "" && effort != "" {
		// The model may not have this level; then it keeps the one it has.
		r.ask("session/set_config_option", map[string]string{"sessionId": p.SessionID, "configId": option, "value": effort})
	}
	id := string(m.ID)
	r.mu.Lock()
	r.turns[id] = conn
	r.mu.Unlock()
	if err := r.agent.send(line); err != nil {
		return err
	}
	go func() {
		_, _ = io.Copy(io.Discard, conn)
		if !r.finish(id) {
			return
		}
		note, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]string{"sessionId": p.SessionID}})
		if err == nil {
			r.withdraw("")
			_ = r.agent.send(append(note, '\n'))
		}
	}()
	return nil
}

// attend connects to the program that runs a turn. The connection ends when
// that program does, or the turn. Whoever answers may be running a later turn
// already: a prompt can still be on its way when its sender dies.
// It also says if the agent is to judge by itself what is safe, and how much it
// is to think; empty: as it likes.
func (r *relay) attend(turn any) (conn net.Conn, auto bool, effort string, err error) {
	conn, err = net.Dial("unix", r.gate)
	if err != nil {
		return nil, false, "", err
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	var here bool
	if err = json.NewEncoder(conn).Encode(map[string]any{"turn": turn}); err == nil {
		dec := json.NewDecoder(conn)
		if err = dec.Decode(&here); err == nil && !here {
			err = errors.New("another turn runs there")
		}
		if err == nil {
			err = errors.Join(dec.Decode(&auto), dec.Decode(&effort))
		}
	}
	if err != nil {
		conn.Close()
		return nil, false, "", err
	}
	return conn, auto, effort, conn.SetDeadline(time.Time{})
}

// setMode tells the agent whether to judge by itself, and reports if it may be
// prompted now. An agent that cannot is still safe to prompt: it asks. One that
// does not go back to asking is not.
func (r *relay) setMode(session string, auto bool) bool {
	mode, judging := r.backend.modes()
	if auto && judging != "" {
		mode = judging
	}
	if mode == "" {
		return true
	}
	ok, answered := r.ask("session/set_mode", map[string]string{"sessionId": session, "modeId": mode})
	return answered && (ok || auto)
}

const ownRequest = `"amai-agent/own"`

// ask sends the agent a request of our own, one at a time.
func (r *relay) ask(method string, params map[string]string) (ok, answered bool) {
	line, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": json.RawMessage(ownRequest), "method": method, "params": params})
	if err != nil {
		return false, false
	}
	done := make(chan bool, 1)
	r.mu.Lock()
	r.own = done
	r.mu.Unlock()
	if r.agent.send(append(line, '\n')) != nil {
		return false, false
	}
	select {
	case ok := <-done:
		return ok, true
	case <-time.After(30 * time.Second):
		return false, false
	}
}

// answered reports if a response is the one that ask waits for.
func (r *relay) answered(m rpcLine) bool {
	if string(m.ID) != ownRequest {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.own != nil {
		r.own <- m.Error == nil
		r.own = nil
	}
	return true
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
		allowed := askGate(ctx, r.gate, m.Params)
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
		_ = r.agent.send(append(answer, '\n')) // if the agent is gone, so is its question
	})
}

// outcome picks one of the options the agent offered. It never picks a lasting
// one: Claude Code would write a rule into the project's settings, and Codex into
// its own.
func outcome(params json.RawMessage, allowed, withdrawn bool) map[string]string {
	var p struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(params, &p) // no options then, so the request is cancelled
	want := "reject_once"
	if allowed {
		want = "allow_once"
	}
	if !withdrawn {
		for _, o := range p.Options {
			if o.Kind == want {
				return map[string]string{"outcome": "selected", "optionId": o.OptionID}
			}
		}
	}
	return map[string]string{"outcome": "cancelled"}
}
