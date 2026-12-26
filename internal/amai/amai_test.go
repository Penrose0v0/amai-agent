package amai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"amai-agent/internal/home"
)

// fakeAmai offers one real tool name and one that must not be passed on.
func fakeAmai(t *testing.T, token string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(fakeHandler(token))
	t.Cleanup(ts.Close)
	return ts
}

func fakeHandler(token string) http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "amai", Version: "1"}, nil)
	for _, name := range []string{"search_memory", "delete_everything"} {
		mcp.AddTool(srv, &mcp.Tool{Name: name, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}, func(_ context.Context, _ *mcp.CallToolRequest, in struct {
			Query string `json:"query"`
		}) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "found " + in.Query}}}, nil, nil
		})
	}
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true}) // as Amai's
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})
}

func connect(t *testing.T, u *Upstream) *mcp.ClientSession {
	t.Helper()
	srv, l := newProxy(""), &link{to: u}
	t.Cleanup(func() { l.drop(nil) })
	_, tools := l.offer(t.Context())
	l.forward(srv, tools)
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
	again := httptest.NewUnstartedServer(fakeHandler("tok"))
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
	ts := httptest.NewTLSServer(fakeHandler("tok"))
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
