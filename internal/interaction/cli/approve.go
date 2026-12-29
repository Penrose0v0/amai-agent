package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/ergochat/readline"
	"github.com/mattn/go-isatty"

	"amai-agent/internal/execution"
	"amai-agent/internal/orchestration"
)

// approver asks the person at the terminal about actions, and remembers what
// they allowed for the rest of the session. That is kept in memory only: a
// session continued later, or on another machine, asks again.
type approver struct {
	rl      *readline.Instance
	out     *printer
	granted map[string]bool
}

func newApprover(rl *readline.Instance, out *printer) *approver {
	return &approver{rl: rl, out: out, granted: map[string]bool{}}
}

// canAsk reports whether somebody can see a question and answer it.
func canAsk() bool {
	return isatty.IsTerminal(os.Stdin.Fd()) && isatty.IsTerminal(os.Stderr.Fd())
}

// approve asks about one action. Ctrl-C refuses it and calls stop to end the turn.
func (a *approver) approve(ctx context.Context, p execution.Permission, stop func()) bool {
	a.out.end()
	if p.Grant != "" && a.granted[p.Grant] {
		a.out.note("✓ allowed earlier: " + p.Title)
		return true
	}
	fmt.Fprintf(a.out.notes, "\n? %s\n", execution.Visible(p.Title))
	for line := range strings.Lines(execution.VisibleLines(p.Detail)) {
		fmt.Fprintf(a.out.notes, "%s  %s%s\n", a.out.dim, strings.TrimSuffix(line, "\n"), a.out.reset)
	}
	prompt := "allow? [y]es, [n]o: "
	if p.Grant != "" {
		fmt.Fprintf(a.out.notes, "%s  [s]ession covers: %s%s\n", a.out.dim, execution.Visible(p.Grant), a.out.reset)
		prompt = "allow? [y]es, once / [s]ession / [n]o: "
	}
	// Whatever was typed before the question appeared does not answer it.
	flushInput(int(os.Stdin.Fd()))
	defer context.AfterFunc(ctx, func() {
		fmt.Fprint(a.out.notes, "\nno longer needed, press Enter\n")
	})()
	cfg := a.rl.GetConfig()
	cfg.Prompt, cfg.DisableAutoSaveHistory, cfg.HistoryFile = prompt, true, ""
	for {
		answer, err := a.rl.ReadLineWithConfig(cfg)
		if ctx.Err() != nil {
			return false
		}
		if errors.Is(err, readline.ErrInterrupt) {
			stop()
			return false
		}
		if err != nil {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "y", "yes":
			return true
		case "s", "session":
			if p.Grant != "" {
				a.granted[p.Grant] = true
				return true
			}
		case "n", "no":
			return false
		}
	}
}

// watch runs a turn that this terminal shows and answers for. Ctrl-C ends the
// turn, at a question like at any other time.
func (a *approver) watch(ctx context.Context, turn func(context.Context, orchestration.TurnOptions) error) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	return turn(ctx, orchestration.TurnOptions{Emit: a.out.event, Approve: func(ctx context.Context, p execution.Permission) bool {
		return a.approve(ctx, p, stop)
	}})
}
