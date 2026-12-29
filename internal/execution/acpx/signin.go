package acpx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/creack/pty"

	"amai-agent/internal/execution"
)

// What the logins print. The window is made wide enough that nothing wraps.
var (
	signInPage   = regexp.MustCompile(`https://[^\s\x1b\x07]+`)
	signInCode   = regexp.MustCompile(`(?m)^\s*(?:\x1b\[[0-9;]*m)*([A-Z0-9]{4}-[A-Z0-9]{4,6})\b`)
	signInToken  = regexp.MustCompile(`sk-ant-oat[0-9]{2}-[A-Za-z0-9_-]{80,}`)
	signInFailed = regexp.MustCompile(`OAuth error: ([^\r\n\x1b]+)`)
	terminalCode = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)|\x1b\[[0-9;?<>=]*[a-zA-Z]|\x1b[()][0-9A-B]|\x1b[=>78]`)
)

// SignIn runs a backend's own login for a person who sits at a client of ours
// and not at a terminal. here says that the client is on this machine, where
// the backend can open the browser and hear from it by itself.
func (l *Layer) SignIn(ctx context.Context, backend string, here bool, d execution.Dialog) error {
	in := adapterFor(backend).login()
	if in.manual != "" {
		return errors.New(in.manual)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	device := in.device != "" && !here
	cmd, err := l.Login(ctx, backend, device)
	if err != nil {
		return err
	}
	cmd.Env = append(cmd.Env, "TERM=xterm-256color")
	if !here {
		cmd.Env = append(cmd.Env, "BROWSER=/usr/bin/true") // nobody is looking at this screen
	}
	term, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 50, Cols: 2000})
	if err != nil {
		return err
	}
	defer func() {
		cancel()
		_ = term.Close()
		_ = cmd.Wait()
	}()

	var seen strings.Builder
	opened := false
	buf := make([]byte, 32<<10)
	for {
		n, rerr := term.Read(buf) // fails once the program is gone
		seen.Write(buf[:n])
		text := seen.String()
		if page := signInPage.FindString(text); page != "" && !opened {
			code := signInCode.FindStringSubmatch(text)
			if !device || code != nil {
				opened = true
				if device {
					d.Open(execution.LoginPage{URL: page, Code: code[1]})
				} else {
					d.Open(execution.LoginPage{URL: page, Paste: in.token})
				}
				if in.token {
					go func() {
						if code, err := d.Code(ctx); err == nil {
							enter(term, code)
						}
					}()
				}
			}
		}
		if in.token {
			if token := signInToken.FindString(text); token != "" && (rerr != nil || !strings.HasSuffix(text, token)) {
				return l.SaveToken(backend, token)
			}
			if m := signInFailed.FindStringSubmatch(text); m != nil {
				return errors.New(strings.TrimSpace(m[1]))
			}
		}
		if rerr == nil {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := cmd.Wait(); err != nil || in.token {
			plain := terminalCode.ReplaceAllString(text, "")
			return fmt.Errorf("the login of %s did not finish: %s", backend, tail([]byte(plain), 300))
		}
		return nil
	}
}

// enter types a code into a terminal interface, which takes a line that arrives
// together with its end for pasted text.
func enter(term io.Writer, code string) {
	code = strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(code))
	if _, err := io.WriteString(term, code); err != nil {
		return
	}
	time.Sleep(400 * time.Millisecond)
	_, _ = io.WriteString(term, "\r")
}

// State describes the backends this program knows how to install, and those the
// user has configured, without contacting anyone.
func (l *Layer) State() []execution.Backend {
	names := Backends
	for name, cfg := range l.Config.Backends {
		if len(cfg.Argv) > 0 {
			names = append(names[:len(names):len(names)], name)
		}
	}
	out := make([]execution.Backend, len(names))
	for i, name := range names {
		login, _ := l.login(name)
		out[i] = execution.Backend{Name: name, Installed: l.Available(name) == nil, Login: login, Model: l.Config.Backends[name].Model}
		if len(l.Config.Backends[name].Argv) == 0 {
			_, auto := adapterFor(name).modes()
			out[i].Auto = auto != ""
		}
	}
	return out
}

// Install makes a backend available on this machine.
func (l *Layer) Install(ctx context.Context, backend string, log io.Writer) error {
	return Setup(ctx, l.Home, []string{backend}, log)
}
