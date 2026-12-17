package lark

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	larkcardkit "github.com/larksuite/oapi-sdk-go/v3/service/cardkit/v1"

	"github.com/tusharmurali/tether/internal/chat"
)

// A card holds this much. Measured in December 2026, Lark took a card of
// 100 KB and refused one of 200 KB, and took 2,250 lines but not 2,500,
// whatever their length.
const (
	maxBytes = 50_000 // of an answer
	maxLines = 1_000
	maxSteps = 20 // tool calls listed
	// The latest of the reasoning is shown, up to this much.
	maxThoughtBytes = 5_000
	maxThoughtLines = 200
)

// streams reports whether Lark is to type v's answer out as it is written.
func streams(v chat.View) bool {
	return v.State == chat.Running && v.Settings["streaming"] == "on"
}

// answer returns what a card says in the place of the answer: text, which
// is the answer or the part of it the card holds, and how the run ended.
func answer(v chat.View, text string) string {
	end := v.Note
	switch {
	case end != "":
	case v.State == chat.Stopped:
		end = "Stopped."
	case text != "":
	case v.State == chat.Running:
		end = "Thinking…"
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
	var thoughts, steps []string
	for _, item := range v.Items {
		switch item.Kind {
		case chat.Thought:
			thoughts = append(thoughts, item.Text)
		case chat.Tool:
			mark := "•"
			switch {
			case item.Failed:
				mark = "✗"
			case item.Done:
				mark = "✓"
			}
			steps = append(steps, mark+" "+item.Tool+" "+cut(item.Text, 80))
		}
	}
	var elements []map[string]any
	if len(thoughts) > 0 {
		elements = append(elements, panel("Reasoning", latest(strings.Join(thoughts, "\n\n")), v.Settings["reasoning"] == "open"))
	}
	count := plural(len(steps), "step")
	if len(steps) > 0 {
		if earlier := len(steps) - maxSteps; earlier > 0 {
			steps = append([]string{fmt.Sprint(earlier, " earlier")}, steps[earlier:]...)
		}
		elements = append(elements, panel(count, strings.Join(steps, "\n"), v.Settings["steps"] == "open"))
	}
	elements = append(elements, map[string]any{"tag": "markdown", "element_id": "answer", "content": answer})
	if v.State != chat.Running && v.Settings["footer"] == "on" {
		footer := []string{short(v.Took)}
		if len(steps) > 0 {
			footer = append(footer, count)
		}
		if v.Usage.InputTokens > 0 {
			footer = append(footer, fmt.Sprintf("%s tokens in, %s out", thousands(v.Usage.InputTokens), thousands(v.Usage.OutputTokens)))
		}
		elements = append(elements, map[string]any{"tag": "markdown", "text_size": "notation", "content": strings.Join(footer, " · ")})
	}
	// Lark does not report a button pressed on a card that is streaming.
	if v.State == chat.Running && v.Stop != "" && !streams(v) {
		elements = append(elements, map[string]any{
			"tag": "button", "size": "small", "text": map[string]any{"tag": "plain_text", "content": "Stop"},
			"behaviors": []map[string]any{{"type": "callback", "value": map[string]any{"stop": v.Stop}}},
		})
	}
	b, _ := json.Marshal(map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"update_multi":   true,
			"streaming_mode": streams(v),
			"summary":        map[string]any{"content": cut(answer, 100)}, // shown in the list of chats
		},
		"body": map[string]any{"elements": elements},
	})
	return string(b)
}

// panel returns a card element that opens and closes over some small text.
func panel(title, content string, open bool) map[string]any {
	return map[string]any{
		"tag": "collapsible_panel", "expanded": open, "vertical_spacing": "4px",
		"header": map[string]any{
			"title":               map[string]any{"tag": "plain_text", "text_size": "notation", "content": title},
			"icon":                map[string]any{"tag": "standard_icon", "token": "down-small-ccm_outlined", "size": "16px 16px"},
			"icon_position":       "right",
			"icon_expanded_angle": -180,
		},
		"elements": []map[string]any{{"tag": "markdown", "text_size": "notation", "content": content}},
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

// reply is a card the bot posted.
type reply struct {
	c      *Chat
	post   func(content string) (id string, err error) // posts one more card where this one is
	id     string                                      // the message; empty until the first card is posted
	card   string                                      // the card inside it, looked up at the first update
	seq    int                                         // Lark applies a card's updates in this order
	frame  string                                      // the card as last posted, without its answer,
	answer string                                      // and the answer now in it
	// whole says the answer can no longer be written on its own: Lark ends
	// a card's streaming after ten minutes.
	whole bool
}

// Update shows v. An answer too long for one card is shown a card's worth at
// a time while it is being written, and in full across several cards once it
// is finished.
func (r *reply) Update(ctx context.Context, v chat.View) error {
	parts := split(v.Text(), maxBytes, maxLines)
	if v.State == chat.Running {
		parts = parts[len(parts)-1:]
	}
	shown := answer(v, parts[0])
	// frame is the card without its answer: two cards with one frame differ
	// in their answers alone.
	if err := r.show(ctx, streams(v), card(v, shown), card(v, ""), shown); err != nil {
		return err
	}
	for _, part := range parts[1:] {
		if _, err := r.post(card(chat.View{State: v.State}, part)); err != nil {
			return err
		}
	}
	return nil
}

// show posts the card, or changes the one posted. It writes to the card
// itself, which takes about half as long as replacing the message's content,
// and when streaming to the answer alone if nothing else has changed, which
// has Lark type the new text out. A card that would look the same is skipped.
func (r *reply) show(ctx context.Context, streaming bool, content, frame, answer string) (err error) {
	if frame == r.frame && answer == r.answer {
		return nil
	}
	if r.id == "" {
		if r.id, err = r.post(content); err == nil {
			r.frame, r.answer = frame, answer
		}
		return err
	}
	if r.card == "" {
		resp, err := r.c.api.Cardkit.V1.Card.IdConvert(ctx, larkcardkit.NewIdConvertCardReqBuilder().
			Body(larkcardkit.NewIdConvertCardReqBodyBuilder().MessageId(r.id).Build()).Build())
		if err != nil {
			return err
		}
		if !resp.Success() {
			return fmt.Errorf("find card: code %d: %s", resp.Code, resp.Msg)
		}
		r.card = *resp.Data.CardId
	}
	r.seq++
	if streaming && frame == r.frame && !r.whole {
		resp, err := r.c.api.Cardkit.V1.CardElement.Content(ctx, larkcardkit.NewContentCardElementReqBuilder().
			CardId(r.card).ElementId("answer").
			Body(larkcardkit.NewContentCardElementReqBodyBuilder().Content(answer).Sequence(r.seq).Build()).Build())
		if err == nil && resp.Success() {
			r.answer = answer
			return nil
		}
		r.whole = true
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
	return nil
}

// split cuts text into pieces that each fit a card, at line ends where it can.
func split(text string, maxBytes, maxLines int) []string {
	var parts []string
	for {
		cut, lines := 0, 0
		for cut < len(text) && lines < maxLines {
			end := strings.IndexByte(text[cut:], '\n') + 1
			if end == 0 {
				end = len(text) - cut
			}
			if cut+end > maxBytes {
				break
			}
			cut, lines = cut+end, lines+1
		}
		if cut == len(text) {
			return append(parts, text)
		}
		if cut == 0 { // one line too long for a card
			for cut = maxBytes; !utf8.RuneStart(text[cut]); cut-- {
			}
		}
		parts = append(parts, text[:cut])
		text = text[cut:]
	}
}
