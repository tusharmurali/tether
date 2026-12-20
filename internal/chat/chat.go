// Package chat defines what the bridge needs from a chat platform.
package chat

import (
	"context"
	"strings"
	"time"
)

// Settings are the settings a chat or a thread can have a value of its own
// of, each with the values it can take:
//
//	respond    which messages in a group are answered
//	bots       which messages from other bots are answered
//	steps      whether a reply lists the agent's tool calls, and whether the
//	           list closes when the run ends
//	inputs     whether each tool call is listed with what the agent passed it
//	outputs    whether each tool call is listed with what it returned, or
//	           only those that failed
//	narration  where what the agent writes before a tool call goes: in the
//	           answer, or with the steps
//	reasoning  whether a reply shows the agent's reasoning, and whether it
//	           starts open
//	footer     whether a finished reply says how long the run took and what
//	           it used
//	streaming  whether the platform types an answer out as it is written
//	stop       whether a running reply offers a stop control
var Settings = map[string][]string{
	"respond":   {"mention", "always", "never"},
	"bots":      {"ignore", "mention"},
	"steps":     {"collapsed", "open", "off"},
	"inputs":    {"off", "on"},
	"outputs":   {"errors", "on", "off"},
	"narration": {"answer", "steps"},
	"reasoning": {"off", "collapsed", "open"},
	"footer":    {"off", "on"},
	"streaming": {"on", "off"},
	"stop":      {"button", "off"},
}

// Message is one incoming chat message.
type Message struct {
	ID        string
	ChatID    string
	ThreadID  string // empty outside a thread
	SenderID  string
	Direct    bool // a one-to-one chat with the bot
	Mentioned bool // the bot was mentioned
	FromBot   bool
	Text      string
	ReplyTo   string // the ID of the message it replies to, if any
	Forwarded bool   // it carries other messages, which Detail reads
	Files     []File // its attachments, which Detail fetches
	// Stop is set when this is not a message but a press of a reply's stop
	// control: it holds that reply's View.Stop, and ID names the reply.
	Stop string
	// Answer is set when this is a press of one of a reply's allow and deny
	// controls: it holds that reply's View.Ask, and Allow says which.
	Answer string
	Allow  bool
}

// File is an attachment of a message, not yet fetched.
type File struct {
	Key  string // names it on the platform
	Name string // its file name, if it has one
	Kind string // how the platform classes it
}

// Detail is what a message refers to but does not carry.
type Detail struct {
	Sender    string   // the sender's name
	Chat      string   // the chat's name; empty for a direct chat
	Files     []string // where its attachments were saved
	ReplyTo   *Quote   // the message it replies to
	Forwarded []Quote  // the messages it carries
}

// Quote is a message shown to the agent for context.
type Quote struct {
	Sender string
	At     time.Time
	Text   string
	Files  []string // where its attachments were saved, if they were fetched
}

// Scope names the conversation a message belongs to. Each scope has its own
// agent session: a thread has one, and so does the rest of its chat.
func (m Message) Scope() string {
	if m.ThreadID == "" {
		return m.ChatID
	}
	return m.ChatID + ":" + m.ThreadID
}

// State is where a reply stands.
type State int

const (
	Running State = iota
	Done
	Stopped // someone stopped the run
	Failed
)

// Kind is what an Item of a reply is.
type Kind int

const (
	Text    Kind = iota // some of the answer, in Markdown
	Thought             // some of the agent's reasoning
	Tool                // a tool call
)

// Item is one thing the agent wrote or did during a run.
type Item struct {
	Kind Kind
	Text string // the writing, or a tool call's input
	// The rest describe a tool call.
	ID     string        // names the call
	Tool   string        // the tool's name
	About  string        // what the agent says the call is for, when it says
	Done   bool          // the call has returned
	Failed bool          // and it returned an error
	Output string        // what it returned
	At     time.Time     // when the call was made
	Took   time.Duration // how long it ran
}

// Usage is what a run used, as the agent reckons it.
type Usage struct {
	InputTokens  int
	OutputTokens int
}

// View is a reply as the bridge wants it shown. The platform decides how.
type View struct {
	State State
	Items []Item // what the agent has written and done so far, in order
	Note  string // more to say that is not Markdown, such as why the run failed
	// Stop, when set, has a running reply offer a stop control. Pressing it
	// is received as a Message whose Stop holds this value.
	Stop string
	// Ask, when set, has the reply offer allow and deny controls. Pressing
	// one is received as a Message whose Answer holds this value.
	Ask string
	// Took and Usage are set once the run has ended.
	Took  time.Duration
	Usage Usage
	// Settings holds the chat's value of each of Settings, for those that
	// say how a reply looks. The bridge's own short replies have none.
	Settings map[string]string
}

// Say returns a finished reply of plain text.
func Say(text string) View {
	return View{State: Done, Items: []Item{{Text: text}}}
}

// Empty reports whether there is nothing of the run to show yet.
func (v View) Empty() bool {
	for _, item := range v.Items {
		if item.Kind == Tool && v.Settings["steps"] != "off" || item.Kind != Tool && item.Text != "" {
			return false
		}
	}
	return true
}

// Answer returns where in Items the answer starts. What the agent wrote
// earlier is narration: it came before a tool call, and more was written
// after. When narration is part of the answer, the answer starts at 0.
func (v View) Answer() int {
	if v.Settings["narration"] == "answer" {
		return 0
	}
	written := false // something of the answer is behind i
	for i := len(v.Items) - 1; i >= 0; i-- {
		switch item := v.Items[i]; {
		case item.Kind == Text && item.Text != "":
			written = true
		case item.Kind == Tool && written:
			return i + 1
		}
	}
	return 0
}

// Text returns the answer: everything of kind Text from where the answer
// starts, a blank line between.
func (v View) Text() string {
	var parts []string
	for _, item := range v.Items[v.Answer():] {
		if item.Kind == Text && item.Text != "" {
			parts = append(parts, item.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// Reply is a message the bot posted. It is used by one goroutine at a time.
type Reply interface {
	// Update replaces what the message shows.
	Update(ctx context.Context, v View) error
}

// Chat is a connection to a chat platform as one bot.
type Chat interface {
	// Receive calls handle for each incoming message until ctx ends. Calls
	// may overlap, and two messages sent close together may arrive in
	// either order. handle must return quickly. What it returns of the press
	// of a control, if anything, is shown to whoever pressed it.
	Receive(ctx context.Context, handle func(Message) string) error
	// Reply posts v as a reply to a message.
	Reply(ctx context.Context, to Message, v View) (Reply, error)
	// Send posts v in the chat with the given ID, as a message of its own.
	Send(ctx context.Context, chatID string, v View) (Reply, error)
	// Attach posts the file at path as a reply to a message, or in the
	// message's chat if the message has no ID.
	Attach(ctx context.Context, to Message, path string) error
	// Detail looks up what a message refers to, saving attachments under
	// dir. It returns what it could get: a part that fails is left empty.
	Detail(ctx context.Context, m Message, dir string) Detail
	// History returns up to n of the latest messages of a chat, or of one
	// thread of it, oldest first.
	History(ctx context.Context, chatID, threadID string, n int) ([]Quote, error)
	// React adds an emoji reaction to a message and returns what takes it
	// off again.
	React(ctx context.Context, id, emoji string) (remove func(context.Context) error, err error)
}
