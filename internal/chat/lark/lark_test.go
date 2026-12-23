package lark

import (
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"github.com/tusharmurali/tether/internal/chat"
)

func p(s string) *string { return &s }

func received(chatType, msgType, content string, mentions ...*larkim.MentionEvent) *larkim.P2MessageReceiveV1 {
	return &larkim.P2MessageReceiveV1{Event: &larkim.P2MessageReceiveV1Data{
		Sender: &larkim.EventSender{SenderType: p("user"), SenderId: &larkim.UserId{OpenId: p("ou_sender")}},
		Message: &larkim.EventMessage{MessageId: p("om_1"), ChatId: p("oc_1"), ChatType: p(chatType),
			MessageType: p(msgType), Content: p(content), Mentions: mentions, CreateTime: p("1800000000000")},
	}}
}

func mention(key, openID, name string) *larkim.MentionEvent {
	return &larkim.MentionEvent{Key: p(key), Id: &larkim.UserId{OpenId: p(openID)}, Name: p(name)}
}

func TestMessage(t *testing.T) {
	c := &Chat{botID: "ou_bot", log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	m, ok := c.message(received("group", "text", `{"text":"@_user_1 ask @_user_2 about it"}`,
		mention("@_user_1", "ou_bot", "Bot"), mention("@_user_2", "ou_other", "Sam")))
	want := chat.Message{ID: "om_1", ChatID: "oc_1", SenderID: "ou_sender", At: time.UnixMilli(1800000000000), Mentioned: true, Text: "ask @Sam about it"}
	if !ok || !reflect.DeepEqual(m, want) {
		t.Errorf("group text = %+v, %v\nwant %+v", m, ok, want)
	}

	// The key of one mention can be the start of another's.
	m, _ = c.message(received("group", "text", `{"text":"@_user_1 and @_user_10"}`,
		mention("@_user_1", "ou_a", "Ann"), mention("@_user_10", "ou_b", "Bo")))
	if m.Text != "@Ann and @Bo" {
		t.Errorf("mentions = %q", m.Text)
	}

	m, ok = c.message(received("p2p", "post", `{"title":"Plan","content":[[{"tag":"text","text":"see "},{"tag":"a","text":"this","href":"https://example.com"}],[{"tag":"at","user_id":"@_user_1"},{"tag":"text","text":" go"}]]}`,
		mention("@_user_1", "ou_bot", "Bot")))
	if !ok || !m.Direct || !m.Mentioned || m.Text != "Plan\nsee [this](https://example.com)\n go" {
		t.Errorf("post = %+v, %v", m, ok)
	}

	m, ok = c.message(received("p2p", "image", `{"image_key":"k"}`))
	if !ok || m.Text != "" || !reflect.DeepEqual(m.Files, []chat.File{{Key: "k", Kind: "image"}}) {
		t.Errorf("image = %+v, %v", m, ok)
	}
	m, ok = c.message(received("p2p", "post", `{"content":[[{"tag":"text","text":"look"},{"tag":"img","image_key":"k1"}],[{"tag":"media","file_key":"k2"}]]}`))
	if want := []chat.File{{Key: "k1", Kind: "image"}, {Key: "k2", Kind: "file"}}; !ok || m.Text != "look" || !reflect.DeepEqual(m.Files, want) {
		t.Errorf("post with attachments = %+v, %v", m, ok)
	}
	m, ok = c.message(received("p2p", "file", `{"file_key":"k","file_name":"notes.pdf"}`))
	if !ok || !reflect.DeepEqual(m.Files, []chat.File{{Key: "k", Name: "notes.pdf", Kind: "file"}}) {
		t.Errorf("file = %+v, %v", m, ok)
	}
	if m, ok = c.message(received("p2p", "merge_forward", `Merged and Forwarded Message`)); !ok || !m.Forwarded {
		t.Errorf("forwarded messages = %+v, %v", m, ok)
	}
	if _, ok := c.message(received("p2p", "sticker", `{"file_key":"k"}`)); ok {
		t.Error("a sticker was read")
	}
}

func TestPressed(t *testing.T) {
	press := func(value map[string]any) (chat.Message, bool) {
		return pressed(&callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
			Operator: &callback.Operator{OpenID: "ou_sender"},
			Action:   &callback.CallBackAction{Value: value},
			Context:  &callback.Context{OpenMessageID: "om_1", OpenChatID: "oc_1"},
		}})
	}
	from := chat.Message{ID: "om_1", ChatID: "oc_1", SenderID: "ou_sender"}
	stop, allow, deny := from, from, from
	stop.Stop = "oc_1"
	allow.Answer, allow.Allow = "q1", true
	deny.Answer = "q1"
	for name, c := range map[string]struct {
		value map[string]any
		want  chat.Message
	}{
		"stop":  {map[string]any{"stop": "oc_1"}, stop},
		"allow": {map[string]any{"ask": "q1", "allow": true}, allow},
		"deny":  {map[string]any{"ask": "q1", "allow": false}, deny},
	} {
		if got, ok := press(c.value); !ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s = %+v, %v", name, got, ok)
		}
	}
	if _, ok := press(map[string]any{"other": "x"}); ok {
		t.Error("a press of some other button was taken")
	}
}

// Whoever presses a button is shown what the bridge says of the press.
func TestPressIsAnswered(t *testing.T) {
	ev := &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Operator: &callback.Operator{OpenID: "ou_sender"},
		Action:   &callback.CallBackAction{Value: map[string]any{"ask": "q1"}},
		Context:  &callback.Context{OpenMessageID: "om_1", OpenChatID: "oc_1"},
	}}
	if resp := answered(ev, func(chat.Message) string { return "Not yours." }); resp.Toast == nil || resp.Toast.Content != "Not yours." {
		t.Errorf("response = %+v", resp)
	}
	if resp := answered(ev, func(chat.Message) string { return "" }); resp.Toast != nil {
		t.Errorf("a press with nothing said of it = %+v", resp.Toast)
	}
}

func TestQuote(t *testing.T) {
	c := &Chat{opts: Options{AppID: "cli_me"}}
	deleted := true
	for _, tc := range []struct {
		item larkim.Message
		want chat.Quote
	}{
		{larkim.Message{MsgType: p("text"), CreateTime: p("1800000000000"), Body: &larkim.MessageBody{Content: p(`{"text":"ask @_user_1"}`)},
			Sender:   &larkim.Sender{SenderName: p("Ana"), SenderType: p("user")},
			Mentions: []*larkim.Mention{{Key: p("@_user_1"), Name: p("Sam")}}},
			chat.Quote{Sender: "Ana", At: time.UnixMilli(1800000000000), Text: "ask @Sam"}},
		{larkim.Message{MsgType: p("interactive"), Sender: &larkim.Sender{Id: p("cli_me"), SenderType: p("app")}},
			chat.Quote{Sender: "you", Text: "[interactive]"}},
		{larkim.Message{MsgType: p("interactive"), Body: &larkim.MessageBody{Content: p(`{"schema":"2.0","header":{"title":{"tag":"plain_text","content":"Build"}},"body":{"elements":[{"tag":"collapsible_panel","elements":[{"tag":"div","text":{"tag":"plain_text","content":"Bash: run the tests"}}]},{"tag":"markdown","content":"All **green**."}]}}`)},
			Sender: &larkim.Sender{Id: p("cli_other"), SenderType: p("app")}},
			chat.Quote{Sender: "a bot", Text: "**Build**\nBash: run the tests\nAll **green**."}},
		{larkim.Message{MsgType: p("text"), Deleted: &deleted, Sender: &larkim.Sender{Id: p("cli_other"), SenderType: p("app")}},
			chat.Quote{Sender: "a bot", Text: "[deleted]"}},
	} {
		if got, _ := c.quote(&tc.item); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("quote = %+v, want %+v", got, tc.want)
		}
	}
}

func TestNameNotFoundIsLookedUpAgain(t *testing.T) {
	var n names
	found := ""
	lookup := func() (string, error) { return found, nil }
	if got, _ := n.get("ou_1", lookup); got != "" {
		t.Errorf("a name not found = %q", got)
	}
	found = "Ana"
	if got, _ := n.get("ou_1", lookup); got != "Ana" {
		t.Errorf("the name, once it can be found = %q", got)
	}
	found = "Bea"
	if got, _ := n.get("ou_1", lookup); got != "Ana" {
		t.Errorf("a name found is kept; got %q", got)
	}
}

func TestSplitWhenNothingFits(t *testing.T) {
	if got := split("abc", func(string) bool { return false }); !reflect.DeepEqual(got, []string{"abc"}) {
		t.Errorf("split = %q", got)
	}
}

func TestSplit(t *testing.T) {
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"", []string{""}},
		{"short", []string{"short"}},
		{"one\ntwo\nthree", []string{"one\ntwo\n", "three"}}, // at line ends
		{"abcdefghijkl", []string{"abcdefgh", "ijkl"}},       // or anywhere, with no line end
		{"ééééé", []string{"éééé", "é"}},                     // but never inside a character
		{"a\nb\nc\nd\ne\n", []string{"a\nb\nc\n", "d\ne\n"}}, // and never too many lines
		{"a\nb\nc\n", []string{"a\nb\nc\n"}},
		{"abcdefghi\nj", []string{"abcdefgh", "i\nj"}}, // a long line, then the rest
	} {
		fits := func(part string) bool { return len(part) <= 8 && strings.Count(part, "\n") <= 3 }
		if got := split(tc.text, fits); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("split(%q) = %q, want %q", tc.text, got, tc.want)
		}
	}
}
