package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
)

// fakeAmai offers one real tool name and one that must not be passed on.
func fakeAmai(t *testing.T, token string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(fakeHandler(token, "search_memory", "delete_everything"))
	t.Cleanup(ts.Close)
	return ts
}

func fakeHandler(token string, tools ...string) http.Handler {
	srv := sdk.NewServer(&sdk.Implementation{Name: "amai", Version: "1"}, nil)
	for _, name := range tools {
		sdk.AddTool(srv, &sdk.Tool{Name: name, Annotations: &sdk.ToolAnnotations{ReadOnlyHint: true}}, func(_ context.Context, _ *sdk.CallToolRequest, in struct {
			Query string `json:"query"`
		}) (*sdk.CallToolResult, any, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "found " + in.Query}}}, nil, nil
		})
	}
	handler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, &sdk.StreamableHTTPOptions{Stateless: true}) // as Amai's
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

// remote is a server at url, as Amai would be configured.
func remote(url, token string) *Upstream {
	return &Upstream{name: "Amai", url: url, header: http.Header{"Authorization": {"Bearer " + token}}, wait: 3 * time.Second, only: AmaiTools}
}

func always(context.Context, string, json.RawMessage, string) bool { return true }

func connect(t *testing.T, u *Upstream, ask Ask) *sdk.ClientSession {
	t.Helper()
	srv, l := newProxy(u.name, ""), &link{to: u, ask: ask}
	t.Cleanup(func() { l.drop(nil) })
	_, tools, _ := l.offer(t.Context())
	l.forward(srv, nil, tools)
	here, there := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(t.Context(), there, nil); err != nil {
		t.Fatal(err)
	}
	conn, err := sdk.NewClient(&sdk.Implementation{Name: "backend", Version: "1"}, nil).Connect(t.Context(), here, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func TestProxyForwardsKnownTools(t *testing.T) {
	amai := fakeAmai(t, "tok")
	conn := connect(t, remote(amai.URL, "tok"), always)
	list, err := conn.ListTools(t.Context(), nil)
	if err != nil || len(list.Tools) != 1 || list.Tools[0].Name != "search_memory" {
		t.Fatalf("tools %+v, %v", list, err)
	}
	call := func() *sdk.CallToolResult {
		t.Helper()
		res, err := conn.CallTool(t.Context(), &sdk.CallToolParams{Name: "search_memory", Arguments: map[string]string{"query": "cats"}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := call(); res.IsError || res.Content[0].(*sdk.TextContent).Text != "found cats" {
		t.Fatalf("%+v", res)
	}
	amai.CloseClientConnections()
	amai.Close()
	if res := call(); !res.IsError || !strings.Contains(res.Content[0].(*sdk.TextContent).Text, "not available") {
		t.Fatalf("after Amai went away: %+v", res)
	}
	again := httptest.NewUnstartedServer(fakeHandler("tok", "search_memory"))
	again.Listener.Close()
	if again.Listener, err = net.Listen("tcp", amai.Listener.Addr().String()); err != nil {
		t.Fatal(err)
	}
	again.Start()
	t.Cleanup(again.Close)
	if res := call(); res.IsError {
		t.Fatalf("after Amai came back: %+v", res.Content[0])
	}
}

// The user gives and takes access while a backend is running.
func TestProxyFollowsWhatIsOffered(t *testing.T) {
	srv, l := newProxy("amai", ""), &link{to: &Upstream{only: slices.Concat(AmaiTools, AmaiDeviceTools)}}
	here, there := sdk.NewInMemoryTransports()
	if _, err := srv.Connect(t.Context(), there, nil); err != nil {
		t.Fatal(err)
	}
	changed := make(chan bool, 10)
	conn, err := sdk.NewClient(&sdk.Implementation{Name: "backend", Version: "1"}, &sdk.ClientOptions{
		ToolListChangedHandler: func(context.Context, *sdk.ToolListChangedRequest) { changed <- true },
	}).Connect(t.Context(), here, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	var names []string
	for _, offered := range [][]string{{"search_memory"}, {"search_memory", "run_command"}, {"get_timeline", "search_memory"}, nil} {
		var tools []*sdk.Tool
		for _, name := range offered {
			tools = append(tools, &sdk.Tool{Name: name, InputSchema: map[string]any{"type": "object"}})
		}
		names = l.forward(srv, names, tools)
		select {
		case <-changed:
		case <-time.After(5 * time.Second):
			t.Errorf("%v: the backend was not told", offered)
		}
		list, err := conn.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, tool := range list.Tools {
			got = append(got, tool.Name)
		}
		slices.Sort(offered)
		if !slices.Equal(got, offered) {
			t.Errorf("offered %v, passed on %v", offered, got)
		}
	}
}

func TestProxyIsHealthyWhileAmaiIsOffline(t *testing.T) {
	amai := fakeAmai(t, "tok")
	for name, u := range map[string]*Upstream{
		"wrong token":     remote(amai.URL, "other"),
		"nothing there":   remote("http://127.0.0.1:1/mcp", ""),
		"missing program": {command: []string{"/nonexistent/amai-mcp"}, wait: time.Second},
		"program exits":   {command: []string{"/usr/bin/false"}, wait: time.Second},
	} {
		list, err := connect(t, u, always).ListTools(t.Context(), nil)
		if err != nil || len(list.Tools) != 0 {
			t.Errorf("%s: %+v, %v", name, list, err)
		}
	}
}

// Amai on another machine signs its certificate itself.
func TestOnlyTheKnownCertificateIsAccepted(t *testing.T) {
	ts := httptest.NewTLSServer(fakeHandler("tok", "search_memory", "delete_everything"))
	t.Cleanup(ts.Close)
	h := home.Home{Root: t.TempDir()}
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	if err := home.WriteFile(filepath.Join(h.CredentialsDir(), "amai.token"), []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(ts.Certificate().Raw)
	for fingerprint, want := range map[string]string{
		hex.EncodeToString(sum[:]): "",
		strings.Repeat("ab", 32):   "another one",
		"":                         "certificate", // is not one that everybody trusts
	} {
		u, err := amai(h, home.AmaiConfig{Enabled: true, URL: ts.URL, Fingerprint: fingerprint, TokenFile: "amai.token"})
		if err != nil {
			t.Fatal(err)
		}
		if tools, err := u.Probe(t.Context()); want == "" && (err != nil || len(tools) != 2) || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%q: %v, %v", fingerprint, tools, err)
		}
	}
	if _, err := amai(h, home.AmaiConfig{Enabled: true, URL: ts.URL, Fingerprint: "abc"}); err == nil {
		t.Error("half a fingerprint went unnoticed")
	}
}

func TestFind(t *testing.T) {
	h := home.Home{Root: t.TempDir()}
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	if err := home.WriteFile(filepath.Join(h.CredentialsDir(), "key"), []byte("s3cret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "login")
	cfg := home.Config{MCP: map[string]home.MCPConfig{
		"local":   {Command: []string{"x"}, Env: map[string]string{"REGION": "eu"}, Secrets: map[string]string{"KEY": "key"}},
		"remote":  {URL: "https://x.example/mcp", TokenFile: "key", Secrets: map[string]string{"x-team": "key"}},
		"missing": {URL: "https://x.example/mcp", TokenFile: "nothing"},
	}}
	u, err := Find(h, cfg, "local")
	if err != nil {
		t.Fatal(err)
	}
	if env := u.environ(); !slices.Contains(env, "REGION=eu") || !slices.Contains(env, "KEY=s3cret") || slices.Contains(env, "CLAUDE_CODE_OAUTH_TOKEN=login") {
		t.Errorf("environment %q", env)
	}
	if u, err = Find(h, cfg, "remote"); err != nil || u.header.Get("Authorization") != "Bearer s3cret" || u.header.Get("X-Team") != "s3cret" {
		t.Errorf("%+v, %v", u, err)
	}
	for _, name := range []string{"missing", "unknown", "amai"} {
		if _, err := Find(h, cfg, name); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

// What the user is asked about is what the server gets.
func TestProxyAsksAboutTheCall(t *testing.T) {
	srv := sdk.NewServer(&sdk.Implementation{Name: "x", Version: "1"}, nil)
	var got string
	srv.AddTool(&sdk.Tool{Name: "send", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, r *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		if got = string(r.Params.Arguments); strings.Contains(got, "wrong") {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "no such recipient"}
		}
		return &sdk.CallToolResult{}, nil
	})
	ts := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, nil))
	t.Cleanup(ts.Close)
	var asked []string
	allow := true
	u := remote(ts.URL, "")
	u.only = nil
	conn := connect(t, u, func(_ context.Context, tool string, arguments json.RawMessage, _ string) bool {
		asked = append(asked, tool+" "+string(arguments))
		return allow
	})
	call := func(arguments string) (*sdk.CallToolResult, error) {
		if arguments == "" {
			return conn.CallTool(t.Context(), &sdk.CallToolParams{Name: "send"})
		}
		return conn.CallTool(t.Context(), &sdk.CallToolParams{Name: "send", Arguments: json.RawMessage(arguments)})
	}
	for given, want := range map[string]string{
		`{"to":"a","to":"b","n":12345678901234567890}`: `{"n":12345678901234567890,"to":"b"}`,
		`{"text":"<b>&"}`: `{"text":"<b>&"}`,
		``:                `{}`,
	} {
		asked, got = nil, ""
		if res, err := call(given); err != nil || res.IsError {
			t.Fatalf("%s: %+v, %v", given, res, err)
		}
		// The transport may write the same JSON in another way.
		var a, b any
		if json.Unmarshal([]byte(got), &a) != nil || json.Unmarshal([]byte(want), &b) != nil || !reflect.DeepEqual(a, b) ||
			!slices.Equal(asked, []string{"send " + want}) {
			t.Errorf("%s: asked about %q, sent %s", given, asked, got)
		}
	}
	if _, err := call(`[1]`); err == nil {
		t.Error("arguments that are no object went through")
	}
	if _, err := call(`{"to":"wrong"}`); err == nil || !strings.Contains(err.Error(), "no such recipient") {
		t.Errorf("the server's own error: %v", err)
	}
	allow, got = false, ""
	if res, err := call(`{"to":"c"}`); err != nil || !res.IsError || got != "" {
		t.Errorf("refused, yet %+v, %v, sent %q", res, err, got)
	}
}

func TestServers(t *testing.T) {
	cfg := home.Defaults()
	cfg.Amai.Enabled = true
	cfg.MCP = map[string]home.MCPConfig{"b": {Approve: []string{"look"}}, "a": {}}
	for permissions, want := range map[string]map[string][]string{
		home.ApproveReads: {MemoryName: MemoryTools, AmaiName: slices.Concat(AmaiTools, AmaiDeviceTools), "a": nil, "b": {"look"}},
		home.DenyAll:      {MemoryName: MemoryTools, AmaiName: AmaiTools, "a": nil, "b": nil},
	} {
		got := map[string][]string{}
		for _, s := range Servers(cfg, []string{"x"}, execution.Session{Permissions: permissions}) {
			got[s.Name] = s.Approve
			if !slices.Equal(s.Command, []string{"x", s.Name}) {
				t.Errorf("%s is started with %q", s.Name, s.Command)
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", permissions, got, want)
		}
	}
}

// Where Amai leaves the decision to us, nothing happens before we decided, and
// an answer of ours goes out only then. Others are not told that we can decide.
func TestProxyDecidesForAmai(t *testing.T) {
	var got []string
	srv := sdk.NewServer(&sdk.Implementation{Name: "amai", Version: "1"}, nil)
	srv.AddTool(&sdk.Tool{Name: "run_command", InputSchema: map[string]any{"type": "object"}}, func(_ context.Context, r *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		decision, _ := r.Params.Meta["amai/decision"].(string)
		got = append(got, decision+" "+string(r.Params.Arguments))
		if decision == "offered" && strings.Contains(string(r.Params.Arguments), "Studio") {
			return &sdk.CallToolResult{IsError: true, Meta: sdk.Meta{"amai/decision": "needed", "amai/device": "Studio"}}, nil
		}
		return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "done"}}}, nil
	})
	ts := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, nil))
	t.Cleanup(ts.Close)
	const studio, desk = `{"command":"ls","device":"Studio"}`, `{"command":"ls","device":"Desk"}`
	for _, c := range []struct {
		arguments      string
		decides, allow bool
		asked, got     []string
		ok             bool
	}{
		{studio, true, true, []string{"", "Studio"}, []string{"offered " + studio, "given " + studio}, true},
		{studio, true, false, []string{"", "Studio"}, []string{"offered " + studio}, false},
		{desk, true, false, []string{""}, []string{"offered " + desk}, true},
		{studio, false, true, []string{""}, []string{" " + studio}, true},
	} {
		got = nil
		var asked []string
		u := remote(ts.URL, "")
		u.only, u.decides = nil, c.decides
		conn := connect(t, u, func(_ context.Context, _ string, arguments json.RawMessage, device string) bool {
			if string(arguments) != c.arguments {
				t.Errorf("asked about %s", arguments)
			}
			asked = append(asked, device)
			return device == "" || c.allow
		})
		res, err := conn.CallTool(t.Context(), &sdk.CallToolParams{Name: "run_command", Arguments: json.RawMessage(c.arguments)})
		if err != nil || res.IsError == c.ok || !slices.Equal(asked, c.asked) || !slices.Equal(got, c.got) {
			t.Errorf("%+v: %+v, %v; asked %q, the server got %q", c, res, err, asked, got)
		}
	}
}
