package mcp

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const retryEvery = 30 * time.Second

// Upstream is a tool server that is not ours.
type Upstream struct {
	name    string // for people
	command []string
	env     []string // on top of the basics
	url     string
	header  http.Header
	http    http.RoundTripper // nil: the default one
	only    []string          // the tools to pass on; nil: all
	wait    time.Duration     // for it to answer at all
	decides bool              // it may leave decisions to us, as Amai does
}

// Ask decides whether a tool may be called. The arguments are exactly what the
// server will get. device is empty, or the name of the user's device that the
// call acts on and where we have to decide as about our own computer.
type Ask func(ctx context.Context, tool string, arguments json.RawMessage, device string) bool

// basics is what a server gets of our environment. The rest can hold secrets,
// such as the login of the backend.
var basics = []string{"HOME", "LOGNAME", "PATH", "SHELL", "TERM", "USER", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE",
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS"}

func (u *Upstream) environ() []string {
	var env []string
	for _, name := range basics {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	return append(env, u.env...)
}

func (u *Upstream) connect(ctx context.Context) (*sdk.ClientSession, error) {
	var transport sdk.Transport
	if u.url != "" {
		client := &http.Client{Transport: headers{u.header, cmp.Or(u.http, http.DefaultTransport)},
			// A redirect could carry the secrets to somebody else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		transport = &sdk.StreamableClientTransport{Endpoint: u.url, MaxRetries: -1, DisableStandaloneSSE: true, HTTPClient: client}
	} else {
		cmd := exec.Command(u.command[0], u.command[1:]...)
		cmd.Env = u.environ()
		transport = &sdk.CommandTransport{Command: cmd}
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
	case <-time.After(u.wait):
		go func() {
			if o := <-done; o.conn != nil {
				o.conn.Close()
			}
		}()
		return nil, errors.New("no answer from " + u.name)
	}
}

// Probe connects to the server and returns the names of the tools it offers.
func (u *Upstream) Probe(ctx context.Context) ([]string, error) {
	conn, err := u.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, u.wait)
	defer cancel()
	tools, err := all(ctx, conn)
	names := make([]string, len(tools))
	for i, t := range tools {
		names[i] = t.Name
	}
	return names, err
}

func all(ctx context.Context, conn *sdk.ClientSession) ([]*sdk.Tool, error) {
	var tools []*sdk.Tool
	for t, err := range conn.Tools(ctx, nil) {
		if err != nil {
			return nil, err
		}
		tools = append(tools, t)
	}
	return tools, nil
}

// Proxy serves the server's tools to a backend over stdio. Backends talk to
// this proxy so that they see a healthy server without tools while the real one
// is not available, never hold its secrets, and cannot call it unasked.
func (u *Upstream) Proxy(ctx context.Context, ask Ask) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	l := &link{to: u, ask: ask}
	defer l.drop(nil)
	instructions, offered, _ := l.offer(ctx)
	srv := newProxy(u.name, instructions)
	forwarded := l.forward(srv, nil, offered)
	var background sync.WaitGroup
	defer background.Wait()
	defer cancel()
	background.Go(func() {
		for { // it may be started later, and what it offers changes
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

func newProxy(name, instructions string) *sdk.Server {
	return sdk.NewServer(&sdk.Implementation{Name: name, Version: "1"}, &sdk.ServerOptions{
		Instructions: instructions,
		Capabilities: &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{ListChanged: true}}})
}

// link is a proxy's connection to the server. It is made when it is needed and
// made anew after it broke, for example because the server was updated.
type link struct {
	to   *Upstream
	ask  Ask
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

// offer returns what the server offers. It is not ok if it is not available.
func (l *link) offer(ctx context.Context) (instructions string, tools []*sdk.Tool, ok bool) {
	conn, err := l.get(ctx)
	if err != nil {
		slog.Debug("tool server is not available", "server", l.to.name, "error", err)
		return "", nil, false
	}
	limited, cancel := context.WithTimeout(ctx, l.to.wait)
	defer cancel()
	if tools, err = all(limited, conn); err != nil {
		slog.Debug("tool server offers no tools", "server", l.to.name, "error", err)
		l.drop(conn)
		return "", nil, false
	}
	return conn.InitializeResult().Instructions, tools, true
}

// forward makes the proxy offer what the server offers now, as far as we pass it
// on. The backend is told about changes. It returns the names of the tools.
func (l *link) forward(srv *sdk.Server, before []string, tools []*sdk.Tool) []string {
	var now []string
	for _, tool := range tools {
		if l.to.only != nil && !slices.Contains(l.to.only, tool.Name) {
			continue
		}
		if !slices.Contains(before, tool.Name) {
			if err := l.add(srv, tool); err != nil {
				slog.Warn("tool left out", "server", l.to.name, "tool", tool.Name, "error", err)
				continue
			}
		}
		now = append(now, tool.Name)
	}
	if gone := slices.DeleteFunc(slices.Clone(before), func(name string) bool { return slices.Contains(now, name) }); len(gone) > 0 {
		srv.RemoveTools(gone...)
	}
	return now
}

func (l *link) add(srv *sdk.Server, tool *sdk.Tool) (err error) {
	defer func() { // how the SDK refuses a tool with an invalid description
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	// Only what changes nothing is tried again: whether a call got through
	// before the connection broke is not known.
	retry := tool.Annotations != nil && tool.Annotations.ReadOnlyHint
	srv.AddTool(tool, func(ctx context.Context, r *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		arguments, err := canonical(r.Params.Arguments)
		if err != nil {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: err.Error()}
		}
		if !l.ask(ctx, tool.Name, arguments, "") {
			return refusal(notAllowed), nil
		}
		res, err := l.decided(ctx, &sdk.CallToolParams{Name: tool.Name, Arguments: arguments}, arguments, retry)
		if answer := answered(err); answer != nil {
			return nil, answer
		}
		if err != nil {
			return refusal(l.to.name + " is not available: " + err.Error()), nil
		}
		return res, nil
	})
	return nil
}

const notAllowed = "This call was not allowed. Do not try to reach the same result in another way; tell the user."

// decided calls a tool, and decides about the call if the server wants us to.
// Only the server knows if it does, and it can change at any time, so we offer
// it with every call. A server that does not know the offer decides by itself.
func (l *link) decided(ctx context.Context, p *sdk.CallToolParams, arguments json.RawMessage, retry bool) (*sdk.CallToolResult, error) {
	if !l.to.decides {
		return l.call(ctx, p, retry)
	}
	p.Meta = sdk.Meta{decisionKey: offered}
	res, err := l.call(ctx, p, retry)
	if err != nil || res.Meta[decisionKey] != needed {
		return res, err
	}
	device, _ := res.Meta[deviceKey].(string)
	if device == "" || !l.ask(ctx, p.Name, arguments, device) {
		return refusal(notAllowed), nil
	}
	p.Meta = sdk.Meta{decisionKey: given}
	return l.call(ctx, p, retry)
}

func refusal(text string) *sdk.CallToolResult {
	return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: text}}}
}

// canonical writes arguments in a way that can only be read as what the user is
// shown: JSON that names something twice means different things to different
// readers.
func canonical(arguments json.RawMessage) (json.RawMessage, error) {
	if len(bytes.TrimSpace(arguments)) == 0 {
		return json.RawMessage("{}"), nil
	}
	dec := json.NewDecoder(bytes.NewReader(arguments))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil || v == nil {
		return nil, errors.New("the arguments are not a JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("the arguments are more than a JSON object")
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return json.RawMessage(strings.TrimSpace(b.String())), err
}

func (l *link) call(ctx context.Context, p *sdk.CallToolParams, retry bool) (*sdk.CallToolResult, error) {
	conn, err := l.get(ctx)
	if err != nil {
		return nil, err
	}
	res, err := conn.CallTool(ctx, p)
	if err == nil || ctx.Err() != nil || answered(err) != nil {
		return res, err
	}
	l.drop(conn)
	if !retry {
		return nil, err
	}
	return l.call(ctx, p, false)
}

// answered returns the error that the server itself answered a call with. The
// connection is fine then. The SDK uses codes of its own, -32004 and -32005, for
// a connection that is closing or that did not take the call.
func answered(err error) *jsonrpc.Error {
	var answer *jsonrpc.Error
	if errors.Is(err, sdk.ErrConnectionClosed) || errors.Is(err, sdk.ErrSessionMissing) || !errors.As(err, &answer) ||
		answer.Code == -32004 || answer.Code == -32005 {
		return nil
	}
	return answer
}

// headers adds the server's own headers to every request.
type headers struct {
	header http.Header
	http.RoundTripper
}

func (h headers) RoundTrip(r *http.Request) (*http.Response, error) {
	if len(h.header) > 0 {
		r = r.Clone(r.Context())
		for key, values := range h.header {
			r.Header[key] = values
		}
	}
	return h.RoundTripper.RoundTrip(r)
}
