package openai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

type apiError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Param   string `json:"param"`
	Code    string `json:"code"`
}

// UnmarshalJSON tolerates a numeric or null code/param, which some proxies send.
func (e *apiError) UnmarshalJSON(b []byte) error {
	var raw struct {
		Message string          `json:"message"`
		Type    string          `json:"type"`
		Param   json.RawMessage `json:"param"`
		Code    json.RawMessage `json:"code"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*e = apiError{Message: raw.Message, Type: raw.Type, Param: rawString(raw.Param), Code: rawString(raw.Code)}
	return nil
}

func rawString(b json.RawMessage) string {
	var s string
	if json.Unmarshal(b, &s) == nil {
		return s
	}
	if len(b) == 0 || string(b) == "null" {
		return ""
	}
	return string(b)
}

// Exhaustion codes (429). Spend/usage caps reset monthly; the rest get +1h.
var (
	monthlyCaps = map[string]bool{
		"billing_hard_limit_reached":        true,
		"organization_spend_limit_exceeded": true,
		"project_spend_limit_exceeded":      true,
		"organization_usage_limit_exceeded": true,
	}
	creditCodes = map[string]bool{
		"insufficient_quota":       true,
		"credit_balance_exhausted": true,
	}
	modelUnavailableRe = regexp.MustCompile(`(?i)does not have access to (the )?model|model .*not available|not available (to|for) (your|this) (project|organization)`)
)

const maxMessage = 500

// classifyHTTP turns a non-2xx upstream response into an UpstreamError.
func classifyHTTP(status int, h http.Header, body []byte, now time.Time) *core.UpstreamError {
	var env struct {
		Error *apiError `json:"error"`
	}
	ae := apiError{}
	if json.Unmarshal(body, &env) == nil && env.Error != nil {
		ae = *env.Error
	} else {
		// Never echo a non-JSON body: at a custom base URL it could be any
		// service's response, shown to whoever made or tested the request.
		ae.Message = strings.TrimSpace(fmt.Sprintf("openai returned HTTP %d %s", status, http.StatusText(status)))
	}
	e := newError(status, ae)
	switch {
	case status == 400 || status == 413 || status == 422:
		e.Kind = core.ErrClient
	case status == 401:
		e.Kind = core.ErrAuth
	case status == 403:
		e.Kind = core.ErrAuth
		if modelUnavailableRe.MatchString(ae.Message) {
			e.Kind = core.ErrModel
		}
	case status == 404:
		e.Kind = core.ErrModel
	case status == 429:
		if exhausted(e, ae, now) {
			break
		}
		e.Kind = core.ErrRateLimit
		e.RetryAfter = retryAfter(h, now)
	case status >= 500 || status == 408 || status == 409:
		e.Kind = core.ErrUnavailable
		e.RetryAfter = retryAfter(h, now)
	default:
		e.Kind = core.ErrClient
	}
	return e
}

// classifyEvent classifies an in-stream error (`error` event or response.failed),
// which arrives on an HTTP 200. Status is set to the HTTP status the same
// failure would have had, so the api layer can render it.
func classifyEvent(ae apiError, now time.Time) *core.UpstreamError {
	e := newError(0, ae)
	c := ae.Code
	switch {
	case exhausted(e, ae, now):
		e.Status = 429
	case c == "rate_limit_exceeded" || c == "slow_down" || ae.Type == "rate_limit_error":
		e.Kind, e.Status = core.ErrRateLimit, 429
	case c == "server_error" || c == "server_is_overloaded" || ae.Type == "server_error" || ae.Type == "service_unavailable_error":
		e.Kind, e.Status = core.ErrUnavailable, 502
	case ae.Type == "invalid_request_error" || strings.HasPrefix(c, "invalid_") ||
		strings.Contains(c, "image") || c == "context_length_exceeded":
		e.Kind, e.Status = core.ErrClient, 400
	default:
		e.Kind, e.Status = core.ErrUnavailable, 502
	}
	return e
}

func exhausted(e *core.UpstreamError, ae apiError, now time.Time) bool {
	switch {
	case monthlyCaps[ae.Code]:
		e.Until = firstOfNextMonth(now)
	case creditCodes[ae.Code] || ae.Type == "insufficient_quota":
		e.Until, e.OutOfCredit = now.Add(time.Hour), true
	default:
		return false
	}
	e.Kind = core.ErrExhausted
	return true
}

func newError(status int, ae apiError) *core.UpstreamError {
	typ := ae.Type
	if typ == "" {
		typ = "api_error"
	}
	code := ae.Code
	if code == "" {
		code = ae.Type
	}
	if code == "" {
		code = "error"
	}
	return &core.UpstreamError{Status: status, Type: typ, Code: "upstream_" + code, Message: truncate(ae.Message, maxMessage), Param: ae.Param}
}

func networkError(err error) *core.UpstreamError {
	return &core.UpstreamError{Kind: core.ErrUnavailable, Type: "api_error", Code: "upstream_unavailable", Message: truncate("openai upstream unreachable: "+err.Error(), maxMessage)}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func firstOfNextMonth(now time.Time) time.Time {
	u := now.UTC()
	return time.Date(u.Year(), u.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}

// retryAfter reads retry-after-ms, retry-after (seconds or HTTP date), then
// the larger of x-ratelimit-reset-{tokens,requests}. Zero means unknown.
func retryAfter(h http.Header, now time.Time) time.Duration {
	if v := h.Get("retry-after-ms"); v != "" {
		if ms, err := strconv.ParseFloat(v, 64); err == nil && ms > 0 {
			return time.Duration(ms * float64(time.Millisecond))
		}
	}
	if v := h.Get("retry-after"); v != "" {
		if s, err := strconv.ParseFloat(v, 64); err == nil && s > 0 {
			return time.Duration(s * float64(time.Second))
		}
		if t, err := http.ParseTime(v); err == nil && t.After(now) {
			return t.Sub(now)
		}
	}
	return max(parseReset(h.Get("x-ratelimit-reset-tokens")), parseReset(h.Get("x-ratelimit-reset-requests")))
}

// parseReset parses OpenAI reset durations such as "6m0s", "20ms" or "1.5s".
func parseReset(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if d, err := time.ParseDuration(v); err == nil && d > 0 {
		return d
	}
	if s, err := strconv.ParseFloat(v, 64); err == nil && s > 0 {
		return time.Duration(s * float64(time.Second))
	}
	return 0
}

func parseRateLimit(h http.Header, now time.Time) core.RateLimit {
	rl := core.RateLimit{RequestsRemaining: atoiOr(h.Get("x-ratelimit-remaining-requests")), TokensRemaining: atoiOr(h.Get("x-ratelimit-remaining-tokens"))}
	d := parseReset(h.Get("x-ratelimit-reset-tokens"))
	if d == 0 {
		d = parseReset(h.Get("x-ratelimit-reset-requests"))
	}
	if d > 0 {
		rl.Reset = now.Add(d)
	}
	return rl
}

func atoiOr(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return -1
	}
	return n
}
