package trigger

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type waker struct {
	ids   []string
	calls []string
	err   error
}

func (w *waker) Wake(id, chatID, tag, text string, fresh bool) error {
	if !strings.HasPrefix(id, "hook-alerts-") {
		return errors.New("bad id " + id)
	}
	w.ids = append(w.ids, id)
	w.calls = append(w.calls, chatID+"|"+tag+"|"+text)
	return w.err
}

func sign(body, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestHandler(t *testing.T) {
	w := &waker{}
	h := Handler([]Webhook{{Name: "alerts", Chat: "oc_1", Secret: []byte("s3cret"), Prompt: "An alert:", Fresh: true}}, w)
	post := func(path, body, signature string) int {
		r := httptest.NewRequest("POST", path, bytes.NewBufferString(body))
		if signature != "" {
			r.Header.Set("X-Hub-Signature-256", signature)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}

	for name, c := range map[string]struct {
		path, body, signature string
		want                  int
	}{
		"signed":             {"/webhook/alerts", "disk full", sign("disk full", "s3cret"), http.StatusAccepted},
		"unsigned":           {"/webhook/alerts", "disk full", "", http.StatusUnauthorized},
		"wrong secret":       {"/webhook/alerts", "disk full", sign("disk full", "other"), http.StatusUnauthorized},
		"another body":       {"/webhook/alerts", "disk fine", sign("disk full", "s3cret"), http.StatusUnauthorized},
		"no sha256= prefix":  {"/webhook/alerts", "disk full", strings.TrimPrefix(sign("disk full", "s3cret"), "sha256="), http.StatusUnauthorized},
		"unknown webhook":    {"/webhook/nope", "x", sign("x", "s3cret"), http.StatusNotFound},
		"too large":          {"/webhook/alerts", strings.Repeat("x", most+1), "sha256=00", http.StatusRequestEntityTooLarge},
		"somewhere else":     {"/", "x", sign("x", "s3cret"), http.StatusNotFound},
		"empty secret guess": {"/webhook/alerts", "disk full", sign("disk full", ""), http.StatusUnauthorized},
	} {
		if got := post(c.path, c.body, c.signature); got != c.want {
			t.Errorf("%s: status %d, want %d", name, got, c.want)
		}
	}
	if len(w.calls) != 1 || w.calls[0] != "oc_1|hook-alerts|An alert:\n\ndisk full" {
		t.Errorf("the agent was woken with %q; want once, by the signed request", w.calls)
	}

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/webhook/alerts", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: status %d", rec.Code)
	}

	// A delivery GitHub repeats keeps its ID; any other request gets its own.
	for _, delivery := range []string{"d1", "d1", "", ""} {
		r := httptest.NewRequest("POST", "/webhook/alerts", bytes.NewBufferString("x"))
		r.Header.Set("X-Hub-Signature-256", sign("x", "s3cret"))
		if delivery != "" {
			r.Header.Set("X-GitHub-Delivery", delivery)
		}
		h.ServeHTTP(httptest.NewRecorder(), r)
	}
	if ids := w.ids[1:]; len(ids) != 4 || ids[0] != "hook-alerts-d1" || ids[1] != ids[0] || ids[2] == ids[3] {
		t.Errorf("event IDs = %q", ids)
	}

	w.err = errors.New("the store is closed")
	if got := post("/webhook/alerts", "x", sign("x", "s3cret")); got != http.StatusServiceUnavailable {
		t.Errorf("while stopping: status %d", got)
	}
}
