package acpx

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
)

// Logins that belong to this data root, separate from the user's own Claude Code
// and Codex, as paths below it.
const (
	// ClaudeToken comes from `claude setup-token`. It is valid for a year and is
	// not refreshed, so that copies of it do not disturb each other.
	ClaudeToken = "credentials/claude-oauth-token"
	// CodexLogin is rewritten by Codex whenever it refreshes the login, which
	// makes every other copy useless. Only one machine may hold it.
	CodexLogin = "backends/codex/auth.json"
)

var claudeTokenPattern = regexp.MustCompile(`^sk-ant-oat[0-9]{2}-[A-Za-z0-9_-]{80,}$`) // about 95; a shorter one was cut off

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

// Login returns the backend's own interactive login, for this data root only.
// For Claude Code it prints a token, which SaveClaudeToken then has to keep.
func (l *Layer) Login(ctx context.Context, backend string, device bool) (*exec.Cmd, error) {
	args, ok := map[string][]string{"claude": {"setup-token"}, "codex": {"login"}, "pi": nil}[backend]
	if !ok {
		return nil, fmt.Errorf("do not know how to log in to %q", backend)
	}
	if device {
		if backend != "codex" {
			return nil, errors.New("only codex has a login with a device code")
		}
		args = append(args, "--device-auth")
	}
	return l.own(ctx, backend, args...)
}

// Logout forgets the backend's login of this data root.
func (l *Layer) Logout(ctx context.Context, backend string) error {
	switch backend {
	case "claude":
		err := os.Remove(filepath.Join(l.Home.Root, ClaudeToken))
		if errors.Is(err, fs.ErrNotExist) {
			return errors.New("claude has no login of its own here")
		}
		return err
	case "codex":
		cmd, err := l.own(ctx, backend, "logout")
		if err != nil {
			return err
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("codex logout: %w: %s", err, tail(out, 300))
		}
		return nil
	}
	return fmt.Errorf("do not know how to log out of %q", backend)
}

// login says which login a backend will use, without contacting anyone, and
// since when it has it.
func (l *Layer) login(backend string) (state string, since time.Time) {
	path, ok := map[string]string{"claude": ClaudeToken, "codex": CodexLogin}[backend]
	if !ok {
		return execution.LoginUnknown, since
	}
	if info, err := os.Stat(filepath.Join(l.Home.Root, path)); err == nil {
		return execution.LoginOwn, info.ModTime()
	}
	if backend == "claude" {
		return execution.LoginShared, since
	}
	return execution.LoginNone, since
}

// LoginState describes the login a backend will use in words.
func (l *Layer) LoginState(backend string) string {
	state, since := l.login(backend)
	day := since.Format(time.DateOnly)
	switch {
	case state == execution.LoginOwn && backend == "claude":
		return "own login, saved " + day + " (valid for a year)"
	case state == execution.LoginOwn:
		return "own login, last refreshed " + day
	case state == execution.LoginShared:
		return "no login of its own, uses the one of Claude Code on this machine; `amai-agent login claude` creates one"
	case state == execution.LoginNone:
		return "not logged in; `amai-agent login " + backend + "`"
	}
	return "login is checked on first use"
}

// own runs a backend's command line as the user would, but with the settings
// and login of this data root.
func (l *Layer) own(ctx context.Context, backend string, args ...string) (*exec.Cmd, error) {
	program := l.program(backend)
	if program == "" {
		return nil, notInstalled(backend)
	}
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Env = append(cleanEnviron(), "PATH="+filepath.Dir(loadLocated(l.Home).Node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	switch backend {
	case "codex":
		if err := writeCodexConfig(l.Home); err != nil {
			return nil, err
		}
		cmd.Env = append(cmd.Env, "CODEX_HOME="+codexHome(l.Home))
	case "pi":
		cmd.Env = append(cmd.Env, "PI_CODING_AGENT_DIR="+l.piDir())
	}
	return cmd, nil
}
