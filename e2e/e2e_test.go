// Package e2e drives the built program through real ACPX with a mock agent.
// It needs an installed ACPX runtime and is run by `make e2e`.
package e2e

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

var sessionID = regexp.MustCompile(`\d{8}-[0-9a-f]{8}`)

type machine struct {
	t    *testing.T
	home string // data root
	user string // HOME
	ws   string // workspace
	mock string // the mock backends' own sessions
}

func bin(name string) string {
	path, _ := filepath.Abs(filepath.Join("..", "bin", name))
	return path
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	runtime := os.Getenv("AMAI_E2E_RUNTIME")
	if runtime == "" {
		t.Skip("AMAI_E2E_RUNTIME is not set; use `make e2e`")
	}
	root := t.TempDir()
	t.Cleanup(func() { // backend processes may outlive the test for a moment and still write
		for range 25 {
			if os.RemoveAll(root) == nil {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	})
	m := &machine{t: t, home: filepath.Join(root, "agent"), user: filepath.Join(root, "user"), mock: filepath.Join(root, "mock")}
	m.ws = filepath.Join(m.user, "project")
	for _, dir := range []string{m.home, m.ws} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	m.configure(runtime, "")
	return m
}

func (m *machine) configure(runtime, extra string) {
	m.t.Helper()
	if err := os.Symlink(runtime, filepath.Join(m.home, "runtime")); err != nil && !os.IsExist(err) {
		m.t.Fatal(err)
	}
	config := fmt.Sprintf(`default_backend = "one"
warm_ttl = "1s"
%s
[backends.one]
argv = [%q, "one"]
env = { MOCK_ACP_DIR = %q }
[backends.two]
argv = [%q, "two"]
env = { MOCK_ACP_DIR = %q }
`, extra, bin("mock-acp"), filepath.Join(m.mock, "one"), bin("mock-acp"), filepath.Join(m.mock, "two"))
	if err := os.WriteFile(filepath.Join(m.home, "config.toml"), []byte(config), 0o600); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin("amai-agent"), args...)
	cmd.Dir = m.ws
	cmd.Env = append(os.Environ(), "HOME="+m.user, "AMAI_AGENT_HOME="+m.home)
	return cmd
}

// run returns standard output and fails the test on a non-zero exit.
func (m *machine) run(args ...string) string {
	m.t.Helper()
	cmd := m.command(m.t.Context(), args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		m.t.Fatalf("amai-agent %q: %v\n%s", args, err, stderr.String())
	}
	return strings.TrimSpace(string(out))
}

func (m *machine) expect(want string, args ...string) {
	m.t.Helper()
	if got := m.run(args...); got != want {
		m.t.Errorf("amai-agent %q = %q, want %q", args, got, want)
	}
}

func TestSessionSurvivesRestartsAndLosses(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.expect("echo: remember zebra", "run", "remember zebra")
	m.expect("yes", "run", "-c", "SEEN remember zebra") // a new process, a warm backend
	time.Sleep(2 * time.Second)                         // the backend process exits
	m.expect("yes", "run", "-c", "SEEN remember zebra")

	// The backend forgets the session. ACPX would silently start an empty one.
	time.Sleep(2 * time.Second)
	if err := os.RemoveAll(m.mock); err != nil {
		t.Fatal(err)
	}
	m.expect("yes", "run", "-c", "SEEN remember zebra")

	// ACPX's own state is gone, too.
	time.Sleep(2 * time.Second)
	for _, dir := range []string{m.mock, filepath.Join(m.home, "backends")} {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	m.expect("yes", "run", "-c", "SEEN remember zebra")

	if _, err := os.Stat(filepath.Join(m.user, ".acpx")); !os.IsNotExist(err) {
		t.Error("the user's own ~/.acpx was touched")
	}
}

func TestMemoryIsSharedAcrossBackends(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	out := m.run("run", "-b", "one", `CALL memory_write {"text":"The deploy key rotates every Friday","kind":"project"}`)
	if !strings.Contains(out, "Remembered as") || !strings.Contains(out, "in project") {
		t.Fatalf("memory_write: %s", out)
	}
	// Another backend, another session: recalled automatically and by tool.
	m.expect("yes", "run", "-b", "two", "how often does the deploy key rotate?\nSEEN every Friday")
	if out := m.run("run", "-b", "two", `CALL memory_search {"query":"deploy key"}`); !strings.Contains(out, "every Friday") {
		t.Errorf("memory_search: %s", out)
	}
	// Another project does not see it.
	other := filepath.Join(m.user, "elsewhere")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	m.expect("no", "run", "-C", other, "how often does the deploy key rotate?\nSEEN every Friday")
}

func TestSwitchingBackendsMidConversation(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.run("run", "-b", "one", "first on one")
	m.expect("yes", "run", "-c", "-b", "two", "SEEN first on one")
	m.run("run", "-c", "second on two")
	m.expect("yes", "run", "-c", "-b", "one", "SEEN second on two")
	if out := m.run("run", "-c", `CALL session_history {"limit":50}`); !strings.Contains(out, "assistant via two") {
		t.Errorf("session_history: %s", out)
	}
}

func TestPermissions(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.expect("edit refused", "run", "EDIT")
	m.expect("edit allowed", "run", "-c", "-y", "EDIT") // the backend is still warm
	m.expect("edit refused", "run", "-c", "--permissions", "deny-all", "EDIT")
	m.expect("read allowed", "run", "-c", "--permissions", "approve-reads", "READ notes.txt")
	m.expect("read refused", "run", "-c", "READ /etc/passwd")
	// ACPX would allow this one: its title starts with the name of an approved tool.
	m.expect("run refused", "run", "-c", "RUN mcp__amai-agent__memory_write ; touch x")
	if out := m.run("run", "-c", `CALL memory_write {"text":"The cat is called Mochi","kind":"fact"}`); !strings.HasPrefix(out, "Remembered") {
		t.Errorf("memory tool: %s", out)
	}
}

// Jobs have permissions of their own, whatever the default or the session allows.
func TestJobPermissions(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.configure(os.Getenv("AMAI_E2E_RUNTIME"), `permissions = "approve-all"`)
	m.expect("edit allowed", "run", "EDIT")
	session := sessionID.FindString(m.run("sessions", "list"))
	for _, c := range []struct{ name, prompt, want string }{
		{"strict", "EDIT", "[refused: EDIT file.txt] edit refused"},
		{"continuing", "EDIT", "[refused: EDIT file.txt] edit refused"},
		{"editor", "EDIT", "edit allowed"},
		{"runner", "RUN ls", "[refused: ls] run refused"},
	} {
		extra := map[string][]string{"continuing": {"--session", session}, "editor": {"--allow", "edit"}, "runner": {"--allow", "edit,fetch"}}[c.name]
		m.run(append([]string{"job", "add", c.name, c.prompt, "-s", "@daily"}, extra...)...)
		m.expect(c.want, "job", "run", c.name)
	}
}

func TestCancelAndTimeout(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.run("run", "before")
	cmd := m.command(t.Context(), "run", "-c", "SLEEP")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != 130 {
		t.Errorf("cancelled run: %v", err)
	}
	m.expect("yes", "run", "-c", "SEEN before")

	m.configure(os.Getenv("AMAI_E2E_RUNTIME"), `turn_timeout = "3s"`)
	if out, err := m.command(t.Context(), "run", "-c", "SLEEP").CombinedOutput(); err == nil || !strings.Contains(string(out), "timed out") {
		t.Errorf("timeout: %v %s", err, out)
	}
	m.expect("yes", "run", "-c", "SEEN before")
}

func TestExtraction(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.run("run", "a sufficiently long message. REMEMBER the user's cat is called Mochi")
	id := sessionID.FindString(m.run("sessions", "list"))
	if out := m.run("memory", "extract", id); !strings.Contains(out, "Mochi") {
		t.Errorf("extract: %s", out)
	}
	m.expect("nothing new worth remembering", "memory", "extract", id)
	m.expect("yes", "run", "-b", "two", "what is my cat called?\nSEEN Mochi")
}

func TestMigrationToAnotherMachine(t *testing.T) {
	t.Parallel()
	old := newMachine(t)
	old.run("memory", "add", "--kind", "preference", "The user likes short answers")
	old.run("run", "the code word is zebra")
	session := sessionID.FindString(old.run("sessions", "list"))
	old.run("job", "add", "daily", "report", "-s", "@daily")
	if err := os.WriteFile(filepath.Join(old.home, "credentials", "secret"), []byte("hunter2"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	old.run("backup", "create", "-o", archive)
	old.run("backup", "verify", archive)

	// Different user, different data root, and the project has moved.
	next := newMachine(t)
	if err := os.RemoveAll(next.home); err != nil {
		t.Fatal(err)
	}
	next.run("backup", "restore", archive)
	if _, err := os.Stat(filepath.Join(next.home, "credentials", "secret")); !os.IsNotExist(err) {
		t.Error("credentials were migrated")
	}
	if err := os.Remove(filepath.Join(next.home, "runtime")); err != nil {
		t.Fatal(err)
	}
	next.configure(os.Getenv("AMAI_E2E_RUNTIME"), "")
	next.expect("yes", "run", "-c", "SEEN the code word is zebra") // ~/project exists here as well
	next.expect("yes", "run", "SEEN The user likes short answers")
	if out := next.run("job", "list"); !strings.Contains(out, "paused") {
		t.Errorf("jobs were not paused: %s", out)
	}
	moved := filepath.Join(next.user, "moved")
	if err := os.Rename(next.ws, moved); err != nil {
		t.Fatal(err)
	}
	next.ws = moved
	next.run("relocate", "~/project", "~/moved")
	next.expect("yes", "run", "-r", session, "SEEN the code word is zebra")
}

func TestMigrationWithLogins(t *testing.T) {
	t.Parallel()
	old := newMachine(t)
	old.run("run", "the code word is zebra")
	token := "sk-ant-oat01-" + strings.Repeat("x", 95)
	login := old.command(t.Context(), "login", "claude")
	login.Stdin = strings.NewReader(token + "\n")
	if out, err := login.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	codex := filepath.Join("backends", "codex", "auth.json")
	if err := os.MkdirAll(filepath.Join(old.home, "backends", "codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old.home, codex), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	pass := filepath.Join(t.TempDir(), "pass")
	if err := os.WriteFile(pass, []byte("a long passphrase\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "backup.age")
	create := []string{"backup", "create", "--with-credentials", "--passphrase-file", pass, "-o", archive}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	serve := old.command(ctx, "serve", "--listen", "off")
	if err := serve.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if out, err := old.command(t.Context(), create...).CombinedOutput(); err == nil || !strings.Contains(string(out), "stop it first") {
		t.Errorf("logins were moved while in use: %s", out)
	}
	stop()
	_ = serve.Wait()

	if out := old.run(create...); strings.Contains(out, token) || !strings.Contains(out, "removed here") {
		t.Errorf("unexpected output: %s", out)
	}
	if out, err := old.command(t.Context(), "backup", "verify", archive).CombinedOutput(); err == nil {
		t.Errorf("verified without the passphrase: %s", out)
	}
	next := newMachine(t)
	if err := os.RemoveAll(next.home); err != nil {
		t.Fatal(err)
	}
	next.run("backup", "restore", "--passphrase-file", pass, archive)
	if data, err := os.ReadFile(filepath.Join(next.home, "credentials", "claude-oauth-token")); err != nil || strings.TrimSpace(string(data)) != token {
		t.Errorf("the login of claude did not arrive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(next.home, codex)); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(old.home, codex)); !os.IsNotExist(err) {
		t.Error("the login of codex is on both machines")
	}
}

func eventually(t *testing.T, limit time.Duration, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("timed out waiting")
}

func (m *machine) appendConfig(text string) {
	m.t.Helper()
	path := filepath.Join(m.home, "config.toml")
	old, err := os.ReadFile(path)
	if err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(path, append(old, text...), 0o600); err != nil {
		m.t.Fatal(err)
	}
}

// A program that is killed cannot cancel its turn. The backend has to notice, or
// it works on unseen and blocks the session.
func TestKilledDuringATurn(t *testing.T) {
	t.Parallel()
	// From before the backend has seen the prompt until it works on it.
	for _, after := range []time.Duration{300, 600, 900, 2000} {
		after *= time.Millisecond
		t.Run(after.String(), func(t *testing.T) {
			t.Parallel()
			m := newMachine(t)
			m.run("run", "hello")
			time.Sleep(1500 * time.Millisecond) // the backend is no longer warm
			cmd := m.command(t.Context(), "run", "-c", "SLEEP zebra")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(after)
			cmd.Process.Kill()
			cmd.Wait()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			out, err := m.command(ctx, "run", "-c", "SEEN zebra").Output()
			if err != nil || strings.TrimSpace(string(out)) != "yes" {
				t.Errorf("the session is blocked, or the question was lost: %s %v", out, err)
			}
		})
	}
}
