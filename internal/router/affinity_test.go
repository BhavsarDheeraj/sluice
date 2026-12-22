package router

import (
	"strconv"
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

// convReq is a conversation that began with first and has had turns replies.
func convReq(key, system, first string, turns int) *core.Request {
	r := &core.Request{PromptCacheKey: key, Messages: []core.Message{
		{Role: "system", Parts: []core.Part{{Type: "text", Text: system}}},
		{Role: "user", Parts: []core.Part{{Type: "text", Text: first}}},
	}}
	for i := 0; i < turns; i++ {
		r.Messages = append(r.Messages,
			core.Message{Role: "assistant", Parts: []core.Part{{Type: "text", Text: "ok"}}},
			core.Message{Role: "user", Parts: []core.Part{{Type: "text", Text: "go on"}}})
	}
	return r
}

// A conversation that failed over keeps its new account while the cache there
// is warm, instead of rewriting its history on the better account that came
// back. New conversations follow priority.
func TestConversationStaysOnWarmAccount(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 100, nil)
	e.acct("anthropic", "a2", 200, nil)
	const sys = "You are a long agent prompt."
	turn := 0
	conv := func() string {
		turn++
		return e.openReq("fast", convReq("k1", sys, "fix the bug", turn-1))
	}

	if got := conv(); got != "a1" {
		t.Fatalf("first turn went to %s, want a1", got)
	}
	e.anth.queue("a1", outcome{err: &core.UpstreamError{Kind: core.ErrRateLimit, Status: 429, RetryAfter: 30 * time.Second}})
	e.clk.add(time.Second)
	if got := conv(); got != "a2" {
		t.Fatalf("rate-limited a1: went to %s, want a2", got)
	}

	// a1 is healthy again, but this conversation's cache is on a2.
	e.clk.add(time.Minute)
	for i := 0; i < 3; i++ {
		if got := conv(); got != "a2" {
			t.Fatalf("warm conversation moved to %s", got)
		}
		e.clk.add(time.Minute)
	}
	// Another conversation, same system prompt: back to the preferred account.
	if got := e.openReq("fast", convReq("k1", sys, "write the docs", 0)); got != "a1" {
		t.Fatalf("new conversation went to %s, want a1", got)
	}
	if got := conv(); got != "a2" {
		t.Fatalf("warm conversation moved to %s after another one started", got)
	}

	// A warm cache on an account that cannot serve is not followed.
	e.anth.queue("a2", outcome{err: &core.UpstreamError{Kind: core.ErrRateLimit, Status: 429, RetryAfter: 30 * time.Second}})
	e.clk.add(time.Second)
	if got := conv(); got != "a1" {
		t.Fatalf("rate-limited a2: went to %s, want a1", got)
	}

	// Once its cache has expired there is nothing to keep: priority decides.
	e.clk.add(time.Second)
	e.openReq("fast", convReq("k1", sys, "idle chat", 0))
	e.anth.queue("a1", outcome{err: &core.UpstreamError{Kind: core.ErrRateLimit, Status: 429, RetryAfter: 30 * time.Second}})
	e.clk.add(time.Second)
	if got := e.openReq("fast", convReq("k1", sys, "idle chat", 1)); got != "a2" {
		t.Fatalf("idle chat went to %s, want a2", got)
	}
	e.clk.add(affinityTTL + time.Second)
	if got := e.openReq("fast", convReq("k1", sys, "idle chat", 2)); got != "a1" {
		t.Fatalf("cold conversation went to %s, want a1", got)
	}
}

func TestAffinityIsBounded(t *testing.T) {
	now := time.Unix(1000, 0)
	m := map[string]affinityEntry{}
	for i := 0; i < affinityPruneN; i++ {
		until := now.Add(time.Minute)
		if i%2 == 0 {
			until = now.Add(-time.Second) // expired
		}
		putAffinity(m, "k"+strconv.Itoa(i), affinityEntry{acct: "a", until: until}, now)
	}
	putAffinity(m, "new", affinityEntry{acct: "b", until: now.Add(time.Minute)}, now)
	if len(m) != affinityPruneN/2+1 || m["new"].acct != "b" {
		t.Fatalf("after pruning expired: %d entries", len(m))
	}
	for i := 0; len(m) < affinityPruneN; i++ {
		m["warm"+strconv.Itoa(i)] = affinityEntry{acct: "a", until: now.Add(time.Minute)}
	}
	putAffinity(m, "newer", affinityEntry{acct: "c", until: now.Add(time.Minute)}, now)
	if len(m) > affinityPruneN*9/10+1 || m["newer"].acct != "c" {
		t.Fatalf("all warm: %d entries", len(m))
	}
}
