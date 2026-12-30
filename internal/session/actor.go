package session

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/tusharmurali/tether/internal/agent"
	"github.com/tusharmurali/tether/internal/chat"
	"github.com/tusharmurali/tether/internal/sandbox"
)

// sent is a request handed to the agent and not yet answered.
type sent struct {
	id   string // the ID the agent knows it by
	req  request
	at   time.Time
	cold bool // a process was started for it
	// clear takes off the reaction the message was given, and marks the
	// message as answered if it was.
	clear func(answered bool)
}

// timing says where the time before a turn went, for the log: how long the
// platform took to deliver the message, how long the bridge then held it,
// and whether a process had to be started for it. A job's run has none.
func (p sent) timing() []any {
	if p.req.At.IsZero() {
		return nil
	}
	return []any{"delivery", p.req.At.Sub(p.req.Msg.At), "held", p.at.Sub(p.req.At), "cold", p.cold}
}

// turn is the reply being built for the agent's current turn.
type turn struct {
	view  chat.View
	views chan chat.View // the newest view not yet posted; see Manager.post
	asked time.Time      // when the message it replies to went to the agent
	first time.Time      // when the agent's first output arrived; zero until then
	// late says nothing is posted until the turn ends: nobody asked for
	// this run, so nobody is waiting to watch it.
	late bool
}

type actor struct {
	m     *Manager
	scope string
	inbox chan request
	evict chan struct{} // the manager asks for an idle process to be closed

	sess      agent.Session // nil while no process is running
	from      string        // the sender whose private paths the process sees
	sessionID string
	commands  []string // the commands the agent takes, once it has said
	resumed   bool     // the process was started from a saved session
	pending   []sent
	turn      *turn
	last      request
	token     string          // lets the running agent process act for this conversation
	origin    chat.Message    // the message the process is working for; guarded by m.mu
	unasked   bool            // nobody is waiting for what the process is working on; guarded by m.mu
	mute      bool            // the agent asked that this run post nothing; guarded by m.mu
	quoted    map[string]bool // the messages already shown to the agent as replied to
	unread    bool            // the session is new: it has not seen what its thread said before
	stopping  bool
	deferred  []request // fresh requests waiting for the running one to end
	heard     time.Time // when the agent last produced output or was sent a message
	quiet     time.Time // when the agent last finished all its work
	cause     string    // why the process is about to exit, if the agent said
}

func (a *actor) run(ctx context.Context) {
	inbox, draining := a.inbox, a.m.draining
	for {
		if inbox == nil && len(a.pending) == 0 {
			a.cool()
			return
		}
		if a.sess == nil && a.turn == nil && inbox != nil && a.m.retire(a) {
			return
		}
		var events <-chan agent.Event
		if a.sess != nil {
			events = a.sess.Events()
		}
		var timer <-chan time.Time
		if at, _ := a.deadline(); !at.IsZero() {
			timer = time.After(time.Until(at))
		}
		select {
		case <-ctx.Done():
			if a.turn != nil { // nothing more can be posted
				close(a.turn.views)
				a.turn = nil
			}
			a.cool()
			return
		case <-draining:
			inbox, draining = nil, nil // finish the running turn and take nothing new
		case req := <-inbox:
			a.request(ctx, req)
		case ev, ok := <-events:
			if ok {
				a.event(ctx, ev)
			} else {
				a.exited(ctx)
			}
		case <-a.evict:
			if len(a.pending) == 0 {
				a.cool()
			}
		case <-timer:
			if at, why := a.deadline(); !at.IsZero() && !time.Now().Before(at) {
				if why == "" {
					a.cool()
				} else {
					a.close(ctx, chat.Failed, why)
				}
			}
		}
	}
}

// deadline returns when the actor must next act without being prompted, or
// the zero time for never. why is empty when an idle process is to be closed,
// and otherwise says why a run is to be stopped.
func (a *actor) deadline() (at time.Time, why string) {
	cfg := a.m.cfg()
	switch {
	case a.sess == nil:
	case len(a.pending) == 0:
		if cfg.Idle > 0 {
			at = a.quiet.Add(cfg.Idle)
		}
	default:
		if cfg.RunTimeout > 0 {
			at, why = a.pending[0].at.Add(cfg.RunTimeout), "Stopped: the run took longer than "+cfg.RunTimeout.String()+"."
		}
		if t := a.heard.Add(cfg.RunIdleTimeout); cfg.RunIdleTimeout > 0 && (at.IsZero() || t.Before(at)) {
			at, why = t, "Stopped: no output for "+cfg.RunIdleTimeout.String()+"."
		}
	}
	return at, why
}

func (a *actor) request(ctx context.Context, req request) {
	a.last = req
	text := strings.TrimSpace(req.Text)
	command, args, _ := strings.Cut(text, " ")
	cfg, from := a.m.cfg(), req.Msg.SenderID
	switch {
	case req.Unasked:
		a.send(ctx, req, text)
	case len(cfg.Talk) > 0 && !slices.Contains(cfg.Talk, from) && !slices.Contains(cfg.Operate, from):
		a.m.say(ctx, req, "This bot is not set up to answer you.")
	case (text == "/new" || text == "/stop" || command == "/jobs" || command == "/set") && len(cfg.Operate) > 0 && !slices.Contains(cfg.Operate, from):
		a.m.say(ctx, req, "You may not use "+command+" here.")
	case text == "/new":
		// The session is forgotten before the run ends, so that a request
		// waiting for that takes up a new one.
		if err := a.m.store.ClearSession(a.scope); err != nil {
			a.m.log.Error("clear session", "scope", a.scope, "err", err)
		}
		a.sessionID, a.quoted = "", nil
		a.close(ctx, chat.Stopped, "")
		a.m.say(ctx, req, "Started a new session.")
	case text == "/stop":
		if len(a.pending) == 0 {
			a.m.say(ctx, req, "Nothing is running.")
			return
		}
		a.stopping = true
		if err := a.sess.Interrupt(); err != nil {
			a.m.log.Error("interrupt", "scope", a.scope, "err", err)
		}
		a.m.finish(req)
	case text == "/status":
		a.m.say(ctx, req, a.status())
	case text == "/help":
		a.m.say(ctx, req, help)
	case command == "/set":
		a.m.say(ctx, req, a.m.setCommand(req.Msg, args))
	case command == "/jobs":
		a.m.say(ctx, req, a.m.jobsCommand(a.scope, args))
	default:
		a.send(ctx, req, text)
	}
}

func (a *actor) send(ctx context.Context, req request, text string) {
	cfg := a.m.cfg()
	// A process sees one sender's private paths, so it answers nobody else.
	other := a.sess != nil && len(cfg.Private) > 0 && req.Msg.SenderID != a.from
	if (req.Fresh || other) && len(a.pending) > 0 {
		a.deferred = append(a.deferred, req) // it needs a process of its own, once this run ends
		return
	}
	if a.sess != nil && len(a.pending) == 0 && (req.Fresh || other) {
		a.cool()
	}
	cold := a.sess == nil
	if cold {
		resume, err := a.m.store.Session(a.scope)
		if err != nil {
			a.m.log.Error("load session", "scope", a.scope, "err", err)
		}
		if req.Fresh {
			resume = ""
		}
		if resume == "" {
			a.quoted, a.unread = nil, true // a new session has read nothing
		}
		opts := agent.Options{Dir: cfg.Dir, Dirs: cfg.Dirs, Resume: resume, Prompt: cfg.Prompt}
		if cfg.ToolsURL != "" {
			a.token = uuid.NewString()
			opts.ToolsURL, opts.ToolsToken = cfg.ToolsURL, a.token
		}
		sess, err := a.start(ctx, req.Msg.SenderID, opts)
		if err != nil {
			a.m.log.Error("start agent", "scope", a.scope, "err", err)
			a.m.say(ctx, req, "The agent could not be started: "+err.Error())
			return
		}
		a.sess, a.from, a.resumed, a.sessionID = sess, req.Msg.SenderID, resume != "", ""
	}
	// The reaction and the reply are posted now, while the message's context
	// is looked up and the agent works, so that neither waits for the chat.
	clear, began := a.react(ctx, req), a.turn == nil
	if began {
		a.begin(ctx)
		a.show()
	}
	var files []string
	if !req.Unasked {
		text, files = a.inContext(ctx, req.Msg, text)
	}
	m := agent.Message{ID: uuid.NewString(), Text: text, Files: files, Scheduled: req.Unasked}
	if len(a.pending) > 0 {
		m.Priority = cfg.Priority
	}
	if err := a.sess.Send(m); err != nil {
		// The process is gone; its exit arrives on the events channel next.
		a.m.log.Error("send to agent", "scope", a.scope, "err", err)
	}
	a.heard = time.Now()
	a.pending = append(a.pending, sent{m.ID, req, a.heard, cold, clear})
	a.m.busy(a, a.pending[0].req)
	if began {
		a.turn.asked = a.heard // the turn is timed from when the agent had the message
	}
	if err := a.m.store.Start(req.ID); err != nil {
		a.m.log.Error("start request", "id", req.ID, "err", err)
	}
}

// react marks a message as being worked on, without waiting for the chat. It
// returns what takes the mark off, and marks a message that was answered as
// that, which does not wait either. A chat tells whoever wrote a message of a
// reaction to it, so the second mark is how they hear that the answer is
// there.
func (a *actor) react(ctx context.Context, req request) (clear func(answered bool)) {
	ack, done := a.m.cfg().Ack, a.m.cfg().Done
	if req.unwatched() {
		return func(bool) {}
	}
	reacted := make(chan func(context.Context) error, 1)
	a.m.posting.Go(func() {
		var remove func(context.Context) error
		if ack != "" {
			var err error
			if remove, err = a.m.chat.React(ctx, req.Msg.ID, ack); err != nil {
				a.m.log.Warn("react", "id", req.ID, "err", err)
			}
		}
		reacted <- remove
	})
	return func(answered bool) {
		a.m.posting.Go(func() {
			if remove := <-reacted; remove != nil {
				if err := remove(ctx); err != nil {
					a.m.log.Warn("remove reaction", "id", req.ID, "err", err)
				}
			}
			if answered && done != "" {
				if _, err := a.m.chat.React(ctx, req.Msg.ID, done); err != nil {
					a.m.log.Warn("react", "id", req.ID, "err", err)
				}
			}
		})
	}
}

// start runs an agent process for a sender.
func (a *actor) start(ctx context.Context, from string, opts agent.Options) (agent.Session, error) {
	if cfg := a.m.cfg(); len(cfg.Private) > 0 {
		wrap, err := sandbox.Command(cfg.PrivateDir, from, cfg.Private)
		if err != nil {
			return nil, err
		}
		opts.Wrap = wrap
	}
	return a.m.agent.Start(ctx, opts)
}

func (a *actor) event(ctx context.Context, ev agent.Event) {
	a.heard = time.Now()
	switch ev.Kind {
	case agent.Started:
		a.sessionID, a.commands = ev.SessionID, ev.Commands
		a.saveSession()
		return
	case agent.Exited:
		a.cause = ev.Err
		return
	}
	t := a.begin(ctx)
	if t.first.IsZero() {
		t.first = a.heard
	}
	switch ev.Kind {
	case agent.Thinking:
		t.view.Thinking = true
		if ev.Text != "" && t.view.Settings["thinking"] == "on" {
			t.add(chat.Thought, ev.Text)
		}
		a.show()
	case agent.Text:
		t.add(chat.Text, ev.Text)
		t.view.Thinking = false
		a.show()
	case agent.ToolUse:
		t.view.Thinking = false
		t.view.Items = append(t.view.Items, chat.Item{Kind: chat.Tool, ID: ev.ToolID, Tool: ev.Tool, Text: bounded(string(ev.ToolInput)), Note: ev.ToolNote})
		a.show()
	case agent.ToolResult:
		// With every call returned, the agent is thinking again.
		t.view.Thinking = true
		for i := range t.view.Items {
			item := &t.view.Items[i]
			if item.Kind == chat.Tool && item.ID == ev.ToolID {
				item.Done, item.Failed = true, ev.Err != ""
			}
			if item.Kind == chat.Tool && !item.Done {
				t.view.Thinking = false
			}
		}
		a.show()
	case agent.TurnEnd:
		if t.view.Text() == "" && ev.Text != "" {
			t.add(chat.Text, ev.Text) // nothing of the answer arrived as it was written
		}
		t.view.State, t.view.Usage, t.view.Thinking = chat.Done, chat.Usage(ev.Usage), false
		switch {
		case a.stopping:
			t.view.State = chat.Stopped
		case ev.Err != "":
			t.view.State, t.view.Note = chat.Failed, "The run failed: "+ev.Err
		}
		a.stopping = false
		timing := []any{"scope", a.scope, "first", t.first.Sub(t.asked), "total", time.Since(t.asked)}
		if len(a.pending) > 0 {
			timing = append(timing, a.pending[0].timing()...)
		}
		a.m.log.Info("turn", timing...)
		done := t.view.State == chat.Done
		a.end()
		a.answered(ctx, ev.Answered, done)
	}
}

// add adds to what the agent is writing or thinking, or starts a piece of
// its own when the last thing in the reply is of another kind.
func (t *turn) add(kind chat.Kind, text string) {
	if n := len(t.view.Items); n > 0 && t.view.Items[n-1].Kind == kind {
		t.view.Items[n-1].Text += text
		return
	}
	t.view.Items = append(t.view.Items, chat.Item{Kind: kind, Text: text})
}

// exited handles the agent process ending on its own.
func (a *actor) exited(ctx context.Context) {
	a.sess = nil
	if a.resumed && a.sessionID == "" {
		// It never came up from the saved session, so that session is unusable.
		if err := a.m.store.ClearSession(a.scope); err != nil {
			a.m.log.Error("clear session", "scope", a.scope, "err", err)
		}
	}
	why := "The agent stopped unexpectedly"
	if a.cause != "" {
		why += ": " + a.cause
	}
	a.cause = ""
	a.close(ctx, chat.Failed, why+". Send your message again.")
}

// close ends the agent process, telling whoever was waiting on it why.
func (a *actor) close(ctx context.Context, state chat.State, why string) {
	if a.turn != nil || len(a.pending) > 0 {
		t := a.begin(ctx)
		t.view.State, t.view.Note = state, why
		a.end()
	}
	a.cool()
	for _, p := range a.pending {
		p.clear(false)
		a.m.finish(p.req)
	}
	a.pending, a.stopping = nil, false
	a.resume(ctx)
}

// resume takes up the requests that were waiting for a run to end.
func (a *actor) resume(ctx context.Context) {
	waiting := a.deferred
	a.deferred = nil
	for _, req := range waiting {
		a.request(ctx, req)
	}
}

// cool ends the agent process, if there is one, and with it a turn that
// nobody was waiting on. Its session stays saved, so the next message resumes
// it.
func (a *actor) cool() {
	if a.sess != nil {
		a.sess.Close()
		a.sess = nil
	}
	if a.turn != nil {
		a.turn.view.State = chat.Stopped
		a.end()
	}
	a.m.gone(a)
}

// begin returns the reply for the current turn, starting one if needed.
func (a *actor) begin(ctx context.Context) *turn {
	if a.turn == nil {
		t := &turn{views: make(chan chat.View, 1), asked: time.Now()}
		req := a.last
		if len(a.pending) > 0 {
			req, t.asked = a.pending[0].req, a.pending[0].at
		}
		to := req.Msg
		t.late, t.view.Stop, t.view.Settings = req.unwatched(), a.scope, a.m.settings(to)
		t.view.Thinking = true // until it writes or calls a tool
		a.turn = t
		a.m.posting.Go(func() { a.m.post(ctx, to, t.views) })
	}
	return a.turn
}

// show hands the current reply to its poster, in place of a view the poster
// has not taken yet. A reply is first shown when it has something to show,
// and one nobody asked for when the run has ended.
func (a *actor) show() {
	t := a.turn
	if t.view.State == chat.Running && (t.late || t.view.Empty()) {
		return
	}
	select {
	case <-t.views:
	default:
	}
	v := t.view
	v.Items = slices.Clone(v.Items) // the turn goes on changing its own
	t.views <- v
}

// end shows the current reply a last time and closes the turn.
func (a *actor) end() {
	a.turn.view.Took = time.Since(a.turn.asked)
	if !a.m.muted(a) {
		a.show()
	}
	close(a.turn.views)
	a.turn = nil
	a.m.drop(a)
}

// answered drops the messages a finished turn answered. A turn that names none
// answered every message sent so far.
func (a *actor) answered(ctx context.Context, ids []string, done bool) {
	var left []sent
	for _, p := range a.pending {
		if len(ids) == 0 || slices.Contains(ids, p.id) {
			p.clear(done)
			a.m.finish(p.req)
		} else {
			left = append(left, p)
		}
	}
	a.pending = left
	if len(left) > 0 {
		a.m.busy(a, left[0].req)
	} else {
		a.quiet = time.Now()
		a.saveSession() // stamps the session as just used
		a.m.rest(a)
		a.resume(ctx)
	}
}

func (a *actor) saveSession() {
	if a.sessionID == "" {
		return
	}
	if err := a.m.store.SetSession(a.scope, a.sessionID); err != nil {
		a.m.log.Error("save session", "scope", a.scope, "err", err)
	}
}

func (a *actor) status() string {
	state := "no agent process"
	switch {
	case len(a.pending) > 0:
		state = "running"
	case a.sess != nil:
		state = "idle, agent process warm"
	}
	id := a.sessionID
	if id == "" {
		id, _ = a.m.store.Session(a.scope)
	}
	if id == "" {
		id = "none"
	}
	return fmt.Sprintf("State: %s\nSession: %s", state, id)
}

// help lists the bridge's own commands.
const help = "/new starts a new session\n" +
	"/stop stops the running turn\n" +
	"/status shows the session and what is running\n" +
	"/jobs lists jobs: /jobs pause 3, /jobs resume 3, /jobs cancel 3\n" +
	"/set shows or changes a setting for this chat or thread: /set steps open\n" +
	"Anything else that starts with / goes to the agent."

// bounded cuts a tool call's input, which can be a whole file, down to what
// a reply could show of it.
func bounded(input string) string {
	const max = 2000
	if len(input) <= max {
		return input
	}
	return strings.ToValidUTF8(input[:max], "") + "…"
}
