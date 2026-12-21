package lark

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	larkcardkit "github.com/larksuite/oapi-sdk-go/v3/service/cardkit/v1"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	"github.com/tusharmurali/tether/internal/chat"
)

// A card holds this much. Lark's limit on a card is 30 KB. Measured in
// December 2026, it also took 2,250 lines but not 2,500, whatever their
// length.
const (
	maxCard  = 30_000 // bytes of the card as it is sent
	maxLines = 1_000  // of an answer
	maxSteps = 10     // tool calls listed
	maxNote  = 80     // characters of a tool call's line in the steps
	maxSaid  = 280    // characters of a note's line in the steps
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
func card(im images, v chat.View, answer string) string {
	return section(im, v, answer, true, true, false)
}

// images are the images a bot shows in place of Lark's icons, each by its
// key. An empty one leaves Lark's icon.
type images struct {
	done, running, failed string
}

// section returns one of the cards of a reply that takes several. The first
// has the head: what came before the answer. The last has the tail: how the
// run ended, and the controls. A plain one shows the answer as it was
// written, not as Markdown.
func section(im images, v chat.View, answer string, head, tail, plain bool) string {
	tools := 0
	for _, item := range v.Items {
		if item.Kind == chat.Tool {
			tools++
		}
	}
	// The latest tool calls are listed.
	earlier, called := max(tools-maxSteps, 0), 0
	var steps []map[string]any
	for i, item := range v.Items {
		// A note is listed where the agent wrote it, between the tool calls.
		if item.Kind == chat.Text && i < v.Notes() && item.Text != "" && called >= earlier {
			steps = append(steps, line(cut(strings.Join(strings.Fields(item.Text), " "), maxSaid)))
		}
		if item.Kind == chat.Tool {
			if called++; called <= earlier {
				continue
			}
			// A call is the tool's name and what the agent says it is for,
			// or what it was passed.
			call := item.Tool
			switch {
			case v.Settings["inputs"] == "on":
				call = cut(strings.TrimSpace(call+" "+item.Text), maxNote)
			case item.Note != "":
				call = cut(call+": "+strings.Join(strings.Fields(item.Note), " "), maxNote)
			}
			// How the call went is the icon before it: it returned, it has not
			// yet, or it failed, as a call does that the run ended on.
			image, icon, color := im.failed, "error_filled", "red"
			switch {
			case item.Failed:
			case item.Done:
				image, icon, color = im.done, "succeed_filled", "green"
			case v.State == chat.Running:
				image, icon, color = im.running, "loading_outlined", "grey"
			}
			steps = append(steps, marked(line(call), image, icon, color))
		}
	}
	var elements []map[string]any
	count := plural(tools, "step")
	// That the agent is thinking is the last line of the steps, where what it
	// is doing is said, or a line of its own when there are none.
	thinking := tail && v.State == chat.Running && v.Thinking
	if head && tools > 0 && v.Settings["steps"] != "off" {
		if thinking {
			steps, thinking = append(steps, marked(line("Thinking…"), im.running, "loading_outlined", "grey")), false
		}
		if earlier > 0 {
			steps = append([]map[string]any{marked(line(fmt.Sprint(earlier, " earlier")), "", "more_outlined", "grey")}, steps...)
		}
		// Collapsed steps close when the run ends, and the panel then says how
		// long the run took.
		title := count
		if v.State != chat.Running && v.Took > 0 {
			title += " · " + v.Took.Round(time.Second).String()
		}
		elements = append(elements, panel(title, v.Settings["steps"] == "open" || v.State == chat.Running, steps...))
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
		footer := []string{v.Took.Round(time.Second).String()}
		if tools > 0 {
			footer = append(footer, count)
		}
		if v.Usage.InputTokens > 0 {
			footer = append(footer, fmt.Sprintf("%d tokens in, %d out", v.Usage.InputTokens, v.Usage.OutputTokens))
		}
		elements = append(elements, line(strings.Join(footer, " · ")))
	}
	if thinking {
		elements = append(elements, marked(line("Thinking…"), im.running, "loading_outlined", "grey"))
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
	// A card is as wide as the chat, so that a table or a line of code has
	// the room the chat has.
	config := map[string]any{"streaming_mode": streams(v), "width_mode": "fill"}
	// Left to itself, Lark writes the card's line in the list of chats from the
	// first words in the card, which are a panel's title when it has a panel.
	// Lark says there that a streaming card is being written. The line is one
	// line of plain text, so it is the answer's text without its Markdown and
	// on one line. It is the end of the answer, which is what the run came to.
	if !streams(v) {
		said := words(cmp.Or(v.Last(), answer))
		config["summary"] = map[string]any{"content": cut(strings.Join(strings.Fields(cmp.Or(said, v.Note)), " "), 120)}
	}
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // a card is not a web page, and escapes count toward its size
	enc.Encode(map[string]any{"schema": "2.0", "config": config, "body": map[string]any{"elements": elements}})
	return strings.TrimSuffix(b.String(), "\n")
}

// words returns the text of a piece of Markdown: what a reader of it
// rendered would read, without its marks and its tags.
func words(markdown string) string {
	source := []byte(markdown)
	var b strings.Builder
	ast.Walk(goldmark.DefaultParser().Parse(text.NewReader(source)), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		switch n := n.(type) {
		case *ast.Text:
			if entering {
				b.Write(n.Value(source))
				if n.SoftLineBreak() || n.HardLineBreak() {
					b.WriteByte('\n')
				}
			}
		case *ast.FencedCodeBlock, *ast.CodeBlock:
			if entering {
				b.Write(n.Lines().Value(source))
			}
		default:
			if !entering && n.Type() == ast.TypeBlock {
				b.WriteByte('\n')
			}
		}
		return ast.WalkContinue, nil
	})
	return b.String()
}

// button returns a card element whose press is sent to the bridge with value.
func button(label, kind string, value map[string]any) map[string]any {
	return map[string]any{
		"tag": "button", "type": kind, "text": map[string]any{"tag": "plain_text", "content": label},
		"behaviors": []map[string]any{{"type": "callback", "value": value}},
	}
}

// line returns a line of text that is not Markdown, in the small grey type
// of what is said beside the answer.
func line(text string) map[string]any {
	return map[string]any{"tag": "div", "text": map[string]any{"tag": "plain_text", "content": text, "text_size": "notation", "text_color": "grey"}}
}

// marked returns l with an icon before its text: the image with that key,
// or without one the icon from Lark's library.
func marked(l map[string]any, image, icon, color string) map[string]any {
	l["icon"] = map[string]any{"tag": "standard_icon", "token": icon, "color": color}
	if image != "" {
		l["icon"] = map[string]any{"tag": "custom_icon", "img_key": image}
	}
	return l
}

// panel returns a card element that opens and closes over others. Lark
// knows it by its ID as the card changes, and so leaves it as the reader has
// it, open or closed.
func panel(title string, open bool, elements ...map[string]any) map[string]any {
	return map[string]any{
		"tag": "collapsible_panel", "element_id": "steps", "expanded": open,
		"header": map[string]any{
			"title":               map[string]any{"tag": "plain_text", "content": title, "text_size": "notation", "text_color": "grey"},
			"vertical_align":      "center",
			"icon":                map[string]any{"tag": "standard_icon", "token": "down-small-ccm_outlined", "color": "grey", "size": "16px 16px"},
			"icon_position":       "right",
			"icon_expanded_angle": -180,
		},
		"border":           map[string]any{"color": "grey", "corner_radius": "5px"},
		"vertical_spacing": "4px",
		"padding":          "8px 8px 8px 8px",
		"elements":         elements,
	}
}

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
		return strings.Count(part, "\n") <= maxLines && len(card(r.c.images, v, answer(v, part))) <= maxCard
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
		return r.show(ctx, final, streams(v), section(r.c.images, v, parts[0], true, last == 0, plain), section(r.c.images, v, "", true, last == 0, false), parts[0])
	}); err != nil {
		return err
	}
	for i, part := range parts[1:] {
		if err := r.written(final, func(plain bool) error {
			return r.send(section(r.c.images, v, part, false, i+1 == last, plain))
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
		var lark []any
		start := time.Now()
		if !final {
			resp, err := r.c.api.Cardkit.V1.Card.Create(ctx, larkcardkit.NewCreateCardReqBuilder().
				Body(larkcardkit.NewCreateCardReqBodyBuilder().Type("card_json").Data(content).Build()).Build())
			if err != nil {
				return err
			}
			if !resp.Success() {
				return fmt.Errorf("create card: code %d: %s", resp.Code, resp.Msg)
			}
			id, lark = *resp.Data.CardId, served(resp.ApiResp)
			b, _ := json.Marshal(map[string]any{"type": "card", "data": map[string]any{"card_id": id}})
			content = string(b)
		}
		created := time.Since(start)
		if err := r.send(content); err != nil {
			return err
		}
		r.c.log.Info("card posted", append([]any{"create", created, "send", time.Since(start) - created}, lark...)...)
		r.card, r.frame, r.answer, r.typing = id, frame, answer, streaming
		return nil
	}
	r.seq++
	start := time.Now()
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
	resp, err := r.c.api.Cardkit.V1.Card.Update(ctx, larkcardkit.NewUpdateCardReqBuilder().CardId(r.card).
		Body(larkcardkit.NewUpdateCardReqBodyBuilder().Sequence(r.seq).
			Card(larkcardkit.NewCardBuilder().Type("card_json").Data(content).Build()).Build()).Build())
	if err != nil {
		return err
	}
	if !resp.Success() {
		return fmt.Errorf("update: code %d: %s", resp.Code, resp.Msg)
	}
	r.frame, r.answer = frame, answer
	if final {
		r.c.log.Info("card finished", append([]any{"took", time.Since(start)}, served(resp.ApiResp)...)...)
	}
	// Streaming mode is ended after the card is shown, since ending it changes
	// nothing the reader sees. If that fails the reply stands, and Lark ends
	// the mode itself after a time.
	if r.typing && !streaming {
		r.seq++
		resp, err := r.c.api.Cardkit.V1.Card.Settings(ctx, larkcardkit.NewSettingsCardReqBuilder().CardId(r.card).
			Body(larkcardkit.NewSettingsCardReqBodyBuilder().Settings(`{"config":{"streaming_mode":false}}`).Sequence(r.seq).Build()).Build())
		if err == nil && !resp.Success() {
			err = fmt.Errorf("code %d: %s", resp.Code, resp.Msg)
		}
		if err != nil {
			r.c.log.Warn("end streaming", "err", err)
		}
	}
	r.typing = streaming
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
