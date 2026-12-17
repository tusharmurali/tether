package session

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/tusharmurali/tether/internal/chat"
)

// setting returns the value in force where a message was sent: the one set
// from its thread, else from its chat, else the config file's for the chat,
// else the general one.
func (m *Manager) setting(msg chat.Message, key string) string {
	m.mu.Lock()
	v := m.set[msg.Scope()][key]
	if v == "" {
		v = m.set[msg.ChatID][key]
	}
	m.mu.Unlock()
	cfg := m.cfg()
	if v == "" {
		v = cfg.Chats[msg.ChatID].Settings[key]
	}
	if v == "" {
		v = cfg.Settings[key]
	}
	return v
}

// settings returns the value in force of every setting where a message was
// sent.
func (m *Manager) settings(msg chat.Message) map[string]string {
	all := make(map[string]string, len(chat.Settings))
	for key := range chat.Settings {
		all[key] = m.setting(msg, key)
	}
	return all
}

// setCommand does what a /set message asks, for where it was sent.
func (m *Manager) setCommand(msg chat.Message, args string) string {
	keys := slices.Sorted(maps.Keys(chat.Settings))
	words := strings.Fields(args)
	if len(words) == 0 {
		var b strings.Builder
		for _, key := range keys {
			fmt.Fprintf(&b, "%s: %s\n", key, m.setting(msg, key))
		}
		return strings.TrimSpace(b.String())
	}
	key := words[0]
	if len(words) != 2 || chat.Settings[key] == nil || words[1] != "default" && !slices.Contains(chat.Settings[key], words[1]) {
		var b strings.Builder
		b.WriteString("Usage: /set <setting> <value>, with one of:\n")
		for _, key := range keys {
			fmt.Fprintf(&b, "%s: %s, default\n", key, strings.Join(chat.Settings[key], ", "))
		}
		return strings.TrimSpace(b.String())
	}
	value, scope := words[1], msg.Scope()
	if value == "default" {
		value = ""
	}
	if err := m.store.SetSetting(scope, key, value); err != nil {
		return "Could not save the setting: " + err.Error()
	}
	m.mu.Lock()
	if m.set[scope] == nil {
		m.set[scope] = map[string]string{}
	}
	m.set[scope][key] = value
	m.mu.Unlock()
	where := "chat"
	if msg.ThreadID != "" {
		where = "thread"
	}
	return fmt.Sprintf("%s is now %s in this %s.", key, m.setting(msg, key), where)
}

// hook runs the shell command set for an event, if there is one, handing it
// the event as one line of JSON on its input. Nothing waits for it. The events are
// "message" (one was taken), "run_start" (the agent was given one) and
// "run_end" (a turn finished, with its state and how long it took).
func (m *Manager) hook(ctx context.Context, event string, req request, state string, took time.Duration) {
	command := m.cfg().Hooks[event]
	if command == "" {
		return
	}
	input, _ := json.Marshal(struct {
		Event   string  `json:"event"`
		ID      string  `json:"id"`
		Chat    string  `json:"chat"`
		Thread  string  `json:"thread,omitempty"`
		Sender  string  `json:"sender,omitempty"`
		Text    string  `json:"text"`
		Unasked bool    `json:"unasked,omitempty"` // a job's or webhook's prompt
		State   string  `json:"state,omitempty"`   // run_end: "done" or "failed"
		Seconds float64 `json:"seconds,omitempty"` // run_end
	}{event, req.ID, req.Msg.ChatID, req.Msg.ThreadID, req.Msg.SenderID, req.Text, req.Unasked, state, took.Seconds()})
	m.posting.Add(1)
	go func() {
		defer m.posting.Done()
		limited, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		cmd := exec.CommandContext(limited, "sh", "-c", command)
		cmd.Dir = m.cfg().Dir
		cmd.Stdin = bytes.NewReader(append(input, '\n'))
		if out, err := cmd.CombinedOutput(); err != nil {
			m.log.Error("hook", "event", event, "err", err, "output", string(out))
		}
	}()
}
