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
	id  string // the ID the agent knows it by
	req request
	at  time.Time
	// clear takes off the reaction the message was given.
	clear func()
}

// turn is the reply being built for the agent's current turn.
type turn struct {
	view  chat.View
	views chan chat.View // the newest view not yet posted; see Manager.post
	asked time.Time      // when the message it replies to went to the agent
	first time.Time      // when the agent's first output arrived
	// stepped says the agent has called a tool since it last wrote any of
	// its answer.
	stepped bool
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
	unasked   bool            // nobody typed what the process is working on; guarded by m.mu
	mute      bool            // the agent asked that this run post nothing; guarded by m.mu
	quoted    map[string]bool // the messages already shown to the agent as replied to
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
			at, why = a.pending[0].at.Add(cfg.RunTimeout), "Stopped: the run took longer than "+short(cfg.RunTimeout)+"."
		}
		if t := a.heard.Add(cfg.RunIdleTimeout); cfg.RunIdleTimeout > 0 && (at.IsZero() || t.Before(at)) {
			at, why = t, "Stopped: no output for "+short(cfg.RunIdleTimeout)+"."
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
		a.close(ctx, chat.Stopped, "")
		if err := a.m.store.ClearSession(a.scope); err != nil {
			a.m.log.Error("clear session", "scope", a.scope, "err", err)
		}
		a.sessionID, a.quoted = "", nil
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
	rotate := cfg.Rotate
	idle := a.sess != nil && len(a.pending) == 0
	if idle && (req.Fresh || other || rotate > 0 && time.Since(a.quiet) > rotate) {
		a.cool()
	}
	if a.sess == nil {
		resume, used, err := a.m.store.Session(a.scope)
		if err != nil {
			a.m.log.Error("load session", "scope", a.scope, "err", err)
		}
		if req.Fresh || rotate > 0 && time.Since(used) > rotate {
			resume = ""
		}
		if resume == "" {
			a.quoted = nil // a new session has read nothing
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
	if !req.Unasked {
		text = a.inContext(ctx, req.Msg, text)
	}
	m := agent.Message{ID: uuid.NewString(), Text: text}
	switch {
	case req.Scheduled:
		m.Source = agent.Scheduled
	case req.Unasked:
		m.Source = agent.Outside
	}
	if len(a.pending) > 0 {
		m.Priority = cfg.Priority
	}
	if err := a.sess.Send(m); err != nil {
		// The process is gone; its exit arrives on the events channel next.
		a.m.log.Error("send to agent", "scope", a.scope, "err", err)
	}
	a.heard = time.Now()
	a.pending = append(a.pending, sent{m.ID, req, a.heard, a.react(ctx, req)})
	a.m.busy(a, a.pending[0].req)
	if err := a.m.store.Start(req.ID); err != nil {
		a.m.log.Error("start request", "id", req.ID, "err", err)
	}
}

// react marks a message as being worked on, without waiting for the chat. It
// returns what takes the mark off, which does not wait either.
func (a *actor) react(ctx context.Context, req request) (clear func()) {
	emoji := a.m.cfg().Ack
	if emoji == "" || req.Unasked {
		return func() {}
	}
	reacted := make(chan func(context.Context) error, 1)
	go func() {
		remove, err := a.m.chat.React(ctx, req.Msg.ID, emoji)
		if err != nil {
			a.m.log.Warn("react", "id", req.ID, "err", err)
		}
		reacted <- remove
	}()
	return func() {
		go func() {
			remove := <-reacted
			if remove == nil {
				return
			}
			if err := remove(ctx); err != nil {
				a.m.log.Warn("remove reaction", "id", req.ID, "err", err)
			}
		}()
	}
}

// start runs an agent process for a sender, or for the bot itself when there
// is none: nobody sent a webhook's prompt.
func (a *actor) start(ctx context.Context, from string, opts agent.Options) (agent.Session, error) {
	if cfg := a.m.cfg(); from != "" && len(cfg.Private) > 0 {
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
	case agent.Text:
		t := a.begin(ctx)
		t.write(chat.Text, ev.Text, t.stepped) // what it writes after a tool call is a new paragraph
		t.stepped = false
		a.show()
	case agent.Thinking:
		// Some models say that they are reasoning, but not what.
		if t := a.begin(ctx); t.view.Settings["reasoning"] != "off" && ev.Text != "" {
			t.write(chat.Thought, ev.Text, false)
			a.show()
		}
	case agent.ToolUse:
		t := a.begin(ctx)
		t.stepped = true
		t.view.Items = append(t.view.Items, chat.Item{Kind: chat.Tool, ID: ev.ToolID, Tool: ev.Tool, About: ev.ToolAbout, Text: bounded(string(ev.ToolInput)), At: time.Now()})
		a.show()
	case agent.ToolResult:
		t := a.begin(ctx)
		for i := range t.view.Items {
			if item := &t.view.Items[i]; item.Kind == chat.Tool && item.ID == ev.ToolID {
				item.Done, item.Failed, item.Output, item.Took = true, ev.Err != "", bounded(ev.Text), time.Since(item.At)
				a.show()
			}
		}
	case agent.Compacted:
		t := a.begin(ctx)
		t.view.Items = []chat.Item{{Text: "Compacted the conversation."}}
		t.stepped = true // what it writes next is a new paragraph
		a.show()
	case agent.Killed:
		a.cause = ev.Err
	case agent.TurnEnd:
		t := a.begin(ctx)
		if t.view.Text() == "" && ev.Text != "" {
			t.write(chat.Text, ev.Text, true) // nothing of the answer arrived as it was written
		}
		t.view.State, t.view.Usage = chat.Done, chat.Usage(ev.Usage)
		switch {
		case a.stopping:
			t.view.State = chat.Stopped
		case ev.Err != "":
			t.view.State, t.view.Note = chat.Failed, "The run failed: "+ev.Err
		}
		a.stopping = false
		a.m.log.Info("turn", "scope", a.scope, "first", t.first.Sub(t.asked), "total", time.Since(t.asked))
		a.end()
		a.answered(ctx, ev.Answered)
	}
}

// write adds to what the agent is writing of one kind, or starts a piece of
// its own when the last thing in the reply is of another kind.
func (t *turn) write(kind chat.Kind, text string, fresh bool) {
	if n := len(t.view.Items); n > 0 && t.view.Items[n-1].Kind == kind && !fresh {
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
		p.clear()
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
		t := &turn{views: make(chan chat.View, 1), asked: time.Now(), first: a.heard}
		req := a.last
		if len(a.pending) > 0 {
			req, t.asked = a.pending[0].req, a.pending[0].at
		}
		to := req.Msg
		t.late, t.view.Stop, t.view.Settings = req.Unasked, a.scope, a.m.settings(to)
		a.turn = t
		a.m.posting.Go(func() { a.m.post(ctx, to, t.views) })
	}
	return a.turn
}

// show hands the current reply to its poster, in place of a view the poster
// has not taken yet. A reply is first shown when the run has something to
// show, and one nobody asked for when the run has ended.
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
	// Whatever tool calls were still out have ended with the run.
	for i, item := range a.turn.view.Items {
		a.turn.view.Items[i].Done = item.Kind == chat.Tool
	}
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
func (a *actor) answered(ctx context.Context, ids []string) {
	var left []sent
	for _, p := range a.pending {
		if len(ids) == 0 || slices.Contains(ids, p.id) {
			p.clear()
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
		id, _, _ = a.m.store.Session(a.scope)
	}
	if id == "" {
		id = "none"
	}
	return fmt.Sprintf("State: %s\nSession: %s", state, id)
}

// bounded cuts a tool call's input or output, which can be a whole file, down to what
// a reply could show of it.
func bounded(input string) string {
	const max = 2000
	if len(input) <= max {
		return input
	}
	return strings.ToValidUTF8(input[:max], "") + "…"
}

// short writes a duration without its zero units: 30m, not 30m0s.
func short(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
