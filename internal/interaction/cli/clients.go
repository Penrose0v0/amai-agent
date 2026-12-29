package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"amai-agent/internal/interaction/server"
)

// machineName is what people call this computer.
func machineName() string {
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("/usr/sbin/scutil", "--get", "ComputerName").Output(); err == nil && len(out) > 1 {
			return strings.TrimSpace(string(out))
		}
	}
	name, err := os.Hostname()
	if err != nil {
		return "this machine"
	}
	return name
}

// showCode shows the code of a client that wants to be paired in a dialog of
// macOS, for the background service. `clients pair` shows it in a terminal.
func showCode(ctx context.Context, name, code string) (refused bool) {
	// The texts are arguments: nothing a client calls itself is ever a script.
	const script = `on run argv
	tell me to activate
	display dialog (item 1 of argv) with title "Amai Agent" buttons {"Refuse", "OK"} default button "OK" cancel button "Refuse" with icon note giving up after 300
end run`
	text := fmt.Sprintf("“%s” wants to use the agent on this Mac.\n\nIf that is you, enter this code there:\n\n%s\n\nWith it, that device can have the agent read files and run commands here.", name, code)
	out, _ := exec.CommandContext(ctx, "/usr/bin/osascript", "-e", script, text).CombinedOutput()
	return bytes.Contains(out, []byte("(-128)")) // cancelled by the user; any other failure only means that nothing was shown
}

func (a *app) clientsCommand() *cobra.Command {
	c := &cobra.Command{Use: "clients", Aliases: []string{"client"}, Short: "Manage access from other devices",
		Long: "Manage access from other devices. Set `remote` under [server] in config.toml to let them connect at all.\n" +
			"A client asks for access itself, such as the Amai app; its user then enters the code that is shown here."}
	c.AddCommand(
		&cobra.Command{Use: "list", Short: "List the clients that have access", Args: cobra.NoArgs, RunE: a.with(func(c *cobra.Command, _ []string) error {
			list, err := server.Clients{Home: a.Home}.List()
			if err != nil {
				return err
			}
			w := table(c.OutOrStdout())
			fmt.Fprintln(w, "ID\tNAME\tSINCE")
			for _, v := range list {
				fmt.Fprintf(w, "%s\t%s\t%s\n", v.ID, v.Name, stamp(v.CreatedAt))
			}
			return w.Flush()
		})},
		&cobra.Command{Use: "rm <id>", Short: "End a client's access", Args: cobra.ExactArgs(1), RunE: a.with(func(_ *cobra.Command, args []string) error {
			return server.Clients{Home: a.Home}.Remove(args[0])
		})},
		&cobra.Command{Use: "pair", Short: "Show the codes of clients that ask for access, for a machine without a screen", Args: cobra.NoArgs, RunE: a.with(func(c *cobra.Command, _ []string) error {
			if a.Config.Server.Remote == "" {
				return errors.New("other devices cannot connect: set `remote` under [server] in config.toml")
			}
			token, err := server.Token(a.Home)
			if err != nil {
				return err
			}
			fmt.Fprintln(c.OutOrStdout(), "waiting for a client to ask (Ctrl-C to stop)")
			shown := map[string]bool{}
			for {
				open, err := pairingRequests(c.Context(), a.Config.Server.Listen, token)
				if err != nil {
					return fmt.Errorf("is `amai-agent serve` running? %w", err)
				}
				for _, r := range open {
					if !shown[r.ID] {
						shown[r.ID] = true
						fmt.Fprintf(c.OutOrStdout(), "%q wants access. If that is you, enter this code there: %s\n", r.Name, r.Code)
					}
				}
				select {
				case <-c.Context().Done():
					return nil
				case <-time.After(time.Second):
				}
			}
		})})
	return c
}

func pairingRequests(ctx context.Context, address, token string) ([]server.PairingRequest, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/v1/pairing", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New(resp.Status)
	}
	var out []server.PairingRequest
	return out, json.NewDecoder(resp.Body).Decode(&out)
}
