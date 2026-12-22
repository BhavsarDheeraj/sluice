package testupstream

import (
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Billing endpoint paths served by the fake, for FailBilling.
const (
	AnthropicCostPath      = "/v1/organizations/cost_report"
	OpenAICostPath         = "/v1/organization/costs"
	OpenAICreditGrantsPath = "/v1/dashboard/billing/credit_grants"
)

// billingState is the scripted org spend and balance. Guarded by Server.mu.
type billingState struct {
	costs     map[string]map[time.Time][]int64 // provider -> UTC day -> result rows (micros)
	grants    *[2]int64                        // granted, used (micros); nil = endpoint refuses
	fail      map[string]int                   // path -> forced status
	adminKeys map[string]string                // provider -> the only accepted key ("" = any)
	pageSize  int                              // 0 = honour the request's limit
}

// AddDailyCost adds a cost row of micros to the UTC day containing day for
// provider. Several calls on one day give several result rows, which a
// client must sum. Anthropic serves the row as a cents decimal string,
// OpenAI as a float USD value.
func (s *Server) AddDailyCost(provider string, day time.Time, micros int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.billing.costs == nil {
		s.billing.costs = map[string]map[time.Time][]int64{}
	}
	if s.billing.costs[provider] == nil {
		s.billing.costs[provider] = map[time.Time][]int64{}
	}
	d := day.UTC().Truncate(24 * time.Hour)
	s.billing.costs[provider][d] = append(s.billing.costs[provider][d], micros)
}

// SetCreditGrants makes GET /v1/dashboard/billing/credit_grants return this
// balance (available = granted - used). Until it is called the endpoint
// answers 403, as the real one does for normal API keys.
func (s *Server) SetCreditGrants(grantedMicros, usedMicros int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.billing.grants = &[2]int64{grantedMicros, usedMicros}
}

// FailBilling forces path (one of the *Path constants) to answer status with
// the provider's error body; 0 clears it.
func (s *Server) FailBilling(path string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.billing.fail == nil {
		s.billing.fail = map[string]int{}
	}
	if status == 0 {
		delete(s.billing.fail, path)
	} else {
		s.billing.fail[path] = status
	}
}

// SetAdminKey makes provider's cost endpoint accept only key (others get
// 401, like a normal API key would); "" accepts any non-empty key. It does
// not apply to credit_grants, which callers may try with an API key.
func (s *Server) SetAdminKey(provider, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.billing.adminKeys == nil {
		s.billing.adminKeys = map[string]string{}
	}
	s.billing.adminKeys[provider] = key
}

// SetBillingPageSize caps buckets per cost-report page below the request's
// limit, to exercise pagination; 0 restores the request's limit.
func (s *Server) SetBillingPageSize(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.billing.pageSize = n
}

// billingReq is the provider-neutral view of a cost-report request.
type billingReq struct {
	provider   string
	start, end time.Time
	limit      int
	offset     int
}

// billingPrelude records the request and applies forced failures and the
// admin-key check; done=true means a reply was written.
func (s *Server) billingPrelude(w http.ResponseWriter, r *http.Request, provider string) (key string, done bool) {
	s.record(provider, r)
	if provider == Anthropic {
		key = r.Header.Get("x-api-key")
	} else {
		key, _ = strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	s.mu.Lock()
	status := s.billing.fail[r.URL.Path]
	want := s.billing.adminKeys[provider]
	s.mu.Unlock()
	switch {
	case status != 0:
		writeJSON(w, status, nil, defaultErrorBody(provider, status))
	case key == "" || (want != "" && key != want && r.URL.Path != OpenAICreditGrantsPath):
		billingError(w, provider, 401, "authentication_error", "invalid x-api-key")
	case provider == Anthropic && r.Header.Get("anthropic-version") == "":
		billingError(w, provider, 400, "invalid_request_error", "anthropic-version: header is required")
	default:
		return key, false
	}
	return key, true
}

func billingError(w http.ResponseWriter, provider string, status int, typ, msg string) {
	if provider == Anthropic {
		writeJSON(w, status, nil, AnthropicErrorBody(typ, msg, ""))
	} else {
		writeJSON(w, status, nil, OpenAIErrorBody(typ, "", msg))
	}
}

// page returns the day buckets of req's page and the next offset (-1 = last page).
func (s *Server) page(req billingReq, lastEndsBy bool) (days []time.Time, rows [][]int64, next int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	limit := req.limit
	if s.billing.pageSize > 0 && s.billing.pageSize < limit {
		limit = s.billing.pageSize
	}
	var all []time.Time
	for d := req.start.UTC().Truncate(24 * time.Hour); ; d = d.Add(24 * time.Hour) {
		// Anthropic returns buckets that end by ending_at; OpenAI buckets
		// that start before end_time (so today's partial bucket too).
		if (lastEndsBy && d.Add(24*time.Hour).After(req.end)) || (!lastEndsBy && !d.Before(req.end)) {
			break
		}
		all = append(all, d)
	}
	next = -1
	if req.offset < len(all) {
		all = all[req.offset:]
	} else {
		all = nil
	}
	if len(all) > limit {
		all, next = all[:limit], req.offset+limit
	}
	for _, d := range all {
		rows = append(rows, append([]int64(nil), s.billing.costs[req.provider][d]...))
	}
	return all, rows, next
}

func parseBillingPage(w http.ResponseWriter, provider, limitStr, pageStr string, maxLimit int) (limit, offset int, ok bool) {
	limit = 7
	if limitStr != "" {
		n, err := strconv.Atoi(limitStr)
		if err != nil || n < 1 || n > maxLimit {
			billingError(w, provider, 400, "invalid_request_error", fmt.Sprintf("limit must be between 1 and %d", maxLimit))
			return 0, 0, false
		}
		limit = n
	}
	if pageStr != "" {
		n, err := strconv.Atoi(strings.TrimPrefix(pageStr, "page_"))
		if err != nil || n < 0 {
			billingError(w, provider, 400, "invalid_request_error", "invalid page token")
			return 0, 0, false
		}
		offset = n
	}
	return limit, offset, true
}

func nextPage(next int) any {
	if next < 0 {
		return nil
	}
	return "page_" + strconv.Itoa(next)
}

// handleAnthropicCost serves GET /v1/organizations/cost_report.
func (s *Server) handleAnthropicCost(w http.ResponseWriter, r *http.Request) {
	if _, done := s.billingPrelude(w, r, Anthropic); done {
		return
	}
	q := r.URL.Query()
	start, err := time.Parse(time.RFC3339, q.Get("starting_at"))
	if err != nil {
		billingError(w, Anthropic, 400, "invalid_request_error", "starting_at: must be an RFC 3339 timestamp")
		return
	}
	end := time.Now()
	if v := q.Get("ending_at"); v != "" {
		if end, err = time.Parse(time.RFC3339, v); err != nil {
			billingError(w, Anthropic, 400, "invalid_request_error", "ending_at: must be an RFC 3339 timestamp")
			return
		}
	}
	if bw := q.Get("bucket_width"); bw != "" && bw != "1d" {
		billingError(w, Anthropic, 400, "invalid_request_error", "bucket_width: only 1d is supported")
		return
	}
	limit, offset, ok := parseBillingPage(w, Anthropic, q.Get("limit"), q.Get("page"), 31)
	if !ok {
		return
	}
	days, rows, next := s.page(billingReq{provider: Anthropic, start: start, end: end, limit: limit, offset: offset}, true)
	data := []any{}
	for i, d := range days {
		results := []any{}
		for _, m := range rows[i] {
			results = append(results, obj{"currency", "USD", "amount", big.NewRat(m, 10_000).FloatString(4),
				"workspace_id", nil, "description", nil, "cost_type", nil, "model", nil, "service_tier", nil, "token_type", nil, "context_window", nil})
		}
		data = append(data, obj{"starting_at", d.Format(time.RFC3339), "ending_at", d.Add(24 * time.Hour).Format(time.RFC3339), "results", results})
	}
	writeJSON(w, 200, nil, string(mustJSON(obj{"data", data, "has_more", next >= 0, "next_page", nextPage(next)})))
}

// handleOpenAICost serves GET /v1/organization/costs.
func (s *Server) handleOpenAICost(w http.ResponseWriter, r *http.Request) {
	if _, done := s.billingPrelude(w, r, OpenAI); done {
		return
	}
	q := r.URL.Query()
	st, err := strconv.ParseInt(q.Get("start_time"), 10, 64)
	if err != nil {
		billingError(w, OpenAI, 400, "invalid_request_error", "start_time is required and must be an integer")
		return
	}
	end := time.Now()
	if v := q.Get("end_time"); v != "" {
		et, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			billingError(w, OpenAI, 400, "invalid_request_error", "end_time must be an integer")
			return
		}
		end = time.Unix(et, 0)
	}
	if bw := q.Get("bucket_width"); bw != "" && bw != "1d" {
		billingError(w, OpenAI, 400, "invalid_request_error", "bucket_width: only 1d is supported")
		return
	}
	limit, offset, ok := parseBillingPage(w, OpenAI, q.Get("limit"), q.Get("page"), 180)
	if !ok {
		return
	}
	days, rows, next := s.page(billingReq{provider: OpenAI, start: time.Unix(st, 0), end: end, limit: limit, offset: offset}, false)
	data := []any{}
	for i, d := range days {
		results := []any{}
		for _, m := range rows[i] {
			results = append(results, obj{"object", "organization.costs.result",
				"amount", obj{"value", float64(m) / 1e6, "currency", "usd"}, "line_item", nil, "project_id", nil})
		}
		data = append(data, obj{"object", "bucket", "start_time", d.Unix(), "end_time", d.Add(24 * time.Hour).Unix(), "results", results})
	}
	writeJSON(w, 200, nil, string(mustJSON(obj{"object", "page", "data", data, "has_more", next >= 0, "next_page", nextPage(next)})))
}

// handleCreditGrants serves the legacy GET /v1/dashboard/billing/credit_grants.
// A browser session token is answered by the scripted dashboard instead.
func (s *Server) handleCreditGrants(w http.ResponseWriter, r *http.Request) {
	if isSessionToken(r) {
		s.handleDashboardCreditGrants(w, r)
		return
	}
	if _, done := s.billingPrelude(w, r, OpenAI); done {
		return
	}
	s.mu.Lock()
	g := s.billing.grants
	s.mu.Unlock()
	if g == nil {
		billingError(w, OpenAI, 403, "invalid_request_error",
			"Your request to GET /dashboard/billing/credit_grants must be made with a session key (that is, it can only be made from the browser). You made it with the following key type: secret.")
		return
	}
	writeJSON(w, 200, nil, string(mustJSON(obj{"object", "credit_summary",
		"total_granted", float64(g[0]) / 1e6, "total_used", float64(g[1]) / 1e6, "total_available", float64(g[0]-g[1]) / 1e6,
		"grants", obj{"object", "list", "data", []any{}}})))
}
