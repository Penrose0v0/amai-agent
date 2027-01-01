// Package execution defines what the rest of the program may ask of an agent
// backend. The agent loop, in-session context and compaction all stay inside
// the backend; nothing above this package depends on a particular one.
package execution

import (
	"context"
	"encoding/json"
	"errors"
)

// Session identifies one backend's own session for a conversation.
type Session struct {
	Backend     string
	Model       string // empty: the backend's default
	Effort      string // how much the model thinks, see Model; empty: as it likes
	Workspace   string // absolute directory
	Permissions string // see home.SplitPermissions
	Name        string // unique per conversation and generation
	Tag         string // conversation id, passed to the memory tools
	Scope       string // memory scope, passed to the memory tools
}

// Turn is one prompt to a session.
type Turn struct {
	Text   string
	Images []Image
	// Resume is the SessionID of the previous turn, or empty for a session that
	// has not been prompted yet.
	Resume string
	// Emit receives events as they happen. Emit and Approve are never called
	// at the same time.
	Emit func(Event)
	// Approve asks whether an action that the session's permissions do not cover
	// may run. It is nil when nobody is there to ask; the action is then refused.
	Approve func(context.Context, Permission) bool
}

// Image is a picture that belongs to a prompt.
type Image struct {
	MIME string `json:"mime"`
	Data []byte `json:"data"` // base64 in JSON
}

// Permission describes an action that needs approval.
type Permission struct {
	Title  string // one line, as the backend names it
	Detail string // everything known about the action, for the user to judge
	Kind   string // as in Tool
	// Machine is the user's device where it would happen. Empty: this computer.
	Machine string
	// Grant says what approving this kind of action for the rest of the session
	// would cover. Two actions with the same grant are interchangeable. It is
	// empty if the action can only be approved one at a time.
	Grant string
}

// Event is something that happened during a turn.
type Event struct {
	Type EventType `json:"type"`
	Text string    `json:"text,omitempty"`
	Tool *Tool     `json:"tool,omitempty"` // for EventTool and EventToolUpdate
}

// Tool describes a tool call. In an update, empty fields have not changed.
type Tool struct {
	ID     string `json:"id"`
	Name   string `json:"name,omitempty"` // as the backend calls it, such as Bash or mcp__amai__search_memory
	Title  string `json:"title,omitempty"`
	Kind   string `json:"kind,omitempty"`   // as in the Agent Client Protocol: read, edit, execute, fetch, ...
	Status string `json:"status,omitempty"` // pending, in_progress, completed or failed
	// Input is what an MCP tool was called with, whose title does not say it.
	Input json.RawMessage `json:"input,omitempty"`
	// Detail is what the call was given beyond its title, and Result what came of
	// it, for a person to read who wants to know more. Both may be shortened. An
	// MCP tool has no Result: that can be from the user's personal memory, and the
	// answer says what matters.
	Detail string `json:"detail,omitempty"`
	Result string `json:"result,omitempty"`
	// Output is what an MCP tool answered. It is not for display.
	Output string `json:"-"`
}

type EventType string

const (
	EventText       EventType = "text"        // a piece of the answer
	EventTool       EventType = "tool"        // a tool call started
	EventToolUpdate EventType = "tool_update" // something about a tool call changed
	EventDenied     EventType = "denied"      // a tool call was refused
	EventCompaction EventType = "compaction"  // the backend compacted its context
	EventNotice     EventType = "notice"      // something the user should know
	EventAdded      EventType = "added"       // the backend took what Steer gave it; what follows is said with it in mind
)

// Result is the outcome of a completed turn.
type Result struct {
	Text       string
	StopReason string
	SessionID  string // the backend's session id, to be passed back as resume
	Compacted  bool
}

// Layer runs turns on agent backends.
type Layer interface {
	// Prompt runs one turn. If the backend can no longer continue the session,
	// it returns ErrContextLost without letting the turn run against an empty
	// context.
	Prompt(ctx context.Context, s Session, t Turn) (Result, error)
	// Steer adds to the prompt that the session is answering. It returns
	// ErrNoTurn if there is none that takes it, and errors.ErrUnsupported if the
	// backend cannot do this.
	Steer(ctx context.Context, s Session, text string, images []Image) error
	// Warm starts the backend and has it open the session, so that the next
	// prompt does not wait for that. It asks no model. resume is as in Turn. A
	// backend that is not prompted exits by itself after a while.
	Warm(ctx context.Context, s Session, resume string) error
	// Exec runs one prompt in a throwaway session with no tools approved, on a
	// small model unless the session names one.
	Exec(ctx context.Context, s Session, text string) (Result, error)
}

// Backend describes an agent backend on this machine.
type Backend struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Login     string `json:"login"`
	Model     string `json:"model,omitempty"` // configured; empty: the backend's default
	Auto      bool   `json:"auto"`            // it can judge by itself what is safe, see home.Auto
}

// Models are what a backend offers to this account.
type Models struct {
	Default string  `json:"default"` // the one it takes unless told otherwise
	Models  []Model `json:"models"`
}

type Model struct {
	ID          string `json:"id"` // for Session.Model
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Efforts are the levels at which it can think, for Session.Effort.
	Efforts       []Effort `json:"efforts,omitempty"`
	DefaultEffort string   `json:"default_effort,omitempty"`
}

type Effort struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// What is known about a backend's login.
const (
	LoginOwn     = "own"     // made for this data root
	LoginShared  = "shared"  // none of its own: it uses the user's login on this machine, if there is one
	LoginNone    = "none"    // it needs one
	LoginUnknown = "unknown" // shows on first use
)

// Dialog is how a login reaches the person who logs in.
type Dialog struct {
	// Open asks them to open a page.
	Open func(LoginPage)
	// Code waits for the code that the page may show in the end.
	Code func(context.Context) (string, error)
}

// LoginPage is where a person logs in.
type LoginPage struct {
	URL   string
	Code  string // to be entered there, if any
	Paste bool   // the page may show a code to be passed to Dialog.Code
}

var (
	// ErrContextLost means the backend's session is gone.
	ErrContextLost = errors.New("the backend no longer has this session")
	// ErrNoTurn means the session is not answering a prompt, or not yet.
	ErrNoTurn = errors.New("the session is not answering a prompt")
	// ErrAuth means the backend needs the user to log in.
	ErrAuth = errors.New("the backend is not logged in")
	// ErrNotInstalled means the backend's runtime is missing on this machine.
	ErrNotInstalled = errors.New("the backend is not installed")
	// ErrTimeout means the turn exceeded its time limit.
	ErrTimeout = errors.New("the turn timed out")
)
