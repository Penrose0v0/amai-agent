package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/state/memory"
	"amai-agent/internal/execution/state/store"
	"amai-agent/internal/orchestration"
)

// fakeLayer does what the last line of a prompt says.
type fakeLayer struct {
	execs chan string
	added chan string // what was added to a turn that says TAKE
}

func (f *fakeLayer) Steer(_ context.Context, _ execution.Session, text string, _ []execution.Image) error {
	select {
	case f.added <- text:
		return nil
	case <-time.After(10 * time.Millisecond):
		return execution.ErrNoTurn
	}
}

func (f *fakeLayer) Prompt(ctx context.Context, _ execution.Session, t execution.Turn) (execution.Result, error) {
	line := t.Text[strings.LastIndex(t.Text, "\n")+1:]
	done := func(text string) (execution.Result, error) {
		t.Emit(execution.Event{Type: execution.EventText, Text: text})
		return execution.Result{Text: text, StopReason: "end_turn", SessionID: "native"}, nil
	}
	verb, rest, _ := strings.Cut(line, " ")
	switch verb {
	case "WAIT": // for a signal of the test
		t.Emit(execution.Event{Type: execution.EventText, Text: "wai"})
		t.Emit(execution.Event{Type: execution.EventText, Text: "ting"})
		<-ctx.Done()
		return execution.Result{Text: "waiting", SessionID: "native"}, ctx.Err()
	case "TAKE": // answers whatever is added, until it is "enough"
		t.Emit(execution.Event{Type: execution.EventText, Text: "taking"})
		whole := "taking"
		for {
			select {
			case text := <-f.added: // with a note in front
				text = text[strings.LastIndex(text, "\n")+1:]
				t.Emit(execution.Event{Type: execution.EventAdded})
				t.Emit(execution.Event{Type: execution.EventText, Text: " got " + text})
				if whole += " got " + text; strings.HasSuffix(text, "enough") {
					return execution.Result{Text: whole, StopReason: "end_turn", SessionID: "native"}, nil
				}
			case <-ctx.Done():
				return execution.Result{Text: whole, SessionID: "native"}, ctx.Err()
			}
		}
	case "RUN":
		if t.Approve(ctx, execution.Permission{Title: rest, Detail: "command: " + rest + "\u202e", Kind: "execute", Grant: "running exactly: " + rest}) {
			return done("ran")
		}
		return done("refused")
	case "FAIL":
		return execution.Result{}, execution.ErrAuth
	}
	return done("echo " + line)
}

func (f *fakeLayer) Warm(context.Context, execution.Session, string) error { return nil }

func (f *fakeLayer) Exec(_ context.Context, _ execution.Session, text string) (execution.Result, error) {
	f.execs <- text
	return execution.Result{Text: `[{"scope":"global","kind":"fact","text":"The cat is called Mochi"}]`}, nil
}

type fakeBackends struct{}

func (fakeBackends) State() []execution.Backend {
	return []execution.Backend{{Name: "claude", Installed: true, Login: execution.LoginOwn}, {Name: "codex", Login: execution.LoginNone}}
}

func (fakeBackends) Install(_ context.Context, backend string, log io.Writer) error {
	fmt.Fprintf(log, "%s: installing\n", backend)
	return nil
}

func (fakeBackends) SignIn(ctx context.Context, _ string, here bool, d execution.Dialog) error {
	d.Open(execution.LoginPage{URL: "https://login.example/page", Paste: true})
	if code, err := d.Code(ctx); err != nil || code != "the code" || here {
		return errors.New("wrong code")
	}
	return nil
}

func (fakeBackends) Models(_ context.Context, backend string) (execution.Models, error) {
	if backend != "claude" {
		return execution.Models{}, execution.ErrNotInstalled
	}
	return execution.Models{Default: "opus", Models: []execution.Model{{ID: "opus", Name: "Opus"}}}, nil
}

type fixture struct {
	t      *testing.T
	agent  *orchestration.Agent
	layer  *fakeLayer
	local  string // address
	remote string
	token  string
	codes  chan string // shown to the user
	ended  chan error
	stop   context.CancelFunc
}

func start(t *testing.T) *fixture {
	t.Helper()
	h := home.Home{Root: t.TempDir()}
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(h.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	mem, err := memory.Open(h)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, layer: &fakeLayer{execs: make(chan string, 10), added: make(chan string)}, codes: make(chan string, 10), ended: make(chan error, 1)}
	f.agent = &orchestration.Agent{Home: h, Config: home.Defaults(), Store: st, Memory: mem, Layer: f.layer}
	if f.token, err = Token(h); err != nil {
		t.Fatal(err)
	}
	listen := func() net.Listener {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	local, remote := listen(), listen()
	f.local, f.remote = local.Addr().String(), remote.Addr().String()
	ctx, stop := context.WithCancel(context.Background())
	f.stop = stop
	srv := &Server{Agent: f.agent, Backends: fakeBackends{}, Version: "test", Machine: "Test Mac",
		ShowCode: func(_ context.Context, name, code string) bool { f.codes <- code; return name == "refuse me" }}
	go func() { f.ended <- srv.Serve(ctx, local, func(context.Context) net.Listener { return remote }) }()
	t.Cleanup(func() { stop(); <-f.ended; f.ended <- nil; mem.Close(); st.Close() })
	return f
}

func (f *fixture) session() string {
	f.t.Helper()
	s, err := f.agent.NewSession(f.t.Context(), orchestration.Options{Backend: "claude", Origin: Origin})
	if err != nil {
		f.t.Fatal(err)
	}
	return s.ID
}

// anyCert is a client that notes the certificate it sees.
func anyCert(seen *[]byte) *http.Client {
	return &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(s tls.ConnectionState) error {
		sum := sha256.Sum256(s.PeerCertificates[0].Raw)
		*seen = sum[:]
		return nil
	}}}}
}

func call(t *testing.T, c *http.Client, method, url, token string, in, out any) int {
	t.Helper()
	body, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(t.Context(), method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatalf("%s %s: %d %v", method, url, resp.StatusCode, err)
		}
	}
	return resp.StatusCode
}

type conn struct {
	t *testing.T
	*websocket.Conn
	running map[string][]event // from the greeting
}

func (f *fixture) dial() *conn {
	f.t.Helper()
	return f.connect(http.DefaultClient, "http://"+f.local, f.token)
}

func (f *fixture) connect(client *http.Client, base, token string) *conn {
	f.t.Helper()
	ws, _, err := websocket.Dial(f.t.Context(), base+"/v1/stream", &websocket.DialOptions{HTTPClient: client, HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		f.t.Fatal(err)
	}
	c := &conn{t: f.t, Conn: ws}
	var hello struct {
		Type, Machine string
		Running       map[string][]event
	}
	if err := wsjson.Read(f.t.Context(), ws, &hello); err != nil || hello.Type != "hello" || hello.Machine != "Test Mac" {
		f.t.Fatalf("greeting %+v %v", hello, err)
	}
	c.running = hello.Running
	f.t.Cleanup(func() { ws.CloseNow() })
	return c
}

func (c *conn) say(v any) {
	c.t.Helper()
	if err := wsjson.Write(c.t.Context(), c.Conn, v); err != nil {
		c.t.Fatal(err)
	}
}

func (c *conn) next() event {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), 10*time.Second)
	defer cancel()
	var e event
	if err := wsjson.Read(ctx, c.Conn, &e); err != nil {
		c.t.Fatal(err)
	}
	return e
}

// expectEnd is for a connection on which nothing arrives any more.
func (c *conn) expectEnd() {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), 10*time.Second)
	defer cancel()
	if _, data, err := c.Read(ctx); err == nil || ctx.Err() != nil {
		c.t.Errorf("still connected: %s %v", data, err)
	}
}

func (c *conn) expect(kind execution.EventType) event {
	c.t.Helper()
	e := c.next()
	if e.Type != kind {
		c.t.Fatalf("got %+v, want %s", e, kind)
	}
	return e
}

func TestATurnOutlivesTheConnection(t *testing.T) {
	f := start(t)
	id := f.session()
	first := f.dial()
	first.say(request{Session: id, Prompt: "WAIT"})
	if e := first.expect("started"); e.Session != id || e.Text != "WAIT" {
		t.Fatalf("%+v", e)
	}
	first.expect(execution.EventText)
	first.expect(execution.EventText)
	first.CloseNow()

	second := f.dial()
	log := second.running[id]
	if len(log) != 2 || log[0].Type != "started" || log[1].Text != "waiting" {
		t.Fatalf("what was missed: %+v", second.running)
	}
	second.say(request{Session: id, Prompt: "again"})
	if e := second.expect("rejected"); e.Error == nil || e.Error.Code != "busy" {
		t.Fatalf("%+v", e)
	}
	second.say(request{Session: id, Cancel: true})
	e := second.expect("done")
	if e.Error == nil || e.Error.Code != "canceled" || e.Message == nil || e.Message.Text != "waiting" || e.Message.Status != store.Interrupted {
		t.Fatalf("%+v", e)
	}
	second.say(request{Session: id, Prompt: "hi"})
	second.expect("started")
	second.expect(execution.EventText)
	if e := second.expect("done"); e.Error != nil || e.Message.Text != "echo hi" {
		t.Fatalf("%+v", e)
	}
	second.say(request{Session: id, Prompt: "FAIL"})
	second.expect("started")
	if e := second.expect("done"); e.Message != nil || e.Error == nil || e.Error.Code != "login_required" {
		t.Fatalf("%+v", e)
	}
	second.say(request{Session: "nope", Prompt: "hi"})
	if e := second.expect("rejected"); e.Error.Code != "not_found" {
		t.Fatalf("%+v", e)
	}
}

// A client prepares a session before anything is asked in it.
func TestPreparedSessions(t *testing.T) {
	f := start(t)
	warm := func(in map[string]string, want int) (out store.Session) {
		t.Helper()
		if code := call(t, http.DefaultClient, "POST", "http://"+f.local+"/v1/warm", f.token, in, &out); code != want {
			t.Errorf("%v: %d, want %d", in, code, want)
		}
		return out
	}
	listed := func() (ids []string) {
		t.Helper()
		var list []store.Session
		call(t, http.DefaultClient, "GET", "http://"+f.local+"/v1/sessions", f.token, nil, &list)
		for _, s := range list {
			ids = append(ids, s.ID)
		}
		return ids
	}
	s := warm(map[string]string{"backend": "claude", "model": "opus", "permissions": "auto"}, http.StatusAccepted)
	if s.Backend != "claude" || s.Model != "opus" || s.Permissions != "auto" || s.Origin != Origin {
		t.Errorf("%+v", s)
	}
	if again := warm(map[string]string{"session": s.ID}, http.StatusAccepted); again.ID != s.ID {
		t.Errorf("another session: %+v", again)
	}
	warm(map[string]string{"session": "nope"}, http.StatusNotFound)
	warm(map[string]string{"permissions": "whatever"}, http.StatusBadRequest)
	if ids := listed(); len(ids) != 0 {
		t.Errorf("listed before anything was asked: %q", ids)
	}
	c := f.dial()
	c.say(request{Session: s.ID, Prompt: "hi"})
	c.expect("started")
	c.expect(execution.EventText)
	c.expect("done")
	if ids := listed(); len(ids) != 1 || ids[0] != s.ID {
		t.Errorf("listed: %q", ids)
	}
}

func TestApprovals(t *testing.T) {
	f := start(t)
	id := f.session()
	c, other := f.dial(), f.dial()
	run := func(answer string) (question, decided event, text string) {
		t.Helper()
		c.say(request{Session: id, Prompt: "RUN ls"})
		c.expect("started")
		question = c.expect("approval")
		c.say(request{Approval: question.Approval.ID, Answer: answer})
		decided = c.expect("approval")
		text = c.expect(execution.EventText).Text
		c.expect("done")
		return question, decided, text
	}
	q, d, text := run("deny")
	if a := q.Approval; a.Title != "ls" || a.Detail != `command: ls\u202e` || a.Kind != "execute" || a.Grant == "" || a.Answer != "" {
		t.Errorf("question %+v", a)
	}
	if d.Approval.ID != q.Approval.ID || d.Approval.Answer != "deny" || text != "refused" {
		t.Errorf("deny: %+v, %s", d.Approval, text)
	}
	if _, d, text := run("whatever"); d.Approval.Answer != "deny" || text != "refused" {
		t.Errorf("an unknown answer: %+v, %s", d.Approval, text)
	}
	if _, d, text := run("once"); d.Approval.Answer != "once" || text != "ran" {
		t.Errorf("once: %+v, %s", d.Approval, text)
	}
	if _, d, text := run("session"); d.Approval.Answer != "session" || text != "ran" {
		t.Errorf("session: %+v, %s", d.Approval, text)
	}
	c.say(request{Session: id, Prompt: "RUN ls"})
	c.expect("started")
	if e := c.expect(execution.EventText); e.Text != "ran" { // not asked again
		t.Errorf("%+v", e)
	}
	c.expect("done")

	// Another session starts without that permission. The question disappears
	// with the last client that could have answered it, but not with the first.
	id = f.session()
	c.say(request{Session: id, Prompt: "RUN ls"})
	c.expect("started")
	c.expect("approval")
	other.CloseNow()
	time.Sleep(100 * time.Millisecond)
	if n := f.open(id); n != 1 {
		t.Fatalf("%d questions are open", n)
	}
	c.CloseNow()
	f.answered(id, "refused")

	// Nobody is there at all.
	id = f.session()
	var out store.Message
	if code := call(t, http.DefaultClient, "POST", "http://"+f.local+"/v1/sessions/"+id+"/turns", f.token, request{Prompt: "RUN ls"}, &out); code != 200 || out.Text != "refused" {
		t.Errorf("%d %+v", code, out)
	}
}

// open counts what a client that connects now would be asked.
func (f *fixture) open(id string) int {
	f.t.Helper()
	c, n := f.dial(), 0
	defer c.CloseNow()
	for _, e := range c.running[id] {
		if e.Type == orchestration.EventApproval {
			n++
		}
	}
	return n
}

func (f *fixture) answered(id, want string) {
	f.t.Helper()
	for range 100 {
		messages, err := f.agent.Store.Messages(f.t.Context(), id, 0)
		if err != nil {
			f.t.Fatal(err)
		}
		if len(messages) == 2 {
			if messages[1].Text != want {
				f.t.Errorf("answer %q, want %q", messages[1].Text, want)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.t.Error("no answer")
}

func TestPairing(t *testing.T) {
	f := start(t)
	var seen []byte
	c := anyCert(&seen)
	base := "https://" + f.remote
	secret, nonce := rand.Text()+rand.Text(), make([]byte, nonceSize)
	rand.Read(nonce)
	hash := sha256.Sum256([]byte(secret))
	type answer struct {
		ID    string
		Nonce []byte
		Error problem
	}
	ask := func(name string, hash []byte) (a answer, code int) {
		t.Helper()
		code = call(t, c, "POST", base+"/v1/pair", "", map[string]any{"name": name, "token_sha256": hex.EncodeToString(hash), "nonce": nonce}, &a)
		return a, code
	}
	prove := func(a answer, code string, fingerprint []byte) (out struct {
		Client string
		Proof  []byte
		Left   int `json:"attempts_left"`
	}, status int, key []byte) {
		t.Helper()
		key, err := pairingKey(code, fingerprint, hash[:], a.ID, nonce, a.Nonce)
		if err != nil {
			t.Fatal(err)
		}
		status = call(t, c, "POST", base+"/v1/pair/"+a.ID, "", map[string]any{"proof": pairingProof(key, "device", "")}, &out)
		return out, status, key
	}

	if code := call(t, c, "GET", base+"/v1/sessions", secret, nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("before pairing: %d", code)
	}
	if code := call(t, c, "GET", base+"/v1/sessions", f.token, nil, nil); code != http.StatusUnauthorized {
		t.Errorf("the token of this machine works from another one: %d", code)
	}
	if code := call(t, http.DefaultClient, "POST", "http://"+f.local+"/v1/pair", "", nil, nil); code != http.StatusUnauthorized {
		t.Errorf("pairing without TLS: %d", code)
	}

	a, code := ask("Pro\u202e", hash[:])
	if code != http.StatusCreated {
		t.Fatalf("%d %+v", code, a)
	}
	shown := <-f.codes
	var open []PairingRequest
	if call(t, http.DefaultClient, "GET", "http://"+f.local+"/v1/pairing", f.token, nil, &open); len(open) != 1 || open[0].Code != shown || open[0].Name != "Pro" {
		t.Errorf("shown on this machine: %+v", open)
	}
	if out, status, _ := prove(a, "0000-0000", seen); status != http.StatusForbidden || out.Left != 2 {
		t.Errorf("wrong code: %d %+v", status, out)
	}
	// Somebody in between has another certificate.
	if out, status, _ := prove(a, shown, make([]byte, 32)); status != http.StatusForbidden || out.Left != 1 {
		t.Errorf("another certificate: %d %+v", status, out)
	}
	out, status, key := prove(a, strings.ToLower(strings.ReplaceAll(shown, "-", " ")), seen)
	if status != http.StatusOK || !bytes.Equal(out.Proof, pairingProof(key, "hub", out.Client)) {
		t.Fatalf("%d %+v", status, out)
	}
	if _, status, _ := prove(a, shown, seen); status != http.StatusGone {
		t.Errorf("used twice: %d", status)
	}

	var list []Client
	if code := call(t, c, "GET", base+"/v1/clients", secret, nil, &list); code != 200 || len(list) != 1 || list[0].Name != "Pro" || list[0].TokenHash != "" {
		t.Fatalf("after pairing: %d %+v", code, list)
	}
	if code := call(t, http.DefaultClient, "GET", "http://"+f.local+"/v1/sessions", secret, nil, nil); code != http.StatusUnauthorized {
		t.Errorf("a client's token works without TLS: %d", code)
	}
	if code := call(t, c, "GET", base+"/v1/pairing", secret, nil, nil); code != http.StatusNotFound {
		t.Errorf("a client can read codes: %d", code)
	}
	asking, listening := f.connect(c, base, secret), f.connect(c, base, secret)
	if err := (Clients{f.agent.Home}).Remove(list[0].ID); err != nil {
		t.Fatal(err)
	}
	if code := call(t, c, "GET", base+"/v1/sessions", secret, nil, nil); code != http.StatusUnauthorized {
		t.Errorf("after its removal: %d", code)
	}
	// Nor are its open connections of any use.
	id := f.session()
	asking.say(map[string]any{"session": id, "prompt": "hello"})
	asking.expectEnd()
	if said, err := f.agent.Store.Messages(t.Context(), id, 0); err != nil || len(said) != 0 {
		t.Errorf("a removed client started a turn: %+v %v", said, err)
	}
	mine := f.dial()
	mine.say(map[string]any{"session": id, "prompt": "hello"})
	mine.expect(orchestration.EventStarted)
	listening.expectEnd()

	// Refused on this machine; three wrong codes; too many requests.
	a, _ = ask("refuse me", hash[:])
	shown = <-f.codes
	time.Sleep(100 * time.Millisecond)
	if _, status, _ := prove(a, shown, seen); status != http.StatusGone {
		t.Errorf("after it was refused: %d", status)
	}
	a, _ = ask("Pro", hash[:])
	<-f.codes
	for want := 2; want >= 0; want-- {
		if out, _, _ := prove(a, "0000-0000", seen); out.Left != want {
			t.Errorf("attempts left %d, want %d", out.Left, want)
		}
	}
	if _, status, _ := prove(a, "0000-0000", seen); status != http.StatusGone {
		t.Errorf("a fourth attempt: %d", status)
	}
	for i := range 3 {
		if _, code := ask("other", append(hash[:31:31], byte(i))); code != http.StatusCreated {
			t.Fatalf("request %d: %d", i, code)
		}
	}
	if a, code := ask("other", append(hash[:31:31], 9)); code != http.StatusTooManyRequests {
		t.Errorf("a fourth request at a time: %d %+v", code, a)
	}
}

// Amai pairs its devices with the same algorithm and checks these vectors, too.
func TestPairingProofs(t *testing.T) {
	data, err := os.ReadFile("testdata/pairing-proofs.json")
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]string
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	raw := func(name string) []byte {
		b, err := hex.DecodeString(v[name])
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	key, err := pairingKey(v["code"], raw("hubFingerprint"), raw("devicePublicKey"), v["requestID"], raw("deviceNonce"), raw("hubNonce"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pairingProof(key, "device", ""), raw("deviceProof")) || !bytes.Equal(pairingProof(key, "hub", v["deviceID"]), raw("hubProof")) {
		t.Error("the proofs differ")
	}
}

func TestSettings(t *testing.T) {
	f := start(t)
	url := "http://" + f.local + "/v1/settings"
	var got settings
	if call(t, http.DefaultClient, "GET", url, f.token, nil, &got); got.DefaultBackend != "claude" || len(got.Backends) != 2 || len(got.Fingerprint) != 64 || got.Amai.Enabled {
		t.Fatalf("%+v", got)
	}
	if code := call(t, http.DefaultClient, "PATCH", url, f.token, map[string]string{"default_backend": "nonsense"}, nil); code != http.StatusBadRequest {
		t.Errorf("unknown backend: %d", code)
	}
	id, c := f.session(), f.dial()
	sessions := "http://" + f.local + "/v1/sessions"
	for _, at := range []struct{ method, url string }{{"POST", sessions}, {"PATCH", sessions + "/" + id}, {"POST", sessions + "/" + id + "/backend"}} {
		if code := call(t, http.DefaultClient, at.method, at.url, f.token, map[string]string{"backend": "nonsense"}, nil); code != http.StatusBadRequest {
			t.Errorf("unknown backend: %s %s: %d", at.method, at.url, code)
		}
	}
	c.say(request{Session: id, Prompt: "WAIT"})
	c.expect("started")
	if code := call(t, http.DefaultClient, "PATCH", url, f.token, map[string]string{"default_backend": "codex"}, nil); code != http.StatusConflict {
		t.Errorf("during a turn: %d", code)
	}
	c.say(request{Session: id, Cancel: true})
	for c.next().Type != "done" {
	}
	if code := call(t, http.DefaultClient, "PATCH", url, f.token, map[string]any{"default_backend": "codex",
		"amai": amaiSettings{Enabled: true, URL: "https://10.0.0.2:47800/mcp", Fingerprint: strings.Repeat("ab", 32), Token: "hidden"}}, nil); code != http.StatusOK {
		t.Fatalf("%d", code)
	}
	select {
	case err := <-f.ended:
		if !errors.Is(err, ErrRestart) {
			t.Errorf("ended with %v", err)
		}
		f.ended <- nil
	case <-time.After(15 * time.Second): // a connection that was opened and not used holds it up for 5
		t.Fatal("the new settings were not taken up")
	}
	cfg, err := f.agent.Home.LoadConfig()
	if err != nil || cfg.DefaultBackend != "codex" || cfg.Amai.TokenFile != "amai.token" || cfg.Amai.Fingerprint == "" {
		t.Errorf("%+v %v", cfg, err)
	}
	if text, _ := os.ReadFile(f.agent.Home.ConfigFile()); strings.Contains(string(text), "hidden") {
		t.Error("the token is in the configuration")
	}
}

func TestSetupTalksToThePerson(t *testing.T) {
	f := start(t)
	hash := sha256.Sum256([]byte("a client's token"))
	if _, err := (Clients{f.agent.Home}).add("Pro", hash[:]); err != nil {
		t.Fatal(err)
	}
	setup := func(url, token string) string {
		t.Helper()
		var cert []byte
		ws, _, err := websocket.Dial(t.Context(), url+"/v1/backends/claude/setup?login=1", &websocket.DialOptions{
			HTTPClient: anyCert(&cert), HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
		if err != nil {
			t.Fatal(err)
		}
		defer ws.CloseNow()
		var steps []string
		for {
			var s struct {
				Type, Text, URL string
				Paste           bool
			}
			if err := wsjson.Read(t.Context(), ws, &s); err != nil {
				t.Fatal(err)
			}
			steps = append(steps, strings.TrimSpace(s.Type+" "+s.Text+s.URL))
			if s.Paste {
				if err := wsjson.Write(t.Context(), ws, map[string]string{"code": "the code"}); err != nil {
					t.Fatal(err)
				}
			}
			if s.Type == "done" || s.Type == "error" {
				return strings.Join(steps, "|")
			}
		}
	}
	const until = "progress claude: installing|open https://login.example/page|"
	if got := setup("wss://"+f.remote, "a client's token"); got != until+"done" {
		t.Errorf("from another device: %s", got)
	}
	// The fake only accepts a login from another device.
	if got := setup("ws://"+f.local, f.token); got != until+"error" {
		t.Errorf("on this one: %s", got)
	}
}

func TestFinishedConversationsAreRemembered(t *testing.T) {
	f := start(t)
	id := f.session()
	if _, err := f.agent.Turn(t.Context(), id, "my cat is called Mochi and she likes to sleep", orchestration.TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go f.agent.ExtractIdle(ctx, Origin, 10*time.Millisecond, -time.Second)
	select {
	case text := <-f.layer.execs:
		if !strings.Contains(text, "Mochi") {
			t.Errorf("examined:\n%s", text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the conversation was not examined")
	}
	select {
	case <-f.layer.execs:
		t.Error("examined twice")
	case <-time.After(200 * time.Millisecond):
	}
	if list, err := f.agent.Memory.List(); err != nil || len(list) != 1 {
		t.Errorf("%+v %v", list, err)
	}
}

func TestDeletedSessionsAreGone(t *testing.T) {
	f := start(t)
	id, c := f.session(), f.dial()
	url := "http://" + f.local + "/v1/sessions/" + id
	c.say(request{Session: id, Prompt: "WAIT"})
	c.expect("started")
	if code := call(t, http.DefaultClient, "DELETE", url, f.token, nil, nil); code != http.StatusConflict {
		t.Errorf("in use: %d", code)
	}
	c.say(request{Session: id, Cancel: true})
	for c.next().Type != "done" {
	}
	if code := call(t, http.DefaultClient, "DELETE", url, f.token, nil, nil); code != http.StatusNoContent {
		t.Errorf("%d", code)
	}
	if code := call(t, http.DefaultClient, "GET", url+"/messages", f.token, nil, nil); code != http.StatusNotFound {
		t.Errorf("%d", code)
	}
}

func TestPromptsDuringATurn(t *testing.T) {
	f := start(t)
	id, c := f.session(), f.dial()
	c.say(request{Session: id, Prompt: "TAKE"})
	c.expect("started")
	c.expect(execution.EventText)
	for _, text := range []string{"one", "enough"} {
		c.say(request{Session: id, Prompt: text, Add: true})
	}
	// Both are accepted at once, and added in their order.
	var got []string
	for len(got) < 7 {
		e := c.next()
		got = append(got, string(e.Type)+" "+e.Text)
		if e.Type == "done" {
			got[len(got)-1] += e.Message.Text
		}
	}
	for _, want := range [][]string{{"waiting one", "added one", "waiting enough", "added enough", "done got enough"}, {"added one", "text  got one"}, {"added enough", "done got enough"}} {
		at := -1
		for _, w := range want {
			next := slices.Index(got, w)
			if next <= at && !(w == "waiting enough") {
				t.Errorf("%q is not in this order: %q", want, got)
			}
			at = max(at, next)
		}
	}

	// A turn that takes nothing: it is the next one, also for those who join late.
	c.say(request{Session: id, Prompt: "WAIT"})
	c.expect("started")
	c.expect(execution.EventText)
	c.expect(execution.EventText)
	for _, text := range []string{"two", "three"} {
		c.say(request{Session: id, Prompt: text, Add: true})
		if e := c.expect("waiting"); e.Text != text {
			t.Errorf("%+v", e)
		}
	}
	if log := f.dial().running[id]; len(log) != 4 || log[3].Text != "three" {
		t.Errorf("%+v", log)
	}
	c.say(request{Session: id, Cancel: true})
	c.expect("done")
	if e := c.expect("started"); e.Text != "two" {
		t.Errorf("%+v", e)
	}
	if e := c.expect("waiting"); e.Text != "three" {
		t.Errorf("%+v", e)
	}
	var answers []string
	for len(answers) < 2 {
		if e := c.next(); e.Type == "done" {
			answers = append(answers, e.Message.Text)
		}
	}
	if !slices.Equal(answers, []string{"echo two", "echo three"}) {
		t.Errorf("%q", answers)
	}
	c.say(request{Session: id, Prompt: "hi", Add: true}) // nothing runs: a turn of its own
	c.expect("started")
}

func TestFilesOfASession(t *testing.T) {
	f := start(t)
	id, c := f.session(), f.dial()
	url := "http://" + f.local + "/v1/sessions/" + id
	send := func(method, url string, body []byte) (int, []byte, http.Header) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, url, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+f.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, data, resp.Header
	}
	code, data, _ := send("POST", url+"/files?name=%E5%9B%BE%20index.html", []byte("<html>"))
	var file store.File
	if err := json.Unmarshal(data, &file); err != nil || code != http.StatusCreated || file.Name != "图 index.html" || file.Size != 6 {
		t.Fatalf("%d %s", code, data)
	}
	c.say(request{Session: id, Prompt: "look", Files: []string{file.ID}})
	if e := c.expect("started"); len(e.Files) != 1 || e.Files[0] != file {
		t.Errorf("%+v", e)
	}
	for c.next().Type != "done" {
	}
	var messages []store.Message
	call(t, http.DefaultClient, "GET", url+"/messages", f.token, nil, &messages)
	if len(messages) != 2 || len(messages[0].Files) != 1 || messages[1].Files != nil {
		t.Errorf("%+v", messages)
	}
	if code, data, header := send("GET", url+"/files/"+file.ID, nil); code != 200 || string(data) != "<html>" || header.Get("Content-Type") != "text/html" || header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("%d %s %v", code, data, header)
	}
	c.say(request{Session: id, Prompt: "look", Files: []string{"nope"}})
	if e := c.expect("rejected"); e.Error.Code != "no_file" {
		t.Errorf("%+v", e)
	}
	c.say(request{Session: id})
	if e := c.expect("rejected"); e.Error.Code != "bad_request" {
		t.Errorf("%+v", e)
	}
	if code, data, _ := send("POST", url+"/files?name=x", make([]byte, maxFile+1)); code != http.StatusRequestEntityTooLarge || !strings.Contains(string(data), "too_large") {
		t.Errorf("%d %s", code, data)
	}
	s, err := f.agent.Store.Session(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.agent.Home.Expand(s.Workspace), "a.svg"), []byte("<svg/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, header := send("GET", url+"/picture?path=a.svg", nil); code != 200 || header.Get("Content-Type") != "image/svg+xml" {
		t.Errorf("%d %v", code, header)
	}
	if code, data, _ := send("GET", url+"/picture?path=/etc/hosts", nil); code != http.StatusNotFound || !strings.Contains(string(data), "no_file") {
		t.Errorf("%d %s", code, data)
	}
}

func TestSessionsCanBeRenamedAndFound(t *testing.T) {
	f := start(t)
	id := f.session()
	f.session()
	if _, err := f.agent.Turn(t.Context(), id, "where is the heron?", orchestration.TurnOptions{}); err != nil {
		t.Fatal(err)
	}
	url := "http://" + f.local + "/v1/sessions"
	var s store.Session
	if code := call(t, http.DefaultClient, "PATCH", url+"/"+id, f.token, map[string]string{"title": " Birds\n of  Kyoto ", "effort": "high"}, &s); code != 200 || s.Title != "Birds of Kyoto" || s.Effort != "high" {
		t.Errorf("%d %+v", code, s)
	}
	if call(t, http.DefaultClient, "PATCH", url+"/"+id, f.token, map[string]string{"permissions": "deny-all"}, &s); s.Title != "Birds of Kyoto" || s.Effort != "high" {
		t.Errorf("%+v", s)
	}
	var found []store.Found
	if call(t, http.DefaultClient, "GET", url+"?q=Heron", f.token, nil, &found); len(found) != 1 || found[0].ID != id || found[0].Match != "echo where is the heron?" {
		t.Errorf("%+v", found)
	}
	s = store.Session{}
	if call(t, http.DefaultClient, "PATCH", url+"/"+id, f.token, map[string]string{"backend": "codex"}, &s); s.Backend != "codex" || s.Effort != "" {
		t.Errorf("%+v", s)
	}
}
