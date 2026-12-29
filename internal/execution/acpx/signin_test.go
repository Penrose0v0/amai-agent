package acpx

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
)

// Stand-ins that print what the real programs print, as observed with Claude
// Code 2.1.358 and Codex 0.155.1.
const (
	fakeClaude = `#!/bin/sh
printf '\033[?25l\033]0;claude\007Opening browser to sign in\r\n'
printf 'https://claude.ai/oauth/authorize?code=true&state=abc\r\n\r\nPaste code here if prompted > '
read code
if [ "$code" != "the code" ]; then
  printf "\r\nOAuth error: That code wasn't accepted.\r\nPress Enter to retry\r\n"
  read again
fi
printf '\r\nYour OAuth token (valid for 1 year):\r\n\r\n\033[33mTOKEN\033[39m\r\n\r\nStore this token securely.\r\n'
`
	fakeCodex = `#!/bin/sh
if [ "$2" = --device-auth ]; then
  printf '\r\n1. Open this link\r\n   \033[94mhttps://auth.openai.com/codex/device\033[0m\r\n'
  sleep 0.2
  printf '\r\n2. Enter this one-time code\r\n   \033[94mABCD-12345\033[0m\r\n'
  sleep 0.2
  printf 'Successfully logged in\r\n'
  exit 0
fi
printf 'If your browser did not open, visit https://auth.openai.com/oauth/authorize?x=1\r\n\033[31mno answer\033[0m\r\n'
exit 1
`
)

func TestSignIn(t *testing.T) {
	h := home.Home{Root: t.TempDir()}
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	token := "sk-ant-oat01-" + strings.Repeat("a", 90)
	l := &Layer{Home: h, Config: home.Defaults()}
	for name, script := range map[string]string{"claude": strings.ReplaceAll(fakeClaude, "TOKEN", token), "codex": fakeCodex} {
		path := filepath.Join(h.Root, name)
		if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		l.Config.Backends[name] = home.BackendConfig{Executable: path}
	}
	signIn := func(backend string, here bool, code string) (page, shown string, err error) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		err = l.SignIn(ctx, backend, here, execution.Dialog{
			Open: func(p execution.LoginPage) { page, shown = p.URL, p.Code },
			Code: func(context.Context) (string, error) { return code, nil },
		})
		return page, shown, err
	}

	page, _, err := signIn("claude", false, "something else")
	if page != "https://claude.ai/oauth/authorize?code=true&state=abc" || err == nil || err.Error() != "That code wasn't accepted." {
		t.Errorf("wrong code: %q, %v", page, err)
	}
	if _, _, err := signIn("claude", false, " the\x1b code\r\n"); err != nil {
		t.Errorf("right code: %v", err)
	}
	if got, err := claudeToken(h); err != nil || got != token {
		t.Errorf("kept %q, %v", got, err)
	}

	if page, code, err := signIn("codex", false, ""); page != "https://auth.openai.com/codex/device" || code != "ABCD-12345" || err != nil {
		t.Errorf("codex from another device: %q, %q, %v", page, code, err)
	}
	page, code, err := signIn("codex", true, "")
	if !strings.HasPrefix(page, "https://auth.openai.com/oauth/") || code != "" || err == nil || !strings.HasSuffix(err.Error(), "no answer") {
		t.Errorf("codex on this machine: %q, %q, %v", page, code, err)
	}
	if _, _, err := signIn("pi", true, ""); err == nil {
		t.Error("pi has no login of its own")
	}

	for _, b := range l.State() {
		if want := map[string]string{"claude": execution.LoginOwn, "codex": execution.LoginNone, "pi": execution.LoginUnknown}[b.Name]; b.Login != want {
			t.Errorf("%s: %q, want %q", b.Name, b.Login, want)
		}
	}
}

// Whoever is asked for a code may take their time or go away.
func TestSignInCanBeAbandoned(t *testing.T) {
	h := home.Home{Root: t.TempDir()}
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(h.Root, "claude")
	if err := os.WriteFile(path, []byte(fakeClaude), 0o700); err != nil {
		t.Fatal(err)
	}
	l := &Layer{Home: h, Config: home.Defaults()}
	l.Config.Backends["claude"] = home.BackendConfig{Executable: path}
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() {
		ended <- l.SignIn(ctx, "claude", false, execution.Dialog{
			Open: func(execution.LoginPage) { cancel() },
			Code: func(ctx context.Context) (string, error) { <-ctx.Done(); return "", ctx.Err() },
		})
	}()
	select {
	case err := <-ended:
		if err == nil {
			t.Error("it claims to have worked")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("it does not end")
	}
}
