package lark

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	sdk "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"

	"github.com/tusharmurali/tether/internal/chat"
)

// A message read back from Lark, as its API lists one.
func item(id, upper, sender, kind, content string) string {
	return fmt.Sprintf(`{"message_id":%q,"upper_message_id":%q,"create_time":"1766000000000","msg_type":%q,`+
		`"sender":{"id":"ou_1","sender_type":"user","sender_name":%q},"body":{"content":%q}}`, id, upper, kind, sender, content)
}

func TestDetailAndHistory(t *testing.T) {
	var lookups atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /open-apis/auth/v3/tenant_access_token/internal", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"tenant_access_token":"t","expire":7200}`)
	})
	mux.HandleFunc("GET /open-apis/im/v1/chats/oc_1", func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":0,"data":{"name":"Ops"}}`)
	})
	mux.HandleFunc("GET /open-apis/im/v1/messages/{id}", func(w http.ResponseWriter, r *http.Request) {
		items := map[string]string{
			"om_new": item("om_new", "", "Ana", "merge_forward", "Merged and Forwarded Message") + "," +
				item("om_f1", "om_new", "Ben", "text", `{"text":"first"}`) + "," +
				item("om_f2", "om_new", "Cy", "image", `{"image_key":"img_9"}`),
			"om_old": item("om_old", "", "Ben", "file", `{"file_key":"file_7","file_name":"notes.txt"}`),
		}[r.PathValue("id")]
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"data":{"items":[%s]}}`, items)
	})
	mux.HandleFunc("GET /open-apis/im/v1/messages/{id}/resources/{key}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		fmt.Fprintf(w, "bytes of %s in %s", r.PathValue("key"), r.PathValue("id"))
	})
	mux.HandleFunc("GET /open-apis/im/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); q.Get("container_id_type") != "thread" || q.Get("container_id") != "omt_1" || q.Get("page_size") != "2" {
			t.Errorf("history asked for %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"code":0,"data":{"items":[%s,%s]}}`,
			item("om_b", "", "Ben", "text", `{"text":"newer"}`), item("om_new", "", "Ana", "merge_forward", "Merged and Forwarded Message"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := &Chat{log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		api: sdk.NewClient("app", "secret", sdk.WithOpenBaseUrl(srv.URL), sdk.WithLogLevel(larkcore.LogLevelError))}
	ctx, dir := context.Background(), t.TempDir()

	// A forwarded message in a group, sent as a reply, with a file of its own.
	m := chat.Message{ID: "om_new", ChatID: "oc_1", SenderID: "ou_1", ReplyTo: "om_old", Forwarded: true,
		Files: []chat.File{{Key: "img_1", Kind: "image"}}}
	d := c.Detail(ctx, m, dir)
	if d.Sender != "Ana" || d.Chat != "Ops" {
		t.Errorf("sender %q in chat %q", d.Sender, d.Chat)
	}
	own := filepath.Join(dir, "om_new", "img_1")
	if len(d.Files) != 1 || d.Files[0] != own {
		t.Errorf("its files = %q", d.Files)
	}
	if b, _ := os.ReadFile(own); string(b) != "bytes of img_1 in om_new" {
		t.Errorf("its file holds %q", b)
	}
	quoted := filepath.Join(dir, "om_old", "notes.txt")
	if q := d.ReplyTo; q == nil || q.Sender != "Ben" || len(q.Files) != 1 || q.Files[0] != quoted {
		t.Errorf("the message replied to = %+v", q)
	}
	if b, _ := os.ReadFile(quoted); string(b) != "bytes of file_7 in om_old" {
		t.Errorf("the quoted file holds %q", b)
	}
	// The carrier is left out, and a forwarded attachment is fetched by the
	// carrier's ID, the only one Lark gives it out by.
	carried := filepath.Join(dir, "om_new", "img_9")
	if f := d.Forwarded; len(f) != 2 || f[0].Sender != "Ben" || f[0].Text != "first" || len(f[0].Files) != 0 ||
		f[1].Sender != "Cy" || len(f[1].Files) != 1 || f[1].Files[0] != carried {
		t.Errorf("forwarded = %+v", f)
	}
	if b, _ := os.ReadFile(carried); string(b) != "bytes of img_9 in om_new" {
		t.Errorf("the forwarded file holds %q", b)
	}

	// A reply to a forwarded message quotes what that message carries.
	if q := c.Detail(ctx, chat.Message{ID: "om_r", ReplyTo: "om_new", Direct: true}, dir).ReplyTo; q == nil ||
		q.Sender != "Ana" || q.Text != "Ben: first\nCy:" || len(q.Files) != 1 || q.Files[0] != carried {
		t.Errorf("the forwarded message replied to = %+v", q)
	}

	// Names are looked up once.
	c.Detail(ctx, chat.Message{ID: "om_new", ChatID: "oc_1", SenderID: "ou_1"}, dir)
	if n := lookups.Load(); n != 1 {
		t.Errorf("the chat's name was looked up %d times", n)
	}
	// A direct chat has no name to look up, and a bot's message no sender.
	if d := c.Detail(ctx, chat.Message{ID: "om_x", ChatID: "oc_2", SenderID: "cli_1", FromBot: true, Direct: true}, dir); d.Sender != "" || d.Chat != "" {
		t.Errorf("a bot's direct message = %+v", d)
	}

	// History comes back oldest first, a forwarded message as what it carries.
	h, err := c.History(ctx, "oc_1", "omt_1", 2)
	if err != nil || len(h) != 2 || h[0].Text != "Ben: first\nCy:" || h[0].Sender != "Ana" || h[1].Text != "newer" || h[0].At.IsZero() {
		t.Errorf("history = %+v, %v", h, err)
	}
}
