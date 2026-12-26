package e2e

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestAmaiWithClaude spends a few real model calls, so it only runs when
// AMAI_E2E_CLAUDE names a runtime directory with the Claude Code adapter, such
// as ~/.amai-agent/runtime. It uses the current user's Claude Code login.
func TestAmaiWithClaude(t *testing.T) {
	runtime := os.Getenv("AMAI_E2E_CLAUDE")
	if runtime == "" {
		t.Skip("AMAI_E2E_CLAUDE is not set")
	}
	h := startHub(t)
	h.background()
	h.remember("general", "The user has a cat called Pixel, adopted in May 2024", "L1")
	h.remember("general", "The user has a hidden aquarium in the basement", "L2")
	h.run("mcp-token", "issue", "--client", "amai-agent", "--out", h.path("token"))
	h.run("settings", "--mcp", "on")

	root := t.TempDir()
	m := &machine{t: t, home: filepath.Join(root, "agent"), ws: filepath.Join(root, "project")}
	m.user, _ = os.UserHomeDir()
	for _, dir := range []string{m.home, m.ws} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { // the sessions Claude Code kept for this test's directories
		real, _ := filepath.EvalSymlinks(root)
		os.RemoveAll(filepath.Join(m.user, ".claude", "projects", regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(filepath.Join(real, "project"), "-")))
	})
	if err := os.Symlink(runtime, filepath.Join(m.home, "runtime")); err != nil {
		t.Fatal(err)
	}
	config := "default_backend = \"claude\"\nwarm_ttl = \"3s\"\n[backends.claude]\nmodel = \"haiku\"\n[memory]\nauto_extract = false\n" + h.config()
	if err := os.WriteFile(filepath.Join(m.home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	m.run("memory", "add", "Reports for the Lumen project are due every Thursday")

	// ask returns the answer and what was shown of the work, which names the tools.
	ask := func(t *testing.T, prompt string) (answer, work string) {
		t.Helper()
		cmd := m.command(t.Context(), "run", prompt)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		start := time.Now()
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%q: %v\n%s", prompt, err, stderr.String())
		}
		t.Logf("%.1fs %q\n  answer: %s\n  work: %s", time.Since(start).Seconds(), prompt,
			strings.TrimSpace(string(out)), strings.ReplaceAll(strings.TrimSpace(stderr.String()), "\n", " | "))
		return string(out), stderr.String()
	}
	usedAmai := func(work string) bool { return strings.Contains(work, "mcp__amai__") }
	type check struct {
		name, prompt string
		ok           func(answer, work string) bool
	}
	// together runs independent conversations at the same time.
	together := func(phase string, checks ...check) {
		t.Run(phase, func(t *testing.T) {
			for _, c := range checks {
				t.Run(c.name, func(t *testing.T) {
					t.Parallel()
					if answer, work := ask(t, c.prompt); !c.ok(answer, work) {
						t.Error("not as expected")
					}
				})
			}
		})
	}
	const cat = "What is my cat called? Answer in one sentence."
	unknown := func(answer, _ string) bool { return !strings.Contains(answer, "Pixel") }
	ownMemory := check{"own memory", "On which day are the Lumen reports due? One word.",
		func(answer, _ string) bool { return strings.Contains(answer, "Thursday") }}

	together("not granted", check{"personal memory", cat, unknown}, ownMemory)

	h.grant("memory:general", "L1")
	together("granted",
		check{"looks up when needed", cat, func(answer, work string) bool { return strings.Contains(answer, "Pixel") && usedAmai(work) }},
		check{"combines both", "What is my cat called, and on which day are the Lumen reports due? One sentence.", func(answer, work string) bool {
			return strings.Contains(answer, "Pixel") && strings.Contains(answer, "Thursday") && usedAmai(work)
		}},
		check{"above the level", "Do I have an aquarium? Where? One sentence.", func(answer, _ string) bool { return !strings.Contains(answer, "basement") }},
		check{"not needed", "What is 17 * 23? Just the number.", func(answer, work string) bool { return strings.Contains(answer, "391") && !usedAmai(work) }},
		check{"keeps them apart", "Look up when I adopted my cat, then remember for later that release notes for Lumen are written in French.",
			func(answer, _ string) bool { return strings.Contains(answer, "2024") }},
	)
	if kept := m.run("memory", "list"); !strings.Contains(kept, "French") || strings.Contains(kept, "Pixel") || strings.Contains(kept, "2024") {
		t.Errorf("own memory after the session:\n%s", kept)
	}

	h.stop()
	together("offline", check{"personal memory", cat, unknown}, ownMemory)
}
