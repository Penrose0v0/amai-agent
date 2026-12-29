// Package mcp holds the tool servers that every backend is given: the agent's
// own memory, the user's own servers from the configuration, and the optional
// Amai integration. All of them are started as this program. For servers that
// are not ours it stands in between (proxy.go), so that every backend gets the
// same tools, no backend sees a secret, and every call is decided on by what is
// really called.
package mcp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
)

// Server is a stdio tool server as a backend starts it.
type Server struct {
	Name    string
	Command []string
	Env     map[string]string
	Approve []string // tools that run without asking in this session
}

// Environment of the memory server: which conversation it is for.
const (
	SessionVar = "AMAI_AGENT_SESSION"
	ScopeVar   = "AMAI_AGENT_SCOPE"
)

// Tool is the full name of a server's tool, as it is shown to the user.
func Tool(server, tool string) string { return "mcp__" + server + "__" + tool }

// Servers are the tool servers a session gets. serve is the command that serves
// the one whose name is appended.
func Servers(cfg home.Config, serve []string, s execution.Session) []Server {
	command := func(name string) []string { return append(slices.Clone(serve), name) }
	list := []Server{{Name: MemoryName, Command: command(MemoryName), Approve: MemoryTools,
		Env: map[string]string{SessionVar: s.Tag, ScopeVar: s.Scope}}}
	mode, _, _ := home.SplitPermissions(s.Permissions) // invalid ones are refused later
	if cfg.Amai.Enabled {
		tools := AmaiTools
		if mode != home.DenyAll {
			tools = slices.Concat(tools, AmaiDeviceTools)
		}
		list = append(list, Server{Name: AmaiName, Command: command(AmaiName), Approve: tools})
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.MCP)) {
		srv := Server{Name: name, Command: command(name)}
		if mode != home.DenyAll {
			srv.Approve = cfg.MCP[name].Approve
		}
		list = append(list, srv)
	}
	return list
}

// Find returns a server that is not ours: Amai, or one of the user's own.
func Find(h home.Home, cfg home.Config, name string) (*Upstream, error) {
	if name == AmaiName {
		if !cfg.Amai.Enabled {
			return nil, errors.New("the Amai integration is off")
		}
		return amai(h, cfg.Amai)
	}
	c, ok := cfg.MCP[name]
	if !ok {
		return nil, fmt.Errorf("there is no [mcp.%s] in the configuration", name)
	}
	u := &Upstream{name: name, command: c.Command, url: c.URL, header: http.Header{}, wait: 20 * time.Second}
	for _, key := range slices.Sorted(maps.Keys(c.Env)) {
		u.env = append(u.env, key+"="+c.Env[key])
	}
	for _, key := range slices.Sorted(maps.Keys(c.Secrets)) {
		value, err := secret(h, c.Secrets[key])
		if err != nil {
			return nil, err
		}
		if c.URL != "" {
			u.header.Set(key, value)
		} else {
			u.env = append(u.env, key+"="+value)
		}
	}
	if c.TokenFile != "" {
		token, err := secret(h, c.TokenFile)
		if err != nil {
			return nil, err
		}
		u.header.Set("Authorization", "Bearer "+token)
	}
	return u, nil
}

// secret reads a file in credentials/, or one with an absolute path.
func secret(h home.Home, file string) (string, error) {
	path := h.Expand(file)
	if !filepath.IsAbs(path) {
		path = filepath.Join(h.CredentialsDir(), path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("secret: %w", err)
	}
	value := strings.TrimSpace(string(data))
	if value == "" || strings.ContainsAny(value, "\r\n\x00") {
		return "", fmt.Errorf("secret: %s does not hold a single line", path)
	}
	return value, nil
}

// Status is what a configured server offers right now.
type Status struct {
	Name    string
	Target  string // what it is, without secrets
	Tools   []string
	Approve []string
	Err     error
}

// Unknown returns the approved tools that the server does not have.
func (s Status) Unknown() []string {
	return slices.DeleteFunc(slices.Clone(s.Approve), func(tool string) bool { return slices.Contains(s.Tools, tool) })
}

// Check connects to the user's own servers.
func Check(ctx context.Context, h home.Home, cfg home.Config) []Status {
	out := make([]Status, len(cfg.MCP))
	var wg sync.WaitGroup
	for i, name := range slices.Sorted(maps.Keys(cfg.MCP)) {
		wg.Go(func() {
			c := cfg.MCP[name]
			s := Status{Name: name, Target: c.URL, Approve: c.Approve}
			if c.URL == "" {
				s.Target = strings.Join(c.Command, " ")
			}
			u, err := Find(h, cfg, name)
			if err == nil {
				s.Tools, err = u.Probe(ctx)
			}
			s.Err = err
			out[i] = s
		})
	}
	wg.Wait()
	return out
}
