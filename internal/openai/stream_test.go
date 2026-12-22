package openai

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

// sse renders Responses stream events the way OpenAI does: an `event:` line
// named after the JSON "type", a `data:` line, and a blank line.
func sse(events ...string) string {
	var b strings.Builder
	for i, e := range events {
		var v struct{ Type string }
		if err := json.Unmarshal([]byte(e), &v); err != nil {
			panic(err)
		}
		var m map[string]any
		json.Unmarshal([]byte(e), &m)
		m["sequence_number"] = i
		data, _ := json.Marshal(m)
		b.WriteString("event: " + v.Type + "\ndata: " + string(data) + "\n\n")
	}
	return b.String()
}

const (
	evCreated    = `{"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","output":[]}}`
	evInProgress = `{"type":"response.in_progress","response":{"id":"resp_1","object":"response","status":"in_progress","output":[]}}`
	evMsgAdded   = `{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","status":"in_progress","role":"assistant","content":[]}}`
	evPartAdded  = `{"type":"response.content_part.added","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}`
)

type captured struct {
	path   string
	header http.Header
	body   []byte
}

type fake struct {
	status  int
	headers map[string]string
	body    string
}

func serve(t *testing.T, f fake) (*httptest.Server, *captured) {
	t.Helper()
	c := &captured{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.path, c.header = r.URL.Path, r.Header.Clone()
		c.body, _ = io.ReadAll(r.Body)
		for k, v := range f.headers {
			w.Header().Set(k, v)
		}
		if f.status == 0 || f.status == 200 {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		w.WriteHeader(max(f.status, 200))
		io.WriteString(w, f.body)
	}))
	t.Cleanup(srv.Close)
	return srv, c
}

func acct(url string) core.Account {
	return core.Account{ID: "acc1", Provider: "openai", BaseURL: url, APIKey: "sk-test-secret"}
}

func newTestProvider() *Provider {
	p := New(nil)
	p.now = func() time.Time { return time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC) }
	return p
}

func userReq(s string) *core.Request {
	return &core.Request{Messages: []core.Message{{Role: "user", Parts: []core.Part{text(s)}}}}
}

func drain(t *testing.T, s core.Stream) ([]core.Event, error) {
	t.Helper()
	var evs []core.Event
	for {
		ev, err := s.Next()
		if errors.Is(err, io.EOF) {
			return evs, nil
		}
		if err != nil {
			return evs, err
		}
		evs = append(evs, ev)
	}
}

func TestStreamScenarios(t *testing.T) {
	usage := `"usage":{"input_tokens":1200,"input_tokens_details":{"cached_tokens":1024,"cache_write_tokens":100},"output_tokens":57,"output_tokens_details":{"reasoning_tokens":40},"total_tokens":1257}`
	tests := []struct {
		name string
		body string
		want []core.Event
	}{
		{
			name: "text",
			body: sse(evCreated, evInProgress, evMsgAdded, evPartAdded,
				`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"Hello","logprobs":[],"obfuscation":"abc"}`,
				`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":", world"}`,
				`{"type":"response.output_text.done","item_id":"msg_1","output_index":0,"content_index":0,"text":"Hello, world"}`,
				`{"type":"response.content_part.done","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"Hello, world"}}`,
				`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"Hello, world"}]}}`,
				`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"id":"msg_1","type":"message"}],`+usage+`}}`),
			want: []core.Event{
				{Type: core.EvText, Text: "Hello"},
				{Type: core.EvText, Text: ", world"},
				{Type: core.EvUsage, Usage: &core.Usage{InputTokens: 1200, OutputTokens: 57, CachedTokens: 1024, CacheWriteTokens: 100, ReasoningTokens: 40}},
				{Type: core.EvFinish, FinishReason: "stop"},
			},
		},
		{
			name: "reasoning then two function calls with argument deltas",
			body: sse(evCreated, evInProgress,
				`{"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}`,
				`{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"summary_index":0,"delta":"Thinking"}`,
				`{"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"gAAA"}}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","status":"in_progress","arguments":"","call_id":"call_A","name":"get_weather"}}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"{\"city\":"}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":1,"delta":"\"Paris\"}"}`,
				`{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":1,"arguments":"{\"city\":\"Paris\"}"}`,
				`{"type":"response.output_item.done","output_index":1,"item":{"id":"fc_1","type":"function_call","status":"completed","arguments":"{\"city\":\"Paris\"}","call_id":"call_A","name":"get_weather"}}`,
				`{"type":"response.output_item.added","output_index":2,"item":{"id":"fc_2","type":"function_call","status":"in_progress","arguments":"","call_id":"call_B","name":"get_time"}}`,
				`{"type":"response.function_call_arguments.delta","item_id":"fc_2","output_index":2,"delta":"{\"tz\":\"CET\"}"}`,
				`{"type":"response.function_call_arguments.done","item_id":"fc_2","output_index":2,"arguments":"{\"tz\":\"CET\"}"}`,
				`{"type":"response.output_item.done","output_index":2,"item":{"id":"fc_2","type":"function_call","status":"completed","arguments":"{\"tz\":\"CET\"}","call_id":"call_B","name":"get_time"}}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning"},{"type":"function_call"},{"type":"function_call"}],"usage":{"input_tokens":80,"output_tokens":30,"output_tokens_details":{"reasoning_tokens":12}}}}`),
			want: []core.Event{
				{Type: core.EvReasoning, Text: "Thinking"},
				{Type: core.EvToolStart, ToolIndex: 0, ToolID: "call_A", ToolName: "get_weather"},
				{Type: core.EvToolArgs, ToolIndex: 0, Text: `{"city":`},
				{Type: core.EvToolArgs, ToolIndex: 0, Text: `"Paris"}`},
				{Type: core.EvToolStart, ToolIndex: 1, ToolID: "call_B", ToolName: "get_time"},
				{Type: core.EvToolArgs, ToolIndex: 1, Text: `{"tz":"CET"}`},
				{Type: core.EvUsage, Usage: &core.Usage{InputTokens: 80, OutputTokens: 30, ReasoningTokens: 12}},
				{Type: core.EvFinish, FinishReason: "tool_calls"},
			},
		},
		{
			name: "text then function call; args only in done events; empty args",
			body: sse(evCreated, evMsgAdded,
				`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"delta":"Let me check."}`,
				`{"type":"response.output_item.added","output_index":1,"item":{"id":"fc_1","type":"function_call","arguments":"","call_id":"call_X","name":"a"}}`,
				`{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":1,"arguments":"{\"k\":1}"}`,
				`{"type":"response.output_item.added","output_index":2,"item":{"id":"fc_2","type":"function_call","arguments":"","call_id":"call_Y","name":"b"}}`,
				`{"type":"response.output_item.done","output_index":2,"item":{"id":"fc_2","type":"function_call","arguments":"","call_id":"call_Y","name":"b"}}`,
				`{"type":"response.output_item.done","output_index":3,"item":{"id":"fc_3","type":"function_call","arguments":"{\"z\":true}","call_id":"call_Z","name":"c"}}`,
				`{"type":"response.completed","response":{"status":"completed","output":[]}}`),
			want: []core.Event{
				{Type: core.EvText, Text: "Let me check."},
				{Type: core.EvToolStart, ToolIndex: 0, ToolID: "call_X", ToolName: "a"},
				{Type: core.EvToolArgs, ToolIndex: 0, Text: `{"k":1}`},
				{Type: core.EvToolStart, ToolIndex: 1, ToolID: "call_Y", ToolName: "b"},
				{Type: core.EvToolArgs, ToolIndex: 1, Text: `{}`},
				{Type: core.EvToolStart, ToolIndex: 2, ToolID: "call_Z", ToolName: "c"},
				{Type: core.EvToolArgs, ToolIndex: 2, Text: `{"z":true}`},
				{Type: core.EvFinish, FinishReason: "tool_calls"},
			},
		},
		{
			name: "refusal",
			body: sse(evCreated, evMsgAdded,
				`{"type":"response.content_part.added","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"refusal","refusal":""}}`,
				`{"type":"response.refusal.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"I can't help"}`,
				`{"type":"response.refusal.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":" with that."}`,
				`{"type":"response.refusal.done","item_id":"msg_1","output_index":0,"content_index":0,"refusal":"I can't help with that."}`,
				`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message"}],"usage":{"input_tokens":10,"output_tokens":6}}}`),
			want: []core.Event{
				{Type: core.EvRefusal, Text: "I can't help"},
				{Type: core.EvRefusal, Text: " with that."},
				{Type: core.EvUsage, Usage: &core.Usage{InputTokens: 10, OutputTokens: 6}},
				{Type: core.EvFinish, FinishReason: "stop"}, // OpenAI reports a refusal as a normal stop
			},
		},
		{
			name: "incomplete max_output_tokens",
			body: sse(evCreated, evMsgAdded,
				`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"delta":"Once upon"}`,
				`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"message"}],"usage":{"input_tokens":9,"output_tokens":16}}}`),
			want: []core.Event{
				{Type: core.EvText, Text: "Once upon"},
				{Type: core.EvUsage, Usage: &core.Usage{InputTokens: 9, OutputTokens: 16}},
				{Type: core.EvFinish, FinishReason: "length"},
			},
		},
		{
			name: "incomplete max_output_tokens during reasoning only (no content)",
			body: sse(evCreated,
				`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"reasoning"}],"usage":{"input_tokens":9,"output_tokens":16,"output_tokens_details":{"reasoning_tokens":16}}}}`),
			want: []core.Event{
				{Type: core.EvUsage, Usage: &core.Usage{InputTokens: 9, OutputTokens: 16, ReasoningTokens: 16}},
				{Type: core.EvFinish, FinishReason: "length"},
			},
		},
		{
			name: "incomplete content_filter beats tool call",
			body: sse(evCreated,
				`{"type":"response.output_item.added","output_index":0,"item":{"id":"fc_1","type":"function_call","arguments":"","call_id":"c1","name":"f"}}`,
				`{"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"content_filter"},"output":[{"type":"function_call"}]}}`),
			want: []core.Event{
				{Type: core.EvToolStart, ToolIndex: 0, ToolID: "c1", ToolName: "f"},
				{Type: core.EvFinish, FinishReason: "content_filter"},
			},
		},
		{
			name: "crlf line endings, multi-line data, comments, no event names, [DONE] ignored",
			body: ": keepalive\r\n\r\n" +
				"data: {\"type\":\"response.output_text.delta\",\r\ndata: \"delta\":\"hi\"}\r\n\r\n" +
				"data: [DONE]\n\n" +
				"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}",
			want: []core.Event{
				{Type: core.EvText, Text: "hi"},
				{Type: core.EvFinish, FinishReason: "stop"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := serve(t, fake{body: tt.body})
			s, err := newTestProvider().Open(context.Background(), acct(srv.URL), "gpt-6.1-terra", userReq("hi"))
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer s.Close()
			got, err := drain(t, s)
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("events\n got: %+v\nwant: %+v", fmtEvents(got), fmtEvents(tt.want))
			}
			if _, err := s.Next(); !errors.Is(err, io.EOF) {
				t.Errorf("Next after EOF = %v", err)
			}
		})
	}
}

func fmtEvents(evs []core.Event) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		b, _ := json.Marshal(e)
		out[i] = string(b)
	}
	return out
}

func TestOpenSendsRequest(t *testing.T) {
	srv, c := serve(t, fake{
		headers: map[string]string{
			"x-ratelimit-remaining-requests": "4999",
			"x-ratelimit-remaining-tokens":   "987654",
			"x-ratelimit-reset-tokens":       "6m0s",
			"x-ratelimit-reset-requests":     "12ms",
		},
		body: sse(evCreated, `{"type":"response.output_text.delta","delta":"x","output_index":0,"item_id":"m"}`, `{"type":"response.completed","response":{"status":"completed"}}`),
	})
	p := newTestProvider()
	req := userReq("hi")
	req.Stop = []string{"\n\n"}
	s, err := p.Open(context.Background(), acct(srv.URL+"/v1/"), "gpt-6-luna", req)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if c.path != "/v1/responses" {
		t.Errorf("path = %q", c.path)
	}
	for k, want := range map[string]string{
		"Authorization": "Bearer sk-test-secret",
		"User-Agent":    "sluice/1",
		"Content-Type":  "application/json",
		"Accept":        "text/event-stream",
		"Origin":        "",
	} {
		if got := c.header.Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
	var body map[string]any
	if err := json.Unmarshal(c.body, &body); err != nil {
		t.Fatal(err)
	}
	if body["store"] != false || body["stream"] != true || body["model"] != "gpt-6-luna" {
		t.Errorf("body = %s", c.body)
	}
	if _, ok := body["stop"]; ok {
		t.Error("stop forwarded")
	}
	if len(req.Dropped) != 1 || req.Dropped[0] != "stop" {
		t.Errorf("Dropped = %v", req.Dropped)
	}
	want := core.RateLimit{RequestsRemaining: 4999, TokensRemaining: 987654, Reset: p.now().Add(6 * time.Minute)}
	if got := s.RateLimit(); got != want {
		t.Errorf("RateLimit = %+v, want %+v", got, want)
	}
}

func TestRateLimitUnknown(t *testing.T) {
	got := parseRateLimit(http.Header{"X-Ratelimit-Reset-Requests": {"1.5s"}}, time.Unix(100, 0))
	want := core.RateLimit{RequestsRemaining: -1, TokensRemaining: -1, Reset: time.Unix(100, 0).Add(1500 * time.Millisecond)}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestLargeEventLine(t *testing.T) {
	big := strings.Repeat("a", 300<<10) // well past bufio.Scanner's 64 KB limit
	srv, _ := serve(t, fake{body: sse(`{"type":"response.output_text.delta","delta":"`+big+`"}`, `{"type":"response.completed","response":{"status":"completed"}}`)})
	s, err := newTestProvider().Open(context.Background(), acct(srv.URL), "m", userReq("x"))
	if err != nil {
		t.Fatal(err)
	}
	evs, err := drain(t, s)
	if err != nil || len(evs) != 2 || evs[0].Text != big {
		t.Fatalf("err=%v n=%d", err, len(evs))
	}
}

// Errors before the first content-bearing event come out of Open; after it, out of Next.
func TestStreamErrors(t *testing.T) {
	text := `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"delta":"partial"}`
	failed := func(code, msg string) string {
		return `{"type":"response.failed","response":{"status":"failed","error":{"code":"` + code + `","message":"` + msg + `"}}}`
	}
	tests := []struct {
		name     string
		body     string
		inOpen   bool
		kind     core.ErrorKind
		status   int
		code     string
		preCount int // events before the error (Next case)
	}{
		{name: "failed server_error before content", body: sse(evCreated, evInProgress, failed("server_error", "The server had an error")), inOpen: true, kind: core.ErrUnavailable, status: 502, code: "upstream_server_error"},
		{name: "failed rate limit before content", body: sse(evCreated, failed("rate_limit_exceeded", "slow")), inOpen: true, kind: core.ErrRateLimit, status: 429, code: "upstream_rate_limit_exceeded"},
		{name: "failed invalid_prompt before content", body: sse(evCreated, failed("invalid_prompt", "flagged")), inOpen: true, kind: core.ErrClient, status: 400, code: "upstream_invalid_prompt"},
		{name: "failed image error", body: sse(evCreated, failed("image_too_large", "too big")), inOpen: true, kind: core.ErrClient, status: 400, code: "upstream_image_too_large"},
		{name: "failed quota", body: sse(evCreated, failed("insufficient_quota", "quota")), inOpen: true, kind: core.ErrExhausted, status: 429, code: "upstream_insufficient_quota"},
		{name: "failed without error object", body: sse(evCreated, `{"type":"response.failed","response":{"status":"failed"}}`), inOpen: true, kind: core.ErrUnavailable, status: 502, code: "upstream_server_error"},
		{name: "error event top-level fields", body: sse(evCreated, `{"type":"error","code":"rate_limit_exceeded","message":"Rate limit reached","param":null}`), inOpen: true, kind: core.ErrRateLimit, status: 429, code: "upstream_rate_limit_exceeded"},
		{name: "error event nested", body: sse(`{"type":"error","error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"too long","param":"input"}}`), inOpen: true, kind: core.ErrClient, status: 400, code: "upstream_context_length_exceeded"},
		{name: "error event unknown code", body: sse(`{"type":"error","code":"weird","message":"?"}`), inOpen: true, kind: core.ErrUnavailable, status: 502, code: "upstream_weird"},
		{name: "truncated before content", body: sse(evCreated, evInProgress), inOpen: true, kind: core.ErrUnavailable, status: 502, code: "upstream_incomplete"},
		{name: "empty body", body: "", inOpen: true, kind: core.ErrUnavailable, status: 502, code: "upstream_incomplete"},
		{name: "invalid JSON", body: "data: {nope\n\n", inOpen: true, kind: core.ErrUnavailable, status: 502, code: "upstream_invalid_response"},
		{name: "failed after content", body: sse(evCreated, text, failed("server_error", "boom")), kind: core.ErrUnavailable, status: 502, code: "upstream_server_error", preCount: 1},
		{name: "error event after content", body: sse(evCreated, text, `{"type":"error","code":"server_error","message":"x"}`), kind: core.ErrUnavailable, status: 502, code: "upstream_server_error", preCount: 1},
		{name: "truncated after content", body: sse(evCreated, text), kind: core.ErrUnavailable, status: 502, code: "upstream_incomplete", preCount: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := serve(t, fake{body: tt.body})
			s, err := newTestProvider().Open(context.Background(), acct(srv.URL), "m", userReq("x"))
			var evs []core.Event
			if !tt.inOpen {
				if err != nil {
					t.Fatalf("Open: %v", err)
				}
				evs, err = drain(t, s)
				if len(evs) != tt.preCount {
					t.Errorf("events before error = %d, want %d", len(evs), tt.preCount)
				}
				if _, again := s.Next(); again != err {
					t.Errorf("error not sticky: %v then %v", err, again)
				}
			} else if s != nil {
				t.Fatal("Open returned a stream along with an error")
			}
			var ue *core.UpstreamError
			if !errors.As(err, &ue) {
				t.Fatalf("err = %v (%T), want *core.UpstreamError", err, err)
			}
			if ue.Kind != tt.kind || ue.Status != tt.status || ue.Code != tt.code {
				t.Errorf("got kind=%d status=%d code=%q, want %d %d %q", ue.Kind, ue.Status, ue.Code, tt.kind, tt.status, tt.code)
			}
		})
	}
}

// Open must not return until real content arrives: lifecycle events alone
// keep it waiting until the (first-byte) deadline, which yields ErrUnavailable.
func TestOpenWaitsForContent(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sse(evCreated, evInProgress, evMsgAdded))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	s, err := newTestProvider().Open(ctx, acct(srv.URL), "m", userReq("x"))
	if s != nil {
		t.Fatal("Open returned before any content")
	}
	if time.Since(start) < 140*time.Millisecond {
		t.Errorf("Open returned after %v, before the deadline", time.Since(start))
	}
	var ue *core.UpstreamError
	if !errors.As(err, &ue) || ue.Kind != core.ErrUnavailable || ue.Code != "upstream_timeout" {
		t.Fatalf("err = %#v", err)
	}
}

func TestNextReturnsContextErrorMidStream(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sse(`{"type":"response.output_text.delta","delta":"a"}`))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	s, err := newTestProvider().Open(ctx, acct(srv.URL), "m", userReq("x"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if ev, err := s.Next(); err != nil || ev.Text != "a" {
		t.Fatalf("first Next = %+v, %v", ev, err)
	}
	cancel()
	if _, err := s.Next(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next after cancel = %v", err)
	}
}

func TestOpenNetworkError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	_, err := newTestProvider().Open(context.Background(), acct(url), "m", userReq("x"))
	var ue *core.UpstreamError
	if !errors.As(err, &ue) || ue.Kind != core.ErrUnavailable || ue.Status != 0 || ue.Code != "upstream_unavailable" {
		t.Fatalf("err = %#v", err)
	}
	if strings.Contains(ue.Message, "sk-test-secret") {
		t.Error("message leaks the API key")
	}
}

func TestEndpoint(t *testing.T) {
	for base, want := range map[string]string{
		"":                           "https://api.openai.com/v1/responses",
		"https://api.openai.com":     "https://api.openai.com/v1/responses",
		"https://api.openai.com/":    "https://api.openai.com/v1/responses",
		"https://api.openai.com/v1":  "https://api.openai.com/v1/responses",
		"https://api.openai.com/v1/": "https://api.openai.com/v1/responses",
		"http://127.0.0.1:9/proxy":   "http://127.0.0.1:9/proxy/v1/responses",
	} {
		if got := endpoint(base, "/v1/responses"); got != want {
			t.Errorf("endpoint(%q) = %q, want %q", base, got, want)
		}
	}
}

func TestName(t *testing.T) {
	if New(nil).Name() != "openai" {
		t.Fatal("Name")
	}
}

// A response that fails after content was streamed is still billed, so its
// usage comes out of Next before the error.
func TestFailedAfterContentKeepsUsage(t *testing.T) {
	body := sse(evCreated, `{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"delta":"hello"}`,
		`{"type":"response.failed","response":{"status":"failed","error":{"code":"server_error","message":"boom"},"usage":{"input_tokens":1000,"output_tokens":400}}}`)
	srv, _ := serve(t, fake{body: body})
	s, err := newTestProvider().Open(context.Background(), acct(srv.URL), "m", userReq("x"))
	if err != nil {
		t.Fatal(err)
	}
	evs, err := drain(t, s)
	var ue *core.UpstreamError
	if !errors.As(err, &ue) || ue.Code != "upstream_server_error" {
		t.Fatalf("err = %v", err)
	}
	if len(evs) != 2 || evs[1].Type != core.EvUsage || *evs[1].Usage != (core.Usage{InputTokens: 1000, OutputTokens: 400}) {
		t.Fatalf("events %v", fmtEvents(evs))
	}
}

func TestOversizedEventFails(t *testing.T) {
	for name, body := range map[string]string{
		"one line":   "data: " + strings.Repeat("a", maxEventBytes+10) + "\n\n",
		"many lines": strings.Repeat("data: "+strings.Repeat("b", 1<<20)+"\n", 17) + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := serve(t, fake{body: body})
			_, err := newTestProvider().Open(context.Background(), acct(srv.URL), "m", userReq("x"))
			var ue *core.UpstreamError
			if !errors.As(err, &ue) || ue.Kind != core.ErrUnavailable || ue.Code != "upstream_invalid_response" {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// Every SSE event, lifecycle and pings included, reports upstream progress.
func TestOpenReportsProgress(t *testing.T) {
	srv, _ := serve(t, fake{body: sse(evCreated, evInProgress, `{"type":"response.output_text.delta","delta":"a"}`, `{"type":"response.completed","response":{"status":"completed"}}`)})
	var beats atomic.Int32
	ctx := core.WithProgress(context.Background(), func() { beats.Add(1) })
	s, err := newTestProvider().Open(ctx, acct(srv.URL), "m", userReq("x"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := beats.Load(); n != 3 {
		t.Fatalf("progress beats during Open = %d, want 3", n)
	}
}
