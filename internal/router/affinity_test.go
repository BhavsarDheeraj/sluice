package router

import (
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

func (e *env) openReq(model string, req *core.Request) string {
	e.t.Helper()
	s, _, err := e.r.Open(bg, e.route(model), req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer s.Close()
	ev, err := s.Next()
	if err != nil {
		e.t.Fatalf("Next: %v", err)
	}
	return ev.Text
}

func sysReq(key, system string) *core.Request {
	return &core.Request{PromptCacheKey: key, Messages: []core.Message{
		{Role: "system", Parts: []core.Part{{Type: "text", Text: system}}},
		{Role: "user", Parts: []core.Part{{Type: "text", Text: "hi"}}},
	}}
}

func TestPromptCacheAffinity(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 100, nil)
	e.acct("anthropic", "a2", 100, nil)
	e.acct("anthropic", "a3", 200, nil)
	step := func() { e.clk.add(time.Second) }

	// The same prefix keeps going back to the account that cached it,
	// even though LRU alone would alternate.
	first := e.openReq("fast", sysReq("k1", "You are a long agent prompt."))
	for i := 0; i < 3; i++ {
		step()
		if got := e.openReq("fast", sysReq("k1", "You are a long agent prompt.")); got != first {
			t.Fatalf("turn %d went to %s, want %s", i, got, first)
		}
	}
	// A different system prompt (or app key) is a different cache: LRU spreads it.
	step()
	if got := e.openReq("fast", sysReq("k1", "Another prompt.")); got == first {
		t.Fatalf("new prefix stuck to %s", got)
	}
	step()
	e.openReq("fast", sysReq("k1", "You are a long agent prompt.")) // back on first
	step()
	if got := e.openReq("fast", sysReq("k2", "You are a long agent prompt.")); got == first {
		t.Fatalf("other cache key stuck to %s", got)
	}
	// No cache key (internal callers): plain LRU.
	step()
	a, _, _ := e.open("fast")
	step()
	b, _, _ := e.open("fast")
	if a == b {
		t.Fatalf("no-key requests did not spread: %s %s", a, b)
	}

	// Once the cache would have expired, the affinity is gone too.
	e.clk.add(affinityTTL + time.Second)
	e.openReq("fast", sysReq("k1", "You are a long agent prompt."))

	// A rate-limited cached account is left for a healthy one; never a worse priority.
	step()
	warm := e.openReq("fast", sysReq("k3", "Prompt three."))
	other := map[string]string{"a1": "a2", "a2": "a1"}[warm]
	e.anth.queue(warm, outcome{err: &core.UpstreamError{Kind: core.ErrRateLimit, Status: 429, RetryAfter: time.Minute}})
	step()
	if got := e.openReq("fast", sysReq("k3", "Prompt three.")); got != other {
		t.Fatalf("rate-limited warm account: got %s, want %s", got, other)
	}
	// It now sticks to the account that served it.
	step()
	if got := e.openReq("fast", sysReq("k3", "Prompt three.")); got != other {
		t.Fatalf("after failover: got %s, want %s", got, other)
	}
}
