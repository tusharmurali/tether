// Package lark connects the bridge to Lark (Feishu) as one bot, over the
// platform's WebSocket long connection.
package lark

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	sdk "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"github.com/tusharmurali/tether/internal/chat"
)

// Options identifies the bot.
type Options struct {
	AppID     string
	AppSecret string
	Domain    string // API base URL; empty means Feishu's
	Icons     Icons
}

// Icons are the paths of images to show in place of Lark's icons on a
// reply's steps. An empty one leaves Lark's icon.
type Icons struct {
	Done, Running, Failed string // a call returned, has not yet, failed
}

// Chat is a Lark bot.
type Chat struct {
	opts   Options
	api    *sdk.Client
	log    *slog.Logger
	botID  string // the bot's open_id, for spotting mentions of it
	images images
	names  names
}

// New prepares a connection and looks up the bot's own identity.
func New(ctx context.Context, opts Options, log *slog.Logger) (*Chat, error) {
	if opts.Domain == "" {
		opts.Domain = sdk.FeishuBaseUrl
	}
	c := &Chat{opts: opts, log: log, api: sdk.NewClient(opts.AppID, opts.AppSecret,
		sdk.WithOpenBaseUrl(opts.Domain), sdk.WithLogLevel(larkcore.LogLevelError))}

	resp, err := c.api.Get(ctx, "/open-apis/bot/v3/info", nil, larkcore.AccessTokenTypeTenant)
	if err != nil {
		return nil, fmt.Errorf("look up bot: %w", err)
	}
	var info struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Bot  struct {
			OpenID string `json:"open_id"`
		} `json:"bot"`
	}
	if err := json.Unmarshal(resp.RawBody, &info); err != nil {
		return nil, fmt.Errorf("look up bot: %w", err)
	}
	if info.Code != 0 || info.Bot.OpenID == "" {
		return nil, fmt.Errorf("look up bot: code %d: %s", info.Code, info.Msg)
	}
	c.botID = info.Bot.OpenID
	for _, icon := range []struct {
		path string
		key  *string
	}{{opts.Icons.Done, &c.images.done}, {opts.Icons.Running, &c.images.running}, {opts.Icons.Failed, &c.images.failed}} {
		if icon.path == "" {
			continue
		}
		f, err := os.Open(icon.path)
		if err != nil {
			return nil, fmt.Errorf("icon: %w", err)
		}
		*icon.key, err = c.upload(ctx, f)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("icon %s: %w", icon.path, err)
		}
	}
	return c, nil
}

// upload gives Lark an image and returns the key Lark shows it by.
func (c *Chat) upload(ctx context.Context, image io.Reader) (string, error) {
	resp, err := c.api.Im.Image.Create(ctx, larkim.NewCreateImageReqBuilder().
		Body(larkim.NewCreateImageReqBodyBuilder().ImageType("message").Image(image).Build()).Build())
	if err != nil {
		return "", err
	}
	if !resp.Success() {
		return "", fmt.Errorf("upload image: code %d: %s", resp.Code, resp.Msg)
	}
	return larkcore.StringValue(resp.Data.ImageKey), nil
}

// Receive holds the long connection open and reconnects as needed.
func (c *Chat) Receive(ctx context.Context, handle func(chat.Message) string) error {
	events := dispatcher.NewEventDispatcher("", "").OnP2MessageReceiveV1(
		func(_ context.Context, ev *larkim.P2MessageReceiveV1) error {
			// Lark redelivers an event that is not acknowledged within seconds,
			// which is why handle must only queue the message and return.
			if m, ok := c.message(ev); ok {
				handle(m)
			}
			return nil
		}).OnP2CardActionTrigger(
		func(_ context.Context, ev *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
			return answered(ev, handle), nil
		})
	ws := larkws.NewClient(c.opts.AppID, c.opts.AppSecret, larkws.WithEventHandler(events),
		larkws.WithDomain(c.opts.Domain), larkws.WithLogLevel(larkcore.LogLevelError))
	err := ws.Start(ctx)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (c *Chat) Reply(ctx context.Context, to chat.Message, v chat.View) (chat.Reply, error) {
	r := &reply{c: c, send: func(content string) error { return c.post(ctx, to, "interactive", content) }}
	return r, r.Update(ctx, v)
}

// post sends a message as a reply to another.
func (c *Chat) post(ctx context.Context, to chat.Message, msgType, content string) error {
	start := time.Now()
	resp, err := c.api.Im.Message.Reply(ctx, larkim.NewReplyMessageReqBuilder().MessageId(to.ID).
		Body(larkim.NewReplyMessageReqBodyBuilder().MsgType(msgType).Content(content).Build()).Build())
	if err != nil {
		return err
	}
	if !resp.Success() {
		return fmt.Errorf("reply: code %d: %s", resp.Code, resp.Msg)
	}
	c.log.Info("message posted", append([]any{"type", msgType, "took", time.Since(start)}, served(resp.ApiResp)...)...)
	return nil
}

// served is what Lark says of how it served a call, for the log: where its
// own time went, and the ID its support traces the call by.
func served(resp *larkcore.ApiResp) []any {
	if resp == nil {
		return nil
	}
	return []any{"lark", resp.Header.Get("Server-Timing"), "logid", resp.RequestId()}
}

// fileTypes are the kinds of file Lark knows, by extension. The rest are
// uploaded as a stream of bytes.
var fileTypes = map[string]string{
	".pdf": larkim.CreateFileFileTypePdf,
	".doc": larkim.CreateFileFileTypeDoc, ".docx": larkim.CreateFileFileTypeDoc,
	".xls": larkim.CreateFileFileTypeXls, ".xlsx": larkim.CreateFileFileTypeXls,
	".ppt": larkim.CreateFileFileTypePpt, ".pptx": larkim.CreateFileFileTypePpt,
}

// Attach uploads the file and posts it: as an image if it is one, so that
// the chat shows it, and as a file otherwise.
func (c *Chat) Attach(ctx context.Context, to chat.Message, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	head := make([]byte, 512) // what DetectContentType reads
	n, _ := io.ReadFull(f, head)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if strings.HasPrefix(http.DetectContentType(head[:n]), "image/") {
		key, err := c.upload(ctx, f)
		if err != nil {
			return err
		}
		content, _ := json.Marshal(map[string]string{"image_key": key})
		return c.post(ctx, to, "image", string(content))
	}
	resp, err := c.api.Im.File.Create(ctx, larkim.NewCreateFileReqBuilder().
		Body(larkim.NewCreateFileReqBodyBuilder().FileType(cmp.Or(fileTypes[strings.ToLower(filepath.Ext(path))], larkim.CreateFileFileTypeStream)).
			FileName(filepath.Base(path)).File(f).Build()).Build())
	if err != nil {
		return err
	}
	if !resp.Success() {
		return fmt.Errorf("upload file: code %d: %s", resp.Code, resp.Msg)
	}
	content, _ := json.Marshal(map[string]string{"file_key": larkcore.StringValue(resp.Data.FileKey)})
	return c.post(ctx, to, "file", string(content))
}

func (c *Chat) React(ctx context.Context, id, emoji string) (func(context.Context) error, error) {
	resp, err := c.api.Im.MessageReaction.Create(ctx, larkim.NewCreateMessageReactionReqBuilder().MessageId(id).
		Body(larkim.NewCreateMessageReactionReqBodyBuilder().
			ReactionType(larkim.NewEmojiBuilder().EmojiType(emoji).Build()).Build()).Build())
	if err != nil {
		return nil, err
	}
	if !resp.Success() {
		return nil, fmt.Errorf("react: code %d: %s", resp.Code, resp.Msg)
	}
	reaction := *resp.Data.ReactionId
	return func(ctx context.Context) error {
		resp, err := c.api.Im.MessageReaction.Delete(ctx, larkim.NewDeleteMessageReactionReqBuilder().
			MessageId(id).ReactionId(reaction).Build())
		if err != nil {
			return err
		}
		if !resp.Success() {
			return fmt.Errorf("remove reaction: code %d: %s", resp.Code, resp.Msg)
		}
		return nil
	}, nil
}

// answered passes on the press of one of a card's buttons, and answers it
// with what handle says of it, which Lark shows to whoever pressed.
func answered(ev *callback.CardActionTriggerEvent, handle func(chat.Message) string) *callback.CardActionTriggerResponse {
	resp := &callback.CardActionTriggerResponse{}
	if m, ok := pressed(ev); ok {
		if said := handle(m); said != "" {
			resp.Toast = &callback.Toast{Type: "info", Content: said}
		}
	}
	return resp
}

// pressed converts the press of one of a card's buttons.
func pressed(ev *callback.CardActionTriggerEvent) (chat.Message, bool) {
	if ev.Event == nil || ev.Event.Action == nil || ev.Event.Operator == nil || ev.Event.Context == nil {
		return chat.Message{}, false
	}
	m := chat.Message{
		ID:       ev.Event.Context.OpenMessageID,
		ChatID:   ev.Event.Context.OpenChatID,
		SenderID: ev.Event.Operator.OpenID,
	}
	value := ev.Event.Action.Value
	m.Stop, _ = value["stop"].(string)
	m.Answer, _ = value["ask"].(string)
	m.Allow, _ = value["allow"].(bool)
	return m, m.Stop != "" || m.Answer != ""
}

// message converts a Lark event. It reports false for message types the
// bridge does not read yet.
func (c *Chat) message(ev *larkim.P2MessageReceiveV1) (chat.Message, bool) {
	if ev.Event == nil || ev.Event.Message == nil || ev.Event.Sender == nil {
		return chat.Message{}, false
	}
	in := ev.Event.Message
	m := chat.Message{
		ID:       larkcore.StringValue(in.MessageId),
		ChatID:   larkcore.StringValue(in.ChatId),
		ThreadID: larkcore.StringValue(in.ThreadId),
		Direct:   larkcore.StringValue(in.ChatType) == "p2p",
		FromBot:  larkcore.StringValue(ev.Event.Sender.SenderType) != "user",
	}
	if id := ev.Event.Sender.SenderId; id != nil {
		m.SenderID = larkcore.StringValue(id.OpenId)
	}
	if ms, err := strconv.ParseInt(larkcore.StringValue(in.CreateTime), 10, 64); err == nil {
		m.At = time.UnixMilli(ms)
	}
	body, ok := read(larkcore.StringValue(in.MessageType), larkcore.StringValue(in.Content))
	text := body.text
	m.ReplyTo, m.Forwarded, m.Files = larkcore.StringValue(in.ParentId), body.forwarded, body.files
	if !ok {
		c.log.Debug("unread message type", "type", larkcore.StringValue(in.MessageType), "id", m.ID)
		return chat.Message{}, false
	}
	// Text carries each mention as a placeholder key. The bot's own is dropped
	// and the rest become names.
	names := map[string]string{}
	for _, mention := range in.Mentions {
		names[larkcore.StringValue(mention.Key)] = "@" + larkcore.StringValue(mention.Name)
		if mention.Id != nil && larkcore.StringValue(mention.Id.OpenId) == c.botID {
			m.Mentioned, names[larkcore.StringValue(mention.Key)] = true, ""
		}
	}
	m.Text = strings.TrimSpace(named(text, names))
	return m, true
}

// named puts names in the place of a text's mention keys, the longest key
// first: "@_user_1" is the start of "@_user_10".
func named(text string, names map[string]string) string {
	var pairs []string
	for _, key := range slices.SortedFunc(maps.Keys(names), func(a, b string) int { return len(b) - len(a) }) {
		pairs = append(pairs, key, names[key])
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

// content is what a message holds.
type content struct {
	text      string
	files     []chat.File
	forwarded bool // it carries other messages; text is then empty
}

// read takes a message's content apart. It reports false for the kinds of
// message the bridge does not read, such as stickers and cards.
func read(msgType, raw string) (content, bool) {
	var body struct {
		Text     string `json:"text"`
		ImageKey string `json:"image_key"`
		FileKey  string `json:"file_key"`
		FileName string `json:"file_name"`
		Title    string `json:"title"`
		Content  [][]struct {
			Tag      string `json:"tag"`
			Text     string `json:"text"`
			Href     string `json:"href"`
			UserID   string `json:"user_id"`
			ImageKey string `json:"image_key"`
			FileKey  string `json:"file_key"`
		} `json:"content"`
	}
	if msgType != "merge_forward" && json.Unmarshal([]byte(raw), &body) != nil {
		return content{}, false
	}
	switch msgType {
	case "text":
		return content{text: body.Text}, true
	case "image":
		return content{files: []chat.File{{Key: body.ImageKey, Kind: "image"}}}, true
	case "file", "audio", "media":
		return content{files: []chat.File{{Key: body.FileKey, Name: body.FileName, Kind: "file"}}}, true
	case "merge_forward":
		return content{forwarded: true}, true
	case "post":
		var c content
		var b strings.Builder
		if body.Title != "" {
			b.WriteString(body.Title + "\n")
		}
		for _, line := range body.Content {
			for _, node := range line {
				switch node.Tag {
				case "at":
					b.WriteString(node.UserID) // a mention key, resolved by the caller
				case "a":
					b.WriteString("[" + node.Text + "](" + node.Href + ")")
				case "img":
					c.files = append(c.files, chat.File{Key: node.ImageKey, Kind: "image"})
				case "media":
					c.files = append(c.files, chat.File{Key: node.FileKey, Kind: "file"})
				default:
					b.WriteString(node.Text)
				}
			}
			b.WriteString("\n")
		}
		c.text = b.String()
		return c, true
	}
	return content{}, false
}
