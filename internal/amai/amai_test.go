package amai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"amai-agent/internal/home"
)

// fakeAmai offers one real tool name and one that must not be passed on.
func fakeAmai(t *testing.T, token string) *httptest.Server {
	t.Helper()
	srv := mcp.NewServer(&mcp.Implementation{Name: "amai", Version: "1"}, nil)
	for _, name := range []string{"search_memory", "delete_everything"} {
		mcp.AddTool(srv, &mcp.Tool{Name: name}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
			Query string `json:"query"`
		}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "found " + in.Query}}}, nil, nil
		})
	}
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func connect(t *testing.T, u *Upstream) *mcp.ClientSession {
	t.Helper()
	srv := newProxy("")
	if upstream, tools := u.attach(t.Context()); upstream != nil {
		t.Cleanup(func() { upstream.Close() })
		forward(srv, upstream, tools)
	}
	here, there := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(t.Context(), there, nil); err != nil {
		t.Fatal(err)
	}
	conn, err := mcp.NewClient(&mcp.Implementation{Name: "backend", Version: "1"}, nil).Connect(t.Context(), here, nil)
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
	call := func() *mcp.CallToolResult {
		t.Helper()
		res, err := conn.CallTool(t.Context(), &mcp.CallToolParams{Name: "search_memory", Arguments: map[string]string{"query": "cats"}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := call(); res.IsError || res.Content[0].(*mcp.TextContent).Text != "found cats" {
		t.Fatalf("%+v", res)
	}
	amai.CloseClientConnections()
	amai.Close()
	if res := call(); !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "not available") {
		t.Fatalf("after Amai went away: %+v", res)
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

func TestConfigured(t *testing.T) {
	h := home.Home{Root: t.TempDir()}
	if u, err := Configured(h, home.AmaiConfig{}); u != nil || err != nil {
		t.Errorf("off by default: %v %v", u, err)
	}
	if _, err := Configured(h, home.AmaiConfig{Enabled: true, URL: "http://x", TokenFile: "missing"}); err == nil {
		t.Error("a missing token went unnoticed")
	}
}
