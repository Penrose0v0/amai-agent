package acpx

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/capability/mcp"
)

// ClaudeToken is the login of this data root, as a path below it, separate from
// the user's own Claude Code. It comes from `claude setup-token`, is valid for a
// year and is not refreshed, so that copies of it do not disturb each other.
const ClaudeToken = "credentials/claude-oauth-token"

var claudeTokenPattern = regexp.MustCompile(`^sk-ant-oat[0-9]{2}-[A-Za-z0-9_-]{80,}$`) // about 95; a shorter one was cut off

type claude struct{ plain }

func (claude) launch(l *Layer, a *agent) error {
	err := l.script(a, "claude", "@agentclientprotocol", "claude-agent-acp", "dist", "index.js")
	a.Env["CLAUDE_CODE_DISABLE_AUTO_MEMORY"] = "1"
	if a.Env["CLAUDE_CODE_EXECUTABLE"] = l.program("claude"); a.Env["CLAUDE_CODE_EXECUTABLE"] == "" {
		return notInstalled("claude")
	}
	return err
}

func (claude) session(l *Layer, _ execution.Session, _ []mcp.Server) ([]string, error) {
	token, err := claudeToken(l.Home)
	if err != nil || token == "" {
		return nil, err
	}
	return []string{"CLAUDE_CODE_OAUTH_TOKEN=" + token}, nil
}

func (claude) program(l *Layer) []string {
	bundled, _ := filepath.Glob(modulePath(l.Home, "claude", "@anthropic-ai", "claude-agent-sdk-*", "claude"))
	return append([]string{loadLocated(l.Home).Claude}, bundled...)
}

func (claude) login() login {
	return login{known: true, args: []string{"setup-token"}, file: ClaudeToken, token: true, shared: "Claude Code"}
}

func (claude) smallModel() string { return "haiku" }

// modes: in the second one a classifier looks at what is not plainly harmless.
// For a model without it, the adapter takes the mode that accepts edits instead.
func (claude) modes() (asks, auto string) { return "default", "auto" }

func (claude) effort() string { return "effort" }

func (claude) judgesTools() bool { return true }

// opening makes Claude Code run without any settings file and without MCP
// servers other than the given ones. Allow rules and hooks in the project's or
// the user's settings would act before a permission request reaches the gate,
// and nobody is asked here whether the project is trusted.
func (claude) opening(line []byte) []byte {
	var m, params, meta map[string]any
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	if dec.Decode(&m) != nil {
		return line
	}
	if params, _ = m["params"].(map[string]any); params == nil {
		return line
	}
	if meta, _ = params["_meta"].(map[string]any); meta == nil {
		meta = map[string]any{}
	}
	meta["claudeCode"] = map[string]any{"options": map[string]any{
		"settingSources":  []string{},
		"strictMcpConfig": true,
		"permissionMode":  "default", // until a prompt says otherwise, see relay.prompt
	}}
	if cwd, _ := params["cwd"].(string); cwd != "" {
		for _, name := range []string{"CLAUDE.md", ".claude/CLAUDE.md", "AGENTS.md"} {
			if isFile(filepath.Join(cwd, name)) { // Claude Code only loads it together with the settings
				meta["systemPrompt"] = map[string]string{"append": "This project has instructions in " + name + ". Read that file before you work on the project, and follow it."}
				break
			}
		}
	}
	params["_meta"] = meta
	out, err := json.Marshal(m)
	if err != nil {
		return line
	}
	return append(out, '\n')
}

// SaveClaudeToken keeps a token from `claude setup-token` for this data root.
func SaveClaudeToken(h home.Home, token string) error {
	token = strings.Join(strings.Fields(token), "") // a terminal may have wrapped it
	if !claudeTokenPattern.MatchString(token) {
		return errors.New("that is not a complete token from `claude setup-token`; it starts with sk-ant-oat and must be pasted as one line")
	}
	return home.WriteFile(filepath.Join(h.Root, ClaudeToken), []byte(token+"\n"), 0o600)
}

func claudeToken(h home.Home) (string, error) {
	data, err := os.ReadFile(filepath.Join(h.Root, ClaudeToken))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(data)), err
}
