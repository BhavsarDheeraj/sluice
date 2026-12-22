package billing

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

const (
	antAdmin = "sk-ant-admin01-SECRETSECRETSECRET"
	oaiAdmin = "sk-admin-SECRETSECRETSECRET"
)

var ctx = context.Background()

func day(s string) time.Time {
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestToMicros(t *testing.T) {
	for _, c := range []struct {
		in    string
		shift int
		want  int64
		ok    bool
	}{
		{"123.456", 4, 1234560, true}, // cents
		{"123.45", 4, 1234500, true},
		{"0.00005", 4, 1, true}, // half rounds away from zero
		{"0.00004", 4, 0, true},
		{"123.78912", 4, 1237891, true},
		{"-1.5", 4, -15000, true},
		{"-0.00005", 4, -1, true},
		{"0", 4, 0, true},
		{"0.06", 6, 60000, true}, // dollars
		{"0.1", 6, 100000, true},
		{"1.0000005", 6, 1000001, true},
		{"1.0000004999", 6, 1000000, true},
		{"1e-3", 6, 1000, true},
		{"12345678.123456", 6, 12345678123456, true},
		{"", 6, 0, false},
		{"abc", 6, 0, false},
		{"1e30", 6, 0, false}, // overflows int64
	} {
		got, ok := toMicros(c.in, c.shift)
		if got != c.want || ok != c.ok {
			t.Errorf("toMicros(%q,%d) = %d,%v; want %d,%v", c.in, c.shift, got, ok, c.want, c.ok)
		}
	}
}

func TestEndpoint(t *testing.T) {
	for _, base := range []string{"https://x.test", "https://x.test/", "https://x.test/v1", "https://x.test/v1/", " https://x.test/v1// "} {
		got, err := endpoint(base, "https://def.test", "/v1/organization/costs")
		if err != nil || got != "https://x.test/v1/organization/costs" {
			t.Errorf("endpoint(%q) = %q, %v", base, got, err)
		}
	}
	if got, _ := endpoint("", "https://def.test", "/v1/a"); got != "https://def.test/v1/a" {
		t.Errorf("default base: %q", got)
	}
	for _, bad := range []string{"ftp://x", "not a url", "://x"} {
		var e *Error
		if _, err := endpoint(bad, "https://def.test", "/v1/a"); !errors.As(err, &e) || e.Type != "bad_base_url" {
			t.Errorf("endpoint(%q) err = %v", bad, err)
		}
	}
}

func TestAnthropicDailyCostPaginatesAndSums(t *testing.T) {
	up := testupstream.New()
	defer up.Close()
	up.SetAdminKey(testupstream.Anthropic, antAdmin)
	up.SetBillingPageSize(3)
	since := day("2026-10-01").Add(15 * time.Hour) // snapped down to the day
	until := day("2026-10-11")
	up.AddDailyCost(testupstream.Anthropic, day("2026-10-01"), 1_234_560) // 123.456 cents
	up.AddDailyCost(testupstream.Anthropic, day("2026-10-01"), 10_000)    // second row, same day
	up.AddDailyCost(testupstream.Anthropic, day("2026-10-07").Add(5*time.Hour), 5_000_000)
	up.AddDailyCost(testupstream.Anthropic, day("2026-10-10"), 1)
	up.AddDailyCost(testupstream.Anthropic, day("2026-10-11"), 999) // outside the window
	up.AddDailyCost(testupstream.OpenAI, day("2026-10-02"), 777)    // other provider

	for _, base := range []string{up.URL(), up.URL() + "/", up.URL() + "/v1", up.URL() + "/v1/"} {
		got, err := AnthropicDailyCost(ctx, up.Client(), base, antAdmin, since, until)
		if err != nil {
			t.Fatalf("%s: %v", base, err)
		}
		if len(got) != 10 {
			t.Fatalf("%s: %d buckets, want 10: %+v", base, len(got), got)
		}
		want := map[string]int64{"2026-10-01": 1_244_560, "2026-10-07": 5_000_000, "2026-10-10": 1}
		for i, b := range got {
			d := b.Start.Format("2006-01-02")
			if b.Start != day("2026-10-01").AddDate(0, 0, i) || b.End != b.Start.Add(24*time.Hour) || b.Micros != want[d] {
				t.Errorf("%s: bucket %d = %+v", base, i, b)
			}
		}
	}
	reqs := up.Requests(testupstream.Anthropic)
	if len(reqs) != 16 { // 4 bases * ceil(10/3) pages
		t.Fatalf("%d requests, want 16", len(reqs))
	}
	h := reqs[0].Header
	if h.Get("x-api-key") != antAdmin || h.Get("anthropic-version") != "2023-06-01" || reqs[0].Path != "/v1/organizations/cost_report" {
		t.Errorf("request = %s %v", reqs[0].Path, h)
	}
}

func TestOpenAIDailyCostPaginatesAndSums(t *testing.T) {
	up := testupstream.New()
	defer up.Close()
	up.SetAdminKey(testupstream.OpenAI, oaiAdmin)
	up.SetBillingPageSize(2)
	up.AddDailyCost(testupstream.OpenAI, day("2026-10-01"), 60_000) // 0.06 USD
	up.AddDailyCost(testupstream.OpenAI, day("2026-10-01"), 100_000)
	up.AddDailyCost(testupstream.OpenAI, day("2026-10-05"), 1_000_001)
	until := day("2026-10-05").Add(6 * time.Hour) // today's partial bucket is included

	got, err := OpenAIDailyCost(ctx, up.Client(), up.URL()+"/v1", oaiAdmin, day("2026-10-01"), until)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 || got[0].Micros != 160_000 || got[4].Micros != 1_000_001 || got[4].Start != day("2026-10-05") {
		t.Fatalf("buckets = %+v", got)
	}
	for _, b := range got[1:4] {
		if b.Micros != 0 {
			t.Errorf("empty day = %+v", b)
		}
	}
	reqs := up.Requests(testupstream.OpenAI)
	if len(reqs) != 3 || reqs[0].Header.Get("Authorization") != "Bearer "+oaiAdmin || reqs[0].Path != "/v1/organization/costs" {
		t.Fatalf("requests = %d %+v", len(reqs), reqs[0])
	}
}

func TestOpenAIFloatRounding(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"object":"page","data":[{"object":"bucket","start_time":1759276800,"end_time":1759363200,"results":[
			{"amount":{"value":0.1,"currency":"usd"}},{"amount":{"value":0.2,"currency":"usd"}},
			{"amount":{"value":0.0000005,"currency":"usd"}},{"amount":{"value":1.23456749,"currency":"usd"}},
			{"amount":null},{}]}],"has_more":false,"next_page":null}`)
	}))
	defer ts.Close()
	got, err := OpenAIDailyCost(ctx, ts.Client(), ts.URL, oaiAdmin, day("2025-10-01"), day("2025-10-02"))
	if err != nil {
		t.Fatal(err)
	}
	// 100000 + 200000 + 1 (half up) + 1234567
	if len(got) != 1 || got[0].Micros != 1_534_568 || got[0].Start != time.Unix(1759276800, 0).UTC() {
		t.Fatalf("buckets = %+v", got)
	}
}

func TestAnthropicCentsExact(t *testing.T) {
	var q string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q = r.URL.RawQuery
		io.WriteString(w, `{"data":[{"starting_at":"2026-10-01T00:00:00Z","ending_at":"2026-10-02T00:00:00Z","results":[
			{"currency":"USD","amount":"123.456"},{"currency":"USD","amount":"0.00005"},{"currency":"USD","amount":"123.78912"}]}],
			"has_more":false,"next_page":null}`)
	}))
	defer ts.Close()
	got, err := AnthropicDailyCost(ctx, ts.Client(), ts.URL, antAdmin, day("2026-10-01"), day("2026-10-02"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Micros != 1_234_560+1+1_237_891 {
		t.Fatalf("buckets = %+v", got)
	}
	for _, want := range []string{"starting_at=2026-10-01T00%3A00%3A00Z", "ending_at=2026-10-02T00%3A00%3A00Z", "bucket_width=1d", "limit=31"} {
		if !strings.Contains(q, want) {
			t.Errorf("query %q lacks %q", q, want)
		}
	}
}

func TestCostInvalidResponses(t *testing.T) {
	for name, body := range map[string]string{
		"not json":   `<html>`,
		"bad amount": `{"data":[{"starting_at":"2026-10-01T00:00:00Z","ending_at":"2026-10-02T00:00:00Z","results":[{"currency":"USD","amount":"x"}]}]}`,
		"bad time":   `{"data":[{"starting_at":"yesterday","ending_at":"2026-10-02T00:00:00Z","results":[]}]}`,
		"not usd":    `{"data":[{"starting_at":"2026-10-01T00:00:00Z","ending_at":"2026-10-02T00:00:00Z","results":[{"currency":"EUR","amount":"1"}]}]}`,
	} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		_, err := AnthropicDailyCost(ctx, ts.Client(), ts.URL, antAdmin, day("2026-10-01"), day("2026-10-02"))
		ts.Close()
		var e *Error
		if !errors.As(err, &e) || e.Type != "invalid_response" {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestCostPaginationBounded(t *testing.T) {
	n := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		io.WriteString(w, `{"object":"page","data":[],"has_more":true,"next_page":"p`+r.URL.Query().Get("page")+`x"}`)
	}))
	defer ts.Close()
	_, err := OpenAIDailyCost(ctx, ts.Client(), ts.URL, oaiAdmin, day("2026-10-01"), day("2026-10-02"))
	if err == nil || n != maxPages {
		t.Fatalf("err = %v after %d pages", err, n)
	}
	// A repeated cursor ends the loop instead of spinning.
	n = 0
	ts2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		io.WriteString(w, `{"data":[],"has_more":true,"next_page":"same"}`)
	}))
	defer ts2.Close()
	if _, err := AnthropicDailyCost(ctx, ts2.Client(), ts2.URL, antAdmin, day("2026-10-01"), day("2026-10-02")); err != nil || n != 2 {
		t.Fatalf("err = %v after %d pages", err, n)
	}
}

func TestCostAuthErrors(t *testing.T) {
	up := testupstream.New()
	defer up.Close()
	up.SetAdminKey(testupstream.Anthropic, antAdmin)
	up.SetAdminKey(testupstream.OpenAI, oaiAdmin)
	const normal = "sk-proj-NORMALKEYNORMALKEY"

	_, err := AnthropicDailyCost(ctx, up.Client(), up.URL(), normal, day("2026-10-01"), day("2026-10-03"))
	var e *Error
	if !errors.As(err, &e) || e.Type != "auth" || e.Status != 401 || !strings.Contains(e.Message, "Admin key") {
		t.Fatalf("anthropic 401: %#v", err)
	}
	_, err = OpenAIDailyCost(ctx, up.Client(), up.URL(), normal, day("2026-10-01"), day("2026-10-03"))
	if !errors.As(err, &e) || e.Type != "auth" || !strings.Contains(e.Message, "Admin key") {
		t.Fatalf("openai 401: %#v", err)
	}

	up.FailBilling(testupstream.AnthropicCostPath, 403)
	_, err = AnthropicDailyCost(ctx, up.Client(), up.URL(), antAdmin, day("2026-10-01"), day("2026-10-03"))
	if !errors.As(err, &e) || e.Type != "auth" || e.Status != 403 {
		t.Fatalf("anthropic 403: %#v", err)
	}
	for status, typ := range map[int]string{404: "not_found", 429: "rate_limit", 500: "upstream"} {
		up.FailBilling(testupstream.OpenAICostPath, status)
		_, err = OpenAIDailyCost(ctx, up.Client(), up.URL(), oaiAdmin, day("2026-10-01"), day("2026-10-03"))
		if !errors.As(err, &e) || e.Type != typ || e.Status != status {
			t.Errorf("openai %d: %#v", status, err)
		}
	}
}

// The provider's own message is passed on, with any key in it redacted.
func TestErrorsNeverContainKeys(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		io.WriteString(w, `{"error":{"message":"Incorrect API key provided: `+oaiAdmin+` (also sk-adm***CRET).","type":"invalid_request_error"}}`)
	}))
	defer ts.Close()
	_, err := OpenAIDailyCost(ctx, ts.Client(), ts.URL, oaiAdmin, day("2026-10-01"), day("2026-10-02"))
	if err == nil || strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "CRET") || !strings.Contains(err.Error(), "Incorrect API key provided") {
		t.Fatalf("err = %v", err)
	}
	ts.Close() // network error
	for _, f := range []func() error{
		func() error {
			_, err := OpenAIDailyCost(ctx, ts.Client(), ts.URL, oaiAdmin, day("2026-10-01"), day("2026-10-02"))
			return err
		},
		func() error {
			_, err := AnthropicDailyCost(ctx, ts.Client(), ts.URL, antAdmin, day("2026-10-01"), day("2026-10-02"))
			return err
		},
		func() error { _, err := OpenAICreditGrants(ctx, ts.Client(), ts.URL, oaiAdmin); return err },
	} {
		err := f()
		var e *Error
		if !errors.As(err, &e) || e.Type != "network" || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("network err = %#v", err)
		}
	}
}

func TestTimeout(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer ts.Close()
	c, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, err := AnthropicDailyCost(c, ts.Client(), ts.URL, antAdmin, day("2026-10-01"), day("2026-10-02"))
	var e *Error
	if !errors.As(err, &e) || e.Type != "network" || !strings.Contains(e.Message, "timed out") {
		t.Fatalf("err = %#v", err)
	}
}

func TestOpenAICreditGrants(t *testing.T) {
	up := testupstream.New()
	defer up.Close()

	// Not configured: the fake refuses like the real API does for API keys.
	if _, err := OpenAICreditGrants(ctx, up.Client(), up.URL(), oaiAdmin); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("default: %v", err)
	}
	up.SetCreditGrants(100_000_000, 12_345_678)
	for _, base := range []string{up.URL(), up.URL() + "/v1/"} {
		b, err := OpenAICreditGrants(ctx, up.Client(), base, oaiAdmin)
		if err != nil || b != (Balance{AvailableMicros: 87_654_322, GrantedMicros: 100_000_000, UsedMicros: 12_345_678}) {
			t.Fatalf("%s: %+v %v", base, b, err)
		}
	}
	reqs := up.Requests(testupstream.OpenAI)
	if r := reqs[len(reqs)-1]; r.Path != "/v1/dashboard/billing/credit_grants" || r.Header.Get("Authorization") != "Bearer "+oaiAdmin {
		t.Fatalf("request = %+v", r)
	}
	for _, status := range []int{401, 403, 404} {
		up.FailBilling(testupstream.OpenAICreditGrantsPath, status)
		if _, err := OpenAICreditGrants(ctx, up.Client(), up.URL(), oaiAdmin); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%d: %v", status, err)
		}
	}
	up.FailBilling(testupstream.OpenAICreditGrantsPath, 500)
	var e *Error
	if _, err := OpenAICreditGrants(ctx, up.Client(), up.URL(), oaiAdmin); errors.Is(err, ErrUnsupported) || !errors.As(err, &e) || e.Status != 500 {
		t.Errorf("500: %v", err)
	}
}

func TestOpenAICreditGrantsShapes(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
		want   Balance
		err    string // "" ok, "unsupported", or an *Error type
	}{
		"floats":      {200, `{"object":"credit_summary","total_granted":18.0,"total_used":0.1234565,"total_available":17.8765435}`, Balance{17_876_544, 18_000_000, 123_457}, ""},
		"only avail":  {200, `{"total_available":5}`, Balance{AvailableMicros: 5_000_000}, ""},
		"no avail":    {200, `{"total_granted":5}`, Balance{}, "invalid_response"},
		"html":        {200, `<html>`, Balance{}, "invalid_response"},
		"session key": {400, `{"error":{"message":"Your request to GET /dashboard/billing/credit_grants must be made with a session key (that is, it can only be made from the browser)."}}`, Balance{}, "unsupported"},
		"plain 400":   {400, `{"error":{"message":"bad"}}`, Balance{}, "upstream"},
	} {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
			io.WriteString(w, c.body)
		}))
		b, err := OpenAICreditGrants(ctx, ts.Client(), ts.URL, oaiAdmin)
		ts.Close()
		var e *Error
		switch {
		case c.err == "" && (err != nil || b != c.want):
			t.Errorf("%s: %+v %v", name, b, err)
		case c.err == "unsupported" && !errors.Is(err, ErrUnsupported):
			t.Errorf("%s: %v", name, err)
		case c.err != "" && c.err != "unsupported" && (!errors.As(err, &e) || e.Type != c.err):
			t.Errorf("%s: %v", name, err)
		}
	}
}
