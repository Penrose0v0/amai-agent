// Package amai connects the optional Amai integration: the user's personal
// memory, read through Amai's own MCP server. Amai decides what this client may
// see; nothing is copied or cached here, and everything else works without it.
//
// The planned live context interface (screen, selection, current window) is
// described in docs/amai-integration.md. It is not implemented.
package amai

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"amai-agent/internal/execution/acpx"
	"amai-agent/internal/home"
)

// Name of the server as backends see it.
const Name = "amai"

// tools of Amai's MCP server, all read-only.
var tools = []string{"search_memory", "get_timeline", "get_memory", "get_evidence", "search_observations", "get_observation"}

// Server returns the MCP server to offer to backends, or nil if the integration
// is off. Whether Amai is online is not checked: backends tolerate a server
// that does not start, and a list that changed mid-session would break it.
func Server(h home.Home, cfg home.AmaiConfig) (*acpx.MCPServer, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	s := &acpx.MCPServer{Name: Name, Command: cfg.Command, URL: cfg.URL, Tools: tools}
	if cfg.URL != "" && cfg.TokenFile != "" {
		path := cfg.TokenFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(h.CredentialsDir(), path)
		}
		token, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("amai token: %w", err)
		}
		s.Headers = map[string]string{"Authorization": "Bearer " + strings.TrimSpace(string(token))}
	}
	return s, nil
}

// Probe connects to Amai and returns the names of the tools it offers.
func Probe(ctx context.Context, s *acpx.MCPServer) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var transport mcp.Transport
	if s.URL != "" {
		transport = &mcp.StreamableClientTransport{Endpoint: s.URL, MaxRetries: -1, DisableStandaloneSSE: true,
			HTTPClient: &http.Client{Transport: headers(s.Headers)}}
	} else {
		transport = &mcp.CommandTransport{Command: exec.CommandContext(ctx, s.Command[0], s.Command[1:]...)}
	}
	conn, err := mcp.NewClient(&mcp.Implementation{Name: "amai-agent", Version: "1"}, nil).Connect(ctx, transport, nil)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	list, err := conn.ListTools(ctx, nil)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(list.Tools))
	for i, t := range list.Tools {
		names[i] = t.Name
	}
	if len(names) == 0 {
		return nil, errors.New("connected, but no tools are offered")
	}
	return names, nil
}

type headers map[string]string

func (h headers) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h {
		r.Header.Set(k, v)
	}
	return http.DefaultTransport.RoundTrip(r)
}
