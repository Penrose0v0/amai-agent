package acpx

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"amai-agent/internal/execution"
)

// Login returns the backend's own interactive login, for this data root only.
// If the backend PrintsToken, SaveToken then has to keep it.
func (l *Layer) Login(ctx context.Context, backend string, device bool) (*exec.Cmd, error) {
	in := adapterFor(backend).login()
	if !in.known {
		return nil, fmt.Errorf("do not know how to log in to %q", backend)
	}
	args := in.args
	if device {
		if in.device == "" {
			return nil, errors.New("only codex has a login with a device code")
		}
		args = append(args[:len(args):len(args)], in.device)
	}
	return l.own(ctx, backend, args...)
}

// PrintsToken reports whether the login of a backend ends with a token that the
// user has to pass on to us.
func (l *Layer) PrintsToken(backend string) bool { return adapterFor(backend).login().token }

// SaveToken keeps a token that the login of a backend printed.
func (l *Layer) SaveToken(backend, token string) error {
	if !l.PrintsToken(backend) {
		return fmt.Errorf("the login of %q is not a token", backend)
	}
	return SaveClaudeToken(l.Home, token)
}

// Logout forgets the backend's login of this data root.
func (l *Layer) Logout(ctx context.Context, backend string) error {
	in := adapterFor(backend).login()
	switch {
	case in.logout != nil:
		cmd, err := l.own(ctx, backend, in.logout...)
		if err != nil {
			return err
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("%s logout: %w: %s", backend, err, tail(out, 300))
		}
		return nil
	case in.file != "":
		err := os.Remove(filepath.Join(l.Home.Root, in.file))
		if errors.Is(err, fs.ErrNotExist) {
			return errors.New(backend + " has no login of its own here")
		}
		return err
	}
	return fmt.Errorf("do not know how to log out of %q", backend)
}

// login says which login a backend will use, without contacting anyone, and
// since when it has it.
func (l *Layer) login(backend string) (state string, since time.Time) {
	in := adapterFor(backend).login()
	if in.file == "" {
		return execution.LoginUnknown, since
	}
	if info, err := os.Stat(filepath.Join(l.Home.Root, in.file)); err == nil {
		return execution.LoginOwn, info.ModTime()
	}
	if in.shared != "" {
		return execution.LoginShared, since
	}
	return execution.LoginNone, since
}

// LoginState describes the login a backend will use in words.
func (l *Layer) LoginState(backend string) string {
	state, since := l.login(backend)
	day := since.Format(time.DateOnly)
	switch {
	case state == execution.LoginOwn && l.PrintsToken(backend):
		return "own login, saved " + day + " (valid for a year)"
	case state == execution.LoginOwn:
		return "own login, last refreshed " + day
	case state == execution.LoginShared:
		return "no login of its own, uses the one of " + adapterFor(backend).login().shared + " on this machine; `amai-agent login " + backend + "` creates one"
	case state == execution.LoginNone:
		return "not logged in; `amai-agent login " + backend + "`"
	}
	return "login is checked on first use"
}
