package home

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPortablePathsSurviveAMove(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", link)
	h := Home{Root: filepath.Join(link, ".amai-agent")}
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		filepath.Join(link, "code"):                     "~/code",
		filepath.Join(real, "code"):                     "~/code",
		filepath.Join(real, ".amai-agent", "workspace"): "@home/workspace",
		h.Root:               "@home",
		real:                 "~",
		"/opt/elsewhere":     "/opt/elsewhere",
		real + "-other/code": real + "-other/code",
	} {
		if got := h.Portable(in); got != want {
			t.Errorf("Portable(%q) = %q, want %q", in, got, want)
		}
	}
	t.Setenv("HOME", "/Users/next")
	next := Home{Root: "/data/agent"}
	for in, want := range map[string]string{
		"~/code": "/Users/next/code", "@home/workspace": "/data/agent/workspace", "/opt/x": "/opt/x", "~": "/Users/next", "@homework": "@homework",
	} {
		if got := next.Expand(in); got != want {
			t.Errorf("Expand(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLoadConfig(t *testing.T) {
	h := Home{Root: t.TempDir()}
	if cfg, err := h.LoadConfig(); err != nil || cfg.DefaultBackend != "claude" {
		t.Fatalf("first use: %+v %v", cfg, err)
	}
	if cfg, err := h.LoadConfig(); err != nil || !cfg.Memory.AutoExtract {
		t.Fatalf("template does not load: %+v %v", cfg, err)
	}
	for body, want := range map[string]string{
		"defualt_backend = \"pi\"":       "unknown keys",
		"permissions = \"yolo\"":         "unknown permissions",
		"turn_timeout = \"-3s\"":         "must be positive",
		"[amai]\nenabled = true":         "exactly one",
		"[memory]\nrecall_limit = \"x\"": "recall_limit",

		"trusted_projects = [\"code/app\"]":                                        "absolute",
		"[mcp.x]\ncomand = [\"x\"]":                                                "unknown keys",
		"[mcp.x]\napprove = [\"y\"]":                                               "exactly one",
		"[mcp.x]\ncommand = [\"x\"]\nurl = \"https://x\"":                          "exactly one",
		"[mcp.my__server]\ncommand = [\"x\"]":                                      "hyphens",
		"[mcp.amai]\ncommand = [\"x\"]":                                            "taken",
		"[mcp.x]\nurl = \"ftp://x\"":                                               "https://",
		"[mcp.x]\nurl = \"https://me:pw@x\"":                                       "password",
		"[mcp.x]\nurl = \"http://x.example\"\ntoken_file = \"t\"":                  "only sent over https",
		"[mcp.x]\nurl = \"https://x\"\nenv = { A = \"b\" }":                        "env belongs",
		"[mcp.x]\ncommand = [\"x\"]\ntoken_file = \"t\"":                           "token_file belongs",
		"[mcp.x]\ncommand = [\"x\"]\nenv = { A = \"b\" }\nsecrets = { A = \"c\" }": "both",
	} {
		if err := os.WriteFile(h.ConfigFile(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := h.LoadConfig(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", body, err, want)
		}
	}
	good := "[mcp.a-1]\ncommand = [\"x\"]\nenv = { A = \"b\" }\nsecrets = { B = \"c\" }\n[mcp.b]\nurl = \"http://localhost:1/mcp\"\ntoken_file = \"t\"\napprove = [\"y\"]"
	if err := os.WriteFile(h.ConfigFile(), []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := h.LoadConfig(); err != nil || len(cfg.MCP) != 2 {
		t.Errorf("%+v, %v", cfg.MCP, err)
	}
}

func TestEditConfigKeepsWhatTheUserWrote(t *testing.T) {
	h := Home{Root: t.TempDir()}
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(h.ConfigFile(), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	edit := func(changes map[string]any) string {
		t.Helper()
		if err := h.EditConfig(changes); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(h.ConfigFile())
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	write(`# mine
default_backend = "claude" # for now

[amai]
enabled = true
command = [
  "/bin/amai-hub", # the helper
  "mcp",
]

[backends.claude]
model = "opus"
`)
	got := edit(map[string]any{"default_backend": "codex", "amai.command": nil, "amai.url": "https://10.0.0.2:47800/mcp",
		"backends.claude.model": nil, "server.remote": "0.0.0.0:7718", "permissions": "approve-reads+edit"})
	want := `# mine
default_backend = "codex"

permissions = "approve-reads+edit"

[amai]
url = "https://10.0.0.2:47800/mcp"
enabled = true

[backends.claude]

[server]
remote = "0.0.0.0:7718"
`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	cfg, err := h.LoadConfig()
	if err != nil || cfg.DefaultBackend != "codex" || cfg.Amai.URL == "" || cfg.Server.Remote != "0.0.0.0:7718" {
		t.Errorf("%+v %v", cfg, err)
	}

	// The untouched template, and a file with only a comment.
	for _, text := range []string{configTemplate, "# nothing here\n", ""} {
		write(text)
		if got := edit(map[string]any{"amai.enabled": true, "amai.command": []string{"a", "b"}, "default_backend": "pi"}); !strings.HasPrefix(got, strings.SplitAfter(text, "\n")[0]) {
			t.Errorf("the beginning is gone:\n%s", got)
		}
		if cfg, err := h.LoadConfig(); err != nil || cfg.DefaultBackend != "pi" || len(cfg.Amai.Command) != 2 {
			t.Errorf("%+v %v", cfg, err)
		}
	}

	// What it cannot edit safely, or what would not load, stays as it is.
	for text, changes := range map[string]map[string]any{
		"amai = { enabled = false }\n":         {"amai.url": "https://x"},
		"permissions = \"approve-reads\"\n":    {"permissions": "everything"},
		"default_backend = \"claude\"\n":       {"no_such_key": 1},
		"[server]\nlisten = \"127.0.0.1:1\"\n": {"server.listen": "0.0.0.0:1"},
	} {
		write(text)
		err := h.EditConfig(changes)
		data, _ := os.ReadFile(h.ConfigFile())
		if err == nil || string(data) != text {
			t.Errorf("%v on %q: %v\n%s", changes, text, err, data)
		}
	}
}
