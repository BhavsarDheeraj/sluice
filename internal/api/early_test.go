package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
	tu "github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

func allowModels(t *testing.T, e *env, models ...string) {
	t.Helper()
	if _, err := e.st.UpdateApp(t.Context(), e.app.ID, appModels(append(models, "balanced")...)); err != nil {
		t.Fatal(err)
	}
}

// A client that hangs up mid-stream is still metered: the upstream billed the
// prompt and the tokens streamed so far, so budgets must see a cost.
func TestDisconnectMidStreamIsMetered(t *testing.T) {
	for _, tc := range []struct{ provider, model string }{
		{tu.Anthropic, "anthropic/claude-opus-5-5"},
		{tu.OpenAI, "openai/gpt-6.2-sol"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			e := newEnv(t)
			allowModels(t, e, tc.model)
			sc := tu.Text(strings.Split(strings.Repeat("word ", 50), " ")...).WithUsage(tu.Usage{InputTokens: 200000, OutputTokens: 5000})
			sc.ChunkDelay = 50 * time.Millisecond
			e.up.Enqueue(tc.provider, sc)
			ctx, cancel := context.WithCancel(context.Background())
			resp, err := e.req(ctx, http.MethodPost, "/v1/chat/completions", chatReq(map[string]any{"model": tc.model, "stream": true}))
			if err != nil {
				t.Fatal(err)
			}
			br := bufio.NewReader(resp.Body)
			for range 6 {
				if _, err := br.ReadString('\n'); err != nil {
					t.Fatal(err)
				}
			}
			cancel()
			resp.Body.Close()
			e.waitIdle()
			rows := e.events()
			if len(rows) != 1 {
				t.Fatalf("rows = %d", len(rows))
			}
			r := rows[0]
			if r.Status != 499 || r.InputTokens == nil || *r.InputTokens == 0 || r.OutputTokens == nil || *r.OutputTokens == 0 ||
				r.CostMicros == nil || *r.CostMicros == 0 {
				t.Fatalf("status %d input %v output %v cost %v", r.Status, r.InputTokens, r.OutputTokens, r.CostMicros)
			}
			if tc.provider == tu.Anthropic && *r.InputTokens != 200000 {
				t.Errorf("anthropic input = %d, want the message_start count 200000", *r.InputTokens)
			}
		})
	}
}

func TestEstimateInput(t *testing.T) {
	if n := estimateInput(nil); n != 0 {
		t.Fatal(n)
	}
	raw := chatReq(map[string]any{"messages": []any{map[string]any{"role": "user", "content": strings.Repeat("a", 400)}}})
	in := parseChatT(t, raw)
	if n := estimateInput(in.Req); n != 100 {
		t.Fatalf("estimate = %d, want 100", n)
	}
}

// While Open waits (a model thinking), a streaming client gets the SSE
// headers and pings instead of a silent connection.
func TestStreamStartsWhileUpstreamThinks(t *testing.T) {
	e := newEnv(t)
	e.srv.ping = 30 * time.Millisecond
	e.up.Enqueue(tu.Anthropic, tu.Text("late").WithDelay(250*time.Millisecond))
	start := time.Now()
	resp := e.post("/v1/chat/completions", chatReq(map[string]any{"stream": true}))
	if since := time.Since(start); since > 200*time.Millisecond {
		t.Fatalf("headers took %v", since)
	}
	if resp.StatusCode != 200 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d %v", resp.StatusCode, resp.Header)
	}
	evs := readSSE(t, resp.Body)
	var kinds []string
	for _, ev := range evs {
		switch {
		case ev.Event == ":":
			kinds = append(kinds, "ping")
		case ev.Data == "[DONE]":
			kinds = append(kinds, "done")
		case strings.Contains(ev.Data, `"role":"assistant"`):
			kinds = append(kinds, "role")
		case strings.Contains(ev.Data, `"content":"late"`):
			kinds = append(kinds, "text")
		}
	}
	got := strings.Join(kinds, " ")
	if !strings.HasPrefix(got, "role ping") || !strings.HasSuffix(got, "text done") || strings.Count(got, "role") != 1 {
		t.Fatalf("event order %q", got)
	}
}

// An Open that fails after the stream had to start is reported in-band.
func TestStreamStartedThenOpenFails(t *testing.T) {
	e := newEnv(t)
	e.srv.ping = 30 * time.Millisecond
	e.up.Enqueue(tu.Anthropic, tu.Error(400, "", nil).WithDelay(150*time.Millisecond))
	resp := e.post("/v1/chat/completions", chatReq(map[string]any{"stream": true}))
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	evs := readSSE(t, resp.Body)
	last := evs[len(evs)-1]
	if !strings.Contains(last.Data, `"error"`) || strings.Contains(last.Data, "[DONE]") {
		t.Fatalf("last event %+v", last)
	}
	if rows := e.events(); len(rows) != 1 || rows[0].Status != 400 {
		t.Fatalf("rows %+v", rows)
	}
}

func parseChatT(t *testing.T, body map[string]any) *chatInput {
	t.Helper()
	raw, _ := json.Marshal(body)
	in, err := parseChat(raw)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

// slowBody sends a JSON prefix, then blocks until released.
func slowBody(int) (*io.PipeReader, func()) {
	pr, pw := io.Pipe()
	go func() { pw.Write([]byte(`{"model":"balanced","messages":[{"role":"user","content":"`)) }()
	return pr, func() { pw.CloseWithError(io.ErrUnexpectedEOF) }
}

// Request bodies are admitted against a memory budget as their bytes arrive,
// and a rate-limited key is refused before its body is read at all.
func TestBodiesGatedBeforeRead(t *testing.T) {
	post := func(e *env, key string, body io.Reader, size int64) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/v1/chat/completions", body)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = size
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	t.Run("byte budget", func(t *testing.T) {
		e := newEnv(t)
		e.srv.bodies = newByteBudget(3*bodyChunk, 0)
		// Two clients declare 48 MiB and then drip: each holds one chunk
		// for what it has sent, not its declared size.
		for range 2 {
			body, release := slowBody(0)
			defer release()
			go func() {
				req, _ := http.NewRequest(http.MethodPost, e.ts.URL+"/v1/chat/completions", body)
				req.Header.Set("Authorization", "Bearer "+e.key)
				req.Header.Set("Content-Type", "application/json")
				req.ContentLength = 48 << 20
				if resp, err := http.DefaultClient.Do(req); err == nil {
					resp.Body.Close()
				}
			}()
		}
		deadline := time.Now().Add(2 * time.Second)
		for e.srv.bodies.available() > bodyChunk && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := e.srv.bodies.available(); got != bodyChunk {
			t.Fatalf("available %d, want one chunk left", got)
		}
		// A small request still fits, and its share is freed once parsed.
		e.up.Enqueue(tu.Anthropic, tu.Text("ok"))
		if resp := e.post("/v1/chat/completions", chatReq(nil)); resp.StatusCode != 200 {
			t.Fatalf("small request: %d", resp.StatusCode)
		}
		if got := e.srv.bodies.available(); got != bodyChunk {
			t.Fatalf("available after small request %d", got)
		}
		// A body that really needs more than what is left is refused.
		big := `{"model":"balanced","messages":[{"role":"user","content":"` + strings.Repeat("x", 3*bodyChunk) + `"}]}`
		resp := post(e, e.key, strings.NewReader(big), int64(len(big)))
		if resp.StatusCode != 429 || errCode(t, resp) != "gateway_busy" {
			t.Fatalf("big request: %d", resp.StatusCode)
		}
		if got := e.srv.bodies.available(); got != bodyChunk {
			t.Fatalf("available after refused request %d", got)
		}
	})

	t.Run("rpm before body", func(t *testing.T) {
		e := newEnv(t)
		one := 1
		_, key, err := e.st.CreateKey(t.Context(), store.KeyInput{AppID: e.app.ID, Name: "rpm", RPMLimit: &one})
		if err != nil {
			t.Fatal(err)
		}
		e.up.Enqueue(tu.Anthropic, tu.Text("ok"))
		if resp := e.post("/v1/chat/completions", chatReq(nil), "Authorization", "Bearer "+key); resp.StatusCode != 200 {
			t.Fatalf("first: %d", resp.StatusCode)
		}
		body, release := slowBody(1 << 20)
		defer release()
		resp := post(e, key, body, 1<<20) // never finishes uploading
		if resp.StatusCode != 429 || errCode(t, resp) != "rate_limit_exceeded" {
			t.Fatalf("status %d", resp.StatusCode)
		}
	})
}

func TestByteBudget(t *testing.T) {
	b := newByteBudget(100, 50*time.Millisecond)
	r1, err := b.acquire(context.Background(), 70)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.acquire(context.Background(), 40); err == nil {
		t.Fatal("over budget admitted")
	}
	go func() { time.Sleep(10 * time.Millisecond); r1(); r1() }() // double release is a no-op
	r2, err := b.acquire(context.Background(), 1000)              // clamped to the whole budget
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.acquire(context.Background(), 1); err == nil {
		t.Fatal("admitted while the whole budget is held")
	}
	r2()
	if n := b.available(); n != 100 {
		t.Fatalf("free = %d", n)
	}
	hold, _ := b.acquire(context.Background(), 100)
	defer hold()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := b.acquire(ctx, 1); err != context.Canceled {
		t.Fatalf("waiting on a cancelled ctx: %v", err)
	}
}

func (b *byteBudget) available() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.free
}

func TestExpiredKey(t *testing.T) {
	e := newEnv(t)
	exp := time.Now().Add(300 * time.Millisecond).UnixMilli()
	_, key, err := e.st.CreateKey(t.Context(), store.KeyInput{AppID: e.app.ID, Name: "temp", ExpiresAt: &exp})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(time.UnixMilli(exp)) + 50*time.Millisecond)
	resp := e.post("/v1/chat/completions", chatReq(nil), "Authorization", "Bearer "+key)
	if resp.StatusCode != 401 || errCode(t, resp) != "key_expired" {
		t.Fatalf("expired key: %d", resp.StatusCode)
	}
}
