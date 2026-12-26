package acpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"amai-agent/internal/execution"
)

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    struct {
		AcpxCode   string `json:"acpxCode"`
		DetailCode string `json:"detailCode"`
		Details    string `json:"details"`
		Message    string `json:"message"`
	} `json:"data"`
}

// UnmarshalJSON tolerates adapters that put something other than an object in data.
func (e *rpcError) UnmarshalJSON(b []byte) error {
	var raw struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	e.Code, e.Message = raw.Code, raw.Message
	_ = json.Unmarshal(raw.Data, &e.Data)
	return nil
}

// errExiting means that the prompt met the warm process of an earlier turn just
// as that one was exiting. It was not taken, and sending it again is safe.
var errExiting = errors.New("the process of the last turn is still exiting; try again in a moment")

func (e *rpcError) asError(backend string) error {
	msg := e.Message
	for _, detail := range []string{e.Data.Details, e.Data.Message} {
		if detail != "" && !strings.Contains(msg, detail) {
			msg += ": " + detail
			break
		}
	}
	switch {
	case e.Data.DetailCode == "AUTH_REQUIRED" || strings.Contains(strings.ToLower(msg), "authentication required"):
		return fmt.Errorf("%s: %w", backend, execution.ErrAuth)
	case e.Data.DetailCode == "SESSION_RESUME_REQUIRED" || e.Data.AcpxCode == "NO_SESSION",
		// The configuration changed while the backend process was still warm.
		strings.Contains(msg, "different MCP config"):
		return fmt.Errorf("%w (%s)", execution.ErrContextLost, msg)
	case e.Data.DetailCode == "QUEUE_OWNER_CLOSED", e.Data.DetailCode == "QUEUE_OWNER_SHUTTING_DOWN":
		return fmt.Errorf("%s: %w", backend, errExiting)
	case e.Data.AcpxCode == "TIMEOUT":
		return execution.ErrTimeout
	}
	return fmt.Errorf("%s: %s", backend, msg)
}

// message is one line of ACPX's JSON output: a raw ACP message in either direction.
type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			Kind      string          `json:"sessionUpdate"`
			Content   json.RawMessage `json:"content"`
			MessageID string          `json:"messageId"`
			Status    string          `json:"status"`

			ToolCallID string          `json:"toolCallId"`
			ToolName   string          `json:"name"`
			ToolKind   string          `json:"kind"`
			Title      string          `json:"title"`
			RawInput   json.RawMessage `json:"rawInput"`
			RawOutput  json.RawMessage `json:"rawOutput"`
		} `json:"update"`
	} `json:"params"`
	Result struct {
		StopReason string `json:"stopReason"`
	} `json:"result"`
	Error *rpcError `json:"error"`
}

// maxToolInput bounds the input of a tool call that is passed on for display.
const maxToolInput = 4 << 10

// stream turns ACP messages into events and a result.
type stream struct {
	resume string
	emit   func(execution.Event)
	tools  map[string]string // names of the tool calls so far, by id

	prompting bool   // the prompt has been sent; earlier updates are replayed history
	promptID  string // JSON-RPC id of the prompt
	session   string
	text      strings.Builder
	lastID    string
	stop      string
	compacted bool
	failure   *rpcError
}

func (s *stream) result() execution.Result {
	return execution.Result{Text: strings.TrimSpace(s.text.String()), StopReason: s.stop, SessionID: s.session, Compacted: s.compacted}
}

// handle processes one line. It returns execution.ErrContextLost when ACPX is
// about to prompt a different session than the one to be resumed: ACPX may
// replace a session it cannot load with an empty one and still exit 0.
func (s *stream) handle(line []byte) error {
	var m message
	if err := json.Unmarshal(line, &m); err != nil {
		return nil // not a message we understand; ACPX adds kinds over time
	}
	id := string(m.ID)
	switch {
	case m.Method == "session/new" && s.resume != "":
		return execution.ErrContextLost
	case m.Method == "session/prompt":
		if s.resume != "" && m.Params.SessionID != s.resume {
			return execution.ErrContextLost
		}
		s.prompting, s.promptID, s.session = true, id, m.Params.SessionID
	case m.Method == "session/update" && s.prompting:
		s.update(m)
	case m.Method == "" && m.Error != nil:
		if id == "null" || id == "" || id == s.promptID {
			s.failure = m.Error
		}
	case m.Method == "" && s.prompting && id == s.promptID && m.Result.StopReason != "":
		s.stop = m.Result.StopReason
	}
	return nil
}

func (s *stream) update(m message) {
	u := m.Params.Update
	switch u.Kind {
	case "agent_message_chunk":
		var c struct{ Text string }
		if json.Unmarshal(u.Content, &c) != nil || c.Text == "" {
			return
		}
		if u.MessageID != s.lastID && s.text.Len() > 0 {
			c.Text = "\n\n" + c.Text
		}
		s.lastID = u.MessageID
		s.text.WriteString(c.Text)
		s.emit(execution.Event{Type: execution.EventText, Text: c.Text})
	case "tool_call", "tool_call_update":
		tool := execution.Tool{ID: u.ToolCallID, Name: u.ToolName, Title: u.Title, Kind: u.ToolKind, Status: u.Status}
		s.describeMCP(&tool, u.RawInput)
		if s.tools[tool.ID] == "ToolSearch" {
			return // Claude Code loading the definitions of its own tools, not a step of the work
		}
		if name := s.tools[tool.ID]; tool.Status == "completed" && strings.HasPrefix(name, "mcp__") {
			tool.Name, tool.Output = name, resultText(u.RawOutput)
		}
		if u.Kind == "tool_call" {
			s.emit(execution.Event{Type: execution.EventTool, Text: tool.Title, Tool: &tool})
		} else if tool.Title != "" || tool.Status != "" || tool.Input != nil { // and not only its output
			s.emit(execution.Event{Type: execution.EventToolUpdate, Text: tool.Title, Tool: &tool})
		}
	case "compaction_update":
		if u.Status == "completed" && !s.compacted { // Claude reports it twice
			s.compacted = true
			s.emit(execution.Event{Type: execution.EventCompaction})
		}
	}
}

// describeMCP makes calls of MCP tools look alike. Claude Code names them
// mcp__server__tool, and Codex has the parts of the name in the input.
func (s *stream) describeMCP(tool *execution.Tool, input json.RawMessage) {
	var codex struct {
		Server, Tool string
		Arguments    json.RawMessage
	}
	if tool.Name == "" && json.Unmarshal(input, &codex) == nil && codex.Server != "" && codex.Tool != "" {
		tool.Name, input = "mcp__"+codex.Server+"__"+codex.Tool, codex.Arguments
	}
	if tool.Name != "" {
		s.tools[tool.ID] = tool.Name
	}
	if !strings.HasPrefix(s.tools[tool.ID], "mcp__") {
		return
	}
	if len(input) > len("{}") && len(input) <= maxToolInput {
		tool.Input = input
	}
}

// resultText is the text of an MCP tool's result. Claude Code reports the
// content alone, and Codex the whole result.
func resultText(output json.RawMessage) string {
	var codex struct {
		Result struct{ Content json.RawMessage }
	}
	if json.Unmarshal(output, &codex) == nil && codex.Result.Content != nil {
		output = codex.Result.Content
	}
	var text string
	if json.Unmarshal(output, &text) == nil {
		return text
	}
	var blocks []struct{ Text string }
	_ = json.Unmarshal(output, &blocks) // anything else has no text for us
	for _, b := range blocks {
		text += b.Text
	}
	return text
}
