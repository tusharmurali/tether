package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"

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
	case <-m.replayed: // or the start would run what is saved here a second time
	case <-m.draining:
	}
	body, _ := json.Marshal(req)
	if fresh, err := m.store.Accept(req.ID, req.Scope, body); err != nil || !fresh {
		return err
	}
	select {
	case m.woken <- req:
	case <-m.draining: // it is saved, and the next start runs it
	}
	return nil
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

// Attach posts a file from disk for a running agent, where its answer goes.
func (m *Manager) Attach(ctx context.Context, token, path string) (string, error) {
	origin, err := m.origin(token)
	if err != nil {
		return "", err
	}
	cfg := m.cfg()
	if !filepath.IsAbs(path) {
		path = filepath.Join(cfg.Dir, path)
	}
	// The bridge sees the real file at a private path, not the sender's copy.
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return "", err
	}
	for _, private := range append([]string{cfg.PrivateDir}, cfg.Private...) {
		if real, err := filepath.EvalSymlinks(private); err == nil && (path == real || strings.HasPrefix(path, real+string(filepath.Separator))) {
			return "", errors.New("a file under a private path cannot be sent")
		}
	}
	if err := m.chat.Attach(ctx, origin, path); err != nil {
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

// ask is a question waiting for an answer in the chat.
type ask struct {
	by      *actor        // whose agent asks
	from    string        // who may answer
	allow   chan bool     // takes the answer
	dropped chan struct{} // closed when the agent's turn ends first
}

// Permit asks whoever a running agent is working for whether it may call a
// tool, with allow and deny controls under their message, and waits for the
// answer. A run nobody asked for has nobody to answer, so it may not.
func (m *Manager) Permit(ctx context.Context, token, tool string, input json.RawMessage) (bool, string) {
	m.mu.Lock()
	a := m.tokens[token]
	if a == nil || token == "" {
		m.mu.Unlock()
		return false, errToken.Error()
	}
	if a.unasked {
		m.mu.Unlock()
		return false, "Nobody asked for this run, so there is nobody to allow this."
	}
	origin, id := a.origin, uuid.NewString()
	q := ask{by: a, from: origin.SenderID, allow: make(chan bool, 1), dropped: make(chan struct{})}
	m.asks[id] = q
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.asks, id)
		m.mu.Unlock()
	}()
	var detail bytes.Buffer
	if json.Indent(&detail, input, "", "  ") != nil {
		detail.Write(input)
	}
	v := chat.View{Items: []chat.Item{{Text: "May I use `" + tool + "`?"}}, Note: detail.String(), Ask: id}
	if r := []rune(v.Note); len(r) > 2000 {
		v.Note = string(r[:2000]) + "…"
	}
	reply, err := m.chat.Reply(ctx, origin, v)
	if err != nil {
		return false, "The chat could not be asked: " + err.Error()
	}
	allow, outcome, why := false, " Not answered.", "Nobody answered in the chat."
	select {
	case allow = <-q.allow:
		outcome, why = " Denied.", "This was denied in the chat."
		if allow {
			outcome = " Allowed."
		}
	case <-q.dropped:
	case <-ctx.Done():
	}
	v.State, v.Ask = chat.Done, ""
	v.Items[0].Text += outcome
	// The agent's call may be gone by now, but the chat is still told.
	if err := reply.Update(context.WithoutCancel(ctx), v); err != nil {
		m.log.Error("update question", "err", err)
	}
	return allow, why
}

// drop closes the questions a's agent has waiting, once its turn has ended.
// Claude Code leaves a question's call open when the turn is stopped.
func (m *Manager) drop(a *actor) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, q := range m.asks {
		if q.by == a {
			close(q.dropped)
			delete(m.asks, id)
		}
	}
}

// decide takes the press of an allow or deny control. Only the person who
// was asked may answer; anyone else, or a press that comes too late, is told
// why nothing happened.
func (m *Manager) decide(msg chat.Message) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	q, ok := m.asks[msg.Answer]
	switch {
	case !ok:
		return "This is no longer waiting for an answer."
	case q.from != msg.SenderID:
		return "Only the person the agent is working for can answer."
	}
	select {
	case q.allow <- msg.Allow:
	default: // answered already
	}
	return ""
}

// muted reports whether a's run is to post nothing.
func (m *Manager) muted(a *actor) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return a.mute
}

// Offers says what the agents' tools can reach: the time zone schedules are
// read in, and the chats an agent may read and post in besides its own.
func (m *Manager) Offers() (zone string, chats []string) {
	cfg := m.cfg()
	for _, id := range cfg.Reach {
		if name := cfg.Chats[id].Name; name != "" {
			id = name
		}
		chats = append(chats, id)
	}
	return cfg.Location.String(), chats
}
