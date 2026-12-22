package billingsession

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// Time limits for one request and one whole read (variables for tests).
var (
	callTimeout = 8 * time.Second
	readTimeout = 30 * time.Second
)

const (
	maxJSONBody    = 1 << 20
	maxHTMLBody    = 4 << 20
	maxCookies     = 64
	maxCookieBytes = 8 << 10
)

var challengePage = regexp.MustCompile(`(?i)just a moment|challenge-platform|attention required`)

// Read reads the account's balance with s and returns a snapshot. It follows
// no redirects (a redirect means the session is signed out), bounds each
// request to 8 s and the whole read to 30 s, and applies every Set-Cookie
// the origin returns to s.Cookies, successful or not, so the caller must
// persist s afterwards. organization is the normalized organization ID.
// client may be nil; its redirect policy and cookie jar are not used.
func Read(ctx context.Context, client *http.Client, s *Session, organization string) (store.ConsoleSnapshot, error) {
	origin, ok := ValidOrigin(s.Origin)
	if !ok || origin != s.Origin || (s.Provider != "anthropic" && s.Provider != "openai") {
		return store.ConsoleSnapshot{}, invalid()
	}
	c := &http.Client{}
	if client != nil {
		c.Transport = client.Transport
	}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	r := &reader{ctx: ctx, client: c, s: s, org: organization}
	if s.Provider == "openai" {
		return r.openAI()
	}
	return r.anthropic()
}

type reader struct {
	ctx    context.Context
	client *http.Client
	s      *Session
	org    string
}

type getOpts struct {
	optional bool // 403/404 or a non-JSON answer return nil instead of failing
	html     bool
}

// get fetches path and returns the decoded JSON value or the HTML text.
// (nil, nil) is an optional miss.
func (r *reader) get(path string, o getOpts) (any, error) {
	if r.ctx.Err() != nil {
		return nil, fail(CodeTimeout)
	}
	ctx, cancel := context.WithTimeout(r.ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.s.Origin+path, nil)
	if err != nil {
		return nil, invalid()
	}
	for k, v := range r.s.Headers {
		req.Header.Set(k, v)
	}
	if o.html {
		req.Header.Set("Accept", "text/html")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if len(r.s.Cookies) > 0 {
		parts := make([]string, len(r.s.Cookies))
		for i, c := range r.s.Cookies {
			parts[i] = c.Name + "=" + c.Value
		}
		req.Header.Set("Cookie", strings.Join(parts, "; "))
	}
	res, err := r.client.Do(req)
	if err != nil {
		return nil, transportError(err)
	}
	defer res.Body.Close()
	r.rotate(req, res)
	limit := int64(maxJSONBody)
	if o.html {
		limit = maxHTMLBody
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, transportError(err)
	}
	st := res.StatusCode
	// Bot protection answers with an HTML challenge, not a login redirect;
	// signing in again would not help, so it is reported separately.
	if strings.EqualFold(res.Header.Get("Cf-Mitigated"), "challenge") ||
		(st == 403 && challengePage.Match(body[:min(len(body), 20_000)])) {
		return nil, fail(CodeBlocked)
	}
	if o.optional && (st == 403 || st == 404) {
		return nil, nil
	}
	if st == 401 || st == 403 || (st >= 300 && st < 400) {
		return nil, fail(CodeLoginRequired)
	}
	if st < 200 || st > 299 {
		return nil, fail(CodeUnavailable)
	}
	if int64(len(body)) > limit {
		return nil, fail(CodeLayoutChanged)
	}
	if o.html {
		return string(body), nil
	}
	if !strings.Contains(strings.ToLower(res.Header.Get("Content-Type")), "application/json") {
		if o.optional {
			return nil, nil
		}
		return nil, fail(CodeLoginRequired)
	}
	v := parseJSON(body)
	if v == nil && strings.TrimSpace(string(body)) != "null" {
		return nil, fail(CodeLayoutChanged)
	}
	if r.s.Provider == "openai" {
		// OpenAI answers with the organization's slug, not its id, so only
		// an id-shaped value can be compared.
		if o := res.Header.Get("Openai-Organization"); strings.HasPrefix(o, "org-") && o != r.org {
			return nil, fail(CodeOrganizationMismatch)
		}
	}
	return v, nil
}

func transportError(err error) error {
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return fail(CodeTimeout)
	}
	return fail(CodeUnavailable)
}

// rotate applies the response's Set-Cookie headers to the session: a cookie
// the origin refreshes replaces the stored value, an expired one is removed.
// Cookies for other domains, cookies scoped to a narrower path than "/", and
// invalid or oversized ones, are ignored: the session holds one value per
// name and sends it on every path, so a same-named sub-path cookie must not
// overwrite the root session cookie.
func (r *reader) rotate(req *http.Request, res *http.Response) {
	host := strings.ToLower(req.URL.Hostname())
	now := time.Now()
	for _, c := range res.Cookies() {
		if d := strings.ToLower(strings.TrimPrefix(c.Domain, ".")); d != "" && d != host && !strings.HasSuffix(host, "."+d) {
			continue
		}
		if c.Path != "" && c.Path != "/" {
			continue
		}
		if !cookieName.MatchString(c.Name) || strings.ContainsAny(c.Value, "\r\n\x00;") || len(c.Value) > maxCookieBytes {
			continue
		}
		i := -1
		for j, have := range r.s.Cookies {
			if have.Name == c.Name {
				i = j
				break
			}
		}
		expired := c.MaxAge < 0 || (!c.Expires.IsZero() && !c.Expires.After(now))
		switch {
		case expired && i >= 0:
			r.s.Cookies = append(r.s.Cookies[:i], r.s.Cookies[i+1:]...)
		case expired:
		case i >= 0:
			r.s.Cookies[i].Value = c.Value
		case len(r.s.Cookies) < maxCookies:
			r.s.Cookies = append(r.s.Cookies, Cookie{Name: c.Name, Value: c.Value})
		}
	}
}

func (r *reader) openAI() (store.ConsoleSnapshot, error) {
	bad := store.ConsoleSnapshot{}
	v, err := r.get("/dashboard/billing/credit_grants", getOpts{optional: true})
	if err != nil {
		return bad, err
	}
	if v == nil {
		if v, err = r.get("/v1/dashboard/billing/credit_grants", getOpts{}); err != nil {
			return bad, err
		}
	}
	data, ok := v.(map[string]any)
	if !ok {
		return bad, fail(CodeLayoutChanged)
	}
	total, ok := number(data["total_available"])
	if !ok || total < 0 || total > 1e9 {
		return bad, fail(CodeLayoutChanged)
	}
	if cur, present := data["currency"]; present && cur != nil && cur != "" && cur != false {
		if s, ok := cur.(string); !ok || strings.ToLower(s) != "usd" {
			return bad, fail(CodeLayoutChanged)
		}
	}
	return store.ConsoleSnapshot{OrganizationID: r.org, ObservedAt: time.Now().UnixMilli(), Currency: "USD",
		PurchasedMicros: int64(math.Round(total * 1e6)), Promotions: []store.ConsoleGrant{}}, nil
}

func (r *reader) anthropic() (store.ConsoleSnapshot, error) {
	bad := store.ConsoleSnapshot{}
	v, err := r.get("/api/organizations/"+r.org+"/prepaid/credits", getOpts{optional: true})
	if err != nil {
		return bad, err
	}
	// Use the JSON route only when it has the billing page's exact shape.
	data, _ := v.(map[string]any)
	if _, ok := data["promo_tranches"].([]any); !ok || data["currency"] != "USD" {
		data = nil
	} else if _, ok := data["amount_without_scoped_credits"]; !ok {
		data = nil
	}
	if data == nil {
		page, err := r.get("/settings/organization", getOpts{html: true})
		if err != nil {
			return bad, err
		}
		org, err := organizationFromHTML(page.(string))
		if err != nil {
			return bad, err
		}
		if org != strings.ToLower(r.org) {
			return bad, fail(CodeOrganizationMismatch)
		}
		if page, err = r.get("/settings/billing", getOpts{html: true}); err != nil {
			return bad, err
		}
		if data, err = billingFromHTML(page.(string)); err != nil {
			return bad, err
		}
	}
	v, err = r.get("/api/organizations/"+r.org+"/invoiced_balance", getOpts{})
	if err != nil {
		return bad, err
	}
	unpaid, ok := v.(map[string]any)
	if !ok {
		return bad, fail(CodeLayoutChanged)
	}
	return normalizeBilling(data, r.org, unpaid["amount"], time.Now().UnixMilli())
}

// Message is the admin-facing explanation of an import failure.
func Message(code string) string {
	switch code {
	case CodeOrganizationMismatch:
		return "The captured billing request belongs to another organization."
	case CodeLoginRequired:
		return "The provider rejected this session. Sign in again in your browser and copy a fresh request."
	case CodeBlocked:
		return "The provider's bot protection blocked the server. This session cannot be read from the server."
	case CodeInvalidImport:
		return "Paste a complete GET billing request copied as cURL from the provider Console."
	case CodeTimeout:
		return "The provider did not answer in time. Try again shortly; the previous connection has been kept."
	}
	return "Could not verify a credit balance with this session. The previous connection has been kept."
}

// ErrorCode is err's Code, or "unavailable" for any other error.
func ErrorCode(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return CodeTimeout
	}
	return CodeUnavailable
}
