// Package execution defines what the rest of the program may ask of an agent
// backend. The agent loop, in-session context and compaction all stay inside
// the backend; nothing above this package depends on a particular one.
package execution

import (
	"context"
	"errors"
)

// Session identifies one backend's own session for a conversation.
type Session struct {
	Backend     string
	Model       string // empty: the backend's default
	Workspace   string // absolute directory
	Permissions string // home.ApproveReads, ApproveAll or DenyAll
	Name        string // unique per conversation and generation
	Tag         string // conversation id, passed to the memory tools
	Scope       string // memory scope, passed to the memory tools
}

// Event is something that happened during a turn.
type Event struct {
	Type EventType `json:"type"`
	Text string    `json:"text,omitempty"`
}

type EventType string

const (
	EventText       EventType = "text"       // a piece of the answer
	EventTool       EventType = "tool"       // a tool call started
	EventDenied     EventType = "denied"     // a tool call was refused by the permission mode
	EventCompaction EventType = "compaction" // the backend compacted its context
	EventNotice     EventType = "notice"     // something the user should know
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
	// Prompt runs one turn. resume is the SessionID of the previous turn, or
	// empty for a session that has not been prompted yet. If the backend can no
	// longer continue that session, Prompt returns ErrContextLost without
	// letting the turn run against an empty context.
	Prompt(ctx context.Context, s Session, resume, text string, emit func(Event)) (Result, error)
	// Exec runs one prompt in a throwaway session with no tools approved.
	Exec(ctx context.Context, s Session, text string) (Result, error)
}

var (
	// ErrContextLost means the backend's session is gone.
	ErrContextLost = errors.New("the backend no longer has this session")
	// ErrAuth means the backend needs the user to log in.
	ErrAuth = errors.New("the backend is not logged in")
	// ErrNotInstalled means the backend's runtime is missing on this machine.
	ErrNotInstalled = errors.New("the backend is not installed")
	// ErrTimeout means the turn exceeded its time limit.
	ErrTimeout = errors.New("the turn timed out")
)
