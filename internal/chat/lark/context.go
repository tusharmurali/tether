package lark

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	convertlib "github.com/larksuite/cli/shortcuts/im/convert_lib"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"

	"github.com/tusharmurali/tether/internal/chat"
)

// names remembers the names of senders and chats, by ID. One that is found
// is not looked up again: a name that changes is seen after a restart.
type names struct {
	mu sync.Mutex
	m  map[string]string
}

func (n *names) get(id string, lookup func() (string, error)) (string, error) {
	n.mu.Lock()
	name, ok := n.m[id]
	n.mu.Unlock()
	if ok {
		return name, nil
	}
	name, err := lookup()
	if err != nil || name == "" {
		return "", err
	}
	n.mu.Lock()
	if n.m == nil {
		n.m = map[string]string{}
	}
	n.m[id] = name
	n.mu.Unlock()
	return name, nil
}

// Detail looks up the sender's and the chat's names, the message replied to
// or the messages forwarded, and the attachments, all at once.
func (c *Chat) Detail(ctx context.Context, m chat.Message, dir string) chat.Detail {
	var d chat.Detail
	var wg sync.WaitGroup
	try := func(what string, do func() error) {
		wg.Go(func() {
			if err := do(); err != nil {
				c.log.Warn("message detail", "what", what, "id", m.ID, "err", err)
			}
		})
	}
	if m.SenderID != "" && !m.FromBot {
		try("sender", func() (err error) {
			d.Sender, err = c.names.get(m.SenderID, func() (string, error) {
				items, err := c.fetch(ctx, m.ID)
				if err != nil || len(items) == 0 || items[0].Sender == nil {
					return "", err
				}
				return larkcore.StringValue(items[0].Sender.SenderName), nil
			})
			return err
		})
	}
	if !m.Direct {
		try("chat", func() (err error) {
			d.Chat, err = c.names.get(m.ChatID, func() (string, error) {
				resp, err := c.api.Im.Chat.Get(ctx, larkim.NewGetChatReqBuilder().ChatId(m.ChatID).Build())
				if err != nil {
					return "", err
				}
				if !resp.Success() {
					return "", fmt.Errorf("code %d: %s", resp.Code, resp.Msg)
				}
				return larkcore.StringValue(resp.Data.Name), nil
			})
			return err
		})
	}
	if len(m.Files) > 0 {
		try("attachments", func() (err error) {
			d.Files, err = c.save(ctx, m.ID, m.Files, dir)
			return err
		})
	}
	if m.ReplyTo != "" {
		try("message replied to", func() error {
			items, err := c.fetch(ctx, m.ReplyTo)
			if err != nil || len(items) == 0 {
				return err
			}
			q, files := c.quote(items[0])
			quotes, theirs := c.carried(items)
			q.Text += lines(quotes)
			q.Files, err = c.save(ctx, m.ReplyTo, slices.Concat(files, slices.Concat(theirs...)), dir)
			d.ReplyTo = &q
			return err
		})
	}
	if m.Forwarded {
		try("forwarded messages", func() error {
			items, err := c.fetch(ctx, m.ID)
			if err != nil {
				return err
			}
			quotes, theirs := c.carried(items)
			for i := range quotes {
				if quotes[i].Files, err = c.save(ctx, m.ID, theirs[i], dir); err != nil {
					break
				}
			}
			d.Forwarded = quotes
			return err
		})
	}
	wg.Wait()
	return d
}

// History returns the latest messages of a chat or thread.
func (c *Chat) History(ctx context.Context, chatID, threadID string, n int) ([]chat.Quote, error) {
	req := larkim.NewListMessageReqBuilder().ContainerIdType("chat").ContainerId(chatID)
	if threadID != "" {
		req = req.ContainerIdType("thread").ContainerId(threadID)
	}
	resp, err := c.api.Im.Message.List(ctx, req.SortType("ByCreateTimeDesc").PageSize(n).WithSenderName(true).CardMsgContentType(asSent).Build())
	if err != nil {
		return nil, err
	}
	if !resp.Success() {
		return nil, fmt.Errorf("list messages: code %d: %s", resp.Code, resp.Msg)
	}
	var quotes []chat.Quote
	for _, item := range resp.Data.Items {
		q, _ := c.quote(item)
		if larkcore.StringValue(item.MsgType) == "merge_forward" {
			items, err := c.fetch(ctx, larkcore.StringValue(item.MessageId))
			if err != nil {
				return nil, err
			}
			carried, _ := c.carried(items)
			q.Text = lines(carried)
		}
		quotes = append(quotes, q)
	}
	slices.Reverse(quotes)
	return quotes, nil
}

// asSent has Lark return a card as the JSON its sender wrote. What it returns
// otherwise leaves out the text of the cards most bots send now.
const asSent = "user_card_content"

// fetch returns a message and, if it forwards others, those after it.
func (c *Chat) fetch(ctx context.Context, id string) ([]*larkim.Message, error) {
	resp, err := c.api.Im.Message.Get(ctx, larkim.NewGetMessageReqBuilder().MessageId(id).WithSenderName(true).CardMsgContentType(asSent).Build())
	if err != nil {
		return nil, err
	}
	if !resp.Success() {
		return nil, fmt.Errorf("get message: code %d: %s", resp.Code, resp.Msg)
	}
	return resp.Data.Items, nil
}

// carried converts the messages a forwarded message carries, which Lark
// returns after it, and the attachments of each, unfetched. Lark gives those
// out by the ID of the message that carries them, not by their own.
func (c *Chat) carried(items []*larkim.Message) ([]chat.Quote, [][]chat.File) {
	var quotes []chat.Quote
	var files [][]chat.File
	for _, item := range items {
		if larkcore.StringValue(item.UpperMessageId) == "" {
			continue // the message that carries the rest
		}
		q, theirs := c.quote(item)
		quotes, files = append(quotes, q), append(files, theirs)
	}
	return quotes, files
}

// lines writes messages one to a line, each after its sender, as the text of
// the message that forwards them.
func lines(quotes []chat.Quote) string {
	var b strings.Builder
	for _, q := range quotes {
		b.WriteString(q.Sender + ": " + q.Text + "\n")
	}
	return strings.TrimSpace(b.String())
}

// quote converts a message read back from Lark. Its attachments are
// returned unfetched.
func (c *Chat) quote(item *larkim.Message) (chat.Quote, []chat.File) {
	q := chat.Quote{ID: larkcore.StringValue(item.MessageId)}
	if ms, err := strconv.ParseInt(larkcore.StringValue(item.CreateTime), 10, 64); err == nil {
		q.At = time.UnixMilli(ms)
	}
	if item.Sender != nil {
		q.Sender = larkcore.StringValue(item.Sender.SenderName)
		if q.Sender == "" && larkcore.StringValue(item.Sender.SenderType) == "app" {
			q.Sender = "a bot"
			if larkcore.StringValue(item.Sender.Id) == c.opts.AppID {
				q.Sender = "you"
			}
		}
	}
	if item.Deleted != nil && *item.Deleted {
		q.Text = "[deleted]"
		return q, nil
	}
	var raw string
	if item.Body != nil {
		raw = larkcore.StringValue(item.Body.Content)
	}
	if larkcore.StringValue(item.MsgType) == "interactive" && raw != "" {
		// A card reads as its text, through Lark's own converter.
		q.Text = convertlib.ConvertBodyContent("interactive", &convertlib.ConvertContext{RawContent: raw})
		return q, nil
	}
	body, ok := read(larkcore.StringValue(item.MsgType), raw)
	if !ok {
		q.Text = "[" + larkcore.StringValue(item.MsgType) + "]"
		return q, nil
	}
	names := map[string]string{}
	for _, mention := range item.Mentions {
		names[larkcore.StringValue(mention.Key)] = "@" + larkcore.StringValue(mention.Name)
	}
	q.Text = strings.TrimSpace(named(body.text, names))
	return q, body.files
}

// save downloads a message's attachments into dir/<message ID>.
func (c *Chat) save(ctx context.Context, id string, files []chat.File, dir string) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	dir = filepath.Join(dir, filepath.Base(id))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	var paths []string
	for _, f := range files {
		resp, err := c.api.Im.MessageResource.Get(ctx, larkim.NewGetMessageResourceReqBuilder().
			MessageId(id).FileKey(f.Key).Type(f.Kind).Build())
		if err != nil {
			return paths, err
		}
		if !resp.Success() {
			return paths, fmt.Errorf("download %s: code %d: %s", f.Key, resp.Code, resp.Msg)
		}
		name := f.Name
		if name == "" {
			name = resp.FileName
		}
		if name == "" {
			name = f.Key
		}
		path := filepath.Join(dir, filepath.Base(name))
		if err := resp.WriteFile(path); err != nil {
			return paths, err
		}
		paths = append(paths, path)
	}
	return paths, nil
}
