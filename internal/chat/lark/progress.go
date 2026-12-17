package lark

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"github.com/tusharmurali/tether/internal/chat"
)

// progress is a reply in the "agent" style: Lark's own display of an agent
// at work, which it is told of in AG-UI events, and then a card with the
// answer. The display has no stop control.
type progress struct {
	c      *Chat
	answer *reply
	id     string // the display
	msg    string // the message it is shown in
	// Lark has been told of the first told of a view's items, of the first
	// written bytes of the last of those, and of the return of the tool
	// calls in returned.
	told     int
	written  int
	returned map[int]bool
	clock    int64 // the time on the last event; Lark wants each later than the one before
}

// Lark takes this many events in one request. An event holds 4,096
// characters, and text written as JSON can be six times its length.
const (
	maxEvents     = 50
	maxEventBytes = 600
)

// progress has Lark show an agent at work in reply to a message.
func (c *Chat) progress(ctx context.Context, to chat.Message, answer *reply) (*progress, error) {
	var made struct {
		ID  string `json:"cot_id"`
		Msg string `json:"message_id"`
	}
	err := c.call(ctx, http.MethodPost, "/open-apis/im/v1/message_cot?receive_id_type=chat_id",
		map[string]any{"receive_id": to.ChatID, "origin_message_id": to.ID}, &made)
	if err != nil {
		return nil, err
	}
	p := &progress{c: c, answer: answer, id: made.ID, msg: made.Msg, returned: map[int]bool{}}
	return p, p.send(ctx, []*larkim.MessageCot{p.event("RUN_STARTED", map[string]any{"threadId": made.Msg, "runId": made.ID})})
}

// event returns one AG-UI event as Lark takes it.
func (p *progress) event(kind string, content map[string]any) *larkim.MessageCot {
	p.clock = max(p.clock+1, time.Now().UnixMilli())
	b, _ := json.Marshal(content)
	return larkim.NewMessageCotBuilder().EventType(kind).Content(string(b)).Timestamp(strconv.FormatInt(p.clock, 10)).Build()
}

func (p *progress) send(ctx context.Context, events []*larkim.MessageCot) error {
	for len(events) > 0 {
		n := min(len(events), maxEvents)
		err := p.c.call(ctx, http.MethodPut, "/open-apis/im/v1/message_cot",
			map[string]any{"cot_id": p.id, "message_id": p.msg, "events": events[:n]}, nil)
		if err != nil {
			return err
		}
		events = events[n:]
	}
	return nil
}

// Update tells Lark what v has that the view before it did not. Once the
// run is over, it ends the display and posts the answer.
func (p *progress) Update(ctx context.Context, v chat.View) error {
	var events []*larkim.MessageCot
	add := func(kind string, content map[string]any) { events = append(events, p.event(kind, content)) }
	// Lark is told of text a piece at a time.
	write := func(kind, key, id, text string) {
		for _, piece := range split(text, maxEventBytes, maxLines) {
			if piece != "" {
				add(kind, map[string]any{key: id, "delta": piece})
			}
		}
	}
	end := func(i int) {
		switch id := strconv.Itoa(i); v.Items[i].Kind {
		case chat.Text:
			add("TEXT_MESSAGE_END", map[string]any{"messageId": id})
		case chat.Thought:
			add("REASONING_MESSAGE_END", map[string]any{"messageId": id})
			add("REASONING_END", map[string]any{"messageId": id})
		}
	}
	for i, item := range v.Items {
		id := strconv.Itoa(i)
		if i == p.told {
			if i > 0 {
				end(i - 1)
			}
			switch item.Kind {
			case chat.Text:
				add("TEXT_MESSAGE_START", map[string]any{"messageId": id, "role": "assistant"})
			case chat.Thought:
				add("REASONING_START", map[string]any{"messageId": id})
				add("REASONING_MESSAGE_START", map[string]any{"messageId": id, "role": "reasoning"})
			case chat.Tool:
				add("TOOL_CALL_START", map[string]any{"toolCallId": id, "toolCallName": item.Tool})
				write("TOOL_CALL_ARGS", "toolCallId", id, item.Text)
				add("TOOL_CALL_END", map[string]any{"toolCallId": id})
			}
			p.told, p.written = i+1, 0
		}
		switch {
		case item.Kind == chat.Tool:
			if item.Done && !p.returned[i] {
				// An event has room for the start of what the tool returned.
				result := split(cmp.Or(item.Result, "done"), maxEventBytes, maxLines)[0]
				add("TOOL_CALL_RESULT", map[string]any{"messageId": id + "r", "toolCallId": id, "content": result})
				p.returned[i] = true
			}
		case i == p.told-1 && p.written < len(item.Text):
			kind := "TEXT_MESSAGE_CONTENT"
			if item.Kind == chat.Thought {
				kind = "REASONING_MESSAGE_CONTENT"
			}
			write(kind, "messageId", id, item.Text[p.written:])
			p.written = len(item.Text)
		}
	}
	if v.State == chat.Running {
		return p.send(ctx, events)
	}
	if p.told > 0 && p.told <= len(v.Items) {
		end(p.told - 1)
	}
	reason := "done"
	if v.State == chat.Failed {
		reason = "error"
		add("RUN_ERROR", map[string]any{"message": cmp.Or(v.Note, "The run failed."), "code": "failed"})
	} else {
		add("RUN_FINISHED", map[string]any{"threadId": p.msg, "runId": p.id})
	}
	err := p.send(ctx, events)
	if err == nil {
		err = p.c.call(ctx, http.MethodPost, "/open-apis/im/v1/message_cot/complete/"+url.PathEscape(p.id)+
			"?message_id="+url.QueryEscape(p.msg)+"&reason="+reason, map[string]any{}, nil)
	}
	if err != nil {
		p.c.log.Warn("end lark's display of the agent at work", "err", err)
	}
	// The display has shown the reasoning and the tool calls.
	v.Items = textOf(v)
	return p.answer.Update(ctx, v)
}

// textOf returns the items of a view that are its answer.
func textOf(v chat.View) []chat.Item {
	var items []chat.Item
	for _, item := range v.Items {
		if item.Kind == chat.Text {
			items = append(items, item)
		}
	}
	return items
}

// call makes a request the SDK has no method for, reading the reply's data
// into out if out is not nil.
func (c *Chat) call(ctx context.Context, method, path string, body, out any) error {
	resp, err := c.api.Do(ctx, &larkcore.ApiReq{HttpMethod: method, ApiPath: path, Body: body,
		SupportedAccessTokenTypes: []larkcore.AccessTokenType{larkcore.AccessTokenTypeTenant}})
	if err != nil {
		return err
	}
	var reply struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(resp.RawBody, &reply); err != nil {
		return fmt.Errorf("%s %s: status %d", method, path, resp.StatusCode)
	}
	if reply.Code != 0 {
		return fmt.Errorf("%s %s: code %d: %s", method, path, reply.Code, reply.Msg)
	}
	if out != nil {
		return json.Unmarshal(reply.Data, out)
	}
	return nil
}
