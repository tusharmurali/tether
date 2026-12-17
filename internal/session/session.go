// Package session runs one actor per conversation. An actor owns that
// conversation's agent process and is the only thing that touches it, so a
// conversation needs no locks and conversations never wait on each other.
package session

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/tusharmurali/tether/internal/agent"
	"github.com/tusharmurali/tether/internal/chat"
	"github.com/tusharmurali/tether/internal/store"
)

// Config is the behaviour shared by every conversation. A zero duration or
// count turns that limit off.
type Config struct {
	Dir            string         // the agent's working directory
	Dirs           []string       // more directories the agent may work in
	Priority       agent.Priority // how a message sent during a running turn is delivered
	Ack            string         // emoji added to a message when it is taken; empty for none
	UpdateInterval time.Duration  // least time between two updates of one reply
	Idle           time.Duration  // an idle agent process is closed after this long
	MaxWarm        int            // most idle agent processes kept; the longest idle is closed first
	Rotate         time.Duration  // a conversation quiet for this long starts a fresh agent session
	RunTimeout     time.Duration  // a run is stopped after this long
	RunIdleTimeout time.Duration  // a run is stopped after this long without output
	Location       *time.Location // the zone job times are read and shown in; nil for the system's
	ToolsURL       string         // where agents reach the bridge's tools; see package tools
	MediaDir       string         // where messages' attachments are saved for agents to read
	Prompt         string         // added to the agent's system prompt

	// Talk and Operate list, by sender ID, who the bot answers and who may
	// use /new, /stop and /jobs. An empty list means everyone the list
	// before it lets in.
	Talk, Operate []string
	// Private lists paths each sender has a copy of their own of, kept under
	// PrivateDir. Setting it gives each sender conversations of their own.
	Private    []string
	PrivateDir string
	// Lease returns the path of a conversation's own worktree of a
	// repository; see package workspace. Nil where no repository is set up.
	Lease func(ctx context.Context, scope, repo string) (string, error)
	Repos []string // the names of the repositories Lease knows

	Settings map[string]string // the general value of each of Settings
	Chats    map[string]Chat   // what single chats have of their own, by chat ID
	Hooks    map[string]string // shell commands run on events; see hook
	SendTo   []string          // IDs of the chats an agent may post in besides its own
	Jobs     []Job             // jobs the bridge's owner set
}

// Chat holds one chat's own settings. An empty one means the general setting.
type Chat struct {
	Name     string            // what agents and the config file call the chat
	Settings map[string]string // its own values of Settings
}

// Job is a job set in the config file, not by an agent. It can have a gate.
type Job struct {
	Name     string
	Chat     string // the ID of the chat it runs and answers in
	Schedule string
	Prompt   string
	Fresh    bool
	// Gate is a shell command run when the job is due. The agent is run only
	// if it fails, and is shown what it printed. Empty means always run.
	Gate string
}

// Manager routes incoming messages to conversations.
type Manager struct {
	chat  chat.Chat
	agent agent.Agent
	store *store.Store
	conf  atomic.Pointer[Config]
	log   *slog.Logger

	draining chan struct{} // closed by Drain
	drain    sync.Once

	poke  chan struct{} // the jobs changed
	woken chan request  // prompts from outside the chat; see Wake

	mu      sync.Mutex
	set     map[string]map[string]string // settings changed from the chat, by scope
	actors  map[string]*actor
	idle    map[*actor]time.Time // actors with an idle agent process, and since when
	tokens  map[string]*actor    // by the token given to each running agent process
	running sync.WaitGroup       // actors
	posting sync.WaitGroup       // replies on their way to the chat
}

func NewManager(c chat.Chat, a agent.Agent, s *store.Store, cfg Config, log *slog.Logger) *Manager {
	if cfg.Location == nil {
		cfg.Location = time.Local
	}
	m := &Manager{chat: c, agent: a, store: s, log: log,
		draining: make(chan struct{}), poke: make(chan struct{}, 1), woken: make(chan request, 64),
		actors: map[string]*actor{}, idle: map[*actor]time.Time{}, tokens: map[string]*actor{}}
	m.conf.Store(&cfg)
	return m
}

// cfg returns the settings in force.
func (m *Manager) cfg() *Config { return m.conf.Load() }

// Reload puts new settings in force. Agent processes already running keep
// what they were started with.
func (m *Manager) Reload(cfg Config) {
	if cfg.Location == nil {
		cfg.Location = time.Local
	}
	m.conf.Store(&cfg)
	m.nudge()
}

// Run serves messages until ctx ends or a drain completes. Ending ctx stops
// every agent at once; the messages they were working on are reported to
// their senders by the next Run.
func (m *Manager) Run(ctx context.Context) error {
	receiving, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		select {
		case <-m.draining:
			m.mu.Lock() // no actor starts after this
			m.mu.Unlock()
			m.running.Wait()
			stop()
		case <-receiving.Done():
		}
	}()
	set, err := m.store.Settings()
	if err != nil {
		m.log.Error("load settings", "err", err)
	}
	m.mu.Lock()
	m.set = set
	m.mu.Unlock()
	m.prune(time.Now())
	m.replay(ctx)
	m.running.Add(1)
	go func() { defer m.running.Done(); m.keepTime(ctx) }()
	// Every conversation lives under ctx, whichever call starts it.
	err = m.chat.Receive(receiving, func(msg chat.Message) { m.handle(ctx, msg) })
	m.running.Wait()
	m.posting.Wait()
	return err
}

// kept is how long a saved attachment outlasts its message.
const kept = 7 * 24 * time.Hour

// prune forgets what is too old to matter: finished requests, sessions long
// unused, and saved attachments.
func (m *Manager) prune(now time.Time) {
	if err := m.store.Prune(now); err != nil {
		m.log.Error("prune", "err", err)
	}
	dir := m.cfg().MediaDir
	saved, _ := os.ReadDir(dir) // there is no directory until the first attachment
	for _, entry := range saved {
		if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) > kept {
			if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
				m.log.Error("prune", "err", err)
			}
		}
	}
}

// Drain lets running turns finish and then ends Run. Messages that arrive
// meanwhile are kept for the next Run.
func (m *Manager) Drain() { m.drain.Do(func() { close(m.draining) }) }

// request is one thing for a conversation to do: answer a chat message, or
// run a job.
type request struct {
	ID    string       // names it in the inbox
	Scope string       // the conversation that does it
	Msg   chat.Message // the chat message it answers; replies go under it
	Text  string       // what the agent is told
	Fresh bool         // it starts a new agent session
	// Unasked marks a job's or webhook's prompt: nobody typed it, so it is
	// never read as a command and its message gets no acknowledgement.
	Unasked bool
}

func (m *Manager) handle(ctx context.Context, msg chat.Message) {
	if msg.Stop != "" { // a reply's stop control was pressed
		m.submit(ctx, request{ID: "stop-" + uuid.NewString(), Scope: msg.Stop, Msg: msg, Text: "/stop"})
		return
	}
	if m.wanted(msg) {
		m.submit(ctx, request{ID: msg.ID, Scope: m.scope(msg), Msg: msg, Text: msg.Text})
	}
}

// scope names the conversation a message belongs to. Where senders have
// private paths, each sender's agent runs apart from the others', so each
// has conversations of their own.
func (m *Manager) scope(msg chat.Message) string {
	if len(m.cfg().Private) > 0 && msg.SenderID != "" {
		return msg.Scope() + "@" + msg.SenderID
	}
	return msg.Scope()
}

// submit records a request and, unless it was recorded before, has it done.
func (m *Manager) submit(ctx context.Context, req request) {
	body, _ := json.Marshal(req)
	fresh, err := m.store.Accept(req.ID, req.Scope, body)
	if err != nil {
		m.log.Error("accept request", "id", req.ID, "err", err)
		return
	}
	if fresh {
		m.hook(ctx, "message", req, "", 0)
		m.dispatch(ctx, req)
	}
}

// replay deals with the requests the last Run left unanswered: one that
// never reached the agent is done now, and one whose run was cut off is
// reported to its sender, since running it twice could repeat its effects.
func (m *Manager) replay(ctx context.Context) {
	left, err := m.store.Unfinished()
	if err != nil {
		m.log.Error("load unfinished requests", "err", err)
		return
	}
	for _, u := range left {
		var req request
		if err := json.Unmarshal(u.Message, &req); err != nil {
			m.log.Error("read unfinished request", "err", err)
			continue
		}
		if u.Started {
			m.say(ctx, req, "The bridge restarted while this was running. Send it again to continue.")
		} else {
			m.dispatch(ctx, req)
		}
	}
}

// dispatch hands a request to its conversation, starting the conversation's
// actor if it has none. It never waits: a conversation with too much queued
// turns the request away.
func (m *Manager) dispatch(ctx context.Context, req request) {
	m.mu.Lock()
	select {
	case <-m.draining:
		m.mu.Unlock()
		return
	default:
	}
	a := m.actors[req.Scope]
	if a == nil {
		a = &actor{m: m, scope: req.Scope, inbox: make(chan request, 64), evict: make(chan struct{}, 1)}
		m.actors[req.Scope] = a
		m.running.Add(1)
		go func() { defer m.running.Done(); a.run(ctx) }()
	}
	full := false
	select {
	case a.inbox <- req:
	default:
		full = true
	}
	m.mu.Unlock()
	if full {
		m.say(ctx, req, "Too many messages are waiting in this conversation. Send this one again in a while.")
	}
}

// retire ends an actor that has nothing to do and nothing queued. It reports
// false if a request arrived meanwhile.
func (m *Manager) retire(a *actor) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(a.inbox) > 0 {
		return false
	}
	delete(m.actors, a.scope)
	return true
}

// rest notes that a's agent process went idle, and has the longest-idle
// process closed if there are now too many.
func (m *Manager) rest(a *actor) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.idle[a] = time.Now()
	if m.cfg().MaxWarm <= 0 || len(m.idle) <= m.cfg().MaxWarm {
		return
	}
	oldest := a
	for b, since := range m.idle {
		if since.Before(m.idle[oldest]) {
			oldest = b
		}
	}
	delete(m.idle, oldest)
	select {
	case oldest.evict <- struct{}{}:
	default:
	}
}

// busy notes that a's agent process is working, for the request given.
// Whatever the process asks of the bridge meanwhile is on that request's behalf.
func (m *Manager) busy(a *actor, req request) {
	m.mu.Lock()
	delete(m.idle, a)
	a.origin, a.unasked, a.mute = req.Msg, req.Unasked, false
	if a.token != "" {
		m.tokens[a.token] = a
	}
	m.mu.Unlock()
}

// gone notes that a's agent process has ended.
func (m *Manager) gone(a *actor) {
	m.mu.Lock()
	delete(m.idle, a)
	delete(m.tokens, a.token)
	m.mu.Unlock()
}

// say answers a request with plain text from the bridge itself.
func (m *Manager) say(ctx context.Context, req request, text string) {
	m.posting.Add(1)
	go func() {
		defer m.posting.Done()
		if _, err := m.answer(ctx, req.Msg, chat.Say(text)); err != nil {
			m.log.Error("reply", "id", req.ID, "err", err)
		}
	}()
	m.finish(req)
}

func (m *Manager) finish(req request) {
	if err := m.store.Finish(req.ID); err != nil {
		m.log.Error("finish request", "id", req.ID, "err", err)
	}
}

// answer posts v as a reply to msg, or as a message of its own in msg's chat
// when msg stands for a chat alone: what a job or webhook set there answers to.
func (m *Manager) answer(ctx context.Context, msg chat.Message, v chat.View) (chat.Reply, error) {
	if msg.ID == "" {
		return m.chat.Send(ctx, msg.ChatID, v)
	}
	return m.chat.Reply(ctx, msg, v)
}

// post keeps one reply in the chat up to date. The chat is slower than the
// agent, so each time it posts the newest view and skips the ones in between.
func (m *Manager) post(ctx context.Context, to chat.Message, views <-chan chat.View) {
	var reply chat.Reply
	var posted time.Time
	for v := range views {
		if wait := m.cfg().UpdateInterval - time.Since(posted); wait > 0 {
			select {
			case <-time.After(wait):
			case <-ctx.Done():
			}
		}
		posted = time.Now()
		var err error
		if reply == nil {
			reply, err = m.answer(ctx, to, v)
		} else {
			err = reply.Update(ctx, v)
		}
		if err != nil && reply != nil && v.State != chat.Running {
			// The card would not take the answer, so it goes in a new one.
			_, err = m.answer(ctx, to, v)
		}
		if err != nil {
			m.log.Error("show reply", "chat", to.ChatID, "to", to.ID, "err", err)
		}
	}
}
