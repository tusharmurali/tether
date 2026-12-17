package lark

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"

	"github.com/tusharmurali/tether/internal/chat"
)

// elements returns what the card of a view shows.
func elements(t *testing.T, v chat.View) (streaming bool, shown []string) {
	t.Helper()
	return parts(t, card(v, answer(v, v.Text())))
}

func parts(t *testing.T, content string) (streaming bool, shown []string) {
	t.Helper()
	var c struct {
		Config struct {
			Streaming bool `json:"streaming_mode"`
		}
		Body struct {
			Elements []struct {
				Tag      string
				Content  string
				Text     struct{ Content string }
				Expanded bool
				Header   struct{ Title struct{ Content string } }
				Elements []struct {
					Content string
					Text    struct{ Content string }
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(content), &c); err != nil {
		t.Fatalf("%v in card:\n%s", err, content)
	}
	for _, e := range c.Body.Elements {
		switch e.Tag {
		case "collapsible_panel":
			shown = append(shown, fmt.Sprintf("panel %s (open %v): %s", e.Header.Title.Content, e.Expanded, e.Elements[0].Content+e.Elements[0].Text.Content))
		default:
			shown = append(shown, e.Tag+": "+e.Content+e.Text.Content)
		}
	}
	return c.Config.Streaming, shown
}

func TestCard(t *testing.T) {
	items := []chat.Item{
		{Kind: chat.Thought, Text: "They want a list."},
		{Kind: chat.Text, Text: "Looking."},
		{Kind: chat.Tool, Tool: "Bash", Text: `{"command":"ls"}`, Done: true},
		{Kind: chat.Tool, Tool: "Read", Text: `{"file_path":"` + strings.Repeat("a", 100) + `"}`, Done: true, Failed: true},
		{Kind: chat.Tool, Tool: "Grep", Text: `{}`},
		{Kind: chat.Text, Text: "Two files."},
	}
	on := map[string]string{"steps": "open", "reasoning": "collapsed", "footer": "on", "streaming": "on"}
	for name, c := range map[string]struct {
		view      chat.View
		streaming bool
		want      []string
	}{
		"nothing yet":                {chat.View{Stop: "chat", Settings: on}, true, []string{"markdown: Thinking…", "button: Stop"}},
		"nothing yet, not streaming": {chat.View{Stop: "chat"}, false, []string{"markdown: Thinking…", "button: Stop"}},
		"under way": {chat.View{Stop: "chat", Settings: on, Items: items}, true, []string{
			"panel Reasoning (open false): They want a list.",
			"panel 3 steps (open true): ✓ Bash {\"command\":\"ls\"}\n✗ Read {\"file_path\":\"" + strings.Repeat("a", 66) + "…\n• Grep {}",
			"markdown: Looking.\n\nTwo files.", "button: Stop",
		}},
		"finished": {chat.View{State: chat.Done, Stop: "chat", Settings: on, Items: items[1:3], Took: 83400 * time.Millisecond,
			Usage: chat.Usage{InputTokens: 45200, OutputTokens: 310}}, false, []string{
			"panel 1 step (open true): ✓ Bash {\"command\":\"ls\"}",
			"markdown: Looking.",
			"markdown: 1m23s · 1 step · 45.2k tokens in, 310 out",
		}},
		"finished, footer off":   {chat.View{State: chat.Done, Items: items[1:2], Took: time.Second}, false, []string{"markdown: Looking."}},
		"finished with no words": {chat.View{State: chat.Done}, false, []string{"markdown: Done."}},
		"stopped":                {chat.View{State: chat.Stopped, Items: items[1:2]}, false, []string{"markdown: Looking.\n\nStopped."}},
		"stopped before a word":  {chat.View{State: chat.Stopped}, false, []string{"markdown: Stopped."}},
		"failed":                 {chat.View{State: chat.Failed, Items: items[1:2], Note: "The run failed: x"}, false, []string{"markdown: Looking.", "div: The run failed: x"}},
		"not streaming":          {chat.View{Settings: map[string]string{"streaming": "off"}}, false, []string{"markdown: Thinking…"}},
	} {
		if streaming, got := elements(t, c.view); streaming != c.streaming || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: streaming %v, elements:\n%q\nwant\n%q", name, streaming, got, c.want)
		}
	}

	// A long run lists its latest steps, and shows the latest of its reasoning.
	var long []chat.Item
	for i := range maxSteps + 5 {
		long = append(long, chat.Item{Kind: chat.Tool, Tool: fmt.Sprint("T", i), Done: true},
			chat.Item{Kind: chat.Thought, Text: strings.Repeat("x", 999)})
	}
	_, got := elements(t, chat.View{Items: long})
	if len(got) != 3 || !strings.HasPrefix(got[1], "panel 25 steps (open false): 5 earlier\n✓ T5 \n") || !strings.HasSuffix(got[1], "✓ T24 ") {
		t.Errorf("a long run's steps = %q", got)
	}
	if n := len(got[0]); n < maxThoughtBytes || n > maxThoughtBytes+100 || !strings.HasSuffix(got[0], "xxx") {
		t.Errorf("a long run shows %d bytes of reasoning", n)
	}
	if got := latest(strings.Repeat("é\n", maxThoughtLines*2)); strings.Count(got, "\n") != maxThoughtLines || !strings.HasPrefix(got, "…\né") {
		t.Errorf("reasoning of many lines is cut to %q…", got[:20])
	}
}

// fakeLark answers the API calls a reply makes and keeps them.
type fakeLark struct {
	mu     sync.Mutex
	calls  []string         // "METHOD path", without the query
	bodies []map[string]any // each call's body
	refuse func(call string, body map[string]any) bool
}

func (f *fakeLark) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	json.NewDecoder(r.Body).Decode(&body)
	call := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/open-apis")
	w.Header().Set("Content-Type", "application/json")
	if strings.Contains(call, "tenant_access_token") {
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"t","expire":7200}`)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls, f.bodies = append(f.calls, call), append(f.bodies, body)
	if f.refuse != nil && f.refuse(call, body) {
		fmt.Fprint(w, `{"code":230099,"msg":"refused"}`)
		return
	}
	fmt.Fprintf(w, `{"code":0,"msg":"ok","data":{"message_id":"om_%d","card_id":"card","cot_id":"cot"}}`, len(f.calls))
}

// taken returns the calls made since the last time it was asked, and the
// body of the last of them.
func (f *fakeLark) taken() ([]string, map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls, bodies := f.calls, f.bodies
	f.calls, f.bodies = nil, nil
	if len(bodies) == 0 {
		return calls, nil
	}
	return calls, bodies[len(bodies)-1]
}

func withFakeLark(t *testing.T) (*Chat, *fakeLark) {
	f := &fakeLark{}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c := &Chat{log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		api: sdk.NewClient("app", "secret", sdk.WithOpenBaseUrl(srv.URL), sdk.WithLogLevel(larkcore.LogLevelError))}
	return c, f
}

func TestReplyStreamsTheAnswer(t *testing.T) {
	c, f := withFakeLark(t)
	ctx := context.Background()
	to := chat.Message{ID: "om_q", ChatID: "oc_1"}
	view := func(state chat.State, items ...chat.Item) chat.View {
		return chat.View{State: state, Items: items, Settings: map[string]string{"streaming": "on", "steps": "open"}}
	}
	expect := func(what string, want ...string) map[string]any {
		t.Helper()
		got, body := f.taken()
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: calls %q, want %q", what, got, want)
		}
		return body
	}
	const whole, written = "PUT /cardkit/v1/cards/card", "PUT /cardkit/v1/cards/card/elements/answer/content"

	r, err := c.Reply(ctx, to, view(chat.Running))
	if err != nil {
		t.Fatal(err)
	}
	expect("the first view", "POST /cardkit/v1/cards", "POST /im/v1/messages/om_q/reply")
	update := func(v chat.View) {
		t.Helper()
		if err := r.Update(ctx, v); err != nil {
			t.Error(err)
		}
	}
	update(view(chat.Running, chat.Item{Text: "One"}))
	if body := expect("more of the answer", written); body["content"] != "One" || body["sequence"] != 1.0 {
		t.Errorf("written: %v", body)
	}
	update(view(chat.Running, chat.Item{Text: "One"}))
	expect("the same view")
	tool := chat.Item{Kind: chat.Tool, Tool: "Bash"}
	update(view(chat.Running, chat.Item{Text: "One"}, tool))
	expect("a step", whole)
	update(view(chat.Running, chat.Item{Text: "One"}, tool, chat.Item{Text: "Two"}))
	if body := expect("the answer after a step", written); body["content"] != "One\n\nTwo" || body["sequence"] != 3.0 {
		t.Errorf("written: %v", body)
	}
	// When Lark refuses to write the answer alone, the whole card is sent.
	f.refuse = func(call string, _ map[string]any) bool { return strings.HasSuffix(call, "/content") }
	update(view(chat.Running, chat.Item{Text: "One"}, tool, chat.Item{Text: "Two, three"}))
	expect("the answer when it cannot be written alone", written, whole)
	update(view(chat.Running, chat.Item{Text: "One"}, tool, chat.Item{Text: "Two, three, four"}))
	expect("the answer after that", written, whole)
	update(view(chat.Done, chat.Item{Text: "One"}, tool, chat.Item{Text: "Two, three, four."}))
	body := expect("the finished reply", "PATCH /cardkit/v1/cards/card/settings", whole)
	card, _ := body["card"].(map[string]any)
	data, _ := card["data"].(string)
	if streaming, got := parts(t, data); streaming || !reflect.DeepEqual(got, []string{"panel 1 step (open true): • Bash ", "markdown: One\n\nTwo, three, four."}) {
		t.Errorf("the finished card: streaming %v, %q", streaming, got)
	}

	// Without streaming, each change sends the whole card.
	r, _ = c.Reply(ctx, to, chat.View{})
	r.Update(ctx, chat.View{Items: []chat.Item{{Text: "One"}}})
	expect("not streaming", "POST /cardkit/v1/cards", "POST /im/v1/messages/om_q/reply", whole)
}

func TestLongAnswerTakesSeveralCards(t *testing.T) {
	c, f := withFakeLark(t)
	long := chat.Item{Text: strings.Repeat("line\n", maxLines*2+1)}
	if _, err := c.Send(context.Background(), "oc_1", chat.View{Items: []chat.Item{long}}); err != nil {
		t.Fatal(err)
	}
	if calls, _ := f.taken(); len(calls) != 2 {
		t.Errorf("an answer being written: %q", calls)
	}
	if _, err := c.Send(context.Background(), "oc_1", chat.View{State: chat.Done, Items: []chat.Item{long}}); err != nil {
		t.Fatal(err)
	}
	if calls, _ := f.taken(); len(calls) != 3 {
		t.Errorf("a finished answer: %q", calls)
	}
}

func TestAgentStyle(t *testing.T) {
	c, f := withFakeLark(t)
	ctx := context.Background()
	to := chat.Message{ID: "om_q", ChatID: "oc_1"}
	view := func(state chat.State, items ...chat.Item) chat.View {
		return chat.View{State: state, Items: items, Stop: "oc_1", Settings: map[string]string{"style": "agent", "streaming": "on"}}
	}
	// events returns the kinds of the events sent since it was last asked.
	events := func() (kinds []string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var last int64
		for i, call := range f.calls {
			if call != "PUT /im/v1/message_cot" {
				kinds = append(kinds, call)
				continue
			}
			sent, _ := f.bodies[i]["events"].([]any)
			if len(sent) > maxEvents {
				t.Errorf("%d events in one request", len(sent))
			}
			for _, e := range sent {
				e := e.(map[string]any)
				if at, _ := strconv.ParseInt(e["timestamp"].(string), 10, 64); at <= last {
					t.Errorf("event times do not rise: %v then %v", last, at)
				} else {
					last = at
				}
				kinds = append(kinds, e["event_type"].(string))
			}
		}
		f.calls, f.bodies = nil, nil
		return kinds
	}
	expect := func(what string, want ...string) {
		t.Helper()
		if got := events(); !reflect.DeepEqual(got, want) {
			t.Errorf("%s:\n%q\nwant\n%q", what, got, want)
		}
	}

	r, err := c.Reply(ctx, to, view(chat.Running))
	if err != nil {
		t.Fatal(err)
	}
	expect("a run begins", "POST /im/v1/message_cot", "RUN_STARTED")
	thought, tool := chat.Item{Kind: chat.Thought, Text: "Hm"}, chat.Item{Kind: chat.Tool, Tool: "Bash", Text: "{}"}
	r.Update(ctx, view(chat.Running, thought))
	expect("reasoning", "REASONING_START", "REASONING_MESSAGE_START", "REASONING_MESSAGE_CONTENT")
	thought.Text += "m."
	r.Update(ctx, view(chat.Running, thought, chat.Item{Text: "Look"}))
	expect("more reasoning, then text", "REASONING_MESSAGE_CONTENT", "REASONING_MESSAGE_END", "REASONING_END", "TEXT_MESSAGE_START", "TEXT_MESSAGE_CONTENT")
	r.Update(ctx, view(chat.Running, thought, chat.Item{Text: "Looking."}, tool, tool))
	expect("two tool calls", "TEXT_MESSAGE_CONTENT", "TEXT_MESSAGE_END",
		"TOOL_CALL_START", "TOOL_CALL_ARGS", "TOOL_CALL_END", "TOOL_CALL_START", "TOOL_CALL_ARGS", "TOOL_CALL_END")
	r.Update(ctx, view(chat.Running, thought, chat.Item{Text: "Looking."}, tool, tool))
	expect("nothing new")
	done := tool
	done.Done = true
	r.Update(ctx, view(chat.Running, thought, chat.Item{Text: "Looking."}, done, tool))
	expect("a tool call returns", "TOOL_CALL_RESULT")
	long := chat.Item{Text: strings.Repeat("é", maxEventBytes*10)}
	r.Update(ctx, view(chat.Done, thought, chat.Item{Text: "Looking."}, done, done, long))
	got := events()
	if n := len(got); n != 26 || got[0] != "TOOL_CALL_RESULT" || got[1] != "TEXT_MESSAGE_START" || got[22] != "TEXT_MESSAGE_END" ||
		!reflect.DeepEqual(got[23:], []string{"RUN_FINISHED", "POST /im/v1/message_cot/complete/cot", "POST /im/v1/messages/om_q/reply"}) {
		t.Errorf("the run ends: %d events, %q … %q", n, got[:2], got[max(0, n-5):])
	}

	// A run that fails says so, and the card after it holds the words alone.
	r, _ = c.Reply(ctx, to, view(chat.Running, tool))
	r.Update(ctx, chat.View{State: chat.Failed, Items: []chat.Item{tool, {Text: "Half"}}, Note: "The run failed: x"})
	f.mu.Lock()
	n := len(f.bodies)
	last, _ := f.bodies[n-1]["content"].(string)
	f.mu.Unlock()
	if _, shown := parts(t, last); !reflect.DeepEqual(shown, []string{"markdown: Half", "div: The run failed: x"}) {
		t.Errorf("the card after a failed run: %q", shown)
	}
	if got := events(); !reflect.DeepEqual(got[len(got)-4:], []string{"TEXT_MESSAGE_END", "RUN_ERROR", "POST /im/v1/message_cot/complete/cot", "POST /im/v1/messages/om_q/reply"}) {
		t.Errorf("a run fails: %q", got)
	}

	// A run that is over when it is first shown, and a chat where Lark will
	// not show an agent at work, get a card.
	c.Reply(ctx, to, view(chat.Done, chat.Item{Text: "hi"}))
	expect("a finished run", "POST /im/v1/messages/om_q/reply")
	f.refuse = func(call string, _ map[string]any) bool { return strings.Contains(call, "message_cot") }
	r, err = c.Reply(ctx, to, view(chat.Running, tool))
	if _, ok := r.(*reply); err != nil || !ok {
		t.Errorf("when Lark refuses: %T, %v", r, err)
	}
	expect("when Lark refuses", "POST /im/v1/message_cot", "POST /cardkit/v1/cards", "POST /im/v1/messages/om_q/reply")
}
