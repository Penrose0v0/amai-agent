package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/spf13/cobra"

	"amai-agent/internal/app/backup"
	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/acpx"
	"amai-agent/internal/execution/capability/mcp"
	"amai-agent/internal/execution/state/store"
	"amai-agent/internal/interaction/server"
	"amai-agent/internal/orchestration"
	"amai-agent/internal/orchestration/scheduler"
)

func (a *app) scheduler() *scheduler.Scheduler {
	return &scheduler.Scheduler{Home: a.Home, Store: a.Store, Run: a.runJob}
}

func (a *app) runJob(ctx context.Context, j store.Job) (string, string, error) {
	id := j.SessionID
	if id == "" {
		s, err := a.NewSession(ctx, orchestration.Options{Workspace: j.Workspace, Backend: j.Backend, Model: j.Model, Permissions: j.Permissions, Origin: "job"})
		if err != nil {
			return "", "", err
		}
		id = s.ID
	}
	// The job's own permissions apply even when it continues a session in which
	// somebody allowed more, and nobody is there to ask.
	var refused []string
	m, err := a.Turn(ctx, id, j.Prompt, orchestration.TurnOptions{Permissions: j.Permissions, Emit: func(e execution.Event) {
		if e.Type == execution.EventDenied {
			refused = append(refused, e.Text)
		}
	}})
	if err == nil && m.Status != store.Complete {
		err = errors.New("the turn was interrupted")
	}
	text := m.Text
	if len(refused) > 0 {
		text = fmt.Sprintf("[refused: %s] %s", strings.Join(refused, "; "), text)
	}
	return id, text, err
}

// lockService makes sure that `serve` is not running for this data root.
func (a *app) lockService() (unlock func() error, err error) {
	lock := flock.New(filepath.Join(a.Home.RunDir(), "serve.lock"))
	if ok, err := lock.TryLock(); err != nil {
		return nil, err
	} else if !ok {
		return nil, errors.New("`serve` is running for this data root")
	}
	return lock.Unlock, nil
}

func (a *app) serveCommand() *cobra.Command {
	var listen string
	c := &cobra.Command{
		Use:   "serve",
		Short: "Run scheduled jobs and the HTTP/WebSocket API",
		Args:  cobra.NoArgs,
	}
	c.Flags().StringVar(&listen, "listen", "", `address of the API on this machine, or "off" (default from config)`)
	c.RunE = a.with(func(c *cobra.Command, _ []string) error {
		unlock, err := a.lockService()
		if err != nil {
			return err
		}
		defer unlock()
		for {
			err := a.serve(c.Context(), listen)
			if !errors.Is(err, server.ErrRestart) {
				slog.Info("stopped")
				return err
			}
			slog.Info("starting over with new settings")
			a.close()
			if err := a.open(); err != nil {
				return err
			}
		}
	})
	return c
}

// listenWhenThere waits until address belongs to this machine: when that starts,
// a VPN comes up later than the service.
func listenWhenThere(ctx context.Context, address string, every time.Duration) net.Listener {
	for logged := false; ; logged = true {
		ln, err := net.Listen("tcp", address)
		if err == nil {
			slog.Info("listening for paired clients", "remote", ln.Addr().String())
			return ln
		}
		if !logged {
			slog.Error("not reachable from other devices yet", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(every):
		}
	}
}

// serve runs jobs and answers clients until ctx ends or the settings change.
func (a *app) serve(ctx context.Context, listen string) error {
	if listen == "" {
		listen = a.Config.Server.Listen
	}
	if err := home.CheckListen(listen); err != nil {
		return err
	}
	var local net.Listener
	var remote func(context.Context) net.Listener
	var err error
	if listen != "off" {
		if local, err = net.Listen("tcp", listen); err != nil {
			return err
		}
		slog.Info("api listening", "address", local.Addr().String(), "token_file", filepath.Join(a.Home.CredentialsDir(), "api-token"))
	}
	if address := a.Config.Server.Remote; address != "" {
		remote = func(ctx context.Context) net.Listener { return listenWhenThere(ctx, address, 5*time.Second) }
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	if local != nil || remote != nil {
		srv := &server.Server{Agent: a.Agent, Backends: a.layer, Version: a.version, Machine: machineName()}
		if s, err := newLaunchAgent(a.Home); err == nil && os.Getenv("XPC_SERVICE_NAME") == s.label {
			srv.ShowCode = showCode
		}
		wg.Go(func() {
			if err := srv.Serve(ctx, local, remote); err != nil {
				cancel(err)
			}
		})
	}
	slog.Info("scheduler running", "home", a.Home.Root)
	err = a.scheduler().Serve(ctx)
	wg.Wait()
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
		err = errors.Join(err, cause)
	}
	return err
}

func (a *app) jobCommand() *cobra.Command {
	c := &cobra.Command{Use: "job", Aliases: []string{"jobs"}, Short: "Manage scheduled jobs (run by `amai-agent serve`)"}

	var j store.Job
	var dir string
	var yes bool
	var allow []string
	add := &cobra.Command{
		Use:   "add <name> <prompt>",
		Short: "Schedule a prompt",
		Example: `  amai-agent job add news "Summarise today's Go news" --schedule "30 8 * * 1-5" --allow fetch
  amai-agent job add check "Check the build" --schedule "every 2h" -C ~/code/app
  amai-agent job add remind "Remind me to renew the domain" --schedule "at 2027-01-10 09:00"`,
		Args: cobra.ExactArgs(2),
	}
	fl := add.Flags()
	fl.StringVarP(&j.Schedule, "schedule", "s", "", `cron expression, @daily, "every 2h" or "at 2027-01-10 09:00"`)
	fl.StringVar(&j.Timezone, "timezone", "", "IANA time zone (default: this machine's)")
	fl.StringVarP(&j.Backend, "backend", "b", "", "backend (default from config)")
	fl.StringVarP(&j.Model, "model", "m", "", "model")
	fl.StringVarP(&dir, "dir", "C", "", "workspace (default: the agent's own)")
	fl.StringVar(&j.SessionID, "session", "", "continue this session on every run instead of starting a new one")
	fl.BoolVarP(&yes, "yes", "y", false, "allow everything; nobody is there to ask")
	fl.StringSliceVar(&allow, "allow", nil, "kinds of action to allow besides reading: "+strings.Join(home.ActionKinds, ", "))
	add.MarkFlagsMutuallyExclusive("yes", "allow")
	_ = add.MarkFlagRequired("schedule")
	add.RunE = a.with(func(c *cobra.Command, args []string) error {
		ctx := c.Context()
		j.ID, j.Name, j.Prompt, j.Enabled = home.NewID(), args[0], args[1], true
		if j.Timezone == "" {
			j.Timezone = localZone()
		}
		var err error
		if j.NextRun, err = scheduler.Next(j.Schedule, j.Timezone, time.Now()); err != nil {
			return err
		}
		if j.NextRun.IsZero() {
			return errors.New("that time has already passed")
		}
		if j.Backend == "" {
			j.Backend = a.Config.DefaultBackend
		}
		if err := a.checkBackend(j.Backend); err != nil {
			return err
		}
		if dir == "" {
			dir = a.Home.Workspace()
		}
		if dir, err = home.CheckWorkspace(dir); err != nil {
			return err
		}
		j.Workspace = a.Home.Portable(dir)
		// Not the configured default: that is for sessions with a person present.
		j.Permissions = strings.Join(append([]string{home.ApproveReads}, allow...), "+")
		if yes {
			j.Permissions = home.ApproveAll
		}
		if _, _, err := home.SplitPermissions(j.Permissions); err != nil {
			return err
		}
		if j.SessionID != "" {
			s, err := a.Store.Session(ctx, j.SessionID)
			if err != nil {
				return err
			}
			j.SessionID = s.ID
		}
		if err := a.Store.CreateJob(ctx, j); err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return fmt.Errorf("there is already a job named %q", j.Name)
			}
			return err
		}
		fmt.Fprintf(c.OutOrStdout(), "%s will next run at %s, if `amai-agent serve` is running\n", j.Name, stamp(j.NextRun))
		return nil
	})

	one := func(use, short string, fn func(*cobra.Command, store.Job) error) *cobra.Command {
		return &cobra.Command{Use: use + " <name>", Short: short, Args: cobra.ExactArgs(1), RunE: a.with(func(c *cobra.Command, args []string) error {
			job, err := a.Store.Job(c.Context(), args[0])
			if err != nil {
				return err
			}
			return fn(c, job)
		})}
	}
	c.AddCommand(add,
		&cobra.Command{Use: "list", Short: "List jobs", Args: cobra.NoArgs, RunE: a.with(func(c *cobra.Command, _ []string) error {
			jobs, err := a.Store.Jobs(c.Context())
			if err != nil {
				return err
			}
			w := table(c.OutOrStdout())
			fmt.Fprintln(w, "NAME\tSCHEDULE\tNEXT RUN\tPERMISSIONS\tFAILURES\tPROMPT")
			for _, j := range jobs {
				next := stamp(j.NextRun)
				if !j.Enabled {
					next = "paused"
				}
				fmt.Fprintf(w, "%s\t%s (%s)\t%s\t%s\t%d\t%.50q\n", j.Name, j.Schedule, j.Timezone, next, j.Permissions, j.Failures, j.Prompt)
			}
			return w.Flush()
		})},
		one("runs", "Show a job's recent runs", func(c *cobra.Command, j store.Job) error {
			runs, err := a.Store.Runs(c.Context(), j.ID, 20)
			if err != nil {
				return err
			}
			w := table(c.OutOrStdout())
			fmt.Fprintln(w, "STARTED\tTOOK\tSTATUS\tSESSION\tRESULT")
			for _, r := range runs {
				took := "-"
				if !r.FinishedAt.IsZero() {
					took = r.FinishedAt.Sub(r.StartedAt).String()
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%.80q\n", stamp(r.StartedAt), took, r.Status, r.SessionID, r.Detail)
			}
			return w.Flush()
		}),
		one("run", "Run a job now", func(c *cobra.Command, j store.Job) error {
			run, err := a.scheduler().RunNow(c.Context(), j)
			if err != nil {
				return err
			}
			if run.Status != store.RunOK {
				return fmt.Errorf("job %s: %s", run.Status, run.Detail)
			}
			fmt.Fprintln(c.OutOrStdout(), run.Detail)
			return nil
		}),
		one("pause", "Stop running a job", func(c *cobra.Command, j store.Job) error {
			return a.Store.SetJobEnabled(c.Context(), j.ID, false, time.Time{})
		}),
		one("resume", "Run a paused job again", func(c *cobra.Command, j store.Job) error {
			next, err := scheduler.Next(j.Schedule, j.Timezone, time.Now())
			if err != nil {
				return err
			}
			if next.IsZero() {
				return errors.New("its time has already passed")
			}
			return a.Store.SetJobEnabled(c.Context(), j.ID, true, next)
		}),
		one("rm", "Delete a job and its history", func(c *cobra.Command, j store.Job) error {
			return a.Store.DeleteJob(c.Context(), j.ID)
		}))
	return c
}

// localZone returns the machine's IANA zone name, so that a job keeps its
// meaning when the data root moves to a machine in another zone.
func localZone() string {
	if name := time.Local.String(); name != "Local" {
		return name
	}
	if target, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
		if _, name, ok := strings.Cut(target, "zoneinfo/"); ok {
			if _, err := time.LoadLocation(name); err == nil {
				return name
			}
		}
	}
	return "Local"
}

func (a *app) backupCommand() *cobra.Command {
	c := &cobra.Command{Use: "backup", Short: "Back up, verify and restore the data root",
		Long: "Back up, verify and restore the data root. Backups contain configuration, memory, sessions, jobs, skills and\n" +
			"the agent's own workspace, but no installed runtimes or vendor sessions.\n\n" +
			"An ordinary backup is not encrypted and never contains a login. With --with-credentials the archive is encrypted\n" +
			"with a passphrase (age format) and contains the logins made with `amai-agent login`, to move the agent to another machine."}
	var out, passphraseFile string
	var logins bool
	c.PersistentFlags().StringVar(&passphraseFile, "passphrase-file", "", "read the passphrase of an encrypted archive from this file instead of asking")
	open := func(archive string) (string, error) {
		if encrypted, err := backup.Encrypted(archive); err != nil || !encrypted {
			return "", err
		}
		return passphrase(passphraseFile, false)
	}
	create := &cobra.Command{Use: "create", Short: "Write a backup archive", Args: cobra.NoArgs, RunE: a.with(func(c *cobra.Command, _ []string) error {
		if out == "" {
			out = "amai-agent-" + time.Now().Format("20060102-150405") + ".tar.gz"
			if logins {
				out += ".age"
			}
		}
		secret := ""
		if logins {
			unlock, err := a.lockService()
			if err != nil {
				return fmt.Errorf("%w; stop it first, so that nothing uses the logins while they are moved", err)
			}
			defer unlock()
			if secret, err = passphrase(passphraseFile, true); err != nil {
				return err
			}
		}
		m, err := backup.Create(c.Context(), a.Home, a.Store, a.version, out, secret)
		if err != nil {
			return err
		}
		fmt.Fprintf(c.OutOrStdout(), "%s: %d files\n", out, len(m.Files))
		for _, p := range m.Skipped {
			fmt.Fprintf(c.ErrOrStderr(), "skipped (not a regular file): %s\n", p)
		}
		for _, name := range m.Logins() {
			switch name {
			case acpx.ClaudeToken:
				fmt.Fprintln(c.OutOrStdout(), "encrypted, with the login of claude, which also keeps working here")
			case acpx.CodexLogin:
				fmt.Fprintln(c.OutOrStdout(), "encrypted, with the login of codex, which was removed here: only one machine can use it")
			}
		}
		return nil
	})}
	create.Flags().StringVarP(&out, "output", "o", "", "archive to write (default: a dated file here)")
	create.Flags().BoolVar(&logins, "with-credentials", false, "encrypt the archive and move this agent's logins into it")
	c.AddCommand(create,
		&cobra.Command{Use: "verify <archive>", Short: "Check an archive completely", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
			secret, err := open(args[0])
			if err != nil {
				return err
			}
			m, err := backup.Verify(c.Context(), args[0], secret)
			if err == nil {
				fmt.Fprintf(c.OutOrStdout(), "ok: %d files, made on %s at %s\n", len(m.Files), m.Platform, stamp(m.CreatedAt))
			}
			return err
		}},
		&cobra.Command{Use: "restore <archive>", Short: "Restore into a new data root (see --home)", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, args []string) error {
			h, err := home.Resolve(a.homeDir)
			if err != nil {
				return err
			}
			secret, err := open(args[0])
			if err != nil {
				return err
			}
			m, paused, err := backup.Restore(c.Context(), args[0], secret, h)
			if err != nil {
				return err
			}
			w := c.OutOrStdout()
			fmt.Fprintf(w, "restored %d files to %s\n", len(m.Files), h.Root)
			if paused > 0 {
				fmt.Fprintf(w, "%d jobs are paused so that they do not run on two machines; `amai-agent job resume <name>` starts them here\n", paused)
			}
			if n := m.Logins(); len(n) > 0 {
				fmt.Fprintln(w, "logins were restored; do not restore this archive anywhere else, and delete it once everything works")
			}
			fmt.Fprintln(w, "next: `amai-agent setup`, then `amai-agent doctor`, which shows what still needs a login")
			return nil
		}})
	return c
}

// passphrase reads the passphrase of an archive, twice if it is a new one.
func passphrase(file string, create bool) (string, error) {
	var secret string
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		secret = strings.TrimRight(string(data), "\r\n")
	} else {
		var err error
		if secret, err = readSecret("Passphrase: "); err != nil {
			return "", err
		}
		if create {
			if again, err := readSecret("Again: "); err != nil {
				return "", err
			} else if again != secret {
				return "", errors.New("the passphrases differ")
			}
		}
	}
	if create && len(secret) < 12 {
		return "", errors.New("use a passphrase of at least 12 characters")
	}
	return secret, nil
}

func (a *app) doctorCommand() *cobra.Command {
	return &cobra.Command{Use: "doctor", Short: "Check this installation without calling a model", Args: cobra.NoArgs, RunE: a.with(func(c *cobra.Command, _ []string) error {
		w := c.OutOrStdout()
		problems := 0
		report := func(name string, err error, detail string) {
			if err != nil {
				problems++
				fmt.Fprintf(w, "✗ %-10s %v\n", name, err)
				return
			}
			fmt.Fprintf(w, "✓ %-10s %s\n", name, detail)
		}
		report("home", nil, a.Home.Root)
		entries, err := a.Memory.List()
		if err == nil {
			_, err = a.Memory.Search(c.Context(), "doctor", 1)
		}
		report("memory", err, fmt.Sprintf("%d entries", len(entries)))
		names := acpx.Backends
		for name := range a.Config.Backends {
			if len(a.Config.Backends[name].Argv) > 0 {
				names = append(names[:len(names):len(names)], name)
			}
		}
		for _, name := range names {
			if err := a.layer.Available(name); err != nil && name != a.Config.DefaultBackend {
				fmt.Fprintf(w, "- %-10s not installed (amai-agent setup %s)\n", name, name)
				continue
			} else {
				report(name, err, a.layer.LoginState(name))
			}
		}
		sessions, err := a.Store.Sessions(c.Context(), 100000)
		report("sessions", err, fmt.Sprintf("%d", len(sessions)))
		missing := map[string]bool{}
		for _, s := range sessions {
			if _, err := home.CheckWorkspace(a.Home.Expand(s.Workspace)); err != nil && !missing[s.Workspace] {
				missing[s.Workspace] = true
				report("workspace", err, "")
			}
		}
		if up, err := mcp.Configured(a.Home, a.Config.Amai); err != nil {
			report("amai", err, "")
		} else if up != nil {
			tools, err := up.Probe(c.Context())
			if err != nil {
				fmt.Fprintf(w, "- %-10s offline, the agent works without it: %v\n", "amai", err)
			} else {
				report("amai", nil, strings.Join(tools, ", "))
			}
		}
		if problems > 0 {
			return fmt.Errorf("%d problems found", problems)
		}
		return nil
	})}
}
