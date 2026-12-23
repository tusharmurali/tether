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
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"

	"github.com/tusharmurali/tether/internal/chat"
)

// A card holds this much. Lark's limits on a card are 30 KB and 200
// elements. Measured in December 2026, it also took 2,250 lines but not
// 2,500, whatever their length.
const (
	maxCard     = 30_000 // bytes of the card as it is sent
	maxElements = 200    // elements of the card, those within others too
	maxLines    = 1_000  // of what the agent wrote
	maxNote     = 80     // characters of a tool call's line in the steps
)

// streams reports whether Lark is to type v's answer out as it is written.
func streams(v chat.View) bool {
	return v.State == chat.Running && v.Settings["streaming"] == "on"
}

// ending returns how the run ended, for a reply that does not say: one that
// was stopped, or that finished without a word. A note says so itself.
func ending(v chat.View) string {
	switch {
	case v.Note != "":
		return ""
	case v.State == chat.Stopped:
		return "Stopped."
	case v.State == chat.Running || v.Last() != "":
		return ""
	}
	return "Done."
}

// images are the images a bot shows in place of Lark's icons, each by its
// key. An empty one leaves Lark's icon.
type images struct {
	done, running, failed string
}

// block is one thing a reply shows: something the agent wrote, or an
// element of the card's own.
type block struct {
	text    string         // Markdown the agent wrote, when there is no element
	element map[string]any // a card element
	holds   int            // how many elements are within it
	bytes   int            // what it takes of a card, at most
	answer  bool           // streaming writes to it, by its ID
}

// weigh returns b with what it takes of a card: the more of what it takes
// as Markdown that streaming writes to, and as it was written.
func weigh(b block) block {
	b.bytes = 1 + max(len(encoded(render(block{text: b.text, element: b.element, answer: true}, false, false))), len(encoded(render(b, true, false))))
	return b
}

// render returns the card element that shows b. A plain one shows what the
// agent wrote as it was written, not as Markdown, and a blank one is
// without the text streaming writes to.
func render(b block, plain, blank bool) map[string]any {
	switch {
	case b.element != nil:
		return b.element
	case plain && b.text != "":
		return map[string]any{"tag": "div", "text": map[string]any{"tag": "plain_text", "content": b.text}}
	case b.answer && blank:
		return map[string]any{"tag": "markdown", "element_id": "answer", "content": ""}
	case b.answer:
		return map[string]any{"tag": "markdown", "element_id": "answer", "content": b.text}
	}
	return map[string]any{"tag": "markdown", "content": b.text}
}

// encoded returns v as the JSON of a card.
func encoded(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // a card is not a web page, and escapes count toward its size
	enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}

// laid returns what each card of a reply holds, and what the last of them
// ends with: how the run ended, and the controls. A reply is what the agent
// wrote and did, in that order: each thing it wrote, and between them the
// tool calls it made one after another, as steps. A card holds as much as
// Lark lets it, and a reply longer than that takes several.
func laid(im images, v chat.View) (cards [][]block, end []block) {
	var items []chat.Item
	tools := 0
	for _, item := range v.Items {
		if item.Kind == chat.Tool {
			tools++
		}
		if item.Kind == chat.Tool || item.Text != "" {
			items = append(items, item)
		}
	}
	running, listed := v.State == chat.Running, v.Settings["steps"] != "off"
	last := len(items) - 1

	if v.Note != "" { // not Markdown
		end = append(end, block{element: map[string]any{"tag": "div", "text": map[string]any{"tag": "plain_text", "content": v.Note}}})
	}
	if !running && v.Settings["footer"] == "on" {
		footer := []string{v.Took.Round(time.Second).String()}
		if tools > 0 {
			footer = append(footer, plural(tools, "step"))
		}
		if v.Usage.InputTokens > 0 {
			footer = append(footer, fmt.Sprintf("%d tokens in, %d out", v.Usage.InputTokens, v.Usage.OutputTokens))
		}
		end = append(end, block{element: line(strings.Join(footer, " · "))})
	}
	// That the agent is thinking is the last line of the steps it has just
	// taken, or a line of its own when it has just written or they are not
	// listed.
	if running && v.Thinking && !(listed && last >= 0 && items[last].Kind == chat.Tool) {
		end = append(end, block{element: marked(line("Thinking…"), im.running, "loading_outlined", "grey")})
	}
	if running && v.Stop != "" && v.Settings["stop"] != "off" {
		end = append(end, block{element: button("Stop", "default", map[string]any{"stop": v.Stop})})
	}
	if v.Ask != "" {
		var columns []map[string]any
		for _, b := range []map[string]any{
			button("Allow", "primary", map[string]any{"ask": v.Ask, "allow": true}),
			button("Deny", "default", map[string]any{"ask": v.Ask, "allow": false}),
		} {
			columns = append(columns, map[string]any{"tag": "column", "width": "auto", "elements": []map[string]any{b}})
		}
		end = append(end, block{element: map[string]any{"tag": "column_set", "columns": columns}, holds: 4})
	}

	// Each card has room for the end, so that the last one does.
	room, most := maxCard-len(encode(v, nil, end, false, false)), maxElements-len(end)
	for _, b := range end {
		most -= b.holds
	}
	fits := func(body []block) bool {
		lines, held, bytes := 0, len(body), 0
		for _, b := range body {
			lines, held, bytes = lines+strings.Count(b.text, "\n"), held+b.holds, bytes+b.bytes
		}
		return lines <= maxLines && held <= most && bytes <= room
	}
	var body []block
	write := func(text string) {
		parts := split(text, func(part string) bool { return fits([]block{weigh(block{text: part})}) })
		for _, part := range parts {
			body = append(body, weigh(block{text: part}))
		}
	}
	// How the run ended is said where the reply ends.
	said := ending(v)
	for i := 0; i <= last; {
		if items[i].Kind == chat.Text {
			if text := items[i].Text; i == last && said != "" {
				write(text + "\n\n" + said)
				said = ""
			} else {
				write(text)
			}
			i++
			continue
		}
		calls := i
		for i <= last && items[i].Kind == chat.Tool {
			i++
		}
		// Calls made one after another are one group, or as many as a card
		// holds.
		for listed && calls < i {
			group := func(n int) block { return weigh(steps(im, v, items[calls:calls+n], calls+n > last, len(body))) }
			n := max(sort.Search(i-calls, func(n int) bool { return !fits([]block{group(n + 1)}) }), 1)
			body = append(body, group(n))
			calls += n
		}
	}
	if said != "" {
		write(said)
	}
	// Streaming writes to the last thing the agent wrote, or to where the
	// next will be.
	if n := len(body); n > 0 && body[n-1].element == nil {
		body[n-1].answer = true
	} else if streams(v) {
		body = append(body, weigh(block{answer: true}))
	}

	var held []block
	for _, b := range body {
		if len(held) > 0 && !fits(append(held[:len(held):len(held)], b)) {
			cards, held = append(cards, held), nil
		}
		held = append(held, b)
	}
	return append(cards, held), end
}

// steps returns the tool calls the agent made one after another, as a panel
// that lists them. The last of a running reply is open, and says when the
// agent is thinking. at is where in the reply the panel is,
// which names it.
func steps(im images, v chat.View, calls []chat.Item, last bool, at int) block {
	running := v.State == chat.Running
	var rows []map[string]any
	for _, item := range calls {
		// A call is the tool's name and what the agent says it is for, or
		// what it was passed.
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
		case running:
			image, icon, color = im.running, "loading_outlined", "grey"
		}
		rows = append(rows, marked(line(call), image, icon, color))
	}
	if last && running && v.Thinking {
		rows = append(rows, marked(line("Thinking…"), im.running, "loading_outlined", "grey"))
	}
	return block{holds: len(rows), element: panel(fmt.Sprint("steps", at), plural(len(calls), "step"),
		v.Settings["steps"] == "open" || last && running, rows...)}
}

// encode returns the Lark card that shows body and then end. A plain one
// shows what the agent wrote as it was written, not as Markdown. A blank
// one is the card without the text streaming writes to: two cards that are
// the same blank differ in that text alone.
func encode(v chat.View, body, end []block, plain, blank bool) string {
	var elements []map[string]any
	for _, b := range append(body[:len(body):len(body)], end...) {
		elements = append(elements, render(b, plain, blank))
	}
	// A card is as wide as the chat, so that a table or a line of code has
	// the room the chat has.
	config := map[string]any{"streaming_mode": streams(v), "width_mode": "fill"}
	// Left to itself, Lark writes the card's line in the list of chats from the
	// first words in the card, which are a panel's title when it has a panel.
	// Lark says there that a streaming card is being written. The line is one
	// line of plain text, so it is the last of what the agent wrote without
	// its Markdown and on one line.
	if !streams(v) {
		said := words(cmp.Or(v.Last(), ending(v)))
		config["summary"] = map[string]any{"content": cut(strings.Join(strings.Fields(cmp.Or(said, v.Note)), " "), 120)}
	}
	return encoded(map[string]any{"schema": "2.0", "config": config, "body": map[string]any{"elements": elements}})
}

// words returns the text of a piece of Markdown: what a reader of it
// rendered would read, without its marks and its tags.
func words(markdown string) string {
	source := []byte(markdown)
	var b strings.Builder
	ast.Walk(goldmark.New(goldmark.WithExtensions(extension.Table)).Parser().Parse(text.NewReader(source)), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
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
func panel(id, title string, open bool, elements ...map[string]any) map[string]any {
	return map[string]any{
		"tag": "collapsible_panel", "element_id": id, "expanded": open,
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

// Update shows v. A reply too long for one card is shown a card's worth at
// a time while it is being written, and in full across several cards once it
// is finished. Lark refuses a card for some of what Markdown can say, such
// as an image it was not given; a finished card it refuses is shown as it
// was written.
func (r *reply) Update(ctx context.Context, v chat.View) error {
	cards, end := laid(r.c.images, v)
	final := v.State != chat.Running
	if !final {
		cards = cards[len(cards)-1:]
	}
	for i, body := range cards {
		ends := end
		if i < len(cards)-1 {
			ends = nil
		}
		if err := r.written(final, func(plain bool) error {
			if i > 0 {
				return r.send(encode(v, body, ends, plain, false))
			}
			answer := ""
			if n := len(body); n > 0 && body[n-1].answer {
				answer = body[n-1].text
			}
			return r.show(ctx, final, streams(v), encode(v, body, ends, plain, false), encode(v, body, ends, false, true), answer)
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
