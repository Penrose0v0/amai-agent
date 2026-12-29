package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ergochat/readline"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/capability/skill"
	"amai-agent/internal/execution/state/memory"
	"amai-agent/internal/execution/state/store"
	"amai-agent/internal/orchestration"
)

// printer shows a turn as it happens: the answer on out, everything else on notes.
type printer struct {
	out, notes io.Writer
	dim, reset string
	midLine    bool
}

func newPrinter(out, notes io.Writer) *printer {
	p := &printer{out: out, notes: notes}
	if f, ok := notes.(*os.File); ok && isatty.IsTerminal(f.Fd()) && os.Getenv("NO_COLOR") == "" {
		p.dim, p.reset = "\x1b[2m", "\x1b[0m"
	}
	return p
}

func (p *printer) event(e execution.Event) {
	if e.Type == execution.EventText {
		text := e.Text
		if !p.midLine {
			text = strings.TrimLeft(text, "\n")
		}
		if text != "" {
			fmt.Fprint(p.out, text)
			p.midLine = !strings.HasSuffix(text, "\n")
		}
		return
	}
	p.end()
	switch e.Type {
	case execution.EventTool:
		p.note("· " + e.Text)
	case execution.EventDenied:
		p.note("✗ refused: " + e.Text + "  (/permissions approve-all or -y allows everything)")
	case execution.EventCompaction:
		p.note("· the backend compacted its context")
	default:
		p.note("· " + e.Text)
	}
}

func (p *printer) note(text string) {
	fmt.Fprintf(p.notes, "%s%s%s\n", p.dim, strings.ReplaceAll(text, "\n", " "), p.reset)
}

// end finishes a line of the answer.
func (p *printer) end() {
	if p.midLine {
		fmt.Fprintln(p.out)
		p.midLine = false
	}
}

const chatHelp = `/backend <name> [model]   continue this conversation on another backend
/model <name>             change the model
/permissions <mode>       approve-reads (ask about the rest), approve-all or deny-all
/memory [query]           list or search long-term memory
/remember <text>          save something to long-term memory
/sessions                 list recent sessions
/resume <id>              continue another session
/new                      start a new session here
/exit                     leave (also Ctrl-D)
Other commands, such as /compact, go to the backend.
End a line with \ to continue on the next one. Ctrl-C stops the current answer.`

type chat struct {
	*app
	s   store.Session
	out *printer
	new sessionFlags // for /new
	ask *approver
}

func (a *app) chatCommand() *cobra.Command {
	var f sessionFlags
	c := &cobra.Command{Use: "chat", Short: "Start or continue a chat", Args: cobra.NoArgs}
	f.register(c)
	c.RunE = a.with(func(c *cobra.Command, _ []string) error {
		if !isatty.IsTerminal(os.Stdin.Fd()) {
			return errors.New("chat needs a terminal; use `amai-agent run` in scripts")
		}
		s, err := a.session(c.Context(), f, "chat")
		if err != nil {
			return err
		}
		ch := &chat{app: a, s: s, out: newPrinter(os.Stdout, os.Stderr), new: f}
		ch.new.resume, ch.new.cont = "", false
		// The program's context ends at the first Ctrl-C; here that only stops an answer.
		signal.Reset(syscall.SIGTERM)
		return ch.loop(context.WithoutCancel(c.Context()))
	})
	return c
}

func (ch *chat) loop(ctx context.Context) error {
	rl, err := readline.NewFromConfig(&readline.Config{HistoryFile: filepath.Join(ch.Home.CacheDir(), "chat-history"), HistorySearchFold: true})
	if err != nil {
		return err
	}
	defer rl.Close()
	ch.ask = &approver{rl: rl, out: ch.out}
	ch.banner()
	if dirs := skill.Find(ch.Home, ch.Config, ch.Home.Expand(ch.s.Workspace)).Untrusted; len(dirs) > 0 {
		ch.out.note("· this project has skills of its own, which are not used; `amai-agent skill trust` changes that")
	}
	defer func() { ch.leave(ctx) }()
	for {
		line, err := ch.read(rl)
		switch {
		case errors.Is(err, readline.ErrInterrupt):
			continue
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "/") {
			done, handled, err := ch.command(ctx, line)
			if handled { // anything else, such as /compact, is for the backend
				if err != nil {
					ch.out.note("error: " + err.Error())
				}
				if done {
					return nil
				}
				continue
			}
		}
		if err := ch.interruptible(ctx, func(ctx context.Context) error {
			return ch.ask.watch(ctx, func(ctx context.Context, o orchestration.TurnOptions) error {
				_, err := ch.Turn(ctx, ch.s.ID, line, o)
				return err
			})
		}); err != nil {
			ch.out.end()
			if errors.Is(err, context.Canceled) {
				ch.out.note("stopped")
			} else {
				fmt.Fprintln(os.Stderr, "error:", explain(err))
			}
		}
		ch.out.end()
		fmt.Fprintln(os.Stdout)
	}
}

// interruptible runs fn so that Ctrl-C stops it and not the program.
func (ch *chat) interruptible(ctx context.Context, fn func(context.Context) error) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	return fn(ctx)
}

func (ch *chat) read(rl *readline.Instance) (string, error) {
	var b strings.Builder
	rl.SetPrompt(ch.s.Backend + "> ")
	for {
		line, err := rl.ReadLine()
		if err != nil {
			return "", err
		}
		more, ok := strings.CutSuffix(line, `\`)
		b.WriteString(more)
		if !ok {
			return b.String(), nil
		}
		b.WriteString("\n")
		rl.SetPrompt("... ")
	}
}

func (ch *chat) banner() {
	model := ch.s.Model
	if model == "" {
		model = "default model"
	}
	ch.out.note(fmt.Sprintf("session %s · %s (%s) · %s · %s · /help", ch.s.ID, ch.s.Backend, model, ch.s.Permissions, ch.Home.Expand(ch.s.Workspace)))
}

// leave extracts long-term memory from the session being left.
func (ch *chat) leave(ctx context.Context) {
	if !ch.Config.Memory.AutoExtract {
		return
	}
	s, err := ch.Store.Session(ctx, ch.s.ID)
	if err != nil {
		return
	}
	pending, err := ch.Store.Messages(ctx, s.ID, s.ExtractedSeq)
	if err != nil || len(pending) == 0 {
		return
	}
	ch.out.note("· looking for things worth remembering (Ctrl-C to skip)")
	err = ch.interruptible(ctx, func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		saved, err := ch.Extract(ctx, s.ID)
		for _, e := range saved {
			ch.out.note("  remembered: " + e.Text)
		}
		return err
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		ch.out.note("· nothing saved: " + err.Error())
	}
}

// command runs one of the chat's own commands.
func (ch *chat) command(ctx context.Context, line string) (done, handled bool, err error) {
	name, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	switch name {
	case "/exit", "/quit":
		return true, true, nil
	case "/help":
		fmt.Println(chatHelp)
	case "/backend":
		backend, model, _ := strings.Cut(arg, " ")
		if backend == "" {
			return false, true, errors.New("which backend?")
		}
		if err := ch.checkBackend(backend); err != nil {
			return false, true, err
		}
		ch.s, err = ch.SwitchBackend(ctx, ch.s, backend, strings.TrimSpace(model))
		ch.banner()
	case "/model":
		ch.s, err = ch.SwitchBackend(ctx, ch.s, ch.s.Backend, arg)
		ch.banner()
	case "/permissions":
		if _, _, err := home.SplitPermissions(arg); err != nil {
			return false, true, err
		}
		ch.s.Permissions = arg
		ch.Forget(ch.s.ID)
		err = ch.Store.UpdateSession(ctx, ch.s)
		ch.banner()
	case "/memory":
		scopes := []string{memory.Global, ch.Scope(ch.Home.Expand(ch.s.Workspace))}
		if arg == "" {
			list, err := ch.Memory.List(scopes...)
			printMemories(os.Stdout, list...)
			return false, true, err
		}
		hits, err := ch.Memory.Search(ctx, arg, 20, scopes...)
		for _, h := range hits {
			printMemories(os.Stdout, h.Entry)
		}
		return false, true, err
	case "/remember":
		e, _, err := ch.Memory.Add(memory.Entry{Text: arg, Source: memory.SourceUser, Session: ch.s.ID})
		if err == nil {
			printMemories(os.Stdout, e)
		}
		return false, true, err
	case "/sessions":
		return false, true, ch.printSessions(ctx, os.Stdout, 20)
	case "/new", "/resume":
		f := ch.new
		if name == "/resume" {
			if arg == "" {
				return false, true, errors.New("which session?")
			}
			f = sessionFlags{resume: arg}
		} else {
			f.dir = ch.Home.Expand(ch.s.Workspace)
		}
		next, err := ch.session(ctx, f, "chat")
		if err != nil {
			return false, true, err
		}
		ch.leave(ctx)
		ch.Forget(ch.s.ID)
		ch.s = next
		ch.banner()
	default:
		return false, false, nil
	}
	return false, true, err
}
