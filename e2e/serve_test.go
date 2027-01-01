package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// service is a running `serve`, as one of its clients knows it.
type service struct {
	t      *testing.T
	base   string // http://… or https://…
	token  string
	client *http.Client
	log    string // file
	stop   func()
}

func (m *machine) serve(args ...string) *service {
	m.t.Helper()
	log, err := os.Create(filepath.Join(m.t.TempDir(), "log"))
	if err != nil {
		m.t.Fatal(err)
	}
	cmd := m.command(m.t.Context(), append([]string{"serve"}, args...)...)
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	s := &service{t: m.t, client: http.DefaultClient, log: log.Name(), stop: func() {
		m.t.Helper()
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			m.t.Fatal(err)
		}
		if err := cmd.Wait(); err != nil {
			data, _ := os.ReadFile(log.Name())
			m.t.Errorf("serve did not stop cleanly: %v\n%s", err, data)
		}
	}}
	s.base = "http://" + s.logged("address", 1)
	eventually(m.t, 10*time.Second, func() bool { // the address is logged before the first token is made
		token, err := os.ReadFile(filepath.Join(m.home, "credentials", "api-token"))
		s.token = strings.TrimSpace(string(token))
		return err == nil && s.token != ""
	})
	return s
}

// logged waits until the service has logged a value n times and returns the last one.
func (s *service) logged(key string, n int) (value string) {
	s.t.Helper()
	eventually(s.t, 10*time.Second, func() bool {
		data, _ := os.ReadFile(s.log)
		found := regexp.MustCompile(key+`=(\S+)`).FindAllSubmatch(data, -1)
		if len(found) >= n {
			value = string(found[n-1][1])
		}
		return value != ""
	})
	return value
}

func (s *service) call(method, path, body string, out any) int {
	s.t.Helper()
	req, err := http.NewRequestWithContext(s.t.Context(), method, s.base+path, strings.NewReader(body))
	if err != nil {
		s.t.Fatal(err)
	}
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			s.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, data)
		}
	}
	return resp.StatusCode
}

func (s *service) newSession(workspace string) string {
	s.t.Helper()
	var out struct{ ID string }
	if code := s.call("POST", "/v1/sessions", fmt.Sprintf(`{"workspace":%q}`, workspace), &out); code != http.StatusCreated {
		s.t.Fatalf("create session: %d", code)
	}
	return out.ID
}

type event struct {
	Type, Session, Text, Machine string
	Running                      map[string][]event
	Tool                         struct{ ID, Name, Kind, Status, Detail, Result string }
	Approval                     struct{ ID, Title, Detail, Kind, Machine, Grant, Answer string }
	Message                      struct{ Text, Status string }
	Error                        struct{ Code string }
}

// stream is the connection of an interactive client.
type stream struct {
	*service
	conn  *websocket.Conn
	hello event
}

func (s *service) stream() *stream {
	s.t.Helper()
	conn, _, err := websocket.Dial(s.t.Context(), "ws"+strings.TrimPrefix(s.base, "http")+"/v1/stream",
		&websocket.DialOptions{HTTPClient: s.client, HTTPHeader: http.Header{"Authorization": {"Bearer " + s.token}}})
	if err != nil {
		s.t.Fatal(err)
	}
	conn.SetReadLimit(1 << 20)
	s.t.Cleanup(func() { conn.CloseNow() })
	c := &stream{service: s, conn: conn}
	if c.hello = c.next(); c.hello.Type != "hello" || c.hello.Machine == "" {
		s.t.Fatalf("greeting: %+v", c.hello)
	}
	return c
}

func (c *stream) say(format string, args ...any) {
	c.t.Helper()
	if err := c.conn.Write(c.t.Context(), websocket.MessageText, fmt.Appendf(nil, format, args...)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *stream) next() (e event) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), time.Minute)
	defer cancel()
	if err := wsjson.Read(ctx, c.conn, &e); err != nil {
		c.t.Fatal(err)
	}
	return e
}

// until returns what happens up to an event of this type, in short form.
func (c *stream) until(kind string) (last event, seen string) {
	c.t.Helper()
	return c.untilIn("", kind)
}

// untilIn does the same for one session of several.
func (c *stream) untilIn(session, kind string) (last event, seen string) {
	c.t.Helper()
	var all []string
	for {
		if last = c.next(); session != "" && last.Session != session {
			continue
		}
		all = append(all, strings.TrimRight(last.Type+":"+last.Text+last.Tool.Status+last.Approval.Answer+last.Message.Text+last.Error.Code, ":"))
		if last.Type == kind {
			return last, strings.Join(all, " ")
		}
		if last.Type == "done" {
			c.t.Fatalf("the turn ended before %s: %s", kind, strings.Join(all, " "))
		}
	}
}

func TestServe(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.run("job", "add", "once", "REPORT", "-s", "at "+time.Now().Add(4*time.Second).Format(time.RFC3339))
	s := m.serve("--listen", "127.0.0.1:0")
	if code := (&service{t: t, base: s.base, client: s.client}).call("GET", "/v1/sessions", "", nil); code != http.StatusUnauthorized {
		t.Errorf("without a token: %d", code)
	}
	id := s.newSession(m.ws)
	var answer struct{ Text string }
	if code := s.call("POST", "/v1/sessions/"+id+"/turns", `{"prompt":"over http"}`, &answer); code != 200 || answer.Text != "echo: over http" {
		t.Errorf("turn: %d %v", code, answer)
	}

	c := s.stream()
	c.say(`{"session":%q,"prompt":"SEEN over http"}`, id)
	if _, seen := c.until("done"); seen != "started:SEEN over http text:yes done:yes" {
		t.Errorf("turn: %s", seen)
	}
	// What the user is looking at reaches the backend, and an image where it can be seen.
	c.say(`{"session":%q,"prompt":"SEEN a quiet window","context":"a quiet window"}`, id)
	if _, seen := c.until("done"); !strings.HasSuffix(seen, "done:yes") {
		t.Errorf("context: %s", seen)
	}
	c.say(`{"session":%q,"prompt":"LOOK","images":[{"mime":"image/png","data":"AAAA"}]}`, id)
	if _, seen := c.until("done"); !strings.HasSuffix(seen, "done:sees image/png of 3 bytes") {
		t.Errorf("image: %s", seen)
	}
	if code := s.call("POST", "/v1/sessions/"+id+"/backend", `{"backend":"two"}`, nil); code != 200 {
		t.Errorf("switch: %d", code)
	}
	c.say(`{"session":%q,"prompt":"LOOK","images":[{"mime":"image/png","data":"AAAA"}]}`, id)
	if _, seen := c.until("done"); !strings.HasSuffix(seen, "done:sees") {
		t.Errorf("image for an agent without eyes: %s", seen)
	}

	// Who answers, and what they may do, can change between two turns.
	var offer struct {
		Default string
		Models  []struct{ ID, Name string }
	}
	if code := s.call("GET", "/v1/backends/two/models", "", &offer); code != 200 || offer.Default != "small" || len(offer.Models) != 2 || offer.Models[1].Name != "Large" {
		t.Errorf("models: %d %+v", code, offer)
	}
	var changed struct{ Backend, Model, Permissions string }
	for _, step := range [][3]string{
		{`{"model":"large"}`, "MODEL", "model large"},
		{`{"permissions":"approve-all"}`, "EDIT", "edit allowed"},
		{`{"backend":"one","permissions":"approve-reads"}`, "MODEL", "model small"},
		{`{"backend":"two","model":"small"}`, "MODEL", "model small"},
	} {
		if code := s.call("PATCH", "/v1/sessions/"+id, step[0], &changed); code != 200 {
			t.Errorf("%s: %d", step[0], code)
		}
		c.say(`{"session":%q,"prompt":%q}`, id, step[1])
		if _, seen := c.until("done"); !strings.HasSuffix(seen, "done:"+step[2]) {
			t.Errorf("%s: %s", step[0], seen)
		}
	}
	if changed.Backend != "two" || changed.Model != "small" || changed.Permissions != "approve-reads" {
		t.Errorf("changed: %+v", changed)
	}
	if code := s.call("PATCH", "/v1/sessions/"+id, `{"permissions":"whatever"}`, nil); code != http.StatusBadRequest {
		t.Errorf("unknown permissions: %d", code)
	}

	// A question and its answer.
	c.say(`{"session":%q,"prompt":"RUN make tea"}`, id)
	question, _ := c.until("approval")
	if a := question.Approval; a.Title != "make tea" || a.Kind != "execute" || a.Grant == "" {
		t.Errorf("question: %+v", a)
	}
	c.say(`{"approval":%q,"answer":"session"}`, question.Approval.ID)
	if _, seen := c.until("done"); !strings.Contains(seen, "approval:session ") || !strings.HasSuffix(seen, "tool_update:completed text:run allowed done:run allowed") {
		t.Errorf("allowed: %s", seen)
	}
	c.say(`{"session":%q,"prompt":"RUN make tea"}`, id)
	if _, seen := c.until("done"); strings.Contains(seen, "approval") || !strings.HasSuffix(seen, "done:run allowed") {
		t.Errorf("allowed for the session: %s", seen)
	}
	c.say(`{"session":%q,"prompt":"RUN make coffee"}`, id)
	question, _ = c.until("approval")
	c.say(`{"approval":%q,"answer":"deny"}`, question.Approval.ID)
	if _, seen := c.until("done"); !strings.Contains(seen, "approval:deny") || !strings.HasSuffix(seen, "done:run refused") {
		t.Errorf("refused: %s", seen)
	}

	// The connection breaks while a turn runs. Another one takes over.
	c.say(`{"session":%q,"prompt":"SLEEP"}`, id)
	c.until("started")
	c.conn.CloseNow()
	time.Sleep(2 * time.Second)
	c = s.stream()
	if log := c.hello.Running[id]; len(log) != 1 || log[0].Text != "SLEEP" {
		t.Errorf("after coming back: %+v", c.hello)
	}
	c.say(`{"session":%q,"cancel":true}`, id)
	if _, seen := c.until("done"); seen != "done:canceled" {
		t.Errorf("cancel: %s", seen)
	}

	eventually(t, 40*time.Second, func() bool { return strings.Contains(m.run("job", "runs", "once"), "echo: REPORT") })
	if n := strings.Count(m.run("job", "runs", "once"), "ok"); n != 1 {
		t.Errorf("the job ran %d times", n)
	}
	s.stop()
}

// A picture of one pixel.
const pixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

func (s *service) upload(session, name, base64Data string) string {
	s.t.Helper()
	data, err := base64.StdEncoding.DecodeString(base64Data)
	if err != nil {
		s.t.Fatal(err)
	}
	var file struct{ ID string }
	if code := s.call("POST", "/v1/sessions/"+session+"/files?name="+url.QueryEscape(name), string(data), &file); code != http.StatusCreated {
		s.t.Fatalf("upload: %d", code)
	}
	return file.ID
}

// The user sends files, and more while the backend is at work.
func TestFilesAndMessagesDuringATurn(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	s := m.serve("--listen", "127.0.0.1:0")
	id, c := s.newSession(m.ws), s.stream()
	file := s.upload(id, "a b.png", pixel)
	c.say(`{"session":%q,"prompt":"LOOK","files":[%q]}`, id, file)
	if _, seen := c.until("done"); !strings.HasSuffix(seen, "done:sees image/png of 70 bytes") {
		t.Errorf("picture: %s", seen)
	}
	// It may be read without asking, unlike anything next to the session's files.
	path := filepath.Join(m.home, "files", id, file, "a b.png")
	c.say(`{"session":%q,"prompt":%q}`, id, "READ "+path)
	if _, seen := c.until("done"); strings.Contains(seen, "approval") || !strings.HasSuffix(seen, "done:read allowed") {
		t.Errorf("file: %s", seen)
	}
	c.say(`{"session":%q,"prompt":%q}`, id, "READ "+filepath.Join(m.home, "files", "another", "x.png"))
	question, _ := c.until("approval")
	c.say(`{"approval":%q,"answer":"deny"}`, question.Approval.ID)
	c.until("done")

	c.say(`{"session":%q,"prompt":"TAKE"}`, id)
	c.until("started") // the backend is not there yet
	c.say(`{"session":%q,"prompt":"and this","files":[%q],"add":true}`, id, file)
	done, seen := c.until("done")
	if !strings.Contains(seen, "waiting:and this") || !strings.Contains(seen, "added:and this text:\n\ntook: ") || !strings.HasSuffix(done.Message.Text, "and this+") {
		t.Errorf("added: %s", seen)
	}
	var messages []struct{ Role, Text, Status string }
	s.call("GET", "/v1/sessions/"+id+"/messages?after=6", "", &messages)
	if len(messages) != 4 || messages[1].Text != "waiting" || messages[2].Text != "and this" || messages[3].Status != "complete" {
		t.Errorf("messages: %+v", messages)
	}

	// An agent that cannot do that gets it afterwards.
	s.call("PATCH", "/v1/sessions/"+id, `{"backend":"two"}`, nil)
	c.say(`{"session":%q,"prompt":"TAKE"}`, id)
	c.until("text")
	c.say(`{"session":%q,"prompt":"SEEN and this","add":true}`, id)
	c.until("waiting")
	time.Sleep(time.Second)
	c.say(`{"session":%q,"cancel":true}`, id)
	c.until("done")
	if _, seen := c.until("done"); seen != "started:SEEN and this text:yes done:yes" {
		t.Errorf("afterwards: %s", seen)
	}
	s.stop()
}

func (s *service) warm(format string, args ...any) string {
	s.t.Helper()
	var out struct{ ID string }
	if code := s.call("POST", "/v1/warm", fmt.Sprintf(format, args...), &out); code != http.StatusAccepted {
		s.t.Fatalf("warm: %d", code)
	}
	return out.ID
}

// A client has the backend started before the user has written anything.
func TestWarm(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	s := m.serve("--listen", "127.0.0.1:0")
	defer s.stop()
	c := s.stream()
	native := func() int {
		files, err := filepath.Glob(filepath.Join(m.mock, "one", "*.json"))
		if err != nil {
			t.Fatal(err)
		}
		return len(files)
	}
	ask := func(id, prompt, want string) {
		t.Helper()
		c.say(`{"session":%q,"prompt":%q}`, id, prompt)
		if _, seen := c.untilIn(id, "done"); seen != fmt.Sprintf("started:%s text:%s done:%[2]s", prompt, want) {
			t.Errorf("%s: %s", prompt, seen)
		}
	}
	id := s.warm(`{"workspace":%q}`, m.ws)
	eventually(t, 10*time.Second, func() bool { return native() == 1 })
	ask(id, "SEEN warm up", "no") // it was not for the agent
	ask(s.warm(`{"session":%q}`, id), "SEEN SEEN warm up", "yes")
	if n := native(); n != 1 {
		t.Errorf("%d sessions of the backend for one conversation", n)
	}
	// Asked at once, and only after the backend has given up waiting.
	ask(s.warm(`{"workspace":%q}`, m.ws), "hi", "echo: hi")
	id = s.warm(`{"workspace":%q}`, m.ws)
	time.Sleep(4 * time.Second)
	ask(id, "hi", "echo: hi")
	// Who answers can still change, as the process is running.
	id = s.warm(`{"workspace":%q}`, m.ws)
	s.call("PATCH", "/v1/sessions/"+id, `{"model":"large","permissions":"approve-all"}`, nil)
	ask(id, "MODEL", "model large")
}

// A client on another device pairs with a code, works over TLS, changes the
// settings and is locked out again.
func TestRemoteClient(t *testing.T) {
	t.Parallel()
	m := newMachine(t)
	m.appendConfig(fmt.Sprintf("\n[server]\nlisten = %q\nremote = %q\n", freeAddress(t), freeAddress(t)))
	s := m.serve()

	var fingerprint []byte
	far := &service{t: t, base: "https://" + s.logged("remote", 1), log: s.log,
		client: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, VerifyConnection: func(c tls.ConnectionState) error {
			sum := sha256.Sum256(c.PeerCertificates[0].Raw)
			if fingerprint == nil {
				fingerprint = sum[:]
			}
			if !bytes.Equal(fingerprint, sum[:]) {
				return fmt.Errorf("another certificate")
			}
			return nil
		}}}}}
	if far.token = s.token; far.call("GET", "/v1/sessions", "", nil) != http.StatusUnauthorized {
		t.Error("the local token works from outside")
	}
	secret, nonce := rand.Text()+rand.Text(), make([]byte, 32)
	rand.Read(nonce)
	hash := sha256.Sum256([]byte(secret))
	var offer struct {
		ID    string
		Nonce []byte
	}
	if code := far.call("POST", "/v1/pair", string(mustJSON(t, map[string]any{"name": "Test App", "token_sha256": hex.EncodeToString(hash[:]), "nonce": nonce})), &offer); code != http.StatusCreated {
		t.Fatalf("pair: %d", code)
	}
	key, err := pbkdf2.Key(sha256.New, m.pairingCode(), transcript("amai-pair-v1", fingerprint, hash[:], offer.ID, nonce, offer.Nonce), 200_000, 32)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(text string) []byte {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(text))
		return mac.Sum(nil)
	}
	var paired struct {
		Client string
		Proof  []byte
	}
	if code := far.call("POST", "/v1/pair/"+offer.ID, string(mustJSON(t, map[string]any{"proof": sign("amai-pair-v1 device")})), &paired); code != http.StatusOK || !hmac.Equal(paired.Proof, sign("amai-pair-v1 hub\x00"+paired.Client)) {
		t.Fatalf("prove: %d %+v", code, paired)
	}
	far.token = secret

	id := far.newSession("")
	c := far.stream()
	c.say(`{"session":%q,"prompt":"hello"}`, id)
	if _, seen := c.until("done"); !strings.HasSuffix(seen, "done:echo: hello") {
		t.Errorf("turn: %s", seen)
	}

	var settings struct {
		DefaultBackend string `json:"default_backend"`
		Permissions    string
		Backends       []struct{ Name string }
	}
	if far.call("GET", "/v1/settings", "", &settings); settings.DefaultBackend != "one" || settings.Permissions != "approve-reads" {
		t.Errorf("settings: %+v", settings)
	}
	if code := far.call("PATCH", "/v1/settings", `{"default_backend":"two"}`, nil); code != http.StatusOK {
		t.Fatalf("change settings: %d", code)
	}
	s.logged("remote", 2) // it is back with the new settings
	if far.call("GET", "/v1/settings", "", &settings); settings.DefaultBackend != "two" {
		t.Errorf("settings after the change: %+v", settings)
	}
	c = far.stream()
	c.say(`{"session":%q,"prompt":"SEEN hello"}`, id)
	if _, seen := c.until("done"); !strings.HasSuffix(seen, "done:yes") {
		t.Errorf("the conversation goes on: %s", seen)
	}

	list := m.run("clients", "list")
	if !strings.Contains(list, "Test App") || strings.Contains(list, hex.EncodeToString(hash[:])) {
		t.Errorf("clients: %s", list)
	}
	m.run("clients", "rm", paired.Client)
	if code := far.call("GET", "/v1/sessions", "", nil); code != http.StatusUnauthorized {
		t.Errorf("after its removal: %d", code)
	}
	s.stop()
}

// pairingCode reads the code where the user would.
func (m *machine) pairingCode() string {
	m.t.Helper()
	cmd := m.command(m.t.Context(), "clients", "pair")
	out, err := cmd.StdoutPipe()
	if err != nil {
		m.t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	for lines := bufio.NewScanner(out); lines.Scan(); {
		if m := regexp.MustCompile(`"Test App" .*: (\w{4}-\w{4})$`).FindStringSubmatch(lines.Text()); m != nil {
			return strings.ReplaceAll(m[1], "-", "")
		}
	}
	m.t.Fatal("no code is shown")
	return ""
}

func freeAddress(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

func transcript(protocol string, fingerprint, client []byte, id string, theirs, ours []byte) []byte {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(protocol), fingerprint, client, []byte(id), theirs, ours} {
		_ = binary.Write(h, binary.BigEndian, uint32(len(part)))
		h.Write(part)
	}
	return h.Sum(nil)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
