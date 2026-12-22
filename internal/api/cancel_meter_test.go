package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	tu "github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

// A client that hangs up while the model is still thinking (Open has not returned).
func TestCancelDuringThinkingIsMetered(t *testing.T) {
	for _, stream := range []bool{false, true} {
		e := newEnv(t)
		e.srv.ping = 30 * time.Millisecond
		sc := tu.Text("a", "b").WithUsage(tu.Usage{InputTokens: 200000, OutputTokens: 30000})
		sc.Thinking = "long thoughts"
		sc.ChunkDelay = 2 * time.Second
		e.up.Enqueue(tu.Anthropic, sc)
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		resp, err := e.req(ctx, http.MethodPost, "/v1/chat/completions", chatReq(map[string]any{"stream": stream}))
		if err == nil {
			buf := make([]byte, 1<<16)
			for {
				if _, err := resp.Body.Read(buf); err != nil {
					break
				}
			}
			resp.Body.Close()
		}
		cancel()
		e.waitIdle()
		rows := e.events()
		if len(rows) != 1 {
			t.Fatalf("rows %d", len(rows))
		}
		r := rows[0]
		t.Logf("stream=%v status=%d input=%v cost=%v", stream, r.Status, r.InputTokens, r.CostMicros)
		if r.InputTokens == nil || r.CostMicros == nil || *r.CostMicros == 0 {
			t.Errorf("stream=%v: cancelled-while-thinking request recorded free (upstream already billed 200k input)", stream)
		}
	}
}
