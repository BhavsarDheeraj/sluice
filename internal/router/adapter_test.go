package router

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/anthropic"
	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// A real Anthropic adapter against an upstream that starts at once, then
// thinks (pinging) for longer than FirstByteTimeout before writing text: the
// request must succeed on the first account instead of timing out.
func TestThinkingUpstreamIsNotTimedOut(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/event-stream")
		fl := w.(http.Flusher)
		io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":7}}}\n\n"+
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\"}}\n\n")
		fl.Flush()
		for range 15 {
			time.Sleep(20 * time.Millisecond)
			io.WriteString(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
			fl.Flush()
		}
		io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"done\"}}\n\n"+
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()

	e := newEnv(t, Options{})
	provider, name, key, base := "anthropic", "thinker", "sk-ant", srv.URL
	a, err := e.st.CreateAccount(bg, store.AccountInput{Provider: &provider, Name: &name, APIKey: &key, BaseURL: &base})
	if err != nil {
		t.Fatal(err)
	}
	r := New(e.st, map[string]core.Provider{"anthropic": anthropic.New(srv.Client())}, Options{FirstByteTimeout: 100 * time.Millisecond})
	s, res, err := r.Open(bg, e.route("fast"), &core.Request{Messages: []core.Message{{Role: "user", Parts: []core.Part{{Type: "text", Text: "hi"}}}}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()
	if res.AccountID != a.ID || res.Attempts != 1 {
		t.Fatalf("result %+v", res)
	}
	if ev, err := s.Next(); err != nil || ev.Text != "done" {
		t.Fatalf("Next: %+v %v", ev, err)
	}
	if u := s.(core.PartialUsager).PartialUsage(); u == nil || u.InputTokens != 7 {
		t.Fatalf("partial usage through the router wrapper = %+v", u)
	}
}
