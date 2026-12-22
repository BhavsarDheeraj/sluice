package anthropic

import (
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

type wireError struct {
	Type    string          `json:"type"`
	Message string          `json:"message"`
	Details json.RawMessage `json:"details"`
}

var (
	creditLowMessage = regexp.MustCompile(`(?i)credit balance is too low`)
	exhaustedMessage = regexp.MustCompile(`(?i)credit balance is too low|specified (workspace )?api usage limits`)
	regainAccess     = regexp.MustCompile(`(?i)regain access on (\d{4}-\d{2}-\d{2})`)
)

const (
	codeCreditLow  = "credit_balance_too_low"
	codeSpendLimit = "enforced_spend_limit_reached"
	maxMessageLen  = 500
)

// statusForType gives the HTTP status an in-stream error event stands for.
var statusForType = map[string]int{
	"invalid_request_error": 400,
	"authentication_error":  401,
	"billing_error":         402,
	"permission_error":      403,
	"not_found_error":       404,
	"request_too_large":     413,
	"rate_limit_error":      429,
	"api_error":             500,
	"timeout_error":         504,
	"overloaded_error":      529,
}

var typeForStatus = map[int]string{
	400: "invalid_request_error", 401: "authentication_error", 402: "billing_error", 403: "permission_error",
	404: "not_found_error", 413: "request_too_large", 429: "rate_limit_error", 504: "timeout_error", 529: "overloaded_error",
}

// classify turns an Anthropic error response (or error event body) into an UpstreamError.
func classify(status int, body []byte, h http.Header, now time.Time) *core.UpstreamError {
	var env struct {
		Error wireError `json:"error"`
	}
	_ = json.Unmarshal(body, &env)
	var details struct {
		ErrorCode string `json:"error_code"`
	}
	_ = json.Unmarshal(env.Error.Details, &details)

	typ, msg, code := env.Error.Type, env.Error.Message, details.ErrorCode
	if typ == "" {
		if typ = typeForStatus[status]; typ == "" {
			typ = "api_error"
		}
	}
	if msg == "" {
		msg = "anthropic returned HTTP " + strconv.Itoa(status)
		if t := http.StatusText(status); t != "" {
			msg += " " + t
		}
	}
	e := &core.UpstreamError{Status: status, Type: typ, Code: "upstream_" + typ, Message: truncate(msg, maxMessageLen)}
	if code != "" {
		e.Code = "upstream_" + code
	}

	// Spend caps and an empty credit balance arrive as 400 or 429.
	exhausted := func() bool {
		switch {
		case code == codeSpendLimit:
			e.Kind, e.Until = core.ErrExhausted, firstOfNextMonth(now)
		case code == codeCreditLow || exhaustedMessage.MatchString(msg):
			e.Kind = core.ErrExhausted
			e.OutOfCredit = code == codeCreditLow || creditLowMessage.MatchString(msg)
			if m := regainAccess.FindStringSubmatch(msg); m != nil {
				if t, err := time.Parse("2006-01-02", m[1]); err == nil {
					e.Until = t.UTC()
				}
			}
		default:
			return false
		}
		return true
	}
	switch {
	case status == 400 || status == 413 || status == 422:
		if !exhausted() {
			e.Kind = core.ErrClient
		}
	case status == 401 || status == 403:
		e.Kind = core.ErrAuth
	case status == 402:
		e.Kind, e.Until, e.OutOfCredit = core.ErrExhausted, now.Add(time.Hour), true
	case status == 404:
		e.Kind = core.ErrModel
	case status == 429:
		if !exhausted() {
			e.Kind, e.RetryAfter = core.ErrRateLimit, retryAfter(h, now)
		}
	case status == 408 || status >= 500:
		e.Kind, e.RetryAfter = core.ErrUnavailable, retryAfter(h, now)
	default:
		e.Kind = core.ErrClient
	}
	return e
}

// streamError classifies an in-stream {"type":"error"} event.
func streamError(data []byte, now time.Time) *core.UpstreamError {
	var env struct {
		Error wireError `json:"error"`
	}
	_ = json.Unmarshal(data, &env)
	status, ok := statusForType[env.Error.Type]
	if !ok {
		status = 500
	}
	return classify(status, data, nil, now)
}

func firstOfNextMonth(now time.Time) time.Time {
	y, m, _ := now.UTC().Date()
	return time.Date(y, m+1, 1, 0, 0, 0, 0, time.UTC)
}

var rateBuckets = []string{"requests", "tokens", "input-tokens", "output-tokens"}

// retryAfter reads retry-after (seconds or HTTP date); without it, the reset of
// whichever bucket is empty, else the soonest future reset. Zero means unknown.
func retryAfter(h http.Header, now time.Time) time.Duration {
	if h == nil {
		return 0
	}
	if v := strings.TrimSpace(h.Get("retry-after")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 && !math.IsInf(f, 0) {
			return time.Duration(f * float64(time.Second))
		}
		if t, err := http.ParseTime(v); err == nil && t.After(now) {
			return t.Sub(now)
		}
	}
	var empty, soonest time.Duration
	for _, b := range rateBuckets {
		t, err := time.Parse(time.RFC3339, h.Get("anthropic-ratelimit-"+b+"-reset"))
		if err != nil || !t.After(now) {
			continue
		}
		d := t.Sub(now)
		if strings.TrimSpace(h.Get("anthropic-ratelimit-"+b+"-remaining")) == "0" {
			empty = max(empty, d)
		}
		if soonest == 0 || d < soonest {
			soonest = d
		}
	}
	if empty > 0 {
		return empty
	}
	return soonest
}

func parseRateLimit(h http.Header) core.RateLimit {
	num := func(name string) int {
		n, err := strconv.Atoi(strings.TrimSpace(h.Get(name)))
		if err != nil {
			return -1
		}
		return n
	}
	rl := core.RateLimit{
		RequestsRemaining: num("anthropic-ratelimit-requests-remaining"),
		TokensRemaining:   num("anthropic-ratelimit-tokens-remaining"),
	}
	if rl.TokensRemaining < 0 {
		rl.TokensRemaining = num("anthropic-ratelimit-input-tokens-remaining")
	}
	for _, b := range []string{"tokens", "input-tokens", "requests"} {
		if t, err := time.Parse(time.RFC3339, h.Get("anthropic-ratelimit-"+b+"-reset")); err == nil {
			rl.Reset = t
			break
		}
	}
	return rl
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
