package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// hub is a throwaway instance of the real Amai Hub, filled with made-up data.
// It shares nothing with an Amai that is installed and in use.
type hub struct {
	t     *testing.T
	bin   string
	dir   string
	proc  *exec.Cmd
	owner http.Client
}

const amaiBin = "/Applications/Amai.app/Contents/MacOS/"

func startHub(t *testing.T) *hub {
	t.Helper()
	if _, err := os.Stat(amaiBin + "amai-hub"); err != nil {
		t.Skip("Amai is not installed")
	}
	dir, err := os.MkdirTemp("/tmp", "amai-e2e-") // short, for its sockets
	if err != nil {
		t.Fatal(err)
	}
	h := &hub{t: t, dir: dir}
	h.owner.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", h.path("h.sock"))
	}}
	if err := os.WriteFile(h.path("host.toml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.stop(); os.RemoveAll(dir) })
	h.start()
	return h
}

func (h *hub) path(name string) string { return filepath.Join(h.dir, name) }

func (h *hub) command(args ...string) *exec.Cmd {
	cmd := exec.Command(amaiBin+"amai-hub", args...)
	cmd.Env = append(os.Environ(), "AMAI_HUB_SECRETS=file", "AMAI_HUB_BACKUP_DIR=off",
		"AMAI_HUB_DATA_DIR="+h.path("data"), "AMAI_HUB_SOCKET="+h.path("h.sock"))
	return cmd
}

func (h *hub) start() {
	h.t.Helper()
	os.Remove(h.path("data/host.json"))
	h.proc = h.command("serve", "--config", h.path("host.toml"), "--data-dir", h.path("data"), "--socket", h.path("h.sock"),
		"--listen", "off", "--memory-generation=off", "--exit-with-parent")
	if err := h.proc.Start(); err != nil {
		h.t.Fatal(err)
	}
	eventually(h.t, 20*time.Second, func() bool {
		_, err := os.Stat(h.path("data/host.json"))
		return err == nil
	})
}

func (h *hub) stop() {
	if h.proc != nil {
		h.proc.Process.Signal(os.Interrupt)
		h.proc.Wait()
		h.proc = nil
	}
}

func (h *hub) run(args ...string) {
	h.t.Helper()
	if out, err := h.command(args...).CombinedOutput(); err != nil {
		h.t.Fatalf("amai-hub %q: %v\n%s", args, err, out)
	}
}

// call uses the interface of the Amai app, as its owner.
func (h *hub) call(method string, in map[string]any) {
	h.t.Helper()
	token, err := os.ReadFile(h.path("data/local-token"))
	if err != nil {
		h.t.Fatal(err)
	}
	body, _ := json.Marshal(in)
	req, _ := http.NewRequest("POST", "http://hub/amai.v1."+method, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Amai-Protocol-Version", "1")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	resp, err := h.owner.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	if out, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK {
		h.t.Fatalf("%s: %s", method, out)
	}
}

func (h *hub) remember(category, text, level string) {
	h.t.Helper()
	h.call("MemoryService/CreateMemory", map[string]any{"category": category, "section": "Notes", "text": text,
		"sourceDays": []string{"2026-12-20"}, "privacyLevel": "PRIVACY_LEVEL_" + level})
}

// background makes the collection large enough for Amai's keyword ranking to
// mean something: with one or two entries every word is equally common.
func (h *hub) background() {
	h.t.Helper()
	for _, text := range []string{
		"The user cycles to the office when the weather is dry", "The user prefers window seats on trains",
		"The user studied architecture before switching to software", "The user's sister lives in Lyon",
		"The user drinks green tea in the morning", "The user reads science fiction before going to sleep",
		"The user plays the cello in an amateur orchestra", "The user moved to a flat near the river in 2021",
		"The user is learning Portuguese", "The user buys vegetables at the Saturday market",
		"The user keeps a paper notebook for sketches", "The user's bicycle has a blue frame",
	} {
		h.remember("general", text, "L1")
	}
}

func (h *hub) grant(scope, level string) {
	h.t.Helper()
	h.call("PrivacyService/SetGrant", map[string]any{"principal": "external:mcp:amai-agent", "scope": scope, "maxLevel": "PRIVACY_LEVEL_" + level})
}

// config connects amai-agent the way docs/amai-integration.md says, except that
// the token file and the Hub are named explicitly.
func (h *hub) config() string {
	command, _ := json.Marshal([]string{"/usr/bin/env", "AMAI_HUB_DATA_DIR=" + h.path("data"), "AMAI_HUB_SOCKET=" + h.path("h.sock"), "AMAI_HUB_LAUNCH=external",
		amaiBin + "amai-mcp", "--client", "amai-agent", "--token-file", h.path("token"), "--hub-binary", amaiBin + "amai-hub"})
	return "[amai]\nenabled = true\ncommand = " + string(command) + "\n"
}

func TestAmai(t *testing.T) {
	t.Parallel()
	h := startHub(t)
	h.remember("general", "The user has a cat called Pixel", "L1")
	h.remember("general", "The user has a secret aquarium", "L2")
	h.remember("health", "The user is allergic to walnuts", "L1")
	m := newMachine(t)
	m.appendConfig(h.config())
	search := func(query string) string {
		t.Helper()
		return m.run("run", `CALL amai/search_memory {"query":"`+query+`"}`)
	}
	refused := func(state, out string) {
		t.Helper()
		if strings.Contains(out, "Pixel") {
			t.Errorf("%s: read %s", state, out)
		}
		m.expect("echo: still works", "run", "still works")
	}

	refused("no token", search("cat"))
	h.run("mcp-token", "issue", "--client", "amai-agent", "--out", h.path("token"))
	refused("switched off", search("cat"))
	h.run("settings", "--mcp", "on")
	refused("nothing granted", search("cat"))

	h.grant("memory:general", "L1")
	if out := search("cat"); !strings.Contains(out, "Pixel") {
		t.Errorf("granted: %s", out)
	}
	for _, q := range []string{"aquarium", "allergic"} { // above the level, and outside the scope
		if out := search(q); strings.Contains(out, "secret") || strings.Contains(out, "walnuts") {
			t.Errorf("read what was not granted: %s", out)
		}
	}

	s := m.serve()
	var list []struct{ ID, Title string }
	s.call("GET", "/v1/sessions?limit=500", "", &list)
	for _, v := range list { // where an answer came from is kept with it
		var messages []struct {
			Text    string
			Sources []struct{ Category, Section, Date string }
		}
		s.call("GET", "/v1/sessions/"+v.ID+"/messages", "", &messages)
		if last := messages[len(messages)-1]; strings.Contains(last.Text, "Pixel") !=
			(len(last.Sources) == 1 && last.Sources[0].Category == "general" && last.Sources[0].Section == "Notes") {
			t.Errorf("%s: sources %+v", last.Text, last.Sources)
		}
	}
	s.stop()

	h.stop()
	refused("offline", search("cat"))
	h.start()
	if out := search("cat"); !strings.Contains(out, "Pixel") {
		t.Errorf("after a restart: %s", out)
	}
	h.call("PrivacyService/RemoveGrant", map[string]any{"principal": "external:mcp:amai-agent", "scope": "memory:general"})
	refused("revoked", search("cat"))
}
