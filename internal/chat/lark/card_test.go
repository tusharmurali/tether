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
	return parts(t, card(images{}, v))
}

// card returns the card of a view, or the last of its cards.
func card(im images, v chat.View) string {
	cards, end := laid(im, v)
	return encode(v, cards[len(cards)-1], end, false, false)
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
				Icon     icon
				Expanded bool
				Header   struct{ Title struct{ Content string } }
				Elements []struct {
					Content string
					Text    struct{ Content string }
					Icon    icon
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
				lines = append(lines, in.Icon.String()+in.Content+in.Text.Content)
			}
			shown = append(shown, fmt.Sprintf("panel %s (open %v): %s", e.Header.Title.Content, e.Expanded, strings.Join(lines, "\n")))
		case "column_set":
			for _, column := range e.Columns {
				shown = append(shown, "button: "+column.Elements[0].Text.Content)
			}
		default:
			shown = append(shown, e.Tag+": "+e.Icon.String()+e.Content+e.Text.Content)
		}
	}
	return c.Config.Streaming, shown
}

// icon is the icon before a line of a card.
type icon struct{ Token, Color string }

func (i icon) String() string {
	if i.Token == "" {
		return ""
	}
	return "(" + i.Token + " " + i.Color + ") "
}

func TestCard(t *testing.T) {
	items := []chat.Item{
		{Kind: chat.Text, Text: "Looking."},
		{Kind: chat.Tool, Tool: "Bash", Text: `{"command":"ls"}`, Note: "List the files", Done: true},
		{Kind: chat.Tool, Tool: "Read", Text: `{"file_path":"` + strings.Repeat("a", 100) + `"}`, Done: true, Failed: true},
		{Kind: chat.Tool, Tool: "Grep", Text: `{}`},
		{Kind: chat.Text, Text: "Two files."},
	}
	thought := []chat.Item{
		{Kind: chat.Thought, Text: "List them."},
		{Kind: chat.Tool, Tool: "Bash", Text: `{"command":"ls"}`, Note: "List the files", Done: true},
		{Kind: chat.Thought, Text: "Two."},
		{Kind: chat.Text, Text: "Two files."},
	}
	on := map[string]string{"steps": "open", "inputs": "on", "footer": "on", "streaming": "on"}
	for name, c := range map[string]struct {
		view      chat.View
		streaming bool
		want      []string
	}{
		"nothing yet":                {chat.View{Stop: "chat", Settings: on}, true, []string{"markdown: ", "button: Stop"}},
		"nothing yet, not streaming": {chat.View{Stop: "chat"}, false, []string{"button: Stop"}},
		"nothing yet, stop off":      {chat.View{Stop: "chat", Settings: map[string]string{"stop": "off"}}, false, nil},
		"under way": {chat.View{Stop: "chat", Settings: on, Items: items}, true, []string{
			"markdown: Looking.", "panel 3 tool calls (open true): (succeed_filled green) Bash {\"command\":\"ls\"}\n(error_filled red) Read {\"file_path\":\"" + strings.Repeat("a", 61) + "…\n(loading_outlined grey) Grep {}",
			"markdown: Two files.", "button: Stop",
		}},
		"under way, inputs off": {chat.View{Settings: map[string]string{"inputs": "off"}, Items: items}, false, []string{
			"markdown: Looking.", "panel 3 tool calls (open false): (succeed_filled green) Bash: List the files\n(error_filled red) Read\n(loading_outlined grey) Grep", "markdown: Two files.",
		}},
		"in its steps": {chat.View{Items: items[:4]}, false, []string{
			"markdown: Looking.", "panel 3 tool calls (open true): (succeed_filled green) Bash: List the files\n(error_filled red) Read\n(loading_outlined grey) Grep",
		}},
		"thinking": {chat.View{Stop: "chat", Thinking: true, Items: items[:1]}, false, []string{"markdown: Looking.", "div: (loading_outlined grey) Thinking…", "button: Stop"}},
		"thinking after a step": {chat.View{Stop: "chat", Thinking: true, Items: items[:2]}, false, []string{
			"markdown: Looking.", "panel 1 tool call (open true): (succeed_filled green) Bash: List the files", "div: (loading_outlined grey) Thinking…", "button: Stop"}},
		"thinking after a step, steps off": {chat.View{Thinking: true, Settings: map[string]string{"steps": "off"}, Items: items[:2]}, false, []string{
			"markdown: Looking.", "div: (loading_outlined grey) Thinking…"}},
		"stopped in a step": {chat.View{State: chat.Stopped, Thinking: true, Items: items[3:4]}, false, []string{
			"panel 1 tool call (open false): (error_filled red) Grep", "div: Stopped."}},
		"under way, steps off": {chat.View{Settings: map[string]string{"steps": "off"}, Items: items}, false, []string{"markdown: Looking.", "markdown: Two files."}},
		"finished, steps off":  {chat.View{State: chat.Done, Settings: map[string]string{"steps": "off"}, Items: items}, false, []string{"markdown: Two files."}},
		"finished": {chat.View{State: chat.Done, Stop: "chat", Settings: on, Items: items[:2], Took: 83400 * time.Millisecond,
			Usage: chat.Usage{InputTokens: 45200, OutputTokens: 310}}, false, []string{
			"panel 1 tool call (open true): Looking.\n(succeed_filled green) Bash {\"command\":\"ls\"}",
			"div: 1m23s · 1 tool · 45200 tokens in, 310 out",
		}},
		"finished, steps collapsed": {chat.View{State: chat.Done, Settings: map[string]string{"steps": "collapsed"}, Items: items[:2]}, false, []string{
			"panel 1 tool call (open false): Looking.\n(succeed_filled green) Bash: List the files"}},
		"thinking it reports": {chat.View{Thinking: true, Items: thought[:1]}, false, []string{
			"panel Thinking (open true): List them.", "div: (loading_outlined grey) Thinking…"}},
		"under way, with what it thought": {chat.View{Items: thought}, false, []string{
			"panel 1 tool call (open false): List them.\n(succeed_filled green) Bash: List the files\nTwo.", "markdown: Two files."}},
		"finished, with what it thought": {chat.View{State: chat.Done, Items: thought}, false, []string{
			"panel 1 tool call (open false): List them.\n(succeed_filled green) Bash: List the files\nTwo.", "markdown: Two files."}},
		"finished, with what it thought and no step": {chat.View{State: chat.Done, Items: thought[2:]}, false, []string{
			"panel Thinking (open false): Two.", "markdown: Two files."}},
		"finished, with what it thought, steps off": {chat.View{State: chat.Done, Settings: map[string]string{"steps": "off"}, Items: thought}, false, []string{"markdown: Two files."}},
		"finished, footer off":                      {chat.View{State: chat.Done, Items: items[:1], Took: time.Second}, false, []string{"markdown: Looking."}},
		"finished with no words":                    {chat.View{State: chat.Done}, false, []string{"div: Done."}},
		"stopped":                                   {chat.View{State: chat.Stopped, Items: items[:1]}, false, []string{"markdown: Looking.", "div: Stopped."}},
		"stopped before a word":                     {chat.View{State: chat.Stopped}, false, []string{"div: Stopped."}},
		"failed":                                    {chat.View{State: chat.Failed, Items: items[:1], Note: "The run failed: x"}, false, []string{"markdown: Looking.", "div: The run failed: x"}},
		"a question": {chat.View{Items: []chat.Item{{Text: "May I use `Bash`?"}}, Note: `{"command":"ls"}`, Ask: "q1"}, false,
			[]string{"markdown: May I use `Bash`?", `div: {"command":"ls"}`, "button: Allow", "button: Deny"}},
		"not streaming": {chat.View{Settings: map[string]string{"streaming": "off"}}, false, nil},
	} {
		if streaming, got := elements(t, c.view); streaming != c.streaming || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: streaming %v, elements:\n%q\nwant\n%q", name, streaming, got, c.want)
		}
	}

	// A long run lists all its steps, and one too long for a card carries on
	// in the next.
	var long []chat.Item
	for i := range 15 {
		long = append(long, chat.Item{Kind: chat.Tool, Tool: fmt.Sprint("T", i), Done: true})
	}
	_, got := elements(t, chat.View{Items: long})
	if len(got) != 1 || !strings.HasPrefix(got[0], "panel 15 tool calls (open true): (succeed_filled green) T0\n") || !strings.HasSuffix(got[0], "\n(succeed_filled green) T14") {
		t.Errorf("a long run's steps = %q", got)
	}
	for i := range 2 * maxElements {
		long = append(long, chat.Item{Kind: chat.Tool, Tool: fmt.Sprint("U", i), Done: true})
	}
	cards, end := laid(images{}, chat.View{State: chat.Done, Items: long})
	rows := 0
	for _, body := range cards {
		for _, plain := range []bool{false, true} {
			c := encode(chat.View{State: chat.Done}, body, end, plain, false)
			if held := counted(t, c); held > maxElements || len(c) > maxCard {
				t.Errorf("a card of %d elements and %d bytes", held, len(c))
			}
		}
		for _, b := range body {
			rows += len(b.element["elements"].([]map[string]any))
		}
	}
	if len(cards) < 2 || rows != len(long) {
		t.Errorf("%d steps on %d cards, of %d", rows, len(cards), len(long))
	}
}

// counted returns how many elements a card is to Lark, which counts as one
// everything that has a tag: creating a card of 66 lines that each have a
// text and an icon succeeds, and of 67 fails.
func counted(t *testing.T, card string) int {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(card), &v); err != nil {
		t.Fatal(err)
	}
	var count func(any) int
	count = func(v any) int {
		n := 0
		switch v := v.(type) {
		case map[string]any:
			if _, ok := v["tag"]; ok {
				n++
			}
			for _, within := range v {
				n += count(within)
			}
		case []any:
			for _, within := range v {
				n += count(within)
			}
		}
		return n
	}
	return count(v)
}

// The answer is what the agent wrote after its last tool call. What it
// wrote before that is among its steps, where it wrote it.
func TestAnswerIsWhatFollowsTheLastToolCall(t *testing.T) {
	bash := chat.Item{Kind: chat.Tool, Tool: "Bash", Done: true}
	v := chat.View{State: chat.Done, Items: []chat.Item{{Text: "First:"}, bash, bash, {Text: "Then:"}, bash, {Text: "Done it."}}}
	c := card(images{}, v)
	if _, got := parts(t, c); !reflect.DeepEqual(got, []string{
		"panel 3 tool calls (open false): First:\n(succeed_filled green) Bash\n(succeed_filled green) Bash\nThen:\n(succeed_filled green) Bash",
		"markdown: Done it.",
	}) {
		t.Errorf("the card: %q", got)
	}
	// What it wrote among its steps is Markdown in their small type.
	if want := `{"content":"Then:","tag":"markdown","text_size":"notation"}`; !strings.Contains(c, want) {
		t.Errorf("no %s in the card: %s", want, c)
	}
	// A run that ends on a tool call has no answer.
	v.Items = v.Items[:5]
	if _, got := parts(t, card(images{}, v)); len(got) != 1 || !strings.HasPrefix(got[0], "panel 3 tool calls") {
		t.Errorf("a run that ends on a tool call: %q", got)
	}
}

// While a run goes on nothing says which of what the agent writes is its
// answer, so nothing a running reply shows moves: what it wrote stays where
// it wrote it, between the steps it took before and after.
func TestRunningReplyIsInTheOrderItWasWritten(t *testing.T) {
	bash := chat.Item{Kind: chat.Tool, Tool: "Bash", Done: true}
	items := []chat.Item{{Text: "First:"}, bash, bash, {Text: "Then:"}, bash, {Text: "Done it."}}
	const one, two = "(succeed_filled green) Bash", "(succeed_filled green) Bash\n(succeed_filled green) Bash"
	var c string
	for n, want := range [][]string{
		{"markdown: First:"},
		{"markdown: First:", "panel 1 tool call (open true): " + one},
		{"markdown: First:", "panel 2 tool calls (open true): " + two},
		// The latest steps close when the agent writes again.
		{"markdown: First:", "panel 2 tool calls (open false): " + two, "markdown: Then:"},
		{"markdown: First:", "panel 2 tool calls (open false): " + two, "markdown: Then:", "panel 1 tool call (open true): " + one},
		{"markdown: First:", "panel 2 tool calls (open false): " + two, "markdown: Then:", "panel 1 tool call (open false): " + one, "markdown: Done it."},
	} {
		c = card(images{}, chat.View{State: chat.Running, Items: items[:n+1]})
		if _, got := parts(t, c); !reflect.DeepEqual(got, want) {
			t.Errorf("after %d of what the agent wrote and did, the card: %q", n+1, got)
		}
	}
	// Each group of steps has an ID of its own.
	if !strings.Contains(c, `"element_id":"steps1"`) || !strings.Contains(c, `"element_id":"steps3"`) {
		t.Errorf("the panels' IDs: %s", c)
	}
}

// A reply of many steps takes as many cards as hold it, each within what
// Lark lets a card hold.
func TestLongReplyTakesSeveralCards(t *testing.T) {
	v := chat.View{State: chat.Done}
	for i := range 300 {
		v.Items = append(v.Items, chat.Item{Text: fmt.Sprint("Step ", i, ".")}, chat.Item{Kind: chat.Tool, Tool: "Bash", Done: true})
	}
	cards, end := laid(images{}, v)
	if len(cards) < 2 {
		t.Fatalf("%d cards", len(cards))
	}
	var wrote []string
	for i, body := range cards {
		for _, b := range body {
			for _, row := range b.element["elements"].([]map[string]any) {
				if row["tag"] == "markdown" {
					wrote = append(wrote, row["content"].(string))
				}
			}
		}
		for _, plain := range []bool{false, true} {
			if c := encode(v, body, end, plain, false); len(c) > maxCard || counted(t, c) > maxElements {
				t.Errorf("card %d: %d bytes, %d elements", i, len(c), counted(t, c))
			}
		}
	}
	if len(wrote) != 300 || wrote[0] != "Step 0." || wrote[299] != "Step 299." || !slices.IsSortedFunc(wrote, func(a, b string) int { return len(a) - len(b) }) {
		t.Errorf("the cards hold %d of the 300 things written: %.100q", len(wrote), wrote)
	}
}

// A step is text as it is, not Markdown, in the small grey type of what is
// said beside the answer, after an icon that says how it went.
func TestStepIsPlainText(t *testing.T) {
	v := chat.View{State: chat.Done, Items: []chat.Item{{Kind: chat.Tool, Tool: "mcp__tether__send_file", Done: true}, {Kind: chat.Text, Text: "Done"}}}
	if c, want := card(images{}, v), `{"icon":{"color":"green","tag":"standard_icon","token":"succeed_filled"},"tag":"div","text":{"content":"mcp__tether__send_file","tag":"plain_text","text_color":"grey","text_size":"notation"}}`; !strings.Contains(c, want) {
		t.Errorf("no %s in the card: %s", want, c)
	}
}

// The steps are beside the answer: their panel has a small grey title and
// arrow.
func TestStepIconIsTheBotsImage(t *testing.T) {
	v := chat.View{State: chat.Running, Thinking: true, Items: []chat.Item{
		{Kind: chat.Tool, Tool: "Bash", Done: true}, {Kind: chat.Tool, Tool: "Read", Failed: true}, {Kind: chat.Tool, Tool: "Grep"}}}
	c := card(images{done: "img_done", running: "img_running", failed: "img_failed"}, v)
	for _, key := range []string{"img_done", "img_failed"} {
		if strings.Count(c, `{"img_key":"`+key+`","tag":"custom_icon"}`) != 1 {
			t.Errorf("no step has the image %s: %s", key, c)
		}
	}
	// The call that is running and the line that says the agent is thinking.
	if strings.Count(c, `{"img_key":"img_running","tag":"custom_icon"}`) != 2 {
		t.Errorf("the running image is not on two lines: %s", c)
	}
	if c := card(images{}, v); strings.Contains(c, "custom_icon") {
		t.Errorf("a bot with no images shows one: %s", c)
	}
}

// A reader who closes the steps keeps them closed as the run goes on: the
// panel has an ID, by which Lark knows it in each card it is sent.
func TestStepsPanelHasAnID(t *testing.T) {
	v := chat.View{State: chat.Running, Items: []chat.Item{{Kind: chat.Tool, Tool: "Bash"}}}
	if c := card(images{}, v); !strings.Contains(c, `"element_id":"steps0"`) {
		t.Errorf("the panel has no ID: %s", c)
	}
}

func TestStepsPanelIsSecondary(t *testing.T) {
	v := chat.View{State: chat.Done, Items: []chat.Item{{Kind: chat.Tool, Tool: "Bash"}, {Kind: chat.Text, Text: "Done"}}}
	c := card(images{}, v)
	for _, want := range []string{
		`"title":{"content":"1 tool call","tag":"plain_text","text_color":"grey","text_size":"notation"}`,
		`"icon":{"color":"grey","tag":"standard_icon","token":"down-small-ccm_outlined"}`,
	} {
		if !strings.Contains(c, want) {
			t.Errorf("no %s in the card: %s", want, c)
		}
	}
	// The rest of how a panel looks is left to Lark.
	for _, not := range []string{"border", "padding", "vertical_spacing", "icon_position", "icon_expanded_angle", "size"} {
		if strings.Contains(c, `"`+not+`":`) {
			t.Errorf("the panel sets %s: %s", not, c)
		}
	}
}

// The card's line in the list of chats is the end of the answer on one line
// of plain text: not a panel's title, and not what the agent wrote before
// its last tool call.
func TestCardSummaryIsTheAnswer(t *testing.T) {
	// A mention is a tag, which the line cannot show; a name with an
	// underscore is not Markdown.
	said := "<at user_id=\"ou_1\"></at> **Done** with `user_id`:\n\n- [one](https://x.test)\n- snake_case " + strings.Repeat("x", 120)
	want := "Done with user_id: one snake_case " + strings.Repeat("x", 86) + "…"
	v := chat.View{State: chat.Done, Settings: map[string]string{"steps": "collapsed"}, Items: []chat.Item{
		{Kind: chat.Text, Text: "Looking."}, {Kind: chat.Tool, Tool: "Bash"}, {Kind: chat.Text, Text: said}}}
	var c struct {
		Config struct {
			Summary struct{ Content string }
			Width   string `json:"width_mode"`
		}
	}
	if err := json.Unmarshal([]byte(card(images{}, v)), &c); err != nil || c.Config.Summary.Content != want || c.Config.Width != "fill" {
		t.Errorf("the summary: %q, %v", c.Config.Summary.Content, err)
	}
	// A table is read as its cells.
	if got := strings.Join(strings.Fields(words("| Check | Result |\n|---|---|\n| Disk | 94G |")), " "); got != "Check Result Disk 94G" {
		t.Errorf("a table's words: %q", got)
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
	var logged strings.Builder
	c.log = slog.New(slog.NewTextHandler(&logged, nil))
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
	tool := chat.Item{Kind: chat.Tool, Tool: "Bash", Done: true}
	update(view(chat.Running, chat.Item{Text: "One"}, tool))
	expect("a step", whole)
	update(view(chat.Running, chat.Item{Text: "One"}, tool, chat.Item{Text: "T"}))
	// What the agent wrote before the step stays where it is, and what it
	// writes after is typed out below the step.
	expect("the answer after a step", written)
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
	// The finished card is sent before streaming mode is ended.
	f.mu.Lock()
	body := f.bodies[len(f.bodies)-2]
	f.mu.Unlock()
	if ended := expect("the finished reply", whole, "PATCH /cardkit/v1/cards/card/settings"); ended["settings"] != `{"config":{"streaming_mode":false}}` {
		t.Errorf("streaming mode ended with %v", ended)
	}
	card, _ := body["card"].(map[string]any)
	data, _ := card["data"].(string)
	if streaming, got := parts(t, data); streaming || !reflect.DeepEqual(got, []string{"panel 1 tool call (open true): One\n(succeed_filled green) Bash", "markdown: Two, three, four."}) {
		t.Errorf("the finished card: streaming %v, %q", streaming, got)
	}
	// The log says how long Lark took to post the card and to finish it.
	if said := logged.String(); strings.Count(said, `msg="card posted" create=`) != 1 || strings.Count(said, `msg="card finished" took=`) != 1 {
		t.Errorf("the log: %s", said)
	}

	// Without streaming, each change sends the whole card.
	r, _ = c.Reply(ctx, to, chat.View{})
	r.Update(ctx, chat.View{Items: []chat.Item{{Text: "One"}}})
	expect("not streaming", "POST /cardkit/v1/cards", "POST /im/v1/messages/om_q/reply", whole)
}

func TestLongAnswerTakesSeveralCards(t *testing.T) {
	c, f := withFakeLark(t)
	long := chat.Item{Text: strings.Repeat("line\n", maxLines*2+1)}
	if _, err := c.Reply(context.Background(), chat.Message{ID: "om_q"}, chat.View{Items: []chat.Item{long}}); err != nil {
		t.Fatal(err)
	}
	if calls, _ := f.taken(); len(calls) != 2 {
		t.Errorf("an answer being written: %q", calls)
	}
	if _, err := c.Reply(context.Background(), chat.Message{ID: "om_q"}, chat.View{State: chat.Done, Items: []chat.Item{long}}); err != nil {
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
	if _, err := c.Reply(context.Background(), chat.Message{ID: "om_q"}, v); err != nil {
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
	if first := cards[0]; len(first) != 2 || !strings.HasPrefix(first[0], "panel 1 tool call") || strings.Contains(first[1], "Stopped.") {
		t.Errorf("the first card: %.80q", first)
	}
	if len(cards[1]) != 1 {
		t.Errorf("the middle card: %.80q", cards[1])
	}
	if last := cards[2]; len(last) != 3 || !strings.HasSuffix(last[0], "line\n") || last[1] != "div: Stopped." || !strings.Contains(last[2], "1 tool") {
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
	if _, err := c.Reply(ctx, chat.Message{ID: "om_q"}, chat.View{State: chat.Done, Items: []chat.Item{{Text: text}}}); err != nil {
		t.Fatal(err)
	}
	if calls, body := f.taken(); len(calls) != 2 || plain(body, "content") != "div plain_text "+text {
		t.Errorf("a refused card: %q, %v", calls, body)
	}

	// A card that was being written.
	r, err := c.Reply(ctx, chat.Message{ID: "om_q"}, chat.View{})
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
		{Text: strings.Repeat(`"<a>" & "b"`+"\n", 5_000)}}}
	cards, end := laid(images{}, v)
	var text string
	for i, body := range cards {
		if len(body) != 1 || !strings.HasSuffix(body[0].text, "\n") {
			t.Fatalf("card %d holds %d blocks, the first ending %.20q", i, len(body), body[0].text)
		}
		text += body[0].text
		if c := encode(v, body, end, false, false); len(c) > maxCard || strings.Contains(c, `\u003c`) || !json.Valid([]byte(c)) {
			t.Errorf("card %d: %d bytes: %.200s", i, len(c), c)
		}
	}
	if len(cards) < 3 || text != v.Text() {
		t.Fatalf("%d cards of %d bytes", len(cards), len(text))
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
	// Anything else is posted as a file.
	if err := c.Attach(context.Background(), chat.Message{ID: "om_q", ChatID: "oc_1"}, pdf); err != nil {
		t.Fatal(err)
	}
	calls, body = f.taken()
	if want := []string{"POST /im/v1/files", "POST /im/v1/messages/om_q/reply"}; !slices.Equal(calls, want) ||
		body["msg_type"] != "file" || body["content"] != `{"file_key":"file_1"}` {
		t.Errorf("a file: %q, %v", calls, body)
	}
	if err := c.Attach(context.Background(), chat.Message{ChatID: "oc_1"}, filepath.Join(dir, "missing")); err == nil {
		t.Error("a missing file was sent")
	}
}

// A finished reply stands when Lark will not end its streaming mode.
func TestReplyStandsWhenStreamingIsNotEnded(t *testing.T) {
	c, f := withFakeLark(t)
	ctx := context.Background()
	on := map[string]string{"streaming": "on"}
	r, err := c.Reply(ctx, chat.Message{ID: "om_q"}, chat.View{Settings: on})
	if err != nil {
		t.Fatal(err)
	}
	f.refuse = func(call string) int {
		if strings.HasSuffix(call, "/settings") {
			return streamClosed
		}
		return 0
	}
	if err := r.Update(ctx, chat.View{State: chat.Done, Settings: on, Items: []chat.Item{{Text: "Hi"}}}); err != nil {
		t.Errorf("the finished reply: %v", err)
	}
	if calls, _ := f.taken(); !slices.Equal(calls[2:], []string{"PUT /cardkit/v1/cards/card", "PATCH /cardkit/v1/cards/card/settings"}) {
		t.Errorf("calls: %q", calls)
	}
}
