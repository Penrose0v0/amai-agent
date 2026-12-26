package acpx

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"amai-agent/internal/execution"
	"amai-agent/internal/home"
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
