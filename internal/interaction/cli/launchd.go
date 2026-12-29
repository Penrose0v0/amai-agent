package cli

import (
	"encoding/xml"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"amai-agent/internal/app/home"
)

// launchAgent is `serve` for one data root as a launchd service of this user.
type launchAgent struct {
	label, plist, log string
	home              home.Home
}

func newLaunchAgent(h home.Home) (launchAgent, error) {
	if runtime.GOOS != "darwin" {
		return launchAgent{}, errors.New("this command only knows launchd on macOS; docs/deployment.md has a systemd unit")
	}
	user, err := os.UserHomeDir()
	if err != nil {
		return launchAgent{}, err
	}
	s := launchAgent{label: "com.amai.agent", home: h, log: filepath.Join(h.RunDir(), "serve.log")}
	if h.Root != filepath.Join(user, ".amai-agent") {
		s.label += fmt.Sprintf(".%08x", crc32.ChecksumIEEE([]byte(h.Root)))
	}
	s.plist = filepath.Join(user, "Library", "LaunchAgents", s.label+".plist")
	return s, nil
}

func (s launchAgent) definition(program, path string) []byte {
	x := func(text string) string {
		var b strings.Builder
		_ = xml.EscapeText(&b, []byte(text))
		return b.String()
	}
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key>
  <array><string>%s</string><string>--home</string><string>%s</string><string>serve</string></array>
  <key>EnvironmentVariables</key><dict><key>PATH</key><string>%s</string></dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, x(s.label), x(program), x(s.home.Root), x(path), x(s.log))
}

func launchctl(args ...string) (string, error) {
	out, err := exec.Command("launchctl", args...).CombinedOutput()
	if err != nil {
		err = fmt.Errorf("launchctl %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), err
}

func domain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

func (s launchAgent) loaded() bool {
	_, err := launchctl("print", domain()+"/"+s.label)
	return err == nil
}

// stop returns once the service has ended, for which launchd allows it 20 s.
func (s launchAgent) stop() error {
	if !s.loaded() {
		return nil
	}
	if _, err := launchctl("bootout", domain()+"/"+s.label); err != nil && s.loaded() {
		return err
	}
	for range 100 {
		if !s.loaded() {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return errors.New("the service does not stop")
}

func (a *app) serviceCommand() *cobra.Command {
	c := &cobra.Command{Use: "service", Short: "Keep `serve` running in the background (macOS)",
		Long: "Keep `serve` running in the background, from login on. It needs no administrator rights."}
	c.AddCommand(
		&cobra.Command{Use: "install", Short: "Install and start the service; run it again after an upgrade", Args: cobra.NoArgs, RunE: a.with(func(c *cobra.Command, _ []string) error {
			s, err := newLaunchAgent(a.Home)
			if err != nil {
				return err
			}
			program, err := os.Executable()
			if err != nil {
				return err
			}
			if err := s.stop(); err != nil {
				return err
			}
			unlock, err := a.lockService()
			if err != nil {
				return fmt.Errorf("%w outside of the service; stop it first", err)
			}
			_ = unlock()
			if err := os.MkdirAll(filepath.Dir(s.plist), 0o755); err != nil {
				return err
			}
			// Backends run commands, which should find the same programs as here.
			if err := home.WriteFile(s.plist, s.definition(program, os.Getenv("PATH")), 0o644); err != nil {
				return err
			}
			if _, err := launchctl("bootstrap", domain(), s.plist); err != nil {
				return err
			}
			for range 40 {
				unlock, err := a.lockService()
				if err != nil { // the service has it
					fmt.Fprintf(c.OutOrStdout(), "%s runs %s\nlog: %s\n", s.label, program, s.log)
					return nil
				}
				_ = unlock()
				time.Sleep(250 * time.Millisecond)
			}
			return fmt.Errorf("installed, but it does not start; look into %s. macOS holds up programs in Desktop, Documents and Downloads until you allow them access: install amai-agent elsewhere", s.log)
		})},
		&cobra.Command{Use: "uninstall", Short: "Stop and remove the service; the data root is kept", Args: cobra.NoArgs, RunE: a.with(func(c *cobra.Command, _ []string) error {
			s, err := newLaunchAgent(a.Home)
			if err != nil {
				return err
			}
			if err := s.stop(); err != nil {
				return err
			}
			return ignoreMissing(os.Remove(s.plist))
		})},
		&cobra.Command{Use: "status", Short: "Show whether the service is running", Args: cobra.NoArgs, RunE: a.with(func(c *cobra.Command, _ []string) error {
			s, err := newLaunchAgent(a.Home)
			if err != nil {
				return err
			}
			out, err := launchctl("print", domain()+"/"+s.label)
			if err != nil {
				return errors.New("the service is not installed")
			}
			fmt.Fprintln(c.OutOrStdout(), s.label)
			for _, m := range regexp.MustCompile(`(?m)^\t((?:state|program|pid|runs|last exit code|last terminating signal) = .*)$`).FindAllStringSubmatch(out, -1) {
				fmt.Fprintln(c.OutOrStdout(), "  "+m[1])
			}
			return nil
		})})
	return c
}

func ignoreMissing(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
