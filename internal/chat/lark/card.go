package lark

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	larkcardkit "github.com/larksuite/oapi-sdk-go/v3/service/cardkit/v1"

	"github.com/tusharmurali/tether/internal/chat"
)

// A card holds this much. Lark's limit on a card is 30 KB. Measured in
// December 2026, it also took 2,250 lines but not 2,500, whatever their
// length.
const (
	maxCard  = 30_000 // bytes of the card as it is sent
	maxLines = 1_000  // of an answer
	maxSteps = 10     // tool calls listed
	maxNote  = 80     // characters of a line in the steps
	maxOut   = 500    // characters of what a tool call returned
	// The latest of the reasoning is shown, up to this much.
	maxThoughtBytes = 4_000
	maxThoughtLines = 200
)

// streams reports whether Lark is to type v's answer out as it is written.
func streams(v chat.View) bool {
	return v.State == chat.Running && v.Settings["streaming"] == "on"
}

// answer returns what a card says in the place of the answer: text, which
// is the answer or the part of it the card holds, and how the run ended,
// unless a note says that.
func answer(v chat.View, text string) string {
	var end string
	switch {
	case v.Note != "":
	case v.State == chat.Stopped:
		end = "Stopped."
	case text != "" || v.State == chat.Running:
	default:
		end = "Done."
	}
	if text == "" || end == "" {
		return text + end
	}
	return text + "\n\n" + end
}

// card returns the Lark card that shows v, with answer in the place of the
// answer. Streaming writes to that element by its ID.
func card(v chat.View, answer string) string { return section(v, answer, true, true, false) }

// section returns one of the cards of a reply that takes several. The first
// has the head: what came before the answer. The last has the tail: how the
// run ended, and the controls. A plain one shows the answer as it was
// written, not as Markdown.
func section(v chat.View, answer string, head, tail, plain bool) string {
	tools := 0
	for _, item := range v.Items {
		if item.Kind == chat.Tool {
			tools++
		}
	}
	// The latest tool calls are listed, each after what was written before it.
	earlier, called, from := max(tools-maxSteps, 0), 0, v.Answer()
	var began, ended time.Time // the first call, and the last to return
	var thoughts []string
	var steps []map[string]any
	for i, item := range v.Items {
		switch item.Kind {
		case chat.Thought:
			thoughts = append(thoughts, item.Text)
		case chat.Text:
			if i < from && called >= earlier && item.Text != "" {
				steps = append(steps, line(cut(item.Text, maxNote), ""))
			}
		case chat.Tool:
			if called++; called <= earlier {
				continue
			}
			state := "<font color='turquoise'>Running</font>"
			switch {
			case item.Failed:
				state = "<font color='red'>Failed</font>"
			case item.Done:
				state = "<font color='green'>Succeeded</font>"
			}
			// A call is listed by what the agent says it is for, or by its tool.
			title := markdown.Replace(cmp.Or(cut(item.About, maxNote), item.Tool))
			if began.IsZero() {
				began = item.At
			}
			if item.Done && !item.At.IsZero() {
				ended = item.At.Add(item.Took)
				if item.Took < time.Second {
					title += fmt.Sprintf(" (%d ms)", item.Took.Milliseconds())
				} else {
					title += fmt.Sprintf(" (%.1f s)", item.Took.Seconds())
				}
			}
			steps = append(steps, map[string]any{"tag": "div",
				"icon": map[string]any{"tag": "standard_icon", "token": "setting-inter_outlined", "color": "grey"},
				"text": map[string]any{"tag": "lark_md", "text_size": "notation", "content": "**" + title + "** · " + state}})
			// What a call was passed and what it returned sit under its title.
			if v.Settings["inputs"] == "on" {
				input := line(item.Tool+" "+cut(item.Text, maxNote), "grey")
				input["margin"] = indent
				steps = append(steps, input)
			}
			if out := strings.TrimSpace(item.Output); out != "" && (v.Settings["outputs"] == "on" || v.Settings["outputs"] == "errors" && item.Failed) {
				label, fence, language := "**Result**", "```", "text"
				if item.Failed {
					label = "**Error**"
				}
				// JSON is set out, and the rest is as it came.
				var set bytes.Buffer
				if (out[0] == '{' || out[0] == '[') && json.Indent(&set, []byte(out), "", "  ") == nil {
					out, language = set.String(), "json"
				}
				out = cut(out, maxOut)
				for strings.Contains(out, fence) {
					fence += "`"
				}
				steps = append(steps, map[string]any{"tag": "div", "margin": indent, "text": map[string]any{
					"tag": "lark_md", "text_size": "notation", "content": label + "\n" + fence + language + "\n" + out + "\n" + fence}})
			}
		}
	}
	var elements []map[string]any
	count := plural(tools, "step")
	if head && tools > 0 && v.Settings["steps"] != "off" {
		if earlier > 0 {
			steps = append([]map[string]any{line(fmt.Sprint(earlier, " earlier"), "grey")}, steps...)
		}
		// While the run is under way the title counts the steps. After it,
		// the title says how long the tool calls took.
		title, zh := "🛠️ Tool use · "+count, fmt.Sprint("🛠️ 工具执行 · ", tools, " 步")
		if v.State != chat.Running {
			title, zh = "🛠️ Tool use · Show "+count, fmt.Sprint("🛠️ 工具执行 · 查看 ", tools, " 个步骤")
			if took := ended.Sub(began); took > 0 {
				title, zh = "🛠️ Tool use for "+elapsed(took)+" · Show "+count, fmt.Sprint("🛠️ 执行耗时 ", elapsed(took), " · 查看 ", tools, " 个步骤")
			}
		}
		// A tool's input is not Markdown, and a cut piece of writing may not be.
		// Collapsed steps close when the run ends.
		elements = append(elements, panel(title, zh, v.Settings["steps"] == "open" || v.State == chat.Running, steps...))
	}
	if head && len(thoughts) > 0 {
		p := panel("💭 Thought", "💭 思考", v.Settings["reasoning"] == "open", map[string]any{
			"tag": "markdown", "text_size": "notation", "content": latest(strings.Join(thoughts, "\n\n"))})
		p["vertical_spacing"] = "8px"
		p["header"] = map[string]any{
			"title":               map[string]any{"tag": "markdown", "content": "💭 Thought", "i18n_content": map[string]any{"zh_cn": "💭 思考", "en_us": "💭 Thought"}},
			"vertical_align":      "center",
			"icon":                map[string]any{"tag": "standard_icon", "token": "down-small-ccm_outlined", "size": "16px 16px"},
			"icon_position":       "follow_text",
			"icon_expanded_angle": -180,
		}
		elements = append(elements, p)
	}
	if plain && answer != "" {
		elements = append(elements, map[string]any{"tag": "div", "text": map[string]any{"tag": "plain_text", "content": answer}})
	} else if answer != "" || streams(v) { // streaming writes to it
		elements = append(elements, map[string]any{"tag": "markdown", "element_id": "answer", "content": answer})
	}
	note := ""
	if tail {
		note = v.Note
	}
	if note != "" { // not Markdown
		elements = append(elements, map[string]any{"tag": "div", "text": map[string]any{"tag": "plain_text", "content": note}})
	}
	if tail && v.State != chat.Running && v.Settings["footer"] == "on" {
		footer := []string{short(v.Took)}
		if tools > 0 {
			footer = append(footer, count)
		}
		if v.Usage.InputTokens > 0 {
			footer = append(footer, fmt.Sprintf("%d tokens in, %d out", v.Usage.InputTokens, v.Usage.OutputTokens))
		}
		elements = append(elements, map[string]any{"tag": "markdown", "text_size": "notation", "content": strings.Join(footer, " · ")})
	}
	if tail && v.State == chat.Running && v.Stop != "" && v.Settings["stop"] != "off" {
		elements = append(elements, button("Stop", "default", map[string]any{"stop": v.Stop}))
	}
	if tail && v.Ask != "" {
		var columns []map[string]any
		for _, b := range []map[string]any{
			button("Allow", "primary", map[string]any{"ask": v.Ask, "allow": true}),
			button("Deny", "default", map[string]any{"ask": v.Ask, "allow": false}),
		} {
			columns = append(columns, map[string]any{"tag": "column", "width": "auto", "elements": []map[string]any{b}})
		}
		elements = append(elements, map[string]any{"tag": "column_set", "columns": columns})
	}
	config := map[string]any{"streaming_mode": streams(v)}
	// Left to itself, Lark writes the card's line in the list of chats from the
	// first words in the card, which are a panel's title when it has a panel.
	// Lark says there that a streaming card is being written. The line is one
	// line, so the answer's line breaks become spaces.
	if !streams(v) {
		config["summary"] = map[string]any{"content": cut(strings.Join(strings.Fields(unmarked.Replace(cmp.Or(answer, v.Note))), " "), 120)}
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // a card is not a web page, and escapes count toward its size
	enc.Encode(map[string]any{"schema": "2.0", "config": config, "body": map[string]any{"elements": elements}})
	return strings.TrimSuffix(b.String(), "\n")
}

// button returns a card element whose press is sent to the bridge with value.
func button(label, kind string, value map[string]any) map[string]any {
	return map[string]any{
		"tag": "button", "type": kind, "size": "small", "text": map[string]any{"tag": "plain_text", "content": label},
		"behaviors": []map[string]any{{"type": "callback", "value": value}},
	}
}

// line returns a small line of text that is not Markdown, in color if one is
// named.
func line(text, color string) map[string]any {
	t := map[string]any{"tag": "plain_text", "text_size": "notation", "content": text}
	if color != "" {
		t["text_color"] = color
	}
	return map[string]any{"tag": "div", "text": t}
}

// panel returns a card element that opens and closes over others, with a
// border that sets it apart from the answer.
func panel(title, zh string, open bool, elements ...map[string]any) map[string]any {
	return map[string]any{
		"tag": "collapsible_panel", "expanded": open, "vertical_spacing": "4px",
		"border": map[string]any{"color": "grey", "corner_radius": "5px"}, "padding": "8px 8px 8px 8px",
		"header": map[string]any{
			"title":               map[string]any{"tag": "plain_text", "content": title, "i18n_content": map[string]any{"zh_cn": zh, "en_us": title}, "text_color": "grey", "text_size": "notation"},
			"vertical_align":      "center",
			"icon":                map[string]any{"tag": "standard_icon", "token": "down-small-ccm_outlined", "color": "grey", "size": "16px 16px"},
			"icon_position":       "right",
			"icon_expanded_angle": -180,
		},
		"elements": elements,
	}
}

// latest returns the end of the reasoning, as much as a card has room for.
func latest(text string) string {
	lines := strings.Split(text, "\n")
	if len(lines) > maxThoughtLines {
		text = "…\n" + strings.Join(lines[len(lines)-maxThoughtLines:], "\n")
	}
	if len(text) > maxThoughtBytes {
		text = "…" + strings.ToValidUTF8(text[len(text)-maxThoughtBytes:], "")
	}
	return text
}

// unmarked takes the marks of Markdown out of text.
var unmarked = strings.NewReplacer("*", "", "_", "", "`", "", "#", "", ">", "", "[", "", "]", "", "(", "", ")", "", "~", "")

// elapsed writes how long the tool calls took.
func elapsed(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
}

// indent puts a line under a tool call's title, past its icon.
const indent = "0px 0px 0px 22px"

// markdown writes text so that Lark shows it as it is, not as Markdown.
var markdown = strings.NewReplacer("\\", "\\\\", "`", "\\`", "*", "\\*", "_", "\\_", "{", "\\{", "}", "\\}",
	"[", "\\[", "]", "\\]", "<", "\\<", ">", "\\>")

// cut shortens s to n characters.
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprint(n, " ", noun, "s")
}

// short writes how long a run took.
func short(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

// What Lark answers when an answer is written to a card that is no longer
// streaming.
const (
	streamTimedOut = 200850
	streamClosed   = 300309
)

// reply is a card the bot posted.
type reply struct {
	c      *Chat
	send   func(content string) error // sends one more card where this one is
	card   string                     // the card's ID, once a card that can be changed is sent
	seq    int                        // Lark applies a card's updates in this order
	frame  string                     // the card as last sent, without its answer,
	answer string                     // and the answer now in it
	typing bool                       // the card is in Lark's streaming mode
}

// Update shows v. An answer too long for one card is shown a card's worth at
// a time while it is being written, and in full across several cards once it
// is finished. Lark refuses a card for some of what Markdown can say, such
// as an image it was not given; a finished answer it refuses is shown as it
// was written.
func (r *reply) Update(ctx context.Context, v chat.View) error {
	parts := split(v.Text(), func(part string) bool {
		return strings.Count(part, "\n") <= maxLines && len(card(v, answer(v, part))) <= maxCard
	})
	if v.State == chat.Running {
		parts = parts[len(parts)-1:]
	}
	// How the run ended is said where the answer ends: on the last card.
	last := len(parts) - 1
	parts[last] = answer(v, parts[last])
	// frame is the card without its answer: two cards with one frame differ
	// in their answers alone.
	final := v.State != chat.Running
	if err := r.written(final, func(plain bool) error {
		return r.show(ctx, final, streams(v), section(v, parts[0], true, last == 0, plain), section(v, "", true, last == 0, false), parts[0])
	}); err != nil {
		return err
	}
	for i, part := range parts[1:] {
		if err := r.written(final, func(plain bool) error {
			return r.send(section(v, part, false, i+1 == last, plain))
		}); err != nil {
			return err
		}
	}
	return nil
}

// written sends a card with its answer as Markdown, and a finished one that
// fails again with its answer plain.
func (r *reply) written(final bool, send func(plain bool) error) error {
	err := send(false)
	if err != nil && final {
		r.c.log.Warn("card sent again with its answer plain", "err", err)
		err = send(true)
	}
	return err
}

// show sends the card, or changes the one sent. A card that will change is
// first made on its own and then sent by its ID, which is what Lark changes
// it by; a final one is sent as it is. When streaming, a change to the
// answer alone is written to the answer, which has Lark type the new text
// out. A card that would look the same is skipped.
func (r *reply) show(ctx context.Context, final, streaming bool, content, frame, answer string) error {
	if frame == r.frame && answer == r.answer {
		return nil
	}
	if r.card == "" {
		var id string
		if !final {
			resp, err := r.c.api.Cardkit.V1.Card.Create(ctx, larkcardkit.NewCreateCardReqBuilder().
				Body(larkcardkit.NewCreateCardReqBodyBuilder().Type("card_json").Data(content).Build()).Build())
			if err != nil {
				return err
			}
			if !resp.Success() {
				return fmt.Errorf("create card: code %d: %s", resp.Code, resp.Msg)
			}
			id = *resp.Data.CardId
			b, _ := json.Marshal(map[string]any{"type": "card", "data": map[string]any{"card_id": id}})
			content = string(b)
		}
		if err := r.send(content); err != nil {
			return err
		}
		r.card, r.frame, r.answer, r.typing = id, frame, answer, streaming
		return nil
	}
	r.seq++
	if streaming && frame == r.frame {
		resp, err := r.c.api.Cardkit.V1.CardElement.Content(ctx, larkcardkit.NewContentCardElementReqBuilder().
			CardId(r.card).ElementId("answer").
			Body(larkcardkit.NewContentCardElementReqBodyBuilder().Content(answer).Sequence(r.seq).Build()).Build())
		if err != nil {
			return err
		}
		if resp.Success() {
			r.answer = answer
			return nil
		}
		// Lark ends a card's streaming after a time, and the answer cannot
		// then be written alone. The whole card is sent.
		if resp.Code != streamTimedOut && resp.Code != streamClosed {
			return fmt.Errorf("write answer: code %d: %s", resp.Code, resp.Msg)
		}
		r.seq++
	}
	if r.typing && !streaming {
		resp, err := r.c.api.Cardkit.V1.Card.Settings(ctx, larkcardkit.NewSettingsCardReqBuilder().CardId(r.card).
			Body(larkcardkit.NewSettingsCardReqBodyBuilder().Settings(`{"config":{"streaming_mode":false}}`).Sequence(r.seq).Build()).Build())
		if err != nil {
			return err
		}
		if !resp.Success() {
			return fmt.Errorf("end streaming: code %d: %s", resp.Code, resp.Msg)
		}
		r.typing = false
		r.seq++
	}
	resp, err := r.c.api.Cardkit.V1.Card.Update(ctx, larkcardkit.NewUpdateCardReqBuilder().CardId(r.card).
		Body(larkcardkit.NewUpdateCardReqBodyBuilder().Sequence(r.seq).
			Card(larkcardkit.NewCardBuilder().Type("card_json").Data(content).Build()).Build()).Build())
	if err != nil {
		return err
	}
	if !resp.Success() {
		return fmt.Errorf("update: code %d: %s", resp.Code, resp.Msg)
	}
	r.frame, r.answer, r.typing = frame, answer, streaming
	return nil
}

// split cuts text into pieces that each fit a card, at line ends where it
// can. A longer piece must be no likelier to fit than a shorter one.
func split(text string, fits func(string) bool) []string {
	var parts []string
	for text != "" && !fits(text) {
		// The lines of text end at these places.
		var ends []int
		for i := range len(text) {
			if text[i] == '\n' {
				ends = append(ends, i+1)
			}
		}
		cut := 0
		if n := sort.Search(len(ends), func(i int) bool { return !fits(text[:ends[i]]) }); n > 0 {
			cut = ends[n-1]
		} else { // one line too long for a card
			cut = sort.Search(len(text), func(i int) bool { return !fits(text[:i+1]) })
			for cut > 0 && !utf8.RuneStart(text[cut]) {
				cut--
			}
		}
		if cut == 0 { // the card is full without it, and Lark will say so
			break
		}
		parts = append(parts, text[:cut])
		text = text[cut:]
	}
	return append(parts, text)
}
