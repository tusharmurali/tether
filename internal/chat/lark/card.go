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

	"github.com/tusharmurali/tether/internal/chat"
)

// A card holds this much. Lark's limit on a card is 30 KB. Measured in
// December 2026, it also took 2,250 lines but not 2,500, whatever their
// length.
const (
	maxCard  = 30_000 // bytes of the card as it is sent
	maxLines = 1_000  // of an answer
	maxSteps = 20     // tool calls listed
	maxNote  = 200    // characters of what the agent wrote before one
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
func card(v chat.View, answer string) string {
	tools := 0
	for _, item := range v.Items {
		if item.Kind == chat.Tool {
			tools++
		}
	}
	// The latest tool calls are listed, each after what was written before it.
	earlier, called, from := max(tools-maxSteps, 0), 0, v.Answer()
	var thoughts, steps []string
	for i, item := range v.Items {
		switch item.Kind {
		case chat.Thought:
			thoughts = append(thoughts, item.Text)
		case chat.Text:
			if i < from && called >= earlier && item.Text != "" {
				steps = append(steps, cut(item.Text, maxNote))
			}
		case chat.Tool:
			if called++; called <= earlier {
				continue
			}
			mark := "•"
			switch {
			case item.Failed:
				mark = "✗"
			case item.Done:
				mark = "✓"
			}
			steps = append(steps, mark+" "+item.Tool+" "+cut(cmp.Or(item.Purpose, item.Text), 80))
		}
	}
	var elements []map[string]any
	if len(thoughts) > 0 {
		elements = append(elements, panel("Reasoning", v.Settings["reasoning"] == "open", map[string]any{
			"tag": "markdown", "text_size": "notation", "content": latest(strings.Join(thoughts, "\n\n"))}))
	}
	count := plural(tools, "step")
	if tools > 0 && v.Settings["steps"] != "off" {
		if earlier > 0 {
			steps = append([]string{fmt.Sprint(earlier, " earlier")}, steps...)
		}
		// A tool's input is not Markdown, and a cut piece of writing may not be.
		// Collapsed steps close when the run ends.
		elements = append(elements, panel(count, v.Settings["steps"] == "open" || v.State == chat.Running, map[string]any{
			"tag": "div", "text": map[string]any{"tag": "plain_text", "text_size": "notation", "content": strings.Join(steps, "\n")}}))
	}
	if answer != "" || streams(v) { // streaming writes to it
		elements = append(elements, map[string]any{"tag": "markdown", "element_id": "answer", "content": answer})
	}
	if v.Note != "" { // not Markdown
		elements = append(elements, map[string]any{"tag": "div", "text": map[string]any{"tag": "plain_text", "content": v.Note}})
	}
	if v.State != chat.Running && v.Settings["footer"] == "on" {
		footer := []string{short(v.Took)}
		if tools > 0 {
			footer = append(footer, count)
		}
		if v.Usage.InputTokens > 0 {
			footer = append(footer, fmt.Sprintf("%s tokens in, %s out", thousands(v.Usage.InputTokens), thousands(v.Usage.OutputTokens)))
		}
		elements = append(elements, map[string]any{"tag": "markdown", "text_size": "notation", "content": strings.Join(footer, " · ")})
	}
	if v.State == chat.Running && v.Stop != "" && v.Settings["stop"] != "off" {
		elements = append(elements, button("Stop", "default", map[string]any{"stop": v.Stop}))
	}
	if v.Ask != "" {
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
	if !streams(v) { // Lark says in the list of chats that a streaming card is being written
		config["summary"] = map[string]any{"content": cut(cmp.Or(answer, v.Note), 100)}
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

// panel returns a card element that opens and closes over another.
func panel(title string, open bool, element map[string]any) map[string]any {
	return map[string]any{
		"tag": "collapsible_panel", "expanded": open, "vertical_spacing": "4px",
		"header": map[string]any{
			"title":               map[string]any{"tag": "plain_text", "content": title},
			"icon":                map[string]any{"tag": "standard_icon", "token": "down-small-ccm_outlined", "size": "16px 16px"},
			"icon_expanded_angle": -180,
		},
		"elements": []map[string]any{element},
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

// thousands writes a count of tokens: 310, or 45.2k.
func thousands(n int) string {
	if n < 1000 {
		return fmt.Sprint(n)
	}
	return fmt.Sprintf("%.1fk", float64(n)/1000)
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
// is finished.
func (r *reply) Update(ctx context.Context, v chat.View) error {
	parts := split(v.Text(), func(part string) bool {
		return strings.Count(part, "\n") <= maxLines && len(card(v, answer(v, part))) <= maxCard
	})
	if v.State == chat.Running {
		parts = parts[len(parts)-1:]
	}
	shown := answer(v, parts[0])
	// frame is the card without its answer: two cards with one frame differ
	// in their answers alone.
	if err := r.show(ctx, v.State != chat.Running, streams(v), card(v, shown), card(v, ""), shown); err != nil {
		return err
	}
	for _, part := range parts[1:] {
		if err := r.send(card(chat.View{State: v.State}, part)); err != nil {
			return err
		}
	}
	return nil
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
