package acpx

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/capability/mcp"
)

func TestClaudeProgram(t *testing.T) {
	h := home.Home{Root: t.TempDir()}
	l := &Layer{Home: h}
	touch := func(path string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	node, claude := touch(filepath.Join(h.Root, "node")), touch(filepath.Join(h.Root, "claude"))
	touch(l.acpxScript())
	touch(modulePath(h, "claude", "@agentclientprotocol", "claude-agent-acp", "dist", "index.js"))
	if err := writeJSON(locatedFile(h), located{Node: node, Claude: claude}); err != nil {
		t.Fatal(err)
	}
	if err := l.Available("claude"); err != nil || l.program("claude") != claude {
		t.Fatalf("%q, %v", l.program("claude"), err)
	}
	// An upgrade can remove the program that setup found.
	if err := os.Remove(claude); err != nil {
		t.Fatal(err)
	}
	if err := l.Available("claude"); !errors.Is(err, execution.ErrNotInstalled) {
		t.Fatalf("got %v", err)
	}
	bundled := touch(modulePath(h, "claude", "@anthropic-ai", "claude-agent-sdk-darwin-arm64", "claude"))
	cmd, err := l.Login(t.Context(), "claude", false)
	if err != nil || cmd.Path != bundled {
		t.Fatalf("%v, %v", cmd, err)
	}
}

// Setup also runs where PATH is short. It must not take that for an uninstalled
// Claude Code and bring back the older one that comes with the adapter.
func TestSetupFindsClaudeWithoutPath(t *testing.T) {
	root := t.TempDir()
	program := func(parts ...string) string {
		t.Helper()
		path := filepath.Join(append([]string{root}, parts...)...)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, nil, 0o700)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Setenv("HOME", filepath.Join(root, "user"))
	t.Setenv("PATH", filepath.Join(root, "bin"))
	expect := func(before, want string) {
		t.Helper()
		if got := findClaude(before); got != want {
			t.Errorf("found %q, want %q", got, want)
		}
	}
	gone := filepath.Join(root, "gone", "claude")
	expect("", "")
	expect(gone, "")
	expect(filepath.Dir(program("dir", "file")), "")
	official := program("user", ".local", "bin", "claude")
	expect("", official)
	expect(gone, official)
	other := program("nvm", "claude")
	expect(other, other)
	expect(other, other) // and again the next time
	onPath := program("bin", "claude")
	expect(other, onPath)
}

// A prompt that meets the last turn's process just as it exits is sent again.
// Anything else that goes wrong is not: the backend may have acted already.
func TestPromptOutlastsAnExitingProcess(t *testing.T) {
	h := home.Home{Root: t.TempDir()}
	cfg := home.Defaults()
	cfg.Backends = map[string]home.BackendConfig{"one": {Argv: []string{"unused"}}}
	l := &Layer{Home: h, Config: cfg, Self: "unused", Servers: func(execution.Session) []mcp.Server { return nil }}
	acpx := `echo >>"$HOME/calls"
case "$*" in
*"sessions ensure"*) echo '{"action":"session_ensured","created":false}' ;;
*) read -r text
   case "$text:$(wc -l <"$HOME/calls" | tr -d ' ')" in
   *patient*:4) echo '{"id":1,"method":"session/prompt","params":{"sessionId":"S"}}'; echo '{"id":1,"result":{"stopReason":"end_turn"}}' ;;
   *patient*:*) echo '{"id":null,"error":{"code":-32603,"message":"Queue owner is shutting down","data":{"detailCode":"QUEUE_OWNER_CLOSED"}}}'; exit 1 ;;
   *) echo '{"id":null,"error":{"code":-32603,"message":"outcome unknown","data":{"detailCode":"QUEUE_SUBMISSION_OUTCOME_UNKNOWN"}}}'; exit 1 ;;
   esac ;;
esac
`
	if err := os.MkdirAll(filepath.Dir(l.acpxScript()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.acpxScript(), []byte(acpx), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(locatedFile(h), located{Node: "/bin/sh"}); err != nil {
		t.Fatal(err)
	}
	s := execution.Session{Backend: "one", Name: "n", Workspace: t.TempDir(), Permissions: "deny-all"}
	calls := func() int {
		data, err := os.ReadFile(filepath.Join(l.acpxHome("one", true), "calls"))
		if err != nil {
			t.Fatal(err)
		}
		return len(data)
	}
	result, err := l.Prompt(t.Context(), s, execution.Turn{Text: "patient", Emit: func(execution.Event) {}})
	if err != nil || result.StopReason != "end_turn" || calls() != 4 {
		t.Fatalf("%+v, %v after %d calls", result, err, calls())
	}
	if _, err := l.Prompt(t.Context(), s, execution.Turn{Text: "unlucky", Emit: func(execution.Event) {}}); err == nil || calls() != 6 {
		t.Fatalf("%v after %d calls", err, calls())
	}
}
