package session

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tusharmurali/tether/internal/chat"
)

// earlier is how many of a thread's latest messages an agent new to the
// thread is shown.
const earlier = 20

// inContext returns a chat message's text as the agent is to read it, and
// where its attachments, and those of the message it replies to and of the
// messages it forwards, were saved.
// The text comes after who sent it, when and where, with the IDs the chat
// knows each by, and the message it replies to. A command for the agent is
// passed as it is, for the agent reads one only at the start of a message.
// Until the agent has said what its commands are, any text that starts with
// a slash is taken for one. The message replied to is quoted once in a
// session: in a thread, every message replies to the first. An agent whose
// session starts in a thread is shown what was said there before.
func (a *actor) inContext(ctx context.Context, msg chat.Message, text string) (string, []string) {
	if name, ok := strings.CutPrefix(text, "/"); ok {
		name, _, _ = strings.Cut(name, " ")
		if a.commands == nil || slices.Contains(a.commands, name) {
			return text, nil
		}
	}
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var before []chat.Quote
	if a.unread && msg.ThreadID != "" {
		said, err := a.m.chat.History(limited, msg.ChatID, msg.ThreadID, earlier)
		if err != nil {
			a.m.log.Warn("thread history", "id", msg.ID, "err", err)
		}
		// The message itself and the one it replies to are shown below.
		before = slices.DeleteFunc(said, func(q chat.Quote) bool { return q.ID == msg.ID || q.ID == msg.ReplyTo })
	}
	a.unread = false
	if a.quoted[msg.ReplyTo] {
		msg.ReplyTo = "" // the agent has read it already
	}
	d := a.m.chat.Detail(limited, msg, a.m.cfg().MediaDir)
	files := d.Files
	if msg.ReplyTo != "" {
		if a.quoted == nil {
			a.quoted = map[string]bool{}
		}
		a.quoted[msg.ReplyTo] = true
	}
	if d.ReplyTo != nil {
		files = slices.Concat(d.ReplyTo.Files, files)
	}
	for _, q := range d.Forwarded {
		files = append(files, q.Files...)
	}
	return compose(text, msg, d, before, a.m.cfg().Location), files
}

// stamp is how a message's time is written for the agent.
const stamp = "2006-01-02 15:04"

// compose puts what is known about a message in bracketed lines above it.
func compose(text string, msg chat.Message, d chat.Detail, before []chat.Quote, zone *time.Location) string {
	var b strings.Builder
	quote := func(q chat.Quote) {
		for line := range strings.Lines(q.Text) {
			b.WriteString("> " + strings.TrimRight(line, "\n") + "\n")
		}
		if len(q.Files) > 0 {
			fmt.Fprintf(&b, "> [Attached: %s]\n", strings.Join(q.Files, ", "))
		}
	}
	if msg.SenderID != "" {
		fmt.Fprintf(&b, "[From: %s]\n", strings.TrimSpace(d.Sender+" ("+msg.SenderID+")"))
		fmt.Fprintf(&b, "[Message: %s]\n", msg.ID)
	}
	if !msg.At.IsZero() {
		fmt.Fprintf(&b, "[Sent: %s]\n", msg.At.In(zone).Format(stamp))
	}
	if !msg.Direct {
		fmt.Fprintf(&b, "[Chat: %s]\n", strings.TrimSpace(d.Chat+" ("+msg.ChatID+")"))
	}
	if len(before) > 0 {
		b.WriteString("[Earlier in this thread:]\n")
		for _, q := range before {
			q.Text = q.At.In(zone).Format(stamp) + " " + q.Sender + ": " + q.Text
			quote(q)
		}
	}
	if q := d.ReplyTo; q != nil {
		fmt.Fprintf(&b, "[In reply to this message from %s:]\n", q.Sender)
		quote(*q)
	}
	if len(d.Forwarded) > 0 {
		b.WriteString("[Forwarded messages:]\n")
		for _, q := range d.Forwarded {
			q.Text = q.Sender + ": " + q.Text
			quote(q)
		}
	}
	if len(d.Files) > 0 {
		fmt.Fprintf(&b, "[Attached: %s]\n", strings.Join(d.Files, ", "))
	}
	if b.Len() == 0 {
		return text
	}
	return b.String() + "\n" + text
}
