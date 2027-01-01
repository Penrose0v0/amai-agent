package acpx

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"amai-agent/internal/execution"
)

func play(t *testing.T, resume, lines string) (*stream, []execution.Event, error) {
	t.Helper()
	var events []execution.Event
	s := &stream{resume: resume, tools: map[string]string{}, emit: func(e execution.Event) { events = append(events, e) }}
	for line := range strings.Lines(strings.TrimSpace(lines)) {
		if err := s.handle([]byte(line)); err != nil {
			return s, events, err
		}
	}
	return s, events, nil
}

func TestStream(t *testing.T) {
	s, events, err := play(t, "S", `
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"replayed"}}}}
not json
{"jsonrpc":"2.0","id":4,"method":"session/prompt","params":{"sessionId":"S","prompt":[]}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","messageId":"a","content":{"type":"text","text":"Hel"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","messageId":"a","content":{"type":"text","text":"lo"}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"tool_call","title":"Write x","content":[]}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"compaction_update","status":"completed"}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"S","update":{"sessionUpdate":"agent_message_chunk","messageId":"b","content":{"type":"text","text":"Done"}}}}
{"jsonrpc":"2.0","id":4,"result":{"stopReason":"end_turn"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.result(); got != (execution.Result{Text: "Hello\n\nDone", StopReason: "end_turn", SessionID: "S", Compacted: true}) {
		t.Errorf("result %+v", got)
	}
	var kinds []string
	for _, e := range events {
		kinds = append(kinds, string(e.Type))
	}
	if got := strings.Join(kinds, " "); got != "text text tool compaction text" {
		t.Errorf("events %q", got)
	}
}

func TestToolCalls(t *testing.T) {
	_, events, err := play(t, "", `
{"id":1,"method":"session/prompt","params":{"sessionId":"S"}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"a","name":"Bash","title":"Terminal","kind":"execute","status":"pending","rawInput":{}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"a","title":"ls -la","rawInput":{"command":"ls -la"}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"a","rawOutput":"..."}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"completed"}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"b","name":"mcp__amai__search_memory","title":"mcp__amai__search_memory","kind":"other","status":"pending","rawInput":{}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"b","title":"mcp__amai__search_memory","rawInput":{"query":"cats"}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"c","title":"amai: search_memory","kind":"execute","status":"in_progress","rawInput":{"server":"amai","tool":"search_memory","arguments":{"query":"dogs"}}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"c","status":"failed","rawInput":{"server":"amai","tool":"search_memory","arguments":{"query":"dogs"}}}}}`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range events {
		got = append(got, fmt.Sprintf("%s %s %s|%s|%s|%s", e.Type, e.Tool.ID, e.Tool.Name, e.Tool.Title, e.Tool.Status, string(e.Tool.Input)))
	}
	want := []string{
		"tool a Bash|Terminal|pending|",
		"tool_update a |ls -la||",
		"tool_update a ||completed|",
		"tool b mcp__amai__search_memory|mcp__amai__search_memory|pending|",
		`tool_update b |mcp__amai__search_memory||{"query":"cats"}`,
		`tool c mcp__amai__search_memory|amai: search_memory|in_progress|{"query":"dogs"}`,
		`tool_update c mcp__amai__search_memory||failed|{"query":"dogs"}`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestWhatToolsDidCanBeReadInFull(t *testing.T) {
	long := strings.Repeat("x", 5000) + strings.Repeat("\\ny", 3000)
	_, events, err := play(t, "", `
{"id":1,"method":"session/prompt","params":{"sessionId":"S"}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"claude","name":"Bash","title":"Terminal","rawInput":{}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"claude","title":"make","rawInput":{"command":"make","description":"Builds it"}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"claude","status":"failed","rawOutput":"Exit code 1\n\u001b[31mred\u001b[0m 10%\r20%\r\n"}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"codex","name":"exec_command","title":"ls","rawInput":{"command":"/bin/zsh -lc ls","cwd":"/w"}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"codex","_meta":{"terminal_output_delta":{"data":"one\n"}}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"codex","status":"completed","rawOutput":{"exit_code":0},"_meta":{"terminal_output_delta":{"data":"two\n"}}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"mcp","name":"mcp__amai__get_memory","title":"get","rawInput":{"category":"people"}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"mcp","status":"completed","rawOutput":"private"}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"long","status":"completed","rawOutput":"`+long+`"}}}`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range events[:len(events)-1] {
		got = append(got, fmt.Sprintf("%s|%s|%s", e.Tool.ID, e.Tool.Detail, e.Tool.Result))
	}
	want := []string{"claude||", "claude|description: Builds it|", "claude||Exit code 1\n20%",
		"codex|command: /bin/zsh -lc ls\ncwd: /w|", "codex||one\ntwo", "mcp|category: people|", "mcp||"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	if got := events[len(events)-1].Tool.Result; len(got) > maxToolText+200 || !strings.HasPrefix(got, "xxx") || !strings.HasSuffix(got, "\ny") || !strings.Contains(got, "left out") {
		t.Errorf("%d bytes: %.50s", len(got), got)
	}
}

func TestWhereAMessageWasAdded(t *testing.T) {
	said := func(text string) string {
		return `{"method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + text + `"}}}}` + "\n"
	}
	_, events, err := play(t, "", `{"id":1,"method":"session/prompt","params":{"sessionId":"S"}}
{"id":2,"method":"_session/steering","params":{"sessionId":"S"}}
`+said("before")+`{"id":2,"result":{"outcome":"injected"}}
`+said("after")+`{"id":3,"method":"_session/steering","params":{"sessionId":"S"}}
{"id":3,"result":{"outcome":"promptRequired"}}`)
	if err != nil || len(events) != 3 || events[1].Type != execution.EventAdded || events[2].Text != "after" {
		t.Errorf("%+v %v", events, err)
	}
}

func TestLoadingToolsIsNotShown(t *testing.T) {
	_, events, err := play(t, "", `
{"id":1,"method":"session/prompt","params":{"sessionId":"S"}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"a","name":"ToolSearch","title":"ToolSearch","status":"pending"}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"completed"}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"b","name":"Bash","title":"ls","status":"pending"}}}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Tool.ID != "b" {
		t.Errorf("events: %+v", events)
	}
}

func TestResultsOfMCPTools(t *testing.T) {
	_, events, err := play(t, "", `
{"id":1,"method":"session/prompt","params":{"sessionId":"S"}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"claude","name":"mcp__amai__get_memory"}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"claude","status":"completed","rawOutput":[{"type":"text","text":"{\"a\":"},{"type":"text","text":"1}"}]}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"codex","rawInput":{"server":"amai","tool":"get_memory","arguments":{}}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"codex","status":"completed","rawOutput":{"result":{"content":[{"type":"text","text":"{}"}],"structuredContent":null},"error":null}}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"bash","name":"Bash"}}}
{"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"bash","status":"completed","rawOutput":"files"}}}`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range events {
		if e.Type == execution.EventToolUpdate {
			got = append(got, e.Tool.ID+" "+e.Tool.Name+" "+e.Tool.Output)
		}
	}
	if want := []string{`claude mcp__amai__get_memory {"a":1}`, "codex mcp__amai__get_memory {}", "bash  "}; !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

func TestBlocks(t *testing.T) {
	got := blocks("look", []execution.Image{{MIME: "image/png", Data: []byte("abc")}}, map[string]string{turnKey: "T"})
	if want := `[{"_meta":{"amai-agent/turn":"T"},"text":"look","type":"text"},{"_meta":{"ai.openclaw/optional":true},"data":"YWJj","mimeType":"image/png","type":"image"}]`; got != want {
		t.Errorf("got %s", got)
	}
}

func TestStreamStopsBeforePromptingTheWrongSession(t *testing.T) {
	for name, line := range map[string]string{
		"replacement session": `{"jsonrpc":"2.0","id":2,"method":"session/new","params":{}}`,
		"different session":   `{"jsonrpc":"2.0","id":2,"method":"session/prompt","params":{"sessionId":"other"}}`,
	} {
		if _, _, err := play(t, "S", line); !errors.Is(err, execution.ErrContextLost) {
			t.Errorf("%s: %v", name, err)
		}
		if _, _, err := play(t, "", line); err != nil {
			t.Errorf("%s on a first turn: %v", name, err)
		}
	}
}

func TestErrors(t *testing.T) {
	for line, want := range map[string]error{
		`{"id":null,"error":{"code":-32000,"message":"Authentication required","data":{"acpxCode":"RUNTIME","detailCode":"AUTH_REQUIRED"}}}`: execution.ErrAuth,
		`{"id":null,"error":{"code":-32002,"message":"gone","data":{"detailCode":"SESSION_RESUME_REQUIRED"}}}`:                               execution.ErrContextLost,
		`{"id":null,"error":{"code":-1,"message":"slow","data":{"acpxCode":"TIMEOUT"}}}`:                                                     execution.ErrTimeout,
	} {
		s, _, _ := play(t, "", line)
		if s.failure == nil || !errors.Is(s.failure.asError("x"), want) {
			t.Errorf("%s: got %v", line, s.failure)
		}
	}
	s, _, _ := play(t, "", `{"id":null,"error":{"code":-1,"message":"odd","data":"just text"}}`)
	if s.failure == nil || s.failure.asError("x").Error() != "x: odd" {
		t.Errorf("unstructured data: %v", s.failure)
	}
}
