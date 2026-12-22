package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

// fakeUpstream replays an SSE transcript (or an error response) and records what it received.
type fakeUpstream struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	headers http.Header
	body    map[string]any
	path    string
}

func newFake(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) *fakeUpstream {
	f := &fakeUpstream{t: t}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.headers, f.path = r.Header.Clone(), r.URL.Path
		_ = json.Unmarshal(b, &f.body)
		f.mu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func replay(t *testing.T, file string, extra http.Header) func(http.ResponseWriter, *http.Request) {
	data, err := os.ReadFile(filepath.Join("testdata", "sse", file))
	if err != nil {
		t.Fatal(err)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		for k, v := range extra {
			w.Header()[k] = v
		}
		w.Header().Set("content-type", "text/event-stream")
		w.WriteHeader(200)
		w.Write(data)
	}
}

func (f *fakeUpstream) account() core.Account {
	return core.Account{ID: "acct1", Provider: "anthropic", BaseURL: f.srv.URL + "/", APIKey: "sk-ant-test"}
}

func baseRequest() *core.Request {
	return &core.Request{
		Messages: []core.Message{msg("user", text("hi"))},
		Tools:    []core.Tool{weatherTool, timeTool},
	}
}

func describe(ev core.Event) string {
	switch ev.Type {
	case core.EvText:
		return "text:" + ev.Text
	case core.EvToolStart:
		return fmt.Sprintf("tool_start:%d:%s:%s", ev.ToolIndex, ev.ToolID, ev.ToolName)
	case core.EvToolArgs:
		return fmt.Sprintf("tool_args:%d:%s", ev.ToolIndex, ev.Text)
	case core.EvFinish:
		return "finish:" + ev.FinishReason
	case core.EvUsage:
		u := ev.Usage
		return fmt.Sprintf("usage:in=%d,out=%d,cached=%d,write=%d", u.InputTokens, u.OutputTokens, u.CachedTokens, u.CacheWriteTokens)
	}
	return fmt.Sprintf("event:%d", ev.Type)
}

func drain(t *testing.T, s core.Stream) ([]string, error) {
	t.Helper()
	var out []string
	for {
		ev, err := s.Next()
		if err != nil {
			return out, err
		}
		out = append(out, describe(ev))
	}
}

func TestStreamTranscripts(t *testing.T) {
	cases := []struct {
		file    string
		want    []string
		wantErr core.ErrorKind // 0 = clean io.EOF
	}{
		{"text.sse", []string{"text:Hello", "text:, <world> & \"friends\"\n", "usage:in=2572,out=15,cached=2000,write=100", "finish:stop"}, 0},
		{"tools.sse", []string{
			"text:Let me check both.",
			"tool_start:0:toolu_01T1x1fJ34qAmk2tNTrN7Up6:get.weather",
			`tool_args:0:{"city":`,
			`tool_args:0: "Paris"}`,
			"tool_start:1:toolu_02Abc:get_time",
			"tool_args:1:{}",
			"usage:in=900,out=89,cached=0,write=0",
			"finish:tool_calls",
		}, 0},
		{"refusal_crlf.sse", []string{"text:I can", "text:not help.", "usage:in=7,out=4,cached=0,write=0", "finish:content_filter"}, 0},
		{"max_tokens_no_content.sse", []string{"usage:in=30,out=16000,cached=0,write=0", "finish:length"}, 0},
		{"error_after_content.sse", []string{"text:Partial", "usage:in=50,out=1,cached=0,write=0"}, core.ErrUnavailable},
		{"truncated.sse", []string{"text:Cut", "usage:in=5,out=1,cached=0,write=0"}, core.ErrUnavailable},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			f := newFake(t, replay(t, c.file, nil))
			s, err := New(f.srv.Client()).Open(context.Background(), f.account(), "claude-opus-5-5", baseRequest())
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer s.Close()
			got, err := drain(t, s)
			if !slices.Equal(got, c.want) {
				t.Errorf("events\n got  %q\n want %q", got, c.want)
			}
			if c.wantErr == 0 {
				if err != io.EOF {
					t.Fatalf("err = %v, want io.EOF", err)
				}
			} else {
				var ue *core.UpstreamError
				if !errors.As(err, &ue) || ue.Kind != c.wantErr {
					t.Fatalf("err = %#v, want kind %d", err, c.wantErr)
				}
			}
			if _, err2 := s.Next(); err2 != err {
				t.Errorf("terminal error not sticky: %v then %v", err, err2)
			}
		})
	}
}

func TestErrorAfterContentDetails(t *testing.T) {
	f := newFake(t, replay(t, "error_after_content.sse", nil))
	s, err := New(f.srv.Client()).Open(context.Background(), f.account(), "claude-sonnet-5-5", baseRequest())
	if err != nil {
		t.Fatal(err)
	}
	_, err = drain(t, s)
	ue := err.(*core.UpstreamError)
	if ue.Status != 500 || ue.Type != "api_error" || ue.Code != "upstream_api_error" || ue.Message != "Internal server error" {
		t.Fatalf("%#v", ue)
	}
}

func TestOpenErrorBeforeContent(t *testing.T) {
	cases := []struct {
		name    string
		handler func(http.ResponseWriter, *http.Request)
		kind    core.ErrorKind
		status  int
		code    string
		retry   time.Duration
	}{
		{"error event", nil, core.ErrUnavailable, 529, "upstream_overloaded_error", 0},
		{"stream ends before content", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "text/event-stream")
			io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\nevent: ping\ndata: {\"type\":\"ping\"}\n\n")
		}, core.ErrUnavailable, 0, "upstream_bad_stream", 0},
		{"malformed event", func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "event: message_start\ndata: {not json\n\n")
		}, core.ErrUnavailable, 0, "upstream_bad_stream", 0},
		{"rate limited in stream", func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, `data: {"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`+"\n\n")
		}, core.ErrRateLimit, 429, "upstream_rate_limit_error", 0},
		{"429 response", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("retry-after", "7")
			w.WriteHeader(429)
			w.Write(errBody("rate_limit_error", "Number of request tokens has exceeded your per-minute rate limit", ""))
		}, core.ErrRateLimit, 429, "upstream_rate_limit_error", 7 * time.Second},
		{"401 response", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(401)
			w.Write(errBody("authentication_error", "invalid x-api-key", ""))
		}, core.ErrAuth, 401, "upstream_authentication_error", 0},
		{"400 credit response", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(400)
			w.Write(errBody("invalid_request_error", "Your credit balance is too low to access the Anthropic API.", ""))
		}, core.ErrExhausted, 400, "upstream_invalid_request_error", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := c.handler
			if h == nil {
				h = replay(t, "error_before_content.sse", nil)
			}
			f := newFake(t, h)
			s, err := New(f.srv.Client()).Open(context.Background(), f.account(), "claude-sonnet-5-5", baseRequest())
			if s != nil {
				t.Fatal("stream returned with error")
			}
			var ue *core.UpstreamError
			if !errors.As(err, &ue) || ue.Kind != c.kind || ue.Status != c.status || ue.Code != c.code || ue.RetryAfter != c.retry {
				t.Fatalf("err = %#v", err)
			}
		})
	}
}

func TestNetworkErrors(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	_, err := New(nil).Open(context.Background(), core.Account{BaseURL: url, APIKey: "k"}, "claude-haiku-5-5", baseRequest())
	ue, ok := err.(*core.UpstreamError)
	if !ok || ue.Kind != core.ErrUnavailable || ue.Code != "upstream_network_error" || strings.Contains(ue.Message, "k\"") {
		t.Fatalf("err = %#v", err)
	}
}

// Open must not return until real content arrives, and a first-byte deadline
// that passes before then is an ErrUnavailable timeout.
func TestOpenWaitsForFirstContent(t *testing.T) {
	release := make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		fl := w.(http.Flusher)
		io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":3}}}\n\n"+
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\"}}\n\n"+
			"event: ping\ndata: {\"type\":\"ping\"}\n\n")
		fl.Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		io.WriteString(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n"+
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"late\"}}\n\n"+
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n"+
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	})
	p := New(f.srv.Client())

	t.Run("blocks until content", func(t *testing.T) {
		type result struct {
			s   core.Stream
			err error
		}
		done := make(chan result, 1)
		go func() {
			s, err := p.Open(context.Background(), f.account(), "claude-sonnet-5-5", baseRequest())
			done <- result{s, err}
		}()
		select {
		case r := <-done:
			t.Fatalf("Open returned before first content: %v", r.err)
		case <-time.After(150 * time.Millisecond):
		}
		once.Do(func() { close(release) })
		r := <-done
		if r.err != nil {
			t.Fatal(r.err)
		}
		defer r.s.Close()
		got, err := drain(t, r.s)
		want := []string{"text:late", "usage:in=3,out=2,cached=0,write=0", "finish:stop"}
		if err != io.EOF || !slices.Equal(got, want) {
			t.Fatalf("got %q, %v", got, err)
		}
	})

	t.Run("first-byte deadline", func(t *testing.T) {
		release2 := make(chan struct{})
		defer close(release2)
		f2 := newFake(t, func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-release2:
			case <-r.Context().Done():
			}
		})
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err := New(f2.srv.Client()).Open(ctx, f2.account(), "claude-sonnet-5-5", baseRequest())
		ue, ok := err.(*core.UpstreamError)
		if !ok || ue.Kind != core.ErrUnavailable || ue.Code != "upstream_timeout" {
			t.Fatalf("err = %#v", err)
		}
	})
}

func TestRequestWireFormat(t *testing.T) {
	rlHeaders := http.Header{
		"Anthropic-Ratelimit-Requests-Remaining": {"41"},
		"Anthropic-Ratelimit-Tokens-Remaining":   {"12000"},
		"Anthropic-Ratelimit-Tokens-Reset":       {"2026-11-24T10:31:00Z"},
	}
	f := newFake(t, replay(t, "text.sse", rlHeaders))
	req := baseRequest()
	req.Stream = false
	s, err := New(f.srv.Client()).Open(context.Background(), f.account(), "claude-haiku-5-5", req)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rl := s.RateLimit()
	if rl.RequestsRemaining != 41 || rl.TokensRemaining != 12000 || rl.Reset.IsZero() {
		t.Errorf("rate limit = %+v", rl)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.path != "/v1/messages" {
		t.Errorf("path = %q", f.path)
	}
	for k, want := range map[string]string{
		"X-Api-Key": "sk-ant-test", "Anthropic-Version": "2023-06-01", "Content-Type": "application/json",
		"User-Agent": "sluice/1", "Origin": "", "Authorization": "",
	} {
		if got := f.headers.Get(k); got != want {
			t.Errorf("header %s = %q, want %q", k, got, want)
		}
	}
	if f.body["stream"] != true || f.body["model"] != "claude-haiku-5-5" || f.body["max_tokens"] != float64(16000) {
		t.Errorf("body = %v", f.body)
	}
	for _, k := range []string{"temperature", "top_p", "top_k", "thinking"} {
		if _, ok := f.body[k]; ok {
			t.Errorf("body has %s", k)
		}
	}
}

func TestEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"":                              "https://api.anthropic.com/v1/messages",
		"https://api.anthropic.com":     "https://api.anthropic.com/v1/messages",
		"https://api.anthropic.com/":    "https://api.anthropic.com/v1/messages",
		"https://api.anthropic.com/v1/": "https://api.anthropic.com/v1/messages",
		"http://127.0.0.1:9/proxy":      "http://127.0.0.1:9/proxy/v1/messages",
	} {
		if got := endpoint(in); got != want {
			t.Errorf("endpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLongSSELine(t *testing.T) {
	big := strings.Repeat("x", 300<<10) // far past bufio's buffer and Scanner's 64 KB
	f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprintf(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"%s\"}}\n\n", big)
		fmt.Fprintf(w, "data: {\"type\":\"message_stop\"}\n\n")
	})
	s, err := New(f.srv.Client()).Open(context.Background(), f.account(), "claude-haiku-5-5", baseRequest())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ev, err := s.Next()
	if err != nil || ev.Type != core.EvText || ev.Text != big {
		t.Fatalf("got type %d len %d err %v", ev.Type, len(ev.Text), err)
	}
}

func TestMultiLineData(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "data: {\"type\":\"content_block_start\",\"index\":0,\ndata: \"content_block\":{\"type\":\"text\",\"text\":\"a\"}}\n\ndata: {\"type\":\"message_stop\"}")
	})
	s, err := New(f.srv.Client()).Open(context.Background(), f.account(), "claude-haiku-5-5", baseRequest())
	if err != nil {
		t.Fatal(err)
	}
	got, err := drain(t, s)
	if err != io.EOF || !slices.Equal(got, []string{"text:a", "usage:in=0,out=0,cached=0,write=0", "finish:stop"}) {
		t.Fatalf("%q %v", got, err)
	}
}

func TestCloseMidStream(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"a\"}}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	s, err := New(f.srv.Client()).Open(context.Background(), f.account(), "claude-haiku-5-5", baseRequest())
	if err != nil {
		t.Fatal(err)
	}
	if ev, _ := s.Next(); ev.Text != "a" {
		t.Fatalf("%+v", ev)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Next(); err == nil || err == io.EOF {
		t.Fatalf("Next after Close = %v", err)
	}
	s.Close()
}
