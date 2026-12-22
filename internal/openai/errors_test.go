package openai

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

func TestClassifyHTTP(t *testing.T) {
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.UTC)
	nextMonth := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	hour := now.Add(time.Hour)
	body := func(typ, code, msg string) string {
		return `{"error":{"message":"` + msg + `","type":"` + typ + `","param":null,"code":"` + code + `"}}`
	}
	tests := []struct {
		name    string
		status  int
		headers map[string]string
		body    string
		kind    core.ErrorKind
		code    string
		typ     string
		retry   time.Duration
		until   time.Time
	}{
		{name: "400 invalid request", status: 400, body: body("invalid_request_error", "context_length_exceeded", "too long"), kind: core.ErrClient, code: "upstream_context_length_exceeded", typ: "invalid_request_error"},
		{name: "400 null code uses type", status: 400, body: `{"error":{"message":"bad","type":"invalid_request_error","param":"input","code":null}}`, kind: core.ErrClient, code: "upstream_invalid_request_error", typ: "invalid_request_error"},
		{name: "413", status: 413, body: "<html>too large</html>", kind: core.ErrClient, code: "upstream_error", typ: "api_error"},
		{name: "422", status: 422, body: body("invalid_request_error", "", "unprocessable"), kind: core.ErrClient, code: "upstream_invalid_request_error", typ: "invalid_request_error"},
		{name: "401", status: 401, body: body("invalid_request_error", "invalid_api_key", "Incorrect API key provided: sk-te***"), kind: core.ErrAuth, code: "upstream_invalid_api_key", typ: "invalid_request_error"},
		{name: "403 region", status: 403, body: body("invalid_request_error", "unsupported_country_region_territory", "Country, region, or territory not supported"), kind: core.ErrAuth, code: "upstream_unsupported_country_region_territory", typ: "invalid_request_error"},
		{name: "403 model not available to project", status: 403, body: body("invalid_request_error", "model_not_found", "Project `proj_abc` does not have access to model `gpt-6.2-sol`"), kind: core.ErrModel, code: "upstream_model_not_found", typ: "invalid_request_error"},
		{name: "403 model not available wording 2", status: 403, body: body("permission_error", "", "The model gpt-6.2-astra is not available to your project."), kind: core.ErrModel, code: "upstream_permission_error", typ: "permission_error"},
		{name: "404 model_not_found", status: 404, body: body("invalid_request_error", "model_not_found", "The model `gpt-9` does not exist"), kind: core.ErrModel, code: "upstream_model_not_found", typ: "invalid_request_error"},
		{name: "429 plain rate limit retry-after seconds", status: 429, headers: map[string]string{"retry-after": "7"}, body: body("requests", "rate_limit_exceeded", "Rate limit reached for requests"), kind: core.ErrRateLimit, code: "upstream_rate_limit_exceeded", typ: "requests", retry: 7 * time.Second},
		{name: "429 no code retry-after-ms wins", status: 429, headers: map[string]string{"retry-after-ms": "1500", "retry-after": "9"}, body: `{"error":{"message":"Rate limit reached for gpt-6-luna","type":"tokens","param":null,"code":null}}`, kind: core.ErrRateLimit, code: "upstream_tokens", typ: "tokens", retry: 1500 * time.Millisecond},
		{name: "429 slow_down reset headers", status: 429, headers: map[string]string{"x-ratelimit-reset-tokens": "6m0s", "x-ratelimit-reset-requests": "20ms"}, body: body("rate_limit_error", "slow_down", "Please slow down"), kind: core.ErrRateLimit, code: "upstream_slow_down", typ: "rate_limit_error", retry: 6 * time.Minute},
		{name: "429 retry-after http date", status: 429, headers: map[string]string{"retry-after": now.Add(42 * time.Second).Format(http.TimeFormat)}, body: body("rate_limit_error", "rate_limit_exceeded", "x"), kind: core.ErrRateLimit, code: "upstream_rate_limit_exceeded", typ: "rate_limit_error", retry: 42 * time.Second},
		{name: "429 no hints", status: 429, body: body("rate_limit_error", "rate_limit_exceeded", "x"), kind: core.ErrRateLimit, code: "upstream_rate_limit_exceeded", typ: "rate_limit_error"},
		{name: "429 insufficient_quota code", status: 429, body: body("insufficient_quota", "insufficient_quota", "You exceeded your current quota"), kind: core.ErrExhausted, code: "upstream_insufficient_quota", typ: "insufficient_quota", until: hour},
		{name: "429 insufficient_quota type only", status: 429, body: `{"error":{"message":"quota","type":"insufficient_quota","code":null}}`, kind: core.ErrExhausted, code: "upstream_insufficient_quota", typ: "insufficient_quota", until: hour},
		{name: "429 credit_balance_exhausted", status: 429, body: body("insufficient_quota", "credit_balance_exhausted", "Your credit balance is exhausted"), kind: core.ErrExhausted, code: "upstream_credit_balance_exhausted", typ: "insufficient_quota", until: hour},
		{name: "429 billing_hard_limit_reached", status: 429, headers: map[string]string{"retry-after": "5"}, body: body("insufficient_quota", "billing_hard_limit_reached", "Billing hard limit"), kind: core.ErrExhausted, code: "upstream_billing_hard_limit_reached", typ: "insufficient_quota", until: nextMonth},
		{name: "429 organization_spend_limit_exceeded", status: 429, body: body("insufficient_quota", "organization_spend_limit_exceeded", "org cap"), kind: core.ErrExhausted, code: "upstream_organization_spend_limit_exceeded", typ: "insufficient_quota", until: nextMonth},
		{name: "429 project_spend_limit_exceeded", status: 429, body: body("insufficient_quota", "project_spend_limit_exceeded", "project cap"), kind: core.ErrExhausted, code: "upstream_project_spend_limit_exceeded", typ: "insufficient_quota", until: nextMonth},
		{name: "429 organization_usage_limit_exceeded", status: 429, body: body("rate_limit_error", "organization_usage_limit_exceeded", "tier cap"), kind: core.ErrExhausted, code: "upstream_organization_usage_limit_exceeded", typ: "rate_limit_error", until: nextMonth},
		{name: "500", status: 500, body: body("server_error", "server_error", "The server had an error"), kind: core.ErrUnavailable, code: "upstream_server_error", typ: "server_error"},
		{name: "502 html", status: 502, body: "<html>Bad gateway</html>", kind: core.ErrUnavailable, code: "upstream_error", typ: "api_error"},
		{name: "503 overloaded with retry-after", status: 503, headers: map[string]string{"retry-after": "3"}, body: body("service_unavailable_error", "server_is_overloaded", "overloaded"), kind: core.ErrUnavailable, code: "upstream_server_is_overloaded", typ: "service_unavailable_error", retry: 3 * time.Second},
		{name: "504 empty body", status: 504, kind: core.ErrUnavailable, code: "upstream_error", typ: "api_error"},
		{name: "408", status: 408, kind: core.ErrUnavailable, code: "upstream_error", typ: "api_error"},
		{name: "418 other 4xx", status: 418, body: body("invalid_request_error", "", "teapot"), kind: core.ErrClient, code: "upstream_invalid_request_error", typ: "invalid_request_error"},
		{name: "numeric code", status: 400, body: `{"error":{"message":"x","type":"invalid_request_error","code":123}}`, kind: core.ErrClient, code: "upstream_123", typ: "invalid_request_error"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			for k, v := range tt.headers {
				h.Set(k, v)
			}
			e := classifyHTTP(tt.status, h, []byte(tt.body), now)
			if e.Kind != tt.kind || e.Code != tt.code || e.Type != tt.typ || e.Status != tt.status {
				t.Errorf("got kind=%d code=%q type=%q status=%d", e.Kind, e.Code, e.Type, e.Status)
			}
			if e.RetryAfter != tt.retry {
				t.Errorf("RetryAfter = %v, want %v", e.RetryAfter, tt.retry)
			}
			if !e.Until.Equal(tt.until) {
				t.Errorf("Until = %v, want %v", e.Until, tt.until)
			}
			if e.Message == "" {
				t.Error("empty message")
			}
		})
	}
}

func TestClassifyHTTPThroughOpen(t *testing.T) {
	srv, _ := serve(t, fake{status: 429, headers: map[string]string{"Content-Type": "application/json", "retry-after": "2"},
		body: `{"error":{"message":"Rate limit reached","type":"requests","param":null,"code":"rate_limit_exceeded"}}`})
	_, err := newTestProvider().Open(context.Background(), acct(srv.URL), "m", userReq("x"))
	var ue *core.UpstreamError
	if !errors.As(err, &ue) || ue.Kind != core.ErrRateLimit || ue.RetryAfter != 2*time.Second || ue.Message != "Rate limit reached" {
		t.Fatalf("err = %#v", err)
	}
}

func TestMessageTruncated(t *testing.T) {
	long := strings.Repeat("é", 400) // 800 bytes
	e := classifyHTTP(400, nil, []byte(`{"error":{"message":"`+long+`","type":"invalid_request_error"}}`), time.Now())
	if len(e.Message) > maxMessage || !strings.HasPrefix(long, e.Message) || len(e.Message) < maxMessage-1 {
		t.Errorf("len = %d", len(e.Message))
	}
}

func TestFirstOfNextMonth(t *testing.T) {
	for in, want := range map[string]string{
		"2026-11-24T10:00:00Z":      "2026-12-01T00:00:00Z",
		"2026-12-31T23:59:59Z":      "2027-01-01T00:00:00Z",
		"2026-12-01T03:00:00+05:30": "2026-12-01T00:00:00Z", // still Nov 30 in UTC
	} {
		ti, _ := time.Parse(time.RFC3339, in)
		if got := firstOfNextMonth(ti).Format(time.RFC3339); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
}

func TestNonJSONBodyNotEchoed(t *testing.T) {
	e := classifyHTTP(502, http.Header{}, []byte("<html>internal admin page: secret=42</html>"), time.Now())
	if strings.Contains(e.Message, "secret") || e.Message != "openai returned HTTP 502 Bad Gateway" {
		t.Fatalf("message %q", e.Message)
	}
}

// Only an empty balance is OutOfCredit; spend caps are not.
func TestOutOfCredit(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	for body, want := range map[string]bool{
		`{"error":{"message":"You exceeded your current quota","type":"insufficient_quota","code":"insufficient_quota"}}`: true,
		`{"error":{"message":"exhausted","type":"insufficient_quota","code":"credit_balance_exhausted"}}`:                 true,
		`{"error":{"message":"project cap","type":"insufficient_quota","code":"project_spend_limit_exceeded"}}`:           false,
		`{"error":{"message":"Rate limit reached","type":"requests","code":"rate_limit_exceeded"}}`:                       false,
	} {
		if e := classifyHTTP(429, http.Header{}, []byte(body), now); e.OutOfCredit != want {
			t.Errorf("%s: OutOfCredit = %v", body, e.OutOfCredit)
		}
	}
}
