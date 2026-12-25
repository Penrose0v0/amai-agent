package acpx

import (
	"encoding/json"
	"fmt"
	"slices"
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
		ToolCall  struct {
			Title string `json:"title"`
		} `json:"toolCall"`
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
		Update struct {
			Kind      string          `json:"sessionUpdate"`
			Content   json.RawMessage `json:"content"`
			MessageID string          `json:"messageId"`
			Title     string          `json:"title"`
			Status    string          `json:"status"`
		} `json:"update"`
	} `json:"params"`
	Result struct {
		StopReason string `json:"stopReason"`
		Outcome    struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	} `json:"result"`
	Error *rpcError `json:"error"`
}

// stream turns ACP messages into events and a result.
type stream struct {
	resume string
	emit   func(execution.Event)

	prompting bool   // the prompt has been sent; earlier updates are replayed history
	promptID  string // JSON-RPC id of the prompt
	session   string
	text      strings.Builder
	lastID    string
	stop      string
	compacted bool
	failure   *rpcError
	// requests maps open permission requests to "title\x00rejecting option ids".
	requests map[string]string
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
	case m.Method == "session/request_permission":
		var reject []string
		for _, o := range m.Params.Options {
			if strings.HasPrefix(o.Kind, "reject") {
				reject = append(reject, o.OptionID)
			}
		}
		s.requests[id] = strings.Join(append([]string{m.Params.ToolCall.Title}, reject...), "\x00")
	case m.Method == "session/update" && s.prompting:
		s.update(m)
	case m.Method == "" && m.Error != nil:
		if id == "null" || id == "" || id == s.promptID {
			s.failure = m.Error
		}
	case m.Method == "" && m.Result.Outcome.Outcome != "":
		if req, ok := s.requests[id]; ok {
			delete(s.requests, id)
			parts := strings.Split(req, "\x00")
			if m.Result.Outcome.Outcome == "cancelled" || slices.Contains(parts[1:], m.Result.Outcome.OptionID) {
				s.emit(execution.Event{Type: execution.EventDenied, Text: parts[0]})
			}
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
	case "tool_call":
		s.emit(execution.Event{Type: execution.EventTool, Text: u.Title})
	case "compaction_update":
		if u.Status == "completed" && !s.compacted { // Claude reports it twice
			s.compacted = true
			s.emit(execution.Event{Type: execution.EventCompaction})
		}
	}
}
