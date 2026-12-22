package portal

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/password"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// ---------- JSON input ----------

// opt is a JSON field that tells "absent" (Set false) from null (Null true).
type opt[T any] struct {
	Set, Null bool
	V         T
}

func (o *opt[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Null = true
		return nil
	}
	return json.Unmarshal(b, &o.V)
}

// val is for non-nullable fields: nil when absent, the zero value for null.
func (o opt[T]) val() *T {
	if !o.Set {
		return nil
	}
	v := o.V
	return &v
}

// null is for nullable store fields: nil = unchanged, Valid false = clear.
func (o opt[T]) null() *sql.Null[T] {
	if !o.Set {
		return nil
	}
	return &sql.Null[T]{V: o.V, Valid: !o.Null}
}

// usdOpt is a USD amount converted to micros.
type usdOpt struct{ opt[float64] }

// maxUSD bounds amounts so that micros stay far inside int64.
const maxUSD = 1e9

func usdToMicros(param string, v float64) (int64, error) {
	if math.IsNaN(v) || v < 0 || v > maxUSD {
		return 0, invalidParam(param, "%s must be between 0 and %.0f USD.", param, float64(maxUSD))
	}
	return int64(math.Round(v * 1e6)), nil
}

func (u usdOpt) micros(param string) (*sql.Null[int64], error) {
	if !u.Set {
		return nil, nil
	}
	if u.Null {
		return &sql.Null[int64]{}, nil
	}
	m, err := usdToMicros(param, u.V)
	return &sql.Null[int64]{V: m, Valid: true}, err
}

func (u usdOpt) microsPtr(param string) (*int64, error) {
	n, err := u.micros(param)
	if n == nil || !n.Valid || err != nil {
		return nil, err
	}
	return &n.V, nil
}

func usd(m int64) float64 { return float64(m) / 1e6 }

func usdPtr(m *int64) *float64 {
	if m == nil {
		return nil
	}
	v := usd(*m)
	return &v
}

func invalidParam(param, format string, a ...any) *core.GatewayError {
	e := core.Errf(http.StatusBadRequest, "invalid_request", format, a...)
	e.Param = param
	return e
}

// decode reads a JSON object body of at most 64 KiB into dst.
func decode(w http.ResponseWriter, r *http.Request, dst any) error {
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return core.Errf(http.StatusUnsupportedMediaType, "invalid_content_type", "Use application/json.")
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return core.Errf(http.StatusRequestEntityTooLarge, "request_too_large", "Admin request exceeds 64 KiB.")
		}
		return core.Errf(http.StatusBadRequest, "invalid_json", "Could not read the request body.")
	}
	if t := bytes.TrimSpace(b); len(t) == 0 || t[0] != '{' {
		return core.Errf(http.StatusBadRequest, "invalid_json", "Expected a JSON object.")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(dst); err != nil {
		if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
			f := badField(b, dst)
			return invalidParam(f, "%s has the wrong type.", f)
		}
		return core.Errf(http.StatusBadRequest, "invalid_json", "Expected a JSON object.")
	}
	if dec.More() {
		return core.Errf(http.StatusBadRequest, "invalid_json", "Expected a single JSON object.")
	}
	return nil
}

// badField names the top-level key that fails to decode into dst. The
// decoder cannot say, because opt fields unmarshal their values themselves.
func badField(body []byte, dst any) string {
	var m map[string]json.RawMessage
	json.Unmarshal(body, &m)
	keys := slices.Sorted(maps.Keys(m))
	for _, k := range keys {
		one, _ := json.Marshal(map[string]json.RawMessage{k: m[k]})
		if json.Unmarshal(one, reflect.New(reflect.TypeOf(dst).Elem()).Interface()) != nil {
			return k
		}
	}
	return "body"
}

// ---------- views (money as USD next to the store's micros) ----------

type appView struct {
	store.App
	MonthlyBudgetUSD *float64 `json:"monthly_budget_usd"`
}

type userView struct {
	store.AppUser
	MonthlyBudgetUSD *float64 `json:"monthly_budget_usd"`
}

type keyView struct {
	store.APIKey
	MonthlyBudgetUSD *float64 `json:"monthly_budget_usd"`
}

type accountView struct {
	store.Account
	// Console is the billing-session connection (never the session itself);
	// ConsoleStale: its last good balance is older than two sync intervals.
	Console          *store.ConsoleConnection `json:"console,omitempty"`
	ConsoleStale     bool                     `json:"console_stale"`
	MonthlyBudgetUSD *float64                 `json:"monthly_budget_usd"`
	MonthSpendMicros int64                    `json:"month_spend_micros"`
	MonthSpendUSD    float64                  `json:"month_spend_usd"`
	Health           *AccountHealth           `json:"health"`
	// Credit: the balance entered by an admin or read from the provider, the
	// spend subtracted from it since then, and the difference. CreditBasis
	// (null when no credit is set) says what that spend is built from:
	// provider_balance, provider_spend or gateway (see store.AccountCredit).
	CreditUSD          *float64 `json:"credit_usd"`
	CreditSpentUSD     *float64 `json:"credit_spent_usd"`
	CreditRemainingUSD *float64 `json:"credit_remaining_usd"`
	ProviderSpendUSD   *float64 `json:"provider_spend_usd"`
	CreditBasis        *string  `json:"credit_basis"`
}

type priceView struct {
	store.Price
	InputUSD          float64  `json:"input_usd"`
	OutputUSD         float64  `json:"output_usd"`
	CacheReadUSD      float64  `json:"cache_read_usd"`
	CacheWriteUSD     float64  `json:"cache_write_usd"`
	LongInputUSD      *float64 `json:"long_input_usd"`
	LongOutputUSD     *float64 `json:"long_output_usd"`
	LongCacheReadUSD  *float64 `json:"long_cache_read_usd"`
	LongCacheWriteUSD *float64 `json:"long_cache_write_usd"`
}

type summaryView struct {
	store.UsageSummary
	CostUSD float64 `json:"cost_usd"`
}

type dayView struct {
	store.UsageDay
	CostUSD float64 `json:"cost_usd"`
}

type groupView struct {
	store.UsageGroup
	CostUSD float64 `json:"cost_usd"`
}

type eventView struct {
	store.UsageEventRow
	CostUSD *float64 `json:"cost_usd"`
}

type usageView struct {
	Summary         summaryView `json:"summary"`
	Bucket          string      `json:"bucket"`
	Daily           []dayView   `json:"daily"`
	ByApp           []groupView `json:"by_app"`
	ByUser          []groupView `json:"by_user"`
	ByKey           []groupView `json:"by_key"`
	ByModel         []groupView `json:"by_model"`
	ByUpstreamModel []groupView `json:"by_upstream_model"`
	ByProvider      []groupView `json:"by_provider"`
	ByAccount       []groupView `json:"by_account"`
	ByError         []groupView `json:"by_error"`
	Events          []eventView `json:"events"`
	HasMore         bool        `json:"has_more"`
}

func mapSlice[T, V any](in []T, f func(T) V) []V {
	out := make([]V, 0, len(in))
	for _, v := range in {
		out = append(out, f(v))
	}
	return out
}

func viewApp(a store.App) appView            { return appView{a, usdPtr(a.MonthlyBudgetMicros)} }
func viewUser(u store.AppUser) userView      { return userView{u, usdPtr(u.MonthlyBudgetMicros)} }
func viewKey(k store.APIKey) keyView         { return keyView{k, usdPtr(k.MonthlyBudgetMicros)} }
func viewGroup(g store.UsageGroup) groupView { return groupView{g, usd(g.CostMicros)} }

func viewPrice(p store.Price) priceView {
	return priceView{Price: p, InputUSD: usd(p.InputMicros), OutputUSD: usd(p.OutputMicros),
		CacheReadUSD: usd(p.CacheReadMicros), CacheWriteUSD: usd(p.CacheWriteMicros),
		LongInputUSD: usdPtr(p.LongInputMicros), LongOutputUSD: usdPtr(p.LongOutputMicros),
		LongCacheReadUSD: usdPtr(p.LongCacheReadMicros), LongCacheWriteUSD: usdPtr(p.LongCacheWriteMicros)}
}

func viewUsage(u store.UsageReport) usageView {
	groups := func(g []store.UsageGroup) []groupView { return mapSlice(g, viewGroup) }
	return usageView{
		Summary:         summaryView{u.Summary, usd(u.Summary.CostMicros)},
		Bucket:          u.Bucket,
		Daily:           mapSlice(u.Daily, func(d store.UsageDay) dayView { return dayView{d, usd(d.CostMicros)} }),
		ByApp:           groups(u.ByApp),
		ByUser:          groups(u.ByUser),
		ByKey:           groups(u.ByKey),
		ByModel:         groups(u.ByModel),
		ByUpstreamModel: groups(u.ByUpstreamModel),
		ByProvider:      groups(u.ByProvider),
		ByAccount:       groups(u.ByAccount),
		ByError:         groups(u.ByError),
		Events:          mapSlice(u.Events, func(e store.UsageEventRow) eventView { return eventView{e, usdPtr(e.CostMicros)} }),
		HasMore:         u.HasMore,
	}
}

func (p *Portal) viewAccount(ctx context.Context, a store.Account, health map[string]AccountHealth) (accountView, error) {
	spend, err := p.st.AccountMonthSpend(ctx, a.ID)
	if err != nil {
		return accountView{}, err
	}
	v := accountView{Account: a, MonthlyBudgetUSD: usdPtr(a.MonthlyBudgetMicros), MonthSpendMicros: spend, MonthSpendUSD: usd(spend)}
	v.Console, err = p.st.ConsoleConnection(ctx, a.ID)
	if err != nil {
		return accountView{}, err
	}
	if v.Console != nil {
		// Show the last successful read, not the time of a failed attempt.
		v.CreditSyncedAt = v.Console.LastSuccessAt
		v.CreditSyncError = ""
		if v.Console.ExhaustedAt != nil {
			v.CreditSyncError = store.OutOfCreditMessage
		}
		interval := p.cfg.CreditSyncInterval
		if interval <= 0 {
			interval = 15 * time.Minute
		}
		v.ConsoleStale = v.Console.LastSuccessAt == nil || p.now().UnixMilli()-*v.Console.LastSuccessAt > 2*interval.Milliseconds()
		if v.Console.Snapshot != nil {
			v.CreditSetAt = &v.Console.Snapshot.ObservedAt
			v.CreditSource = store.CreditBasisConsole
		}
	}
	c, err := p.st.AccountCredit(ctx, a)
	if err != nil {
		return accountView{}, err
	}
	if c != nil {
		v.CreditUSD, v.CreditSpentUSD, v.CreditRemainingUSD = usdPtr(&c.Micros), usdPtr(&c.SpentMicros), usdPtr(&c.RemainingMicros)
		v.ProviderSpendUSD, v.CreditBasis = usdPtr(c.ProviderSpendMicros), &c.Basis
	}
	if h, ok := health[a.ID]; ok {
		v.Health = &h
	}
	return v, nil
}

func (p *Portal) healthMap() map[string]AccountHealth {
	m := map[string]AccountHealth{}
	if p.health != nil {
		for _, h := range p.health.Health() {
			m[h.ID] = h
		}
	}
	return m
}

// ---------- state + usage ----------

func usageFilter(q url.Values) (store.UsageFilter, error) {
	f := store.UsageFilter{Days: 30, AppID: q.Get("app_id"), UserID: q.Get("user_id"), KeyID: q.Get("key_id"),
		Provider: q.Get("provider"), AccountID: q.Get("account_id"), Model: q.Get("model"),
		UpstreamModel: q.Get("upstream_model"), ErrorCode: q.Get("error_code"), Status: q.Get("status")}
	bad := core.Errf(http.StatusBadRequest, "invalid_filter", "Choose a valid time range and offset.")
	if v := q.Get("days"); v != "" {
		d, err := strconv.Atoi(v)
		if err != nil || (d != 1 && d != 7 && d != 30 && d != 90) {
			return f, bad
		}
		f.Days = d
	}
	if v := q.Get("day"); v != "" {
		if _, err := time.Parse(time.DateOnly, v); err != nil {
			return f, bad
		}
		f.Day = v
	}
	if f.Status != "" && f.Status != "ok" && f.Status != "error" {
		return f, bad
	}
	if v := q.Get("offset"); v != "" {
		o, err := strconv.Atoi(v)
		if err != nil || o < 0 || o > 1_000_000 {
			return f, bad
		}
		f.Offset = o
	}
	return f, nil
}

// scopedFilter reads the usage filter from the query. A member sees only
// events of the app users registered under their email, and cannot filter by
// upstream account or provider.
func (p *Portal) scopedFilter(r *http.Request, s *store.Session) (store.UsageFilter, error) {
	f, err := usageFilter(r.URL.Query())
	if err != nil {
		return f, err
	}
	if s.Role == "member" {
		if f.UserIn, err = p.st.MemberUserIDs(r.Context(), s.Email); err != nil {
			return f, err
		}
		f.Provider, f.AccountID = "", ""
	}
	return f, nil
}

// report builds the usage report, without upstream account details for members.
func (p *Portal) report(r *http.Request, s *store.Session) (usageView, error) {
	f, err := p.scopedFilter(r, s)
	if err != nil {
		return usageView{}, err
	}
	u, err := p.st.Usage(r.Context(), f)
	if s.Role == "member" {
		u.ByAccount, u.ByProvider = []store.UsageGroup{}, []store.UsageGroup{}
		for i := range u.Events {
			u.Events[i].AccountID, u.Events[i].AccountName = "", ""
		}
	}
	return viewUsage(u), err
}

func (p *Portal) usage(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	u, err := p.report(r, s)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, u)
	return nil
}

func (p *Portal) state(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	ctx := r.Context()
	usage, err := p.report(r, s)
	if err != nil {
		return err
	}
	if s.Role == "member" {
		return p.memberState(w, r, s, usage)
	}
	// Admins see who has portal access (read-only); only the superadmin changes it.
	portalUsers, err := p.st.ListPortalUsers(ctx)
	if err != nil {
		return err
	}
	apps, err := p.st.ListApps(ctx)
	if err != nil {
		return err
	}
	users, err := p.st.ListAppUsers(ctx, "")
	if err != nil {
		return err
	}
	keys, err := p.st.ListKeys(ctx, "")
	if err != nil {
		return err
	}
	accts, err := p.st.ListAccounts(ctx)
	if err != nil {
		return err
	}
	health := p.healthMap()
	accounts := make([]accountView, 0, len(accts))
	for _, a := range accts {
		v, err := p.viewAccount(ctx, a, health)
		if err != nil {
			return err
		}
		accounts = append(accounts, v)
	}
	aliases, err := p.st.ListAliases(ctx)
	if err != nil {
		return err
	}
	prices, err := p.st.ListPrices(ctx)
	if err != nil {
		return err
	}
	base := p.cfg.PublicURL
	if base == "" {
		base = p.requestOrigin(r)
	}
	if aliases == nil {
		aliases = []store.Alias{}
	}
	if portalUsers == nil {
		portalUsers = []store.PortalUser{}
	}
	requests, err := p.st.ListAccessRequests(ctx, "")
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"csrf":           s.CSRF,
		"portalUser":     map[string]any{"email": s.Email, "role": s.Role, "has_password": s.HasPassword},
		"portalUsers":    portalUsers,
		"apps":           mapSlice(apps, viewApp),
		"users":          mapSlice(users, viewUser),
		"keys":           mapSlice(keys, viewKey),
		"accounts":       accounts,
		"aliases":        aliases,
		"prices":         mapSlice(prices, viewPrice),
		"requests":       requests,
		"gatewayBaseUrl": base + "/v1",
		"usage":          usage,
	})
	return nil
}

// memberState is the read-only view of a member: the app users registered
// under their email, those users' keys (never secrets), their usage, their
// access requests and the active apps they may request a key for.
func (p *Portal) memberState(w http.ResponseWriter, r *http.Request, s *store.Session, usage usageView) error {
	ctx := r.Context()
	ids, err := p.st.MemberUserIDs(ctx, s.Email)
	if err != nil {
		return err
	}
	mine := map[string]bool{}
	for _, id := range ids {
		mine[id] = true
	}
	all, err := p.st.ListAppUsers(ctx, "")
	if err != nil {
		return err
	}
	users := []store.AppUser{}
	appIDs := map[string]bool{}
	for _, u := range all {
		if mine[u.ID] {
			users, appIDs[u.AppID] = append(users, u), true
		}
	}
	allKeys, err := p.st.ListKeys(ctx, "")
	if err != nil {
		return err
	}
	keys := []store.APIKey{}
	for _, k := range allKeys {
		if k.UserID != nil && mine[*k.UserID] {
			keys = append(keys, k)
		}
	}
	allApps, err := p.st.ListApps(ctx)
	if err != nil {
		return err
	}
	apps := []memberApp{}
	for _, a := range allApps {
		if appIDs[a.ID] {
			apps = append(apps, memberApp{ID: a.ID, Name: a.Name, Active: a.Active})
		}
	}
	requests, err := p.st.ListAccessRequests(ctx, s.Email)
	if err != nil {
		return err
	}
	base := p.cfg.PublicURL
	if base == "" {
		base = p.requestOrigin(r)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"csrf":           s.CSRF,
		"portalUser":     map[string]any{"email": s.Email, "role": s.Role, "has_password": s.HasPassword},
		"apps":           apps,
		"catalog":        appCatalog(allApps),
		"requests":       requests,
		"users":          mapSlice(users, viewUser),
		"keys":           mapSlice(keys, viewKey),
		"gatewayBaseUrl": base + "/v1",
		"usage":          usage,
	})
	return nil
}

// memberApp is the part of an app a member may see.
type memberApp struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Active bool   `json:"active"`
}

func (p *Portal) logout(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	if c, err := r.Cookie(sessionCookie); err == nil {
		if err := p.st.DeleteSession(r.Context(), c.Value); err != nil {
			return err
		}
	}
	p.audit(r, s, "auth.logout", "portal_user", s.Email, s.Email+" signed out", nil)
	p.setCookie(w, sessionCookie, "", "/admin", -1, http.SameSiteStrictMode)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return nil
}

// ---------- apps ----------

type appBody struct {
	Name          opt[string]   `json:"name"`
	Description   opt[string]   `json:"description"`
	DefaultModel  opt[string]   `json:"default_model"`
	AllowedModels opt[[]string] `json:"allowed_models"`
	Active        opt[bool]     `json:"active"`
	Budget        usdOpt        `json:"monthly_budget_usd"`
	RPMLimit      opt[int]      `json:"rpm_limit"`
}

func (b appBody) input() (store.AppInput, error) {
	budget, err := b.Budget.micros("monthly_budget_usd")
	in := store.AppInput{Name: b.Name.val(), Description: b.Description.val(), DefaultModel: b.DefaultModel.val(),
		Active: b.Active.val(), MonthlyBudgetMicros: budget, RPMLimit: b.RPMLimit.null()}
	if b.AllowedModels.Set {
		l := b.AllowedModels.V
		if l == nil {
			l = []string{}
		}
		in.AllowedModels = &l
	}
	return in, err
}

func (p *Portal) createApp(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	return saveWith(w, r, http.StatusCreated, appBody.input, func(in store.AppInput) (appView, error) {
		a, err := p.st.CreateApp(r.Context(), in)
		if err == nil {
			p.audit(r, s, "app.create", "app", a.ID, fmt.Sprintf("Created app %q", a.Name), fields(a, appSkip...))
		}
		return viewApp(a), err
	})
}

func (p *Portal) updateApp(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	return saveWith(w, r, http.StatusOK, appBody.input, func(in store.AppInput) (appView, error) {
		before, err := p.st.GetApp(r.Context(), r.PathValue("id"))
		if err != nil {
			return appView{}, err
		}
		a, err := p.st.UpdateApp(r.Context(), before.ID, in)
		if err == nil {
			c := changes(before, a, appSkip...)
			p.audit(r, s, "app.update", "app", a.ID, fmt.Sprintf("Updated app %q: %s", a.Name, changedNames(c)), map[string]any{"changes": c})
		}
		return viewApp(a), err
	})
}

// saveWith decodes body B, converts it to the store input I, saves it and
// writes the resulting view.
func saveWith[B, I, V any](w http.ResponseWriter, r *http.Request, status int, conv func(B) (I, error), save func(I) (V, error)) error {
	var b B
	if err := decode(w, r, &b); err != nil {
		return err
	}
	in, err := conv(b)
	if err != nil {
		return err
	}
	v, err := save(in)
	if err != nil {
		return err
	}
	writeJSON(w, status, v)
	return nil
}

// ---------- users ----------

type userBody struct {
	AppID      opt[string] `json:"app_id"`
	Name       opt[string] `json:"name"`
	ExternalID opt[string] `json:"external_id"`
	Email      opt[string] `json:"email"`
	Active     opt[bool]   `json:"active"`
	Budget     usdOpt      `json:"monthly_budget_usd"`
}

func (b userBody) input() (store.AppUserInput, error) {
	budget, err := b.Budget.micros("monthly_budget_usd")
	return store.AppUserInput{AppID: b.AppID.val(), Name: b.Name.val(), ExternalID: b.ExternalID.val(),
		Email: b.Email.val(), Active: b.Active.val(), MonthlyBudgetMicros: budget}, err
}

func (p *Portal) createUser(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	return saveWith(w, r, http.StatusCreated, userBody.input, func(in store.AppUserInput) (userView, error) {
		u, err := p.st.CreateAppUser(r.Context(), in)
		if err == nil {
			p.audit(r, s, "user.create", "user", u.ID, fmt.Sprintf("Added app user %q (%s) to %s", u.Name, u.ExternalID, p.appLabel(r.Context(), u.AppID)),
				fields(u, userSkip...))
		}
		return viewUser(u), err
	})
}

func (p *Portal) updateUser(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	return saveWith(w, r, http.StatusOK, userBody.input, func(in store.AppUserInput) (userView, error) {
		before, err := p.st.GetAppUser(r.Context(), r.PathValue("id"))
		if err != nil {
			return userView{}, err
		}
		u, err := p.st.UpdateAppUser(r.Context(), before.ID, in)
		if err == nil {
			c := changes(before, u, userSkip...)
			p.audit(r, s, "user.update", "user", u.ID, fmt.Sprintf("Updated app user %q: %s", u.Name, changedNames(c)), map[string]any{"app_id": u.AppID, "changes": c})
		}
		return viewUser(u), err
	})
}

// appLabel names an app for an audit summary.
func (p *Portal) appLabel(ctx context.Context, id string) string {
	if a, err := p.st.GetApp(ctx, id); err == nil {
		return fmt.Sprintf("%q", a.Name)
	}
	return id
}

// ---------- keys ----------

type keyBody struct {
	AppID         opt[string]   `json:"app_id"`
	UserID        opt[string]   `json:"user_id"`
	Name          opt[string]   `json:"name"`
	Budget        usdOpt        `json:"monthly_budget_usd"`
	RPMLimit      opt[int]      `json:"rpm_limit"`
	AllowedModels opt[[]string] `json:"allowed_models"`
	ExpiresAt     opt[int64]    `json:"expires_at"` // ms epoch; null = never
}

func (b keyBody) create() (store.KeyInput, error) {
	budget, err := b.Budget.microsPtr("monthly_budget_usd")
	in := store.KeyInput{AppID: b.AppID.V, Name: b.Name.V, MonthlyBudgetMicros: budget}
	if b.ExpiresAt.Set && !b.ExpiresAt.Null {
		in.ExpiresAt = &b.ExpiresAt.V
	}
	if b.UserID.V != "" {
		in.UserID = &b.UserID.V
	}
	if b.RPMLimit.Set && !b.RPMLimit.Null {
		in.RPMLimit = &b.RPMLimit.V
	}
	if b.AllowedModels.Set && !b.AllowedModels.Null {
		in.AllowedModels = append([]string{}, b.AllowedModels.V...)
	}
	return in, err
}

func (b keyBody) limits() (store.KeyLimitsInput, error) {
	if b.AppID.Set || b.UserID.Set {
		return store.KeyLimitsInput{}, invalidParam("app_id", "A key's app and owner cannot be changed.")
	}
	budget, err := b.Budget.micros("monthly_budget_usd")
	in := store.KeyLimitsInput{Name: b.Name.val(), MonthlyBudgetMicros: budget, RPMLimit: b.RPMLimit.null(),
		ExpiresAt: b.ExpiresAt.null()}
	if am := b.AllowedModels.null(); am != nil {
		if am.Valid && am.V == nil {
			am.V = []string{}
		}
		in.AllowedModels = am
	}
	return in, err
}

func (p *Portal) createKey(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	return saveWith(w, r, http.StatusCreated, keyBody.create, func(in store.KeyInput) (map[string]any, error) {
		k, secret, err := p.st.CreateKey(r.Context(), in)
		if err == nil {
			p.audit(r, s, "key.create", "key", k.ID, fmt.Sprintf("Created key %q (%s…) on %s", k.Name, k.Prefix, p.appLabel(r.Context(), k.AppID)),
				fields(k, keySkip...))
		}
		return map[string]any{"key": viewKey(k), "secret": secret}, err
	})
}

func (p *Portal) updateKey(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	return saveWith(w, r, http.StatusOK, keyBody.limits, func(in store.KeyLimitsInput) (keyView, error) {
		before, err := p.st.GetKey(r.Context(), r.PathValue("id"))
		if err != nil {
			return keyView{}, err
		}
		k, err := p.st.UpdateKey(r.Context(), before.ID, in)
		if err == nil {
			c := changes(before, k, keySkip...)
			p.audit(r, s, "key.update", "key", k.ID, fmt.Sprintf("Updated key %q (%s…): %s", k.Name, k.Prefix, changedNames(c)),
				map[string]any{"app_id": k.AppID, "prefix": k.Prefix, "changes": c})
		}
		return viewKey(k), err
	})
}

func (p *Portal) revokeKey(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	k, err := p.st.GetKey(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	if err := p.st.RevokeKey(r.Context(), k.ID); err != nil {
		return err
	}
	p.audit(r, s, "key.revoke", "key", k.ID, fmt.Sprintf("Revoked key %q (%s…)", k.Name, k.Prefix),
		map[string]any{"app_id": k.AppID, "user_id": k.UserID, "name": k.Name, "prefix": k.Prefix, "already_revoked": k.RevokedAt != nil})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return nil
}

// ---------- accounts ----------

type accountBody struct {
	Provider opt[string] `json:"provider"`
	Name     opt[string] `json:"name"`
	APIKey   opt[string] `json:"api_key"`
	BaseURL  opt[string] `json:"base_url"`
	Priority opt[int]    `json:"priority"`
	Enabled  opt[bool]   `json:"enabled"`
	Budget   usdOpt      `json:"monthly_budget_usd"`
	Credit   usdOpt      `json:"credit_usd"`
	// AdminKey is write-only ("" = unchanged); ClearAdminKey removes it.
	AdminKey      opt[string] `json:"admin_key"`
	ClearAdminKey opt[bool]   `json:"clear_admin_key"`
}

func (b accountBody) input() (store.AccountInput, error) {
	budget, err := b.Budget.micros("monthly_budget_usd")
	if err != nil {
		return store.AccountInput{}, err
	}
	credit, err := b.Credit.micros("credit_usd")
	in := store.AccountInput{Provider: b.Provider.val(), Name: b.Name.val(), BaseURL: b.BaseURL.val(),
		Priority: b.Priority.val(), Enabled: b.Enabled.val(), MonthlyBudgetMicros: budget, CreditMicros: credit}
	if b.APIKey.V != "" {
		in.APIKey = &b.APIKey.V
	}
	if b.AdminKey.V != "" {
		in.AdminKey = &b.AdminKey.V
	}
	in.ClearAdminKey = b.ClearAdminKey.V
	return in, err
}

// secretChanges says which write-only secrets an account save replaced,
// without their values.
func secretChanges(in store.AccountInput) map[string]any {
	m := map[string]any{}
	if in.APIKey != nil {
		m["api_key_replaced"] = true
	}
	if in.AdminKey != nil {
		m["admin_key_replaced"] = true
	}
	if in.ClearAdminKey {
		m["admin_key_cleared"] = true
	}
	return m
}

func (p *Portal) createAccount(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	return saveWith(w, r, http.StatusCreated, accountBody.input, func(in store.AccountInput) (accountView, error) {
		a, err := p.st.CreateAccount(r.Context(), in)
		if err != nil {
			return accountView{}, err
		}
		p.audit(r, s, "account.create", "account", a.ID, fmt.Sprintf("Added %s account %q", a.Provider, a.Name), fields(a, accountSkip...))
		return p.viewAccount(r.Context(), a, p.healthMap())
	})
}

func (p *Portal) updateAccount(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	return saveWith(w, r, http.StatusOK, accountBody.input, func(in store.AccountInput) (accountView, error) {
		before, err := p.st.GetAccount(r.Context(), r.PathValue("id"))
		if err != nil {
			return accountView{}, err
		}
		a, err := p.st.UpdateAccount(r.Context(), before.ID, in)
		if err != nil {
			return accountView{}, err
		}
		c := changes(before, a, accountSkip...)
		d := secretChanges(in)
		d["changes"] = c
		names := changedNames(c)
		for _, k := range []string{"api_key_replaced", "admin_key_replaced", "admin_key_cleared"} {
			if d[k] == true {
				names = strings.TrimPrefix(names+", "+strings.ReplaceAll(k, "_", " "), "no changes, ")
			}
		}
		p.audit(r, s, "account.update", "account", a.ID, fmt.Sprintf("Updated %s account %q: %s", a.Provider, a.Name, names), d)
		return p.viewAccount(r.Context(), a, p.healthMap())
	})
}

func (p *Portal) deleteAccount(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	a, err := p.st.GetAccount(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	if err := p.st.DeleteAccount(r.Context(), a.ID); err != nil {
		return err
	}
	p.audit(r, s, "account.delete", "account", a.ID, fmt.Sprintf("Deleted %s account %q", a.Provider, a.Name), fields(a, accountSkip...))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return nil
}

func (p *Portal) testAccount(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	id := r.PathValue("id")
	a, err := p.st.GetAccount(r.Context(), id)
	if err != nil {
		return err
	}
	if p.health == nil {
		return core.Errf(http.StatusServiceUnavailable, "test_unavailable", "Account tests are not available.")
	}
	ok, latency, err := p.health.TestAccount(r.Context(), id)
	res := map[string]any{"ok": ok && err == nil, "latency_ms": latency}
	d := map[string]any{"ok": ok && err == nil, "latency_ms": latency}
	if err != nil {
		e := map[string]string{"message": err.Error()}
		if ue, isUp := errors.AsType[*core.UpstreamError](err); isUp {
			e = map[string]string{"message": ue.Message, "type": ue.Type, "code": ue.Code}
			d["error_code"] = ue.Code
		}
		res["error"] = e
	}
	outcome := "passed"
	if d["ok"] != true {
		outcome = "failed"
	}
	p.audit(r, s, "account.test", "account", id, fmt.Sprintf("Tested %s account %q: %s", a.Provider, a.Name, outcome), d)
	writeJSON(w, http.StatusOK, res)
	return nil
}

// availableModels returns the merged list of upstream models the accounts'
// keys can call. ?refresh=1 skips the cache.
func (p *Portal) availableModels(w http.ResponseWriter, r *http.Request, _ *store.Session) error {
	if p.health == nil {
		writeJSON(w, http.StatusOK, ModelCatalog{Models: []AvailableModel{}, Errors: []CatalogError{}})
		return nil
	}
	cat, err := p.health.AvailableModels(r.Context(), r.URL.Query().Get("refresh") == "1")
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, cat)
	return nil
}

// resetAccount clears a persisted exhausted/disabled status and the
// router's in-memory cooldown. The enabled flag is left alone.
func (p *Portal) resetAccount(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	ctx := r.Context()
	id := r.PathValue("id")
	a, err := p.st.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	from, reason := a.Status, a.StatusReason
	if a.Status != store.StatusOK {
		if err := p.st.SetAccountStatus(ctx, id, store.StatusOK, "", nil, ""); err != nil {
			return err
		}
		if a, err = p.st.GetAccount(ctx, id); err != nil {
			return err
		}
	}
	if p.health != nil {
		p.health.ResetAccount(id)
	}
	p.audit(r, s, "account.reset", "account", id, fmt.Sprintf("Reset %s account %q", a.Provider, a.Name),
		map[string]any{"status": map[string]any{"from": from, "to": a.Status}, "status_reason": reason})
	v, err := p.viewAccount(ctx, a, p.healthMap())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

// syncCreditWait bounds a portal-triggered sync, including any wait for a
// background run to finish.
const syncCreditWait = 90 * time.Second

// syncCredit reads one account's credit from its provider now and returns
// the account. Provider failures land in credit_sync_error, not the status.
func (p *Portal) syncCredit(w http.ResponseWriter, r *http.Request, s *store.Session) (err error) {
	ctx := r.Context()
	id := r.PathValue("id")
	acct, err := p.st.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			return
		}
		if a, gerr := p.st.GetAccount(context.WithoutCancel(ctx), id); gerr == nil {
			p.audit(r, s, "account.sync_credit", "account", id, fmt.Sprintf("Synced credit of %s account %q", acct.Provider, acct.Name),
				map[string]any{"credit_source": a.CreditSource, "credit_sync_error": a.CreditSyncError})
		}
	}()
	if c, err := p.st.ConsoleConnection(ctx, id); err != nil {
		return err
	} else if c != nil {
		// A billing session is read now; its outcome (and a missing
		// session) shows in the returned account's console field.
		if c.HasSession && p.billing != nil {
			bctx, cancel := context.WithTimeout(ctx, billingReadWait)
			_, err := p.billing.Sync(bctx, id)
			cancel()
			if err != nil {
				return err
			}
		}
		a, err := p.st.GetAccount(ctx, id)
		if err != nil {
			return err
		}
		v, err := p.viewAccount(ctx, a, p.healthMap())
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, v)
		return nil
	}
	if p.credit == nil {
		return core.Errf(http.StatusServiceUnavailable, "credit_sync_unavailable", "Credit sync is not available.")
	}
	// A background run in progress is waited for, but not for ever.
	sctx, cancel := context.WithTimeout(ctx, syncCreditWait)
	defer cancel()
	if err := p.credit.SyncAccount(sctx, id); err != nil {
		if sctx.Err() != nil {
			return core.Errf(http.StatusServiceUnavailable, "credit_sync_busy", "A credit sync is still running; try again shortly.")
		}
		return err
	}
	a, err := p.st.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	v, err := p.viewAccount(ctx, a, p.healthMap())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

// ---------- aliases + prices ----------

type aliasBody struct {
	Description string              `json:"description"`
	Kind        string              `json:"kind"`
	Targets     []store.AliasTarget `json:"targets"`
}

func (p *Portal) putAlias(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	return saveWith(w, r, http.StatusOK, func(b aliasBody) (store.Alias, error) {
		return store.Alias{Alias: r.PathValue("alias"), Description: b.Description, Kind: b.Kind, Targets: b.Targets}, nil
	}, func(a store.Alias) (store.Alias, error) {
		before, existed := p.st.AliasFor(a.Alias)
		saved, err := p.st.UpsertAlias(r.Context(), a)
		if err != nil {
			return saved, err
		}
		if existed {
			c := changes(before, saved, aliasSkip...)
			p.audit(r, s, "alias.update", "alias", saved.Alias, fmt.Sprintf("Updated alias %s: %s", saved.Alias, changedNames(c)), map[string]any{"changes": c})
		} else {
			p.audit(r, s, "alias.create", "alias", saved.Alias, "Added alias "+saved.Alias, fields(saved, aliasSkip...))
		}
		return saved, nil
	})
}

func (p *Portal) deleteAlias(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	before, _ := p.st.AliasFor(r.PathValue("alias"))
	if err := p.st.DeleteAlias(r.Context(), r.PathValue("alias")); err != nil {
		return err
	}
	p.audit(r, s, "alias.delete", "alias", r.PathValue("alias"), "Deleted alias "+r.PathValue("alias"), fields(before, aliasSkip...))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return nil
}

type priceBody struct {
	Provider       string   `json:"provider"`
	InputUSD       float64  `json:"input_usd"`
	OutputUSD      float64  `json:"output_usd"`
	CacheReadUSD   float64  `json:"cache_read_usd"`
	CacheWriteUSD  float64  `json:"cache_write_usd"`
	LongThreshold  opt[int] `json:"long_threshold"`
	LongInput      usdOpt   `json:"long_input_usd"`
	LongOutput     usdOpt   `json:"long_output_usd"`
	LongCacheRead  usdOpt   `json:"long_cache_read_usd"`
	LongCacheWrite usdOpt   `json:"long_cache_write_usd"`
}

func (p *Portal) putPrice(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	return saveWith(w, r, http.StatusOK, func(b priceBody) (store.Price, error) {
		pr := store.Price{Model: r.PathValue("model"), Provider: b.Provider}
		for _, f := range []struct {
			param string
			usd   float64
			dst   *int64
		}{{"input_usd", b.InputUSD, &pr.InputMicros}, {"output_usd", b.OutputUSD, &pr.OutputMicros},
			{"cache_read_usd", b.CacheReadUSD, &pr.CacheReadMicros}, {"cache_write_usd", b.CacheWriteUSD, &pr.CacheWriteMicros}} {
			m, err := usdToMicros(f.param, f.usd)
			if err != nil {
				return pr, err
			}
			*f.dst = m
		}
		if b.LongThreshold.Set && !b.LongThreshold.Null {
			pr.LongThreshold = &b.LongThreshold.V
		}
		for _, f := range []struct {
			param string
			v     usdOpt
			dst   **int64
		}{{"long_input_usd", b.LongInput, &pr.LongInputMicros}, {"long_output_usd", b.LongOutput, &pr.LongOutputMicros},
			{"long_cache_read_usd", b.LongCacheRead, &pr.LongCacheReadMicros}, {"long_cache_write_usd", b.LongCacheWrite, &pr.LongCacheWriteMicros}} {
			m, err := f.v.microsPtr(f.param)
			if err != nil {
				return pr, err
			}
			*f.dst = m
		}
		return pr, nil
	}, func(pr store.Price) (priceView, error) {
		before, existed := p.st.PriceFor(pr.Model)
		saved, err := p.st.UpsertPrice(r.Context(), pr)
		if err != nil {
			return viewPrice(saved), err
		}
		if existed {
			c := changes(before, saved, priceSkip...)
			p.audit(r, s, "price.update", "price", saved.Model, fmt.Sprintf("Updated price of %s: %s", saved.Model, changedNames(c)), map[string]any{"changes": c})
		} else {
			p.audit(r, s, "price.create", "price", saved.Model, "Added price for "+saved.Model, fields(saved, priceSkip...))
		}
		return viewPrice(saved), nil
	})
}

func (p *Portal) deletePrice(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	before, _ := p.st.PriceFor(r.PathValue("model"))
	if err := p.st.DeletePrice(r.Context(), r.PathValue("model")); err != nil {
		return err
	}
	p.audit(r, s, "price.delete", "price", r.PathValue("model"), "Deleted price for "+r.PathValue("model"), fields(before, priceSkip...))
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return nil
}

// ---------- portal users (superadmin only, enforced by the route) ----------

// portalUserSkip are fields that say nothing about a change of access. A new
// password is audited as its own event, never as a field.
var portalUserSkip = []string{"has_password", "oidc_issuer", "oidc_subject", "created_at", "last_login_at"}

// resetPassword replaces email's password with the hash of pw, ends their
// sessions (all but the caller's own, when the owner resets theirs) and
// audits the event.
func (p *Portal) resetPassword(r *http.Request, s *store.Session, email, pw string) error {
	hash, err := password.Hash(pw)
	if err != nil {
		return invalidPassword("password")
	}
	keep := ""
	if c, err := r.Cookie(sessionCookie); err == nil && strings.EqualFold(email, s.Email) {
		keep = c.Value
	}
	if err := p.st.SetPortalPassword(r.Context(), email, hash, keep); err != nil {
		return err
	}
	p.lockout.clear(email)
	p.audit(r, s, "portal_user.password_reset", "portal_user", email, "Reset the password of "+email, map[string]any{"email": email})
	return nil
}

// addPortalUser adds a person as an admin or a read-only member, with a
// starting password. The password may be left out only while single sign-on
// is on, which makes an account that signs in through the provider only.
func (p *Portal) addPortalUser(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	var b struct {
		Email    string `json:"email"`
		Role     string `json:"role"`
		Password string `json:"password"`
	}
	if err := decode(w, r, &b); err != nil {
		return err
	}
	if b.Role == "" {
		b.Role = "admin"
	}
	email := strings.ToLower(strings.TrimSpace(b.Email))
	if !emailShape(email) {
		return invalidParam("email", "Enter a valid email address.")
	}
	if b.Password != "" && password.Check(b.Password) != nil {
		return invalidPassword("password")
	}
	ctx := r.Context()
	before, err := p.st.GetPortalUser(ctx, email)
	if err != nil {
		return err
	}
	if before != nil {
		if before.Role == "superadmin" {
			return invalidParam("email", "The superadmin account cannot be added as a regular user.")
		}
		// Already known (often a member who joined through single sign-on):
		// granting sets the role and restores access instead of failing.
		u := *before
		if b.Role != before.Role {
			if u, err = p.st.SetPortalUserRole(ctx, email, b.Role); err != nil {
				return err
			}
		}
		if !u.Active {
			if u, err = p.st.SetPortalUserActive(ctx, email, true); err != nil {
				return err
			}
		}
		if c := changes(before, u, portalUserSkip...); len(c) > 0 {
			p.audit(r, s, "portal_user.update", "portal_user", u.Email, fmt.Sprintf("Changed portal access of %s: %s", u.Email, portalChange(c)),
				map[string]any{"email": u.Email, "changes": c})
		}
		if b.Password != "" {
			if err := p.resetPassword(r, s, email, b.Password); err != nil {
				return err
			}
			u.HasPassword = true
		}
		writeJSON(w, http.StatusOK, u)
		return nil
	}
	hash := ""
	if b.Password != "" {
		if hash, err = password.Hash(b.Password); err != nil {
			return invalidPassword("password")
		}
	} else if on, err := p.oidcEnabled(r); err != nil {
		return err
	} else if !on {
		return invalidParam("password", "Give them a starting password of %d to %d characters.", password.MinLength, password.MaxLength)
	}
	u, err := p.st.AddPortalUser(ctx, email, b.Role, hash)
	if err != nil {
		return err
	}
	p.audit(r, s, "portal_user.add", "portal_user", u.Email, fmt.Sprintf("Granted %s portal access as %s", u.Email, u.Role),
		map[string]any{"email": u.Email, "role": u.Role, "has_password": u.HasPassword})
	writeJSON(w, http.StatusCreated, u)
	return nil
}

// setPortalUser changes a person's access (active, role) and can reset their
// password. The owner's own row only accepts a password.
func (p *Portal) setPortalUser(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	var b struct {
		Email    opt[string] `json:"email"`
		Active   opt[bool]   `json:"active"`
		Role     opt[string] `json:"role"`
		Password opt[string] `json:"password"`
	}
	if err := decode(w, r, &b); err != nil {
		return err
	}
	setActive, setRole, setPassword := b.Active.Set && !b.Active.Null, b.Role.Set && !b.Role.Null, b.Password.Set && !b.Password.Null
	if !b.Email.Set || b.Email.Null || !(setActive || setRole || setPassword) {
		return core.Errf(http.StatusBadRequest, "invalid_portal_user", "Provide an account email and an active status, role or password.")
	}
	email := strings.ToLower(strings.TrimSpace(b.Email.V))
	ctx := r.Context()
	before, err := p.st.GetPortalUser(ctx, email)
	if err != nil {
		return err
	}
	if before == nil {
		return core.Errf(http.StatusNotFound, "not_found", "Portal user not found.")
	}
	if before.Role == "superadmin" && (setActive || setRole) {
		return invalidParam("email", "The superadmin account cannot be changed.")
	}
	if setPassword && password.Check(b.Password.V) != nil {
		return invalidPassword("password")
	}
	u := *before
	if setRole {
		if u, err = p.st.SetPortalUserRole(ctx, email, b.Role.V); err != nil {
			return err
		}
	}
	if setActive {
		if u, err = p.st.SetPortalUserActive(ctx, email, b.Active.V); err != nil {
			return err
		}
	}
	if setActive || setRole {
		c := changes(before, u, portalUserSkip...)
		p.audit(r, s, "portal_user.update", "portal_user", u.Email, fmt.Sprintf("Changed portal access of %s: %s", u.Email, portalChange(c)),
			map[string]any{"email": u.Email, "changes": c})
	}
	if setPassword {
		if err := p.resetPassword(r, s, email, b.Password.V); err != nil {
			return err
		}
		u.HasPassword = true
	}
	writeJSON(w, http.StatusOK, u)
	return nil
}

// portalChange describes a portal user change in words.
func portalChange(c map[string]any) string {
	var parts []string
	if r, ok := c["role"].(map[string]any); ok {
		parts = append(parts, fmt.Sprintf("role %v → %v", r["from"], r["to"]))
	}
	if a, ok := c["active"].(map[string]any); ok {
		if a["to"] == true {
			parts = append(parts, "access restored")
		} else {
			parts = append(parts, "access removed")
		}
	}
	if len(parts) == 0 {
		return "no changes"
	}
	return strings.Join(parts, ", ")
}
