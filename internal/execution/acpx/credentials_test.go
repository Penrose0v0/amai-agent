package acpx

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
)

func TestOwnLogins(t *testing.T) {
	h := home.Home{Root: t.TempDir()}
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	l := &Layer{Home: h}
	s := execution.Session{Backend: "claude", Workspace: "/w"}
	if env, err := adapterFor(s.Backend).session(l, s, nil); err != nil || env != nil {
		t.Fatalf("%v, %v", env, err)
	}
	for _, bad := range []string{"", "sk-ant-api03-" + strings.Repeat("a", 40), "sk-ant-oat01-" + strings.Repeat("a", 60), "Token: x"} {
		if err := SaveClaudeToken(h, bad); err == nil || bad != "" && strings.Contains(err.Error(), bad) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	token := "sk-ant-oat01-" + strings.Repeat("a", 95)
	if err := SaveClaudeToken(h, " "+token[:30]+"\n"+token[30:]+"\n"); err != nil { // as a terminal wraps it
		t.Fatal(err)
	}
	if env, err := adapterFor(s.Backend).session(l, s, nil); err != nil || !slices.Equal(env, []string{"CLAUDE_CODE_OAUTH_TOKEN=" + token}) {
		t.Fatalf("%v", err)
	}
	if info, err := os.Stat(filepath.Join(h.Root, ClaudeToken)); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", info, err)
	}
	if err := l.Logout(t.Context(), "claude"); err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(l.LoginState("claude"), "own") {
		t.Error("still logged in")
	}
}

func TestCodexIsManaged(t *testing.T) {
	h := home.Home{Root: t.TempDir()}
	l := &Layer{Home: h}
	env, err := codex{}.session(l, execution.Session{Backend: "codex", Workspace: "/w"}, nil)
	if err != nil || len(env) != 1 {
		t.Fatalf("%v, %v", env, err)
	}
	var cfg struct {
		Projects map[string]struct {
			Trust string `json:"trust_level"`
		}
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(env[0], "CODEX_CONFIG=")), &cfg); err != nil || cfg.Projects["/w"].Trust != "untrusted" {
		t.Errorf("%+v, %v", cfg, err)
	}
	if data, _ := os.ReadFile(filepath.Join(codexHome(h), "config.toml")); !strings.Contains(string(data), `= "file"`) {
		t.Errorf("the login would go to the keychain: %q", data)
	}
}

func TestManagedClaude(t *testing.T) {
	dir := t.TempDir()
	line := func() []byte {
		in, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "session/new", "params": map[string]any{
			"cwd": dir, "mcpServers": []any{"kept"}, "_meta": map[string]any{"other": 1,
				"claudeCode": map[string]any{"options": map[string]any{"settingSources": []string{"user"}}}}}})
		return in
	}
	type message struct {
		ID     int
		Params struct {
			MCPServers []string
			Meta       struct {
				Other        int
				SystemPrompt struct{ Append string }
				ClaudeCode   struct{ Options map[string]any }
			} `json:"_meta"`
		}
	}
	parse := func(in []byte) (m message) {
		if err := json.Unmarshal(in, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	m := parse(claude{}.opening(line()))
	o := m.Params.Meta.ClaudeCode.Options
	if sources, ok := o["settingSources"].([]any); !ok || len(sources) != 0 || o["strictMcpConfig"] != true || o["permissionMode"] != "default" {
		t.Errorf("%v", o)
	}
	if m.ID != 1 || len(m.Params.MCPServers) != 1 || m.Params.Meta.Other != 1 || m.Params.Meta.SystemPrompt.Append != "" {
		t.Errorf("%+v", m)
	}
	if err := os.WriteFile(filepath.Join(dir, "CLAUDE.md"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if m := parse(claude{}.opening(line())); !strings.Contains(m.Params.Meta.SystemPrompt.Append, "in CLAUDE.md.") {
		t.Errorf("%+v", m)
	}
	if got := string(claude{}.opening([]byte("not json\n"))); got != "not json\n" {
		t.Errorf("%q", got)
	}
}
