package router

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

func TestResolve(t *testing.T) {
	e := newEnv(t, Options{})
	app := func(allowed ...string) store.App {
		return store.App{ID: "app", DefaultModel: "best", AllowedModels: append([]string{}, allowed...)}
	}
	anth := func(m string) []core.Target { return []core.Target{{Provider: "anthropic", Model: m}} }
	best := []core.Target{tg("anthropic", "claude-opus-5-5"), tg("openai", "gpt-6.2-sol")}
	cases := []struct {
		name   string
		id     *store.Identity
		model  string
		alias  string
		kind   string
		target []core.Target
		status int
		code   string
	}{
		{"default", &store.Identity{App: app()}, "default", "best", KindChat, best, 0, ""},
		{"empty is default", &store.Identity{App: app()}, "", "best", KindChat, best, 0, ""},
		{"alias", &store.Identity{App: app()}, "fast", "fast", KindChat, []core.Target{tg("anthropic", "claude-haiku-5-5"), tg("openai", "gpt-6-luna")}, 0, ""},
		{"lowercase fallback", &store.Identity{App: app()}, "BEST", "best", KindChat, best, 0, ""},
		{"embedding alias", &store.Identity{App: app()}, "embed", "embed", KindEmbedding, []core.Target{tg("openai", "text-embedding-3-small")}, 0, ""},
		{"unknown", &store.Identity{App: app()}, "gpt-4o", "", "", nil, 404, "model_not_found"},
		{"unknown provider ref", &store.Identity{App: app("google/*")}, "google/gemini", "", "", nil, 404, "model_not_found"},
		{"alias allowed by app list", &store.Identity{App: app("fast")}, "fast", "fast", KindChat, nil, 0, ""},
		{"alias not in app list", &store.Identity{App: app("fast")}, "best", "", "", nil, 403, "model_not_allowed"},
		{"default not in app list", &store.Identity{App: app("fast")}, "default", "", "", nil, 403, "model_not_allowed"},
		{"key list overrides app", &store.Identity{App: app("fast"), Key: store.APIKey{AllowedModels: []string{"best"}}}, "best", "best", KindChat, best, 0, ""},
		{"key list denies", &store.Identity{App: app(), Key: store.APIKey{AllowedModels: []string{"fast"}}}, "best", "", "", nil, 403, "model_not_allowed"},
		{"key empty list allows all", &store.Identity{App: app("fast"), Key: store.APIKey{AllowedModels: []string{}}}, "best", "best", KindChat, best, 0, ""},
		{"key nil list inherits", &store.Identity{App: app("fast"), Key: store.APIKey{}}, "best", "", "", nil, 403, "model_not_allowed"},
		{"direct ref needs listing", &store.Identity{App: app()}, "anthropic/claude-x", "", "", nil, 403, "model_not_allowed"},
		{"direct ref exact", &store.Identity{App: app("anthropic/claude-x")}, "anthropic/claude-x", "anthropic/claude-x", KindChat, anth("claude-x"), 0, ""},
		{"direct ref exact other denied", &store.Identity{App: app("anthropic/claude-x")}, "anthropic/claude-y", "", "", nil, 403, "model_not_allowed"},
		{"direct ref wildcard", &store.Identity{App: app("anthropic/*")}, "anthropic/claude-y", "anthropic/claude-y", KindChat, anth("claude-y"), 0, ""},
		{"wildcard is per provider", &store.Identity{App: app("anthropic/*")}, "openai/gpt-6-luna", "", "", nil, 403, "model_not_allowed"},
		{"direct embedding ref", &store.Identity{App: app("openai/*")}, "openai/text-embedding-3-large", "openai/text-embedding-3-large", KindEmbedding, []core.Target{tg("openai", "text-embedding-3-large")}, 0, ""},
		{"wildcard itself is not a model", &store.Identity{App: app("openai/*")}, "openai/*", "", "", nil, 404, "model_not_found"},
		{"nil identity", nil, "best", "", "", nil, 401, "invalid_api_key"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rt, gerr := e.r.Resolve(c.id, c.model)
			if c.status != 0 {
				if gerr == nil || gerr.Status != c.status || gerr.Code != c.code {
					t.Fatalf("got %+v, %+v; want %d %s", rt, gerr, c.status, c.code)
				}
				return
			}
			if gerr != nil {
				t.Fatalf("unexpected %+v", gerr)
			}
			if rt.Alias != c.alias || rt.Kind != c.kind || (c.target != nil && !slices.Equal(rt.Targets, c.target)) {
				t.Fatalf("got %+v", rt)
			}
		})
	}
}

func TestWrongKind(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("openai", "o1", 100, nil)
	if _, _, err := e.r.Open(bg, e.route("embed"), &core.Request{}); asGE(t, err).Code != "invalid_model" || asGE(t, err).Status != 400 {
		t.Fatalf("Open(embed) = %v", err)
	}
	if _, _, _, err := e.r.Embed(bg, e.route("best"), []byte(`{}`)); asGE(t, err).Code != "invalid_model" {
		t.Fatalf("Embed(best) = %v", err)
	}
	if n := len(e.oai.keys()); n != 0 {
		t.Fatalf("upstream called %d times", n)
	}
}

func TestAliasOrderAndPriority(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("openai", "o1", 0, nil) // best priority, but openai is the second target
	e.acct("anthropic", "a-low", 200, nil)
	e.acct("anthropic", "a-high", 50, nil)
	e.acct("anthropic", "a-mid", 100, nil)

	got, res, err := e.open("best")
	if err != nil || got != "a-high" || res.Attempts != 1 || res.Target != (tg("anthropic", "claude-opus-5-5")) || res.AccountID != e.ids["a-high"] {
		t.Fatalf("got %q %+v %v", got, res, err)
	}

	// Every anthropic account has an outage: walk them in priority order and
	// fail rather than move to OpenAI, since they can still serve later.
	e.anth.reset()
	for _, k := range []string{"a-high", "a-mid", "a-low"} {
		e.anth.queue(k, fail(core.ErrUnavailable))
	}
	_, res, err = e.open("best")
	if err == nil || res.Attempts != 3 {
		t.Fatalf("outage fell over: %+v %v", res, err)
	}
	if k := e.anth.keys(); !slices.Equal(k, []string{"a-high", "a-mid", "a-low"}) {
		t.Fatalf("anthropic order %v", k)
	}
	if c := e.oai.calls; len(c) != 0 {
		t.Fatalf("openai called during an anthropic outage: %+v", c)
	}

	// Once every anthropic account is used up, the openai target serves.
	e.clk.add(time.Hour)
	e.anth.reset()
	for _, k := range []string{"a-high", "a-mid", "a-low"} {
		e.anth.queue(k, fail(core.ErrExhausted))
	}
	got, res, err = e.open("best")
	if err != nil || got != "o1" || res.Attempts != 4 || res.Target != (tg("openai", "gpt-6.2-sol")) {
		t.Fatalf("got %q %+v %v", got, res, err)
	}
	if c := e.oai.calls; len(c) != 1 || c[0].model != "gpt-6.2-sol" {
		t.Fatalf("openai calls %+v", c)
	}
	// Exhausted accounts stay out until their retry date: openai directly.
	e.anth.reset()
	if got, res, err := e.open("best"); err != nil || got != "o1" || res.Attempts != 1 || len(e.anth.keys()) != 0 {
		t.Fatalf("got %q %+v %v %v", got, res, err, e.anth.keys())
	}
}

func TestQuotaAwareAndLRU(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 100, nil)
	e.acct("anthropic", "a2", 100, nil)
	e.acct("anthropic", "a3", 200, nil)

	next := func() string {
		t.Helper()
		e.clk.add(time.Second)
		got, _, err := e.open("fast")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// Unknown quota everywhere: least recently used spreads load; a3's priority is never reached.
	e.anth.queue("a1", outcome{rl: core.RateLimit{RequestsRemaining: -1, TokensRemaining: 500}})
	e.anth.queue("a2", outcome{rl: core.RateLimit{RequestsRemaining: -1, TokensRemaining: 90_000, Reset: e.clk.Now().Add(time.Minute)}})
	if a, b := next(), next(); a != "a1" || b != "a2" {
		t.Fatalf("LRU: %s %s", a, b)
	}
	// Both known now: the one with more tokens left wins even though it was used last.
	if a, b := next(), next(); a != "a2" || b != "a2" {
		t.Fatalf("quota: %s %s", a, b)
	}
	// a2's hint expires at its reset: unknown counts as unlimited, so a1 (500) loses to a2 again.
	e.clk.add(time.Minute)
	if got := next(); got != "a2" {
		t.Fatalf("after reset: %s", got)
	}
	// A hint with unknown tokens (-1) also counts as unlimited; then LRU decides.
	e.anth.queue("a1", outcome{rl: core.RateLimit{RequestsRemaining: 3, TokensRemaining: -1}})
	e.r.noteRateLimit(e.ids["a1"], core.RateLimit{RequestsRemaining: 3, TokensRemaining: -1})
	if a, b := next(), next(); a != "a1" || b != "a2" {
		t.Fatalf("unknown tokens: %s %s", a, b)
	}
	h := e.health("a2")
	if h.RateLimit == nil || h.RateLimit.TokensRemaining != 90_000 || h.RateLimit.Reset == nil || h.Successes == 0 {
		t.Fatalf("health hint %+v", h)
	}
}

func TestErrorKinds(t *testing.T) {
	month := func(now time.Time) int64 {
		u := now.UTC()
		return time.Date(u.Year(), u.Month()+1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	}
	cases := []struct {
		name       string
		err        *core.UpstreamError
		served     string // account name, or "" for the error being returned
		cooldown   time.Duration
		status     string
		until      func(now time.Time) int64
		calledNext []string // anthropic keys called
	}{
		{name: "client", err: &core.UpstreamError{Kind: core.ErrClient, Status: 400, Code: "upstream_invalid_request_error"}, calledNext: []string{"a1"}},
		{name: "rate limit retry-after", err: &core.UpstreamError{Kind: core.ErrRateLimit, Status: 429, RetryAfter: 42 * time.Second}, served: "a2", cooldown: 42 * time.Second, status: "ok", calledNext: []string{"a1", "a2"}},
		{name: "rate limit default", err: &core.UpstreamError{Kind: core.ErrRateLimit, Status: 429}, served: "a2", cooldown: 30 * time.Second, status: "ok", calledNext: []string{"a1", "a2"}},
		{name: "rate limit capped", err: &core.UpstreamError{Kind: core.ErrRateLimit, Status: 429, RetryAfter: time.Hour}, served: "a2", cooldown: 10 * time.Minute, status: "ok", calledNext: []string{"a1", "a2"}},
		{name: "unavailable", err: &core.UpstreamError{Kind: core.ErrUnavailable, Status: 529}, served: "a2", cooldown: 5 * time.Second, status: "ok", calledNext: []string{"a1", "a2"}},
		{name: "plain error is unavailable", err: nil, served: "a2", cooldown: 5 * time.Second, status: "ok", calledNext: []string{"a1", "a2"}},
		{name: "exhausted with until", err: &core.UpstreamError{Kind: core.ErrExhausted, Status: 400, Message: "credit balance is too low", Until: time.Date(2099, 1, 2, 0, 0, 0, 0, time.UTC)}, served: "a2", status: "exhausted",
			until: func(time.Time) int64 { return time.Date(2099, 1, 2, 0, 0, 0, 0, time.UTC).UnixMilli() }, calledNext: []string{"a1", "a2"}},
		{name: "exhausted default 1h", err: &core.UpstreamError{Kind: core.ErrExhausted, Status: 402, Code: "upstream_billing_error", Message: "billing"}, served: "a2", status: "exhausted",
			until: func(now time.Time) int64 { return now.Add(time.Hour).UnixMilli() }, calledNext: []string{"a1", "a2"}},
		{name: "exhausted past until uses default", err: &core.UpstreamError{Kind: core.ErrExhausted, Status: 429, Code: "upstream_insufficient_quota", Until: time.Unix(1, 0)}, served: "a2", status: "exhausted",
			until: func(now time.Time) int64 { return now.Add(time.Hour).UnixMilli() }, calledNext: []string{"a1", "a2"}},
		{name: "spend cap default next month", err: &core.UpstreamError{Kind: core.ErrExhausted, Status: 429, Code: "upstream_project_spend_limit_exceeded"}, served: "a2", status: "exhausted", until: month, calledNext: []string{"a1", "a2"}},
		{name: "auth", err: &core.UpstreamError{Kind: core.ErrAuth, Status: 401, Message: "invalid x-api-key"}, served: "a2", status: "disabled", calledNext: []string{"a1", "a2"}},
		{name: "model", err: &core.UpstreamError{Kind: core.ErrModel, Status: 404}, served: "a2", status: "ok", calledNext: []string{"a1", "a2"}},
		{name: "unsupported skips the target", err: &core.UpstreamError{Kind: core.ErrUnsupported}, served: "o1", status: "ok", calledNext: []string{"a1"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, Options{})
			e.acct("anthropic", "a1", 10, nil)
			e.acct("anthropic", "a2", 20, nil)
			e.acct("openai", "o1", 10, nil)
			var err error = errors.New("connection reset by peer")
			if c.err != nil {
				err = c.err
			}
			e.anth.queue("a1", outcome{err: err})
			now := e.clk.Now()
			got, res, oerr := e.open("best")
			if !slices.Equal(e.anth.keys(), c.calledNext) {
				t.Fatalf("anthropic calls %v, want %v", e.anth.keys(), c.calledNext)
			}
			if c.served == "" {
				if ue := asUE(t, oerr); ue != c.err || res.Attempts != 1 || res.AccountID != e.ids["a1"] {
					t.Fatalf("got %v %+v", oerr, res)
				}
				if e.cooldownLeft("a1") != 0 || e.dbAccount("a1").Status != "ok" {
					t.Fatal("client error must not penalise the account")
				}
				return
			}
			if oerr != nil || got != c.served || res.Attempts != 2 {
				t.Fatalf("got %q %+v %v", got, res, oerr)
			}
			if d := e.cooldownLeft("a1"); d != c.cooldown {
				t.Fatalf("cooldown %v, want %v", d, c.cooldown)
			}
			a := e.dbAccount("a1")
			if a.Status != c.status {
				t.Fatalf("status %q, want %q", a.Status, c.status)
			}
			if c.until != nil && (a.StatusUntil == nil || *a.StatusUntil != c.until(now)) {
				t.Fatalf("until %v, want %v", a.StatusUntil, c.until(now))
			}
			if c.status != "ok" && (a.StatusReason == "" || a.LastError == "" || a.LastErrorAt == nil) {
				t.Fatalf("reason/last error not persisted: %+v", a)
			}
			h := e.health("a1")
			if n := h.Errors[kindNames[asUpstream(err).Kind]]; n != 1 || h.LastError == "" {
				t.Fatalf("health %+v", h)
			}
			if c.status == "ok" && c.cooldown > 0 && h.Status != "cooldown" {
				t.Fatalf("health status %q", h.Status)
			}
		})
	}
}

func TestUnavailableBackoff(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 10, nil)
	e.acct("anthropic", "a2", 20, nil)
	for i, want := range []time.Duration{5, 10, 20, 40, 80, 120, 120} {
		e.anth.queue("a1", fail(core.ErrUnavailable))
		if got, _, err := e.open("fast"); err != nil || got != "a2" {
			t.Fatalf("#%d: %q %v", i, got, err)
		}
		if d := e.cooldownLeft("a1"); d != want*time.Second {
			t.Fatalf("#%d: cooldown %v, want %ds", i, d, want)
		}
		if h := e.health("a1"); h.FailureStreak != i+1 {
			t.Fatalf("#%d: streak %d", i, h.FailureStreak)
		}
		e.clk.add(want*time.Second + time.Millisecond)
	}
	// A success clears the streak, so the next failure starts at 5 s again.
	if got, _, _ := e.open("fast"); got != "a1" || e.health("a1").FailureStreak != 0 {
		t.Fatalf("success: %q streak %d", got, e.health("a1").FailureStreak)
	}
	e.anth.queue("a1", fail(core.ErrUnavailable))
	e.open("fast")
	if d := e.cooldownLeft("a1"); d != 5*time.Second {
		t.Fatalf("after reset: %v", d)
	}
}

func TestCooldownExpiry(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 10, nil)
	e.acct("anthropic", "a2", 20, nil)
	e.anth.queue("a1", rateLimited(10*time.Second))
	if got, _, _ := e.open("fast"); got != "a2" {
		t.Fatal(got)
	}
	e.clk.add(9 * time.Second)
	if got, _, _ := e.open("fast"); got != "a2" {
		t.Fatalf("still cooling: %s", got)
	}
	e.clk.add(time.Second)
	if got, _, _ := e.open("fast"); got != "a1" {
		t.Fatalf("expired: %s", got)
	}
	// A shorter later cooldown never shortens a longer one.
	e.anth.queue("a1", rateLimited(time.Minute))
	e.open("fast")
	e.r.mu.Lock()
	e.r.state[e.ids["a1"]].coolUntil(e.clk.Now().Add(time.Second))
	e.r.mu.Unlock()
	if d := e.cooldownLeft("a1"); d != time.Minute {
		t.Fatalf("cooldown shortened to %v", d)
	}
}

func TestPersistedStatusSurvivesRestart(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 10, nil)
	e.acct("anthropic", "a2", 20, nil)
	e.acct("anthropic", "a3", 30, nil)
	e.anth.queue("a1", outcome{err: &core.UpstreamError{Kind: core.ErrExhausted, Message: "credit", Until: e.clk.Now().Add(2 * time.Hour)}})
	e.anth.queue("a2", fail(core.ErrAuth))
	if got, _, err := e.open("fast"); got != "a3" || err != nil {
		t.Fatalf("%q %v", got, err)
	}

	r2 := e.router(Options{})
	e.r = r2
	e.anth.reset()
	if got, _, _ := e.open("fast"); got != "a3" {
		t.Fatalf("new router used %s", got)
	}
	if k := e.anth.keys(); !slices.Equal(k, []string{"a3"}) {
		t.Fatalf("calls %v", k)
	}
	// Past the exhaustion: a1 is retried, and success resets it to ok. a2 stays disabled forever.
	e.clk.add(2*time.Hour + time.Second)
	if got, _, _ := e.open("fast"); got != "a1" {
		t.Fatalf("after until: %s", got)
	}
	if a := e.dbAccount("a1"); a.Status != "ok" || a.StatusUntil != nil || a.StatusReason != "" || a.LastUsedAt == nil {
		t.Fatalf("a1 not reset: %+v", a)
	}
	if a := e.dbAccount("a2"); a.Status != "disabled" {
		t.Fatalf("a2 %+v", a)
	}
	// An exhausted account whose until passed and that fails again is re-marked.
	e.clk.add(time.Hour)
	e.st.SetAccountStatus(bg, e.ids["a1"], "exhausted", "x", ptr(e.clk.Now().Add(-time.Second).UnixMilli()), "")
	e.anth.queue("a1", outcome{err: &core.UpstreamError{Kind: core.ErrExhausted}})
	if got, _, _ := e.open("fast"); got != "a3" {
		t.Fatal(got)
	}
	if a := e.dbAccount("a1"); a.Status != "exhausted" || *a.StatusUntil != e.clk.Now().Add(time.Hour).UnixMilli() {
		t.Fatalf("a1 %+v", a)
	}

	// ResetAccount clears both the persisted status and the in-memory cooldown.
	e.anth.queue("a3", rateLimited(time.Minute))
	e.open("fast")
	for _, k := range []string{"a1", "a2", "a3"} {
		e.r.ResetAccount(e.ids[k])
	}
	for _, k := range []string{"a1", "a2", "a3"} {
		if h := e.health(k); h.Status != "ok" || h.CooldownUntil != nil || len(h.Errors) != 0 {
			t.Fatalf("%s after reset: %+v", k, h)
		}
	}
	if got, _, _ := e.open("fast"); got != "a1" {
		t.Fatalf("after reset: %s", got)
	}
}

func TestExhaustedWithoutUntilIsNeverRetried(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 10, nil)
	e.st.SetAccountStatus(bg, e.ids["a1"], "exhausted", "manual", nil, "")
	e.clk.add(365 * 24 * time.Hour)
	if _, res, err := e.open("fast"); asGE(t, err).Code != "no_upstream_available" || res.Attempts != 0 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestSkippedAccounts(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "off", 1, nil)
	e.acct("anthropic", "broke", 2, ptr[int64](1000))
	e.acct("anthropic", "under", 3, ptr[int64](5000))
	e.acct("anthropic", "last", 4, nil)
	_, err := e.st.UpdateAccount(bg, e.ids["off"], store.AccountInput{Enabled: ptr(false)})
	if err != nil {
		t.Fatal(err)
	}
	for name, cost := range map[string]int64{"broke": 1000, "under": 4999} {
		if err := e.st.RecordUsage(bg, store.UsageEvent{ID: "req_" + name, AppID: e.app.ID, AccountID: e.ids[name],
			Status: 200, StartedAt: time.Now().UnixMilli(), CostMicros: ptr(cost)}); err != nil {
			t.Fatal(err)
		}
	}
	if got, _, _ := e.open("fast"); got != "under" {
		t.Fatalf("got %s", got)
	}
	e.st.RecordUsage(bg, store.UsageEvent{ID: "req_more", AppID: e.app.ID, AccountID: e.ids["under"], Status: 200,
		StartedAt: time.Now().UnixMilli(), CostMicros: ptr[int64](1)})
	if got, _, _ := e.open("fast"); got != "last" {
		t.Fatalf("got %s", got)
	}
	// Budget-capped and disabled accounts are not part of the all-cooldown fallback.
	e.anth.queue("last", rateLimited(time.Minute))
	e.open("fast")
	e.anth.reset()
	if got, _, err := e.open("fast"); got != "last" || err != nil {
		t.Fatalf("fallback got %q %v", got, err)
	}
	if k := e.anth.keys(); !slices.Equal(k, []string{"last"}) {
		t.Fatalf("calls %v", k)
	}
}

func TestMissingProviderSkipsTarget(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 10, nil)
	e.acct("openai", "o1", 10, nil)
	e.r = New(e.st, map[string]core.Provider{"openai": e.oai}, Options{Now: e.clk.Now})
	if got, res, err := e.open("best"); got != "o1" || err != nil || res.Attempts != 1 {
		t.Fatalf("%q %+v %v", got, res, err)
	}
}

// A live upstream that thinks longer than FirstByteTimeout before its first
// token is not timed out: the timer stops at the upstream's first sign of life.
func TestFirstByteTimeoutStopsWhenUpstreamAnswers(t *testing.T) {
	e := newEnv(t, Options{FirstByteTimeout: 40 * time.Millisecond})
	e.acct("anthropic", "thinker", 10, nil)
	e.acct("anthropic", "other", 20, nil)
	e.anth.queue("thinker", outcome{alive: 200 * time.Millisecond})
	s, res, err := e.r.Open(bg, e.route("fast"), &core.Request{})
	if err != nil || res.AccountID != e.ids["thinker"] || res.Attempts != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	defer s.Close()
	if ev, err := s.Next(); err != nil || ev.Text != "thinker" {
		t.Fatalf("Next: %+v %v", ev, err)
	}
	if h := e.health("thinker"); h.Errors["unavailable"] != 0 || h.Successes != 1 {
		t.Fatalf("thinker penalised: %+v", h)
	}
}

func TestFirstByteTimeout(t *testing.T) {
	e := newEnv(t, Options{FirstByteTimeout: 50 * time.Millisecond})
	e.acct("anthropic", "slow", 10, nil)
	e.acct("anthropic", "fast", 20, nil)
	e.anth.queue("slow", outcome{block: true})
	start := time.Now()
	s, res, err := e.r.Open(bg, e.route("fast"), &core.Request{})
	if err != nil || res.AccountID != e.ids["fast"] || res.Attempts != 2 {
		t.Fatalf("%+v %v", res, err)
	}
	if el := time.Since(start); el < 50*time.Millisecond || el > 2*time.Second {
		t.Fatalf("elapsed %v", el)
	}
	if e.cooldownLeft("slow") != 5*time.Second || e.health("slow").Errors["unavailable"] != 1 {
		t.Fatalf("slow health %+v", e.health("slow"))
	}
	// The served stream must outlive the first-byte timer; Close cancels its context.
	time.Sleep(80 * time.Millisecond)
	if ev, err := s.Next(); err != nil || ev.Text != "fast" {
		t.Fatalf("Next after timer: %+v %v", ev, err)
	}
	actx := e.anth.ctxs[1]
	if actx.Err() != nil {
		t.Fatal("attempt ctx cancelled before Close")
	}
	s.Close()
	if actx.Err() == nil {
		t.Fatal("Close did not cancel the attempt ctx")
	}
	if e.anth.ctxs[0].Err() == nil {
		t.Fatal("timed-out attempt ctx not cancelled")
	}
}

func TestContextCancelNoPenalty(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 10, nil)
	e.acct("anthropic", "a2", 20, nil)
	e.anth.queue("a1", outcome{block: true})
	ctx, cancel := context.WithCancel(bg)
	time.AfterFunc(20*time.Millisecond, cancel)
	_, res, err := e.r.Open(ctx, e.route("fast"), &core.Request{})
	if !errors.Is(err, context.Canceled) || res.Attempts != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	if e.cooldownLeft("a1") != 0 || len(e.anth.keys()) != 1 {
		t.Fatal("cancelled request penalised or failed over")
	}
	if _, _, err := e.r.Open(ctx, e.route("fast"), &core.Request{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled ctx: %v", err)
	}
}

func TestAllCooldownFallback(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 10, nil)
	e.acct("anthropic", "a2", 20, nil)
	e.acct("anthropic", "a3", 30, nil)
	e.anth.queue("a1", rateLimited(60*time.Second))
	e.anth.queue("a2", rateLimited(20*time.Second))
	e.anth.queue("a3", rateLimited(40*time.Second))
	// fast's second target has no openai accounts.
	_, res, err := e.open("fast")
	ue := asUE(t, err)
	if ue.Status != 429 || ue.Code != "upstream_rate_limited" || ue.Kind != core.ErrRateLimit || ue.RetryAfter != 20*time.Second || res.Attempts != 3 {
		t.Fatalf("%+v %+v", ue, res)
	}
	// Everything cools down: the earliest-expiring account is still tried, once.
	e.anth.reset()
	e.clk.add(5 * time.Second)
	if got, res, err := e.open("fast"); got != "a2" || err != nil || res.Attempts != 1 {
		t.Fatalf("fallback %q %+v %v", got, res, err)
	}
	e.anth.reset()
	e.anth.queue("a2", rateLimited(30*time.Second))
	_, res, err = e.open("fast")
	if ue := asUE(t, err); ue.Code != "upstream_rate_limited" || res.Attempts != 1 || ue.RetryAfter != 30*time.Second {
		t.Fatalf("second fallback %+v %+v", ue, res)
	}
	if k := e.anth.keys(); !slices.Equal(k, []string{"a2"}) {
		t.Fatalf("calls %v", k)
	}

	// A healthy openai account does not take over while anthropic is only
	// rate limited: the earliest-expiring anthropic account is tried instead.
	e.acct("openai", "o1", 10, nil)
	e.anth.reset()
	if got, _, _ := e.open("fast"); got != "a2" || len(e.oai.calls) != 0 {
		t.Fatalf("openai used while anthropic was rate limited: %s %v", got, e.oai.calls)
	}
}

func TestFinalError(t *testing.T) {
	type acct struct {
		provider, name string
		o              []outcome
	}
	clientErr := &core.UpstreamError{Kind: core.ErrClient, Status: 400, Type: "invalid_request_error", Code: "upstream_invalid_request_error", Message: "bad"}
	cases := []struct {
		name     string
		max      int
		accts    []acct
		attempts int
		check    func(t *testing.T, err error)
	}{
		{"no accounts", 0, nil, 0, func(t *testing.T, err error) {
			if ge := asGE(t, err); ge.Status != 503 || ge.Code != "no_upstream_available" || ge.Type != "api_error" {
				t.Fatalf("%+v", ge)
			}
		}},
		{"all rate limited", 0, []acct{{"anthropic", "a1", []outcome{rateLimited(50 * time.Second)}}, {"anthropic", "a2", []outcome{rateLimited(1500 * time.Millisecond)}}, {"openai", "o1", nil}}, 2, func(t *testing.T, err error) {
			if ue := asUE(t, err); ue.Code != "upstream_rate_limited" || ue.RetryAfter != 2*time.Second || !strings.Contains(ue.Message, "`best`") {
				t.Fatalf("%+v", ue)
			}
		}},
		{"mixed failures", 0, []acct{{"anthropic", "sk-ant-secret-1", []outcome{rateLimited(time.Second)}}, {"anthropic", "sk-ant-secret-2", []outcome{fail(core.ErrUnavailable)}}, {"openai", "o1", nil}}, 2, func(t *testing.T, err error) {
			ge := asGE(t, err)
			if ge.Status != 503 || ge.Code != "no_upstream_available" || strings.Contains(ge.Message, "secret") || !strings.Contains(ge.Message, "upstream_x") {
				t.Fatalf("%+v", ge)
			}
		}},
		{"client error after failover", 0, []acct{{"anthropic", "a1", []outcome{fail(core.ErrUnavailable)}}, {"anthropic", "a2", []outcome{{err: clientErr}}}, {"openai", "o1", nil}}, 2, func(t *testing.T, err error) {
			if ue := asUE(t, err); ue != clientErr {
				t.Fatalf("%+v", ue)
			}
		}},
		{"max attempts", 2, []acct{{"anthropic", "a1", []outcome{rateLimited(0)}}, {"anthropic", "a2", []outcome{fail(core.ErrUnavailable)}}, {"anthropic", "a3", nil}}, 2, func(t *testing.T, err error) {
			if ge := asGE(t, err); ge.Code != "no_upstream_available" {
				t.Fatalf("%+v", ge)
			}
		}},
		{"rate limit then exhausted", 0, []acct{{"anthropic", "a1", []outcome{rateLimited(0)}}, {"anthropic", "a2", []outcome{fail(core.ErrExhausted)}}}, 2, func(t *testing.T, err error) {
			if ge := asGE(t, err); ge.Code != "no_upstream_available" {
				t.Fatalf("%+v", ge)
			}
		}},
		{"rate limit then nothing left", 0, []acct{{"anthropic", "a1", []outcome{rateLimited(0)}}, {"anthropic", "a2", nil}}, 1, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, Options{MaxAttempts: c.max})
			for i, a := range c.accts {
				e.acct(a.provider, a.name, i, nil)
				if a.provider == "anthropic" {
					e.anth.queue(a.name, a.o...)
				} else {
					e.oai.queue(a.name, a.o...)
				}
			}
			_, res, err := e.open("best")
			if c.check == nil {
				if err != nil || res.Attempts != 2 {
					t.Fatalf("%+v %v", res, err)
				}
				return
			}
			if err == nil || res.Attempts != c.attempts {
				t.Fatalf("attempts %d (want %d), err %v", res.Attempts, c.attempts, err)
			}
			c.check(t, err)
		})
	}
}

func TestModelSkip(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 10, nil)
	e.acct("anthropic", "a2", 20, nil)
	e.anth.queue("a1", fail(core.ErrModel))
	if got, _, _ := e.open("balanced"); got != "a2" {
		t.Fatal(got)
	}
	e.anth.reset()
	if got, _, _ := e.open("balanced"); got != "a2" || len(e.anth.keys()) != 1 {
		t.Fatalf("a1 not skipped for sonnet: %v", e.anth.keys())
	}
	if got, _, _ := e.open("best"); got != "a1" {
		t.Fatalf("a1 skipped for opus too: %s", got)
	}
	if h := e.health("a1"); h.ModelSkips["claude-sonnet-5-5"] == 0 || h.Status != "ok" {
		t.Fatalf("health %+v", h)
	}
	// A model skip is not a cooldown: it is excluded from the all-cooldown fallback.
	e.anth.queue("a2", rateLimited(time.Minute))
	e.open("balanced")
	e.anth.reset()
	e.open("balanced")
	if k := e.anth.keys(); !slices.Equal(k, []string{"a2"}) {
		t.Fatalf("fallback calls %v", k)
	}
	e.clk.add(10 * time.Minute)
	if got, _, _ := e.open("balanced"); got != "a1" {
		t.Fatalf("after 10 min: %s", got)
	}
}

func TestEmbed(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("openai", "o1", 10, nil)
	e.acct("openai", "o2", 20, nil)
	e.oai.queue("o1", fail(core.ErrUnavailable))
	body := []byte(`{"model":"embed","input":["a","b"],"dimensions":256,"encoding_format":"float"}`)
	resp, u, res, err := e.r.Embed(bg, e.route("embed"), body)
	if err != nil || string(resp) != `{"object":"list","key":"o2"}` || u.InputTokens != 7 || res.Attempts != 2 || res.AccountID != e.ids["o2"] ||
		res.Target != (tg("openai", "text-embedding-3-small")) {
		t.Fatalf("%s %+v %+v %v", resp, u, res, err)
	}
	for _, c := range e.oai.calls {
		var got map[string]any
		json.Unmarshal(c.body, &got)
		if got["model"] != "text-embedding-3-small" || got["dimensions"] != 256.0 || got["encoding_format"] != "float" || len(got["input"].([]any)) != 2 {
			t.Fatalf("forwarded %s", c.body)
		}
	}
	// A target whose provider can't embed is skipped without an attempt.
	e.acct("anthropic", "a1", 1, nil)
	rt := Route{Alias: "mix", Kind: KindEmbedding, Targets: []core.Target{tg("anthropic", "x"), tg("openai", "text-embedding-3-large")}}
	e.oai.reset()
	if _, _, res, err := e.r.Embed(bg, rt, body); err != nil || res.Attempts != 1 || e.oai.calls[0].key != "o2" || !strings.Contains(string(e.oai.calls[0].body), "text-embedding-3-large") {
		t.Fatalf("%+v %v %+v", res, err, e.oai.calls)
	}
	if _, _, _, err := e.r.Embed(bg, e.route("embed"), []byte(`[1]`)); asGE(t, err).Code != "invalid_json" {
		t.Fatal(err)
	}
	// Errors are classified like chat errors.
	e.clk.add(6 * time.Second) // o1's cooldown ends
	e.oai.queue("o1", outcome{err: &core.UpstreamError{Kind: core.ErrClient, Status: 400, Code: "upstream_invalid"}})
	if _, _, _, err := e.r.Embed(bg, e.route("embed"), body); asUE(t, err).Code != "upstream_invalid" {
		t.Fatal(err)
	}
}

func TestEmbedTimeout(t *testing.T) {
	e := newEnv(t, Options{FirstByteTimeout: 30 * time.Millisecond})
	e.acct("openai", "o1", 10, nil)
	e.acct("openai", "o2", 20, nil)
	e.oai.queue("o1", outcome{block: true})
	if _, _, res, err := e.r.Embed(bg, e.route("embed"), []byte(`{"model":"embed","input":"x"}`)); err != nil || res.AccountID != e.ids["o2"] {
		t.Fatalf("%+v %v", res, err)
	}
	if e.health("o1").Errors["unavailable"] != 1 {
		t.Fatalf("%+v", e.health("o1"))
	}
}

func TestHealth(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 10, nil)
	e.acct("openai", "o1", 10, nil)
	e.st.SetAccountStatus(bg, e.ids["o1"], "exhausted", "credit", ptr(e.clk.Now().Add(time.Hour).UnixMilli()), "boom")
	hs := e.r.Health()
	if len(hs) != 2 {
		t.Fatalf("%+v", hs)
	}
	h := e.health("o1")
	b, _ := json.Marshal(h)
	for _, want := range []string{`"status":"exhausted"`, `"status_until":`, `"cooldown_until":null`, `"rate_limit":null`, `"errors":{}`} {
		if !strings.Contains(string(b), want) {
			t.Fatalf("%s missing %s", b, want)
		}
	}
	if h := e.health("a1"); h.Status != "ok" || h.Provider != "anthropic" {
		t.Fatalf("%+v", h)
	}
}

func TestConcurrent(t *testing.T) {
	e := newEnv(t, Options{FirstByteTimeout: 20 * time.Millisecond})
	for i := range 6 {
		e.acct("anthropic", fmt.Sprintf("a%d", i), i%3, nil)
		e.acct("openai", fmt.Sprintf("o%d", i), i%2, nil)
	}
	kinds := []outcome{{}, {}, {}, rateLimited(time.Second), fail(core.ErrUnavailable), fail(core.ErrModel), fail(core.ErrUnsupported),
		{rl: core.RateLimit{TokensRemaining: 10}}, {block: true}, fail(core.ErrExhausted), fail(core.ErrAuth)}
	for i := range 6 {
		for range 40 {
			e.anth.queue(fmt.Sprintf("a%d", i), kinds[rand.IntN(len(kinds))])
			e.oai.queue(fmt.Sprintf("o%d", i), kinds[rand.IntN(len(kinds))])
		}
	}
	var wg sync.WaitGroup
	for g := range 16 {
		wg.Go(func() {
			for i := range 10 {
				e.clk.add(100 * time.Millisecond)
				model := []string{"best", "balanced", "fast", "embed"}[(g+i)%4]
				rt := e.route(model)
				var err error
				if rt.Kind == KindEmbedding {
					_, _, _, err = e.r.Embed(bg, rt, []byte(`{"model":"embed","input":"x"}`))
				} else {
					var s core.Stream
					if s, _, err = e.r.Open(bg, rt, &core.Request{}); err == nil {
						s.Next()
						s.Close()
					}
				}
				var ue *core.UpstreamError
				var ge *core.GatewayError
				if err != nil && !errors.As(err, &ue) && !errors.As(err, &ge) {
					t.Errorf("unexpected error type %T %v", err, err)
				}
				if i%3 == 0 {
					e.r.Health()
				}
				if i == 5 && g%4 == 0 {
					e.r.ResetAccount(e.ids[fmt.Sprintf("a%d", g%6)])
				}
			}
		})
	}
	wg.Wait()
}

// An empty prepaid balance zeroes the account's credit; a spend cap does not.
func TestOutOfCreditZeroesCredit(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 10, nil)
	e.acct("anthropic", "a2", 20, nil)
	e.acct("anthropic", "a3", 30, nil)
	for _, n := range []string{"a1", "a2"} {
		if _, err := e.st.UpdateAccount(bg, e.ids[n], store.AccountInput{CreditMicros: &sql.Null[int64]{V: 5_000_000, Valid: true}}); err != nil {
			t.Fatal(err)
		}
	}
	e.anth.queue("a1", outcome{err: &core.UpstreamError{Kind: core.ErrExhausted, Status: 400, Message: "credit balance is too low", OutOfCredit: true}})
	if got, _, err := e.open("fast"); got != "a2" || err != nil {
		t.Fatalf("%q %v", got, err)
	}
	if a := e.dbAccount("a1"); a.Status != "exhausted" || a.CreditMicros == nil || *a.CreditMicros != 0 || a.CreditSyncError != store.OutOfCreditMessage {
		t.Fatalf("a1 %+v", a)
	}
	e.anth.queue("a2", outcome{err: &core.UpstreamError{Kind: core.ErrExhausted, Status: 400, Code: "upstream_enforced_spend_limit_reached"}})
	if got, _, _ := e.open("fast"); got != "a3" {
		t.Fatal(got)
	}
	if a := e.dbAccount("a2"); a.Status != "exhausted" || *a.CreditMicros != 5_000_000 || a.CreditSyncError != "" {
		t.Fatalf("spend cap changed the credit: %+v", a)
	}
}

// OpenAI serves only once no anthropic account can: a rejected key and a
// spent monthly budget both count as used up, in the same request.
func TestOpenAIAfterAnthropicUsedUp(t *testing.T) {
	e := newEnv(t, Options{})
	zero := int64(0)
	e.acct("anthropic", "a-budget", 1, &zero)
	e.acct("anthropic", "a-auth", 2, nil)
	e.acct("openai", "o1", 0, nil)
	e.anth.queue("a-auth", fail(core.ErrAuth))
	got, res, err := e.open("best")
	if err != nil || got != "o1" || res.Attempts != 2 {
		t.Fatalf("got %q %+v %v", got, res, err)
	}
	if k := e.anth.keys(); !slices.Equal(k, []string{"a-auth"}) {
		t.Fatalf("anthropic calls %v", k)
	}
}

// The one cooldown retry finding the last anthropic account out of credit
// opens the openai target in the same request.
func TestCoolingAnthropicUsedUpOpensOpenAI(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "a1", 0, nil)
	e.acct("openai", "o1", 0, nil)
	e.anth.queue("a1", rateLimited(30*time.Second))
	if _, _, err := e.open("best"); err == nil || len(e.oai.calls) != 0 {
		t.Fatalf("rate limit fell over: %v %v", err, e.oai.calls)
	}
	e.anth.reset()
	e.anth.queue("a1", fail(core.ErrExhausted))
	got, res, err := e.open("best")
	if err != nil || got != "o1" || res.Attempts != 2 {
		t.Fatalf("got %q %+v %v", got, res, err)
	}
}
