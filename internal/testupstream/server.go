// Package testupstream is a scriptable fake of the Anthropic Messages API
// (POST /v1/messages) and the OpenAI Responses and Embeddings APIs
// (POST /v1/responses, /v1/embeddings) on one URL, plus the providers'
// billing endpoints: the admin-key cost reports, and the browser-session
// billing consoles read by imported billing sessions (see BillingSession). Each provider has a FIFO
// queue of Scripts; an empty queue falls back to a per-provider default
// script (if set) or to a deterministic reply derived from the request.
// Requests are validated the way the real APIs do for the mistakes a gateway
// is likely to make, and every request is recorded.
package testupstream

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

// Recorded is one request the fake received.
type Recorded struct {
	Provider string         `json:"provider"`
	Method   string         `json:"method"`
	Path     string         `json:"path"`
	Header   http.Header    `json:"header"`
	Body     map[string]any `json:"body"` // nil if the body was not a JSON object
	Raw      []byte         `json:"-"`
	Time     time.Time      `json:"time"`
}

// Server is the fake upstream. It is safe for concurrent use.
type Server struct {
	ts  *httptest.Server
	mux *http.ServeMux

	mu       sync.Mutex
	queues   map[string][]Script
	defaults map[string]*Script
	reqs     []Recorded
	seq      int
	lenient  bool
	billing  billingState
	console  consoleState
}

// New starts a fake on a random loopback port.
func New() *Server {
	s := newServer()
	s.ts = httptest.NewServer(s)
	return s
}

// Listen starts a fake on addr (e.g. "127.0.0.1:9100").
func Listen(addr string) (*Server, error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := newServer()
	s.ts = &httptest.Server{Listener: l, Config: &http.Server{Handler: s}}
	s.ts.Start()
	return s, nil
}

func newServer() *Server {
	s := &Server{queues: map[string][]Script{}, defaults: map[string]*Script{}, mux: http.NewServeMux()}
	s.mux.HandleFunc("POST /v1/messages", s.handleAnthropic)
	s.mux.HandleFunc("POST /v1/responses", s.handleResponses)
	s.mux.HandleFunc("POST /v1/embeddings", s.handleEmbeddings)
	s.mux.HandleFunc("GET /v1/models", s.handleModels)
	s.mux.HandleFunc("GET "+AnthropicCostPath, s.handleAnthropicCost)
	s.mux.HandleFunc("GET "+OpenAICostPath, s.handleOpenAICost)
	s.mux.HandleFunc("GET "+OpenAICreditGrantsPath, s.handleCreditGrants)
	s.mux.HandleFunc("GET /settings/organization", s.handleConsoleOrganization)
	s.mux.HandleFunc("GET /settings/billing", s.handleConsoleBilling)
	s.mux.HandleFunc("GET /api/organizations/{org}/{route...}", s.handleConsoleAPI)
	s.mux.HandleFunc("GET /dashboard/billing/credit_grants", s.handleDashboardCreditGrants)
	s.mux.HandleFunc("POST /_billing_session", s.handleBillingSessionControl)
	s.mux.HandleFunc("POST /_script", s.handleScript)
	s.mux.HandleFunc("GET /_requests", s.handleRequests)
	s.mux.HandleFunc("POST /_reset", func(w http.ResponseWriter, _ *http.Request) { s.Reset(); w.WriteHeader(204) })
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 404, nil, OpenAIErrorBody("invalid_request_error", "",
			fmt.Sprintf("Invalid URL (%s %s)", r.Method, r.URL.Path)))
	})
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.mux.ServeHTTP(w, r) }

// URL is the base URL, without a trailing slash and without /v1.
func (s *Server) URL() string { return s.ts.URL }

// Client returns an HTTP client for the fake.
func (s *Server) Client() *http.Client { return s.ts.Client() }

// Close shuts the server down, aborting in-flight streams.
func (s *Server) Close() {
	s.ts.CloseClientConnections()
	s.ts.Close()
}

// Enqueue queues sc for the next request to provider ("anthropic" or
// "openai"; OpenAI embeddings share the openai queue).
func (s *Server) Enqueue(provider string, sc ...Script) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queues[provider] = append(s.queues[provider], sc...)
}

// SetDefault makes sc the reply whenever provider's queue is empty; nil
// restores the derived default.
func (s *Server) SetDefault(provider string, sc *Script) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sc == nil {
		delete(s.defaults, provider)
	} else {
		s.defaults[provider] = sc
	}
}

// SetLenient turns request validation off (it is on by default).
func (s *Server) SetLenient(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lenient = on
}

// Pending is the number of queued scripts for provider.
func (s *Server) Pending(provider string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queues[provider])
}

// Requests returns the recorded requests for provider ("" = all), oldest first.
func (s *Server) Requests(provider string) []Recorded {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Recorded
	for _, r := range s.reqs {
		if provider == "" || r.Provider == provider {
			out = append(out, r)
		}
	}
	return out
}

// Reset clears queues, defaults, recorded requests and billing state.
func (s *Server) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queues, s.defaults, s.reqs = map[string][]Script{}, map[string]*Script{}, nil
	s.billing = billingState{}
	s.console = consoleState{}
}

// next pops the script for provider; ok=false means use the derived default.
func (s *Server) next(provider string) (Script, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q := s.queues[provider]; len(q) > 0 {
		s.queues[provider] = q[1:]
		return q[0], true
	}
	if d := s.defaults[provider]; d != nil {
		return *d, true
	}
	return Script{}, false
}

// record reads and stores the request; body is nil if it isn't JSON.
func (s *Server) record(provider string, r *http.Request) (raw []byte, body map[string]any, validate bool) {
	raw, _ = io.ReadAll(io.LimitReader(r.Body, 64<<20))
	_ = json.Unmarshal(raw, &body)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reqs = append(s.reqs, Recorded{Provider: provider, Method: r.Method, Path: r.URL.Path,
		Header: r.Header.Clone(), Body: body, Raw: raw, Time: time.Now()})
	return raw, body, !s.lenient
}

// id returns prefix + n deterministic chars that are unique per server.
func (s *Server) id(prefix string, n int, base62 bool) string {
	s.mu.Lock()
	s.seq++
	seq := s.seq
	s.mu.Unlock()
	h := sha256.Sum256(fmt.Appendf(nil, "%s%d", prefix, seq))
	if !base62 {
		return prefix + strings.Repeat(hex.EncodeToString(h[:]), 2)[:n]
	}
	const alpha = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	b := make([]byte, n)
	for i := range b {
		b[i] = alpha[int(h[i%len(h)]+byte(i/len(h)))%len(alpha)]
	}
	return prefix + string(b)
}

// ---------- control endpoints ----------

func (s *Server) handleScript(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider string  `json:"provider"`
		Script   *Script `json:"script"`
		Default  bool    `json:"default"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if in.Provider != Anthropic && in.Provider != OpenAI {
		http.Error(w, `provider must be "anthropic" or "openai"`, 400)
		return
	}
	switch {
	case in.Default:
		s.SetDefault(in.Provider, in.Script)
	case in.Script == nil:
		http.Error(w, "script is required", 400)
		return
	default:
		s.Enqueue(in.Provider, *in.Script)
	}
	w.WriteHeader(204)
}

func (s *Server) handleRequests(w http.ResponseWriter, r *http.Request) {
	reqs := s.Requests(r.URL.Query().Get("provider"))
	if reqs == nil {
		reqs = []Recorded{}
	}
	writeJSON(w, 200, nil, string(mustJSON(reqs)))
}

// ---------- shared reply plumbing ----------

// turn is the provider-neutral view of a request used for the default reply.
type turn struct {
	lastText   string // last user text, or the tool output if the last turn is a tool result
	lastIsUser bool   // last message is a genuine user message (not tool results)
	tools      []toolDef
	choice     string // "", "auto", "none", "any", or "tool:<name>"
	schema     json.RawMessage
	jsonObject bool
	rawLen     int
	search     bool // the provider web search tool was declared
}

type toolDef struct {
	name   string
	schema json.RawMessage
}

// reply is what will be streamed, already resolved from a Script or the default.
type reply struct {
	thinking  string
	text      []string
	refusal   string
	tools     []ToolCall
	stop      string
	usage     Usage
	midStream string
	chunkGap  time.Duration
	searches  int // web searches the reply runs before answering
}

func (s *Server) buildReply(sc Script, t turn, callPrefix string) reply {
	rp := reply{thinking: sc.Thinking, text: sc.Text, refusal: sc.Refusal, tools: sc.ToolCalls,
		stop: sc.Stop, midStream: sc.MidStream, chunkGap: sc.ChunkDelay}
	if t.search && t.choice != "none" {
		rp.searches = 1
	}
	if len(rp.text) == 0 && len(rp.tools) == 0 && rp.refusal == "" {
		rp.text, rp.tools = defaultContent(t)
	}
	for i := range rp.tools {
		if rp.tools[i].ID == "" {
			rp.tools[i].ID = s.id(callPrefix, 24, true)
		}
		if len(rp.tools[i].Chunks) == 0 {
			rp.tools[i].Chunks = splitHalf(rp.tools[i].Arguments)
		}
	}
	if sc.Usage != nil {
		rp.usage = *sc.Usage
	} else {
		out := tokens(rp.thinking) + tokens(rp.refusal)
		for _, c := range rp.text {
			out += tokens(c)
		}
		for _, tc := range rp.tools {
			out += tokens(tc.Name) + tokens(tc.Arguments)
		}
		rp.usage = Usage{InputTokens: max(1, (t.rawLen+3)/4), OutputTokens: max(1, out)}
	}
	return rp
}

// defaultContent is the deterministic reply: call a tool when the model is
// asked to act on a fresh user message, else structured output, else echo.
func defaultContent(t turn) ([]string, []ToolCall) {
	if len(t.tools) > 0 && t.lastIsUser && t.choice != "none" {
		td := t.tools[0]
		if name, ok := strings.CutPrefix(t.choice, "tool:"); ok {
			for _, x := range t.tools {
				if x.name == name {
					td = x
				}
			}
		}
		return nil, []ToolCall{{Name: td.name, Arguments: minimalArgs(td.schema)}}
	}
	echo := t.lastText
	if echo == "" {
		echo = "ok"
	}
	switch {
	case len(t.schema) > 0:
		return splitHalf(MinimalJSON(t.schema)), nil
	case t.jsonObject:
		return splitHalf(string(mustJSON(obj{"echo", echo}))), nil
	}
	return words(echo), nil
}

func tokens(s string) int { return (len(s) + 3) / 4 }

// words splits s into deltas of one word each, keeping the whitespace.
func words(s string) []string {
	var out []string
	start := 0
	for i := 1; i < len(s); i++ {
		if s[i] == ' ' && s[i-1] != ' ' {
			out = append(out, s[start:i])
			start = i
		}
	}
	return append(out, s[start:])
}

// splitHalf splits s in two on a rune boundary ("" stays one empty chunk).
func splitHalf(s string) []string {
	if len(s) < 2 {
		return []string{s}
	}
	mid := len(s) / 2
	for mid < len(s) && s[mid]&0xC0 == 0x80 {
		mid++
	}
	if mid == len(s) {
		return []string{s}
	}
	return []string{s[:mid], s[mid:]}
}

// wait sleeps for d unless ctx ends first.
func wait(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func writeJSON(w http.ResponseWriter, status int, headers map[string]string, body string) {
	w.Header().Set("Content-Type", "application/json")
	for k, v := range headers {
		w.Header().Set(k, v)
	}
	w.WriteHeader(status)
	io.WriteString(w, body)
}

// sse writes named server-sent events and flushes after each one.
type sse struct {
	w   http.ResponseWriter
	rc  *http.ResponseController
	ctx context.Context
}

func startSSE(w http.ResponseWriter, r *http.Request, headers map[string]string) *sse {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	for k, v := range headers {
		h.Set(k, v)
	}
	w.WriteHeader(200)
	e := &sse{w: w, rc: http.NewResponseController(w), ctx: r.Context()}
	e.rc.Flush()
	return e
}

func (e *sse) raw(name, data string) {
	fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", name, data)
	e.rc.Flush()
}

func (e *sse) send(name string, v any) { e.raw(name, string(mustJSON(v))) }

// drop aborts the connection so the client sees a truncated stream.
func drop() { panic(http.ErrAbortHandler) }

// hasAny reports whether body has any of the keys.
func hasAny(body map[string]any, keys ...string) string {
	for _, k := range keys {
		if _, ok := body[k]; ok {
			return k
		}
	}
	return ""
}

// FakeAnthropicModels and FakeOpenAIModels are what GET /v1/models returns.
// The OpenAI list includes non-text models the gateway must filter out.
var (
	FakeAnthropicModels = []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5"}
	FakeOpenAIModels    = []string{"gpt-6.2-sol", "gpt-6.1-terra", "gpt-6-luna", "text-embedding-3-small", "text-embedding-3-large", "whisper-1", "gpt-realtime", "dall-e-3"}
)

// handleModels serves a static model list; the provider is told apart by
// its auth header. It is not recorded or scripted.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("x-api-key") != "" {
		data := []map[string]any{}
		for _, id := range FakeAnthropicModels {
			data = append(data, map[string]any{"type": "model", "id": id, "display_name": "Fake " + id})
		}
		writeJSON(w, 200, nil, string(mustJSON(map[string]any{"data": data, "has_more": false, "first_id": FakeAnthropicModels[0], "last_id": FakeAnthropicModels[len(FakeAnthropicModels)-1]})))
		return
	}
	data := []map[string]any{}
	for _, id := range FakeOpenAIModels {
		data = append(data, map[string]any{"id": id, "object": "model", "owned_by": "openai"})
	}
	writeJSON(w, 200, nil, string(mustJSON(map[string]any{"object": "list", "data": data})))
}
