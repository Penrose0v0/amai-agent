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
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"amai-agent/internal/home"
)

// Name of the server as backends see it.
const Name = "amai"

// Tools of Amai's MCP server, all read-only and safe to approve without asking.
var Tools = []string{"search_memory", "get_timeline", "get_memory", "get_evidence", "search_observations", "get_observation"}

const (
	connectTimeout = 3 * time.Second
	retryEvery     = 30 * time.Second
)

// Upstream is Amai's own MCP server.
type Upstream struct {
	command []string
	url     string
	token   string
}

// Configured returns Amai's server, or nil if the integration is off.
func Configured(h home.Home, cfg home.AmaiConfig) (*Upstream, error) {
	if !cfg.Enabled {
		return nil, nil
	}
	u := &Upstream{command: cfg.Command, url: cfg.URL}
	if cfg.URL != "" && cfg.TokenFile != "" {
		path := cfg.TokenFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(h.CredentialsDir(), path)
		}
		token, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("amai token: %w", err)
		}
		u.token = strings.TrimSpace(string(token))
	}
	return u, nil
}

func (u *Upstream) connect(ctx context.Context) (*mcp.ClientSession, error) {
	var transport mcp.Transport
	if u.url != "" {
		transport = &mcp.StreamableClientTransport{Endpoint: u.url, MaxRetries: -1, DisableStandaloneSSE: true,
			HTTPClient: &http.Client{Transport: bearer(u.token)}}
	} else {
		transport = &mcp.CommandTransport{Command: exec.Command(u.command[0], u.command[1:]...)}
	}
	type outcome struct {
		conn *mcp.ClientSession
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		conn, err := mcp.NewClient(&mcp.Implementation{Name: "amai-agent", Version: "1"}, nil).Connect(ctx, transport, nil)
		done <- outcome{conn, err}
	}()
	// The connection outlives this call, so the time limit cannot be a context.
	select {
	case o := <-done:
		return o.conn, o.err
	case <-time.After(connectTimeout):
		go func() {
			if o := <-done; o.conn != nil {
				o.conn.Close()
			}
		}()
		return nil, errors.New("no answer from Amai")
	}
}

// Probe connects to Amai and returns the names of the tools it offers.
func (u *Upstream) Probe(ctx context.Context) ([]string, error) {
	conn, err := u.connect(ctx)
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
	return names, nil
}

// Proxy serves Amai's tools to a backend over stdio. Backends talk to this
// proxy rather than to Amai so that they see a healthy server without tools
// while Amai is offline, and so that they never hold Amai's token.
func (u *Upstream) Proxy(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, list := u.attach(ctx)
	instructions := ""
	if conn != nil {
		instructions = conn.InitializeResult().Instructions
	}
	srv := newProxy(instructions)
	var background sync.WaitGroup
	defer background.Wait()
	defer cancel()
	background.Go(func() {
		for conn == nil { // Amai may be started, or give access, later
			select {
			case <-ctx.Done():
				return
			case <-time.After(retryEvery):
				conn, list = u.attach(ctx)
			}
		}
		defer conn.Close()
		forward(srv, conn, list)
		<-ctx.Done()
	})
	return srv.Run(ctx, &mcp.StdioTransport{})
}

func newProxy(instructions string) *mcp.Server {
	return mcp.NewServer(&mcp.Implementation{Name: Name, Version: "1"}, &mcp.ServerOptions{
		Instructions: instructions,
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: true}}})
}

// attach connects and lists the tools, or returns nil if Amai is not available.
func (u *Upstream) attach(ctx context.Context) (*mcp.ClientSession, []*mcp.Tool) {
	conn, err := u.connect(ctx)
	if err != nil {
		slog.Info("amai is not available", "error", err)
		return nil, nil
	}
	list, err := conn.ListTools(ctx, nil)
	if err != nil {
		slog.Info("amai offers no tools", "error", err)
		conn.Close()
		return nil, nil
	}
	return conn, list.Tools
}

// forward adds the known tools to the proxy and tells the backend.
func forward(srv *mcp.Server, conn *mcp.ClientSession, tools []*mcp.Tool) {
	for _, tool := range tools {
		if !slices.Contains(Tools, tool.Name) {
			continue // only what is known to be read-only
		}
		srv.AddTool(tool, func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			res, err := conn.CallTool(ctx, &mcp.CallToolParams{Name: r.Params.Name, Arguments: r.Params.Arguments})
			if err != nil {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "Amai is not available: " + err.Error()}}}, nil
			}
			return res, nil
		})
	}
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	if b != "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+string(b))
	}
	return http.DefaultTransport.RoundTrip(r)
}
