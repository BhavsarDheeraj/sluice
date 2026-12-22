package anthropic

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

var testNow = time.Date(2026, 11, 24, 10, 30, 0, 0, time.UTC)

func errBody(typ, msg, details string) []byte {
	b := `{"type":"error","error":{"type":"` + typ + `","message":"` + msg + `"`
	if details != "" {
		b += `,"details":` + details
	}
	return []byte(b + `},"request_id":"req_011"}`)
}

func hdr(kv ...string) http.Header {
	h := http.Header{}
	for i := 0; i < len(kv); i += 2 {
		h.Set(kv[i], kv[i+1])
	}
	return h
}

func TestClassify(t *testing.T) {
	nextMonth := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		status     int
		body       []byte
		h          http.Header
		kind       core.ErrorKind
		typ, code  string
		retryAfter time.Duration
		until      time.Time
	}{
		{"plain 400", 400, errBody("invalid_request_error", "messages: field required", ""), nil,
			core.ErrClient, "invalid_request_error", "upstream_invalid_request_error", 0, time.Time{}},
		{"forced tool_choice 400", 400, errBody("invalid_request_error", `tool_choice: type \"tool\" and \"any\" are not supported for this model.`, ""), nil,
			core.ErrClient, "invalid_request_error", "upstream_invalid_request_error", 0, time.Time{}},
		{"credit balance message", 400, errBody("invalid_request_error", "Your credit balance is too low to access the Anthropic API. Please go to Plans & Billing to upgrade or purchase credits.", ""), nil,
			core.ErrExhausted, "invalid_request_error", "upstream_invalid_request_error", 0, time.Time{}},
		{"credit balance code", 400, errBody("invalid_request_error", "balance", `{"error_code":"credit_balance_too_low"}`), nil,
			core.ErrExhausted, "invalid_request_error", "upstream_credit_balance_too_low", 0, time.Time{}},
		{"usage limit with regain date", 400, errBody("invalid_request_error", "You have reached your specified API usage limits. You will regain access on 2026-12-15 at 00:00 UTC.", ""), nil,
			core.ErrExhausted, "invalid_request_error", "upstream_invalid_request_error", 0, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)},
		{"workspace usage limit", 400, errBody("invalid_request_error", "You have reached your specified workspace API usage limits.", ""), nil,
			core.ErrExhausted, "invalid_request_error", "upstream_invalid_request_error", 0, time.Time{}},
		{"spend limit code on 400", 400, errBody("invalid_request_error", "limit", `{"error_code":"enforced_spend_limit_reached"}`), nil,
			core.ErrExhausted, "invalid_request_error", "upstream_enforced_spend_limit_reached", 0, nextMonth},
		{"413 from cloudflare html", 413, []byte("<html><body>413 Request Entity Too Large</body></html>"), nil,
			core.ErrClient, "request_too_large", "upstream_request_too_large", 0, time.Time{}},
		{"422", 422, errBody("invalid_request_error", "bad", ""), nil,
			core.ErrClient, "invalid_request_error", "upstream_invalid_request_error", 0, time.Time{}},
		{"401", 401, errBody("authentication_error", "invalid x-api-key", ""), nil,
			core.ErrAuth, "authentication_error", "upstream_authentication_error", 0, time.Time{}},
		{"403 permission", 403, errBody("permission_error", "no access", ""), nil,
			core.ErrAuth, "permission_error", "upstream_permission_error", 0, time.Time{}},
		{"402 billing", 402, errBody("billing_error", "payment failed", ""), nil,
			core.ErrExhausted, "billing_error", "upstream_billing_error", 0, testNow.Add(time.Hour)},
		{"404 model", 404, errBody("not_found_error", "model: claude-x", ""), nil,
			core.ErrModel, "not_found_error", "upstream_not_found_error", 0, time.Time{}},
		{"409 conflict", 409, errBody("conflict_error", "conflict", ""), nil,
			core.ErrClient, "conflict_error", "upstream_conflict_error", 0, time.Time{}},
		{"429 retry-after", 429, errBody("rate_limit_error", "rate limited", ""), hdr("retry-after", "12"),
			core.ErrRateLimit, "rate_limit_error", "upstream_rate_limit_error", 12 * time.Second, time.Time{}},
		{"429 retry-after http date", 429, errBody("rate_limit_error", "rl", ""), hdr("retry-after", testNow.Add(90*time.Second).Format(http.TimeFormat)),
			core.ErrRateLimit, "rate_limit_error", "upstream_rate_limit_error", 90 * time.Second, time.Time{}},
		{"429 reset of empty bucket", 429, errBody("rate_limit_error", "rl", ""), hdr(
			"anthropic-ratelimit-requests-remaining", "10", "anthropic-ratelimit-requests-reset", testNow.Add(5*time.Second).Format(time.RFC3339),
			"anthropic-ratelimit-output-tokens-remaining", "0", "anthropic-ratelimit-output-tokens-reset", testNow.Add(40*time.Second).Format(time.RFC3339)),
			core.ErrRateLimit, "rate_limit_error", "upstream_rate_limit_error", 40 * time.Second, time.Time{}},
		{"429 soonest reset", 429, errBody("rate_limit_error", "rl", ""), hdr(
			"anthropic-ratelimit-tokens-reset", testNow.Add(20*time.Second).Format(time.RFC3339),
			"anthropic-ratelimit-requests-reset", testNow.Add(7*time.Second).Format(time.RFC3339)),
			core.ErrRateLimit, "rate_limit_error", "upstream_rate_limit_error", 7 * time.Second, time.Time{}},
		{"429 ramp limit", 429, errBody("rate_limit_error", "ramp", `{"error_code":"ramp_limit_exceeded"}`), hdr("retry-after", "3"),
			core.ErrRateLimit, "rate_limit_error", "upstream_ramp_limit_exceeded", 3 * time.Second, time.Time{}},
		{"429 spend cap", 429, errBody("rate_limit_error", "spend cap", `{"error_code":"enforced_spend_limit_reached"}`), nil,
			core.ErrExhausted, "rate_limit_error", "upstream_enforced_spend_limit_reached", 0, nextMonth},
		{"429 credit balance code", 429, errBody("rate_limit_error", "out of credit", `{"error_code":"credit_balance_too_low"}`), hdr("retry-after", "5"),
			core.ErrExhausted, "rate_limit_error", "upstream_credit_balance_too_low", 0, time.Time{}},
		{"429 credit balance message", 429, errBody("rate_limit_error", "Your credit balance is too low to access the API.", ""), nil,
			core.ErrExhausted, "rate_limit_error", "upstream_rate_limit_error", 0, time.Time{}},
		{"429 usage limits with regain date", 429, errBody("rate_limit_error", "You have reached your specified API usage limits. You will regain access on 2026-12-01 at 00:00 UTC.", ""), nil,
			core.ErrExhausted, "rate_limit_error", "upstream_rate_limit_error", 0, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		{"429 no hints", 429, errBody("rate_limit_error", "rl", ""), nil,
			core.ErrRateLimit, "rate_limit_error", "upstream_rate_limit_error", 0, time.Time{}},
		{"500", 500, errBody("api_error", "internal", ""), nil,
			core.ErrUnavailable, "api_error", "upstream_api_error", 0, time.Time{}},
		{"502 no body", 502, nil, nil,
			core.ErrUnavailable, "api_error", "upstream_api_error", 0, time.Time{}},
		{"503", 503, errBody("api_error", "unavailable", ""), nil,
			core.ErrUnavailable, "api_error", "upstream_api_error", 0, time.Time{}},
		{"504", 504, errBody("timeout_error", "timeout", ""), nil,
			core.ErrUnavailable, "timeout_error", "upstream_timeout_error", 0, time.Time{}},
		{"529", 529, errBody("overloaded_error", "Overloaded", ""), nil,
			core.ErrUnavailable, "overloaded_error", "upstream_overloaded_error", 0, time.Time{}},
		{"details not an object", 400, errBody("invalid_request_error", "x", `"weird"`), nil,
			core.ErrClient, "invalid_request_error", "upstream_invalid_request_error", 0, time.Time{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := classify(c.status, c.body, c.h, testNow)
			if e.Kind != c.kind || e.Type != c.typ || e.Code != c.code || e.Status != c.status || e.RetryAfter != c.retryAfter || !e.Until.Equal(c.until) {
				t.Errorf("got kind=%d type=%s code=%s status=%d retry=%v until=%v\nwant kind=%d type=%s code=%s retry=%v until=%v",
					e.Kind, e.Type, e.Code, e.Status, e.RetryAfter, e.Until, c.kind, c.typ, c.code, c.retryAfter, c.until)
			}
			if e.Message == "" || strings.Contains(e.Message, "<html") {
				t.Errorf("message = %q", e.Message)
			}
		})
	}
}

func TestClassifyTruncatesMessage(t *testing.T) {
	long := strings.Repeat("é", 400) // 800 bytes
	e := classify(400, errBody("invalid_request_error", long, ""), nil, testNow)
	if len(e.Message) > maxMessageLen || len(e.Message) < maxMessageLen-1 || !strings.HasPrefix(long, e.Message) {
		t.Fatalf("len %d", len(e.Message))
	}
}

func TestFirstOfNextMonth(t *testing.T) {
	for in, want := range map[time.Time]time.Time{
		time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC):                   time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 1, 31, 12, 0, 0, 0, time.UTC):                     time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 3, 31, 23, 0, 0, 0, time.FixedZone("x", -5*3600)): time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC),
	} {
		if got := firstOfNextMonth(in); !got.Equal(want) {
			t.Errorf("firstOfNextMonth(%v) = %v, want %v", in, got, want)
		}
	}
}

func TestParseRateLimit(t *testing.T) {
	reset := "2026-11-24T10:31:00Z"
	cases := []struct {
		name      string
		h         http.Header
		req, tok  int
		wantReset string
	}{
		{"none", http.Header{}, -1, -1, ""},
		{"all", hdr("anthropic-ratelimit-requests-remaining", "3999", "anthropic-ratelimit-tokens-remaining", "1990000",
			"anthropic-ratelimit-tokens-reset", reset, "anthropic-ratelimit-requests-reset", "2026-11-24T10:30:01Z"), 3999, 1990000, reset},
		{"input fallback", hdr("anthropic-ratelimit-input-tokens-remaining", "500", "anthropic-ratelimit-requests-reset", reset), -1, 500, reset},
		{"garbage", hdr("anthropic-ratelimit-requests-remaining", "lots"), -1, -1, ""},
	}
	for _, c := range cases {
		rl := parseRateLimit(c.h)
		if rl.RequestsRemaining != c.req || rl.TokensRemaining != c.tok {
			t.Errorf("%s: %+v", c.name, rl)
		}
		if (c.wantReset == "") != rl.Reset.IsZero() || (c.wantReset != "" && rl.Reset.Format(time.RFC3339) != c.wantReset) {
			t.Errorf("%s: reset %v", c.name, rl.Reset)
		}
	}
}

// Only an empty balance is OutOfCredit; spend caps are not.
func TestOutOfCredit(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   []byte
		want   bool
	}{
		{400, errBody("invalid_request_error", "Your credit balance is too low to access the Anthropic API.", ""), true},
		{400, errBody("invalid_request_error", "low", `{"error_code":"credit_balance_too_low"}`), true},
		{402, errBody("billing_error", "payment required", ""), true},
		{400, errBody("invalid_request_error", "You have reached your specified API usage limits.", ""), false},
		{429, errBody("rate_limit_error", "slow down", ""), false},
	} {
		if e := classify(tc.status, tc.body, nil, testNow); e.OutOfCredit != tc.want {
			t.Errorf("%d %s: OutOfCredit = %v", tc.status, tc.body, e.OutOfCredit)
		}
	}
}
