package e2e

import (
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"
)

var escapes = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]|\x1b[=>]|\r`)

// terminal is a chat in a pseudo-terminal.
type terminal struct {
	t     *testing.T
	write func(string)
	mu    sync.Mutex
	raw   strings.Builder
	seen  int // how much of the screen earlier steps have consumed
}

func (m *machine) chat(args ...string) *terminal {
	m.t.Helper()
	cmd := m.command(m.t.Context(), args...)
	f, err := pty.Start(cmd)
	if err != nil {
		m.t.Fatal(err)
	}
	term := &terminal{t: m.t, write: func(s string) { f.WriteString(s) }}
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, err := f.Read(buf)
			term.mu.Lock()
			term.raw.Write(buf[:n])
			term.mu.Unlock()
			if strings.Contains(string(buf[:n]), "\x1b[6n") { // "where is the cursor?"
				f.WriteString("\x1b[1;1R")
			}
			if err != nil {
				return
			}
		}
	}()
	m.t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait(); f.Close(); <-done })
	return term
}

// expect waits for want to appear after everything matched so far.
func (term *terminal) expect(want string) {
	term.t.Helper()
	var screen string
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		term.mu.Lock()
		screen = escapes.ReplaceAllString(term.raw.String(), "")
		term.mu.Unlock()
		if i := strings.Index(screen[min(term.seen, len(screen)):], want); i >= 0 {
			term.seen += i + len(want)
			return
		}
	}
	term.t.Fatalf("no %q in:\n%s", want, screen)
}

func TestChat(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	term := m.chat()
	say := func(line string, want ...string) {
		t.Helper()
		term.write(line + "\r")
		for _, w := range want {
			term.expect(w)
		}
	}
	term.expect("one> ")
	say("你好,图书馆", "echo: 你好,图书馆\n", "one> ")
	say("SLEEP", "\n")
	time.Sleep(time.Second) // let the turn start
	term.write("\x03")
	term.expect("stopped")
	term.expect("one> ")
	// Everything still works after an interrupted answer.
	say("/sessions", sessionID.FindString(m.run("sessions", "list")), "one> ")
	say("/backend two", "· two (default model)", "two> ")
	say("SEEN 图书馆", "yes\n", "two> ")
	say("REMEMBER 项目用 uv", "echo: ", "two> ")
	say("/unknown", "echo: /unknown", "two> ")
	term.write("/exit\r")
	term.expect("remembered: 项目用 uv")
}
