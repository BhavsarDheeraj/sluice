package testupstream

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// BillingSession scripts a provider's billing console for imported browser
// sessions: the Anthropic Console pages and API routes on platform.claude.com
// and OpenAI's dashboard credit_grants. Point the gateway's billing origin
// overrides at the fake's URL. Every value is synthetic.
type BillingSession struct {
	// Organization is the org the session belongs to (an Anthropic UUID or an
	// OpenAI org-… ID).
	Organization string `json:"organization"`
	// Session is the one valid sessionKey cookie value (Anthropic) or
	// "sess-…" bearer token (OpenAI). Anything else is signed out.
	Session string `json:"session"`
	// BalanceUSD is the API-usable balance the console reports.
	BalanceUSD float64 `json:"balance_usd"`
	// Rotate makes every successful Anthropic request set a new sessionKey
	// cookie and invalidate the previous one.
	Rotate bool `json:"rotate"`
	// Challenge answers every request with a Cloudflare bot challenge.
	Challenge bool `json:"challenge"`
	// JSONRoute serves Anthropic's /prepaid/credits JSON route; otherwise it
	// is 404 and readers fall back to the billing page's Flight data.
	JSONRoute bool `json:"json_route"`
}

// consoleState is the scripted billing consoles. Guarded by Server.mu.
type consoleState struct {
	sessions map[string]*BillingSession
	rotation int
}

// SetBillingSession scripts provider's billing console (nil removes it, so
// every session is signed out).
func (s *Server) SetBillingSession(provider string, b *BillingSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.console.sessions == nil {
		s.console.sessions = map[string]*BillingSession{}
	}
	if b == nil {
		delete(s.console.sessions, provider)
		return
	}
	c := *b
	s.console.sessions[provider] = &c
}

// CurrentSession is provider's currently valid session value (after
// rotation), or "".
func (s *Server) CurrentSession(provider string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.console.sessions[provider]; b != nil {
		return b.Session
	}
	return ""
}

func (s *Server) billingSession(provider string) (BillingSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.console.sessions[provider]
	if b == nil {
		return BillingSession{}, false
	}
	return *b, true
}

// handleBillingSessionControl serves POST /_billing_session
// {"provider":"anthropic"|"openai", ...BillingSession}.
func (s *Server) handleBillingSessionControl(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider string `json:"provider"`
		BillingSession
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	if in.Provider != Anthropic && in.Provider != OpenAI {
		http.Error(w, `provider must be "anthropic" or "openai"`, 400)
		return
	}
	s.SetBillingSession(in.Provider, &in.BillingSession)
	w.WriteHeader(204)
}

func challenge(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cf-Mitigated", "challenge")
	w.WriteHeader(403)
	fmt.Fprint(w, "<!DOCTYPE html><html><head><title>Just a moment...</title></head><body>challenge-platform</body></html>")
}

// anthropicSession checks the sessionKey cookie, rotating it when scripted.
// ok=false means a reply was written.
func (s *Server) anthropicSession(w http.ResponseWriter, r *http.Request) (BillingSession, bool) {
	s.record(Anthropic, r)
	b, ok := s.billingSession(Anthropic)
	if ok && b.Challenge {
		challenge(w)
		return b, false
	}
	c, err := r.Cookie("sessionKey")
	if !ok || err != nil || c.Value != b.Session {
		// The Console redirects signed-out browsers to its login page.
		w.Header().Set("Location", "/login?returnTo="+r.URL.Path)
		w.WriteHeader(http.StatusFound)
		return b, false
	}
	if b.Rotate {
		s.mu.Lock()
		s.console.rotation++
		next := fmt.Sprintf("sk-ant-sid-fake-rotated-%d", s.console.rotation)
		s.console.sessions[Anthropic].Session = next
		s.mu.Unlock()
		http.SetCookie(w, &http.Cookie{Name: "sessionKey", Value: next, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	}
	return b, true
}

// anthropicBilling is the Console's billing record for a balance: $5.00
// purchased and the rest as API-eligible promotional credit, plus a grant
// limited to another product that must not be counted.
func anthropicBilling(balanceUSD float64) map[string]any {
	cents := int64(balanceUSD*100 + 0.5)
	purchased := min(cents, 500)
	return map[string]any{
		"currency": "USD", "amount": cents + 1000, "amount_without_scoped_credits": purchased,
		"promo_tranches": []any{
			map[string]any{"name": "API credit", "currency": "USD", "remaining_amount_minor_units": cents - purchased,
				"expires_at": "2030-12-22T00:00:00Z", "scope": map[string]any{"kind": "scoped",
					"applies_to": []any{map[string]any{"product": "api", "model_family": nil, "model_version": nil}}}},
			map[string]any{"name": "Claude Code credit", "currency": "USD", "remaining_amount_minor_units": 1000,
				"expires_at": nil, "scope": map[string]any{"kind": "scoped",
					"applies_to": []any{map[string]any{"product": "claude_code", "model_family": nil, "model_version": nil}}}},
		},
	}
}

// FlightScript is an inline Next.js script that streams value as the
// billing page's {"ok":true,"value":...} record, split over two pushes.
func FlightScript(value any) string {
	record := "e3:" + string(mustJSON(map[string]any{"ok": true, "value": value})) + "\n"
	mid := len(record) / 2
	var out strings.Builder
	for _, part := range []string{record[:mid], record[mid:]} {
		out.WriteString("<script>self.__next_f.push(" + string(mustJSON([]any{1, part})) + ")</script>")
	}
	return out.String()
}

func writeHTML(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(200)
	fmt.Fprint(w, body)
}

func (s *Server) handleConsoleOrganization(w http.ResponseWriter, r *http.Request) {
	if b, ok := s.anthropicSession(w, r); ok {
		// The UUID is rendered client-side: only the Flight data carries it.
		writeHTML(w, `<!DOCTYPE html><html><body><h1>Organization</h1><script>self.__next_f.push([1,"{\"label\":\"Organization ID\",\"value\":\"`+
			b.Organization+`\"}"])</script></body></html>`)
	}
}

func (s *Server) handleConsoleBilling(w http.ResponseWriter, r *http.Request) {
	if b, ok := s.anthropicSession(w, r); ok {
		writeHTML(w, `<!DOCTYPE html><html><body><h1>Billing</h1><script>globalThis.mustNotRun = true;</script>`+
			FlightScript(anthropicBilling(b.BalanceUSD))+`</body></html>`)
	}
}

func (s *Server) handleConsoleAPI(w http.ResponseWriter, r *http.Request) {
	b, ok := s.anthropicSession(w, r)
	if !ok {
		return
	}
	if !strings.EqualFold(r.PathValue("org"), b.Organization) {
		writeJSON(w, 403, nil, `{"type":"error","error":{"type":"permission_error","message":"Forbidden"}}`)
		return
	}
	switch r.PathValue("route") {
	case "invoiced_balance":
		writeJSON(w, 200, nil, `{"amount":64,"currency":"USD"}`)
	case "prepaid/credits":
		if !b.JSONRoute {
			writeJSON(w, 404, nil, `{"type":"error","error":{"type":"not_found_error","message":"Not found"}}`)
			return
		}
		writeJSON(w, 200, nil, string(mustJSON(anthropicBilling(b.BalanceUSD))))
	default:
		writeJSON(w, 404, nil, `{"type":"error","error":{"type":"not_found_error","message":"Not found"}}`)
	}
}

// handleDashboardCreditGrants serves OpenAI's credit_grants for a browser
// session token (Authorization: Bearer sess-…).
func (s *Server) handleDashboardCreditGrants(w http.ResponseWriter, r *http.Request) {
	s.record(OpenAI, r)
	b, ok := s.billingSession(OpenAI)
	if ok && b.Challenge {
		challenge(w)
		return
	}
	if !ok || r.Header.Get("Authorization") != "Bearer "+b.Session || r.Header.Get("OpenAI-Organization") != b.Organization {
		billingError(w, OpenAI, 401, "invalid_request_error", "Your authentication token is not valid.")
		return
	}
	writeJSON(w, 200, map[string]string{"OpenAI-Organization": b.Organization}, `{"object":"credit_summary","total_granted":`+
		strconv.FormatFloat(b.BalanceUSD+3, 'f', -1, 64)+`,"total_used":3,"total_available":`+strconv.FormatFloat(b.BalanceUSD, 'f', -1, 64)+
		`,"grants":{"object":"list","data":[]}}`)
}

func isSessionToken(r *http.Request) bool {
	return strings.HasPrefix(r.Header.Get("Authorization"), "Bearer sess-")
}
