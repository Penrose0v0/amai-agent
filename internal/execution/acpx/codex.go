package acpx

import (
	"encoding/json"
	"os"
	"path/filepath"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/capability/mcp"
)

// CodexLogin is the login of this data root, as a path below it, separate from
// the user's own Codex. Codex rewrites it whenever it refreshes the login, which
// makes every other copy useless. Only one machine may hold it.
const CodexLogin = "backends/codex/auth.json"

type codex struct{ plain }

func (codex) launch(l *Layer, a *agent) error {
	a.Env["CODEX_HOME"] = codexHome(l.Home)
	a.Env["INITIAL_AGENT_MODE"], _ = codex{}.modes() // otherwise it changes the workspace without asking
	a.Env["NO_BROWSER"] = "1"                        // never open a login page from a background run
	if path := l.Config.Backends["codex"].Executable; path != "" {
		a.Env["CODEX_PATH"] = path
	}
	return l.script(a, "codex", "@agentclientprotocol", "codex-acp", "dist", "index.js")
}

func (codex) session(l *Layer, s execution.Session, servers []mcp.Server) ([]string, error) {
	if err := writeCodexConfig(l.Home); err != nil {
		return nil, err
	}
	return []string{"CODEX_CONFIG=" + codexConfig(s.Workspace, servers)}, nil
}

func (codex) program(l *Layer) []string {
	return []string{modulePath(l.Home, "codex", ".bin", "codex")}
}

// modes: in the second one it works in a sandbox that covers the workspace and
// has no network, and a reviewer decides about what needs more than that.
func (codex) modes() (asks, auto string) { return "read-only", "agent" }

func (codex) effort() string { return "reasoning_effort" }

func (codex) login() login {
	return login{known: true, args: []string{"login"}, device: "--device-auth", logout: []string{"logout"}, file: CodexLogin,
		env: func(l *Layer) ([]string, error) {
			return []string{"CODEX_HOME=" + codexHome(l.Home)}, writeCodexConfig(l.Home)
		}}
}

func codexHome(h home.Home) string { return filepath.Join(h.BackendsDir(), "codex") }

// writeCodexConfig makes Codex keep its login in a file, not in the Keychain,
// where it could not be moved to another machine.
func writeCodexConfig(h home.Home) error {
	path := filepath.Join(codexHome(h), "config.toml")
	if isFile(path) {
		return nil // Codex keeps settings of its own there
	}
	if err := os.MkdirAll(codexHome(h), 0o700); err != nil {
		return err
	}
	return home.WriteFile(path, []byte("cli_auth_credentials_store = \"file\"\n"), 0o600)
}

// codexConfig turns Codex's own memory and skills off, which has it look in
// ~/.agents, among others, and the apps and plugins of the ChatGPT account, such
// as its mail, which come with the login. It lets it call our tools without
// asking: it would not say which tool it is about, and the tools ask themselves.
// The adapter would trust a workspace it does not know, and so the project's own
// Codex settings.
func codexConfig(workspace string, servers []mcp.Server) string {
	settings := map[string]any{}
	for _, s := range servers {
		settings[s.Name] = map[string]any{"default_tools_approval_mode": "approve",
			"startup_timeout_sec": startTimeout.Seconds(), "tool_timeout_sec": toolTimeout.Seconds()}
	}
	cfg := map[string]any{
		"features": map[string]bool{"memories": false, "apps": false, "plugins": false},
		"skills":   map[string]any{"include_instructions": false, "bundled": map[string]bool{"enabled": false}},
		"memories": map[string]bool{"generate_memories": false, "use_memories": false},
		"projects": map[string]any{workspace: map[string]string{"trust_level": "untrusted"}},
	}
	if len(settings) > 0 {
		cfg["mcp_servers"] = settings
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		panic(err) // only strings, numbers and bools
	}
	return string(data)
}
