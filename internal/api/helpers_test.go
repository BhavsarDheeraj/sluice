package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/anthropic"
	"github.com/BhavsarDheeraj/sluice/internal/config"
	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/openai"
	"github.com/BhavsarDheeraj/sluice/internal/router"
	"github.com/BhavsarDheeraj/sluice/internal/store"
	"github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

// fakeRouter resolves via the store's aliases and fails over across targets
// using the real adapters against testupstream.
type fakeRouter struct {
	st        *store.Store
	base      string
	providers map[string]core.Provider

	mu   sync.Mutex
	reqs []*core.Request
}

var directRef = regexp.MustCompile(`^(anthropic|openai)/(.+)$`)

func (f *fakeRouter) Resolve(id *store.Identity, model string) (router.Route, *core.GatewayError) {
	name := model
	if name == "" || name == "default" {
		name = id.App.DefaultModel
	}
	allowed := id.App.AllowedModels
	if id.Key.AllowedModels != nil {
		allowed = id.Key.AllowedModels
	}
	if m := directRef.FindStringSubmatch(name); m != nil {
		if !slices.Contains(allowed, name) && !slices.Contains(allowed, m[1]+"/*") {
			return router.Route{}, core.Errf(403, "model_not_allowed", "not allowed")
		}
		kind := router.KindChat
		if strings.HasPrefix(m[2], "text-embedding-") {
			kind = router.KindEmbedding
		}
		return router.Route{Alias: name, Kind: kind, Targets: []core.Target{{Provider: m[1], Model: m[2]}}}, nil
	}
	a, ok := f.st.AliasFor(name)
	if !ok {
		e := core.Errf(404, "model_not_found", "The model `%s` does not exist.", model)
		e.Param = "model"
		return router.Route{}, e
	}
	if len(allowed) > 0 && !slices.Contains(allowed, a.Alias) {
		return router.Route{}, core.Errf(403, "model_not_allowed", "not allowed")
	}
	rt := router.Route{Alias: a.Alias, Kind: a.Kind}
	for _, t := range a.Targets {
		rt.Targets = append(rt.Targets, core.Target{Provider: t.Provider, Model: t.Model})
	}
	return rt, nil
}

func (f *fakeRouter) acct(p string) core.Account {
	return core.Account{ID: "acct_" + p, Provider: p, Name: p, BaseURL: f.base, APIKey: "sk-test-" + p}
}

func (f *fakeRouter) run(route router.Route, try func(core.Target) error) (router.Result, error) {
	var res router.Result
	var last error
	for _, t := range route.Targets {
		res = router.Result{Target: t, AccountID: "acct_" + t.Provider, Attempts: res.Attempts + 1}
		err := try(t)
		if err == nil {
			return res, nil
		}
		last = err
		var ue *core.UpstreamError
		if !errors.As(err, &ue) || !ue.Retryable() {
			return res, err
		}
	}
	return res, last
}

func (f *fakeRouter) Open(ctx context.Context, route router.Route, req *core.Request) (core.Stream, router.Result, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	var out core.Stream
	res, err := f.run(route, func(t core.Target) error {
		s, err := f.providers[t.Provider].Open(ctx, f.acct(t.Provider), t.Model, req)
		out = s
		return err
	})
	return out, res, err
}

func (f *fakeRouter) Embed(ctx context.Context, route router.Route, body []byte) ([]byte, core.Usage, router.Result, error) {
	var out []byte
	var usage core.Usage
	res, err := f.run(route, func(t core.Target) error {
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		m["model"] = t.Model
		b, _ := json.Marshal(m)
		r, u, err := f.providers[t.Provider].(core.Embedder).Embed(ctx, f.acct(t.Provider), b)
		out, usage = r, u
		return err
	})
	return out, usage, res, err
}

func (f *fakeRouter) lastReq(t *testing.T) *core.Request {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.reqs) == 0 {
		t.Fatal("router was never called")
	}
	return f.reqs[len(f.reqs)-1]
}

type env struct {
	t   *testing.T
	up  *testupstream.Server
	st  *store.Store
	rt  *fakeRouter
	srv *Server
	ts  *httptest.Server
	app store.App // the app behind key
	key string    // service key secret sent by default
}

func newEnv(t *testing.T, tweak ...func(*config.Config)) *env {
	t.Helper()
	up := testupstream.New()
	t.Cleanup(up.Close)
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	name, model := "Test app", "balanced"
	app, err := st.CreateApp(t.Context(), store.AppInput{Name: &name, DefaultModel: &model})
	if err != nil {
		t.Fatal(err)
	}
	_, key, err := st.CreateKey(t.Context(), store.KeyInput{AppID: app.ID, Name: "test"})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Timeout: 10 * time.Second, FirstByteTimeout: 5 * time.Second, MaxConcurrent: 8}
	for _, f := range tweak {
		f(&cfg)
	}
	rt := &fakeRouter{st: st, base: up.URL(), providers: map[string]core.Provider{
		"anthropic": anthropic.New(up.Client()), "openai": openai.New(up.Client()),
	}}
	srv := New(cfg, st, rt, nil)
	srv.Version = "testsha"
	mux := http.NewServeMux()
	srv.Register(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	t.Cleanup(srv.Shutdown)
	return &env{t: t, up: up, st: st, rt: rt, srv: srv, ts: ts, app: app, key: key}
}

func (e *env) do(method, path string, body any, hdr ...string) *http.Response {
	e.t.Helper()
	resp, err := e.req(context.Background(), method, path, body, hdr...)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

func (e *env) req(ctx context.Context, method, path string, body any, hdr ...string) (*http.Response, error) {
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		r = strings.NewReader(b)
	case []byte:
		r = bytes.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		r = bytes.NewReader(j)
	}
	req, _ := http.NewRequestWithContext(ctx, method, e.ts.URL+path, r)
	req.Header.Set("Authorization", "Bearer "+e.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i+1] == "" {
			req.Header.Del(hdr[i])
		} else {
			req.Header.Set(hdr[i], hdr[i+1])
		}
	}
	return http.DefaultClient.Do(req)
}

func (e *env) post(path string, body any, hdr ...string) *http.Response {
	e.t.Helper()
	return e.do(http.MethodPost, path, body, hdr...)
}

// jsonOf decodes a response body and closes it.
func jsonOf(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("status %d, body %q: %v", resp.StatusCode, b, err)
	}
	return m
}

func errCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	m := jsonOf(t, resp)
	e, _ := m["error"].(map[string]any)
	if e == nil {
		t.Fatalf("no error object in %v", m)
	}
	for _, k := range []string{"message", "type", "param", "code"} {
		if _, ok := e[k]; !ok {
			t.Fatalf("error lacks %q: %v", k, e)
		}
	}
	c, _ := e["code"].(string)
	return c
}

type sseEvent struct {
	Event string
	Data  string
}

// readSSE reads every event (and ": ping" comments as Event ":") until EOF.
func readSSE(t *testing.T, body io.ReadCloser) []sseEvent {
	t.Helper()
	defer body.Close()
	var out []sseEvent
	var cur sseEvent
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if cur != (sseEvent{}) {
				out = append(out, cur)
			}
			cur = sseEvent{}
		case strings.HasPrefix(line, ":"):
			cur.Event = ":"
		case strings.HasPrefix(line, "event: "):
			cur.Event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			cur.Data += strings.TrimPrefix(line, "data: ")
		}
	}
	return out
}

func decode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("bad json %q: %v", s, err)
	}
	return m
}

// events lists the usage events recorded so far, newest first.
func (e *env) events() []store.UsageEventRow {
	e.t.Helper()
	// RecordUsage runs after the handler returns, which can be just after the
	// client has read the response.
	deadline := time.Now().Add(2 * time.Second)
	var rows []store.UsageEventRow
	for {
		rep, err := e.st.Usage(context.Background(), store.UsageFilter{Days: 7})
		if err != nil {
			e.t.Fatal(err)
		}
		rows = rep.Events
		if e.srv.active.Load() == 0 || time.Now().After(deadline) {
			return rows
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (e *env) waitIdle() {
	deadline := time.Now().Add(3 * time.Second)
	for e.srv.active.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
}

var msgs = []map[string]any{{"role": "user", "content": "Hello there"}}

func chatReq(extra map[string]any) map[string]any {
	b := map[string]any{"model": "balanced", "messages": msgs}
	for k, v := range extra {
		if v == nil {
			delete(b, k)
		} else {
			b[k] = v
		}
	}
	return b
}

type storeAppInput = store.AppInput
