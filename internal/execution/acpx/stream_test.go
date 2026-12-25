package acpx

import (
	"errors"
	"strings"
	"testing"

	"amai-agent/internal/execution"
)

func play(t *testing.T, resume, lines string) (*stream, []execution.Event, error) {
	t.Helper()
	var events []execution.Event
	s := &stream{resume: resume, emit: func(e execution.Event) { events = append(events, e) }, requests: map[string]string{}}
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
{"jsonrpc":"2.0","id":0,"method":"session/request_permission","params":{"sessionId":"S","toolCall":{"title":"Write x"},"options":[{"optionId":"y","kind":"allow_once"},{"optionId":"n","kind":"reject_once"}]}}
{"jsonrpc":"2.0","id":0,"result":{"outcome":{"outcome":"selected","optionId":"n"}}}
{"jsonrpc":"2.0","id":1,"method":"session/request_permission","params":{"sessionId":"S","toolCall":{"title":"Read y"},"options":[{"optionId":"y","kind":"allow_once"}]}}
{"jsonrpc":"2.0","id":1,"result":{"outcome":{"outcome":"selected","optionId":"y"}}}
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
	if got := strings.Join(kinds, " "); got != "text text tool denied compaction text" {
		t.Errorf("events %q", got)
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
