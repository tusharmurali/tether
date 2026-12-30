// Package claude drives Claude Code as one long-lived process per session,
// speaking its stream-json protocol over stdin and stdout.
package claude

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/tusharmurali/tether/internal/agent"
)

// Agent starts Claude Code sessions.
type Agent struct {
	Command string   // defaults to "claude"
	Args    []string // extra flags, such as --model or --permission-mode
	Stderr  io.Writer
	// Grace is how long Close waits at each step (input closed, then SIGTERM)
	// before escalating. Defaults to 10 seconds.
	Grace time.Duration
}

type session struct {
	cmd    *exec.Cmd
	stdin  *os.File
	events chan agent.Event
	exited chan struct{}
	closed chan struct{} // closed by Close: nobody reads events any more
	once   sync.Once
	grace  time.Duration
	write  sync.Mutex
	seq    atomic.Int64
}

// Start launches the process. The session lives until Close or process exit;
// ctx only bounds the launch itself.
func (a *Agent) Start(ctx context.Context, opts agent.Options) (agent.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	command := a.Command
	if command == "" {
		command = "claude"
	}
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--include-partial-messages"}
	if opts.Resume != "" {
		args = append(args, "--resume", opts.Resume)
	}
	for _, dir := range opts.Dirs {
		args = append(args, "--add-dir", dir)
	}
	if opts.Prompt != "" {
		args = append(args, "--append-system-prompt", opts.Prompt)
	}
	if opts.ToolsURL != "" {
		config, err := json.Marshal(map[string]any{"mcpServers": map[string]any{server: map[string]any{
			"type": "http", "url": opts.ToolsURL, "headers": map[string]string{"Authorization": "Bearer ${" + tokenEnv + "}"},
			// Claude Code otherwise tells the agent the tools' names alone,
			// and has it look up what each is for.
			"alwaysLoad": true,
		}}})
		if err != nil {
			return nil, err
		}
		// With a permission prompt tool, Claude Code offers the agent a tool
		// that asks the user a question. The chat has no way to answer one,
		// so it is turned off and the agent asks in what it writes.
		args = append(args, "--mcp-config", string(config), "--allowedTools", "mcp__"+server,
			"--permission-prompt-tool", "mcp__"+server+"__approve", "--disallowedTools", "AskUserQuestion")
	}
	args = append(args, a.Args...)

	argv := append(slices.Clone(opts.Wrap), command)
	cmd := exec.Command(argv[0], append(argv[1:], args...)...)
	cmd.Dir = opts.Dir
	// Claude Code takes a message declared as a scheduled run only from a
	// process started with this set.
	cmd.Env = append(os.Environ(), "CLAUDE_CODE_HOST_SCHEDULED_RUN=1")
	if opts.ToolsURL != "" {
		cmd.Env = append(cmd.Env, tokenEnv+"="+opts.ToolsToken)
	}
	cmd.Stderr = a.Stderr
	// Its own process group, so Close can signal the agent and everything it started.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// A pipe of our own, so that a write to a process that has stopped
	// reading can time out.
	input, stdin, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdin = input
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	input.Close()
	if err != nil {
		stdin.Close()
		return nil, fmt.Errorf("start %s: %w", command, err)
	}
	s := &session{cmd: cmd, stdin: stdin, events: make(chan agent.Event, 256),
		exited: make(chan struct{}), closed: make(chan struct{}), grace: a.Grace}
	if s.grace == 0 {
		s.grace = 10 * time.Second
	}
	go s.read(stdout)
	return s, nil
}

func (s *session) read(stdout io.Reader) {
	for r := bufio.NewReader(stdout); ; {
		b, err := r.ReadBytes('\n')
		for _, ev := range parse(b) {
			s.emit(ev)
		}
		if err != nil {
			break
		}
	}
	if err := s.cmd.Wait(); err != nil {
		// Not after Close, which stops delivery before it ends the process.
		s.emit(agent.Event{Kind: agent.Exited, Err: err.Error()})
	}
	close(s.exited)
	close(s.events)
}

// emit delivers an event, unless the session has been closed. The caller
// keeps reading either way, so the process is never blocked on output.
func (s *session) emit(ev agent.Event) {
	select {
	case <-s.closed:
		return
	default:
	}
	select {
	case s.events <- ev:
	case <-s.closed:
	}
}

func (s *session) Events() <-chan agent.Event { return s.events }

func (s *session) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.write.Lock()
	defer s.write.Unlock()
	s.stdin.SetWriteDeadline(time.Now().Add(writeTimeout))
	_, err = s.stdin.Write(append(b, '\n'))
	return err
}

// writeTimeout is how long a write to the agent may take. Its input is a
// pipe, so a write waits only if the agent has stopped reading.
const writeTimeout = 10 * time.Second

// server is the name the agent knows the bridge's MCP server by.
const server = "tether"

// tokenEnv names the environment variable the agent's process holds its
// token in. Claude Code puts it into the MCP config, which names it, so the
// token is in no file and on no command line for another process to read.
const tokenEnv = "TETHER_TOKEN"

func (s *session) Send(m agent.Message) error {
	var content any = m.Text
	if pictures := pictures(m.Files); len(pictures) > 0 {
		content = append([]any{map[string]any{"type": "text", "text": m.Text}}, pictures...)
	}
	line := map[string]any{
		"type":               "user",
		"message":            map[string]any{"role": "user", "content": content},
		"parent_tool_use_id": nil, // it is not a tool's result
	}
	if m.ID != "" {
		line["uuid"] = m.ID
	}
	if m.Priority != "" {
		line["priority"] = string(m.Priority)
	}
	if m.Scheduled {
		line["origin"] = map[string]any{"kind": "task-notification", "subkind": "scheduled-trigger", "fireReason": "scheduled"}
	}
	return s.send(line)
}

// pictures returns the files that are pictures of a kind the model takes, as
// the blocks of a message that hold them. A file that cannot be read is left
// to the agent, which was told where it is.
func pictures(files []string) []any {
	var blocks []any
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		switch kind := http.DetectContentType(data); kind {
		case "image/jpeg", "image/png", "image/gif", "image/webp":
			blocks = append(blocks, map[string]any{"type": "image", "source": map[string]any{
				"type": "base64", "media_type": kind, "data": base64.StdEncoding.EncodeToString(data)}})
		}
	}
	return blocks
}

func (s *session) Interrupt() error {
	return s.send(map[string]any{
		"type":       "control_request",
		"request_id": "interrupt-" + strconv.FormatInt(s.seq.Add(1), 10),
		"request":    map[string]any{"subtype": "interrupt"},
	})
}

// Close interrupts whatever the agent is doing and closes its input, which
// ends it cleanly, and escalates to SIGTERM and then SIGKILL on its process
// group if it does not exit.
func (s *session) Close() error {
	s.once.Do(func() { close(s.closed) })
	s.Interrupt() // otherwise it finishes its turn before it reads the end of input
	s.write.Lock()
	s.stdin.Close()
	s.write.Unlock()
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		select {
		case <-s.exited:
			return nil
		case <-time.After(s.grace):
			syscall.Kill(-s.cmd.Process.Pid, sig)
		}
	}
	<-s.exited
	return nil
}

// line is the subset of a stream-json output line that the bridge reads.
type line struct {
	Type      string   `json:"type"`
	Subtype   string   `json:"subtype"`
	SessionID string   `json:"session_id"`
	Parent    string   `json:"parent_tool_use_id"`
	Result    string   `json:"result"`
	IsError   bool     `json:"is_error"`
	Errors    []string `json:"errors"`
	Answered  []string `json:"user_message_uuids"`
	Commands  []string `json:"slash_commands"`
	Usage     struct {
		Input      int `json:"input_tokens"`
		CacheWrite int `json:"cache_creation_input_tokens"`
		CacheRead  int `json:"cache_read_input_tokens"`
		Output     int `json:"output_tokens"`
	} `json:"usage"`
	Event struct {
		Type  string `json:"type"`
		Block struct {
			Type string `json:"type"`
		} `json:"content_block"`
		Delta struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"delta"`
	} `json:"event"`
	Message struct {
		// Content is a list of blocks, or plain text in a user message
		// that the bridge itself sent.
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

// block is one piece of a message's content.
type block struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	ToolID  string          `json:"tool_use_id"`
	IsError bool            `json:"is_error"`
}

// blocks reads a message's content. Content that is not a list has none.
func blocks(raw json.RawMessage) []block {
	var bs []block
	json.Unmarshal(raw, &bs)
	return bs
}

// note returns what a tool call is for. Claude Code has the agent describe
// some calls, such as a command, for the person reading along. A call with
// no description is known by the first thing it was passed: the file it
// reads, the pattern it searches for.
func note(input json.RawMessage) string {
	var described struct {
		Description string `json:"description"`
	}
	json.Unmarshal(input, &described)
	if described.Description != "" {
		return described.Description
	}
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.Token() // the opening brace
	dec.Token() // the first field's name
	var first string
	dec.Decode(&first)
	return first
}

// parse turns one output line into its events. Lines the bridge has no use
// for have none.
func parse(b []byte) []agent.Event {
	var l line
	if json.Unmarshal(b, &l) != nil {
		return nil
	}
	switch l.Type {
	case "system":
		if l.Subtype == "init" {
			return []agent.Event{{Kind: agent.Started, SessionID: l.SessionID, Commands: l.Commands}}
		}
	case "stream_event":
		// Text comes from the deltas of the main conversation; a subagent's
		// own output is not the answer.
		if l.Parent == "" && l.Event.Type == "content_block_delta" && l.Event.Delta.Type == "text_delta" {
			return []agent.Event{{Kind: agent.Text, Text: l.Event.Delta.Text}}
		}
		if l.Parent == "" && l.Event.Type == "content_block_start" && l.Event.Block.Type == "thinking" {
			return []agent.Event{{Kind: agent.Thinking}}
		}
		// Claude Code gives a summary of the thinking only where its
		// showThinkingSummaries setting is on; otherwise the deltas are empty.
		if l.Parent == "" && l.Event.Type == "content_block_delta" && l.Event.Delta.Type == "thinking_delta" && l.Event.Delta.Thinking != "" {
			return []agent.Event{{Kind: agent.Thinking, Text: l.Event.Delta.Thinking}}
		}
	case "assistant":
		// Text was already delivered by deltas, so only tool calls are read
		// here.
		if l.Parent != "" {
			break
		}
		var evs []agent.Event
		for _, c := range blocks(l.Message.Content) {
			if c.Type == "tool_use" {
				evs = append(evs, agent.Event{Kind: agent.ToolUse, Tool: c.Name, ToolID: c.ID, ToolInput: c.Input, ToolNote: note(c.Input)})
			}
		}
		return evs
	case "user":
		// A tool's result comes back as a user message.
		if l.Parent != "" {
			break
		}
		var evs []agent.Event
		for _, c := range blocks(l.Message.Content) {
			if c.Type != "tool_result" {
				continue
			}
			ev := agent.Event{Kind: agent.ToolResult, ToolID: c.ToolID}
			if c.IsError {
				ev.Err = "failed"
			}
			evs = append(evs, ev)
		}
		return evs
	case "result":
		ev := agent.Event{Kind: agent.TurnEnd, Text: l.Result, SessionID: l.SessionID, Answered: l.Answered,
			Usage: agent.Usage{InputTokens: l.Usage.Input + l.Usage.CacheWrite + l.Usage.CacheRead,
				OutputTokens: l.Usage.Output}}
		switch {
		case l.Subtype != "success":
			ev.Err = cmp.Or(strings.Join(l.Errors, "; "), l.Subtype)
		case l.IsError: // an API error, which the result then describes
			ev.Err, ev.Text = l.Result, ""
		}
		return []agent.Event{ev}
	}
	return nil
}
