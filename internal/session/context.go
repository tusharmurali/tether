package session

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tusharmurali/tether/internal/chat"
)

// inContext returns a chat message's text as the agent is to read it: after
// who sent it and where, with the IDs the chat knows each by, the message it
// replies to, and where its attachments were saved. A command for the agent
// is passed as it is, for the agent reads one only at the start of a message.
// Until the agent has said what its commands are, any text that starts with
// a slash is taken for one. The message replied to is quoted once in a
// session: in a thread, every message replies to the first.
func (a *actor) inContext(ctx context.Context, msg chat.Message, text string) string {
	if name, ok := strings.CutPrefix(text, "/"); ok {
		name, _, _ = strings.Cut(name, " ")
		if a.commands == nil || slices.Contains(a.commands, name) {
			return text
		}
	}
	if a.quoted[msg.ReplyTo] {
		msg.ReplyTo = "" // the agent has read it already
	}
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	d := a.m.chat.Detail(limited, msg, a.m.cfg().MediaDir)
	if msg.ReplyTo != "" {
		if a.quoted == nil {
			a.quoted = map[string]bool{}
		}
		a.quoted[msg.ReplyTo] = true
	}
	return compose(text, msg, d)
}

// compose puts what is known about a message in bracketed lines above it.
func compose(text string, msg chat.Message, d chat.Detail) string {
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
	if !msg.Direct {
		fmt.Fprintf(&b, "[Chat: %s]\n", strings.TrimSpace(d.Chat+" ("+msg.ChatID+")"))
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
