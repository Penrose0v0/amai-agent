package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"amai-agent/internal/app/home"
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

func connect(t *testing.T, u *Upstream) *sdk.ClientSession {
	t.Helper()
	srv, l := newProxy(""), &link{to: u}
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
	conn := connect(t, &Upstream{url: amai.URL, token: "tok"})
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
	srv, l := newProxy(""), &link{}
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
		"wrong token":     {url: amai.URL, token: "other"},
		"nothing there":   {url: "http://127.0.0.1:1/mcp"},
		"missing program": {command: []string{"/nonexistent/amai-mcp"}},
		"program exits":   {command: []string{"/usr/bin/false"}},
	} {
		list, err := connect(t, u).ListTools(t.Context(), nil)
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
		u, err := Configured(h, home.AmaiConfig{Enabled: true, URL: ts.URL, Fingerprint: fingerprint, TokenFile: "amai.token"})
		if err != nil {
			t.Fatal(err)
		}
		if tools, err := u.Probe(t.Context()); want == "" && (err != nil || len(tools) != 2) || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%q: %v, %v", fingerprint, tools, err)
		}
	}
	if _, err := Configured(h, home.AmaiConfig{Enabled: true, URL: ts.URL, Fingerprint: "abc"}); err == nil {
		t.Error("half a fingerprint went unnoticed")
	}
}

func TestConfigured(t *testing.T) {
	h := home.Home{Root: t.TempDir()}
	if u, err := Configured(h, home.AmaiConfig{}); u != nil || err != nil {
		t.Errorf("off by default: %v %v", u, err)
	}
	if _, err := Configured(h, home.AmaiConfig{Enabled: true, URL: "http://x", TokenFile: "missing"}); err == nil {
		t.Error("a missing token went unnoticed")
	}
}
