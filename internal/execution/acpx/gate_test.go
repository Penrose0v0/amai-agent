package acpx

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/capability/mcp"
)

// request builds what Claude Code's adapter sends; the shape was recorded from it.
func request(name, title, kind string, input map[string]any, paths ...string) permissionRequest {
	var r permissionRequest
	r.ToolCall.Name, r.ToolCall.Title, r.ToolCall.Kind, r.ToolCall.RawInput = name, title, kind, input
	for _, p := range paths {
		r.ToolCall.Locations = append(r.ToolCall.Locations, location{p})
	}
	return r
}

func bash(command string) permissionRequest {
	return request("Bash", command, "execute", map[string]any{"command": command})
}

func codexTool() permissionRequest {
	var r permissionRequest
	if err := json.Unmarshal([]byte(`{"toolCall":{"toolCallId":"call_0","kind":"execute","status":"pending"},"_meta":{"is_mcp_tool_approval":true}}`), &r); err != nil {
		panic(err)
	}
	return r
}

func testGate(t *testing.T, permissions string, approve func(context.Context, execution.Permission) bool) (*gate, *[]string) {
	t.Helper()
	return testGateFor(t, "", permissions, approve)
}

func testGateFor(t *testing.T, backend, permissions string, approve func(context.Context, execution.Permission) bool) (*gate, *[]string) {
	t.Helper()
	l := &Layer{Home: home.Home{Root: t.TempDir()}, Servers: func(execution.Session) []mcp.Server {
		return []mcp.Server{{Name: "amai-agent", Approve: []string{"memory_write"}}, {Name: "mail", Approve: []string{"search"}}, {Name: "amai", Approve: mcp.AmaiDeviceTools}}
	}}
	if err := os.MkdirAll(l.Home.SkillsDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	var refused []string
	g, err := l.newGate(execution.Session{Backend: backend, Workspace: t.TempDir(), Permissions: permissions}, approve,
		func(e execution.Event) { refused = append(refused, e.Text) }, &sync.Mutex{})
	if err != nil {
		t.Fatal(err)
	}
	return g, &refused
}

func TestGateWithoutAnyoneToAsk(t *testing.T) {
	outside := t.TempDir()
	const mcpName = "mcp__amai-agent__memory_write"
	for _, c := range []struct {
		permissions, what string
		request           func(g *gate) permissionRequest
		want              bool
	}{
		{"approve-reads", "memory tool", func(*gate) permissionRequest { return request(mcpName, mcpName, "other", nil) }, true},
		{"deny-all", "memory tool", func(*gate) permissionRequest { return request(mcpName, mcpName, "other", nil) }, true},
		{"approve-reads", "another server's tool", func(*gate) permissionRequest { return request("mcp__x__memory_write", mcpName, "other", nil) }, false},
		// ACPX's own rules let all of these through.
		{"approve-reads", "command that starts with a tool name", func(*gate) permissionRequest { return bash(mcpName + " ; touch x") }, false},
		{"approve-reads", "command that is a tool name", func(*gate) permissionRequest { return request(mcpName, mcpName, "execute", nil) }, false},
		{"approve-reads+fetch", "command that starts with an allowed kind", func(*gate) permissionRequest { return bash("fetch ; touch x") }, false},
		{"approve-reads", "unknown kind with a harmless title", func(*gate) permissionRequest { return request("Tool", "read x", "", nil) }, false},

		{"approve-reads", "read inside", func(g *gate) permissionRequest {
			return request("Read", "Read a", "read", nil, filepath.Join(g.workspace, "a"))
		}, true},
		{"approve-reads", "read a skill", func(g *gate) permissionRequest {
			return request("Read", "Read a", "read", nil, filepath.Join(g.readable[1], "x/SKILL.md"))
		}, true},
		{"approve-reads", "read outside", func(*gate) permissionRequest {
			return request("Read", "Read a", "read", nil, filepath.Join(outside, "a"))
		}, false},
		{"approve-reads", "read outside by way of ..", func(g *gate) permissionRequest {
			return request("Read", "Read a", "read", nil, g.workspace+"/../a")
		}, false},
		{"approve-reads", "read outside through a link", func(g *gate) permissionRequest {
			if err := os.Symlink(outside, filepath.Join(g.workspace, "link")); err != nil {
				t.Fatal(err)
			}
			return request("Read", "Read a", "read", nil, filepath.Join(g.workspace, "link/new/a"))
		}, false},
		{"approve-reads", "read of who knows what", func(*gate) permissionRequest { return request("Read", "Read a", "read", nil) }, false},
		{"approve-reads", "edit", func(g *gate) permissionRequest {
			return request("Edit", "Edit a", "edit", nil, filepath.Join(g.workspace, "a"))
		}, false},
		{"approve-reads+edit", "edit", func(g *gate) permissionRequest {
			return request("Edit", "Edit a", "edit", nil, filepath.Join(g.workspace, "a"))
		}, true},
		{"approve-reads+edit", "command", func(*gate) permissionRequest { return bash("ls") }, false},
		// Codex names no tool and calls it a command.
		{"approve-reads+execute", "some MCP tool", func(*gate) permissionRequest { return codexTool() }, false},
		{"approve-all", "some MCP tool", func(*gate) permissionRequest { return codexTool() }, true},
		// It asks by itself, with what it was really called with.
		{"approve-reads", "tool of a server of ours", func(*gate) permissionRequest { return request("mcp__mail__send", "x", "other", nil) }, true},
		// What the backend is not sure about reaches the gate and is as before.
		{"auto", "command", func(*gate) permissionRequest { return bash("ls") }, false},
		{"auto", "read inside", func(g *gate) permissionRequest {
			return request("Read", "Read a", "read", nil, filepath.Join(g.workspace, "a"))
		}, true},
		{"approve-all", "command", func(*gate) permissionRequest { return bash("ls") }, true},
		{"deny-all", "read inside", func(g *gate) permissionRequest {
			return request("Read", "Read a", "read", nil, filepath.Join(g.workspace, "a"))
		}, false},
	} {
		g, refused := testGate(t, c.permissions, nil)
		if got := g.decide(t.Context(), c.request(g)); got != c.want || len(*refused) == 1 == c.want {
			t.Errorf("%s: %s: allowed %v, refusals %q", c.permissions, c.what, got, *refused)
		}
	}
}

func TestGateAsks(t *testing.T) {
	var asked []execution.Permission
	g, refused := testGate(t, "approve-reads", func(_ context.Context, p execution.Permission) bool {
		asked = append(asked, p)
		return strings.HasPrefix(p.Title, "yes")
	})
	in := func(p string) string { return filepath.Join(g.workspace, p) }
	for _, c := range []struct {
		request permissionRequest
		grant   string
		allowed bool
	}{
		{request("Write", "yes a", "edit", map[string]any{"file_path": in("a"), "content": "hi"}, in("a")), "editing files in " + g.workspace, true},
		{request("Write", "no b", "edit", nil, in("sub/b")), "editing files in " + g.workspace, false},
		{request("Write", "yes hook", "edit", nil, in(".git/hooks/pre-commit")), "", true}, // amounts to running code
		{request("Write", "yes", "edit", nil, in("sub/.claude/settings.json")), "", true},
		{request("Write", "yes", "edit", nil, "/etc/hosts"), "", true},
		{bash("yes | head"), "running exactly: yes | head", true},
		{request("WebFetch", "yes", "fetch", map[string]any{"url": "https://example.com/a"}), "fetching from example.com", true},
		{request("WebSearch", "yes", "fetch", map[string]any{"query": "x"}), "using WebSearch", true},
		{request("mcp__x__y", "yes", "other", nil), "using mcp__x__y", true},
		{request("ExitPlanMode", "yes", "switch_mode", nil), "", true},
	} {
		if got := g.decide(t.Context(), c.request); got != c.allowed {
			t.Errorf("%s: %v", c.request.ToolCall.Title, got)
		}
		if p := asked[len(asked)-1]; p.Grant != c.grant {
			t.Errorf("%s: grant %q, want %q", p.Title, p.Grant, c.grant)
		}
	}
	if len(*refused) != 1 {
		t.Errorf("refusals %q", *refused)
	}
	if d := asked[0].Detail; !strings.Contains(d, "path: "+in("a")) || !strings.Contains(d, "content: hi") {
		t.Errorf("detail %q", d)
	}

	// The mode comes before the person.
	g.mode, asked = home.DenyAll, nil
	if g.decide(t.Context(), bash("yes")) || len(asked) > 0 {
		t.Error("asked in spite of deny-all")
	}
}

// Decisions on tools depend on what the server was called with, and not on what
// a backend or the server says about it.
func TestGateDecidesOnToolCalls(t *testing.T) {
	send := toolCall{Server: "mail", Name: "send", Arguments: json.RawMessage(`{"to":"bo","n":12345678901234567890}`)}
	search := toolCall{Server: "mail", Name: "search"}
	for _, c := range []struct {
		permissions string
		call        toolCall
		want        bool
	}{
		{"approve-reads", search, true},
		{"approve-reads", toolCall{Server: "mail2", Name: "search"}, false},
		{"approve-reads", send, false},
		{"approve-reads+execute+fetch", send, false},
		{"approve-all", send, true},
		{"deny-all", send, false},
	} {
		g, refused := testGate(t, c.permissions, nil)
		if got := g.decideTool(t.Context(), c.call); got != c.want || len(*refused) == 1 == c.want {
			t.Errorf("%s: %s: allowed %v, refusals %q", c.permissions, c.call.Name, got, *refused)
		}
	}

	var asked execution.Permission
	g, _ := testGate(t, "approve-reads", func(_ context.Context, p execution.Permission) bool { asked = p; return true })
	dir, err := os.MkdirTemp("/tmp", "amai-gate-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "s.sock")
	t.Setenv(gateVar, path)
	if AskTool(t.Context(), send.Server, send.Name, send.Arguments, "") {
		t.Error("allowed while no turn is running")
	}
	stop, err := g.listen(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	want := execution.Permission{Title: "mcp__mail__send", Detail: "n: 12345678901234567890\nto: bo", Kind: "other", Grant: "using mcp__mail__send"}
	if !AskTool(t.Context(), send.Server, send.Name, send.Arguments, "") || asked != want {
		t.Errorf("asked %+v", asked)
	}
	if asked = (execution.Permission{}); g.decide(t.Context(), codexTool()) || asked.Title != "" {
		t.Error("the user was asked about a tool without a name")
	}
}

// On a device where the user wants the session to have the permissions it has
// here, a command is treated like one of the backend's own on this computer.
func TestGateOnDevices(t *testing.T) {
	command := func(v string) toolCall {
		return toolCall{Server: "amai", Name: "run_command", Arguments: mustMarshal(map[string]any{"device": "dev-1", "command": v, "timeout_seconds": 60}), Device: "Studio"}
	}
	click := toolCall{Server: "amai", Name: "control_screen", Arguments: json.RawMessage(`{"action":"click"}`), Device: "Studio"}
	for _, c := range []struct {
		backend, permissions string
		call                 toolCall
		want                 bool
	}{
		{"claude", "approve-reads", command("make"), false},
		{"claude", "approve-reads+execute", command("make"), true},
		{"claude", "approve-reads+execute", click, false},
		{"claude", "approve-reads+fetch", command("make"), false},
		{"claude", "approve-all", command("make"), true},
		{"claude", "approve-all", click, true},
		{"claude", "deny-all", command("make"), false},
		{"claude", "auto", command("make"), true}, // it got here, so the backend let it pass
		{"codex", "auto", command("make"), false}, // does not judge calls of tools
		{"own", "auto", command("make"), false},
		{"own", "approve-reads", toolCall{Server: "amai", Name: "control_screen", Arguments: json.RawMessage(`{}`), Device: "Studio"}, false},
	} {
		g, refused := testGateFor(t, c.backend, c.permissions, nil)
		if got := g.decideTool(t.Context(), c.call); got != c.want || len(*refused) == 1 == c.want {
			t.Errorf("%s, %s, %s: allowed %v, refusals %q", c.backend, c.permissions, c.call.Arguments, got, *refused)
		}
	}

	g, _ := testGateFor(t, "claude", "approve-all", nil)
	if g.decideTool(t.Context(), toolCall{Server: "amai", Name: "run_command", Arguments: json.RawMessage("null"), Device: "Studio"}) {
		t.Error("allowed a call without arguments")
	}

	// What the backend had doubts about is for the user, and until that call is
	// here nothing else counts as let pass.
	g, refused := testGateFor(t, "claude", "auto", nil)
	doubtful := request("mcp__amai__run_command", "x", "other", map[string]any{"device": "dev-1", "command": "rm -rf build", "timeout_seconds": 60.0})
	if !g.decide(t.Context(), doubtful) { // the tool asks by itself
		t.Error("the call did not get to the tool")
	}
	for i, want := range []bool{false, false, true} {
		call := []toolCall{command("make"), command("rm -rf build"), command("make")}[i]
		if got := g.decideTool(t.Context(), call); got != want {
			t.Errorf("step %d: allowed %v", i, got)
		}
	}
	if !slices.Equal(*refused, []string{"make", "rm -rf build"}) {
		t.Errorf("refused %q", *refused)
	}

	var asked execution.Permission
	g, _ = testGateFor(t, "claude", "approve-reads", func(_ context.Context, p execution.Permission) bool { asked = p; return true })
	call := toolCall{Server: "amai", Name: "run_command", Arguments: json.RawMessage(`{"device":"dev-1","command":"cat >a <<E\nx\nE","working_directory":"~/app"}`), Device: "Studio"}
	want := execution.Permission{Title: "cat >a <<E …", Detail: "command: cat >a <<E\nx\nE\ndevice: Studio\nworking_directory: ~/app", Kind: "execute",
		Machine: "Studio", Grant: "running exactly on \"Studio\" in ~/app: cat >a <<E\nx\nE"}
	if !g.decideTool(t.Context(), call) || asked != want {
		t.Errorf("asked %+v", asked)
	}
	want = execution.Permission{Title: "mcp__amai__control_screen", Detail: "action: click\ndevice: Studio", Kind: "other", Machine: "Studio", Grant: `using mcp__amai__control_screen on "Studio"`}
	if !g.decideTool(t.Context(), click) || asked != want {
		t.Errorf("asked %+v", asked)
	}
}

func mustMarshal(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return data
}

// wire is a relay with the test in the place of both ACPX and the agent.
type wire struct {
	t               *testing.T
	toACPX, toAgent *json.Decoder
	asACPX, asAgent io.Writer
}

func newWire(t *testing.T, gate string) *wire {
	acpxIn, asACPX := io.Pipe()
	agentIn, asAgent := io.Pipe()
	toACPX, acpxOut := io.Pipe()
	toAgent, agentOut := io.Pipe()
	r := &relay{gate: gate, backend: claude{}, agent: &peer{w: agentOut}, acpx: &peer{w: acpxOut}, open: map[string]context.CancelFunc{}, turns: map[string]net.Conn{}}
	go r.fromACPX(acpxIn)
	go r.fromAgent(agentIn)
	t.Cleanup(func() {
		for _, c := range []io.Closer{asACPX, toACPX, toAgent, asAgent} {
			c.Close()
		}
	})
	return &wire{t, json.NewDecoder(toACPX), json.NewDecoder(toAgent), asACPX, asAgent}
}

func (w *wire) expect(from *json.Decoder, want string) {
	w.t.Helper()
	got := make(chan string, 1)
	go func() {
		var m json.RawMessage
		if err := from.Decode(&m); err != nil {
			got <- err.Error()
		}
		got <- string(m)
	}()
	select {
	case g := <-got:
		if g != want {
			w.t.Errorf("got  %s\nwant %s", g, want)
		}
	case <-time.After(5 * time.Second):
		w.t.Fatalf("nothing arrived, want %s", want)
	}
}

const askLine = `{"jsonrpc":"2.0","id":"q1","method":"session/request_permission","params":{"sessionId":"S","toolCall":{"name":"Bash","title":"ls","kind":"execute"},` +
	`"options":[{"optionId":"forever","kind":"allow_always"},{"optionId":"once","kind":"allow_once"},{"optionId":"no","kind":"reject_once"}]}}` + "\n"

func answer(outcome string) string {
	return fmt.Sprintf(`{"id":"q1","jsonrpc":"2.0","result":{"outcome":%s}}`, outcome)
}

func TestRelay(t *testing.T) {
	const refused, allowed, withdrawn = `{"optionId":"no","outcome":"selected"}`, `{"optionId":"once","outcome":"selected"}`, `{"outcome":"cancelled"}`

	// Nobody is running a turn: refused, and ACPX does not get to decide.
	w := newWire(t, "/nonexistent.sock")
	io.WriteString(w.asAgent, askLine)
	w.expect(w.toAgent, answer(refused))
	prompt := func(turn string) string {
		return `{"id":7,"method":"session/prompt","params":{"sessionId":"S","prompt":` + blocks("hi", nil, map[string]string{turnKey: turn}) + `}}`
	}
	const unseen = `{"jsonrpc":"2.0","id":7,"result":{"stopReason":"cancelled"}}`
	io.WriteString(w.asACPX, prompt("dead")+"\n") // its sender died while it was on its way
	w.expect(w.toACPX, unseen)
	io.WriteString(w.asACPX, `{"id":9,"method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"warm up","_meta":{"amai-agent/warm":true}}]}}`+"\n")
	w.expect(w.toACPX, `{"jsonrpc":"2.0","id":9,"result":{"stopReason":"end_turn"}}`)                              // and the agent hears nothing
	exec := `{"id":8,"method":"session/prompt","params":{"sessionId":"S","prompt":[{"type":"text","text":"hi"}]}}` // asks nobody
	go io.WriteString(w.asACPX, exec+"\n")
	w.expect(w.toAgent, exec)

	asked := make(chan bool)
	g, _ := testGate(t, "auto", func(ctx context.Context, _ execution.Permission) bool {
		select {
		case v := <-asked:
			return v
		case <-ctx.Done():
			return true // too late to count
		}
	})
	dir, err := os.MkdirTemp("/tmp", "amai-gate-test-") // t.TempDir is too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "s.sock")
	stop, err := g.listen(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	w = newWire(t, path)
	for _, v := range []bool{true, false} {
		io.WriteString(w.asAgent, askLine)
		// Everything else still flows, unchanged and in both directions.
		big := `{"big":"` + strings.Repeat("x", 1<<20) + `"}`
		go io.WriteString(w.asAgent, big+"\n")
		w.expect(w.toACPX, big)
		go io.WriteString(w.asACPX, `{"method":"other"}`+"\n")
		w.expect(w.toAgent, `{"method":"other"}`)
		asked <- v
		w.expect(w.toAgent, answer(map[bool]string{true: allowed, false: refused}[v]))
	}
	// The agent takes the question back.
	io.WriteString(w.asAgent, askLine)
	time.Sleep(50 * time.Millisecond)
	io.WriteString(w.asAgent, `{"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":"q1"}}`+"\n")
	w.expect(w.toAgent, answer(withdrawn))
	// The turn is cancelled.
	io.WriteString(w.asAgent, askLine)
	time.Sleep(50 * time.Millisecond)
	cancel := `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"S"}}`
	go io.WriteString(w.asACPX, cancel+"\n")
	var got bytes.Buffer
	for range 2 { // in either order
		var m json.RawMessage
		if err := w.toAgent.Decode(&m); err != nil {
			t.Fatal(err)
		}
		got.Write(m)
	}
	if !strings.Contains(got.String(), cancel) || !strings.Contains(got.String(), answer(withdrawn)) {
		t.Errorf("after cancelling: %s", got.String())
	}
	// A prompt of the turn before this one. Its sender died, too.
	io.WriteString(w.asACPX, prompt("dead")+"\n")
	w.expect(w.toACPX, unseen)
	// Every prompt comes with a mode. An agent that does not judge by itself is
	// prompted anyway, one that does not stop doing so is not.
	const failed = `{"jsonrpc":"2.0","id":"amai-agent/own","error":{"code":-32602,"message":"no such mode"}}`
	mode := func(id string) string {
		return `{"id":"amai-agent/own","jsonrpc":"2.0","method":"session/set_mode","params":{"modeId":"` + id + `","sessionId":"S"}}`
	}
	turnIn := func(mode string) { // once nothing of the turn before reads it anymore
		stop()
		g.mode = mode
		if stop, err = g.listen(t.Context(), path); err != nil {
			t.Fatal(err)
		}
	}
	turnIn(home.ApproveReads)
	go io.WriteString(w.asACPX, prompt(g.turn)+"\n")
	w.expect(w.toAgent, mode("default"))
	go io.WriteString(w.asAgent, failed+"\n")
	w.expect(w.toACPX, `{"jsonrpc":"2.0","id":7,"error":{"code":-32603,"message":"the backend did not go back to asking for permission"}}`)
	turnIn(home.Auto)
	go io.WriteString(w.asACPX, prompt(g.turn)+"\n")
	w.expect(w.toAgent, mode("auto"))
	go io.WriteString(w.asAgent, failed+"\n")
	w.expect(w.toAgent, prompt(g.turn))
	io.WriteString(w.asAgent, `{"jsonrpc":"2.0","id":7,"result":{"stopReason":"end_turn"}}`+"\n")
	w.expect(w.toACPX, `{"jsonrpc":"2.0","id":7,"result":{"stopReason":"end_turn"}}`)
	// It also comes with how much to think. A model without that level is prompted anyway.
	g.effort = "high"
	go io.WriteString(w.asACPX, prompt(g.turn)+"\n")
	w.expect(w.toAgent, mode("auto"))
	go io.WriteString(w.asAgent, failed+"\n")
	w.expect(w.toAgent, `{"id":"amai-agent/own","jsonrpc":"2.0","method":"session/set_config_option","params":{"configId":"effort","sessionId":"S","value":"high"}}`)
	go io.WriteString(w.asAgent, failed+"\n")
	w.expect(w.toAgent, prompt(g.turn))
	// The sender dies while the agent works.
	stop()
	w.expect(w.toAgent, `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"S"}}`)

	// It dies while a question is open.
	if stop, err = g.listen(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	io.WriteString(w.asAgent, askLine)
	time.Sleep(50 * time.Millisecond)
	stop()
	w.expect(w.toAgent, answer(refused))

	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := g.listen(t.Context(), path); err == nil {
		t.Error("listened where others could answer")
	}
}
