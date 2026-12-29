package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// skills moves to a subdirectory of a trusted project with a skill. There is
// another one of the agent, and some where only the backends would look.
func (m *machine) skills(backends ...string) {
	m.t.Helper()
	repo := filepath.Join(m.user, "repo")
	m.ws = filepath.Join(repo, "sub")
	for _, dir := range []string{m.ws, filepath.Join(repo, ".git")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			m.t.Fatal(err)
		}
	}
	for dir, description := range map[string]string{
		filepath.Join(repo, ".agents/skills/ship"):           "about the project's skill",
		filepath.Join(m.home, "skills/own"):                  "about the agent's skill",
		filepath.Join(m.user, ".agents/skills/stray"):        "about a stray skill",
		filepath.Join(m.user, ".claude/skills/stray"):        "about a stray skill",
		filepath.Join(m.user, "claude/skills/stray"):         "about a stray skill", // CLAUDE_CONFIG_DIR in TestBackends
		filepath.Join(m.home, "backends/codex/skills/stray"): "about a stray skill",
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			m.t.Fatal(err)
		}
		name := filepath.Base(dir)
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+name+"\ndescription: "+description+"\n---\nbody of "+name+"\n"), 0o600); err != nil {
			m.t.Fatal(err)
		}
	}
	if out := m.run("skill", "list"); !strings.Contains(out, "own  ") || strings.Contains(out, "ship  ") || !strings.Contains(out, "repo/.agents/skills: not used") {
		m.t.Errorf("before it is trusted: %s", out)
	}
	for _, backend := range backends {
		for _, trace := range []string{"about the project's skill", "ship/SKILL.md"} {
			if out := m.run("run", "-b", backend, "SEEN "+trace); !strings.HasSuffix(out, "no") {
				m.t.Errorf("before it is trusted, %s knows its skill: %s", backend, out)
			}
		}
	}
	if out := m.run("skill", "trust"); !strings.Contains(out, "/user/repo\n") || !strings.Contains(out, "ship  ") {
		m.t.Errorf("trust: %s", out)
	}
}

func TestSkills(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.skills("one", "two")
	ship := filepath.Join(m.user, "repo/.agents/skills/ship")
	for _, backend := range []string{"one", "two"} {
		for prompt, want := range map[string]string{
			"SEEN about the project's skill":                          "yes",
			"SEEN about the agent's skill":                            "yes",
			"SEEN about a stray skill":                                "no",
			"READ " + ship + "/SKILL.md":                              "read allowed",
			"READ " + ship + "/reference.md":                          "read allowed",
			"READ " + filepath.Join(m.user, "repo/secret"):            "read refused",
			"READ " + filepath.Join(m.home, "skills/own/SKILL.md"):    "read allowed",
			"READ " + filepath.Join(m.user, ".agents/skills/stray/x"): "read refused",
		} {
			if out := m.run("run", "-b", backend, prompt); !strings.HasPrefix(out, want) {
				t.Errorf("%s: %q: %s, want %s", backend, prompt, out, want)
			}
		}
	}
}
