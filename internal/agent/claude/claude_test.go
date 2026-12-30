package claude

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tusharmurali/tether/internal/agent"
)

func TestParse(t *testing.T) {
	tests := []struct {
		name string
		line string
		want []agent.Event
	}{
		{"init", `{"type":"system","subtype":"init","session_id":"s1","slash_commands":["compact","review"]}`,
			[]agent.Event{{Kind: agent.Started, SessionID: "s1", Commands: []string{"compact", "review"}}}},
		{"text delta", `{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}}`,
			[]agent.Event{{Kind: agent.Text, Text: "hi"}}},
		{"what it thought", `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hm"}}}`,
			[]agent.Event{{Kind: agent.Thinking, Text: "hm"}}},
		{"thinking it does not report", `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":""}}}`,
			nil},
		{"what a subagent thought", `{"type":"stream_event","parent_tool_use_id":"toolu_1","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hm"}}}`,
			nil},
		{"subagent text is not the answer", `{"type":"stream_event","parent_tool_use_id":"toolu_1","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"x"}}}`,
			nil},
		{"tool use", `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls","description":"List the files"}}]}}`,
			[]agent.Event{{Kind: agent.ToolUse, Tool: "Bash", ToolID: "toolu_1", ToolInput: json.RawMessage(`{"command":"ls","description":"List the files"}`), ToolNote: "List the files"}}},
		{"a tool call with no description", `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"/a/b.go","limit":10}}]}}`,
			[]agent.Event{{Kind: agent.ToolUse, Tool: "Read", ToolID: "toolu_1", ToolInput: json.RawMessage(`{"file_path":"/a/b.go","limit":10}`), ToolNote: "/a/b.go"}}},
		{"a tool call passed no text first", `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"T","input":{"n":3,"s":"x"}}]}}`,
			[]agent.Event{{Kind: agent.ToolUse, Tool: "T", ToolID: "toolu_1", ToolInput: json.RawMessage(`{"n":3,"s":"x"}`)}}},
		{"thinking", `{"type":"stream_event","parent_tool_use_id":null,"event":{"type":"content_block_start","content_block":{"type":"thinking","thinking":""}}}`,
			[]agent.Event{{Kind: agent.Thinking}}},
		{"a subagent's thinking", `{"type":"stream_event","parent_tool_use_id":"toolu_1","event":{"type":"content_block_start","content_block":{"type":"thinking"}}}`, nil},
		{"tool calls made together", `{"type":"assistant","message":{"content":[{"type":"text","text":"Both."},{"type":"tool_use","id":"toolu_1","name":"Read","input":{}},{"type":"tool_use","id":"toolu_2","name":"Grep","input":{}}]}}`,
			[]agent.Event{{Kind: agent.ToolUse, Tool: "Read", ToolID: "toolu_1", ToolInput: json.RawMessage(`{}`)},
				{Kind: agent.ToolUse, Tool: "Grep", ToolID: "toolu_2", ToolInput: json.RawMessage(`{}`)}}},
		{"their results together", `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"a"},{"type":"tool_result","tool_use_id":"toolu_2","content":"b","is_error":true}]}}`,
			[]agent.Event{{Kind: agent.ToolResult, ToolID: "toolu_1"}, {Kind: agent.ToolResult, ToolID: "toolu_2", Err: "failed"}}},
		{"tool result", `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"a.txt","is_error":false}]}}`,
			[]agent.Event{{Kind: agent.ToolResult, ToolID: "toolu_1"}}},
		{"a subagent's tool result", `{"type":"user","parent_tool_use_id":"toolu_9","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"x"}]}}`,
			nil},
		{"the bridge's own message", `{"type":"user","message":{"content":"hello"}}`, nil},
		{"assistant text is skipped", `{"type":"assistant","message":{"content":[{"type":"text","text":"hi"}]}}`,
			nil},
		{"result", `{"type":"result","subtype":"success","is_error":false,"result":"done","session_id":"s1","total_cost_usd":0.25,"usage":{"input_tokens":4,"cache_creation_input_tokens":100,"cache_read_input_tokens":1000,"output_tokens":83}}`,
			[]agent.Event{{Kind: agent.TurnEnd, Text: "done", SessionID: "s1", Usage: agent.Usage{InputTokens: 1104, OutputTokens: 83}}}},
		{"API error", `{"type":"result","subtype":"success","is_error":true,"result":"Invalid API key","session_id":"s1"}`,
			[]agent.Event{{Kind: agent.TurnEnd, SessionID: "s1", Err: "Invalid API key"}}},
		{"interrupted result", `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"","session_id":"s1"}`,
			[]agent.Event{{Kind: agent.TurnEnd, SessionID: "s1", Err: "error_during_execution"}}},
		{"failed result that says why", `{"type":"result","subtype":"error_during_execution","is_error":true,"errors":["No conversation found with session ID: s0"],"session_id":"s0"}`,
			[]agent.Event{{Kind: agent.TurnEnd, SessionID: "s0", Err: "No conversation found with session ID: s0"}}},
		{"other system line", `{"type":"system","subtype":"status"}`, nil},
		{"not json", `Waiting for background work`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotJSON, _ := json.Marshal(parse([]byte(tt.line)))
			wantJSON, _ := json.Marshal(tt.want)
			if string(gotJSON) != string(wantJSON) {
				t.Errorf("got %s, want %s", gotJSON, wantJSON)
			}
		})
	}
}

// fake is a stand-in agent: a shell script that answers each input line with
// one result line, so the process handling is tested without Claude.
const fake = `#!/bin/sh
echo '{"type":"system","subtype":"init","session_id":"fake"}'
while IFS= read -r line; do
  echo '{"type":"result","subtype":"success","result":"ok","session_id":"fake","usage":{"input_tokens":3,"output_tokens":4}}'
done`

// script writes an executable shell script and returns its path. The driver's
// own stream-json flags reach it as arguments, which the scripts ignore.
func script(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "agent")
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func next(t *testing.T, s agent.Session, kind agent.Kind) agent.Event {
	t.Helper()
	timeout := time.After(120 * time.Second)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatalf("session ended while waiting for event kind %d", kind)
			}
			if ev.Kind == kind {
				return ev
			}
		case <-timeout:
			t.Fatalf("timed out waiting for event kind %d", kind)
		}
	}
}

// The token reaches the agent in its environment alone: a command line and a
// file can be read by other processes of the same user.
func TestToolsTokenIsOnlyInTheEnvironment(t *testing.T) {
	dir := t.TempDir()
	a := &Agent{Command: script(t, `#!/bin/sh
printf '%s' "$*" > args
echo '{"type":"system","subtype":"init","session_id":"'"$TETHER_TOKEN"'"}'
cat > /dev/null`)}
	s, err := a.Start(context.Background(), agent.Options{Dir: dir, ToolsURL: "http://127.0.0.1:1/mcp", ToolsToken: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if ev := next(t, s, agent.Started); ev.SessionID != "secret" {
		t.Errorf("the agent's environment has the token %q", ev.SessionID)
	}
	args, err := os.ReadFile(filepath.Join(dir, "args"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), "secret") || !strings.Contains(string(args), `"Authorization":"Bearer ${TETHER_TOKEN}"`) {
		t.Errorf("arguments = %s", args)
	}
	// The agent is told what the bridge's tools are for, not their names alone.
	if !strings.Contains(string(args), `"alwaysLoad":true`) {
		t.Errorf("arguments = %s", args)
	}
	// The chat cannot answer the agent's question tool, so it is not offered.
	if !strings.Contains(string(args), "--disallowedTools AskUserQuestion") {
		t.Errorf("arguments = %s", args)
	}
}

// A message's priority is written on its line as Claude Code reads it, and
// one sent with Now is marked as a person's.
func TestSendWritesPriority(t *testing.T) {
	dir := t.TempDir()
	s, err := (&Agent{Command: script(t, "#!/bin/sh\ncat > input")}).Start(context.Background(), agent.Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, p := range []agent.Priority{"", agent.Next, agent.Now, agent.Later} {
		if err := s.Send(agent.Message{Text: "x", Priority: p}); err != nil {
			t.Fatal(err)
		}
	}
	var lines []string
	for deadline := time.Now().Add(5 * time.Second); len(lines) < 4 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		b, _ := os.ReadFile(filepath.Join(dir, "input"))
		lines = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	var got []string
	for _, l := range lines {
		var line struct {
			Priority string `json:"priority"`
			Origin   struct {
				Kind string `json:"kind"`
			} `json:"origin"`
		}
		if err := json.Unmarshal([]byte(l), &line); err != nil {
			t.Fatalf("line %q: %v", l, err)
		}
		if !strings.Contains(l, `"parent_tool_use_id":null`) {
			t.Errorf("line %q does not say that it is no tool's result", l)
		}
		got = append(got, line.Priority+"/"+line.Origin.Kind)
	}
	if want := []string{"/", "next/", "now/", "later/"}; !slices.Equal(got, want) {
		t.Errorf("lines carry %q, want %q", got, want)
	}
}

// A job's prompt is declared as a scheduled run, which Claude Code takes only
// from a process started for it.
func TestSendDeclaresAScheduledRun(t *testing.T) {
	dir := t.TempDir()
	s, err := (&Agent{Command: script(t, "#!/bin/sh\nprintf '%s' \"$CLAUDE_CODE_HOST_SCHEDULED_RUN\" > env\ncat > input")}).Start(context.Background(), agent.Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, m := range []agent.Message{{Text: "x"}, {Text: "x", Scheduled: true, Priority: agent.Now}} {
		if err := s.Send(m); err != nil {
			t.Fatal(err)
		}
	}
	var lines []string
	for deadline := time.Now().Add(5 * time.Second); len(lines) < 2 && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		b, _ := os.ReadFile(filepath.Join(dir, "input"))
		lines = strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	var got []string
	for _, l := range lines {
		var line struct {
			Origin struct {
				Kind, Subkind, FireReason string
			} `json:"origin"`
		}
		if err := json.Unmarshal([]byte(l), &line); err != nil {
			t.Fatalf("line %q: %v", l, err)
		}
		got = append(got, line.Origin.Kind+"/"+line.Origin.Subkind+"/"+line.Origin.FireReason)
	}
	if want := []string{"//", "task-notification/scheduled-trigger/scheduled"}; !slices.Equal(got, want) {
		t.Errorf("lines carry %q, want %q", got, want)
	}
	if env, _ := os.ReadFile(filepath.Join(dir, "env")); string(env) != "1" {
		t.Errorf("CLAUDE_CODE_HOST_SCHEDULED_RUN = %q", env)
	}
}

// A picture among a message's files is in the message itself, as Claude
// Code takes one; another kind of file is left where it was saved.
func TestPicturesAreInTheMessage(t *testing.T) {
	dir := t.TempDir()
	a := &Agent{Command: script(t, `#!/bin/sh
echo '{"type":"system","subtype":"init","session_id":"fake"}'
head -n 1 > in
cat > /dev/null`)}
	s, err := a.Start(context.Background(), agent.Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	next(t, s, agent.Started)
	png, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=")
	os.WriteFile(filepath.Join(dir, "shot"), png, 0o600)
	os.WriteFile(filepath.Join(dir, "log.txt"), []byte("a log"), 0o600)
	if err := s.Send(agent.Message{Text: "why?", Files: []string{filepath.Join(dir, "shot"), filepath.Join(dir, "log.txt"), filepath.Join(dir, "gone")}}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	in, err := os.ReadFile(filepath.Join(dir, "in"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Message struct {
			Content []struct {
				Type, Text string
				Source     struct {
					Type      string
					MediaType string `json:"media_type"`
					Data      string
				}
			}
		}
	}
	if err := json.Unmarshal(in, &got); err != nil {
		t.Fatalf("%v: %s", err, in)
	}
	c := got.Message.Content
	if len(c) != 2 || c[0].Type != "text" || c[0].Text != "why?" || c[1].Type != "image" ||
		c[1].Source.Type != "base64" || c[1].Source.MediaType != "image/png" || c[1].Source.Data != base64.StdEncoding.EncodeToString(png) {
		t.Errorf("the agent was sent %s", in)
	}
}

func TestSessionLifecycle(t *testing.T) {
	a := &Agent{Command: script(t, fake)}
	s, err := a.Start(context.Background(), agent.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if ev := next(t, s, agent.Started); ev.SessionID != "fake" {
		t.Errorf("session id = %q", ev.SessionID)
	}
	for range 2 {
		if err := s.Send(agent.Message{Text: "hello"}); err != nil {
			t.Fatal(err)
		}
		want := agent.Usage{InputTokens: 3, OutputTokens: 4}
		if ev := next(t, s, agent.TurnEnd); ev.Text != "ok" || ev.Usage != want {
			t.Errorf("result = %q, usage %+v", ev.Text, ev.Usage)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, open := <-s.Events(); open {
		t.Error("events still open after Close")
	}
}

func TestExitInAnError(t *testing.T) {
	a := &Agent{Command: script(t, "#!/bin/sh\nkill -KILL $$\n")}
	s, err := a.Start(context.Background(), agent.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if ev := next(t, s, agent.Exited); ev.Err != "signal: killed" {
		t.Errorf("exit event = %+v", ev)
	}
	if _, open := <-s.Events(); open {
		t.Error("events still open after the process was killed")
	}
}

func TestWrapped(t *testing.T) {
	// The wrapper runs the agent as a child and passes on its exit status,
	// as a sandbox does.
	wrap := []string{"sh", "-c", `"$@"`, "sh"}
	a := &Agent{Command: script(t, fake)}
	s, err := a.Start(context.Background(), agent.Options{Dir: t.TempDir(), Wrap: wrap})
	if err != nil {
		t.Fatal(err)
	}
	next(t, s, agent.Started)
	if err := s.Send(agent.Message{Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	if ev := next(t, s, agent.TurnEnd); ev.Text != "ok" {
		t.Errorf("result = %q", ev.Text)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	a = &Agent{Command: script(t, "#!/bin/sh\nkill -KILL $$\n")}
	if s, err = a.Start(context.Background(), agent.Options{Dir: t.TempDir(), Wrap: wrap}); err != nil {
		t.Fatal(err)
	}
	// The wrapper passes the kill on as it likes: as a signal or as a status.
	if ev := next(t, s, agent.Exited); ev.Err == "" {
		t.Errorf("exit event = %+v", ev)
	}
}

func TestCloseKillsAProcessThatIgnoresInput(t *testing.T) {
	a := &Agent{Command: script(t, "#!/bin/sh\ntrap '' TERM\nwhile :; do sleep 1; done\n"), Grace: 200 * time.Millisecond}
	s, err := a.Start(context.Background(), agent.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
}

// TestLive drives a real Claude Code process. It needs a logged-in claude and
// spends a few short model calls, so it only runs when TETHER_LIVE is set.
func TestLive(t *testing.T) {
	if os.Getenv("TETHER_LIVE") == "" {
		t.Skip("set TETHER_LIVE=1 to run against a real claude")
	}
	s, err := (&Agent{Stderr: os.Stderr}).Start(context.Background(), agent.Options{Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const first, second = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	s.Send(agent.Message{ID: first, Text: "Reply with exactly the word: one"})
	id := next(t, s, agent.Started).SessionID
	if id == "" {
		t.Error("no session id")
	}
	end := next(t, s, agent.TurnEnd)
	if end.Text != "one" || end.Err != "" {
		t.Errorf("turn 1 = %+v", end)
	}
	t.Logf("turn 1 answered %v", end.Answered)

	// A message sent with Now during a long answer cuts that answer short.
	s.Send(agent.Message{Text: "Write the integers from 1 to 400, one per line, and nothing else."})
	next(t, s, agent.Text)
	s.Send(agent.Message{ID: second, Text: "Stop and reply with exactly the word: steered", Priority: agent.Now})
	cut := next(t, s, agent.TurnEnd)
	if strings.Contains(cut.Text, "400") {
		t.Error("the long answer was not cut short")
	}
	end = next(t, s, agent.TurnEnd)
	if end.Text != "steered" {
		t.Errorf("steered turn = %+v", end)
	}
	t.Logf("steered turn answered %v", end.Answered)

	s.Send(agent.Message{Text: "Write the integers from 1 to 400, one per line, and nothing else."})
	next(t, s, agent.Text)
	if err := s.Interrupt(); err != nil {
		t.Fatal(err)
	}
	if end = next(t, s, agent.TurnEnd); end.Err == "" {
		t.Errorf("interrupted turn reported no error: %+v", end)
	}
}
