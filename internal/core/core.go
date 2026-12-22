// Package core holds the provider-neutral request/stream contract shared by the
// HTTP API, the router and the upstream adapters. The canonical request is the
// OpenAI Chat Completions shape, already validated and normalized by the api
// package; adapters translate it to their upstream wire format.
package core

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// ---------- canonical request ----------

type Request struct {
	// Messages in order. System/developer messages may appear anywhere; adapters
	// decide how to place them (Anthropic: leading ones -> system, later ones ->
	// inlined as user text "[system] ...").
	Messages []Message
	Tools    []Tool
	// ToolChoice: "" (unset), "auto", "none", "required", or "function:<name>".
	ToolChoice        string
	ParallelToolCalls *bool
	// ResponseFormat: nil, or Type "text" | "json_object" | "json_schema".
	ResponseFormat *ResponseFormat
	// MaxTokens is the client's max_tokens/max_completion_tokens (0 = unset).
	MaxTokens int
	// ReasoningEffort: "" or none|minimal|low|medium|high|xhigh|max.
	ReasoningEffort string
	Stop            []string
	// User is the end-user identifier (OpenAI `user`/`safety_identifier`).
	User string
	// PromptCacheKey groups requests that share a prompt prefix so OpenAI routes
	// them to the same cache. The api layer always sets it (namespaced per app).
	PromptCacheKey string
	// Stream is informational; adapters always stream upstream and emit Events.
	Stream bool
	// WebSearch, when set, enables the provider's built-in web search tool
	// (Responses API `{"type":"web_search"}`).
	WebSearch *WebSearch
	// Dropped lists client params the api layer accepted but ignores
	// (temperature, top_p, seed, ...). Surfaced in x-gateway-dropped-params.
	Dropped []string
}

type Message struct {
	Role string // system | developer | user | assistant | tool
	// Parts is the content. For assistant messages only text parts appear.
	Parts      []Part
	ToolCalls  []ToolCall // assistant only
	ToolCallID string     // tool only
	Name       string     // optional participant name
}

type Part struct {
	Type string // "text" | "image"
	Text string
	// Image: already fetched/decoded by the api layer (SSRF-safe loader).
	Image *Image
}

type Image struct {
	MediaType string // image/png | image/jpeg | image/gif | image/webp
	Data      []byte
	// URL is the original https URL when the client sent one (OpenAI adapter
	// may forward it instead of re-uploading bytes). Empty for data: URLs.
	URL string
}

type ToolCall struct {
	ID        string
	Name      string
	Arguments string // JSON text, as the client sent it
}

type Tool struct {
	Name        string
	Description string
	Parameters  json.RawMessage // JSON Schema object; never nil (defaults to {"type":"object","properties":{}})
	Strict      bool
}

// WebSearch configures the provider-hosted web search tool. Adapters map it
// to Anthropic's web_search server tool or OpenAI's web_search tool.
type WebSearch struct {
	// MaxUses caps searches per request (0 = provider default). OpenAI:
	// max_tool_calls; Anthropic: max_uses.
	MaxUses        int
	AllowedDomains []string
	BlockedDomains []string
	UserLocation   *UserLocation
	// ContextSize is OpenAI's search_context_size (low|medium|high); "" = default.
	ContextSize string
}

type UserLocation struct {
	City     string `json:"city,omitempty"`
	Region   string `json:"region,omitempty"`
	Country  string `json:"country,omitempty"`
	Timezone string `json:"timezone,omitempty"`
}

type ResponseFormat struct {
	Type        string // text | json_object | json_schema
	Name        string
	Description string
	Schema      json.RawMessage
	Strict      bool
}

// ---------- stream events ----------

type EventType int

const (
	EvText      EventType = iota + 1 // Text holds a content fragment
	EvToolStart                      // ToolIndex, ToolID, ToolName
	EvToolArgs                       // ToolIndex, Text holds an arguments JSON fragment
	EvFinish                         // FinishReason: stop|length|tool_calls|content_filter
	EvUsage                          // Usage (may be sent more than once; last wins)
	EvReasoning                      // Text holds a reasoning summary fragment (optional; api may drop)
	EvRefusal                        // Text holds a refusal fragment (OpenAI message.refusal); content-bearing
)

type Event struct {
	Type         EventType
	Text         string
	ToolIndex    int // 0-based among tool calls only
	ToolID       string
	ToolName     string
	FinishReason string
	Usage        *Usage
}

// Usage is normalized to OpenAI semantics: InputTokens INCLUDES cached reads and
// cache writes; CachedTokens and CacheWriteTokens are subsets of it.
type Usage struct {
	InputTokens      int
	OutputTokens     int
	CachedTokens     int
	CacheWriteTokens int
	ReasoningTokens  int // subset of OutputTokens
	// WebSearches is the number of provider web searches, billed per search
	// on top of tokens.
	WebSearches int
}

func (u Usage) Total() int { return u.InputTokens + u.OutputTokens }

// ---------- providers ----------

// Account is one upstream credential, decrypted, as the router hands it to an adapter.
type Account struct {
	ID       string
	Provider string // "anthropic" | "openai"
	Name     string
	BaseURL  string // e.g. https://api.anthropic.com ; https://api.openai.com
	APIKey   string
}

// Target is one concrete (provider, upstream model) a request may be sent to.
type Target struct {
	Provider string // "anthropic" | "openai"
	Model    string // upstream model id, e.g. claude-sonnet-5-5, gpt-6.1-terra
}

func (t Target) String() string { return t.Provider + ":" + t.Model }

// Stream is an open upstream response. Next returns io.EOF after the final event.
// The adapter guarantees: Open() returns only once the upstream has produced its
// first content-bearing event (or the stream finished), so any error Open returns
// happened before a byte reached the client and is safe to fail over.
type Stream interface {
	Next() (Event, error)
	Close() error
	// RateLimit returns quota hints parsed from upstream response headers (may be zero).
	RateLimit() RateLimit
}

// PartialUsager is optionally implemented by a Stream that can report the
// usage known so far (e.g. input tokens from Anthropic's message_start), so a
// stream cut short by the client is still metered. Nil means nothing known.
type PartialUsager interface {
	PartialUsage() *Usage
}

type progressKey struct{}

// WithProgress returns a ctx whose adapters call fn each time the upstream
// shows it is alive (2xx headers, any SSE event including pings) while
// Provider.Open is still waiting for content. The router uses it to stop the
// first-byte timer once the upstream has answered.
func WithProgress(ctx context.Context, fn func()) context.Context {
	return context.WithValue(ctx, progressKey{}, fn)
}

// Progress reports upstream liveness to the WithProgress callback, if any.
func Progress(ctx context.Context) {
	if fn, ok := ctx.Value(progressKey{}).(func()); ok {
		fn()
	}
}

type Provider interface {
	Name() string // "anthropic" | "openai"
	Open(ctx context.Context, acct Account, model string, req *Request) (Stream, error)
}

// Embedder is implemented by providers that support /v1/embeddings (OpenAI only).
// body is the client JSON with "model" already rewritten to the upstream model.
type Embedder interface {
	Embed(ctx context.Context, acct Account, body []byte) (respBody []byte, usage Usage, err error)
}

// ModelLister is implemented by providers that can list the models an
// account's key can call (GET /v1/models).
type ModelLister interface {
	ListModels(ctx context.Context, acct Account) ([]ModelInfo, error)
}

// ModelInfo is one upstream model an account can use.
type ModelInfo struct {
	ID          string
	DisplayName string // "" when the provider gives none
	Kind        string // "chat" | "embedding"
}

type RateLimit struct {
	RequestsRemaining int // -1 unknown
	TokensRemaining   int // -1 unknown
	Reset             time.Time
}

// ---------- errors ----------

// ErrorKind tells the router what an upstream failure means for failover and
// account health.
type ErrorKind int

const (
	ErrClient      ErrorKind = iota + 1 // bad request; return to client, no failover
	ErrRateLimit                        // 429/529: cooldown until RetryAfter, fail over
	ErrExhausted                        // credit/spend cap: mark account exhausted until Until, fail over
	ErrAuth                             // 401/403: disable account, fail over
	ErrUnavailable                      // 5xx, network, timeout before first byte: short cooldown, fail over
	ErrModel                            // 404 model not found for this account: skip target on this account, fail over
	ErrUnsupported                      // request uses a feature this target can't do: try next target, no penalty
)

type UpstreamError struct {
	Kind       ErrorKind
	Status     int    // upstream HTTP status (0 for network)
	Type       string // OpenAI-style error type to show the client
	Code       string
	Message    string
	Param      string
	RetryAfter time.Duration
	Until      time.Time // for ErrExhausted; zero = unknown (router picks a default)
	// OutOfCredit marks an ErrExhausted caused by an empty prepaid credit
	// balance (not a spend cap): the router then records the credit as 0.
	OutOfCredit bool
}

func (e *UpstreamError) Error() string {
	return fmt.Sprintf("upstream %d %s: %s", e.Status, e.Code, e.Message)
}

func (e *UpstreamError) Retryable() bool { return e.Kind != ErrClient }

// GatewayError is an error the api layer renders directly in OpenAI shape.
type GatewayError struct {
	Status  int
	Type    string // invalid_request_error | authentication_error | permission_error | rate_limit_error | api_error
	Code    string
	Message string
	Param   string
}

func (e *GatewayError) Error() string { return e.Message }

func Errf(status int, code, format string, a ...any) *GatewayError {
	t := "invalid_request_error"
	switch {
	case status == 401:
		t = "authentication_error"
	case status == 403:
		t = "permission_error"
	case status == 429:
		t = "rate_limit_error"
	case status >= 500:
		t = "api_error"
	}
	return &GatewayError{Status: status, Type: t, Code: code, Message: fmt.Sprintf(format, a...)}
}

type requestIDKey struct{}

// WithRequestID tags ctx with the gateway request id, for logs.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID returns the request id set by WithRequestID, or "".
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}
