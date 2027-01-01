package acpx

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"

	"amai-agent/internal/app/home"
	"amai-agent/internal/execution"
	"amai-agent/internal/execution/capability/mcp"
	"amai-agent/internal/execution/capability/skill"
)

// gate decides the permission requests of one turn. It lives in the process
// that runs the turn, where the session's permissions and the user are.
type gate struct {
	turn      string // marks this turn's prompt, see turnKey
	mode      string
	effort    string
	kinds     []string // actions allowed on top of the mode
	servers   []string // name prefixes of the tools that ask by themselves, see AskTool
	tools     []string // full names of those that need no approval
	workspace string
	readable  []string // directories that may be read without asking
	judged    bool     // the backend judges calls of tools by itself, as it judges its own actions

	doubting sync.Mutex
	doubts   []doubt // what it wanted to be asked about, see decideDevice

	mu      *sync.Mutex // held while asking or emitting
	approve func(context.Context, execution.Permission) bool
	emit    func(execution.Event)
}

// permissionRequest is the part of ACP's session/request_permission we use.
type permissionRequest struct {
	Turn     string    `json:"turn"` // not a request: the relay asks if this turn runs here, in auto mode and with what effort, and wants to notice its end
	Tool     *toolCall `json:"tool"` // from one of our tool servers and not from an agent
	ToolCall struct {
		Name      string         `json:"name"`
		Title     string         `json:"title"`
		Kind      string         `json:"kind"`
		RawInput  map[string]any `json:"rawInput"`
		Locations []location     `json:"locations"`
	} `json:"toolCall"`
	Meta struct {
		MCP bool `json:"is_mcp_tool_approval"` // from Codex, which does not say which tool it is about
	} `json:"_meta"`
}

// doubt is a call on a device of the user that the backend did not let pass.
type doubt struct {
	tool      string
	arguments map[string]any
}

// toolCall is what a tool server was asked to do.
type toolCall struct {
	Server    string          `json:"server"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Device    string          `json:"device,omitempty"` // the user's device where we have to decide as about this computer
}

type location struct {
	Path string `json:"path"`
}

func (l *Layer) newGate(s execution.Session, approve func(context.Context, execution.Permission) bool, emit func(execution.Event), mu *sync.Mutex) (*gate, error) {
	mode, kinds, err := home.SplitPermissions(s.Permissions)
	if err != nil {
		return nil, err
	}
	g := &gate{turn: rand.Text(), mode: mode, effort: s.Effort, kinds: kinds, workspace: s.Workspace, readable: []string{s.Workspace, l.Home.SkillsDir(), l.Home.FilesDir(s.Tag)},
		mu: mu, approve: approve, emit: emit, judged: mode == home.Auto && adapterFor(s.Backend).judgesTools()}
	for _, v := range skill.Find(l.Home, l.Config, s.Workspace).Skills {
		g.readable = append(g.readable, v.Dir())
	}
	for _, srv := range l.Servers(s) {
		g.servers = append(g.servers, mcp.Tool(srv.Name, ""))
		for _, tool := range srv.Approve {
			g.tools = append(g.tools, mcp.Tool(srv.Name, tool))
		}
	}
	return g, nil
}

// gatePath is short, because socket paths are limited to about 100 bytes, and
// the same for every process, because a warm agent outlives the one that
// started it.
func (l *Layer) gatePath(s execution.Session) string {
	hash := func(v string) string {
		sum := sha256.Sum256([]byte(v))
		return hex.EncodeToString(sum[:8])
	}
	return filepath.Join("/tmp", "amai-agent-"+hash(l.Home.Root), hash(s.Name+"/"+s.Backend)+".sock")
}

// listen serves requests until the returned function is called.
func (g *gate) listen(ctx context.Context, path string) (func(), error) {
	dir := filepath.Dir(path)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	// Whoever can write here can approve actions.
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is not a private directory of this user", dir)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) { // left behind by a crash; the session lock is ours
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { g.serve(ctx, conn) })
		}
	})
	return func() {
		cancel()
		ln.Close()
		wg.Wait()
	}, nil
}

func (g *gate) serve(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	dec := json.NewDecoder(conn)
	var req permissionRequest
	if dec.Decode(&req) != nil {
		return
	}
	go func() { // the relay hangs up when the question is withdrawn
		_, _ = io.Copy(io.Discard, conn)
		cancel()
	}()
	if req.Turn != "" {
		mine := req.Turn == g.turn
		enc := json.NewEncoder(conn)
		if enc.Encode(mine) == nil && mine && enc.Encode(g.mode == home.Auto) == nil && enc.Encode(g.effort) == nil {
			<-ctx.Done()
		}
		return
	}
	allowed := false
	if req.Tool != nil {
		allowed = g.decideTool(ctx, *req.Tool)
	} else {
		allowed = g.decide(ctx, req)
	}
	_ = json.NewEncoder(conn).Encode(allowed) // whoever is gone has already refused
}

func (g *gate) decide(ctx context.Context, req permissionRequest) bool {
	if tool, ok := strings.CutPrefix(req.ToolCall.Name, mcp.Tool(mcp.AmaiName, "")); ok && g.judged && slices.Contains(mcp.AmaiDeviceTools, tool) {
		g.doubting.Lock()
		g.doubts = append(g.doubts, doubt{req.ToolCall.Name, req.ToolCall.RawInput})
		g.doubting.Unlock()
	}
	if g.allowed(req) {
		return true
	}
	p := g.describe(req)
	return g.ask(ctx, p, !req.Meta.MCP)
}

// decideTool decides on a call as the tool server received it. Neither the
// kinds a job allows nor a hint of the server cover it: what a tool does is only
// known to whoever configured it.
func (g *gate) decideTool(ctx context.Context, c toolCall) bool {
	if c.Device != "" {
		return g.decideDevice(ctx, c)
	}
	name := mcp.Tool(c.Server, c.Name)
	if g.mode == home.ApproveAll || slices.Contains(g.tools, name) {
		return true
	}
	var req permissionRequest
	req.ToolCall.Name, req.ToolCall.Title, req.ToolCall.Kind = name, name, "other"
	dec := json.NewDecoder(bytes.NewReader(c.Arguments))
	dec.UseNumber()
	known := dec.Decode(&req.ToolCall.RawInput) == nil
	return g.ask(ctx, g.describe(req), known)
}

// decideDevice decides on a call that acts on another device of the user, where
// they want the session to have the permissions it has on this computer. A
// command there is treated as one of the backend's own here.
func (g *gate) decideDevice(ctx context.Context, c toolCall) bool {
	var args map[string]any
	if json.Unmarshal(c.Arguments, &args) != nil || args == nil {
		return false
	}
	var req permissionRequest
	name := mcp.Tool(c.Server, c.Name)
	req.ToolCall.Name, req.ToolCall.Title, req.ToolCall.Kind = name, name, "other"
	command, _ := args["command"].(string)
	if c.Name == "run_command" {
		first, _, more := strings.Cut(strings.TrimSpace(command), "\n")
		if more {
			first += " …"
		}
		req.ToolCall.Title, req.ToolCall.Kind = first, "execute"
	}
	if g.mode == home.ApproveAll || g.mode != home.DenyAll && slices.Contains(g.kinds, req.ToolCall.Kind) || g.judged && !g.doubted(name, args) {
		return true
	}
	req.ToolCall.RawInput = maps.Clone(args)
	req.ToolCall.RawInput["device"] = c.Device
	p := g.describe(req)
	p.Machine, p.Grant = c.Device, fmt.Sprintf("using %s on %q", name, c.Device)
	if c.Name == "run_command" {
		p.Grant = fmt.Sprintf("running exactly on %q", c.Device)
		if dir, _ := args["working_directory"].(string); dir != "" {
			p.Grant += " in " + dir
		}
		p.Grant += ": " + command
	}
	return g.ask(ctx, p, true)
}

// doubted reports whether the backend wanted this call to be asked about. What
// it let pass does not come by here before, so as long as something it doubted
// has not turned up, nothing else is taken for let pass either.
func (g *gate) doubted(tool string, arguments map[string]any) bool {
	g.doubting.Lock()
	defer g.doubting.Unlock()
	if len(g.doubts) == 0 {
		return false
	}
	if i := slices.IndexFunc(g.doubts, func(d doubt) bool { return d.tool == tool && reflect.DeepEqual(d.arguments, arguments) }); i >= 0 {
		g.doubts = slices.Delete(g.doubts, i, i+1)
	}
	return true
}

// ask puts an action to the user if they can be asked.
func (g *gate) ask(ctx context.Context, p execution.Permission, possible bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	if possible && (g.mode == home.ApproveReads || g.mode == home.Auto) && g.approve != nil && g.approve(ctx, p) && ctx.Err() == nil {
		return true // an answer that comes after the question was withdrawn does not count
	}
	g.emit(execution.Event{Type: execution.EventDenied, Text: p.Title})
	return false
}

// allowed applies the session's permissions. Everything is matched exactly and
// on fields the model does not control: a shell command's title is its text.
func (g *gate) allowed(req permissionRequest) bool {
	call := req.ToolCall
	if call.Kind != "execute" && slices.ContainsFunc(g.servers, func(prefix string) bool { return strings.HasPrefix(call.Name, prefix) }) {
		return true
	}
	if req.Meta.MCP {
		return g.mode == home.ApproveAll
	}
	switch g.mode {
	case home.ApproveAll:
		return true
	case home.ApproveReads, home.Auto:
		return slices.Contains(g.kinds, call.Kind) || (call.Kind == "read" || call.Kind == "search") && g.inside(req, g.readable...)
	}
	return false
}

// inside reports whether an action names its files and all are in the given
// directories, after following symbolic links.
func (g *gate) inside(req permissionRequest, dirs ...string) bool {
	for _, loc := range req.ToolCall.Locations {
		path := loc.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(g.workspace, path)
		}
		path = resolve(path)
		if !slices.ContainsFunc(dirs, func(dir string) bool {
			rel, err := filepath.Rel(resolve(dir), path)
			return err == nil && filepath.IsLocal(rel)
		}) {
			return false
		}
	}
	return len(req.ToolCall.Locations) > 0
}

// resolve follows symbolic links in the part of a path that exists.
func resolve(path string) string {
	path = filepath.Clean(path)
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path
	}
	return filepath.Join(resolve(parent), filepath.Base(path))
}

func (g *gate) describe(req permissionRequest) execution.Permission {
	call := req.ToolCall
	p := execution.Permission{Title: call.Title, Kind: call.Kind}
	if p.Title == "" {
		p.Title = call.Name
	}
	if req.Meta.MCP {
		p.Title = "a tool of an MCP server that is not from here"
	}
	text := func(key string) string { v, _ := call.RawInput[key].(string); return v }
	p.Detail = details(p.Title, call.Locations, call.RawInput)

	switch {
	case call.Kind == "edit" && g.inside(req, g.workspace) && !hidden(req, g.workspace):
		p.Grant = "editing files in " + g.workspace
	case call.Kind == "execute" && text("command") != "":
		p.Grant = "running exactly: " + text("command")
	case call.Kind == "fetch" && text("url") != "":
		if u, err := url.Parse(text("url")); err == nil && u.Host != "" {
			p.Grant = "fetching from " + u.Host
		}
	case (call.Kind == "fetch" || strings.HasPrefix(call.Name, "mcp__")) && call.Name != "":
		p.Grant = "using " + call.Name
	}
	return p
}

// details is everything that an action was given and its title does not say.
func details(title string, locations []location, input map[string]any) string {
	var b strings.Builder
	for _, loc := range locations {
		fmt.Fprintf(&b, "path: %s\n", loc.Path)
	}
	for _, key := range slices.Sorted(maps.Keys(input)) {
		v, ok := input[key].(string)
		if !ok {
			data, err := json.Marshal(input[key])
			if err != nil {
				continue
			}
			v = string(data)
		}
		if v != title && !slices.ContainsFunc(locations, func(l location) bool { return l.Path == v }) {
			fmt.Fprintf(&b, "%s: %s\n", key, v)
		}
	}
	return strings.TrimSpace(b.String())
}

// hidden reports whether an action touches a file such as .git/hooks/pre-commit
// or .claude/settings.json, where an edit can amount to running code.
func hidden(req permissionRequest, workspace string) bool {
	return slices.ContainsFunc(req.ToolCall.Locations, func(l location) bool {
		rel, err := filepath.Rel(resolve(workspace), resolve(l.Path))
		return err != nil || strings.HasPrefix(rel, ".") || strings.Contains(rel, "/.")
	})
}

// AskTool asks the gate of the running turn if one of our tool servers may do
// what a backend wants from it. Without a gate nobody can approve anything.
func AskTool(ctx context.Context, server, tool string, arguments json.RawMessage, device string) bool {
	return askGate(ctx, os.Getenv(gateVar), map[string]any{"tool": toolCall{Server: server, Name: tool, Arguments: arguments, Device: device}})
}

func askGate(ctx context.Context, path string, question any) bool {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", path)
	if err != nil {
		return false
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if json.NewEncoder(conn).Encode(question) != nil {
		return false
	}
	var allowed bool
	return json.NewDecoder(conn).Decode(&allowed) == nil && allowed
}
