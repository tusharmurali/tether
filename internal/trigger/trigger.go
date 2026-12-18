// Package trigger starts runs from outside the chat: an HTTP request, signed
// with a shared secret, wakes the agent in a chat with a prompt.
package trigger

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/google/uuid"
)

// Webhook is one address that requests can be sent to.
type Webhook struct {
	Name   string // the last part of its path: /webhook/<name>
	Chat   string // the ID of the chat the agent runs and answers in
	Secret []byte // signs each request's body
	Prompt string // what the agent is told; the request's body follows it
	Fresh  bool   // each run starts without the chat's history
}

// Waker runs a prompt in a chat. See session.Manager.Wake.
type Waker interface {
	Wake(id, chatID, tag, text string, fresh bool) error
}

// most is the largest request body taken.
const most = 1 << 20

// Handler serves POST /webhook/<name> for the given webhooks. A request must
// carry the HMAC-SHA256 of its body under the webhook's secret, in hex, as
// the header "X-Hub-Signature-256: sha256=<hex>": the form GitHub sends. One
// that also carries GitHub's X-GitHub-Delivery header is run once however many
// times it is delivered.
func Handler(hooks []Webhook, w Waker) http.Handler {
	byName := map[string]Webhook{}
	for _, h := range hooks {
		byName[h.Name] = h
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook/{name}", func(rw http.ResponseWriter, r *http.Request) {
		h, ok := byName[r.PathValue("name")]
		if !ok {
			http.NotFound(rw, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, most))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(rw, "the body is larger than 1 MiB", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(rw, "unreadable body", http.StatusBadRequest)
			}
			return
		}
		if !signed(body, h.Secret, r.Header.Get("X-Hub-Signature-256")) {
			http.Error(rw, "missing or wrong signature", http.StatusUnauthorized)
			return
		}
		id := r.Header.Get("X-GitHub-Delivery")
		if id == "" {
			id = uuid.NewString()
		}
		if err := w.Wake("hook-"+h.Name+"-"+id, h.Chat, "hook-"+h.Name, h.Prompt+"\n\n"+string(body), h.Fresh); err != nil {
			http.Error(rw, err.Error(), http.StatusServiceUnavailable)
			return
		}
		rw.WriteHeader(http.StatusAccepted)
	})
	return mux
}

// signed reports whether header is body's signature under secret.
func signed(body, secret []byte, header string) bool {
	given, err := hex.DecodeString(strings.TrimPrefix(header, "sha256="))
	if err != nil || !strings.HasPrefix(header, "sha256=") {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return hmac.Equal(given, mac.Sum(nil))
}
