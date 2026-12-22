package portal

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// fakeCredit records SyncAccount calls and applies fn to the store.
type fakeCredit struct {
	mu    sync.Mutex
	calls []string
	fn    func(ctx context.Context, id string) error
}

func (f *fakeCredit) SyncAccount(ctx context.Context, id string) error {
	f.mu.Lock()
	f.calls = append(f.calls, id)
	f.mu.Unlock()
	return f.fn(ctx, id)
}

func TestAccountAdminKeyAndCreditSync(t *testing.T) {
	e := newEnv(t, nil)
	s := e.session(superMail)
	const adminKey = "sk-ant-admin01-supersecretadmin"
	w := e.req("POST", "/admin/api/accounts", map[string]any{"provider": "anthropic", "name": "org", "api_key": "sk-ant-api03-x",
		"admin_key": adminKey, "credit_usd": 50}, s.opt())
	if w.Code != 201 || strings.Contains(w.Body.String(), adminKey) {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	a := decodeJSON[map[string]any](t, w)
	id := a["id"].(string)
	if a["has_admin_key"] != true || a["credit_source"] != "manual" || a["credit_basis"] != "gateway" || a["credit_remaining_usd"] != 50.0 ||
		a["provider_spend_usd"] != nil || a["credit_synced_at"] != nil || a["credit_sync_error"] != "" {
		t.Fatalf("account = %v", a)
	}
	if _, ok := a["admin_key"]; ok {
		t.Fatal("account JSON has admin_key")
	}
	if ca, _ := e.st.GetCreditAccount(t.Context(), id); ca.AdminKey != adminKey {
		t.Fatal("admin key not stored")
	}
	st := e.req("GET", "/admin/api/state", nil, s.opt())
	if body := st.Body.String(); strings.Contains(body, adminKey) || strings.Contains(body, "admin_key_encrypted") {
		t.Fatal("state leaks the admin key")
	}

	// Blank keeps it; clear_admin_key removes it; both together is refused.
	if r := decodeJSON[map[string]any](t, e.req("PATCH", "/admin/api/accounts/"+id, map[string]any{"admin_key": ""}, s.opt())); r["has_admin_key"] != true {
		t.Fatalf("blank admin_key = %v", r)
	}
	wantErr(t, e.req("PATCH", "/admin/api/accounts/"+id, map[string]any{"admin_key": "sk-x", "clear_admin_key": true}, s.opt()), 400, "invalid_request", "admin_key")
	wantErr(t, e.req("PATCH", "/admin/api/accounts/"+id, map[string]any{"clear_admin_key": "yes"}, s.opt()), 400, "invalid_request", "clear_admin_key")
	if r := decodeJSON[map[string]any](t, e.req("PATCH", "/admin/api/accounts/"+id, map[string]any{"clear_admin_key": true}, s.opt())); r["has_admin_key"] != false {
		t.Fatalf("clear admin key = %v", r)
	}

	// Env-managed accounts take an admin key too.
	if err := e.st.SyncEnvAccounts(t.Context(), "openai", "", []string{"sk-env"}); err != nil {
		t.Fatal(err)
	}
	w = e.req("PATCH", "/admin/api/accounts/env_openai_1", map[string]any{"admin_key": "sk-admin-env-secret"}, s.opt())
	if r := decodeJSON[map[string]any](t, w); w.Code != 200 || r["has_admin_key"] != true || strings.Contains(w.Body.String(), "sk-admin-env-secret") {
		t.Fatalf("env admin key = %d %v", w.Code, r)
	}

	// Sync now: unavailable without a syncer, then runs and returns the account.
	wantErr(t, e.req("POST", "/admin/api/accounts/"+id+"/sync-credit", map[string]any{}, s.opt()), 503, "credit_sync_unavailable", "")
	fc := &fakeCredit{fn: func(ctx context.Context, id string) error {
		return e.st.SetProviderBalance(ctx, id, 12_340_000)
	}}
	e.p.SetCreditSyncer(fc)
	w = e.req("POST", "/admin/api/accounts/"+id+"/sync-credit", map[string]any{}, s.opt())
	r := decodeJSON[map[string]any](t, w)
	if w.Code != 200 || r["id"] != id || r["credit_source"] != "provider_balance" || r["credit_basis"] != "provider_balance" ||
		r["credit_usd"] != 12.34 || r["credit_remaining_usd"] != 12.34 || r["credit_synced_at"] == nil {
		t.Fatalf("sync = %d %v", w.Code, r)
	}
	if len(fc.calls) != 1 || fc.calls[0] != id {
		t.Fatalf("sync calls = %v", fc.calls)
	}
	// A recorded provider failure is still a 200 with the message.
	fc.fn = func(ctx context.Context, id string) error {
		return e.st.RecordCreditSync(ctx, id, "Anthropic rejected the admin key (HTTP 401).")
	}
	if r := decodeJSON[map[string]any](t, e.req("POST", "/admin/api/accounts/"+id+"/sync-credit", map[string]any{}, s.opt())); r["credit_sync_error"] != "Anthropic rejected the admin key (HTTP 401)." {
		t.Fatalf("sync error = %v", r)
	}
	fc.fn = func(context.Context, string) error { return errors.New("database is locked") }
	if w := e.req("POST", "/admin/api/accounts/"+id+"/sync-credit", map[string]any{}, s.opt()); w.Code != 500 {
		t.Fatalf("store failure = %d", w.Code)
	}
	wantErr(t, e.req("POST", "/admin/api/accounts/acct_nope/sync-credit", map[string]any{}, s.opt()), 404, "not_found", "")
	wantErr(t, e.req("POST", "/admin/api/accounts/"+id+"/sync-credit", map[string]any{}, withCookie(s.cookie)), 403, "csrf_required", "")
	if len(fc.calls) != 3 {
		t.Fatalf("sync calls = %v", fc.calls)
	}

	// Provider spend shows as its own basis.
	e.req("PATCH", "/admin/api/accounts/"+id, map[string]any{"credit_usd": 100}, s.opt())
	acct, _ := e.st.GetAccount(t.Context(), id)
	spend, through := int64(4_000_000), store.FirstFullDay(*acct.CreditSetAt)+2*86_400_000
	if err := e.st.SetProviderSpend(t.Context(), id, *acct.CreditSetAt, &spend, &through); err != nil {
		t.Fatal(err)
	}
	accts := decodeJSON[struct{ Accounts []map[string]any }](t, e.req("GET", "/admin/api/state", nil, s.opt())).Accounts
	for _, a := range accts {
		if a["id"] == id && (a["credit_basis"] != "provider_spend" || a["provider_spend_usd"] != 4.0 || a["credit_spent_usd"] != 4.0 ||
			a["credit_remaining_usd"] != 96.0 || a["credit_source"] != "manual") {
			t.Fatalf("provider spend account = %v", a)
		}
	}
}
