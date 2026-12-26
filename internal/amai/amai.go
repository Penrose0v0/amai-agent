// Package amai connects the optional Amai integration: the user's personal
// memory, read through Amai's own MCP server. Amai decides what this client may
// see; nothing is copied or cached here, and everything else works without it.
package amai

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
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
	http    http.RoundTripper // nil: the default one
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
	if cfg.URL != "" && cfg.Fingerprint != "" {
		var err error
		if u.http, err = pinned(cfg.Fingerprint); err != nil {
			return nil, err
		}
	}
	return u, nil
}

// pinned accepts the one certificate that Amai was set up with and no other.
// Amai signs it itself, so there is nobody else who could vouch for it.
func pinned(fingerprint string) (http.RoundTripper, error) {
	want, err := hex.DecodeString(strings.ReplaceAll(fingerprint, ":", ""))
	if err != nil || len(want) != sha256.Size {
		return nil, errors.New("[amai] fingerprint: want the SHA-256 of a certificate as 64 hexadecimal digits")
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	// A machine that went to sleep does not say goodbye.
	t.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second}
	t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS13, InsecureSkipVerify: true, VerifyConnection: func(s tls.ConnectionState) error {
		if got := sha256.Sum256(s.PeerCertificates[0].Raw); !bytes.Equal(got[:], want) {
			return errors.New("this is not the Amai that was set up here: its certificate is another one")
		}
		return nil
	}}
	return t, nil
}

func (u *Upstream) connect(ctx context.Context) (*mcp.ClientSession, error) {
	var transport mcp.Transport
	if u.url != "" {
		transport = &mcp.StreamableClientTransport{Endpoint: u.url, MaxRetries: -1, DisableStandaloneSSE: true,
			HTTPClient: &http.Client{Transport: bearer{u.token, cmp.Or(u.http, http.DefaultTransport)}}}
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
	l := &link{to: u}
	defer l.drop(nil)
	instructions, tools := l.offer(ctx)
	srv := newProxy(instructions)
	l.forward(srv, tools)
	var background sync.WaitGroup
	defer background.Wait()
	defer cancel()
	background.Go(func() {
		for len(tools) == 0 { // Amai may be started, or give access, later
			select {
			case <-ctx.Done():
				return
			case <-time.After(retryEvery):
				_, tools = l.offer(ctx)
				l.forward(srv, tools)
			}
		}
	})
	return srv.Run(ctx, &mcp.StdioTransport{})
}

func newProxy(instructions string) *mcp.Server {
	return mcp.NewServer(&mcp.Implementation{Name: Name, Version: "1"}, &mcp.ServerOptions{
		Instructions: instructions,
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: true}}})
}

// link is a proxy's connection to Amai. It is made when it is needed and made
// anew after it broke, for example because Amai was updated.
type link struct {
	to   *Upstream
	mu   sync.Mutex
	conn *mcp.ClientSession
}

func (l *link) get(ctx context.Context) (*mcp.ClientSession, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn == nil {
		conn, err := l.to.connect(context.WithoutCancel(ctx)) // it outlives this call
		if err != nil {
			return nil, err
		}
		l.conn = conn
	}
	return l.conn, nil
}

// drop closes the connection, unless it is already another one than broken.
func (l *link) drop(broken *mcp.ClientSession) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn != nil && (broken == nil || l.conn == broken) {
		l.conn.Close()
		l.conn = nil
	}
}

// offer returns what Amai offers, or nothing if it is not available.
func (l *link) offer(ctx context.Context) (instructions string, tools []*mcp.Tool) {
	conn, err := l.get(ctx)
	if err != nil {
		slog.Info("amai is not available", "error", err)
		return "", nil
	}
	list, err := conn.ListTools(ctx, nil)
	if err != nil {
		slog.Info("amai offers no tools", "error", err)
		l.drop(conn)
		return "", nil
	}
	return conn.InitializeResult().Instructions, list.Tools
}

// forward adds the known tools to the proxy, which tells the backend.
func (l *link) forward(srv *mcp.Server, tools []*mcp.Tool) {
	for _, tool := range tools {
		if !slices.Contains(Tools, tool.Name) {
			continue // only what is known to be read-only
		}
		// Only what changes nothing is tried again: whether a call got through
		// before the connection broke is not known.
		retry := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
		srv.AddTool(tool, func(ctx context.Context, r *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			res, err := l.call(ctx, &mcp.CallToolParams{Name: r.Params.Name, Arguments: r.Params.Arguments}, retry)
			if err != nil {
				return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: "Amai is not available: " + err.Error()}}}, nil
			}
			return res, nil
		})
	}
}

func (l *link) call(ctx context.Context, p *mcp.CallToolParams, retry bool) (*mcp.CallToolResult, error) {
	conn, err := l.get(ctx)
	if err != nil {
		return nil, err
	}
	res, err := conn.CallTool(ctx, p)
	if err == nil || ctx.Err() != nil {
		return res, err
	}
	l.drop(conn)
	if !retry {
		return nil, err
	}
	return l.call(ctx, p, false)
}

type bearer struct {
	token string
	http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	if b.token != "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.RoundTripper.RoundTrip(r)
}
