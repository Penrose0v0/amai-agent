package mcp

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

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"amai-agent/internal/app/home"
)

// AmaiName of the server as backends see it.
const AmaiName = "amai"

// AmaiTools of Amai's MCP server for the user's personal memory. They only read and
// are safe to approve without asking.
var AmaiTools = []string{"search_memory", "get_timeline", "get_memory", "get_evidence", "search_observations", "get_observation"}

// AmaiDeviceTools are for seeing and using the user's devices. Amai offers them to
// clients that were given access to a device, checks every call, and asks the
// user where they want to be asked. We do not ask a second time.
var AmaiDeviceTools = []string{"list_devices", "get_current_context", "get_current_screen", "open_on_device", "run_command", "control_screen"}

const (
	connectTimeout = 3 * time.Second
	retryEvery     = 30 * time.Second
)

// Upstream is Amai's own MCP server: the user's personal memory and their
// devices. Amai decides what this client may see and do; nothing is copied or
// cached here, and everything else works without it.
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

func (u *Upstream) connect(ctx context.Context) (*sdk.ClientSession, error) {
	var transport sdk.Transport
	if u.url != "" {
		transport = &sdk.StreamableClientTransport{Endpoint: u.url, MaxRetries: -1, DisableStandaloneSSE: true,
			HTTPClient: &http.Client{Transport: bearer{u.token, cmp.Or(u.http, http.DefaultTransport)}}}
	} else {
		transport = &sdk.CommandTransport{Command: exec.Command(u.command[0], u.command[1:]...)}
	}
	type outcome struct {
		conn *sdk.ClientSession
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		conn, err := sdk.NewClient(&sdk.Implementation{Name: "amai-agent", Version: "1"}, nil).Connect(ctx, transport, nil)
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
	instructions, offered, _ := l.offer(ctx)
	srv := newProxy(instructions)
	forwarded := l.forward(srv, nil, offered)
	var background sync.WaitGroup
	defer background.Wait()
	defer cancel()
	background.Go(func() {
		for { // Amai may be started later, and the user gives and takes access at any time
			select {
			case <-ctx.Done():
				return
			case <-time.After(retryEvery):
				if _, offered, ok := l.offer(ctx); ok {
					forwarded = l.forward(srv, forwarded, offered)
				}
			}
		}
	})
	return srv.Run(ctx, &sdk.StdioTransport{})
}

func newProxy(instructions string) *sdk.Server {
	return sdk.NewServer(&sdk.Implementation{Name: AmaiName, Version: "1"}, &sdk.ServerOptions{
		Instructions: instructions,
		Capabilities: &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{ListChanged: true}}})
}

// link is a proxy's connection to Amai. It is made when it is needed and made
// anew after it broke, for example because Amai was updated.
type link struct {
	to   *Upstream
	mu   sync.Mutex
	conn *sdk.ClientSession
}

func (l *link) get(ctx context.Context) (*sdk.ClientSession, error) {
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
func (l *link) drop(broken *sdk.ClientSession) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.conn != nil && (broken == nil || l.conn == broken) {
		l.conn.Close()
		l.conn = nil
	}
}

// offer returns what Amai offers. It is not ok if Amai is not available.
func (l *link) offer(ctx context.Context) (instructions string, tools []*sdk.Tool, ok bool) {
	conn, err := l.get(ctx)
	if err != nil {
		slog.Debug("amai is not available", "error", err)
		return "", nil, false
	}
	list, err := conn.ListTools(ctx, nil)
	if err != nil {
		slog.Debug("amai offers no tools", "error", err)
		l.drop(conn)
		return "", nil, false
	}
	return conn.InitializeResult().Instructions, list.Tools, true
}

// forward makes the proxy offer what Amai offers now, as far as we know it. The
// backend is told about changes. It returns the names of the tools.
func (l *link) forward(srv *sdk.Server, before []string, tools []*sdk.Tool) []string {
	var now []string
	for _, tool := range tools {
		if !slices.Contains(AmaiTools, tool.Name) && !slices.Contains(AmaiDeviceTools, tool.Name) {
			continue
		}
		now = append(now, tool.Name)
		if slices.Contains(before, tool.Name) {
			continue
		}
		// Only what changes nothing is tried again: whether a call got through
		// before the connection broke is not known.
		retry := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
		srv.AddTool(tool, func(ctx context.Context, r *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			res, err := l.call(ctx, &sdk.CallToolParams{Name: r.Params.Name, Arguments: r.Params.Arguments}, retry)
			if err != nil {
				return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: "Amai is not available: " + err.Error()}}}, nil
			}
			return res, nil
		})
	}
	if gone := slices.DeleteFunc(slices.Clone(before), func(name string) bool { return slices.Contains(now, name) }); len(gone) > 0 {
		srv.RemoveTools(gone...)
	}
	return now
}

func (l *link) call(ctx context.Context, p *sdk.CallToolParams, retry bool) (*sdk.CallToolResult, error) {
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
