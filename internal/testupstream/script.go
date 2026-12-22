package testupstream

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"
)

// Provider names, matching core.Account.Provider.
const (
	Anthropic = "anthropic"
	OpenAI    = "openai"
)

// Mid-stream failure modes for Script.MidStream. Each fires after every
// scripted content block has been streamed, in place of the terminal events.
const (
	// MidStreamErr sends the provider's `error` SSE event.
	MidStreamErr = "error"
	// MidStreamFailed sends OpenAI `response.failed` (Anthropic: same as MidStreamErr).
	MidStreamFailed = "failed"
	// MidStreamDrop aborts the TCP connection without a terminal event.
	MidStreamDrop = "drop"
)

// Script is one scripted upstream reply. When Text, ToolCalls and Refusal are
// all empty the content comes from the default behaviour (see defaultReply),
// so Script{Usage: &u} means "default reply, custom usage".
type Script struct {
	Text      []string   `json:"text,omitempty"` // text deltas, in order
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	Refusal   string     `json:"refusal,omitempty"`
	// Thinking adds a thinking block (Anthropic) or reasoning item with a
	// summary (OpenAI) before the content.
	Thinking string `json:"thinking,omitempty"`
	// Error, when set, replaces the whole reply with a non-2xx HTTP response.
	Error *ErrorReply `json:"error,omitempty"`
	// DelayFirstByte holds back the status line and headers.
	DelayFirstByte time.Duration `json:"-"`
	// ChunkDelay is slept before every content delta after the first.
	ChunkDelay time.Duration `json:"-"`
	MidStream  string        `json:"mid_stream,omitempty"`
	// Stop overrides the finish: "stop", "length", "content_filter", "tool_calls",
	// or a raw Anthropic stop_reason (end_turn, max_tokens, refusal, pause_turn, ...).
	Stop string `json:"stop,omitempty"`
	// Usage is written verbatim to the wire fields; nil derives it from the request.
	Usage *Usage `json:"usage,omitempty"`
	// Headers are added to the response (e.g. rate-limit hints).
	Headers map[string]string `json:"headers,omitempty"`
}

// ToolCall is one scripted tool call. ID defaults to a generated toolu_/call_
// id; Chunks, when set, are the argument deltas (their concatenation should
// equal Arguments). Otherwise Arguments is split in two.
type ToolCall struct {
	ID        string   `json:"id,omitempty"`
	Name      string   `json:"name"`
	Arguments string   `json:"arguments"`
	Chunks    []string `json:"chunks,omitempty"`
}

// Usage values as they appear on the wire. Anthropic: input_tokens (excludes
// cache), cache_read_input_tokens, cache_creation_input_tokens, output_tokens.
// OpenAI: input_tokens (includes cached), input_tokens_details.cached_tokens
// (= CacheReadTokens), output_tokens, output_tokens_details.reasoning_tokens.
type Usage struct {
	InputTokens      int `json:"input_tokens"`
	OutputTokens     int `json:"output_tokens"`
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int `json:"reasoning_tokens,omitempty"`
}

// ErrorReply is a non-2xx response. An empty Body gets a realistic
// provider-shaped body for the status.
type ErrorReply struct {
	Status  int               `json:"status"`
	Body    string            `json:"body,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// Text streams the given chunks as the reply text.
func Text(chunks ...string) Script { return Script{Text: chunks} }

// ToolCalls replies with the given tool calls.
func ToolCalls(calls ...ToolCall) Script { return Script{ToolCalls: calls} }

// Error replies with an HTTP error. body "" picks a provider default.
func Error(status int, body string, headers map[string]string) Script {
	return Script{Error: &ErrorReply{Status: status, Body: body, Headers: headers}}
}

// DelayFirstByte sends the default reply after d.
func DelayFirstByte(d time.Duration) Script { return Script{DelayFirstByte: d} }

// MidStreamError streams chunks (or the default reply when none) and then
// fails with the provider's error event.
func MidStreamError(chunks ...string) Script {
	return Script{Text: chunks, MidStream: MidStreamErr}
}

// WithUsage returns s with explicit usage.
func (s Script) WithUsage(u Usage) Script { s.Usage = &u; return s }

// WithDelay returns s with a first-byte delay.
func (s Script) WithDelay(d time.Duration) Script { s.DelayFirstByte = d; return s }

// WithStop returns s with a finish override.
func (s Script) WithStop(reason string) Script { s.Stop = reason; return s }

// WithHeaders returns s with extra response headers.
func (s Script) WithHeaders(h map[string]string) Script { s.Headers = h; return s }

// RateLimited is a 429 with retry-after (whole seconds; 0 omits the header).
func RateLimited(retryAfter time.Duration) Script {
	var h map[string]string
	if retryAfter > 0 {
		h = map[string]string{"retry-after": strconv.Itoa(int((retryAfter + time.Second - 1) / time.Second))}
	}
	return Error(429, "", h)
}

// Overloaded is Anthropic's 529 overloaded_error.
func Overloaded() Script { return Error(529, "", nil) }

// AnthropicCreditTooLow is the 400 Anthropic returns when prepaid credits run out.
func AnthropicCreditTooLow() Script {
	return Error(400, AnthropicErrorBody("invalid_request_error",
		"Your credit balance is too low to access the Anthropic API. Please go to Plans & Billing to upgrade or purchase credits.", ""), nil)
}

// AnthropicSpendLimit is the tier monthly spend cap: 429 with
// details.error_code=enforced_spend_limit_reached and no retry-after.
func AnthropicSpendLimit() Script {
	return Error(429, AnthropicErrorBody("rate_limit_error",
		"You have reached your organization's monthly spend limit.", "enforced_spend_limit_reached"), nil)
}

// OpenAIQuota is a 429 with the given quota code (insufficient_quota,
// credit_balance_exhausted, project_spend_limit_exceeded, ...).
func OpenAIQuota(code string) Script {
	typ := "rate_limit_error"
	if code == "insufficient_quota" {
		typ = "insufficient_quota"
	}
	return Error(429, OpenAIErrorBody(typ, code,
		"You exceeded your current quota, please check your plan and billing details."), nil)
}

// AnthropicErrorBody builds {"type":"error","error":{type,message,details?}}.
func AnthropicErrorBody(typ, message, errorCode string) string {
	e := obj{"type", typ, "message", message}
	if errorCode != "" {
		e = append(e, "details", obj{"error_code", errorCode})
	}
	return string(mustJSON(obj{"type", "error", "error", e}))
}

// OpenAIErrorBody builds {"error":{message,type,param,code}}. code "" is null.
func OpenAIErrorBody(typ, code, message string) string {
	var c any
	if code != "" {
		c = code
	}
	return string(mustJSON(obj{"error", obj{"message", message, "type", typ, "param", nil, "code", c}}))
}

func defaultErrorBody(provider string, status int) string {
	if provider == Anthropic {
		typ, msg := "api_error", "Internal server error"
		switch status {
		case 400:
			typ, msg = "invalid_request_error", "Invalid request"
		case 401:
			typ, msg = "authentication_error", "invalid x-api-key"
		case 402:
			typ, msg = "billing_error", "Your account has a billing issue."
		case 403:
			typ, msg = "permission_error", "Your API key does not have permission to use the specified resource."
		case 404:
			typ, msg = "not_found_error", "model: not found"
		case 413:
			typ, msg = "request_too_large", "Request exceeds the maximum allowed number of bytes."
		case 429:
			typ, msg = "rate_limit_error", "This request would exceed the rate limit for your organization. Please reduce your request rate."
		case 504:
			typ, msg = "timeout_error", "Request timed out"
		case 529:
			typ, msg = "overloaded_error", "Overloaded"
		}
		return AnthropicErrorBody(typ, msg, "")
	}
	typ, code, msg := "server_error", "server_error", "The server had an error while processing your request. Sorry about that!"
	switch status {
	case 400:
		typ, code, msg = "invalid_request_error", "", "Invalid request"
	case 401:
		typ, code, msg = "invalid_request_error", "invalid_api_key", "Incorrect API key provided."
	case 403:
		typ, code, msg = "invalid_request_error", "unsupported_country_region_territory", "Country, region, or territory not supported"
	case 404:
		typ, code, msg = "invalid_request_error", "model_not_found", "The model does not exist or you do not have access to it."
	case 429:
		typ, code, msg = "rate_limit_error", "rate_limit_exceeded", "Rate limit reached for requests. Please try again later."
	case 503:
		typ, code, msg = "service_unavailable_error", "server_is_overloaded", "The server is overloaded. Please try again later."
	}
	return OpenAIErrorBody(typ, code, msg)
}

// MarshalJSON encodes durations as delay_first_byte_ms / chunk_delay_ms.
func (s Script) MarshalJSON() ([]byte, error) {
	type plain Script
	return json.Marshal(struct {
		plain
		DelayMS      int64 `json:"delay_first_byte_ms,omitempty"`
		ChunkDelayMS int64 `json:"chunk_delay_ms,omitempty"`
	}{plain(s), s.DelayFirstByte.Milliseconds(), s.ChunkDelay.Milliseconds()})
}

func (s *Script) UnmarshalJSON(b []byte) error {
	type plain Script
	var w struct {
		plain
		DelayMS      int64 `json:"delay_first_byte_ms"`
		ChunkDelayMS int64 `json:"chunk_delay_ms"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*s = Script(w.plain)
	s.DelayFirstByte = time.Duration(w.DelayMS) * time.Millisecond
	s.ChunkDelay = time.Duration(w.ChunkDelayMS) * time.Millisecond
	switch s.MidStream {
	case "", MidStreamErr, MidStreamFailed, MidStreamDrop:
	default:
		return fmt.Errorf("unknown mid_stream %q", s.MidStream)
	}
	return nil
}

// UnmarshalJSON accepts body as a string or as raw JSON.
func (e *ErrorReply) UnmarshalJSON(b []byte) error {
	var w struct {
		Status  int               `json:"status"`
		Body    json.RawMessage   `json:"body"`
		Headers map[string]string `json:"headers"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	e.Status, e.Headers, e.Body = w.Status, w.Headers, ""
	if len(w.Body) > 0 && string(w.Body) != "null" {
		if err := json.Unmarshal(w.Body, &e.Body); err != nil {
			e.Body = string(w.Body)
		}
	}
	return nil
}
