package e2e

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A server from the configuration behaves the same on every backend, whether
// the backend asks before it calls a tool (one) or not (two).
func TestConfiguredTools(t *testing.T) {
	t.Parallel()
	const secret = "hunter2-hunter2"
	m := newMachine(t)
	m.appendConfig(fmt.Sprintf("[mcp.probe]\ncommand = [%q, \"mcp\"]\nenv = { REGION = \"eu\" }\nsecrets = { KEY = \"probe-key\" }\napprove = [\"look\", \"environment\"]\n", bin("mock-acp")))
	if out, err := m.command(t.Context(), "doctor").CombinedOutput(); err == nil || !strings.Contains(string(out), "probe-key") {
		t.Errorf("a missing secret: %s", out)
	}
	if err := os.WriteFile(filepath.Join(m.home, "credentials", "probe-key"), []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := m.run("mcp", "list"); !strings.Contains(out, "look (approved)") || !strings.Contains(out, "change (asks)") {
		t.Errorf("list: %s", out)
	}

	const refused = "This call was not allowed."
	for _, backend := range []string{"one", "two"} {
		for _, c := range []struct{ permissions, tool, want string }{
			{"approve-reads", "look", `look {"q":1}`},
			{"approve-reads", "change", refused}, // it says that it changes things, but nobody relies on that
			{"approve-all", "change", `change {"q":1}`},
			{"deny-all", "look", refused},
		} {
			if out := m.run("run", "-b", backend, "--permissions", c.permissions, "CALL probe/"+c.tool+` {"q":1}`); !strings.HasPrefix(out, c.want) {
				t.Errorf("%s, %s, %s: %s", backend, c.permissions, c.tool, out)
			}
		}
		// A job that may run commands may not use any tool for that reason.
		m.run("job", "add", backend, `CALL probe/change {"q":1}`, "-s", "@daily", "-b", backend, "--allow", "execute,fetch,edit")
		if out := m.run("job", "run", backend); !strings.Contains(out, "[refused: mcp__probe__change]") {
			t.Errorf("job on %s: %s", backend, out)
		}
	}
	env := strings.Fields(m.run("run", "-b", "two", "CALL probe/environment {}"))
	for name, want := range map[string]bool{"KEY": true, "REGION": true, "HOME": true, "AMAI_AGENT_GATE": false, "MOCK_ACP_DIR": false} {
		if got := bytes.Contains([]byte(" "+strings.Join(env, " ")+" "), []byte(" "+name+" ")); got != want {
			t.Errorf("%s in the server's environment: %v (%v)", name, got, env)
		}
	}

	// The user is asked about what the server will be called with.
	s := m.serve("--listen", "127.0.0.1:0")
	id := s.newSession(m.ws)
	c := s.stream()
	for _, backend := range []string{"one", "two"} {
		s.call("POST", "/v1/sessions/"+id+"/backend", fmt.Sprintf(`{"backend":%q}`, backend), nil)
		ask := func(answer string) string {
			t.Helper()
			c.say(`{"session":%q,"prompt":"CALL probe/change {\"to\":\"bo\"}"}`, id)
			question, _ := c.until("approval")
			if a := question.Approval; a.Title != "mcp__probe__change" || a.Detail != "to: bo" || a.Kind != "other" || a.Grant != "using mcp__probe__change" {
				t.Errorf("%s: question %+v", backend, a)
			}
			c.say(`{"approval":%q,"answer":%q}`, question.Approval.ID, answer)
			_, seen := c.until("done")
			return seen
		}
		if backend == "one" {
			if seen := ask("deny"); !strings.Contains(seen, "approval:deny") || !strings.Contains(seen, "done:"+refused) {
				t.Errorf("deny: %s", seen)
			}
			if seen := ask("once"); !strings.HasSuffix(seen, `done:change {"to":"bo"}`) {
				t.Errorf("once: %s", seen)
			}
			if seen := ask("session"); !strings.HasSuffix(seen, `done:change {"to":"bo"}`) {
				t.Errorf("session: %s", seen)
			}
		}
		// What was allowed for the session holds on the other backend, too.
		c.say(`{"session":%q,"prompt":"CALL probe/change {\"to\":\"al\"}"}`, id)
		if _, seen := c.until("done"); strings.Contains(seen, "approval") || !strings.HasSuffix(seen, `done:change {"to":"al"}`) {
			t.Errorf("%s: allowed for the session: %s", backend, seen)
		}
	}
	s.stop()

	log, err := os.ReadFile(s.log)
	if err != nil || bytes.Contains(log, []byte(secret)) {
		t.Errorf("the secret is in the log, %v", err)
	}
	if err := filepath.WalkDir(m.home, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || filepath.Base(path) == "probe-key" {
			return nil
		}
		if data, _ := os.ReadFile(path); bytes.Contains(data, []byte(secret)) {
			t.Errorf("the secret is in %s", path)
		}
		return nil
	}); err != nil {
		t.Error(err)
	}
}

// On a device with the highest level, the agent's own permissions decide, and
// the question is asked where it asks about its own actions. Elsewhere Amai asks.
func TestDevicesLikeOwnComputer(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.appendConfig(fmt.Sprintf("[amai]\nenabled = true\ncommand = [%q, \"amai\"]\n", bin("mock-acp")))
	const refused = "This call was not allowed."
	on := func(device string) string {
		return fmt.Sprintf(`CALL amai/run_command {"command":"make","device":%q}`, device)
	}
	for _, backend := range []string{"one", "two"} {
		for _, c := range []struct{ permissions, device, want string }{
			{"approve-reads", "Desk", "approved in Amai, ran on Desk: make"},
			{"approve-reads", "Studio", refused},
			{"auto", "Studio", refused}, // this backend cannot judge by itself
			{"approve-all", "Studio", "ran on Studio: make"},
			{"deny-all", "Studio", refused},
			{"deny-all", "Desk", refused},
		} {
			if out := m.run("run", "-b", backend, "--permissions", c.permissions, on(c.device)); !strings.HasPrefix(out, c.want) {
				t.Errorf("%s, %s, %s: %s", backend, c.permissions, c.device, out)
			}
		}
	}
	// A job has what it was given for this computer.
	m.run("job", "add", "may", on("Studio"), "-s", "@daily", "-b", "two", "--allow", "execute")
	m.run("job", "add", "may-not", on("Studio"), "-s", "@daily", "-b", "two", "--allow", "edit,fetch")
	if out := m.run("job", "run", "may"); !strings.Contains(out, "ran on Studio: make") {
		t.Errorf("job that may run commands: %s", out)
	}
	if out := m.run("job", "run", "may-not"); !strings.Contains(out, "[refused: make]") {
		t.Errorf("job that may not: %s", out)
	}

	s := m.serve("--listen", "127.0.0.1:0")
	id := s.newSession(m.ws)
	c := s.stream()
	s.call("POST", "/v1/sessions/"+id+"/backend", `{"backend":"two"}`, nil)
	for _, answer := range []string{"deny", "session"} {
		c.say(`{"session":%q,"prompt":%q}`, id, on("Studio"))
		question, _ := c.until("approval")
		if a := question.Approval; a.Title != "make" || a.Detail != "device: Studio" || a.Kind != "execute" || a.Machine != "Studio" || a.Grant != `running exactly on "Studio": make` {
			t.Errorf("question %+v", a)
		}
		c.say(`{"approval":%q,"answer":%q}`, question.Approval.ID, answer)
		if _, seen := c.until("done"); !strings.HasSuffix(seen, map[string]string{"deny": "done:" + refused + " Do not try to reach the same result in another way; tell the user.", "session": "done:ran on Studio: make"}[answer]) {
			t.Errorf("%s: %s", answer, seen)
		}
	}
	c.say(`{"session":%q,"prompt":%q}`, id, on("Studio"))
	if _, seen := c.until("done"); strings.Contains(seen, "approval") || !strings.HasSuffix(seen, "done:ran on Studio: make") {
		t.Errorf("allowed for the session: %s", seen)
	}
}
