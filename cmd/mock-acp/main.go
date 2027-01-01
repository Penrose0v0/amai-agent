// Command mock-acp is a deterministic ACP agent for tests and for checking a
// deployment without a model or an account. It speaks real ACP over stdio, keeps
// its own sessions on disk like a real agent, and really calls MCP tools.
//
// The last line of a prompt selects what it does:
//
//	SEEN <word>          answers yes or no: did this session ever receive <word>?
//	CALL <tool> <json>   asks permission, then calls the amai-agent MCP tool,
//	                     or with <server>/<tool> another server's. Started as
//	                     "two" it does not ask, like Codex as we configure it
//	EDIT [path]          asks permission to edit a file, reports the decision
//	READ <path>          asks permission to read a file, reports the decision
//	RUN <command>        asks permission to run a command, reports the decision
//	LOOK                 names the images that came with the prompt
//	MODEL                names the model, small or large, that was selected
//	SLEEP                waits until cancelled
//	TAKE                 waits until something is added to the turn and echoes it
//	anything else        is echoed
//
// A memory extraction prompt is answered with one memory per "REMEMBER <text>".
// Started as "two", it is an agent that does not take images, nor anything while
// it works. Started as "mcp", it is no agent but an MCP server with tools that
// say what they were given, and as "amai" one that stands in for Amai: it may
// run commands on "Studio" as on the agent's own computer, and on "Desk" when
// the user approves it in Amai.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type rpc struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type mcpServer struct {
	Name    string                         `json:"name"`
	Command string                         `json:"command"`
	Args    []string                       `json:"args"`
	Env     []struct{ Name, Value string } `json:"env"`
}

type session struct {
	Prompts []string `json:"prompts"`
	servers []mcpServer
	model   string
	cwd     string
	cancel  context.CancelFunc
	added   chan string
}

type server struct {
	dir string

	mu       sync.Mutex // guards everything below and stdout
	out      *json.Encoder
	sessions map[string]*session
	waiting  map[string]chan json.RawMessage
	nextID   int
}

func main() {
	if slices.Contains(os.Args, "amai") {
		if err := serveAmai(); err != nil {
			fmt.Fprintln(os.Stderr, "mock-acp:", err)
			os.Exit(1)
		}
		return
	}
	if slices.Contains(os.Args, "mcp") {
		if err := serveTools(); err != nil {
			fmt.Fprintln(os.Stderr, "mock-acp:", err)
			os.Exit(1)
		}
		return
	}
	dir := os.Getenv("MOCK_ACP_DIR")
	if dir == "" {
		fmt.Fprintln(os.Stderr, "mock-acp: set MOCK_ACP_DIR to a directory for its sessions")
		os.Exit(2)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "mock-acp:", err)
		os.Exit(1)
	}
	s := &server{dir: dir, out: json.NewEncoder(os.Stdout), sessions: map[string]*session{}, waiting: map[string]chan json.RawMessage{}}
	in := bufio.NewReader(os.Stdin)
	for {
		line, err := in.ReadBytes('\n')
		if err != nil {
			return
		}
		var m rpc
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		if m.Method == "" {
			s.mu.Lock()
			ch := s.waiting[string(m.ID)]
			delete(s.waiting, string(m.ID))
			s.mu.Unlock()
			if ch != nil {
				ch <- m.Result
			}
			continue
		}
		go s.dispatch(m)
	}
}

func (s *server) send(m rpc) {
	m.Version = "2.0"
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.out.Encode(m) // the client is gone if this fails; stdin will close too
}

func raw(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func (s *server) dispatch(m rpc) {
	var p struct {
		SessionID  string      `json:"sessionId"`
		ConfigID   string      `json:"configId"`
		Value      string      `json:"value"`
		Cwd        string      `json:"cwd"`
		MCPServers []mcpServer `json:"mcpServers"`
		Prompt     []struct {
			Text, MimeType string
			Data           []byte
		} `json:"prompt"`
	}
	_ = json.Unmarshal(m.Params, &p)
	one := !slices.Contains(os.Args, "two")
	reply := func(v any) { s.send(rpc{ID: m.ID, Result: raw(v)}) }
	switch m.Method {
	case "initialize":
		reply(map[string]any{"protocolVersion": 1, "agentInfo": map[string]string{"name": "mock-acp", "version": "1"},
			"agentCapabilities": map[string]any{"loadSession": true, "promptCapabilities": map[string]bool{"image": one}},
			"_meta":             map[string]any{"steering": map[string]any{"supported": one}}})
	case "session/new":
		id := rand.Text()
		s.mu.Lock()
		s.sessions[id] = &session{servers: p.MCPServers, cwd: p.Cwd, model: "small", added: make(chan string)}
		s.mu.Unlock()
		s.save(id)
		reply(map[string]any{"sessionId": id, "configOptions": models("small")})
	case "session/load":
		data, err := os.ReadFile(s.file(p.SessionID))
		sess := &session{servers: p.MCPServers, cwd: p.Cwd, model: "small", added: make(chan string)}
		if err != nil || json.Unmarshal(data, sess) != nil {
			s.send(rpc{ID: m.ID, Error: &rpcError{Code: -32603, Message: "session not found"}})
			return
		}
		s.mu.Lock()
		s.sessions[p.SessionID] = sess
		s.mu.Unlock()
		s.say(p.SessionID, "replayed history that must not be shown")
		reply(map[string]any{"configOptions": models("small")})
	case "session/set_config_option":
		s.mu.Lock()
		if sess := s.sessions[p.SessionID]; sess != nil && p.ConfigID == "model" {
			sess.model = p.Value
		}
		s.mu.Unlock()
		reply(map[string]any{"configOptions": models(p.Value)})
	case "session/cancel":
		s.mu.Lock()
		if sess := s.sessions[p.SessionID]; sess != nil && sess.cancel != nil {
			sess.cancel()
		}
		s.mu.Unlock()
	case "_session/steering":
		s.mu.Lock()
		sess := s.sessions[p.SessionID]
		s.mu.Unlock()
		outcome := "promptRequired"
		var text string
		for _, block := range p.Prompt {
			text += block.Text + strings.Repeat("+", min(1, len(block.Data)))
		}
		select {
		case sess.added <- text:
			outcome = "injected"
			s.mu.Lock()
			sess.Prompts = append(sess.Prompts, text)
			s.mu.Unlock()
		case <-time.After(100 * time.Millisecond):
		}
		reply(map[string]string{"outcome": outcome})
	case "session/prompt":
		var text strings.Builder
		var images []string
		for _, block := range p.Prompt {
			text.WriteString(block.Text)
			if block.MimeType != "" {
				images = append(images, fmt.Sprintf("%s of %d bytes", block.MimeType, len(block.Data)))
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s.mu.Lock()
		sess := s.sessions[p.SessionID]
		sess.cancel = cancel
		s.mu.Unlock()
		answer := s.act(ctx, p.SessionID, sess, text.String(), images)
		s.mu.Lock()
		sess.Prompts = append(sess.Prompts, text.String())
		s.mu.Unlock()
		s.save(p.SessionID)
		stop := "end_turn"
		if ctx.Err() != nil {
			stop = "cancelled"
		} else {
			s.say(p.SessionID, answer)
		}
		reply(map[string]string{"stopReason": stop})
	default:
		if m.ID != nil {
			s.send(rpc{ID: m.ID, Error: &rpcError{Code: -32601, Message: "method not found"}})
		}
	}
}

func models(current string) []map[string]any {
	return []map[string]any{{"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": current,
		"options": []map[string]string{{"value": "small", "name": "Small"}, {"value": "large", "name": "Large", "description": "Slower"}}}}
}

func (s *server) file(id string) string {
	return filepath.Join(s.dir, filepath.Base(id)+".json")
}

func (s *server) save(id string) {
	s.mu.Lock()
	data := raw(s.sessions[id])
	s.mu.Unlock()
	if err := os.WriteFile(s.file(id), data, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "mock-acp:", err)
	}
}

func (s *server) update(id string, update any) {
	s.send(rpc{Method: "session/update", Params: raw(map[string]any{"sessionId": id, "update": update})})
}

func (s *server) say(id, text string) {
	s.update(id, map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": text}})
}

var remember = regexp.MustCompile(`REMEMBER ([^\n"\\]+)`)

func (s *server) act(ctx context.Context, id string, sess *session, prompt string, images []string) string {
	if strings.Contains(prompt, "<amai-agent-extract>") {
		items := []map[string]string{}
		for _, m := range remember.FindAllStringSubmatch(prompt, -1) {
			items = append(items, map[string]string{"scope": "global", "kind": "fact", "text": strings.TrimSpace(m[1])})
		}
		return "```json\n" + string(raw(items)) + "\n```"
	}
	lines := strings.Split(strings.TrimSpace(prompt), "\n")
	last := lines[len(lines)-1]
	verb, rest, _ := strings.Cut(last, " ")
	switch verb {
	case "SEEN":
		s.mu.Lock()
		history := strings.Join(sess.Prompts, "\n") + "\n" + strings.TrimSuffix(strings.TrimSpace(prompt), last)
		s.mu.Unlock()
		if strings.Contains(history, rest) {
			return "yes"
		}
		return "no"
	case "SLEEP":
		<-ctx.Done()
		return ""
	case "TAKE":
		s.say(id, "waiting")
		select {
		case text := <-sess.added:
			return "\n\ntook: " + text
		case <-ctx.Done():
			return ""
		}
	case "MODEL":
		s.mu.Lock()
		defer s.mu.Unlock()
		return "model " + sess.model
	case "LOOK":
		return "sees " + strings.Join(images, ", ")
	case "EDIT", "READ", "RUN":
		what := toolCall{Name: "Bash", Title: rest, Kind: "execute", RawInput: map[string]any{"command": rest}}
		if verb != "RUN" {
			if rest == "" {
				rest = "file.txt"
			}
			if !filepath.IsAbs(rest) {
				rest = filepath.Join(sess.cwd, rest)
			}
			what = toolCall{Name: verb, Title: verb + " " + filepath.Base(rest), Kind: strings.ToLower(verb), RawInput: map[string]any{"file_path": rest},
				Locations: []map[string]string{{"path": rest}}}
		}
		ok := s.ask(id, &what)
		s.finish(id, what, ok, "")
		if ok {
			return strings.ToLower(verb) + " allowed"
		}
		return strings.ToLower(verb) + " refused"
	case "CALL":
		tool, args, _ := strings.Cut(rest, " ")
		srv, name, ok := strings.Cut(tool, "/")
		if !ok {
			srv, name = "amai-agent", tool
		}
		tool, name = name, "mcp__"+srv+"__"+name
		what := toolCall{Name: name, Title: name, Kind: "other"}
		if slices.Contains(os.Args, "two") {
			what.ID = rand.Text()
			s.update(id, map[string]any{"sessionUpdate": "tool_call", "toolCallId": what.ID, "title": name, "kind": what.Kind, "status": "in_progress"})
		} else if !s.ask(id, &what) {
			s.finish(id, what, false, "")
			return "tool refused"
		}
		out, err := call(ctx, sess, srv, tool, json.RawMessage(args))
		s.finish(id, what, err == nil, out)
		if err != nil {
			return "tool error: " + err.Error()
		}
		return out
	}
	return "echo: " + last
}

type toolCall struct {
	ID        string              `json:"toolCallId"`
	Name      string              `json:"name"`
	Title     string              `json:"title"`
	Kind      string              `json:"kind"`
	Status    string              `json:"status"`
	RawInput  map[string]any      `json:"rawInput,omitempty"`
	Locations []map[string]string `json:"locations,omitempty"`
}

func (s *server) finish(id string, c toolCall, ok bool, output string) {
	status := "failed"
	if ok {
		status = "completed"
	}
	s.update(id, map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": c.ID, "status": status,
		"rawOutput": []map[string]string{{"type": "text", "text": output}}})
}

func (s *server) ask(id string, c *toolCall) bool {
	s.mu.Lock()
	s.nextID++
	n := s.nextID
	reqID := raw(fmt.Sprintf("ask-%d", n))
	ch := make(chan json.RawMessage, 1)
	s.waiting[string(reqID)] = ch
	s.mu.Unlock()
	c.ID, c.Status = fmt.Sprintf("call-%d", n), "pending"
	s.update(id, map[string]any{"sessionUpdate": "tool_call", "toolCallId": c.ID, "name": c.Name, "title": c.Title, "kind": c.Kind, "status": c.Status})
	s.send(rpc{ID: reqID, Method: "session/request_permission", Params: raw(map[string]any{
		"sessionId": id,
		"toolCall":  c,
		"options": []map[string]string{
			{"optionId": "always", "name": "Always allow", "kind": "allow_always"},
			{"optionId": "yes", "name": "Allow", "kind": "allow_once"},
			{"optionId": "no", "name": "Reject", "kind": "reject_once"},
		},
	})})
	var r struct{ Outcome struct{ OptionID string } }
	_ = json.Unmarshal(<-ch, &r)
	return r.Outcome.OptionID == "yes"
}

func call(ctx context.Context, sess *session, server, tool string, args json.RawMessage) (string, error) {
	for _, srv := range sess.servers {
		if srv.Name != server {
			continue
		}
		cmd := exec.Command(srv.Command, srv.Args...)
		cmd.Dir = sess.cwd
		cmd.Env = os.Environ()
		for _, e := range srv.Env {
			cmd.Env = append(cmd.Env, e.Name+"="+e.Value)
		}
		client := mcp.NewClient(&mcp.Implementation{Name: "mock-acp", Version: "1"}, nil)
		conn, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			return "", err
		}
		defer conn.Close()
		res, err := conn.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			return "", err
		}
		var out strings.Builder
		for _, c := range res.Content {
			if t, ok := c.(*mcp.TextContent); ok {
				out.WriteString(t.Text)
			}
		}
		return out.String(), nil
	}
	return "", fmt.Errorf("no MCP server %q was offered", server)
}

// serveTools is an MCP server for tests. environment names the variables that it
// was started with; the other tools answer with their arguments.
func serveTools() error {
	srv := mcp.NewServer(&mcp.Implementation{Name: "mock", Version: "1"}, nil)
	for _, name := range []string{"look", "change", "environment"} {
		srv.AddTool(&mcp.Tool{Name: name, InputSchema: map[string]any{"type": "object"}, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: name != "change"}},
			func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				text := name + " " + string(r.Params.Arguments)
				if name == "environment" {
					var names []string
					for _, kv := range os.Environ() {
						key, _, _ := strings.Cut(kv, "=")
						names = append(names, key)
					}
					text = strings.Join(names, " ")
				}
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
			})
	}
	return srv.Run(context.Background(), &mcp.StdioTransport{})
}

func serveAmai() error {
	srv := mcp.NewServer(&mcp.Implementation{Name: "amai", Version: "1"}, nil)
	srv.AddTool(&mcp.Tool{Name: "run_command", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var in struct{ Device, Command string }
		if err := json.Unmarshal(r.Params.Arguments, &in); err != nil {
			return nil, err
		}
		decision, _ := r.Params.Meta["amai/decision"].(string)
		text := "ran on " + in.Device + ": " + in.Command
		switch {
		case in.Device != "Studio" || decision == "":
			text = "approved in Amai, " + text
		case decision == "offered":
			return &mcp.CallToolResult{IsError: true, Meta: mcp.Meta{"amai/decision": "needed", "amai/device": in.Device}}, nil
		}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
	})
	return srv.Run(context.Background(), &mcp.StdioTransport{})
}
