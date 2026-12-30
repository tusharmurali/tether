package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tusharmurali/tether/internal/agent"
	"github.com/tusharmurali/tether/internal/chat"
	"github.com/tusharmurali/tether/internal/store"
)

// fakeChat records what the bridge shows. Messages are fed in through in.
type fakeChat struct {
	in   chan chat.Message
	said chan string // what the bridge said of the press of a control

	mu     sync.Mutex
	cards  map[string]chat.View // by card ID
	to     map[string]string    // card ID -> message replied to
	order  []string
	change chan struct{}

	refuseUpdates atomic.Bool          // cards can no longer be changed
	first         map[string]chat.View // each card as it was first posted
	detail        chat.Detail          // what Detail returns
	history       []chat.Quote         // what History returns, when set
	detailed      []chat.Message       // what Detail was asked about
	detailing     chan struct{}        // when set, Detail waits for it to close
	attached      []string             // what Attach posted: the message replied to, then the path
	reactions     []string             // "+emoji message" when one is added, "-emoji message" when removed
}

func (c *fakeChat) Attach(_ context.Context, to chat.Message, path string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attached = append(c.attached, to.ID+" "+path)
	return nil
}

func (c *fakeChat) Detail(_ context.Context, m chat.Message, _ string) chat.Detail {
	if c.detailing != nil {
		<-c.detailing
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.detailed = append(c.detailed, m)
	d := c.detail
	if m.ReplyTo == "" {
		d.ReplyTo = nil
	}
	return d
}

func (c *fakeChat) History(_ context.Context, chatID, threadID string, n int) ([]chat.Quote, error) {
	if c.history != nil {
		return c.history, nil
	}
	return []chat.Quote{{Sender: "Ana", At: time.Date(2026, 1, 2, 15, 4, 0, 0, time.UTC), Text: fmt.Sprint(n, " asked of ", chatID, threadID)}}, nil
}

func newFakeChat() *fakeChat {
	return &fakeChat{in: make(chan chat.Message), said: make(chan string, 16), cards: map[string]chat.View{}, to: map[string]string{}, change: make(chan struct{}, 1024)}
}

func (c *fakeChat) Receive(ctx context.Context, handle func(chat.Message) string) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case m := <-c.in:
			if said := handle(m); said != "" {
				c.said <- said
			}
		}
	}
}

// told returns what the bridge said of the press of a control.
func (c *fakeChat) told(t testing.TB) string {
	t.Helper()
	select {
	case said := <-c.said:
		return said
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was said of the press")
		return ""
	}
}

func (c *fakeChat) Reply(_ context.Context, msg chat.Message, v chat.View) (chat.Reply, error) {
	return c.post(msg.ID, v)
}

func (c *fakeChat) post(to string, v chat.View) (chat.Reply, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := "card" + string(rune('1'+len(c.order)))
	c.cards[id], c.to[id] = v, to
	if c.first == nil {
		c.first = map[string]chat.View{}
	}
	c.first[id] = v
	c.order = append(c.order, id)
	c.change <- struct{}{}
	return fakeReply{c, id}, nil
}

type fakeReply struct {
	c  *fakeChat
	id string
}

func (r fakeReply) Update(_ context.Context, v chat.View) error {
	if r.c.refuseUpdates.Load() {
		return errors.New("the card is gone")
	}
	r.c.mu.Lock()
	defer r.c.mu.Unlock()
	r.c.cards[r.id] = v
	r.c.change <- struct{}{}
	return nil
}

func (c *fakeChat) React(_ context.Context, id, emoji string) (func(context.Context) error, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reactions = append(c.reactions, "+"+emoji+" "+id)
	return func(context.Context) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.reactions = append(c.reactions, "-"+emoji+" "+id)
		return nil
	}, nil
}

// reacted waits for n reactions to have been added or removed and returns
// them all.
func (c *fakeChat) reacted(t testing.TB, n int) []string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		c.mu.Lock()
		got := slices.Clone(c.reactions)
		c.mu.Unlock()
		if len(got) >= n || time.Now().After(deadline) {
			return got
		}
	}
}

// reply waits for the n-th reply (from 1) to reach a final state and returns it.
func (c *fakeChat) reply(t testing.TB, n int) (chat.View, string) {
	t.Helper()
	return c.await(t, n, func(v chat.View) bool { return v.State != chat.Running })
}

// await waits until the n-th reply (from 1) satisfies ok and returns it.
func (c *fakeChat) await(t testing.TB, n int, ok func(chat.View) bool) (chat.View, string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		c.mu.Lock()
		if len(c.order) >= n {
			id := c.order[n-1]
			if v := c.cards[id]; ok(v) {
				to := c.to[id]
				c.mu.Unlock()
				return v, to
			}
		}
		c.mu.Unlock()
		select {
		case <-c.change:
		case <-timeout:
			t.Fatalf("reply %d never got there", n)
		}
	}
}

// fakeAgent starts scripted sessions and records how each was started.
type fakeAgent struct {
	mu       sync.Mutex
	starts   []agent.Options
	sessions []*fakeSession
}

func (a *fakeAgent) Start(_ context.Context, opts agent.Options) (agent.Session, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s := &fakeSession{events: make(chan agent.Event, 64), hold: make(chan struct{})}
	a.starts = append(a.starts, opts)
	a.sessions = append(a.sessions, s)
	s.events <- agent.Event{Kind: agent.Started, SessionID: "session" + string(rune('0'+len(a.starts))), Commands: []string{"compact"}}
	return s, nil
}

func (a *fakeAgent) started() []agent.Options {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]agent.Options(nil), a.starts...)
}

func (a *fakeAgent) session(i int) *fakeSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sessions[i]
}

// fakeSession answers "hello" with "hi", and treats "long" as a turn that runs
// until it is interrupted or the process is killed.
type fakeSession struct {
	events chan agent.Event
	hold   chan struct{}
	once   sync.Once
	closed atomic.Bool
	mu     sync.Mutex
	texts  []string // what it was sent
	files  []string // the files sent with it
	prios  []agent.Priority
	jobs   []bool // which of them were declared as scheduled
}

func (s *fakeSession) attached() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.files)
}

func (s *fakeSession) sent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.texts...)
}

// finish ends a "long" turn.
func (s *fakeSession) finish() {
	s.events <- agent.Event{Kind: agent.Text, Text: ", finished"}
	s.events <- agent.Event{Kind: agent.TurnEnd, Text: ", finished"}
}

func (s *fakeSession) Send(m agent.Message) error {
	s.mu.Lock()
	s.texts, s.prios, s.jobs = append(s.texts, m.Text), append(s.prios, m.Priority), append(s.jobs, m.Scheduled)
	s.files = append(s.files, m.Files...)
	s.mu.Unlock()
	switch m.Text[strings.LastIndex(m.Text, "\n")+1:] { // what was typed, after what the bridge says of it
	case "wait": // it writes nothing yet
	case "long":
		s.events <- agent.Event{Kind: agent.Text, Text: "working"}
	case "think":
		s.events <- agent.Event{Kind: agent.Thinking}
		s.events <- agent.Event{Kind: agent.Thinking, Text: "List "}
		s.events <- agent.Event{Kind: agent.Thinking, Text: "them."}
		s.events <- agent.Event{Kind: agent.ToolUse, ToolID: "t1", Tool: "Bash", ToolInput: []byte(`{"command":"ls"}`)}
		s.events <- agent.Event{Kind: agent.ToolResult, ToolID: "t1"}
		s.events <- agent.Event{Kind: agent.Thinking, Text: "Two."}
		s.events <- agent.Event{Kind: agent.Text, Text: "Two files."}
		s.events <- agent.Event{Kind: agent.TurnEnd, Text: "Two files.", Answered: []string{m.ID}}
	case "look":
		s.events <- agent.Event{Kind: agent.Text, Text: "Looking."}
		s.events <- agent.Event{Kind: agent.ToolUse, Tool: "Bash", ToolInput: []byte(`{"command":"ls"}`)}
		s.events <- agent.Event{Kind: agent.Text, Text: "Found it."}
		s.events <- agent.Event{Kind: agent.TurnEnd, Text: "Found it.", Answered: []string{m.ID}}
	default:
		s.events <- agent.Event{Kind: agent.Thinking}
		s.events <- agent.Event{Kind: agent.ToolUse, ToolID: "t1", Tool: "Bash", ToolInput: []byte(`{"command":"ls"}`), ToolNote: "List the files"}
		s.events <- agent.Event{Kind: agent.ToolResult, ToolID: "t1", Err: "failed"}
		s.events <- agent.Event{Kind: agent.Text, Text: "h"}
		s.events <- agent.Event{Kind: agent.Text, Text: "i"}
		s.events <- agent.Event{Kind: agent.TurnEnd, Text: "hi", Answered: []string{m.ID}, Usage: agent.Usage{InputTokens: 10, OutputTokens: 2}}
	}
	return nil
}

func (s *fakeSession) Interrupt() error {
	s.events <- agent.Event{Kind: agent.TurnEnd, Err: "error_during_execution"}
	return nil
}

func (s *fakeSession) Events() <-chan agent.Event { return s.events }

func (s *fakeSession) Close() error {
	s.once.Do(func() { s.closed.Store(true); close(s.events) })
	return nil
}

type fixture struct {
	chat  *fakeChat
	agent *fakeAgent
	m     *Manager
	store *store.Store
	ctx   context.Context // what Run was called with
	done  chan struct{}   // closed when Run returns
	stop  func()
}

func start(t *testing.T, dbPath string) *fixture {
	t.Helper()
	return startWith(t, dbPath, Config{})
}

func startWith(t testing.TB, dbPath string, cfg Config) *fixture {
	t.Helper()
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Priority == "" {
		cfg.Priority = agent.Next
	}
	if cfg.Dir == "" {
		cfg.Dir = "/work"
	}
	f := &fixture{chat: newFakeChat(), agent: &fakeAgent{}, store: st, done: make(chan struct{})}
	f.m = NewManager(f.chat, f.agent, st, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	f.ctx = ctx
	go func() { f.m.Run(ctx); close(f.done) }()
	f.stop = func() { cancel(); <-f.done; st.Close() }
	return f
}

// eventually waits for ok to hold.
func eventually(t testing.TB, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
	}
}

// due has a job run at once, as if a run answering origin had set it.
func (f *fixture) due(t testing.TB, origin chat.Message, prompt string) {
	t.Helper()
	if _, err := f.m.addJob(origin, "0s", prompt, false); err != nil {
		t.Fatal(err)
	}
}

func direct(id, text string) chat.Message {
	return chat.Message{ID: id, ChatID: "chat", Direct: true, Text: text}
}

func TestAnswerAndWarmSession(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()

	f.chat.in <- direct("m1", "hello")
	v, to := f.chat.reply(t, 1)
	if v.Text() != "hi" || v.State != chat.Done || to != "m1" {
		t.Errorf("reply 1 = %+v to %s", v, to)
	}
	want := chat.Item{Kind: chat.Tool, ID: "t1", Tool: "Bash", Text: `{"command":"ls"}`, Note: "List the files", Done: true, Failed: true}
	tools := of(v, chat.Tool)
	if len(tools) != 1 || tools[0] != want || v.Thinking {
		t.Errorf("tool calls = %+v", tools)
	}
	if v.Usage != (chat.Usage{InputTokens: 10, OutputTokens: 2}) || v.Took <= 0 {
		t.Errorf("usage = %+v, took %v", v.Usage, v.Took)
	}
	f.chat.mu.Lock()
	first := f.chat.first["card1"]
	f.chat.mu.Unlock()
	if first.Empty() {
		t.Errorf("reply 1 was posted with nothing to show: %+v", first)
	}

	f.chat.in <- direct("m2", "hello")
	if v, to := f.chat.reply(t, 2); v.Text() != "hi" || to != "m2" {
		t.Errorf("reply 2 = %+v to %s", v, to)
	}
	// What the agent writes before a step is part of the reply.
	f.chat.in <- direct("m3", "look")
	if v, _ := f.chat.reply(t, 3); v.Text() != "Looking.\n\nFound it." || len(of(v, chat.Text)) != 2 {
		t.Errorf("reply 3 = %q of %+v", v.Text(), v.Items)
	}
	if n := len(f.agent.started()); n != 1 {
		t.Errorf("agent started %d times for three messages, want 1", n)
	}
}

func TestIgnoresWhatIsNotForTheBot(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()

	f.chat.in <- chat.Message{ID: "g1", ChatID: "group", Text: "hello"}                                 // not mentioned
	f.chat.in <- chat.Message{ID: "b1", ChatID: "group", Mentioned: true, FromBot: true, Text: "hello"} // another bot
	f.chat.in <- direct("m1", "hello")
	f.chat.in <- direct("m1", "hello") // delivered twice
	f.chat.reply(t, 1)
	f.chat.in <- direct("m2", "/status")
	if v, _ := f.chat.reply(t, 2); !strings.Contains(v.Text(), "idle") {
		t.Errorf("status = %q; a second reply to m1 would have come first", v.Text())
	}
	f.chat.in <- direct("m3", "/help")
	if v, _ := f.chat.reply(t, 3); !strings.Contains(v.Text(), "/new starts a new session") {
		t.Errorf("help = %q", v.Text())
	}
}

func TestEachThreadHasItsOwnSession(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()

	f.chat.in <- chat.Message{ID: "m1", ChatID: "group", Mentioned: true, Text: "hello"}
	f.chat.in <- chat.Message{ID: "m2", ChatID: "group", ThreadID: "t1", Mentioned: true, Text: "hello"}
	f.chat.reply(t, 1)
	f.chat.reply(t, 2)
	if n := len(f.agent.started()); n != 2 {
		t.Errorf("agent started %d times for two scopes, want 2", n)
	}
}

func TestStop(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()

	f.chat.in <- direct("m1", "/stop")
	if v, _ := f.chat.reply(t, 1); v.Text() != "Nothing is running." {
		t.Errorf("idle stop = %q", v.Text())
	}
	f.chat.in <- direct("m2", "long")
	f.chat.in <- direct("m3", "/stop")
	if v, _ := f.chat.reply(t, 2); v.State != chat.Stopped || v.Text() != "working" || v.Note != "" {
		t.Errorf("stopped reply = %+v", v)
	}
	// The process survives a stop.
	f.chat.in <- direct("m4", "hello")
	f.chat.reply(t, 3)
	if n := len(f.agent.started()); n != 1 {
		t.Errorf("agent started %d times, want 1", n)
	}
}

func TestReactionLastsAsLongAsTheWork(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{Ack: "Typing"})
	defer f.stop()

	f.chat.in <- direct("m1", "long")
	if got := f.chat.reacted(t, 1); !slices.Equal(got, []string{"+Typing m1"}) {
		t.Fatalf("while working, reactions = %v", got)
	}
	f.chat.in <- direct("m2", "/stop") // a command is not work
	f.chat.reply(t, 1)
	if got := f.chat.reacted(t, 2); !slices.Equal(got, []string{"+Typing m1", "-Typing m1"}) {
		t.Errorf("once stopped, reactions = %v", got)
	}
	f.chat.in <- direct("m3", "hello")
	f.chat.reply(t, 2)
	if got := f.chat.reacted(t, 4); !slices.Equal(got, []string{"+Typing m1", "-Typing m1", "+Typing m3", "-Typing m3"}) {
		t.Errorf("once answered, reactions = %v", got)
	}
}

func TestAnsweredMessageIsMarked(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{Ack: "Typing", Done: "DONE"})
	defer f.stop()

	f.chat.in <- direct("m1", "long")
	f.chat.reacted(t, 1)
	f.chat.in <- direct("m2", "/stop")
	f.chat.reply(t, 1)
	f.chat.in <- direct("m3", "hello")
	f.chat.reply(t, 2)
	// A message whose run was stopped was not answered.
	if got := f.chat.reacted(t, 5); !slices.Equal(got, []string{"+Typing m1", "-Typing m1", "+Typing m3", "-Typing m3", "+DONE m3"}) {
		t.Errorf("reactions = %v", got)
	}
}

// What the agent writes with nobody waiting is a turn too, and it ends when
// the process is closed.
func TestUnpromptedTurnEndsWithItsProcess(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{Idle: 300 * time.Millisecond})
	defer f.stop()

	f.chat.in <- direct("m1", "hello")
	f.chat.reply(t, 1)
	f.agent.session(0).events <- agent.Event{Kind: agent.Text, Text: "one more thing"}
	if v, _ := f.chat.reply(t, 2); v.State != chat.Stopped || v.Text() != "one more thing" {
		t.Errorf("reply 2 = %+v", v)
	}
}

// A process that ends in an error is reported with how it ended.
func TestKilled(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()

	f.chat.in <- direct("m1", "long")
	f.chat.await(t, 1, func(v chat.View) bool { return v.Text() == "working" })
	f.agent.session(0).events <- agent.Event{Kind: agent.Exited, Err: "signal: killed"}
	f.agent.session(0).Close()
	if v, _ := f.chat.reply(t, 1); v.State != chat.Failed || v.Note != "The agent stopped unexpectedly: signal: killed. Send your message again." {
		t.Errorf("reply after the kill = %+v", v)
	}
}

func TestAgentDiesMidTurn(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()

	f.chat.in <- direct("m1", "long")
	f.chat.await(t, 1, func(v chat.View) bool { return v.Text() == "working" })
	f.agent.session(0).Close() // the process exits on its own
	v, _ := f.chat.reply(t, 1)
	if v.State != chat.Failed || !strings.Contains(v.Note, "stopped unexpectedly") {
		t.Errorf("reply after exit = %+v", v)
	}

	// The conversation is not stuck: the next message starts a process that resumes it.
	f.chat.in <- direct("m2", "hello")
	if v, _ := f.chat.reply(t, 2); v.Text() != "hi" {
		t.Errorf("reply after restart = %+v", v)
	}
	starts := f.agent.started()
	if len(starts) != 2 || starts[1].Resume != "session1" {
		t.Errorf("starts = %+v, want a second start resuming session1", starts)
	}
}

func TestNewSessionAndRestart(t *testing.T) {
	db := filepath.Join(t.TempDir(), "db")
	f := start(t, db)
	f.chat.in <- direct("m1", "hello")
	f.chat.reply(t, 1)
	f.stop()

	// A restarted bridge resumes the saved session.
	f = start(t, db)
	f.chat.in <- direct("m2", "hello")
	f.chat.reply(t, 1)
	if got := f.agent.started()[0]; got.Resume != "session1" || got.Dir != "/work" {
		t.Errorf("start after restart = %+v", got)
	}

	// /new forgets it.
	f.chat.in <- direct("m3", "/new")
	f.chat.reply(t, 2)
	f.chat.in <- direct("m4", "hello")
	f.chat.reply(t, 3)
	if got := f.agent.started()[1]; got.Resume != "" {
		t.Errorf("start after /new resumed %q", got.Resume)
	}
	f.stop()
}

// A message waiting for a run to end starts in the new session when /new
// ends that run.
func TestNewSessionIsNewForAWaitingMessage(t *testing.T) {
	dir := t.TempDir()
	f := startWith(t, filepath.Join(dir, "db"), Config{Private: []string{filepath.Join(dir, "login")}, PrivateDir: filepath.Join(dir, "private")})
	defer f.stop()
	group := func(id, sender, text string) chat.Message {
		return chat.Message{ID: id, ChatID: "group", SenderID: sender, Mentioned: true, Text: text}
	}
	f.chat.in <- group("m1", "ou_1", "long")
	eventually(t, "the long run starts", func() bool { return len(f.agent.started()) == 1 && len(f.agent.session(0).sent()) == 1 })
	f.chat.in <- group("m2", "ou_2", "hello")
	f.chat.in <- group("m3", "ou_1", "/new")
	eventually(t, "the waiting message gets a process", func() bool { return len(f.agent.started()) == 2 })
	if got := f.agent.started()[1]; got.Resume != "" {
		t.Errorf("the waiting message resumed %q after /new", got.Resume)
	}
}

func TestIdleProcessIsClosedAndResumed(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{Idle: 30 * time.Millisecond})
	defer f.stop()

	f.chat.in <- direct("m1", "hello")
	f.chat.reply(t, 1)
	eventually(t, "the idle process is closed", f.agent.session(0).closed.Load)

	f.chat.in <- direct("m2", "hello")
	f.chat.reply(t, 2)
	if starts := f.agent.started(); len(starts) != 2 || starts[1].Resume != "session1" {
		t.Errorf("starts = %+v, want a second start resuming session1", starts)
	}
}

func TestOnlySoManyIdleProcesses(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{MaxWarm: 1})
	defer f.stop()

	f.chat.in <- chat.Message{ID: "a1", ChatID: "a", Direct: true, Text: "hello"}
	f.chat.reply(t, 1)
	f.chat.in <- chat.Message{ID: "b1", ChatID: "b", Direct: true, Text: "hello"}
	f.chat.reply(t, 2)
	eventually(t, "the longest-idle process is closed", f.agent.session(0).closed.Load)
	if f.agent.session(1).closed.Load() {
		t.Error("the newest process was closed too")
	}
}

// Every message is answered once while idle processes are closed to make
// room and started again for the next message.
func TestEveryMessageIsAnsweredAsProcessesAreClosed(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{MaxWarm: 1})
	defer f.stop()

	const chats, each = 4, 10
	for n := range each {
		for c := range chats {
			f.chat.in <- chat.Message{ID: fmt.Sprint("m", c, "-", n), ChatID: fmt.Sprint("chat", c), Direct: true, Text: "hello"}
		}
	}
	answered := map[string]bool{}
	for n := 1; n <= chats*each; n++ {
		v, to := f.chat.reply(t, n)
		if v.Text() != "hi" || answered[to] {
			t.Fatalf("reply %d = %q to %s", n, v.Text(), to)
		}
		answered[to] = true
	}
}

// A process asked to close for being idle may have started on a message by
// the time it hears of it. It then goes on working.
func TestEvictionSparesAProcessThatIsWorking(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()

	f.chat.in <- direct("m1", "long")
	f.chat.await(t, 1, func(v chat.View) bool { return v.Text() == "working" })
	f.m.mu.Lock()
	a := f.m.actors["chat"]
	f.m.mu.Unlock()
	a.evict <- struct{}{} // asked while it was idle, heard now
	f.chat.in <- direct("m2", "/status")
	f.chat.reply(t, 2) // the actor has taken the request to close by now
	if f.agent.session(0).closed.Load() {
		t.Fatal("a working process was closed")
	}
	f.agent.session(0).finish()
	if v, _ := f.chat.reply(t, 1); v.Text() != "working, finished" {
		t.Errorf("reply = %+v", v)
	}
}

func TestSilentRunIsStopped(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{RunIdleTimeout: 30 * time.Millisecond})
	defer f.stop()

	f.chat.in <- direct("m1", "long")
	v, _ := f.chat.reply(t, 1)
	if v.State != chat.Failed || v.Text() != "working" || v.Note != "Stopped: no output for 30ms." {
		t.Errorf("reply = %+v", v)
	}
	f.chat.in <- direct("m2", "hello")
	if v, _ := f.chat.reply(t, 2); v.Text() != "hi" {
		t.Errorf("reply after the stop = %+v", v)
	}
}

func TestLongRunIsStopped(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{RunTimeout: 30 * time.Millisecond})
	defer f.stop()

	f.chat.in <- direct("m1", "long")
	if v, _ := f.chat.reply(t, 1); v.State != chat.Failed || v.Note != "Stopped: the run took longer than 30ms." {
		t.Errorf("reply = %+v", v)
	}
}

func TestDrain(t *testing.T) {
	db := filepath.Join(t.TempDir(), "db")
	f := start(t, db)
	f.chat.in <- chat.Message{ID: "a1", ChatID: "a", Direct: true, Text: "long"}
	f.chat.await(t, 1, func(v chat.View) bool { return v.Text() == "working" })

	f.m.Drain()
	f.chat.in <- chat.Message{ID: "b1", ChatID: "b", Direct: true, Text: "hello"} // kept for later
	select {
	case <-f.done:
		t.Fatal("the bridge stopped while a turn was running")
	case <-time.After(50 * time.Millisecond):
	}
	f.agent.session(0).finish()
	select {
	case <-f.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the bridge did not stop once the turn finished")
	}
	if v, _ := f.chat.reply(t, 1); v.Text() != "working, finished" {
		t.Errorf("the draining turn's reply = %+v", v)
	}
	if n := len(f.agent.started()); n != 1 {
		t.Errorf("agent started %d times; the message that arrived during the drain was run", n)
	}
	f.stop()

	// The next run answers the message that arrived during the drain.
	f = start(t, db)
	defer f.stop()
	if v, to := f.chat.reply(t, 1); v.Text() != "hi" || to != "b1" {
		t.Errorf("reply after restart = %+v to %s", v, to)
	}
}

// A message sent during a run goes to the agent with the priority the
// config names; one that starts a run has none to give.
func TestPriorityOfAMessageDuringARun(t *testing.T) {
	for _, p := range []agent.Priority{agent.Next, agent.Now, agent.Later} {
		f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{Priority: p})
		f.chat.in <- direct("m1", "long")
		f.chat.await(t, 1, func(v chat.View) bool { return v.Text() == "working" })
		f.chat.in <- direct("m2", "long")
		s := f.agent.session(0)
		eventually(t, "the second message reaches the agent", func() bool { return len(s.sent()) == 2 })
		s.mu.Lock()
		got := slices.Clone(s.prios)
		s.mu.Unlock()
		if !slices.Equal(got, []agent.Priority{"", p}) {
			t.Errorf("with priority %s the messages were sent as %q", p, got)
		}
		f.stop()
	}
}

func TestRestartMidRun(t *testing.T) {
	db := filepath.Join(t.TempDir(), "db")
	f := start(t, db)
	f.chat.in <- direct("m1", "long")
	f.chat.await(t, 1, func(v chat.View) bool { return v.Text() == "working" })
	f.stop()

	f = start(t, db)
	defer f.stop()
	if v, to := f.chat.reply(t, 1); to != "m1" || !strings.Contains(v.Text(), "restarted while this was running") {
		t.Errorf("reply after restart = %+v to %s", v, to)
	}
	if n := len(f.agent.started()); n != 0 {
		t.Errorf("the cut-off message was run again")
	}
}

// token returns the token the i-th agent process was started with.
func (f *fixture) token(t *testing.T, i int) string {
	t.Helper()
	token := f.agent.started()[i].ToolsToken
	if token == "" {
		t.Fatal("the agent was started without a token")
	}
	return token
}

func TestAgentSetsAJobAndItRuns(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{ToolsURL: "http://tools", Location: time.UTC})
	defer f.stop()

	f.chat.in <- direct("m1", "/jobs")
	if v, _ := f.chat.reply(t, 1); v.Text() != "No jobs." {
		t.Errorf("/jobs = %q", v.Text())
	}
	f.chat.in <- direct("m2", "hello")
	f.chat.reply(t, 2)
	token := f.token(t, 0)

	if _, err := f.m.AddJob("not-a-token", "1h", "look", false); err == nil {
		t.Error("a job was added without a running agent's token")
	}
	if _, err := f.m.AddJob(token, "whenever", "look", false); err == nil {
		t.Error("a job was added with an unreadable schedule")
	}
	out, err := f.m.AddJob(token, "1h", "look at the build", false)
	if err != nil || !strings.HasPrefix(out, "Added #1 · once · next ") || !strings.HasSuffix(out, " · look at the build") {
		t.Errorf("add = %q, %v", out, err)
	}
	f.chat.in <- direct("m3", "/jobs")
	if v, _ := f.chat.reply(t, 3); !strings.HasPrefix(v.Text(), "#1 · once · next ") {
		t.Errorf("/jobs = %q", v.Text())
	}
	f.chat.in <- direct("m4", "/jobs cancel 1")
	if v, _ := f.chat.reply(t, 4); v.Text() != "Cancelled job #1." {
		t.Errorf("/jobs cancel = %q", v.Text())
	}
	f.chat.in <- direct("m5", "/jobs cancel 1")
	if v, _ := f.chat.reply(t, 5); v.Text() != "That did not work: this conversation has no job #1." {
		t.Errorf("second cancel = %q", v.Text())
	}

	// A job that is due runs in the conversation, and its answer goes under
	// the message the agent was working on when it set the job.
	if _, err := f.m.AddJob(token, "0s", "say it is time", false); err != nil {
		t.Fatal(err)
	}
	if v, to := f.chat.reply(t, 6); v.Text() != "hi" || to != "m2" {
		t.Errorf("job run's reply = %+v to %s", v, to)
	}
	sent := f.agent.session(0).sent()
	if last := sent[len(sent)-1]; !strings.HasPrefix(last, "[Job #2,") || !strings.HasSuffix(last, "say it is time") {
		t.Errorf("the agent was told %q", last)
	}
	// What a person typed and what a job set reach the agent as such.
	if jobs := f.agent.session(0).jobs; jobs[0] || !jobs[len(jobs)-1] {
		t.Errorf("the messages were declared as scheduled: %v", jobs)
	}
	if out, _ := f.m.ListJobs(token); out != "No jobs." {
		t.Errorf("after a one-off job ran, jobs = %q", out)
	}
	if n := len(f.agent.started()); n != 1 {
		t.Errorf("agent started %d times; the job should have run in the warm session", n)
	}
}

func TestRepeatingFreshJob(t *testing.T) {
	db := filepath.Join(t.TempDir(), "db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	origin, _ := json.Marshal(direct("m1", "set it"))
	past := time.Now().Add(-time.Hour)
	id, err := st.AddJob(store.Job{Scope: "chat", Origin: origin, Schedule: "@every 1h", Prompt: "check", Fresh: true, Next: past})
	paused, _ := st.AddJob(store.Job{Scope: "chat", Origin: origin, Schedule: "@every 1h", Prompt: "never"})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	// It came due while the bridge was down, so it runs at the start.
	f := start(t, db)
	defer f.stop()
	if v, to := f.chat.reply(t, 1); v.Text() != "hi" || to != "m1" {
		t.Errorf("first run's reply = %+v to %s", v, to)
	}
	jobs, _ := f.store.Jobs("chat")
	if len(jobs) != 2 || jobs[0].Next.Before(time.Now().Add(59*time.Minute)) {
		t.Fatalf("after a run, jobs = %+v; want the first due in an hour", jobs)
	}

	// Due again: a second run, in a new session of its own.
	f.store.SetJobNext("chat", id, past.Add(time.Minute))
	f.m.nudge()
	f.chat.reply(t, 2)
	starts := f.agent.started()
	if len(starts) != 2 || starts[1].Resume != "" {
		t.Errorf("starts = %+v, want two with nothing resumed", starts)
	}
	if !f.agent.session(0).closed.Load() {
		t.Error("the first run's process was kept for the second")
	}
	for _, s := range []*fakeSession{f.agent.session(0), f.agent.session(1)} {
		if sent := s.sent(); len(sent) != 1 || !strings.HasSuffix(sent[0], "check") {
			t.Errorf("a run was sent %q", sent)
		}
	}

	// Pausing and resuming.
	if out, err := f.m.changeJob("chat", "resume", paused); err != nil || out != fmt.Sprintf("Resumed job #%d.", paused) {
		t.Errorf("resume = %q, %v", out, err)
	}
	if out, err := f.m.changeJob("chat", "pause", id); err != nil || out != fmt.Sprintf("Paused job #%d.", id) {
		t.Errorf("pause = %q, %v", out, err)
	}
	jobs, _ = f.store.Jobs("chat")
	if !jobs[0].Next.IsZero() || jobs[1].Next.Before(time.Now().Add(59*time.Minute)) {
		t.Errorf("after pause and resume, jobs = %+v", jobs)
	}
	if _, err := f.m.changeJob("elsewhere", "cancel", id); err == nil {
		t.Error("another conversation cancelled the job")
	}
}

func TestWhichMessagesAreAnswered(t *testing.T) {
	m := NewManager(nil, nil, nil, Config{Settings: map[string]string{"respond": "mention", "bots": "ignore"}, Chats: map[string]map[string]string{
		"open":   {"respond": "always"},
		"closed": {"respond": "never"},
		"bots":   {"bots": "mention"},
		"alerts": {"bots": "always"},
	}}, nil)
	for name, c := range map[string]struct {
		msg  chat.Message
		want bool
	}{
		"direct":                         {chat.Message{ChatID: "dm", Direct: true}, true},
		"group, mentioned":               {chat.Message{ChatID: "g", Mentioned: true}, true},
		"group, not mentioned":           {chat.Message{ChatID: "g"}, false},
		"open group, not mentioned":      {chat.Message{ChatID: "open"}, true},
		"closed group, mentioned":        {chat.Message{ChatID: "closed", Mentioned: true}, false},
		"bot, mentioning":                {chat.Message{ChatID: "g", FromBot: true, Mentioned: true}, false},
		"bot, mentioning, where allowed": {chat.Message{ChatID: "bots", FromBot: true, Mentioned: true}, true},
		"bot, not mentioning, allowed":   {chat.Message{ChatID: "bots", FromBot: true}, false},
		"bot in an open group":           {chat.Message{ChatID: "open", FromBot: true}, false},
		"bot, not mentioning, always":    {chat.Message{ChatID: "alerts", FromBot: true}, true},
		"person where bots always are":   {chat.Message{ChatID: "alerts"}, false},
		"bot in a direct chat":           {chat.Message{ChatID: "dm", Direct: true, FromBot: true}, false},
	} {
		if got := m.wanted(c.msg); got != c.want {
			t.Errorf("%s: answered = %v, want %v", name, got, c.want)
		}
	}
}

func TestRights(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{Talk: []string{"talker"}, Operate: []string{"operator"}})
	defer f.stop()
	from := func(id, sender, text string) chat.Message {
		m := direct(id, text)
		m.SenderID = sender
		return m
	}

	f.chat.in <- from("m1", "stranger", "hello")
	if v, _ := f.chat.reply(t, 1); v.Text() != "This bot is not set up to answer you." {
		t.Errorf("a stranger was told %q", v.Text())
	}
	if n := len(f.agent.started()); n != 0 {
		t.Errorf("an agent was started for a stranger")
	}
	f.chat.in <- from("m2", "talker", "hello")
	if v, _ := f.chat.reply(t, 2); v.Text() != "hi" {
		t.Errorf("a talker was told %q", v.Text())
	}
	f.chat.in <- from("m3", "talker", "/new")
	if v, _ := f.chat.reply(t, 3); v.Text() != "You may not use /new here." {
		t.Errorf("a talker's /new got %q", v.Text())
	}
	f.chat.in <- from("m4", "talker", "/jobs")
	if v, _ := f.chat.reply(t, 4); v.Text() != "You may not use /jobs here." {
		t.Errorf("a talker's /jobs got %q", v.Text())
	}
	f.chat.in <- from("m5", "talker", "/status")
	if v, _ := f.chat.reply(t, 5); !strings.HasPrefix(v.Text(), "State: ") {
		t.Errorf("a talker's /status got %q", v.Text())
	}
	f.chat.in <- from("m6", "operator", "/new")
	if v, _ := f.chat.reply(t, 6); v.Text() != "Started a new session." {
		t.Errorf("an operator's /new got %q", v.Text())
	}
	f.chat.in <- from("m7", "operator", "hello")
	if v, _ := f.chat.reply(t, 7); v.Text() != "hi" {
		t.Errorf("an operator was told %q", v.Text())
	}
}

func TestAProcessAnswersOneSenderWithPrivatePaths(t *testing.T) {
	dir := t.TempDir()
	private, path := filepath.Join(dir, "private"), filepath.Join(dir, "login")
	f := startWith(t, filepath.Join(dir, "db"), Config{Private: []string{path}, PrivateDir: private})
	defer f.stop()
	group := func(id, sender, text string) chat.Message {
		return chat.Message{ID: id, ChatID: "group", SenderID: sender, Mentioned: true, Text: text}
	}

	f.chat.in <- group("m1", "ou_1", "hello")
	f.chat.reply(t, 1)
	f.chat.in <- group("m2", "ou_1", "hello")
	f.chat.reply(t, 2)
	if starts := f.agent.started(); len(starts) != 1 {
		t.Fatalf("%d agent processes for one sender's two messages", len(starts))
	}

	// Someone else's message waits for the run to end, and then gets a
	// process of its own in the same session.
	f.chat.in <- group("m3", "ou_1", "long")
	eventually(t, "the long run starts", func() bool { return len(f.agent.session(0).sent()) == 3 })
	f.chat.in <- group("m4", "ou_2", "hello")
	f.agent.session(0).finish()
	f.chat.reply(t, 3)
	if v, to := f.chat.reply(t, 4); v.Text() != "hi" || to != "m4" {
		t.Errorf("the second sender was told %q in reply to %s", v.Text(), to)
	}
	if sent := f.agent.session(0).sent(); len(sent) != 3 {
		t.Errorf("the first sender's process was sent %d messages, want its own 3", len(sent))
	}
	starts := f.agent.started()
	if len(starts) != 2 || starts[1].Resume != "session1" {
		t.Fatalf("starts = %+v; want a second process resuming the first's session", starts)
	}
	for i, user := range []string{"ou_1", "ou_2"} {
		wrap := starts[i].Wrap
		if len(wrap) == 0 || wrap[0] != "bwrap" || !slices.Contains(wrap, path) {
			t.Fatalf("sender %s: agent wrapped in %q", user, wrap)
		}
		if own := wrap[slices.Index(wrap, path)-1]; filepath.Dir(own) != filepath.Join(private, user) {
			t.Errorf("sender %s is shown %s at the private path", user, own)
		}
	}
}

func TestSetChangesWhatARunShows(t *testing.T) {
	db := filepath.Join(t.TempDir(), "db")
	general := map[string]string{"steps": "open", "respond": "mention", "bots": "ignore"}
	f := startWith(t, db, Config{Settings: general})
	say := func(id, thread, text string) chat.View {
		f.chat.in <- chat.Message{ID: id, ChatID: "chat", ThreadID: thread, Direct: true, Text: text}
		n, _ := strconv.Atoi(id)
		v, _ := f.chat.reply(t, n)
		return v
	}

	if v := say("1", "", "hello"); len(of(v, chat.Tool)) != 1 || v.Text() != "hi" || v.Settings["steps"] != "open" {
		t.Errorf("steps: %+v", v)
	}
	if v := say("2", "", "/set steps off"); v.Text() != "steps is now off in this chat." {
		t.Errorf("set: %q", v.Text())
	}
	if v := say("3", "", "hello"); v.Settings["steps"] != "off" || v.Text() != "hi" {
		t.Errorf("no steps: %+v", v)
	}
	// A thread follows its chat until it is given a value of its own.
	if v := say("4", "t", "hello"); v.Settings["steps"] != "off" {
		t.Errorf("a thread of a chat without steps: %+v", v)
	}
	if v := say("5", "t", "/set inputs on"); v.Text() != "inputs is now on in this thread." {
		t.Errorf("set in a thread: %q", v.Text())
	}
	if v := say("6", "t", "hello"); v.Settings["inputs"] != "on" || v.Settings["steps"] != "off" {
		t.Errorf("a thread's own value: %+v", v)
	}
	if v := say("7", "", "/set"); v.Text() != "bots: ignore\nfooter: \ninputs: \nrespond: mention\nsteps: off\nstop: \nstreaming: \nthinking:" {
		t.Errorf("list: %q", v.Text())
	}
	if v := say("8", "", "/set steps loud"); !strings.HasPrefix(v.Text(), "Usage: /set") {
		t.Errorf("a bad value: %q", v.Text())
	}
	f.stop()

	// What was set outlives a restart, and "default" undoes it.
	f = startWith(t, db, Config{Settings: general})
	defer f.stop()
	say = func(id, thread, text string) chat.View {
		f.chat.in <- chat.Message{ID: id, ChatID: "chat", ThreadID: thread, Direct: true, Text: text}
		n, _ := strconv.Atoi(id)
		v, _ := f.chat.reply(t, n-8)
		return v
	}
	if v := say("9", "", "hello"); v.Settings["steps"] != "off" {
		t.Errorf("after a restart: %+v", v)
	}
	if v := say("10", "", "/set steps default"); v.Text() != "steps is now open in this chat." {
		t.Errorf("back to the default: %q", v.Text())
	}
	if v := say("11", "", "hello"); len(of(v, chat.Tool)) != 1 {
		t.Errorf("after default: %+v", v)
	}
}

// of returns a reply's items of one kind.
func of(v chat.View, kind chat.Kind) []chat.Item {
	var items []chat.Item
	for _, item := range v.Items {
		if item.Kind == kind {
			items = append(items, item)
		}
	}
	return items
}

func TestReload(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{Talk: []string{"nobody"}})
	defer f.stop()
	f.chat.in <- direct("m1", "hello")
	if v, _ := f.chat.reply(t, 1); v.Text() != "This bot is not set up to answer you." {
		t.Errorf("before: %q", v.Text())
	}
	f.m.Reload(Config{})
	f.chat.in <- direct("m2", "hello")
	if v, _ := f.chat.reply(t, 2); v.Text() != "hi" {
		t.Errorf("after: %q", v.Text())
	}
}

func TestQuietConversationIsForgotten(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{Idle: 30 * time.Millisecond})
	defer f.stop()
	conversations := func() int {
		f.m.mu.Lock()
		defer f.m.mu.Unlock()
		return len(f.m.actors)
	}

	f.chat.in <- direct("m1", "hello")
	f.chat.reply(t, 1)
	eventually(t, "the conversation is let go once its process is closed", func() bool { return conversations() == 0 })

	f.chat.in <- direct("m2", "hello")
	if v, _ := f.chat.reply(t, 2); v.Text() != "hi" {
		t.Errorf("reply after being forgotten = %+v", v)
	}
}

func TestFullConversationTurnsRequestsAway(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()
	// A conversation that takes nothing in.
	f.m.mu.Lock()
	f.m.actors["chat"] = &actor{m: f.m, scope: "chat", inbox: make(chan request)}
	f.m.mu.Unlock()

	done := make(chan struct{})
	go func() { f.chat.in <- direct("m1", "hello"); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a full conversation held up the messages behind it")
	}
	if v, to := f.chat.reply(t, 1); !strings.HasPrefix(v.Text(), "Too many messages") || to != "m1" {
		t.Errorf("reply = %+v to %s", v, to)
	}
}

// A job run in a session of its own that comes due again during its run waits
// for that run to end, and then has a new session.
func TestFreshRequestWaitsForTheRunToEnd(t *testing.T) {
	db := filepath.Join(t.TempDir(), "db")
	st, err := store.Open(db)
	if err != nil {
		t.Fatal(err)
	}
	origin, _ := json.Marshal(direct("m1", "set it"))
	past := time.Now().Add(-time.Hour)
	id, err := st.AddJob(store.Job{Scope: "chat", Origin: origin, Schedule: "@every 1h", Prompt: "long", Fresh: true, Next: past})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	f := start(t, db)
	defer f.stop()
	eventually(t, "the first run starts", func() bool { return len(f.agent.started()) == 1 && len(f.agent.session(0).sent()) == 1 })
	f.store.SetJobNext("chat", id, past.Add(time.Minute))
	f.m.nudge()
	eventually(t, "the job is due again", func() bool {
		left, err := f.store.Unfinished()
		return err == nil && len(left) == 2
	})
	f.agent.session(0).finish()
	eventually(t, "the second run starts", func() bool { return len(f.agent.started()) == 2 && len(f.agent.session(1).sent()) == 1 })
	f.agent.session(1).finish()
	for n := 1; n <= 2; n++ {
		if v, _ := f.chat.reply(t, n); v.Text() != "working, finished" {
			t.Errorf("reply %d = %+v", n, v)
		}
	}
	if sent := f.agent.session(0).sent(); len(sent) != 1 {
		t.Errorf("the first run was also sent %q; a fresh request is not added to a run", sent[1:])
	}
	if starts := f.agent.started(); starts[1].Resume != "" {
		t.Errorf("starts = %+v; want the second run in a new session", starts)
	}
}

func TestAnswerIsPostedAgainWhenItsCardIsGone(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()

	f.chat.in <- direct("m1", "long")
	f.chat.await(t, 1, func(v chat.View) bool { return v.Text() == "working" })
	f.chat.refuseUpdates.Store(true)
	f.agent.session(0).finish()
	if v, to := f.chat.reply(t, 2); v.Text() != "working, finished" || to != "m1" {
		t.Errorf("the answer = %+v to %s", v, to)
	}
}

// An agent whose session starts in a thread is shown what was said there
// before, once, and every message with when it was sent.
func TestAgentIsToldWhatItsThreadSaidBefore(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()
	at := time.Date(2026, 1, 2, 15, 4, 0, 0, time.Local) // times are shown in the bridge's zone
	f.chat.detail = chat.Detail{Sender: "Ana", Chat: "Platform", ReplyTo: &chat.Quote{Sender: "Sam", Text: "the build is red"}}
	f.chat.history = []chat.Quote{{ID: "m0", Sender: "Sam", At: at, Text: "the build is red"},
		{ID: "m1", Sender: "Lee", At: at.Add(time.Minute), Text: "since the\nmerge"}, {ID: "m2", Sender: "Ana", At: at.Add(2 * time.Minute), Text: "why?"}}

	ask := chat.Message{ID: "m2", ChatID: "chat", ThreadID: "t", SenderID: "ou_ana", At: at.Add(2 * time.Minute), Mentioned: true, Text: "why?", ReplyTo: "m0"}
	f.chat.in <- ask
	f.chat.reply(t, 1)
	ask.ID, ask.At = "m3", at.Add(3*time.Minute)
	f.chat.in <- ask
	f.chat.reply(t, 2)
	want := []string{"[From: Ana (ou_ana)]\n[Message: m2]\n[Sent: 2026-01-02 15:06]\n[Chat: Platform (chat)]\n[Earlier in this thread:]\n" +
		"> 2026-01-02 15:05 Lee: since the\n> merge\n[In reply to this message from Sam:]\n> the build is red\n\nwhy?",
		"[From: Ana (ou_ana)]\n[Message: m3]\n[Sent: 2026-01-02 15:07]\n[Chat: Platform (chat)]\n\nwhy?"}
	if sent := f.agent.session(0).sent(); !slices.Equal(sent, want) {
		t.Errorf("the agent was sent\n%q\nwant\n%q", sent, want)
	}
}

func TestAgentIsSentWhatForwardedMessagesAttach(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()
	f.chat.detail = chat.Detail{Sender: "Ana", Forwarded: []chat.Quote{
		{Sender: "Sam", Text: "see"}, {Sender: "Cy", Files: []string{"/media/m1/shot.png"}}}}

	f.chat.in <- chat.Message{ID: "m1", ChatID: "chat", SenderID: "ou_ana", Direct: true, Forwarded: true}
	f.chat.reply(t, 1)
	if sent := f.agent.session(0).sent(); len(sent) != 1 || !strings.Contains(sent[0], "> Sam: see\n> Cy: \n> [Attached: /media/m1/shot.png]\n") {
		t.Errorf("the agent was sent %q", sent)
	}
	if files := f.agent.session(0).attached(); !slices.Equal(files, []string{"/media/m1/shot.png"}) {
		t.Errorf("the agent was sent the files %q", files)
	}
}

func TestAgentIsToldWhatAMessageRefersTo(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()
	f.chat.detail = chat.Detail{Sender: "Ana", Chat: "Platform", Files: []string{"/media/m1/a.png"},
		ReplyTo: &chat.Quote{Sender: "Sam", Text: "the build\nis red", Files: []string{"/media/m0/log.txt"}}}

	ask := chat.Message{ID: "m1", ChatID: "chat", SenderID: "ou_ana", Mentioned: true, Text: "why?", ReplyTo: "m0",
		Files: []chat.File{{Key: "k", Kind: "image"}}}
	f.chat.in <- ask
	f.chat.reply(t, 1)
	want := "[From: Ana (ou_ana)]\n[Message: m1]\n[Chat: Platform (chat)]\n[In reply to this message from Sam:]\n> the build\n> is red\n" +
		"> [Attached: /media/m0/log.txt]\n[Attached: /media/m1/a.png]\n\nwhy?"
	if sent := f.agent.session(0).sent(); len(sent) != 1 || sent[0] != want {
		t.Errorf("the agent was sent\n%q\nwant\n%q", sent, want)
	}
	// What was attached, to the message replied to and to this one, goes with it.
	if files := f.agent.session(0).attached(); !slices.Equal(files, []string{"/media/m0/log.txt", "/media/m1/a.png"}) {
		t.Errorf("the agent was sent the files %q", files)
	}

	// A command for the agent goes to it bare.
	ask.ID, ask.Files = "m2", nil
	f.chat.in <- ask
	f.chat.reply(t, 2)
	ask.ID, ask.Text = "m3", "/compact"
	f.chat.in <- ask
	f.chat.reply(t, 3)
	// Other text that starts with a slash is not a command.
	ask.ID, ask.Text = "m4", "/usr/lib is gone"
	f.chat.in <- ask
	f.chat.reply(t, 4)
	sent := f.agent.session(0).sent()
	// The message replied to was quoted the first time, and is not again.
	again := "[From: Ana (ou_ana)]\n[Message: m2]\n[Chat: Platform (chat)]\n[Attached: /media/m1/a.png]\n\nwhy?"
	if len(sent) != 4 || sent[1] != again || sent[2] != "/compact" ||
		sent[3] != strings.NewReplacer("[Message: m2]", "[Message: m4]", "why?", "/usr/lib is gone").Replace(again) {
		t.Errorf("then the agent was sent %q", sent[1:])
	}
	f.chat.mu.Lock()
	defer f.chat.mu.Unlock()
	if len(f.chat.detailed) != 3 {
		t.Errorf("detail was asked about %+v", f.chat.detailed)
	}
}

func TestStopControl(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()

	f.chat.in <- direct("m1", "long")
	v, _ := f.chat.await(t, 1, func(v chat.View) bool { return v.Text() == "working" })
	if v.Stop == "" {
		t.Fatal("a running reply has no stop control")
	}
	f.chat.in <- chat.Message{ID: "card1", ChatID: "chat", SenderID: "ou_ana", Stop: v.Stop}
	if said := f.chat.told(t); said != "Stopping." {
		t.Errorf("whoever pressed the stop control was told %q", said)
	}
	if v, _ := f.chat.reply(t, 1); v.State != chat.Stopped || v.Text() != "working" {
		t.Errorf("after the stop control was pressed, the reply = %+v", v)
	}
}

func TestAttach(t *testing.T) {
	// Resolved, since the bridge compares where paths really lead.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	private := filepath.Join(dir, "logins")
	for path, content := range map[string]string{"chart.png": "png", "logins/token": "secret"} {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0o700)
		os.WriteFile(filepath.Join(dir, path), []byte(content), 0o600)
	}
	os.Symlink(filepath.Join(private, "token"), filepath.Join(dir, "link"))
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{ToolsURL: "http://tools", Dir: dir,
		Private: []string{private}, PrivateDir: filepath.Join(dir, "copies")})
	defer f.stop()

	ask := direct("m1", "long")
	ask.SenderID = "ou_ana"
	f.chat.in <- ask
	f.chat.await(t, 1, func(v chat.View) bool { return v.Text() == "working" })
	token := f.token(t, 0)
	// The file goes under the message being answered; a path may be relative
	// to where the agent works.
	for _, path := range []string{filepath.Join(dir, "chart.png"), "chart.png"} {
		if out, err := f.m.Attach(f.ctx, token, path); err != nil || out != "Sent." {
			t.Errorf("attach %s = %q, %v", path, out, err)
		}
	}
	// At a private path the bridge would find the real file, not the sender's.
	for _, path := range []string{filepath.Join(private, "token"), "link", "missing"} {
		if _, err := f.m.Attach(f.ctx, token, path); err == nil {
			t.Errorf("%s was sent", path)
		}
	}
	if _, err := f.m.Attach(f.ctx, "not-a-token", "chart.png"); err == nil {
		t.Error("a file was sent without a running agent's token")
	}
	f.chat.mu.Lock()
	defer f.chat.mu.Unlock()
	if want := "m1 " + filepath.Join(dir, "chart.png"); !slices.Equal(f.chat.attached, []string{want, want}) {
		t.Errorf("attached = %q", f.chat.attached)
	}
}

func TestPermit(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{ToolsURL: "http://tools"})
	defer f.stop()

	ask := direct("m1", "long")
	ask.SenderID = "ou_ana"
	f.chat.in <- ask
	f.chat.await(t, 1, func(v chat.View) bool { return v.Text() == "working" })
	token := f.token(t, 0)
	type verdict struct {
		allow bool
		why   string
	}
	permit := func() chan verdict {
		got := make(chan verdict)
		go func() {
			allow, why := f.m.Permit(f.ctx, token, "Bash", json.RawMessage(`{"command":"ls"}`))
			got <- verdict{allow, why}
		}()
		return got
	}
	asked := func(v chat.View) bool { return v.Ask != "" }

	// The question is put under the message being answered, and only its
	// sender's answer counts.
	got := permit()
	v, to := f.chat.await(t, 2, asked)
	if to != "m1" || v.Text() != "May I use `Bash`?" || v.Note != `{"command":"ls"}` {
		t.Errorf("the question = %+v under %s", v, to)
	}
	f.chat.in <- chat.Message{ID: "card2", ChatID: "chat", SenderID: "ou_ben", Answer: v.Ask, Allow: true}
	f.chat.in <- chat.Message{ID: "card2", ChatID: "chat", SenderID: "ou_ana", Answer: v.Ask}
	if g := <-got; g.allow || g.why != "This was denied in the chat." {
		t.Errorf("after someone else allowed and the sender denied: %+v", g)
	}
	if said := f.chat.told(t); said != "Only the person the agent is working for can answer." {
		t.Errorf("someone else was told %q", said)
	}
	if v, _ := f.chat.reply(t, 2); v.Text() != "May I use `Bash`? Denied." || v.Ask != "" {
		t.Errorf("the answered question = %+v", v)
	}

	got = permit()
	v, _ = f.chat.await(t, 3, asked)
	f.chat.in <- chat.Message{ID: "card3", ChatID: "chat", SenderID: "ou_ana", Answer: v.Ask, Allow: true}
	if g := <-got; !g.allow {
		t.Errorf("after the sender allowed: %+v", g)
	}
	if v, _ := f.chat.reply(t, 3); v.Text() != "May I use `Bash`? Allowed." {
		t.Errorf("the allowed question = %+v", v)
	}

	// A question still open when the run is stopped is closed.
	got = permit()
	v, _ = f.chat.await(t, 4, asked)
	f.chat.in <- direct("m2", "/stop")
	if g := <-got; g.allow {
		t.Errorf("after the run was stopped: %+v", g)
	}
	if v, _ := f.chat.reply(t, 4); v.Text() != "May I use `Bash`? Not answered." {
		t.Errorf("the question left open = %+v", v)
	}
	f.chat.in <- chat.Message{ID: "card4", ChatID: "chat", SenderID: "ou_ana", Answer: v.Ask, Allow: true} // too late
	if said := f.chat.told(t); said != "This is no longer waiting for an answer." {
		t.Errorf("a late press was told %q", said)
	}

	if allow, _ := f.m.Permit(f.ctx, "not-a-token", "Bash", nil); allow {
		t.Error("a call was allowed without a running agent's token")
	}
}

// A run nobody asked for has nobody to answer, so it is not asked.
func TestPermitAsksWhoeverTheReplyIsFor(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{ToolsURL: "http://tools"})
	defer f.stop()

	first, second := direct("m1", "long"), direct("m2", "long") // neither turn ends by itself
	first.SenderID, second.SenderID = "ou_ana", "ou_ben"
	f.chat.in <- first
	f.chat.await(t, 1, func(v chat.View) bool { return v.Text() == "working" })
	f.chat.in <- second // joins the run, whose reply stays under the first
	eventually(t, "the second message reaches the agent", func() bool { return len(f.agent.session(0).sent()) == 2 })

	go f.m.Permit(f.ctx, f.token(t, 0), "Bash", json.RawMessage(`{}`))
	v, to := f.chat.await(t, 2, func(v chat.View) bool { return v.Ask != "" })
	if to != "m1" {
		t.Errorf("the question went under %s", to)
	}
	f.chat.in <- chat.Message{ID: "card", ChatID: "chat", SenderID: "ou_ana", Answer: v.Ask, Allow: true}
	if v, _ := f.chat.reply(t, 2); v.Text() != "May I use `Bash`? Allowed." {
		t.Errorf("the answered question = %+v", v)
	}
}

func TestPermitInARunNobodyAskedFor(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{ToolsURL: "http://tools"})
	defer f.stop()

	f.due(t, direct("m0", "set it"), "long")
	eventually(t, "the run to start", func() bool {
		return len(f.agent.started()) == 1 && len(f.agent.session(0).sent()) == 1
	})
	if allow, why := f.m.Permit(f.ctx, f.token(t, 0), "Bash", json.RawMessage(`{}`)); allow || !strings.Contains(why, "Nobody asked") {
		t.Errorf("permit = %v, %q", allow, why)
	}
	f.chat.mu.Lock()
	defer f.chat.mu.Unlock()
	if len(f.chat.order) != 0 {
		t.Errorf("%d cards were posted", len(f.chat.order))
	}
}

func TestAnotherBotsMessagePostsOnceOrNotAtAll(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{ToolsURL: "http://tools", Settings: map[string]string{"respond": "mention", "bots": "always"}})
	defer f.stop()

	f.chat.in <- chat.Message{ID: "m0", ChatID: "oc_ops", FromBot: true, Text: "hello"}
	f.chat.reply(t, 1)
	f.chat.mu.Lock()
	first := f.chat.first["card1"]
	f.chat.mu.Unlock()
	if first.State != chat.Done || first.Text() != "hi" {
		t.Errorf("the reply was first posted as %+v; want only the finished answer", first)
	}

	// The agent may have such a run post nothing.
	f.chat.in <- chat.Message{ID: "m1", ChatID: "oc_ops", FromBot: true, Text: "long"}
	eventually(t, "the second run starts", func() bool { return len(f.agent.session(0).sent()) == 2 })
	if out, err := f.m.Quiet(f.token(t, 0)); err != nil || out == "" {
		t.Fatalf("quiet = %q, %v", out, err)
	}
	f.agent.session(0).finish()
	eventually(t, "the quiet run ends", func() bool {
		left, err := f.store.Unfinished()
		return err == nil && len(left) == 0
	})
	// A bot that mentions this one is waiting for the answer.
	f.chat.in <- chat.Message{ID: "m2", ChatID: "oc_ops", FromBot: true, Mentioned: true, Text: "long"}
	if _, to := f.chat.await(t, 2, func(v chat.View) bool { return v.Text() == "working" }); to != "m2" {
		t.Errorf("the second card answers %s; the quiet run posted after all", to)
	}
	if _, err := f.m.Quiet(f.token(t, 0)); err == nil {
		t.Error("a run someone is waiting on was allowed to stay quiet")
	}
	f.agent.session(0).finish()
}

func TestRunNobodyAskedForPostsOnceOrNotAtAll(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{ToolsURL: "http://tools", Location: time.UTC})
	defer f.stop()

	origin := chat.Message{ID: "m0", ChatID: "oc_ops", Direct: true}
	f.due(t, origin, "hello")
	f.chat.reply(t, 1)
	f.chat.mu.Lock()
	first := f.chat.first["card1"]
	f.chat.mu.Unlock()
	if first.State != chat.Done || first.Text() != "hi" {
		t.Errorf("the reply was first posted as %+v; want only the finished answer", first)
	}

	// The agent may have such a run post nothing.
	f.due(t, origin, "long")
	eventually(t, "the second run starts", func() bool { return len(f.agent.session(0).sent()) == 2 })
	if out, err := f.m.Quiet(f.token(t, 0)); err != nil || out == "" {
		t.Fatalf("quiet = %q, %v", out, err)
	}
	f.agent.session(0).finish()
	eventually(t, "the quiet run ends", func() bool {
		left, err := f.store.Unfinished()
		return err == nil && len(left) == 0
	})
	// A person's message is always answered.
	f.chat.in <- chat.Message{ID: "m1", ChatID: "oc_ops", Direct: true, Text: "long"}
	f.chat.await(t, 2, func(v chat.View) bool { return v.Text() == "working" })
	if _, to := f.chat.await(t, 2, func(chat.View) bool { return true }); to != "m1" {
		t.Errorf("the second card answers %s; the quiet run posted after all", to)
	}
	if _, err := f.m.Quiet(f.token(t, 0)); err == nil {
		t.Error("a run someone is waiting on was allowed to stay quiet")
	}
	if out, err := f.m.History(f.ctx, f.token(t, 0), 500); err != nil || out != "2026-01-02 15:04 Ana: 50 asked of oc_ops\n" {
		t.Errorf("history = %q, %v", out, err)
	}
	f.agent.session(0).finish()
}

func TestOldAttachmentsAreRemoved(t *testing.T) {
	dir := t.TempDir()
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{MediaDir: dir})
	defer f.stop()
	for _, name := range []string{"old", "new"} {
		os.Mkdir(filepath.Join(dir, name), 0o700)
	}
	long := time.Now().Add(-8 * 24 * time.Hour)
	os.Chtimes(filepath.Join(dir, "old"), long, long)

	f.m.prune(time.Now())
	left, _ := os.ReadDir(dir)
	if len(left) != 1 || left[0].Name() != "new" {
		t.Errorf("left after pruning: %v", left)
	}
}

// A turn's log line says where the time before it went. A job's run was
// not received from the chat, so it has nothing to say.
func TestTiming(t *testing.T) {
	at := time.Unix(100, 0)
	p := sent{req: request{Msg: chat.Message{At: at}, At: at.Add(200 * time.Millisecond)}, at: at.Add(500 * time.Millisecond), cold: true}
	if got, want := p.timing(), []any{"delivery", 200 * time.Millisecond, "held", 300 * time.Millisecond, "cold", true}; !slices.Equal(got, want) {
		t.Errorf("timing = %v, want %v", got, want)
	}
	if got := (sent{}).timing(); got != nil {
		t.Errorf("a job's timing = %v", got)
	}
}

// The reaction and the reply are posted while the message's context is still
// being looked up, before the agent has the message.
func TestReplyDoesNotWaitForTheContext(t *testing.T) {
	f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{Ack: "Typing"})
	defer f.stop()
	f.chat.detailing = make(chan struct{})
	release := sync.OnceFunc(func() { close(f.chat.detailing) })
	defer release() // before the bridge stops, which waits for the lookup

	f.chat.in <- direct("m1", "hello")
	if got := f.chat.reacted(t, 1); !slices.Equal(got, []string{"+Typing m1"}) {
		t.Errorf("reactions = %v", got)
	}
	if v, to := f.chat.await(t, 1, func(v chat.View) bool { return v.State == chat.Running }); v.Stop == "" || to != "m1" {
		t.Errorf("the reply during the lookup = %+v to %s", v, to)
	}
	if sent := f.agent.session(0).sent(); len(sent) != 0 {
		t.Errorf("the agent was sent %q before the lookup ended", sent)
	}
	release()
	if v, _ := f.chat.reply(t, 1); v.Text() != "hi" {
		t.Errorf("the answer = %+v", v)
	}
}

// The reply is posted when the agent has the message, before it has written
// anything, so that posting it does not hold the agent's first words back.
func TestReplyIsPostedBeforeTheAgentWrites(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()

	f.chat.in <- direct("m1", "wait")
	if v, to := f.chat.await(t, 1, func(v chat.View) bool { return v.State == chat.Running }); len(v.Items) != 0 || v.Stop == "" || to != "m1" {
		t.Errorf("the reply before any output = %+v to %s", v, to)
	}
}

// What the agent says it thought is among a reply's steps where the chat
// asks for it, and is no part of the answer.
func TestReplyListsWhatTheAgentThought(t *testing.T) {
	for thinking, want := range map[string][]chat.Item{
		"on": {{Kind: chat.Thought, Text: "List them."}, {Kind: chat.Tool, ID: "t1", Tool: "Bash", Text: `{"command":"ls"}`, Done: true},
			{Kind: chat.Thought, Text: "Two."}, {Kind: chat.Text, Text: "Two files."}},
		"off": {{Kind: chat.Tool, ID: "t1", Tool: "Bash", Text: `{"command":"ls"}`, Done: true}, {Kind: chat.Text, Text: "Two files."}},
	} {
		f := startWith(t, filepath.Join(t.TempDir(), "db"), Config{Settings: map[string]string{"respond": "mention", "bots": "ignore", "thinking": thinking}})
		f.chat.in <- direct("m1", "think")
		if v, _ := f.chat.reply(t, 1); !slices.Equal(v.Items, want) || v.Text() != "Two files." || v.Last() != "Two files." {
			t.Errorf("thinking %s: items %+v, text %q, last %q", thinking, v.Items, v.Text(), v.Last())
		}
		f.stop()
	}
}

// A reply says the agent is thinking from when it has the message.
func TestReplySaysTheAgentIsThinking(t *testing.T) {
	f := start(t, filepath.Join(t.TempDir(), "db"))
	defer f.stop()

	f.chat.in <- direct("m1", "wait")
	if v, _ := f.chat.await(t, 1, func(v chat.View) bool { return v.Thinking }); v.State != chat.Running || len(v.Items) != 0 {
		t.Errorf("the reply before the agent has written = %+v", v)
	}
}
