package billingsession

import (
	"bytes"
	"encoding/json"
	"html"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// The Console's server-rendered billing payload is undocumented. Only JSON
// records are parsed; inline scripts are never executed and balances are
// never inferred from visible text.

var (
	flightPush   = regexp.MustCompile(`(?s)^self\.__next_f\.push\((.*)\)\s*;?$`)
	scriptBlock  = regexp.MustCompile(`(?is)<script\b[^>]*>(.*?)</script\s*>`)
	styleBlock   = regexp.MustCompile(`(?is)<style\b[^>]*>.*?</style\s*>`)
	anyTag       = regexp.MustCompile(`(?s)<[^>]*>`)
	namedEntity  = regexp.MustCompile(`&(?:nbsp|amp|quot|apos|lt|gt);`)
	numEntity    = regexp.MustCompile(`(?i)&#(x[0-9a-f]+|\d+);`)
	visibleOrgID = regexp.MustCompile(`(?i)Organization\s+ID\s*:\s*([0-9a-f-]{36})`)
	flightOrgID  = regexp.MustCompile(`(?i)Organization ID(?s:.){0,120}?\b([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})`)
	loginPage    = regexp.MustCompile(`(?i)continue with (?:email|google)|verify email address|sign.?in|log.?in`)
)

// visibleHTML is the page's text with scripts, styles and tags removed and
// the common entities decoded.
func visibleHTML(h string) string {
	h = scriptBlock.ReplaceAllString(h, " ")
	h = styleBlock.ReplaceAllString(h, " ")
	h = anyTag.ReplaceAllString(h, " ")
	h = namedEntity.ReplaceAllStringFunc(h, func(s string) string {
		if s == "&nbsp;" {
			return " "
		}
		return html.UnescapeString(s)
	})
	return numEntity.ReplaceAllStringFunc(h, func(s string) string {
		v := numEntity.FindStringSubmatch(s)[1]
		var n uint64
		var err error
		if v[0] == 'x' || v[0] == 'X' {
			n, err = strconv.ParseUint(v[1:], 16, 32)
		} else {
			n, err = strconv.ParseUint(v, 10, 32)
		}
		if err != nil || n > 0x10ffff {
			return ""
		}
		return string(rune(n))
	})
}

// organizationFromHTML reads the selected organization's UUID from the
// Console's Settings > Organization page, from its visible text or, when it
// is rendered client-side, from the streamed Flight data.
func organizationFromHTML(h string) (string, error) {
	text := visibleHTML(h)
	m := visibleOrgID.FindStringSubmatch(text)
	if m == nil {
		m = flightOrgID.FindStringSubmatch(strings.ReplaceAll(h, `\"`, `"`))
	}
	if m == nil {
		if loginPage.MatchString(text) {
			return "", fail(CodeLoginRequired)
		}
		return "", fail(CodeLayoutChanged)
	}
	return strings.ToLower(m[1]), nil
}

// billingFromHTML extracts the billing record from the Settings > Billing
// page's inline Flight scripts.
func billingFromHTML(h string) (map[string]any, error) {
	var scripts []string
	for _, m := range scriptBlock.FindAllStringSubmatch(h, -1) {
		scripts = append(scripts, strings.TrimSpace(m[1]))
	}
	return billingRecord(scripts)
}

// billingRecord joins the Next.js Flight chunks pushed by inline scripts and
// returns the first record shaped {"ok":true,"value":{"promo_tranches":[...]}}.
func billingRecord(scripts []string) (map[string]any, error) {
	var chunks strings.Builder
	for _, text := range scripts {
		m := flightPush.FindStringSubmatch(text)
		if m == nil {
			continue
		}
		var v []any
		if json.Unmarshal([]byte(m[1]), &v) != nil || len(v) < 2 {
			continue
		}
		if s, ok := v[1].(string); ok {
			chunks.WriteString(s)
		}
	}
	for line := range strings.SplitSeq(chunks.String(), "\n") {
		v, ok := parseJSON([]byte(line[strings.IndexByte(line, ':')+1:])).(map[string]any)
		if !ok || v["ok"] != true {
			continue
		}
		if value, ok := v["value"].(map[string]any); ok {
			if _, ok := value["promo_tranches"].([]any); ok {
				return value, nil
			}
		}
	}
	return nil, fail(CodeLayoutChanged)
}

// parseJSON decodes one JSON value keeping numbers exact; nil on error.
func parseJSON(b []byte) any {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil || d.More() {
		return nil
	}
	return v
}

// number returns a JSON number as float64.
func number(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := strconv.ParseFloat(string(n), 64)
	return f, err == nil && !math.IsInf(f, 0) && !math.IsNaN(f)
}

// cents converts a non-negative whole number of US cents to micros.
func cents(v any) (int64, error) {
	f, ok := number(v)
	if !ok || f != math.Trunc(f) || f < 0 || f > 1e11 {
		return 0, fail(CodeLayoutChanged)
	}
	return int64(f) * 10_000, nil
}

// signedCents is cents for a balance that may be overdrawn: an organization
// that spent past its credit reports a negative amount.
func signedCents(v any) (int64, error) {
	if f, ok := number(v); ok && f < 0 && f == math.Trunc(f) && f >= -1e11 {
		return int64(f) * 10_000, nil
	}
	return cents(v)
}

// normalizeBilling turns the Console's billing record and unpaid invoiced
// amount (cents) into a snapshot.
func normalizeBilling(v map[string]any, organization string, unpaidCents any, observedAt int64) (store.ConsoleSnapshot, error) {
	bad := store.ConsoleSnapshot{}
	tranches, ok := v["promo_tranches"].([]any)
	_, hasAmount := v["amount_without_scoped_credits"]
	if v == nil || v["currency"] != "USD" || !hasAmount || !ok {
		return bad, fail(CodeLayoutChanged)
	}
	// The top-level amount includes scoped promotional credit; using it and
	// adding the grants would double-count the same credits.
	purchased, err := signedCents(v["amount_without_scoped_credits"])
	if err != nil {
		return bad, err
	}
	unpaid, err := cents(unpaidCents)
	if err != nil {
		return bad, err
	}
	snap := store.ConsoleSnapshot{OrganizationID: organization, ObservedAt: observedAt, Currency: "USD",
		PurchasedMicros: purchased, UnpaidMicros: unpaid, Promotions: []store.ConsoleGrant{}}
	for _, t := range tranches {
		g, ok := t.(map[string]any)
		if !ok {
			return bad, fail(CodeLayoutChanged)
		}
		name, ok := g["name"].(string)
		exp, hasExp := g["expires_at"]
		if g["currency"] != "USD" || !ok || !hasExp {
			return bad, fail(CodeLayoutChanged)
		}
		var expiry int64
		if exp != nil {
			s, ok := exp.(string)
			if !ok {
				return bad, fail(CodeLayoutChanged)
			}
			at, ok := parseExpiry(s)
			if !ok {
				return bad, fail(CodeLayoutChanged)
			}
			if expiry = at.UnixMilli(); expiry < 0 {
				return bad, fail(CodeLayoutChanged)
			}
		}
		remaining, err := cents(g["remaining_amount_minor_units"])
		if err != nil {
			return bad, err
		}
		if r := []rune(name); len(r) > 200 {
			name = string(r[:200])
		}
		snap.Promotions = append(snap.Promotions, store.ConsoleGrant{Name: name, RemainingMicros: remaining, ExpiresAt: expiry, APIEligible: apiEligible(g["scope"])})
	}
	return snap, nil
}

// apiEligible: unscoped credit, or credit scoped to the whole API product.
// Credit limited to other products or to one model family is excluded.
func apiEligible(scope any) bool {
	s, ok := scope.(map[string]any)
	if !ok {
		return false
	}
	if s["kind"] == "unscoped" {
		return true
	}
	applies, ok := s["applies_to"].([]any)
	if s["kind"] != "scoped" || !ok {
		return false
	}
	for _, a := range applies {
		p, ok := a.(map[string]any)
		if !ok || p["product"] != "api" {
			continue
		}
		family, hasFamily := p["model_family"]
		version, hasVersion := p["model_version"]
		if hasFamily && hasVersion && family == nil && version == nil {
			return true
		}
	}
	return false
}

// expiryLayouts are the ISO 8601 forms Date.parse accepted in the former
// helper. A timestamp without a zone is read as UTC.
var expiryLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04",
	time.DateOnly,
}

func parseExpiry(s string) (time.Time, bool) {
	for _, layout := range expiryLayouts {
		if at, err := time.Parse(layout, s); err == nil {
			return at, true
		}
	}
	return time.Time{}, false
}
