// Package cli is the command line interface.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/ergochat/readline"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	core "amai-agent/internal/app"
	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/capability/mcp"
	"amai-agent/internal/execution/capability/skill"
	"amai-agent/internal/execution/state/memory"
	"amai-agent/internal/execution/state/store"
	"amai-agent/internal/orchestration"
)

type app struct {
	version string
	homeDir string // --home

	*core.App // while a command runs that needs it, see with
}

// Main runs the program and returns its exit code.
func Main(version string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	err := newRoot(&app{version: version}).ExecuteContext(ctx)
	if err == nil {
		return 0
	}
	fmt.Fprintln(os.Stderr, "error:", explain(err))
	if ctx.Err() != nil {
		return 130
	}
	return 1
}

// explain adds what the user can do about an error.
func explain(err error) string {
	msg := err.Error()
	if errors.Is(err, execution.ErrAuth) {
		msg += "\n  log in with `amai-agent login <backend>`, then try again"
	}
	return msg
}

func newRoot(a *app) *cobra.Command {
	root := &cobra.Command{
		Use:           "amai-agent",
		Short:         "A light, portable runtime for your personal agent",
		Long:          "Amai Agent runs Claude Code, Codex or Pi as one agent, with its own sessions, memory and schedule.\nWithout a command it starts a chat in the current directory.",
		Version:       a.version,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
	}
	root.PersistentFlags().StringVar(&a.homeDir, "home", "", "data root (default $"+home.EnvVar+" or ~/.amai-agent)")
	chat := a.chatCommand()
	root.RunE = chat.RunE
	root.Flags().AddFlagSet(chat.Flags())
	root.AddCommand(chat, a.runCommand(), a.sessionsCommand(), a.memoryCommand(), a.jobCommand(), a.serveCommand(), a.serviceCommand(), a.clientsCommand(),
		a.setupCommand(), a.loginCommand(), a.logoutCommand(), a.doctorCommand(), a.backupCommand(), a.relocateCommand(), a.mcpCommand(), a.skillCommand(),
		&cobra.Command{Use: core.RelayCommand, Hidden: true, DisableFlagParsing: true, RunE: func(_ *cobra.Command, args []string) error {
			return core.Relay(args)
		}},
		&cobra.Command{Use: "version", Short: "Print the version", Args: cobra.NoArgs, Run: func(c *cobra.Command, _ []string) {
			fmt.Fprintln(c.OutOrStdout(), a.version)
		}})
	return root
}

func (a *app) open() error {
	opened, err := core.Open(a.version, a.homeDir)
	if err == nil {
		a.App = opened
	}
	return err
}

// with wraps a command body with open and close.
func (a *app) with(fn func(*cobra.Command, []string) error) func(*cobra.Command, []string) error {
	return func(c *cobra.Command, args []string) error {
		if err := a.open(); err != nil {
			return err
		}
		defer func() { a.Close() }() // `serve` may have opened it anew
		return fn(c, args)
	}
}

// sessionFlags are shared by the commands that start or continue a session.
type sessionFlags struct {
	backend, model, dir, permissions, resume string
	yes, cont                                bool
}

func (f *sessionFlags) register(c *cobra.Command) {
	fl := c.Flags()
	fl.StringVarP(&f.backend, "backend", "b", "", "claude, codex, pi, or a configured name")
	fl.StringVarP(&f.model, "model", "m", "", "model, as the backend names it")
	fl.StringVarP(&f.dir, "dir", "C", "", "workspace (default: the current directory)")
	fl.StringVar(&f.permissions, "permissions", "", "approve-reads (ask about the rest), auto (the backend judges), approve-all or deny-all")
	fl.BoolVarP(&f.yes, "yes", "y", false, "approve every tool call (same as --permissions approve-all)")
	fl.StringVarP(&f.resume, "resume", "r", "", "continue the session with this id")
	fl.BoolVarP(&f.cont, "continue", "c", false, "continue the latest session of this workspace")
	c.MarkFlagsMutuallyExclusive("resume", "continue")
	c.MarkFlagsMutuallyExclusive("yes", "permissions")
}

func (a *app) checkBackend(name string) error {
	if name == "" {
		name = a.Config.DefaultBackend
	}
	return a.Backends.Available(name)
}

// workspace resolves -C. In the user's home directory itself the agent works in
// its own workspace instead, so that it does not roam through personal files.
func (a *app) workspace(dir string) (string, error) {
	if dir != "" {
		return home.CheckWorkspace(dir)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if user, err := os.UserHomeDir(); err == nil && cwd == user || cwd == "/" {
		cwd = a.Home.Workspace()
	}
	return home.CheckWorkspace(cwd)
}

// session finds or creates the session a command should use.
func (a *app) session(ctx context.Context, f sessionFlags, origin string) (store.Session, error) {
	if f.yes {
		f.permissions = home.ApproveAll
	}
	var s store.Session
	var err error
	switch {
	case f.resume != "":
		s, err = a.Store.Session(ctx, f.resume)
	case f.cont:
		s, err = a.latest(ctx, f.dir)
	default:
		if err := a.checkBackend(f.backend); err != nil {
			return s, err
		}
		dir, err := a.workspace(f.dir)
		if err != nil {
			return s, err
		}
		return a.NewSession(ctx, orchestration.Options{Workspace: dir, Backend: f.backend, Model: f.model, Permissions: f.permissions, Origin: origin})
	}
	if err != nil {
		return s, err
	}
	if f.permissions != "" {
		if _, _, err := home.SplitPermissions(f.permissions); err != nil {
			return s, err
		}
		s.Permissions = f.permissions
	}
	backend := s.Backend
	if f.backend != "" {
		backend = f.backend
	}
	if err := a.checkBackend(backend); err != nil {
		return s, err
	}
	if backend != s.Backend || f.model != "" {
		return a.SwitchBackend(ctx, s, backend, f.model)
	}
	return s, a.Store.UpdateSession(ctx, s)
}

func (a *app) latest(ctx context.Context, dir string) (store.Session, error) {
	dir, err := a.workspace(dir)
	if err != nil {
		return store.Session{}, err
	}
	list, err := a.Store.Sessions(ctx, 1000)
	if err != nil {
		return store.Session{}, err
	}
	for _, s := range list {
		if have, err := filepath.EvalSymlinks(a.Home.Expand(s.Workspace)); err == nil && have == dir && s.Origin != "job" {
			return s, nil
		}
	}
	return store.Session{}, fmt.Errorf("no earlier session in %s", dir)
}

func (a *app) runCommand() *cobra.Command {
	var f sessionFlags
	var asJSON bool
	c := &cobra.Command{
		Use:   "run [prompt]",
		Short: "Run one prompt and print the answer",
		Long:  "Run one prompt and print the answer. The prompt is read from standard input if it is not given.",
	}
	f.register(c)
	c.Flags().BoolVar(&asJSON, "json", false, "print session id and answer as JSON")
	c.RunE = a.with(func(c *cobra.Command, args []string) error {
		prompt := strings.Join(args, " ")
		if prompt == "" {
			data, err := io.ReadAll(c.InOrStdin())
			if err != nil {
				return err
			}
			prompt = string(data)
		}
		if strings.TrimSpace(prompt) == "" {
			return errors.New("the prompt is empty")
		}
		s, err := a.session(c.Context(), f, "run")
		if err != nil {
			return err
		}
		p := newPrinter(c.OutOrStdout(), c.ErrOrStderr())
		var m store.Message
		turn := func(ctx context.Context, o orchestration.TurnOptions) (err error) {
			m, err = a.Turn(ctx, s.ID, prompt, o)
			return err
		}
		switch {
		case asJSON:
			err = turn(c.Context(), orchestration.TurnOptions{})
		case canAsk():
			rl, rerr := readline.NewFromConfig(&readline.Config{})
			if rerr != nil {
				return rerr
			}
			defer rl.Close()
			err = (&approver{rl: rl, out: p}).watch(c.Context(), turn)
		default:
			err = turn(c.Context(), orchestration.TurnOptions{Emit: p.event})
		}
		p.end()
		if err != nil {
			return err
		}
		if asJSON {
			return printJSON(c, map[string]any{"session": s.ID, "backend": s.Backend, "status": m.Status, "text": m.Text})
		}
		return nil
	})
	return c
}

func (a *app) sessionsCommand() *cobra.Command {
	c := &cobra.Command{Use: "sessions", Aliases: []string{"session"}, Short: "List and manage sessions"}
	var limit int
	list := &cobra.Command{Use: "list", Short: "List recent sessions", Args: cobra.NoArgs, RunE: a.with(func(c *cobra.Command, _ []string) error {
		return a.printSessions(c.Context(), c.OutOrStdout(), limit)
	})}
	list.Flags().IntVarP(&limit, "limit", "n", 20, "number of sessions")
	c.AddCommand(list,
		&cobra.Command{Use: "show <id>", Short: "Print a session's messages", Args: cobra.ExactArgs(1), RunE: a.with(func(c *cobra.Command, args []string) error {
			s, err := a.Store.Session(c.Context(), args[0])
			if err != nil {
				return err
			}
			messages, err := a.Store.Messages(c.Context(), s.ID, 0)
			if err != nil {
				return err
			}
			out := c.OutOrStdout()
			fmt.Fprintf(out, "%s  %s\nworkspace: %s\nbackend: %s %s  permissions: %s\n", s.ID, s.Title, a.Home.Expand(s.Workspace), s.Backend, s.Model, s.Permissions)
			for _, m := range messages {
				fmt.Fprintf(out, "\n[%d] %s (%s, %s)\n%s\n", m.Seq, m.Role, m.Backend, m.Status, m.Text)
			}
			return nil
		})},
		&cobra.Command{Use: "rm <id>", Short: "Delete a session", Args: cobra.ExactArgs(1), RunE: a.with(func(c *cobra.Command, args []string) error {
			s, err := a.Store.Session(c.Context(), args[0])
			if err != nil {
				return err
			}
			return a.DeleteSession(c.Context(), s.ID)
		})})
	return c
}

func (a *app) printSessions(ctx context.Context, out io.Writer, limit int) error {
	list, err := a.Store.Sessions(ctx, limit)
	if err != nil {
		return err
	}
	w := table(out)
	fmt.Fprintln(w, "ID\tUPDATED\tBACKEND\tWORKSPACE\tTITLE")
	for _, s := range list {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", s.ID, stamp(s.UpdatedAt), s.Backend, s.Workspace, s.Title)
	}
	return w.Flush()
}

func (a *app) memoryCommand() *cobra.Command {
	c := &cobra.Command{Use: "memory", Short: "Search and edit long-term memory",
		Long: "Search and edit long-term memory. Entries are Markdown files under memory/ in the data root and may also be edited there."}
	var scope string
	c.PersistentFlags().StringVar(&scope, "scope", "", "global or a project name (default: all for reading, global for adding)")
	scopes := func() []string {
		if scope == "" {
			return nil
		}
		return []string{scope}
	}
	var kind string
	var pin bool
	add := &cobra.Command{Use: "add <text>", Short: "Remember something", Args: cobra.MinimumNArgs(1), RunE: a.with(func(c *cobra.Command, args []string) error {
		e, created, err := a.Memory.Add(memory.Entry{Scope: scope, Kind: kind, Pinned: pin, Source: memory.SourceUser, Text: strings.Join(args, " ")})
		if err != nil {
			return err
		}
		if !created {
			fmt.Fprint(c.OutOrStdout(), "already remembered: ")
		}
		printMemories(c.OutOrStdout(), e)
		return nil
	})}
	add.Flags().StringVar(&kind, "kind", "fact", strings.Join(memory.Kinds, ", "))
	add.Flags().BoolVar(&pin, "pin", false, "load at the start of every session")
	setPin := func(use, short string, value bool) *cobra.Command {
		return &cobra.Command{Use: use + " <id>", Short: short, Args: cobra.ExactArgs(1), RunE: a.with(func(c *cobra.Command, args []string) error {
			e, err := a.Memory.Update(args[0], nil, &value)
			if err == nil {
				printMemories(c.OutOrStdout(), e)
			}
			return err
		})}
	}
	c.AddCommand(add, setPin("pin", "Load an entry at the start of every session", true), setPin("unpin", "Load an entry only when relevant", false),
		&cobra.Command{Use: "list", Short: "List entries", Args: cobra.NoArgs, RunE: a.with(func(c *cobra.Command, _ []string) error {
			list, err := a.Memory.List(scopes()...)
			if err == nil {
				printMemories(c.OutOrStdout(), list...)
			}
			return err
		})},
		&cobra.Command{Use: "search <query>", Short: "Search entries", Args: cobra.MinimumNArgs(1), RunE: a.with(func(c *cobra.Command, args []string) error {
			hits, err := a.Memory.Search(c.Context(), strings.Join(args, " "), 20, scopes()...)
			for _, h := range hits {
				fmt.Fprintf(c.OutOrStdout(), "%.2f ", h.Score)
				printMemories(c.OutOrStdout(), h.Entry)
			}
			return err
		})},
		&cobra.Command{Use: "rm <id>", Short: "Move an entry to memory/.trash", Args: cobra.ExactArgs(1), RunE: a.with(func(c *cobra.Command, args []string) error {
			_, err := a.Memory.Remove(args[0])
			return err
		})},
		&cobra.Command{Use: "extract <session>", Short: "Extract memories from a session (calls a model)", Args: cobra.ExactArgs(1), RunE: a.with(func(c *cobra.Command, args []string) error {
			saved, err := a.Extract(c.Context(), args[0])
			printMemories(c.OutOrStdout(), saved...)
			if err == nil && len(saved) == 0 {
				fmt.Fprintln(c.OutOrStdout(), "nothing new worth remembering")
			}
			return err
		})})
	return c
}

func printMemories(out io.Writer, list ...memory.Entry) {
	for _, e := range list {
		pin := ""
		if e.Pinned {
			pin = ", pinned"
		}
		fmt.Fprintf(out, "[%s] (%s, %s%s) %s\n", e.ID, e.Kind, e.Scope, pin, strings.ReplaceAll(e.Text, "\n", "\n    "))
	}
}

func (a *app) loginCommand() *cobra.Command {
	var device bool
	c := &cobra.Command{
		Use:   "login <backend>",
		Short: "Give this agent a login of its own",
		Long: "Give this agent a login of its own. Your normal Claude Code and Codex are not affected.\n\n" +
			"claude  `claude setup-token` creates a token that is valid for a year. Paste it when asked, or pipe it in.\n" +
			"codex   Opens the browser; --device-auth shows a code to enter on any device instead.\n" +
			"pi      Opens interactively: type /login, then leave with Ctrl-D.",
		Args: cobra.ExactArgs(1),
	}
	c.Flags().BoolVar(&device, "device-auth", false, "codex: log in with a code, for a machine without a browser")
	c.RunE = a.with(func(c *cobra.Command, args []string) error {
		if a.Backends.PrintsToken(args[0]) && !term.IsTerminal(int(os.Stdin.Fd())) {
			token, err := io.ReadAll(io.LimitReader(os.Stdin, 4096))
			if err != nil {
				return err
			}
			return a.Backends.SaveToken(args[0], string(token))
		}
		cmd, err := a.Backends.Login(c.Context(), args[0], device)
		if err != nil {
			return err
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return err
		}
		if a.Backends.PrintsToken(args[0]) {
			token, err := readSecret("Paste the token here (it is not shown): ")
			if err != nil {
				return err
			}
			if err := a.Backends.SaveToken(args[0], token); err != nil {
				return err
			}
		}
		fmt.Fprintln(c.OutOrStdout(), args[0]+": "+a.Backends.LoginState(args[0]))
		return nil
	})
	return c
}

func (a *app) logoutCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "logout <backend>",
		Short: "Forget this agent's own login",
		Long:  "Forget this agent's own login. A Claude token stays valid until it is revoked in the settings on claude.ai.",
		Args:  cobra.ExactArgs(1),
		RunE: a.with(func(c *cobra.Command, args []string) error {
			return a.Backends.Logout(c.Context(), args[0])
		}),
	}
}

func readSecret(prompt string) (string, error) {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return "", errors.New("this needs a terminal")
	}
	fmt.Fprint(os.Stderr, prompt)
	data, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stderr)
	return string(data), err
}

func (a *app) setupCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "setup [backend...]",
		Short: "Install ACPX and backend adapters into the data root",
		Long: "Install ACPX and the adapters of the given backends (default: claude and codex) into the data root.\n" +
			"Nothing outside the data root changes. Node.js is downloaded there if none is installed.",
		ValidArgs: core.Installable,
		RunE: a.with(func(c *cobra.Command, args []string) error {
			if len(args) == 0 {
				args = []string{"claude", "codex"}
			}
			if slices.Contains(args, "none") { // only Node.js and ACPX, for custom agents
				args = nil
			}
			return a.Setup(c.Context(), args, c.OutOrStdout())
		}),
	}
}

func (a *app) relocateCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "relocate <old-prefix> <new-prefix>",
		Short: "Point sessions and jobs at workspaces that have moved",
		Args:  cobra.ExactArgs(2),
		RunE: a.with(func(c *cobra.Command, args []string) error {
			clean := func(p string) string { return a.Home.Portable(filepath.Clean(a.Home.Expand(p))) }
			n, err := a.Store.Relocate(c.Context(), clean(args[0]), clean(args[1]))
			if err == nil {
				fmt.Fprintf(c.OutOrStdout(), "%d sessions and jobs updated\n", n)
			}
			return err
		}),
	}
}

func (a *app) mcpCommand() *cobra.Command {
	c := &cobra.Command{Use: core.ToolsCommand[0], Short: "Show the tool servers that every backend gets",
		Long: "Show the tool servers that every backend gets. They are configured under [mcp.<name>] in config.toml."}
	c.AddCommand(
		&cobra.Command{Use: "list", Short: "Connect to the configured servers and list their tools", Args: cobra.NoArgs, RunE: a.with(func(c *cobra.Command, _ []string) error {
			out := c.OutOrStdout()
			list := mcp.Check(c.Context(), a.Home, a.Config)
			if len(list) == 0 {
				fmt.Fprintf(out, "none; add [mcp.<name>] to %s\n", a.Home.ConfigFile())
			}
			for _, s := range list {
				fmt.Fprintf(out, "%s  %s\n", s.Name, s.Target)
				if s.Err != nil {
					fmt.Fprintf(out, "  ✗ %v\n", s.Err)
					continue
				}
				for _, tool := range s.Tools {
					how := "asks"
					if slices.Contains(s.Approve, tool) {
						how = "approved"
					}
					fmt.Fprintf(out, "  %s (%s)\n", tool, how)
				}
				for _, tool := range s.Unknown() {
					fmt.Fprintf(out, "  ✗ approve: there is no tool %q\n", tool)
				}
			}
			return nil
		})},
		&cobra.Command{Use: core.ToolsCommand[1] + " <name>", Short: "Serve a server's tools to a backend on standard input and output", Hidden: true, Args: cobra.ExactArgs(1),
			RunE: a.with(func(c *cobra.Command, args []string) error { return a.ServeTools(c.Context(), args[0]) })})
	return c
}

func (a *app) skillCommand() *cobra.Command {
	c := &cobra.Command{Use: "skill", Aliases: []string{"skills"}, Short: "Show the skills that every backend gets",
		Long: "Show the skills that every backend gets: the agent's own, in skills/ in the data root, and those in .agents/skills\nand .claude/skills of projects that you trust. A skill is a directory with a SKILL.md, see https://agentskills.io."}
	show := func(out io.Writer, list skill.Catalog) {
		for _, s := range list.Skills {
			fmt.Fprintf(out, "%s  %s\n  %s\n", s.Name, a.Home.Portable(s.Path), s.Description)
		}
		for _, l := range list.LeftOut {
			fmt.Fprintf(out, "✗ %s: %v\n", a.Home.Portable(l.Path), l.Err)
		}
		for _, dir := range list.Untrusted {
			fmt.Fprintf(out, "- %s: not used, the project is not trusted (amai-agent skill trust)\n", a.Home.Portable(dir))
		}
	}
	c.AddCommand(
		&cobra.Command{Use: "list", Short: "List the skills for the current directory", Args: cobra.NoArgs, RunE: a.with(func(c *cobra.Command, _ []string) error {
			dir, err := a.workspace("")
			if err != nil {
				return err
			}
			list := skill.Find(a.Home, a.Config, dir)
			show(c.OutOrStdout(), list)
			if len(list.Skills) == 0 {
				fmt.Fprintf(c.OutOrStdout(), "none; put directories with a SKILL.md into %s\n", a.Home.SkillsDir())
			}
			return nil
		})},
		&cobra.Command{Use: "trust [dir]", Short: "Use the skills of a project (default: the current one)", Args: cobra.MaximumNArgs(1),
			Long: "Use the skills of a project. Its skills are instructions that the agent follows, so only trust what you would run.\nA running service notices after a restart. To take it back, remove the project from trusted_projects in config.toml.",
			RunE: a.with(func(c *cobra.Command, args []string) error {
				dir, err := a.workspace(strings.Join(args, ""))
				if err != nil {
					return err
				}
				if a.Home.Trusted(a.Config, dir) == "" {
					root := home.ProjectRoot(dir)
					a.Config.TrustedProjects = append(a.Config.TrustedProjects, a.Home.Portable(root))
					if err := a.Home.EditConfig(map[string]any{"trusted_projects": a.Config.TrustedProjects}); err != nil {
						return err
					}
				}
				fmt.Fprintln(c.OutOrStdout(), "trusted: "+a.Home.Trusted(a.Config, dir))
				show(c.OutOrStdout(), skill.Find(a.Home, a.Config, dir))
				return nil
			})})
	return c
}

func table(out io.Writer) *tabwriter.Writer { return tabwriter.NewWriter(out, 0, 4, 2, ' ', 0) }

func stamp(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04")
}

func printJSON(c *cobra.Command, v any) error {
	enc := json.NewEncoder(c.OutOrStdout())
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
