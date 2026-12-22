// Package billing reads what an upstream account has spent, or has left, from
// the providers' admin APIs: Anthropic's and OpenAI's daily cost reports, and
// OpenAI's legacy (undocumented) credit-grants summary. Money is int64 micros
// (USD * 1e6), converted from the wire formats without float error.
//
// Neither provider documents an endpoint for the remaining prepaid balance, so
// the cost reports are the reliable source; they come in daily UTC buckets and
// lag the real spend by minutes to hours.
package billing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	anthropicDefaultBase = "https://api.anthropic.com"
	openaiDefaultBase    = "https://api.openai.com"
	anthropicVersion     = "2023-06-01"
	userAgent            = "sluice/1"

	// Page sizes are the documented maxima for daily buckets.
	anthropicPageLimit = 31
	openaiPageLimit    = 180

	// maxPages caps pagination in case an upstream keeps saying has_more.
	maxPages = 50
	// maxBody bounds one response held in memory.
	maxBody = 8 << 20
)

// Bucket is the spend in one provider time bucket, [Start, End).
type Bucket struct {
	Start, End time.Time
	Micros     int64
}

// Balance is a prepaid-credit summary.
type Balance struct {
	AvailableMicros, GrantedMicros, UsedMicros int64
}

// ErrUnsupported means the provider does not serve this to the key (for
// example the credit-grants endpoint refusing a normal API key). It is not an
// account failure; callers should fall back to another source.
var ErrUnsupported = errors.New("billing: not supported for this key")

// Error is a failed billing call. Message is safe to show an admin and never
// contains a key. Type is one of "auth", "not_found", "rate_limit",
// "upstream", "invalid_response", "network" or "bad_base_url".
type Error struct {
	Status  int // upstream HTTP status, 0 if none
	Type    string
	Message string
}

func (e *Error) Error() string { return e.Message }

// AnthropicDailyCost returns the organization's daily cost from the Admin
// API cost report, oldest first, for buckets starting on or after since's UTC
// day and ending by until (zero = now). adminKey must be an Admin API key
// (sk-ant-admin...); a normal API key gets an "auth" *Error.
func AnthropicDailyCost(ctx context.Context, hc *http.Client, baseURL, adminKey string, since, until time.Time) ([]Bucket, error) {
	base, err := endpoint(baseURL, anthropicDefaultBase, "/v1/organizations/cost_report")
	if err != nil {
		return nil, err
	}
	since, until = window(since, until)
	acc := map[time.Time]*Bucket{}
	page := ""
	for n := 0; ; n++ {
		if n == maxPages {
			return nil, &Error{Type: "upstream", Message: "Anthropic cost report has too many pages."}
		}
		q := url.Values{
			"starting_at":  {since.Format(time.RFC3339)},
			"ending_at":    {until.Format(time.RFC3339)},
			"bucket_width": {"1d"},
			"limit":        {strconv.Itoa(anthropicPageLimit)},
		}
		if page != "" {
			q.Set("page", page)
		}
		var body struct {
			Data []struct {
				StartingAt string `json:"starting_at"`
				EndingAt   string `json:"ending_at"`
				Results    []struct {
					Currency string `json:"currency"`
					Amount   string `json:"amount"`
				} `json:"results"`
			} `json:"data"`
			HasMore  bool    `json:"has_more"`
			NextPage *string `json:"next_page"`
		}
		err := get(ctx, hc, "Anthropic", base+"?"+q.Encode(), adminKey, func(h http.Header) {
			h.Set("x-api-key", adminKey)
			h.Set("anthropic-version", anthropicVersion)
		}, &body, costStatusError)
		if err != nil {
			return nil, err
		}
		for _, d := range body.Data {
			start, err1 := time.Parse(time.RFC3339, d.StartingAt)
			end, err2 := time.Parse(time.RFC3339, d.EndingAt)
			if err1 != nil || err2 != nil {
				return nil, invalid("Anthropic", "a bucket has an invalid time")
			}
			var sum int64
			for _, r := range d.Results {
				if r.Currency != "" && !strings.EqualFold(r.Currency, "USD") {
					return nil, invalid("Anthropic", "a cost is not in USD ("+clip(r.Currency, 8)+")")
				}
				m, ok := toMicros(r.Amount, 4) // cents -> micros is * 1e4
				if !ok {
					return nil, invalid("Anthropic", "a cost amount is not a number")
				}
				sum += m
			}
			add(acc, start, end, sum)
		}
		next := ""
		if body.NextPage != nil {
			next = *body.NextPage
		}
		if !body.HasMore || next == "" || next == page {
			break
		}
		page = next
	}
	return sorted(acc), nil
}

// OpenAIDailyCost returns the organization's daily cost from the Admin API
// costs endpoint, oldest first, for buckets starting on or after since's UTC
// day and before until (zero = now). The last bucket may be the current,
// still-growing day. adminKey must be an OpenAI Admin key.
func OpenAIDailyCost(ctx context.Context, hc *http.Client, baseURL, adminKey string, since, until time.Time) ([]Bucket, error) {
	base, err := endpoint(baseURL, openaiDefaultBase, "/v1/organization/costs")
	if err != nil {
		return nil, err
	}
	since, until = window(since, until)
	acc := map[time.Time]*Bucket{}
	page := ""
	for n := 0; ; n++ {
		if n == maxPages {
			return nil, &Error{Type: "upstream", Message: "OpenAI costs report has too many pages."}
		}
		q := url.Values{
			"start_time":   {strconv.FormatInt(since.Unix(), 10)},
			"end_time":     {strconv.FormatInt(until.Unix(), 10)},
			"bucket_width": {"1d"},
			"limit":        {strconv.Itoa(openaiPageLimit)},
		}
		if page != "" {
			q.Set("page", page)
		}
		var body struct {
			Data []struct {
				StartTime int64 `json:"start_time"`
				EndTime   int64 `json:"end_time"`
				Results   []struct {
					Amount *struct {
						Value    json.Number `json:"value"`
						Currency string      `json:"currency"`
					} `json:"amount"`
				} `json:"results"`
			} `json:"data"`
			HasMore  bool    `json:"has_more"`
			NextPage *string `json:"next_page"`
		}
		err := get(ctx, hc, "OpenAI", base+"?"+q.Encode(), adminKey, func(h http.Header) {
			h.Set("Authorization", "Bearer "+adminKey)
		}, &body, costStatusError)
		if err != nil {
			return nil, err
		}
		for _, d := range body.Data {
			var sum int64
			for _, r := range d.Results {
				if r.Amount == nil || r.Amount.Value == "" {
					continue
				}
				if r.Amount.Currency != "" && !strings.EqualFold(r.Amount.Currency, "usd") {
					return nil, invalid("OpenAI", "a cost is not in USD ("+clip(r.Amount.Currency, 8)+")")
				}
				m, ok := toMicros(string(r.Amount.Value), 6)
				if !ok {
					return nil, invalid("OpenAI", "a cost amount is not a number")
				}
				sum += m
			}
			add(acc, time.Unix(d.StartTime, 0).UTC(), time.Unix(d.EndTime, 0).UTC(), sum)
		}
		next := ""
		if body.NextPage != nil {
			next = *body.NextPage
		}
		if !body.HasMore || next == "" || next == page {
			break
		}
		page = next
	}
	return sorted(acc), nil
}

// OpenAICreditGrants reads the legacy /v1/dashboard/billing/credit_grants
// summary. OpenAI does not document it and usually refuses API keys, so
// 401/403/404 (and the "must be made with a session key" 400) are
// ErrUnsupported rather than an account failure.
func OpenAICreditGrants(ctx context.Context, hc *http.Client, baseURL, key string) (Balance, error) {
	u, err := endpoint(baseURL, openaiDefaultBase, "/v1/dashboard/billing/credit_grants")
	if err != nil {
		return Balance{}, err
	}
	var body struct {
		TotalGranted   *json.Number `json:"total_granted"`
		TotalUsed      *json.Number `json:"total_used"`
		TotalAvailable *json.Number `json:"total_available"`
	}
	err = get(ctx, hc, "OpenAI", u, key, func(h http.Header) {
		h.Set("Authorization", "Bearer "+key)
	}, &body, func(provider string, status int, msg string) error {
		switch {
		case status == 401 || status == 403 || status == 404 || status == 405:
			return ErrUnsupported
		case status == 400 && strings.Contains(strings.ToLower(msg), "session key"):
			return ErrUnsupported
		}
		return costStatusError(provider, status, msg)
	})
	if err != nil {
		return Balance{}, err
	}
	if body.TotalAvailable == nil {
		return Balance{}, invalid("OpenAI", "the credit summary has no total_available")
	}
	var b Balance
	var ok bool
	if b.AvailableMicros, ok = toMicros(string(*body.TotalAvailable), 6); !ok {
		return Balance{}, invalid("OpenAI", "total_available is not a number")
	}
	for _, f := range []struct {
		n   *json.Number
		dst *int64
	}{{body.TotalGranted, &b.GrantedMicros}, {body.TotalUsed, &b.UsedMicros}} {
		if f.n == nil {
			continue
		}
		if *f.dst, ok = toMicros(string(*f.n), 6); !ok {
			return Balance{}, invalid("OpenAI", "the credit summary has a non-numeric total")
		}
	}
	return b, nil
}

// endpoint joins base (with or without a trailing "/" or "/v1"; "" = the
// provider default) and path, which starts with /v1.
func endpoint(base, def, path string) (string, error) {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = def
	}
	base = strings.TrimSuffix(base, "/v1")
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", &Error{Type: "bad_base_url", Message: "The account's base URL is not a valid http(s) URL."}
	}
	return base + path, nil
}

// window snaps since down to its UTC day (buckets are UTC days) and defaults
// until to now.
func window(since, until time.Time) (time.Time, time.Time) {
	if until.IsZero() {
		until = time.Now()
	}
	since = since.UTC().Truncate(24 * time.Hour)
	return since, until.UTC().Truncate(time.Second)
}

// get does one GET and decodes a 2xx JSON body into out; a non-2xx status
// goes through onStatus with the provider's (redacted) error message.
func get(ctx context.Context, hc *http.Client, provider, u, key string, auth func(http.Header), out any,
	onStatus func(provider string, status int, msg string) error) error {
	if hc == nil {
		hc = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return &Error{Type: "bad_base_url", Message: "The account's base URL is not a valid http(s) URL."}
	}
	auth(req.Header)
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		msg := provider + " billing request failed: network error."
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			msg = provider + " billing request timed out."
		} else if ctx.Err() != nil {
			msg = provider + " billing request was canceled."
		}
		return &Error{Type: "network", Message: msg}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if resp.StatusCode/100 != 2 {
		return onStatus(provider, resp.StatusCode, redact(upstreamMessage(b), key))
	}
	if err := json.Unmarshal(b, out); err != nil {
		return invalid(provider, "the response is not valid JSON")
	}
	return nil
}

// costStatusError maps a non-2xx cost-report status to an *Error.
func costStatusError(provider string, status int, msg string) error {
	e := &Error{Status: status, Type: "upstream"}
	switch {
	case status == 401 || status == 403:
		e.Type = "auth"
		where := "Anthropic Console → Settings → Admin keys (organization accounts only)"
		if provider == "OpenAI" {
			where = "OpenAI Platform → Settings → Admin keys"
		}
		e.Message = fmt.Sprintf("%s rejected the admin key (HTTP %d). Reading costs needs an Admin key, not a normal API key; create one in %s.", provider, status, where)
	case status == 404:
		e.Type = "not_found"
		e.Message = fmt.Sprintf("%s has no cost report at this base URL (HTTP 404).", provider)
	case status == 429:
		e.Type = "rate_limit"
		e.Message = fmt.Sprintf("%s rate-limited the billing request (HTTP 429); it will be retried.", provider)
	default:
		e.Message = fmt.Sprintf("%s billing request failed (HTTP %d).", provider, status)
	}
	if msg != "" {
		e.Message += " " + provider + " said: " + msg
	}
	return e
}

func invalid(provider, what string) error {
	return &Error{Type: "invalid_response", Message: provider + " returned an unexpected billing response: " + what + "."}
}

// upstreamMessage pulls error.message out of either provider's error body.
func upstreamMessage(b []byte) string {
	var body struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &body) != nil {
		return ""
	}
	return clip(strings.TrimSpace(body.Error.Message), 300)
}

// keyLike matches provider key shapes, including OpenAI's masked echo
// ("sk-abc***xyz"), so no fragment of a key reaches an admin-visible message.
var keyLike = regexp.MustCompile(`sk-[A-Za-z0-9_\-*.]{4,}`)

func redact(msg, key string) string {
	if key != "" {
		msg = strings.ReplaceAll(msg, key, "[redacted]")
	}
	return keyLike.ReplaceAllString(msg, "[redacted]")
}

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// toMicros parses a decimal string and scales it by 10^shift to micros,
// rounding half away from zero: shift 4 for cents, 6 for dollars. It is
// exact (no float), so "123.456" cents is 1234560 micros.
func toMicros(s string, shift int) (int64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return 0, false
	}
	r.Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(shift)), nil)))
	num, den := r.Num(), r.Denom()
	q, m := new(big.Int).QuoRem(num, den, new(big.Int))
	// Round half away from zero: |2*rem| >= den.
	if m.Sign() != 0 && new(big.Int).Abs(new(big.Int).Lsh(m, 1)).Cmp(den) >= 0 {
		q.Add(q, big.NewInt(int64(num.Sign())))
	}
	if !q.IsInt64() {
		return 0, false
	}
	return q.Int64(), true
}

// add sums micros into the bucket starting at start, so a bucket split
// across pages (or repeated) is counted once per row, not dropped.
func add(acc map[time.Time]*Bucket, start, end time.Time, micros int64) {
	start, end = start.UTC(), end.UTC()
	if b := acc[start]; b != nil {
		b.Micros += micros
		if end.After(b.End) {
			b.End = end
		}
		return
	}
	acc[start] = &Bucket{Start: start, End: end, Micros: micros}
}

func sorted(acc map[time.Time]*Bucket) []Bucket {
	out := make([]Bucket, 0, len(acc))
	for _, b := range acc {
		out = append(out, *b)
	}
	slices.SortFunc(out, func(a, b Bucket) int { return a.Start.Compare(b.Start) })
	return out
}
