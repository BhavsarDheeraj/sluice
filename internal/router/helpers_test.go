package router

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

const testKey = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="

var bg = context.Background()

// ---------- clock ----------

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// ---------- fake provider ----------

// outcome scripts one Open/Embed call. The zero value succeeds.
type outcome struct {
	err   error
	block bool // wait for ctx to end, then return ctx.Err()
	// alive reports upstream progress at once, then "thinks" this long
	// (pinging every 10 ms) before content.
	alive time.Duration
	delay time.Duration // sleep before returning err (or the stream)
	rl    core.RateLimit
}

type call struct {
	key, model string
	body       []byte
}

type fakeProvider struct {
	name string
	mu   sync.Mutex
	// script is keyed by account API key (tests use the account name as key).
	script map[string][]outcome
	calls  []call
	ctxs   []context.Context
}

func newFake(name string) *fakeProvider {
	return &fakeProvider{name: name, script: map[string][]outcome{}}
}

func (f *fakeProvider) Name() string { return f.name }

func (f *fakeProvider) queue(key string, o ...outcome) {
	f.mu.Lock()
	f.script[key] = append(f.script[key], o...)
	f.mu.Unlock()
}

func (f *fakeProvider) take(ctx context.Context, c call) outcome {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.ctxs = append(f.ctxs, ctx)
	var o outcome
	if q := f.script[c.key]; len(q) > 0 {
		o, f.script[c.key] = q[0], q[1:]
	}
	f.mu.Unlock()
	if o.block {
		<-ctx.Done()
		return outcome{err: ctx.Err()}
	}
	if o.delay > 0 {
		time.Sleep(o.delay)
	}
	if o.alive > 0 {
		done := time.After(o.alive)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for core.Progress(ctx); ; core.Progress(ctx) {
			select {
			case <-ctx.Done():
				return outcome{err: ctx.Err()}
			case <-done:
				return o
			case <-tick.C:
			}
		}
	}
	return o
}

func (f *fakeProvider) Open(ctx context.Context, acct core.Account, model string, req *core.Request) (core.Stream, error) {
	o := f.take(ctx, call{key: acct.APIKey, model: model})
	if o.err != nil {
		return nil, o.err
	}
	return &fakeStream{ctx: ctx, rl: o.rl, events: []core.Event{{Type: core.EvText, Text: acct.APIKey}, {Type: core.EvFinish, FinishReason: "stop"}}}, nil
}

func (f *fakeProvider) keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	for i, c := range f.calls {
		out[i] = c.key
	}
	return out
}

func (f *fakeProvider) reset() {
	f.mu.Lock()
	f.calls, f.ctxs = nil, nil
	f.mu.Unlock()
}

// fakeEmbedder adds core.Embedder.
type fakeEmbedder struct{ *fakeProvider }

func (f fakeEmbedder) Embed(ctx context.Context, acct core.Account, body []byte) ([]byte, core.Usage, error) {
	o := f.take(ctx, call{key: acct.APIKey, body: slices.Clone(body)})
	if o.err != nil {
		return nil, core.Usage{}, o.err
	}
	return []byte(`{"object":"list","key":"` + acct.APIKey + `"}`), core.Usage{InputTokens: 7}, nil
}

type fakeStream struct {
	ctx    context.Context
	events []core.Event
	rl     core.RateLimit
	closed bool
}

func (s *fakeStream) Next() (core.Event, error) {
	if err := s.ctx.Err(); err != nil {
		return core.Event{}, err
	}
	if len(s.events) == 0 {
		return core.Event{}, io.EOF
	}
	e := s.events[0]
	s.events = s.events[1:]
	return e, nil
}
func (s *fakeStream) Close() error              { s.closed = true; return nil }
func (s *fakeStream) RateLimit() core.RateLimit { return s.rl }

// ---------- errors ----------

func uerr(kind core.ErrorKind, code string) *core.UpstreamError {
	return &core.UpstreamError{Kind: kind, Status: 500, Code: code, Message: "msg " + code}
}

func rateLimited(d time.Duration) outcome {
	e := uerr(core.ErrRateLimit, "upstream_rate_limit_error")
	e.Status, e.RetryAfter = 429, d
	return outcome{err: e}
}

func fail(kind core.ErrorKind) outcome { return outcome{err: uerr(kind, "upstream_x")} }

// ---------- env ----------

type env struct {
	t    *testing.T
	st   *store.Store
	clk  *clock
	anth *fakeProvider
	oai  *fakeProvider
	r    *Router
	app  store.App
	ids  map[string]string // account name -> id
	dir  string            // store data dir
}

func newEnv(t *testing.T, opts Options) *env {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(dir, testKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &env{t: t, st: st, clk: &clock{t: time.Now()}, anth: newFake("anthropic"), oai: newFake("openai"), ids: map[string]string{}, dir: dir}
	name, model := "Test app", "balanced"
	if e.app, err = st.CreateApp(bg, store.AppInput{Name: &name, DefaultModel: &model}); err != nil {
		t.Fatal(err)
	}
	e.r = e.router(opts)
	return e
}

// router builds a new Router over the same store, providers and clock.
func (e *env) router(opts Options) *Router {
	opts.Now = e.clk.Now
	return New(e.st, map[string]core.Provider{"anthropic": e.anth, "openai": fakeEmbedder{e.oai}}, opts)
}

// acct creates an account whose API key equals its name.
func (e *env) acct(provider, name string, priority int, budget *int64) string {
	e.t.Helper()
	in := store.AccountInput{Provider: &provider, Name: &name, APIKey: &name, Priority: &priority}
	if budget != nil {
		in.MonthlyBudgetMicros = &sql.Null[int64]{V: *budget, Valid: true}
	}
	a, err := e.st.CreateAccount(bg, in)
	if err != nil {
		e.t.Fatal(err)
	}
	e.ids[name] = a.ID
	time.Sleep(2 * time.Millisecond) // distinct created_at keeps equal-priority list order stable
	return a.ID
}

func (e *env) route(model string) Route {
	e.t.Helper()
	rt, gerr := e.r.Resolve(&store.Identity{App: e.app}, model)
	if gerr != nil {
		e.t.Fatalf("Resolve(%q): %v", model, gerr)
	}
	return rt
}

// open runs one chat request and drains the stream, returning the account
// name that served it.
func (e *env) open(model string) (string, Result, error) {
	e.t.Helper()
	s, res, err := e.r.Open(bg, e.route(model), &core.Request{})
	if err != nil {
		return "", res, err
	}
	defer s.Close()
	ev, err := s.Next()
	if err != nil {
		e.t.Fatalf("Next: %v", err)
	}
	return ev.Text, res, nil
}

func (e *env) dbAccount(name string) store.Account {
	e.t.Helper()
	a, err := e.st.GetAccount(bg, e.ids[name])
	if err != nil {
		e.t.Fatal(err)
	}
	return a
}

func (e *env) health(name string) AccountHealth {
	e.t.Helper()
	for _, h := range e.r.Health() {
		if h.ID == e.ids[name] {
			return h
		}
	}
	e.t.Fatalf("no health for %s", name)
	return AccountHealth{}
}

// cooldownLeft is the remaining in-memory cooldown of an account.
func (e *env) cooldownLeft(name string) time.Duration {
	h := e.health(name)
	if h.CooldownUntil == nil {
		return 0
	}
	return time.UnixMilli(*h.CooldownUntil).Sub(e.clk.Now()).Round(time.Second)
}

func asUE(t *testing.T, err error) *core.UpstreamError {
	t.Helper()
	var ue *core.UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("want *core.UpstreamError, got %T %v", err, err)
	}
	return ue
}

func asGE(t *testing.T, err error) *core.GatewayError {
	t.Helper()
	var ge *core.GatewayError
	if !errors.As(err, &ge) {
		t.Fatalf("want *core.GatewayError, got %T %v", err, err)
	}
	return ge
}

func ptr[T any](v T) *T { return &v }

func tg(provider, model string) core.Target { return core.Target{Provider: provider, Model: model} }
