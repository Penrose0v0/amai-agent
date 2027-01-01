package e2e

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// model stands in for the models of Claude Code and Codex, so that the real
// programs can be tested without an account. The last line of a prompt says
// what it wants:
//
//	MCP <server>/<tool> <json>   calls the tool and answers with its result
//	READ <path>                  reads a file, by the backend's own means
//	WRITE <path>                 writes one
//	RUN <command>                runs a shell command
//	SEEN <text>                  answers yes or no: is that in its context?
//	LOOK                         says how many pictures it was given
//	EFFORT                       says how much it was told to think
type model struct{ t *testing.T }

var directive = regexp.MustCompile(`(?m)^(MCP|READ|WRITE|RUN|SEEN|LOOK|EFFORT)(?: (.+))?$`)

// decide returns either an answer or the tool to call. said are the texts and
// results of the conversation in their order.
func (m model) decide(body string, said []utterance) (answer, server, tool string, args json.RawMessage) {
	var verb, rest string
	result, results := "", 0
	for _, u := range said {
		if u.result {
			result, results = u.text, results+1
		} else if all := directive.FindAllStringSubmatch(u.text, -1); all != nil {
			verb, rest, result = all[len(all)-1][1], all[len(all)-1][2], ""
		}
	}
	switch {
	case results > 10:
		return "going round in circles", "", "", nil
	case result != "":
		return "result: " + result, "", "", nil
	case verb == "SEEN":
		// Once in the question itself, and once for every time it was asked.
		if strings.Count(body, rest) > strings.Count(body, "SEEN "+rest) {
			return "yes", "", "", nil
		}
		return "no", "", "", nil
	case verb == "LOOK":
		return fmt.Sprintf("pictures: %d", strings.Count(body, `"type":"image"`)+strings.Count(body, `"type":"input_image"`)), "", "", nil
	case verb == "EFFORT":
		var in struct {
			Output    struct{ Effort string } `json:"output_config"`
			Reasoning struct{ Effort string }
		}
		_ = json.Unmarshal([]byte(body), &in)
		return "effort: " + in.Output.Effort + in.Reasoning.Effort, "", "", nil
	case verb == "RUN":
		return "", "", "$" + rest, nil
	case verb == "READ":
		return "", "", rest, nil
	case verb == "WRITE":
		return "", "", "+" + rest, nil
	case verb == "MCP":
		name, args, _ := strings.Cut(rest, " ")
		server, tool, _ := strings.Cut(name, "/")
		return "", server, tool, json.RawMessage(args)
	}
	return "ok", "", "", nil
}

type utterance struct {
	text   string
	result bool
}

// texts collects all strings under "text", or the string itself.
func texts(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case []any:
		var all []string
		for _, e := range v {
			all = append(all, texts(e))
		}
		return strings.Join(all, "\n")
	case map[string]any:
		return texts(v["text"])
	}
	return ""
}

func (m model) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	data, _ := io.ReadAll(r.Body)
	var in struct {
		Model    string
		Tools    []any
		Messages []struct {
			Role    string
			Content any
		}
		Input []map[string]any
	}
	_ = json.Unmarshal(data, &in)
	if strings.Contains(string(data), `"warm up"`) {
		m.t.Error("the model was asked in order to warm up")
	}
	send := func(kind string, v map[string]any) {
		v["type"] = kind
		out, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, out)
	}
	var said []utterance
	switch {
	case strings.HasSuffix(r.URL.Path, "/count_tokens"):
		io.WriteString(w, `{"input_tokens":1}`)
	case strings.HasSuffix(r.URL.Path, "/messages"): // Claude Code
		for _, msg := range in.Messages {
			blocks, ok := msg.Content.([]any)
			if !ok {
				blocks = []any{map[string]any{"type": "text", "text": msg.Content}}
			}
			for _, b := range blocks {
				b := b.(map[string]any)
				if b["type"] == "tool_result" {
					said = append(said, utterance{texts(b["content"]), true})
				} else if msg.Role == "user" {
					said = append(said, utterance{texts(b), false})
				}
			}
		}
		answer, server, tool, args := "ok", "", "", json.RawMessage(nil)
		if len(in.Tools) > 3 { // otherwise it is a side job, such as a title
			answer, server, tool, args = m.decide(string(data), said)
		}
		block, delta, stop := map[string]any{"type": "text", "text": ""}, map[string]any{"type": "text_delta", "text": answer}, "end_turn"
		if tool != "" {
			name := "mcp__" + server + "__" + tool
			if server == "" {
				name, args = "Read", mustJSON(m.t, map[string]string{"file_path": tool})
				if path, ok := strings.CutPrefix(tool, "+"); ok {
					name, args = "Write", mustJSON(m.t, map[string]string{"file_path": path, "content": "x"})
				}
				if command, ok := strings.CutPrefix(tool, "$"); ok {
					name, args = "Bash", mustJSON(m.t, map[string]string{"command": command, "description": "Does it"})
				}
			}
			block = map[string]any{"type": "tool_use", "id": fmt.Sprintf("toolu_%d", len(said)), "name": name, "input": map[string]any{}}
			delta, stop = map[string]any{"type": "input_json_delta", "partial_json": string(args)}, "tool_use"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send("message_start", map[string]any{"message": map[string]any{"id": "msg_" + rand.Text(), // Claude Code takes messages with the same id for one
			"type": "message", "role": "assistant", "model": in.Model,
			"content": []any{}, "usage": map[string]int{"input_tokens": 1, "output_tokens": 1}}})
		send("content_block_start", map[string]any{"index": 0, "content_block": block})
		send("content_block_delta", map[string]any{"index": 0, "delta": delta})
		send("content_block_stop", map[string]any{"index": 0})
		send("message_delta", map[string]any{"delta": map[string]string{"stop_reason": stop}, "usage": map[string]int{"output_tokens": 1}})
		send("message_stop", map[string]any{})
	case strings.HasSuffix(r.URL.Path, "/responses"): // Codex
		for _, item := range in.Input {
			if item["type"] == "function_call_output" {
				said = append(said, utterance{texts(item["output"]), true})
			} else if item["role"] == "user" {
				said = append(said, utterance{texts(item["content"]), false})
			}
		}
		answer, server, tool, args := "ok", "", "", json.RawMessage(nil)
		if len(in.Tools) > 3 || strings.Contains(string(data), `"type":"additional_tools"`) {
			answer, server, tool, args = m.decide(string(data), said)
		}
		item := map[string]any{"type": "message", "id": "m", "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": answer}}}
		if tool != "" {
			id := fmt.Sprintf("call_%d", len(said))
			item = map[string]any{"type": "function_call", "id": "f" + id, "call_id": id, "name": tool, "namespace": "mcp__" + strings.ReplaceAll(server, "-", "_"), "arguments": string(args)}
			if server == "" {
				delete(item, "namespace")
				item["name"], item["arguments"] = "exec_command", string(mustJSON(m.t, map[string]string{"cmd": "cat " + tool}))
				if path, ok := strings.CutPrefix(tool, "+"); ok {
					item["arguments"] = string(mustJSON(m.t, map[string]string{"cmd": "echo x > " + path}))
				}
				if command, ok := strings.CutPrefix(tool, "$"); ok {
					item["arguments"] = string(mustJSON(m.t, map[string]string{"cmd": command}))
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send("response.created", map[string]any{"response": map[string]string{"id": "r"}})
		send("response.output_item.done", map[string]any{"output_index": 0, "item": item})
		send("response.completed", map[string]any{"response": map[string]any{"id": "r", "usage": map[string]int{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}})
	default:
		http.NotFound(w, r)
	}
}

// TestBackends drives the real Claude Code and Codex with that model. It runs
// when AMAI_E2E_BACKENDS names a runtime directory with both adapters, such as
// ~/.amai-agent/runtime, and only reads from it.
func TestBackends(t *testing.T) {
	runtime := os.Getenv("AMAI_E2E_BACKENDS")
	if runtime == "" {
		t.Skip("AMAI_E2E_BACKENDS is not set")
	}
	t.Setenv("AMAI_E2E_RUNTIME", runtime)
	m := newMachine(t)
	fake := httptest.NewServer(model{t})
	t.Cleanup(fake.Close)
	prepareBackends(t, m, fake.URL)
	s := m.serve("--listen", "127.0.0.1:0")
	defer s.stop() // after the group, which waits for its tests

	t.Run("with", func(t *testing.T) { testBackends(t, m, s) })
}

// prepareBackends points both at the model at url.
func prepareBackends(t *testing.T, m *machine, url string) {
	t.Helper()
	codex := filepath.Join(m.home, "backends", "codex")
	if err := os.MkdirAll(codex, 0o700); err != nil {
		t.Fatal(err)
	}
	for path, text := range map[string]string{
		filepath.Join(m.home, "config.toml"): fmt.Sprintf(`warm_ttl = "2s"
[memory]
auto_extract = false
[backends.claude.env]
ANTHROPIC_BASE_URL = %q
ANTHROPIC_API_KEY = "none"
CLAUDE_CONFIG_DIR = %q
[backends.codex.env]
MODEL_PROVIDER = "fake"
[mcp.probe]
command = [%q, "mcp"]
approve = ["look", "environment"]
[amai]
enabled = true
command = [%q, "amai"]
`, url, filepath.Join(m.user, "claude"), bin("mock-acp"), bin("mock-acp")),
		filepath.Join(codex, "config.toml"): fmt.Sprintf(`cli_auth_credentials_store = "file"
model = "gpt-5.4"
model_provider = "fake"
[model_providers.fake]
name = "fake"
base_url = "%s/v1"
wire_api = "responses"
requires_openai_auth = false
`, url),
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func testBackends(t *testing.T, m *machine, s *service) {
	const refused = "This call was not allowed."
	for _, backend := range []string{"claude", "codex"} {
		t.Run(backend, func(t *testing.T) {
			t.Parallel()
			m := *m
			m.t = t
			s := *s
			s.t = t
			exited := s.warm(`{"workspace":%q,"backend":%q}`, m.ws, backend) // long before it is used
			run := func(want string, args ...string) {
				t.Helper()
				if out := m.run(append([]string{"run", "-b", backend}, args...)...); !strings.Contains(out, want) {
					t.Errorf("%q: %s, want %s", args, out, want)
				}
			}
			run(`look {"q":"1"}`, `MCP probe/look {"q":"1"}`)
			run(refused, `MCP probe/change {"q":"1"}`)
			run(refused, "--permissions", "deny-all", `MCP probe/look {"q":"1"}`)
			run(`change {"q":"1"}`, "-y", `MCP probe/change {"q":"1"}`)
			// Claude Code reviews a command for another device like its own; the
			// model here cannot do that. Codex does not, so the user is asked.
			const onStudio = `MCP amai/run_command {"command":"make","device":"Studio"}`
			run(refused, "--permissions", "approve-reads", onStudio)
			run("ran on Studio: make", "-y", onStudio)
			unjudged := map[string]string{"claude": "auto mode cannot determine the safety of mcp__amai__run_command", "codex": refused}[backend]
			if out, _ := m.command(t.Context(), "run", "-b", backend, "--permissions", "auto", onStudio).CombinedOutput(); !strings.Contains(string(out), unjudged) ||
				strings.Contains(string(out), "ran on Studio") {
				t.Errorf("auto: %s", out)
			}
			run("Remembered as", fmt.Sprintf(`MCP amai-agent/memory_write {"text":"The %s fact","kind":"fact"}`, backend))

			var offer struct {
				Default string
				Models  []struct{ ID string }
				Error   struct{ Message string }
			}
			if code := s.call("GET", "/v1/backends/"+backend+"/models", "", &offer); code != 200 || offer.Default == "" || len(offer.Models) < 2 {
				t.Errorf("models: %d %+v", code, offer)
			}
			var session struct{ ID string }
			s.call("POST", "/v1/sessions", fmt.Sprintf(`{"workspace":%q,"backend":%q}`, m.ws, backend), &session)
			testSending(t, m, s, backend)
			// The backend judges by itself only when told to, also while it is still
			// running from a turn in which it was.
			for i, c := range []struct {
				permissions string
				written     bool
			}{{"approve-reads", false}, {"auto", true}, {"approve-reads", false}} {
				path := filepath.Join(m.ws, fmt.Sprintf("%s-%d.txt", backend, i))
				m.run("run", "-r", session.ID, "--permissions", c.permissions, "WRITE "+path)
				if _, err := os.Stat(path); (err == nil) != c.written {
					t.Errorf("%s, step %d: %v", c.permissions, i, err)
				}
			}
			c := s.stream()
			// What was started ahead is used, also if it has exited in the meantime: an
			// unused session is not on the backend's disk.
			for _, id := range []string{s.warm(`{"workspace":%q,"backend":%q}`, m.ws, backend), exited} {
				c.say(`{"session":%q,"prompt":"hello"}`, id)
				if done, seen := c.untilIn(id, "done"); !strings.HasSuffix(done.Message.Text, "ok") || strings.Contains(seen, "notice") {
					t.Errorf("warmed up before: %s", seen)
				}
			}
			for _, answer := range []string{"deny", "session"} {
				c.say(`{"session":%q,"prompt":"MCP probe/change {\"to\":\"bo\"}"}`, session.ID)
				question, _ := c.untilIn(session.ID, "approval")
				if a := question.Approval; a.Title != "mcp__probe__change" || a.Detail != "to: bo" || a.Kind != "other" {
					t.Errorf("question: %+v", a)
				}
				c.say(`{"approval":%q,"answer":%q}`, question.Approval.ID, answer)
				done, seen := c.untilIn(session.ID, "done")
				if want := map[string]string{"deny": refused, "session": `change {"to":"bo"}`}[answer]; !strings.Contains(done.Message.Text, want) {
					t.Errorf("%s: %s", answer, seen)
				}
			}
			c.say(`{"session":%q,"prompt":"MCP probe/change {\"to\":\"al\"}"}`, session.ID)
			if done, seen := c.untilIn(session.ID, "done"); strings.Contains(seen, "approval") || !strings.Contains(done.Message.Text, `change {"to":"al"}`) {
				t.Errorf("allowed for the session: %s", seen)
			}
		})
	}
	t.Run("skills", func(t *testing.T) {
		t.Parallel()
		m := *m
		m.t = t
		m.skills("claude", "codex")
		for _, backend := range []string{"claude", "codex"} {
			t.Run(backend, func(t *testing.T) {
				t.Parallel()
				m := m
				m.t = t
				for _, c := range [][2]string{
					{"SEEN about the project's skill", "yes"},
					{"SEEN about the agent's skill", "yes"},
					{"SEEN about a stray skill", "no"},
					{"SEEN stray/SKILL.md", "no"}, // Codex leaves out descriptions if the model is small
					{"READ " + filepath.Join(m.user, "repo/.agents/skills/ship/SKILL.md"), "body of ship"},
					{"READ " + filepath.Join(m.home, "skills/own/SKILL.md"), "body of own"},
				} {
					out := m.run("run", "-b", backend, c[0])
					if ok := strings.HasSuffix(out, c[1]); !ok && !(strings.HasPrefix(c[0], "READ") && strings.Contains(out, c[1])) {
						t.Errorf("%q: %s, want %s", c[0], out, c[1])
					}
				}
			})
		}
	})
	t.Run("switching", func(t *testing.T) {
		t.Parallel()
		m := *m
		m.t = t
		dir := filepath.Join(m.user, "switching")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		m.ws = dir
		for _, c := range [][]string{
			{"ok", "-b", "claude", "the first word is zebra"},
			{"yes", "-c", "-b", "codex", "the second word is heron\nSEEN word is zebra"},
			{"yes", "-c", "-b", "claude", "SEEN word is heron"},
			{"no", "-b", "codex", "SEEN word is heron"},
		} { // Codex adds a warning that it does not know the model
			if out := m.run(append([]string{"run"}, c[1:]...)...); !strings.HasSuffix(out, c[0]) {
				t.Errorf("%q: %s", c, out)
			}
		}
	})
}

// testSending is about how much the model thinks, what it is shown, and what the
// user says while a command runs.
func testSending(t *testing.T, m machine, s service, backend string) {
	t.Helper()
	c := s.stream()
	create := func(more string) string {
		var session struct{ ID string }
		s.call("POST", "/v1/sessions", fmt.Sprintf(`{"workspace":%q,"backend":%q,%s}`, m.ws, backend, more), &session)
		return session.ID
	}
	model := map[string]string{"claude": "opus", "codex": "gpt-6.2-sol"}[backend]
	id := create(fmt.Sprintf(`"model":%q`, model))
	say := func(format string, args ...any) string {
		t.Helper()
		c.say(format, args...)
		done, _ := c.untilIn(id, "done")
		return done.Message.Text
	}
	for _, effort := range []string{"high", "low"} { // the second one while it is warm
		s.call("PATCH", "/v1/sessions/"+id, fmt.Sprintf(`{"effort":%q}`, effort), nil)
		if got := say(`{"session":%q,"prompt":"EFFORT"}`, id); !strings.HasSuffix(got, "effort: "+effort) {
			t.Errorf("effort %s: %s", effort, got)
		}
	}
	file := s.upload(id, "pixel.png", pixel)
	if got := say(`{"session":%q,"prompt":"LOOK","files":[%q]}`, id, file); !strings.HasSuffix(got, "pictures: 1") {
		t.Errorf("picture: %s", got)
	}

	id = create(`"permissions":"approve-all"`) // on the model that runs commands in the way that ours knows
	file = s.upload(id, "pixel.png", pixel)
	began := time.Now()
	c.say(`{"session":%q,"prompt":"RUN echo begun; sleep 60"}`, id)
	c.untilIn(id, "tool")
	c.say(`{"session":%q,"prompt":"LOOK","files":[%q],"add":true}`, id, file)
	done, seen := c.untilIn(id, "done")
	if took := time.Since(began); !strings.Contains(seen, "added:LOOK") || !strings.HasSuffix(done.Message.Text, "pictures: 1") || took > 40*time.Second {
		t.Errorf("added after %s: %s", took, seen)
	}
	c.say(`{"session":%q,"prompt":"RUN echo one; echo two"}`, id)
	var detail, result string
	for e := c.next(); e.Type != "done"; e = c.next() {
		if e.Session == id {
			detail, result = cmp.Or(e.Tool.Detail, detail), cmp.Or(e.Tool.Result, result)
		}
	}
	if result != "one\ntwo" || detail == "" {
		t.Errorf("command: %q, %q", detail, result)
	}
}
