package acpx

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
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
			Locations  []location      `json:"locations"`
			Meta       json.RawMessage `json:"_meta"`
		} `json:"update"`
	} `json:"params"`
	Result struct {
		StopReason string `json:"stopReason"`
		Outcome    string `json:"outcome"` // of steering
	} `json:"result"`
	Error *rpcError `json:"error"`
}

// maxToolInput bounds the input of a tool call that is passed on for display.
const maxToolInput = 4 << 10

// maxToolText bounds its detail and its result. Whoever joins a turn late is
// sent those of all its calls at once.
const maxToolText = 6 << 10

// stream turns ACP messages into events and a result.
type stream struct {
	resume string
	emit   func(execution.Event)
	tools  map[string]string // names of the tool calls so far, by id
	output map[string]string // of commands that are running, by id

	prompting bool   // the prompt has been sent; earlier updates are replayed history
	promptID  string // JSON-RPC id of the prompt
	steerID   string // and of what was added to it last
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
	case m.Method == "_session/steering":
		s.steerID = id
	case m.Method == "" && id == s.steerID && id != "":
		if s.steerID = ""; m.Result.Outcome == "injected" {
			s.emit(execution.Event{Type: execution.EventAdded})
		}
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
		input := s.describeMCP(&tool, u.RawInput)
		if len(input) > 0 {
			var given map[string]any
			_ = json.Unmarshal(input, &given)
			tool.Detail = forPeople(details(tool.Title, u.Locations, given))
		}
		if s.tools[tool.ID] == "ToolSearch" {
			return // Claude Code loading the definitions of its own tools, not a step of the work
		}
		if name := s.tools[tool.ID]; tool.Status == "completed" && strings.HasPrefix(name, "mcp__") {
			tool.Name, tool.Output = name, resultText(u.RawOutput)
		} else if !strings.HasPrefix(name, "mcp__") {
			s.listen(u.ToolCallID, u.Meta)
			if tool.Status == "completed" || tool.Status == "failed" {
				tool.Result = forPeople(cmp.Or(resultText(u.RawOutput), s.output[tool.ID]))
				delete(s.output, tool.ID)
			}
		}
		if u.Kind == "tool_call" {
			s.emit(execution.Event{Type: execution.EventTool, Text: tool.Title, Tool: &tool})
		} else if tool.Title != "" || tool.Status != "" || tool.Input != nil || tool.Detail != "" { // and not only its output
			s.emit(execution.Event{Type: execution.EventToolUpdate, Text: tool.Title, Tool: &tool})
		}
	case "compaction_update":
		if u.Status == "completed" && !s.compacted { // Claude reports it twice
			s.compacted = true
			s.emit(execution.Event{Type: execution.EventCompaction})
		}
	}
}

// listen collects what a command prints. Claude Code has all of it in the
// result, but Codex sends it piece by piece and only then.
func (s *stream) listen(id string, meta json.RawMessage) {
	var in struct {
		Delta struct{ Data string } `json:"terminal_output_delta"`
	}
	if json.Unmarshal(meta, &in) != nil || in.Delta.Data == "" {
		return
	}
	if s.output == nil {
		s.output = map[string]string{}
	}
	s.output[id] = middleOut(s.output[id]+in.Delta.Data, 4*maxToolText)
}

// escapes are the colours and the like that programs print for terminals.
var escapes = regexp.MustCompile("\x1b(\\[[0-9;?]*[ -/]*[@-~]|\\][^\x07\x1b]*(\x07|\x1b\\\\)?|[@-Z^_])")

// forPeople makes what went into a tool or came out of it fit to be shown.
func forPeople(text string) string {
	lines := strings.Split(escapes.ReplaceAllString(text, ""), "\n")
	for i, line := range lines {
		line = strings.TrimRight(line, "\r")
		lines[i] = line[strings.LastIndex(line, "\r")+1:] // what a progress bar showed in the end
	}
	return execution.VisibleLines(middleOut(strings.Trim(strings.Join(lines, "\n"), "\n"), maxToolText))
}

// middleOut shortens text to about n bytes and keeps its beginning and its end.
func middleOut(text string, n int) string {
	if len(text) <= n {
		return text
	}
	head, end := strings.ToValidUTF8(text[:n/2], ""), strings.ToValidUTF8(text[len(text)-n/2:], "")
	return fmt.Sprintf("%s\n[… %d bytes left out …]\n%s", head, len(text)-len(head)-len(end), end)
}

// describeMCP makes calls of MCP tools look alike, and returns what the tool is
// given. Claude Code names them mcp__server__tool, and Codex has the parts of the
// name in the input.
func (s *stream) describeMCP(tool *execution.Tool, input json.RawMessage) json.RawMessage {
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
	if strings.HasPrefix(s.tools[tool.ID], "mcp__") && len(input) > len("{}") && len(input) <= maxToolInput {
		tool.Input = input
	}
	return input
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
