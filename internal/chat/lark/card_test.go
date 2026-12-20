package lark

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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
				Columns []struct {
					Elements []struct{ Text struct{ Content string } }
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
			var lines []string
			for _, in := range e.Elements {
				lines = append(lines, in.Content+in.Text.Content)
			}
			shown = append(shown, fmt.Sprintf("panel %s (open %v): %s", e.Header.Title.Content, e.Expanded, strings.Join(lines, "\n")))
		case "column_set":
			for _, column := range e.Columns {
				shown = append(shown, "button: "+column.Elements[0].Text.Content)
			}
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
		{Kind: chat.Tool, Tool: "Bash", About: "List the files", Text: `{"command":"ls"}`, Done: true},
		{Kind: chat.Tool, Tool: "Read", Text: `{"file_path":"` + strings.Repeat("a", 100) + `"}`, Done: true, Failed: true},
		{Kind: chat.Tool, Tool: "Grep", Text: `{}`},
		{Kind: chat.Text, Text: "Two files."},
	}
	// A call that returned says how long it ran, and the calls together how long they took.
	timed := []chat.Item{items[2], {Kind: chat.Tool, Tool: "Read", At: time.Unix(60, 0), Took: 5 * time.Second, Done: true}, {Kind: chat.Text, Text: "Looking."}}
	timed[0].At, timed[0].Took = time.Unix(0, 0), 340*time.Millisecond
	on := map[string]string{"steps": "open", "inputs": "on", "reasoning": "collapsed", "footer": "on", "streaming": "on"}
	for name, c := range map[string]struct {
		view      chat.View
		streaming bool
		want      []string
	}{
		"nothing yet":                {chat.View{Stop: "chat", Settings: on}, true, []string{"markdown: ", "button: Stop"}},
		"nothing yet, not streaming": {chat.View{Stop: "chat"}, false, []string{"button: Stop"}},
		"nothing yet, stop off":      {chat.View{Stop: "chat", Settings: map[string]string{"stop": "off"}}, false, nil},
		"under way": {chat.View{Stop: "chat", Settings: on, Items: items}, true, []string{
			"panel 🛠️ Tool use · 3 steps (open true): Looking.\n**List the files** · <font color='green'>Succeeded</font>\nBash {\"command\":\"ls\"}\n**Read** · <font color='red'>Failed</font>\nRead {\"file_path\":\"" + strings.Repeat("a", 66) + "…\n**Grep** · <font color='turquoise'>Running</font>\nGrep {}",
			"panel 💭 Thought (open false): They want a list.",
			"markdown: Two files.", "button: Stop",
		}},
		"under way, narration in the answer": {chat.View{Settings: map[string]string{"narration": "answer"}, Items: items[1:]}, false, []string{
			"panel 🛠️ Tool use · 3 steps (open true): **List the files** · <font color='green'>Succeeded</font>\n**Read** · <font color='red'>Failed</font>\n**Grep** · <font color='turquoise'>Running</font>",
			"markdown: Looking.\n\nTwo files.",
		}},
		"under way, steps off": {chat.View{Settings: map[string]string{"steps": "off"}, Items: items[1:]}, false, []string{"markdown: Two files."}},
		"finished": {chat.View{State: chat.Done, Stop: "chat", Settings: on, Items: timed, Took: 83400 * time.Millisecond,
			Usage: chat.Usage{InputTokens: 45200, OutputTokens: 310}}, false, []string{
			"panel 🛠️ Tool use for 1m 5s · Show 2 steps (open true): **List the files (340 ms)** · <font color='green'>Succeeded</font>\nBash {\"command\":\"ls\"}\n**Read (5.0 s)** · <font color='green'>Succeeded</font>\nRead ",
			"markdown: Looking.",
			"markdown: 1m23s · 2 steps · 45200 tokens in, 310 out",
		}},
		"finished, steps collapsed": {chat.View{State: chat.Done, Settings: map[string]string{"steps": "collapsed"}, Items: items[1:3]}, false, []string{
			"panel 🛠️ Tool use · Show 1 step (open false): **List the files** · <font color='green'>Succeeded</font>", "markdown: Looking."}},
		"finished, footer off":   {chat.View{State: chat.Done, Items: items[1:2], Took: time.Second}, false, []string{"markdown: Looking."}},
		"finished with no words": {chat.View{State: chat.Done}, false, []string{"markdown: Done."}},
		"stopped":                {chat.View{State: chat.Stopped, Items: items[1:2]}, false, []string{"markdown: Looking.\n\nStopped."}},
		"stopped before a word":  {chat.View{State: chat.Stopped}, false, []string{"markdown: Stopped."}},
		"failed":                 {chat.View{State: chat.Failed, Items: items[1:2], Note: "The run failed: x"}, false, []string{"markdown: Looking.", "div: The run failed: x"}},
		"a question": {chat.View{Items: []chat.Item{{Text: "May I use `Bash`?"}}, Note: `{"command":"ls"}`, Ask: "q1"}, false,
			[]string{"markdown: May I use `Bash`?", `div: {"command":"ls"}`, "button: Allow", "button: Deny"}},
		"not streaming": {chat.View{Settings: map[string]string{"streaming": "off"}}, false, nil},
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
	if len(got) != 2 || !strings.HasPrefix(got[0], "panel 🛠️ Tool use · 15 steps (open true): 5 earlier\n**T5** · ") || !strings.HasSuffix(got[0], "**T14** · <font color='green'>Succeeded</font>") {
		t.Errorf("a long run's steps = %q", got)
	}
	if n := len(got[1]); n < maxThoughtBytes || n > maxThoughtBytes+100 || !strings.HasSuffix(got[1], "xxx") {
		t.Errorf("a long run shows %d bytes of reasoning", n)
	}
	if got := latest(strings.Repeat("é\n", maxThoughtLines*2)); strings.Count(got, "\n") != maxThoughtLines || !strings.HasPrefix(got, "…\né") {
		t.Errorf("reasoning of many lines is cut to %q…", got[:20])
	}
}

// In the steps a tool call is bold with how it went, and what the agent
// wrote is not.
func TestToolCallsAreSetApartFromWhatWasWritten(t *testing.T) {
	v := chat.View{State: chat.Done, Settings: map[string]string{"steps": "collapsed", "narration": "steps", "reasoning": "collapsed"}, Items: []chat.Item{
		{Kind: chat.Thought, Text: "Hm."}, {Kind: chat.Text, Text: "Looking."}, {Kind: chat.Tool, Tool: "Bash", Done: true},
		{Kind: chat.Tool, Tool: "Glob", About: "Find *_test.go", Done: true}, {Kind: chat.Text, Text: "Done"}}}
	c := card(v, "Done")
	for _, want := range []string{
		`"content":"**Find \\*\\_test.go** · `,
		`{"content":"🛠️ Tool use · Show 2 steps","i18n_content":{"en_us":"🛠️ Tool use · Show 2 steps","zh_cn":"🛠️ 工具执行 · 查看 2 个步骤"},"tag":"plain_text","text_color":"grey","text_size":"notation"}`,
		`"content":"💭 Thought","i18n_content":{"en_us":"💭 Thought","zh_cn":"💭 思考"},"tag":"markdown"`,
		`{"content":"Looking.","tag":"plain_text","text_size":"notation"}`,
		`{"content":"**Bash** · <font color='green'>Succeeded</font>","tag":"lark_md","text_size":"notation"}`,
	} {
		if !strings.Contains(c, want) {
			t.Errorf("no %s in the card: %s", want, c)
		}
	}
}

// Under a tool call's title, past its icon, are what it was passed and what
// it returned: an error by default, and any result when a chat asks.
func TestToolCallShowsWhatItReturned(t *testing.T) {
	items := []chat.Item{
		{Kind: chat.Tool, Tool: "Bash", Text: `{"command":"ls"}`, Done: true, Output: "a.txt"},
		{Kind: chat.Tool, Tool: "Read", Done: true, Failed: true, Output: "no ``` file\n"}, {Kind: chat.Text, Text: "Done"}}
	const icon = `"icon":{"color":"grey","tag":"standard_icon","token":"setting-inter_outlined"}`
	const failed = `{"margin":"0px 0px 0px 22px","tag":"div","text":{"content":"**Error**\n` + "````text" + `\nno ` + "```" + ` file\n` + "````" + `","tag":"lark_md","text_size":"notation"}}`
	const result = `{"margin":"0px 0px 0px 22px","tag":"div","text":{"content":"**Result**\n` + "```text" + `\na.txt\n` + "```" + `","tag":"lark_md","text_size":"notation"}}`
	const input = `{"margin":"0px 0px 0px 22px","tag":"div","text":{"content":"Bash {\"command\":\"ls\"}","tag":"plain_text","text_color":"grey","text_size":"notation"}}`
	for name, c := range map[string]struct {
		settings  map[string]string
		has, lack []string
	}{
		"errors": {map[string]string{"outputs": "errors"}, []string{icon, failed}, []string{result, input}},
		"on":     {map[string]string{"outputs": "on", "inputs": "on"}, []string{failed, result, input}, nil},
		"off":    {map[string]string{"outputs": "off"}, nil, []string{failed, result}},
	} {
		got := card(chat.View{State: chat.Done, Settings: c.settings, Items: items}, "Done")
		for _, want := range c.has {
			if !strings.Contains(got, want) {
				t.Errorf("%s: no %s in the card: %s", name, want, got)
			}
		}
		for _, not := range c.lack {
			if strings.Contains(got, not) {
				t.Errorf("%s: %s in the card: %s", name, not, got)
			}
		}
	}
}

// The card's line in the list of chats is the answer on one line, not a
// panel's title.
func TestCardSummaryIsTheAnswer(t *testing.T) {
	v := chat.View{State: chat.Done, Settings: map[string]string{"steps": "collapsed"}, Items: []chat.Item{
		{Kind: chat.Tool, Tool: "Bash", Done: true}, {Kind: chat.Text, Text: "Done"}}}
	said, want := "**Done.**\n\n- `one`\n- "+strings.Repeat("x", 120), "Done. - one - "+strings.Repeat("x", 106)+"…"
	var c struct {
		Config struct {
			Summary struct{ Content string }
		}
	}
	if err := json.Unmarshal([]byte(card(v, said)), &c); err != nil || c.Config.Summary.Content != want {
		t.Errorf("the summary: %q, %v", c.Config.Summary.Content, err)
	}
}

// fakeLark answers the API calls a reply makes and keeps them.
type fakeLark struct {
	mu     sync.Mutex
	calls  []string              // "METHOD path", without the query
	bodies []map[string]any      // each call's body
	refuse func(call string) int // the code Lark answers a call with, when not 0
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
	if f.refuse != nil {
		if code := f.refuse(call); code != 0 {
			fmt.Fprintf(w, `{"code":%d,"msg":"refused"}`, code)
			return
		}
	}
	fmt.Fprintf(w, `{"code":0,"msg":"ok","data":{"message_id":"om_%d","card_id":"card","image_key":"img_1","file_key":"file_1"}}`, len(f.calls))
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
	// What was written before the step is listed with it from now on.
	update(view(chat.Running, chat.Item{Text: "One"}, tool, chat.Item{Text: "T"}))
	expect("the answer after a step", whole)
	update(view(chat.Running, chat.Item{Text: "One"}, tool, chat.Item{Text: "Two"}))
	if body := expect("more of the answer after a step", written); body["content"] != "Two" || body["sequence"] != 4.0 {
		t.Errorf("written: %v", body)
	}
	// Once Lark has ended the card's streaming, the whole card is sent.
	refuse := func(code int) {
		f.refuse = func(call string) int {
			if strings.HasSuffix(call, "/content") {
				return code
			}
			return 0
		}
	}
	refuse(streamTimedOut)
	update(view(chat.Running, chat.Item{Text: "One"}, tool, chat.Item{Text: "Two, three"}))
	expect("the answer when streaming timed out", written, whole)
	refuse(streamClosed)
	update(view(chat.Running, chat.Item{Text: "One"}, tool, chat.Item{Text: "Two, three, four"}))
	expect("the answer when streaming is closed", written, whole)
	// Any other refusal is an error, and the next view is tried afresh.
	refuse(200810)
	if err := r.Update(ctx, view(chat.Running, chat.Item{Text: "One"}, tool, chat.Item{Text: "Two, three, four, five"})); err == nil || !strings.Contains(err.Error(), "200810") {
		t.Errorf("a refusal for another reason: %v", err)
	}
	expect("the answer when Lark refuses it", written)
	refuse(streamClosed)
	update(view(chat.Done, chat.Item{Text: "One"}, tool, chat.Item{Text: "Two, three, four."}))
	body := expect("the finished reply", "PATCH /cardkit/v1/cards/card/settings", whole)
	card, _ := body["card"].(map[string]any)
	data, _ := card["data"].(string)
	if streaming, got := parts(t, data); streaming || !reflect.DeepEqual(got, []string{"panel 🛠️ Tool use · Show 1 step (open true): One\n**Bash** · <font color='turquoise'>Running</font>", "markdown: Two, three, four."}) {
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

// The first card of a long answer has what came before it, and the last how
// the run ended.
func TestLongAnswerEndsOnItsLastCard(t *testing.T) {
	c, f := withFakeLark(t)
	v := chat.View{State: chat.Stopped, Settings: map[string]string{"footer": "on", "steps": "open"}, Items: []chat.Item{
		{Kind: chat.Tool, Tool: "Bash"}, {Text: strings.Repeat("line\n", maxLines*2+1)}}}
	if _, err := c.Send(context.Background(), "oc_1", v); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var cards [][]string
	for _, body := range f.bodies {
		_, shown := parts(t, body["content"].(string))
		cards = append(cards, shown)
	}
	if len(cards) != 3 {
		t.Fatalf("%d cards", len(cards))
	}
	if first := cards[0]; len(first) != 2 || !strings.HasPrefix(first[0], "panel 🛠️ Tool use · Show 1 step") || strings.Contains(first[1], "Stopped.") {
		t.Errorf("the first card: %.80q", first)
	}
	if len(cards[1]) != 1 {
		t.Errorf("the middle card: %.80q", cards[1])
	}
	if last := cards[2]; len(last) != 2 || !strings.HasSuffix(last[0], "line\n\n\nStopped.") || !strings.Contains(last[1], "1 step") {
		t.Errorf("the last card: %.80q", last)
	}
}

// Lark refuses a card for some of what Markdown can say. A finished answer
// is then shown as it was written, and one still being written waits.
func TestRefusedAnswerIsShownAsWritten(t *testing.T) {
	c, f := withFakeLark(t)
	ctx, text := context.Background(), "![logo](https://example.com/logo.png)"
	refused := 0
	f.refuse = func(call string) int {
		if refused++; refused == 1 {
			return 200570
		}
		return 0
	}
	plain := func(body map[string]any, key string) string {
		t.Helper()
		content, _ := body[key].(string)
		if card, ok := body[key].(map[string]any); ok {
			content, _ = card["data"].(string)
		}
		var card struct {
			Body struct {
				Elements []struct {
					Tag  string
					Text struct{ Tag, Content string }
				}
			}
		}
		if err := json.Unmarshal([]byte(content), &card); err != nil || len(card.Body.Elements) != 1 {
			t.Fatalf("the card: %v: %s", err, content)
		}
		e := card.Body.Elements[0]
		return e.Tag + " " + e.Text.Tag + " " + e.Text.Content
	}

	// A card sent as it is.
	if _, err := c.Send(ctx, "oc_1", chat.View{State: chat.Done, Items: []chat.Item{{Text: text}}}); err != nil {
		t.Fatal(err)
	}
	if calls, body := f.taken(); len(calls) != 2 || plain(body, "content") != "div plain_text "+text {
		t.Errorf("a refused card: %q, %v", calls, body)
	}

	// A card that was being written.
	r, err := c.Send(ctx, "oc_1", chat.View{})
	if err != nil {
		t.Fatal(err)
	}
	f.taken()
	refused = 0
	if err := r.Update(ctx, chat.View{Items: []chat.Item{{Text: text}}}); err == nil {
		t.Error("an answer being written was refused, and no error")
	}
	if calls, _ := f.taken(); len(calls) != 1 {
		t.Errorf("an answer being written: %q", calls)
	}
	refused = 0
	if err := r.Update(ctx, chat.View{State: chat.Done, Items: []chat.Item{{Text: text}}}); err != nil {
		t.Fatal(err)
	}
	if calls, body := f.taken(); len(calls) != 2 || plain(body, "card") != "div plain_text "+text {
		t.Errorf("a refused change: %q, %v", calls, body)
	}
}

func TestAnswerIsCutToWhatACardHolds(t *testing.T) {
	// Quotes and line ends take two bytes each in a card.
	v := chat.View{State: chat.Done, Items: []chat.Item{
		{Kind: chat.Thought, Text: strings.Repeat(`"`, maxThoughtBytes)},
		{Text: strings.Repeat(`"<a>" & "b"`+"\n", 3_000)}}}
	text, fits := v.Text(), func(part string) bool { return len(card(v, answer(v, part))) <= maxCard }
	parts := split(text, fits)
	if len(parts) < 3 || strings.Join(parts, "") != text {
		t.Fatalf("%d parts of %d bytes", len(parts), len(strings.Join(parts, "")))
	}
	for i, part := range parts {
		if c := card(v, answer(v, part)); len(c) > maxCard || !strings.HasSuffix(part, "\n") {
			t.Errorf("part %d: a card of %d bytes, ending %q", i, len(c), part[len(part)-1:])
		}
	}
	if c := card(v, parts[0]); strings.Contains(c, `\u003c`) || !json.Valid([]byte(c)) {
		t.Errorf("the card: %.200s", c)
	}
}

func TestAttach(t *testing.T) {
	c, f := withFakeLark(t)
	dir := t.TempDir()
	png, pdf := filepath.Join(dir, "chart.png"), filepath.Join(dir, "report.pdf")
	os.WriteFile(png, []byte("\x89PNG\r\n\x1a\n and the rest"), 0o600)
	os.WriteFile(pdf, []byte("%PDF-1.7"), 0o600)

	// An image is posted as one, under the message given.
	if err := c.Attach(context.Background(), chat.Message{ID: "om_q", ChatID: "oc_1"}, png); err != nil {
		t.Fatal(err)
	}
	calls, body := f.taken()
	if want := []string{"POST /im/v1/images", "POST /im/v1/messages/om_q/reply"}; !slices.Equal(calls, want) ||
		body["msg_type"] != "image" || body["content"] != `{"image_key":"img_1"}` {
		t.Errorf("an image: %q, %v", calls, body)
	}
	// Anything else is posted as a file; with no message to go under, in the chat.
	if err := c.Attach(context.Background(), chat.Message{ChatID: "oc_1"}, pdf); err != nil {
		t.Fatal(err)
	}
	calls, body = f.taken()
	if want := []string{"POST /im/v1/files", "POST /im/v1/messages"}; !slices.Equal(calls, want) ||
		body["msg_type"] != "file" || body["content"] != `{"file_key":"file_1"}` || body["receive_id"] != "oc_1" {
		t.Errorf("a file: %q, %v", calls, body)
	}
	if err := c.Attach(context.Background(), chat.Message{ChatID: "oc_1"}, filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing file was sent")
	}
}
