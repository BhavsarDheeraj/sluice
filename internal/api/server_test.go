package api

import (
	"bufio"
	"context"
	"database/sql"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/config"
	"github.com/BhavsarDheeraj/sluice/internal/store"
	tu "github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

func ptr[T any](v T) *T { return &v }

func TestGuardsAndRequestErrors(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.PublicOrigins = []string{"https://gw.example.com"} })
	hostReq := func(host string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/v1/chat/completions", strings.NewReader(`{}`))
		req.Host = host
		req.Header.Set("Authorization", "Bearer "+e.key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	if r := hostReq("evil.example.com"); r.StatusCode != 421 || errCode(t, r) != "misdirected_request" {
		t.Errorf("foreign host: %d", r.StatusCode)
	}
	if r := hostReq("gw.example.com"); r.StatusCode != 400 { // allowed host; `{}` lacks a model
		t.Errorf("public host: %d", r.StatusCode)
	}
	e.up.SetDefault(tu.Anthropic, ptr(tu.Text("ok")))
	cases := []struct {
		name   string
		method string
		path   string
		body   any
		hdr    []string
		status int
		code   string
	}{
		{"origin", "POST", "/v1/chat/completions", chatReq(nil), []string{"Origin", "https://app.example.com"}, 403, "cors_not_allowed"},
		{"origin on models", "GET", "/v1/models", nil, []string{"Origin", "https://app.example.com"}, 403, "cors_not_allowed"},
		{"no auth", "POST", "/v1/chat/completions", chatReq(nil), []string{"Authorization", ""}, 401, "invalid_api_key"},
		{"wrong key", "POST", "/v1/chat/completions", chatReq(nil), []string{"Authorization", "Bearer wrong-key-0123456789"}, 401, "invalid_api_key"},
		{"x-api-key", "POST", "/v1/chat/completions", chatReq(nil), []string{"Authorization", "", "X-Api-Key", e.key}, 200, ""},
		{"charset ok", "POST", "/v1/chat/completions", chatReq(nil), []string{"Content-Type", "application/json; charset=utf-8"}, 200, ""},
		{"text/plain", "POST", "/v1/chat/completions", chatReq(nil), []string{"Content-Type", "text/plain"}, 415, "unsupported_media_type"},
		{"bad json", "POST", "/v1/chat/completions", "{", nil, 400, "invalid_json"},
		{"unknown endpoint", "POST", "/v1/completions", chatReq(nil), nil, 404, "not_found"},
		{"GET chat", "GET", "/v1/chat/completions", nil, nil, 405, "method_not_allowed"},
		{"unknown model", "POST", "/v1/chat/completions", chatReq(map[string]any{"model": "nope"}), nil, 404, "model_not_found"},
		{"embedding model on chat", "POST", "/v1/chat/completions", chatReq(map[string]any{"model": "embed"}), nil, 400, "invalid_model"},
		{"chat model on embeddings", "POST", "/v1/embeddings", map[string]any{"model": "balanced", "input": "x"}, nil, 400, "invalid_model"},
		{"embeddings without input", "POST", "/v1/embeddings", map[string]any{"model": "embed"}, nil, 400, "missing_required_parameter"},
		{"responses store", "POST", "/v1/responses", map[string]any{"model": "balanced", "input": "x", "store": true}, nil, 400, "unsupported_parameter"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := e.do(tc.method, tc.path, tc.body, tc.hdr...)
			if resp.StatusCode != tc.status {
				t.Fatalf("status %d, want %d: %v", resp.StatusCode, tc.status, jsonOf(t, resp))
			}
			if tc.code == "" {
				resp.Body.Close()
				return
			}
			if got := errCode(t, resp); got != tc.code {
				t.Errorf("code %q, want %q", got, tc.code)
			}
		})
	}
}

func TestBodyTooLarge(t *testing.T) {
	e := newEnv(t)
	big := `{"model":"balanced","messages":[{"role":"user","content":"` + strings.Repeat("a", maxBodyBytes) + `"}]}`
	resp := e.post("/v1/chat/completions", big)
	if resp.StatusCode != 413 || errCode(t, resp) != "request_too_large" {
		t.Errorf("status %d", resp.StatusCode)
	}
}

func TestUsageRecording(t *testing.T) {
	e := newEnv(t)
	e.up.Enqueue(tu.Anthropic, tu.Text("hi").WithUsage(tu.Usage{InputTokens: 1000, OutputTokens: 100, CacheReadTokens: 200}))
	resp := e.post("/v1/chat/completions", chatReq(map[string]any{"stream": true}))
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	e.waitIdle()
	rows := e.events()
	if len(rows) != 1 {
		t.Fatalf("rows %d", len(rows))
	}
	r := rows[0].UsageEvent
	if r.AppID != e.app.ID || r.Model != "balanced" || r.Provider != "anthropic" || r.UpstreamModel != "claude-sonnet-5-5" ||
		r.AccountID != "acct_anthropic" || r.Attempts != 1 || r.Status != 200 || !r.Stream || r.ID != resp.Header.Get("X-Request-Id") {
		t.Errorf("row %+v", r)
	}
	if r.InputTokens == nil || *r.InputTokens != 1200 || *r.CachedTokens != 200 || *r.OutputTokens != 100 || *r.TotalTokens != 1300 {
		t.Errorf("tokens %v %v %v", r.InputTokens, r.CachedTokens, r.TotalTokens)
	}
	if r.CostMicros == nil || *r.CostMicros <= 0 {
		t.Errorf("cost %v", r.CostMicros)
	}
	// An authenticated failure records exactly one row; an unauthenticated one none.
	e.post("/v1/chat/completions", chatReq(map[string]any{"n": 3})).Body.Close()
	e.post("/v1/chat/completions", chatReq(nil), "Authorization", "Bearer nope-nope-nope-nope").Body.Close()
	e.waitIdle()
	rows = e.events()
	if len(rows) != 2 || rows[0].Status != 400 || rows[0].ErrorCode != "unsupported_parameter" || rows[0].InputTokens != nil {
		t.Errorf("rows %+v", rows)
	}
}

func TestUpstreamErrorsBeforeStream(t *testing.T) {
	cases := []struct {
		name       string
		scripts    map[string]tu.Script
		stream     bool
		status     int
		retryAfter string
	}{
		{"all rate limited", map[string]tu.Script{tu.Anthropic: tu.RateLimited(7 * time.Second), tu.OpenAI: tu.RateLimited(7 * time.Second)}, true, 429, "7"},
		{"failover to openai", map[string]tu.Script{tu.Anthropic: tu.Overloaded(), tu.OpenAI: tu.Text("from openai")}, false, 200, ""},
		{"client error, no failover", map[string]tu.Script{tu.Anthropic: tu.Error(400, "", nil)}, true, 400, ""},
		{"upstream 500s", map[string]tu.Script{tu.Anthropic: tu.Error(500, "", nil), tu.OpenAI: tu.Error(503, "", nil)}, false, 502, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			for p, s := range tc.scripts {
				e.up.Enqueue(p, s)
			}
			resp := e.post("/v1/chat/completions", chatReq(map[string]any{"stream": tc.stream}))
			if resp.StatusCode != tc.status {
				t.Fatalf("status %d: %v", resp.StatusCode, jsonOf(t, resp))
			}
			if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
				t.Errorf("content-type %q", ct)
			}
			if got := resp.Header.Get("Retry-After"); got != tc.retryAfter {
				t.Errorf("retry-after %q", got)
			}
			if tc.status == 200 {
				if resp.Header.Get("X-Gateway-Upstream") != "openai" {
					t.Errorf("upstream %q", resp.Header.Get("X-Gateway-Upstream"))
				}
				resp.Body.Close()
				e.waitIdle()
				if r := e.events()[0]; r.Attempts != 2 || r.Provider != "openai" {
					t.Errorf("row %+v", r)
				}
				return
			}
			if errCode(t, resp) == "" {
				t.Error("no code")
			}
		})
	}
}

func TestChatMidStreamError(t *testing.T) {
	for _, mode := range []string{tu.MidStreamErr, tu.MidStreamDrop} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t)
			sc := tu.Text("partial ", "answer")
			sc.MidStream = mode
			e.up.Enqueue(tu.Anthropic, sc)
			resp := e.post("/v1/chat/completions", chatReq(map[string]any{"stream": true}))
			evs := readSSE(t, resp.Body)
			last := evs[len(evs)-1]
			if slices.ContainsFunc(evs, func(ev sseEvent) bool { return ev.Data == "[DONE]" }) {
				t.Error("[DONE] after an error")
			}
			m := decode(t, last.Data)
			er, ok := m["error"].(map[string]any)
			if !ok || er["message"] == "" || er["code"] == nil {
				t.Fatalf("last event %v", last)
			}
			e.waitIdle()
			if r := e.events()[0]; r.Status < 500 || r.ErrorCode == "" {
				t.Errorf("row %+v", r)
			}
		})
	}
}

func TestUpstreamIncomplete(t *testing.T) {
	e := newEnv(t)
	sc := tu.Text("cut")
	sc.MidStream = tu.MidStreamDrop
	e.up.Enqueue(tu.Anthropic, sc)
	resp := e.post("/v1/chat/completions", chatReq(nil))
	if resp.StatusCode < 500 {
		t.Errorf("non-stream truncated reply gave %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestClientDisconnect(t *testing.T) {
	e := newEnv(t)
	sc := tu.Text("a ", "b ", "c ", "d ")
	sc.ChunkDelay = 300 * time.Millisecond
	e.up.Enqueue(tu.Anthropic, sc)
	ctx, cancel := context.WithCancel(t.Context())
	resp, err := e.req(ctx, http.MethodPost, "/v1/chat/completions", chatReq(map[string]any{"stream": true}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bufio.NewReader(resp.Body).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	cancel()
	resp.Body.Close()
	e.waitIdle()
	if r := e.events()[0]; r.Status != 499 || r.ErrorCode != "client_disconnected" {
		t.Errorf("row %+v", r.UsageEvent)
	}
}

func TestTimeout(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Timeout = 300 * time.Millisecond })
	e.up.Enqueue(tu.Anthropic, tu.Text("late").WithDelay(2*time.Second))
	start := time.Now()
	resp := e.post("/v1/chat/completions", chatReq(nil))
	if resp.StatusCode != 504 || errCode(t, resp) != "gateway_timeout" || time.Since(start) > 1500*time.Millisecond {
		t.Errorf("status %d after %s", resp.StatusCode, time.Since(start))
	}
	// Mid-stream: the error goes in-band.
	sc := tu.Text("a", "b", "c")
	sc.ChunkDelay = time.Second
	e.up.Enqueue(tu.Anthropic, sc)
	resp = e.post("/v1/chat/completions", chatReq(map[string]any{"stream": true}))
	evs := readSSE(t, resp.Body)
	if er, _ := decode(t, evs[len(evs)-1].Data)["error"].(map[string]any); er["code"] != "gateway_timeout" {
		t.Errorf("last %v", evs[len(evs)-1])
	}
	e.waitIdle()
	if r := e.events(); r[0].Status != 504 || r[1].Status != 504 {
		t.Errorf("rows %+v", r)
	}
}

func TestConcurrencyQueue(t *testing.T) {
	for _, tc := range []struct {
		name   string
		queue  time.Duration
		status int
	}{{"busy", 0, 429}, {"queued", 3 * time.Second, 200}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, func(c *config.Config) { c.MaxConcurrent, c.QueueTimeout = 1, tc.queue })
			e.up.Enqueue(tu.Anthropic, tu.Text("slow").WithDelay(500*time.Millisecond), tu.Text("fast"))
			done := make(chan int)
			go func() {
				r, err := e.req(context.Background(), http.MethodPost, "/v1/chat/completions", chatReq(nil))
				if err == nil {
					r.Body.Close()
					done <- r.StatusCode
				}
				close(done)
			}()
			for e.srv.active.Load() == 0 || e.up.Pending(tu.Anthropic) == 2 {
				time.Sleep(5 * time.Millisecond)
			}
			resp := e.post("/v1/chat/completions", chatReq(nil))
			if resp.StatusCode != tc.status {
				t.Errorf("second %d", resp.StatusCode)
			}
			if tc.status == 429 {
				if resp.Header.Get("Retry-After") == "" || errCode(t, resp) != "gateway_busy" {
					t.Error("busy response lacks retry-after or code")
				}
			} else {
				resp.Body.Close()
			}
			if s := <-done; s != 200 {
				t.Errorf("first %d", s)
			}
		})
	}
}

type fixture struct {
	app            store.App
	user, inactive store.AppUser
	svc, personal  string // key secrets
}

func newFixture(t *testing.T, e *env, keyIn store.KeyInput) fixture {
	t.Helper()
	ctx := t.Context()
	app, err := e.st.CreateApp(ctx, store.AppInput{Name: ptr("Studio")})
	if err != nil {
		t.Fatal(err)
	}
	user, err := e.st.CreateAppUser(ctx, store.AppUserInput{AppID: &app.ID, Name: ptr("Alex"), ExternalID: ptr("alex-123")})
	if err != nil {
		t.Fatal(err)
	}
	inactive, err := e.st.CreateAppUser(ctx, store.AppUserInput{AppID: &app.ID, Name: ptr("Gone"), ExternalID: ptr("gone"), Active: ptr(false)})
	if err != nil {
		t.Fatal(err)
	}
	keyIn.AppID, keyIn.Name = app.ID, "svc"
	_, svc, err := e.st.CreateKey(ctx, keyIn)
	if err != nil {
		t.Fatal(err)
	}
	_, personal, err := e.st.CreateKey(ctx, store.KeyInput{AppID: app.ID, UserID: &user.ID, Name: "alex"})
	if err != nil {
		t.Fatal(err)
	}
	return fixture{app: app, user: user, inactive: inactive, svc: svc, personal: personal}
}

func TestUserAttribution(t *testing.T) {
	e := newEnv(t)
	f := newFixture(t, e, store.KeyInput{})
	e.up.SetDefault(tu.Anthropic, ptr(tu.Text("ok")))
	for _, tc := range []struct {
		name, key, user string
		status          int
		userID          string
	}{
		{"service key names a user", f.svc, "alex-123", 200, f.user.ID},
		{"by internal id", f.svc, f.user.ID, 200, f.user.ID},
		{"unknown user stays unattributed", f.svc, "opaque-hash", 200, ""},
		{"inactive user", f.svc, "gone", 403, f.inactive.ID},
		{"user-bound key, own user", f.personal, "alex-123", 200, f.user.ID},
		{"user-bound key, no user field", f.personal, "", 200, f.user.ID},
		{"user-bound key, other user", f.personal, "gone", 403, f.user.ID},
		{"user-bound key, unknown user", f.personal, "someone", 403, f.user.ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extra := map[string]any{}
			if tc.user != "" {
				extra["user"] = tc.user
			}
			resp := e.post("/v1/chat/completions", chatReq(extra), "Authorization", "Bearer "+tc.key)
			if resp.StatusCode != tc.status {
				t.Fatalf("status %d: %v", resp.StatusCode, jsonOf(t, resp))
			}
			if tc.status == 403 && errCode(t, resp) != "user_not_allowed" {
				t.Error("code")
			}
			resp.Body.Close()
			e.waitIdle()
			r := e.events()[0]
			got := ""
			if r.UserID != nil {
				got = *r.UserID
			}
			if tc.status == 403 {
				return // the refused user is never attributed; only the key's own
			}
			if got != tc.userID || r.AppID != f.app.ID || r.KeyID == nil {
				t.Errorf("row user %q app %q", got, r.AppID)
			}
		})
	}
}

func TestRPMLimit(t *testing.T) {
	e := newEnv(t)
	f := newFixture(t, e, store.KeyInput{RPMLimit: ptr(2)})
	e.up.SetDefault(tu.Anthropic, ptr(tu.Text("ok")))
	for i := range 3 {
		resp := e.post("/v1/chat/completions", chatReq(nil), "Authorization", "Bearer "+f.svc)
		if i < 2 {
			if resp.StatusCode != 200 {
				t.Fatalf("request %d: %d", i, resp.StatusCode)
			}
			resp.Body.Close()
			continue
		}
		ra := resp.Header.Get("Retry-After")
		if resp.StatusCode != 429 || errCode(t, resp) != "rate_limit_exceeded" || ra == "" || ra == "0" {
			t.Errorf("third: %d retry-after %q", resp.StatusCode, ra)
		}
	}
	// Another key of the same app is not limited by this key's RPM.
	resp := e.post("/v1/chat/completions", chatReq(nil), "Authorization", "Bearer "+f.personal)
	if resp.StatusCode != 200 {
		t.Errorf("other key: %d", resp.StatusCode)
	}
	resp.Body.Close()
}

func TestRateLimiterWindow(t *testing.T) {
	var l rateLimiter
	t0 := time.Unix(1_800_000_000, 0) // a minute boundary
	c := []rpmCheck{{id: "k", what: "API key", limit: 1}, {id: "a", what: "app", limit: 2}}
	if ok, _, _ := l.allow(t0, c...); !ok {
		t.Fatal("first refused")
	}
	if ok, wait, what := l.allow(t0.Add(20*time.Second), c...); ok || wait != 40 || what != "API key" {
		t.Errorf("second: %v %d %s", ok, wait, what)
	}
	// The refused request counted against nothing, so the app still has room.
	if ok, _, _ := l.allow(t0.Add(21*time.Second), rpmCheck{id: "a", limit: 2}); !ok {
		t.Error("app limit consumed by a refused request")
	}
	if ok, _, _ := l.allow(t0.Add(60*time.Second), c...); !ok {
		t.Error("new window refused")
	}
}

func TestBudgets(t *testing.T) {
	for _, tc := range []struct {
		name, what string
		setup      func(*testing.T, *env, fixture)
		keyIn      store.KeyInput
	}{
		{"key", "API key", nil, store.KeyInput{MonthlyBudgetMicros: ptr(int64(1))}},
		{"app", "app", func(t *testing.T, e *env, f fixture) {
			if _, err := e.st.UpdateApp(t.Context(), f.app.ID, store.AppInput{MonthlyBudgetMicros: &sql.Null[int64]{V: 1, Valid: true}}); err != nil {
				t.Fatal(err)
			}
		}, store.KeyInput{}},
		{"user", "user", func(t *testing.T, e *env, f fixture) {
			if _, err := e.st.UpdateAppUser(t.Context(), f.user.ID, store.AppUserInput{MonthlyBudgetMicros: &sql.Null[int64]{V: 1, Valid: true}}); err != nil {
				t.Fatal(err)
			}
		}, store.KeyInput{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			f := newFixture(t, e, tc.keyIn)
			if tc.setup != nil {
				tc.setup(t, e, f)
			}
			e.up.SetDefault(tu.Anthropic, ptr(tu.Text("ok").WithUsage(tu.Usage{InputTokens: 100, OutputTokens: 10})))
			post := func() *http.Response {
				return e.post("/v1/chat/completions", chatReq(map[string]any{"user": "alex-123"}), "Authorization", "Bearer "+f.svc)
			}
			if r := post(); r.StatusCode != 200 {
				t.Fatalf("first %d", r.StatusCode)
			} else {
				r.Body.Close()
			}
			e.waitIdle()
			resp := post()
			if resp.StatusCode != 429 {
				t.Fatalf("second %d", resp.StatusCode)
			}
			m := jsonOf(t, resp)["error"].(map[string]any)
			if m["code"] != "budget_exceeded" || !strings.Contains(m["message"].(string), "The "+tc.what+" monthly budget") {
				t.Errorf("error %v", m)
			}
		})
	}
}

func TestEmbeddings(t *testing.T) {
	e := newEnv(t)
	resp := e.post("/v1/embeddings", map[string]any{"model": "embed", "input": []string{"a", "b"}, "dimensions": 8})
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Upstream") != "openai" || !strings.HasPrefix(resp.Header.Get("X-Request-Id"), "emb-") {
		t.Fatalf("status %d %v", resp.StatusCode, resp.Header)
	}
	m := jsonOf(t, resp)
	if m["model"] != "embed" || len(m["data"].([]any)) != 2 {
		t.Errorf("body %v", m)
	}
	if len(m["data"].([]any)[0].(map[string]any)["embedding"].([]any)) != 8 {
		t.Error("dimensions not forwarded")
	}
	up := e.up.Requests(tu.OpenAI)[0]
	if up.Path != "/v1/embeddings" || up.Body["model"] != "text-embedding-3-small" || up.Body["dimensions"] != 8.0 {
		t.Errorf("upstream %v %v", up.Path, up.Body)
	}
	e.waitIdle()
	r := e.events()[0]
	pt := int(m["usage"].(map[string]any)["prompt_tokens"].(float64))
	if r.Model != "embed" || r.UpstreamModel != "text-embedding-3-small" || r.InputTokens == nil || *r.InputTokens != pt || r.Status != 200 {
		t.Errorf("row %+v", r.UsageEvent)
	}
}

func TestModels(t *testing.T) {
	e := newEnv(t)
	resp := e.do(http.MethodGet, "/v1/models", nil)
	m := jsonOf(t, resp)
	var ids []string
	for _, d := range m["data"].([]any) {
		d := d.(map[string]any)
		ids = append(ids, d["id"].(string))
		if d["object"] != "model" || d["owned_by"] != "gateway" {
			t.Errorf("entry %v", d)
		}
	}
	for _, want := range []string{"default", "balanced", "best", "fast", "embed", "embed-large"} {
		if !slices.Contains(ids, want) {
			t.Errorf("missing %s in %v", want, ids)
		}
	}
	if m["object"] != "list" || ids[0] != "default" {
		t.Errorf("%v", m)
	}
	// An app restricted to one alias sees only it (plus default).
	if _, err := e.st.UpdateApp(t.Context(), e.app.ID, store.AppInput{AllowedModels: &[]string{"balanced", "openai/*"}}); err != nil {
		t.Fatal(err)
	}
	m = jsonOf(t, e.do(http.MethodGet, "/v1/models", nil))
	ids = nil
	for _, d := range m["data"].([]any) {
		ids = append(ids, d.(map[string]any)["id"].(string))
	}
	if !slices.Equal(ids, []string{"default", "balanced"}) {
		t.Errorf("restricted ids %v", ids)
	}
	if r := e.do(http.MethodGet, "/v1/models", nil, "Authorization", ""); r.StatusCode != 401 {
		t.Errorf("unauthenticated %d", r.StatusCode)
	}
}

func TestHealth(t *testing.T) {
	e := newEnv(t)
	m := jsonOf(t, e.do(http.MethodGet, "/health", nil, "Authorization", ""))
	if m["status"] != "ok" || m["version"] != "testsha" || m["active_requests"] != 0.0 {
		t.Errorf("%v", m)
	}
	if r := e.do(http.MethodHead, "/health", nil); r.StatusCode != 200 {
		t.Errorf("HEAD %d", r.StatusCode)
	}
	if r := e.do(http.MethodPost, "/health", nil); r.StatusCode != 405 {
		t.Errorf("POST %d", r.StatusCode)
	}
	if m := jsonOf(t, e.do(http.MethodGet, "/health?deep=1", nil)); m["status"] != "ok" {
		t.Errorf("deep %v", m)
	}
	e.st.Close()
	if r := e.do(http.MethodGet, "/health?deep=1", nil); r.StatusCode != 503 {
		t.Errorf("deep with a closed database: %d", r.StatusCode)
	}
}

func TestPing(t *testing.T) {
	e := newEnv(t)
	e.srv.ping = 30 * time.Millisecond
	sc := tu.Text("a", "b")
	sc.ChunkDelay = 200 * time.Millisecond
	e.up.Enqueue(tu.Anthropic, sc)
	resp := e.post("/v1/chat/completions", chatReq(map[string]any{"stream": true}))
	evs := readSSE(t, resp.Body)
	if !slices.ContainsFunc(evs, func(ev sseEvent) bool { return ev.Event == ":" }) {
		t.Error("no ping comment while idle")
	}
	if evs[len(evs)-1].Data != "[DONE]" {
		t.Error("stream did not finish")
	}
}

func TestShutdown(t *testing.T) {
	e := newEnv(t)
	e.srv.grace = 100 * time.Millisecond
	sc := tu.Text("a ", "b ", "c ")
	sc.ChunkDelay = time.Second
	e.up.Enqueue(tu.Anthropic, sc)
	resp := e.post("/v1/chat/completions", chatReq(map[string]any{"stream": true}))
	got := make(chan []sseEvent)
	go func() { got <- readSSE(t, resp.Body) }()
	for e.srv.active.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	start := time.Now()
	e.srv.Shutdown()
	if d := time.Since(start); d > 900*time.Millisecond {
		t.Errorf("shutdown took %s", d)
	}
	evs := <-got
	if er, _ := decode(t, evs[len(evs)-1].Data)["error"].(map[string]any); er["code"] != "server_shutting_down" {
		t.Errorf("last %v", evs[len(evs)-1])
	}
	r := e.post("/v1/chat/completions", chatReq(nil))
	if r.StatusCode != 503 || errCode(t, r) != "server_shutting_down" {
		t.Errorf("after shutdown %d", r.StatusCode)
	}
	if rows := e.events(); rows[0].Status != 503 {
		t.Errorf("row %+v", rows[0].UsageEvent)
	}
}
