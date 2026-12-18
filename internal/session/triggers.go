package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/tusharmurali/tether/internal/chat"
)

// wanted reports whether a chat message is one to answer.
func (m *Manager) wanted(msg chat.Message) bool {
	respond, bots := m.setting(msg, "respond"), m.setting(msg, "bots")
	switch {
	case msg.FromBot:
		return bots == "mention" && msg.Mentioned
	case msg.Direct:
		return true
	case respond == "always":
		return true
	case respond == "never":
		return false
	}
	return msg.Mentioned
}

var errStopping = errors.New("the bridge is stopping")

// Wake has a chat's conversation run a prompt that nobody typed there, such
// as a webhook's; the answer is posted in the chat as a message of its own.
// id names the event, so that one delivered twice is run once. With fresh,
// the run gets a session of its own, shared by the events with the same tag.
func (m *Manager) Wake(id, chatID, tag, text string, fresh bool) error {
	req := request{ID: id, Scope: chatID, Msg: chat.Message{ChatID: chatID}, Text: text, Fresh: fresh, Unasked: true}
	if fresh {
		req.Scope += "#" + tag
	}
	select {
	case m.woken <- req:
		return nil
	case <-m.draining:
		return errStopping
	}
}

// Send posts text in a chat for a running agent: its own chat, or one the
// bridge's owner listed. The chat is given by ID or by name.
func (m *Manager) Send(ctx context.Context, token, target, text string) (string, error) {
	origin, err := m.origin(token)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(text) == "" {
		return "", errors.New("there is no text to send")
	}
	id, err := m.reach(origin, target)
	if err != nil {
		return "", err
	}
	if _, err := m.chat.Send(ctx, id, chat.Say(text)); err != nil {
		return "", err
	}
	return "Sent.", nil
}

// reach returns the ID of the chat an agent working for origin names, by ID
// or by name, if it may read and post there.
func (m *Manager) reach(origin chat.Message, target string) (string, error) {
	id := target
	for chatID, c := range m.cfg().Chats {
		if c.Name == target {
			id = chatID
		}
	}
	if id != origin.ChatID && !slices.Contains(m.cfg().Reach, id) {
		return "", fmt.Errorf("the bridge is not set up to reach %q", target)
	}
	return id, nil
}

// Worktree returns the path of a worktree of a repository for a running
// agent: its conversation's own.
func (m *Manager) Worktree(ctx context.Context, token, repo string) (string, error) {
	origin, err := m.origin(token)
	if err != nil {
		return "", err
	}
	if m.cfg().Lease == nil {
		return "", errors.New("the bridge has no repositories set up")
	}
	return m.cfg().Lease(ctx, origin.Scope(), repo)
}

// History returns the latest messages of a running agent's chat or thread,
// or of another chat the bridge's owner listed, one per line, oldest first.
func (m *Manager) History(ctx context.Context, token, target string, count int) (string, error) {
	origin, err := m.origin(token)
	if err != nil {
		return "", err
	}
	chatID, threadID := origin.ChatID, origin.ThreadID
	if target != "" {
		if chatID, err = m.reach(origin, target); err != nil {
			return "", err
		}
		threadID = ""
	}
	quotes, err := m.chat.History(ctx, chatID, threadID, min(max(count, 1), 50))
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, q := range quotes {
		fmt.Fprintf(&b, "%s %s: %s\n", q.At.In(m.cfg().Location).Format("2006-01-02 15:04"), q.Sender, q.Text)
	}
	return b.String(), nil
}

// Quiet has a run that nobody asked for, such as a job's, post nothing.
func (m *Manager) Quiet(token string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.tokens[token]
	if a == nil || token == "" {
		return "", errToken
	}
	if !a.unasked {
		return "", errors.New("someone is waiting for this answer; only a run nobody asked for can stay quiet")
	}
	a.mute = true
	return "Nothing will be posted for this run.", nil
}

// muted reports whether a's run is to post nothing.
func (m *Manager) muted(a *actor) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return a.mute
}

// Offers says what the agents' tools can reach: the time zone schedules are
// read in, the chats an agent may read and post in besides its own, and the
// repositories it may get a worktree of.
func (m *Manager) Offers() (zone string, chats, repos []string) {
	cfg := m.cfg()
	for _, id := range cfg.Reach {
		if name := cfg.Chats[id].Name; name != "" {
			id = name
		}
		chats = append(chats, id)
	}
	return cfg.Location.String(), chats, cfg.Repos
}
