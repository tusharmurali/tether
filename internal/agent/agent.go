// Package agent defines what the bridge needs from a coding agent: a
// long-lived session that takes user messages and emits a stream of events.
package agent

import (
	"context"
	"encoding/json"
)

// Priority says when a message sent during a running turn reaches the agent.
type Priority string

const (
	Next  Priority = "next"  // in the running turn, after its current tool calls
	Now   Priority = "now"   // at once, interrupting the turn if it has to
	Later Priority = "later" // as a new turn, after the running one ends
)

// Source says where a message's text comes from.
type Source string

const (
	Typed     Source = ""          // a person, in the chat
	Scheduled Source = "scheduled" // the bridge's own schedule: a job that is due
	Outside   Source = "outside"   // nobody in the chat: an event from outside it
)

// Message is one user message.
type Message struct {
	ID       string // echoed in TurnEnd.Answered
	Text     string
	Priority Priority // empty means Next
	Source   Source
}

// Kind is the type of an Event.
type Kind int

const (
	Started    Kind = iota // the session is up; SessionID and Commands are set
	Text                   // Text holds a piece of the answer
	Thinking               // Text holds a piece of reasoning
	ToolUse                // the agent called Tool with ToolInput; ToolID names the call
	ToolResult             // the call named by ToolID returned Text; Err is set if it failed
	Compacted              // the session's history was compacted
	TurnEnd                // a turn finished; Text is the final answer, Err is set on failure
	Killed                 // the process was killed from outside; Err says how
)

// Event is one thing the agent did.
type Event struct {
	Kind      Kind
	Text      string
	Tool      string
	ToolID    string
	ToolInput json.RawMessage
	ToolAbout string // ToolUse: what the agent says the call is for, when it says
	SessionID string
	Commands  []string // Started: the commands the agent takes, named without their slash
	Err       string
	Answered  []string // TurnEnd: IDs of the messages this turn answered
	Usage     Usage    // TurnEnd: what the turn used
}

// Usage is what a turn used.
type Usage struct {
	InputTokens  int // all the input, cached or not
	OutputTokens int
}

// Options configures a new session.
type Options struct {
	Dir    string   // working directory
	Dirs   []string // more directories the agent may work in
	Resume string   // session ID to continue, or empty for a new one
	Prompt string   // added to the agent's system prompt
	Wrap   []string // a command line put before the agent's own, such as a sandbox's
	// ToolsURL is an MCP server over HTTP that gives the agent the bridge's
	// tools, and ToolsToken what the agent proves itself to it with.
	ToolsURL, ToolsToken string
}

// Agent starts sessions.
type Agent interface {
	Start(ctx context.Context, opts Options) (Session, error)
}

// Session is one running agent process.
type Session interface {
	// Send delivers a user message. It may be called while a turn is running.
	Send(m Message) error
	// Interrupt ends the running turn and keeps the session open.
	Interrupt() error
	// Events is closed when the process has exited.
	Events() <-chan Event
	// Close ends the session and waits for the process to exit.
	Close() error
}
