package portal

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/billingsession"
	"github.com/BhavsarDheeraj/sluice/internal/store"
	"github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

// Synthetic values only.
const (
	consoleOrgID = "11111111-2222-4333-8444-555555555555"
	pastedCookie = "sk-ant-sid-fake-portal-very-secret"
)

func TestImportBillingSessionVerifiesBeforeSaving(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.session(superMail)
	fake := testupstream.New()
	t.Cleanup(fake.Close)
	fake.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: consoleOrgID, Session: pastedCookie, BalanceUSD: 10, Rotate: true})
	a := decodeJSON[accountView](t, e.req("POST", "/admin/api/accounts", map[string]any{"provider": "anthropic", "name": "imp", "api_key": "sk-test"}, sess.opt()))
	path := "/admin/api/accounts/" + a.ID + "/console/import"
	curl := func(cookie string) string {
		return "curl '" + fake.URL() + "/settings/billing' \\\n  -b 'sessionKey=" + cookie + "; __cf_bm=x' \\\n  -H 'user-agent: UA' --compressed"
	}
	body := map[string]any{"organization_id": consoleOrgID, "curl": curl(pastedCookie)}

	wantErr(t, e.req("POST", path, body), 401, "admin_login_required", "")
	wantErr(t, e.req("POST", path, body, sess.opt(), func(r *http.Request) { r.Header.Del("X-CSRF-Token") }), 403, "csrf_required", "")
	wantErr(t, e.req("POST", path, body, sess.opt()), 503, "billing_session_unavailable", "")
	e.p.SetBillingSessions(billingsession.New(e.st, nil, billingsession.Origins{Anthropic: fake.URL(), OpenAI: fake.URL()}, time.Minute, nil))

	if _, err := e.st.AddPortalUser(t.Context(), "dev@example.com", "member", ""); err != nil {
		t.Fatal(err)
	}
	wantErr(t, e.req("POST", path, body, e.session("dev@example.com").opt()), 403, "admin_required", "")
	wantErr(t, e.req("POST", path, map[string]any{"organization_id": "org-AbCdEf123456", "curl": body["curl"]}, sess.opt()), 400, "invalid_request", "organization_id")
	wantErr(t, e.req("POST", path, map[string]any{"organization_id": consoleOrgID, "curl": "rm -rf /"}, sess.opt()), 400, "invalid_import", "")
	wantErr(t, e.req("POST", "/admin/api/accounts/acct_nope/console/import", body, sess.opt()), 404, "not_found", "")
	if n := len(fake.Requests("")); n != 0 {
		t.Fatalf("invalid input reached the provider: %d requests", n)
	}

	w := e.req("POST", path, map[string]any{"organization_id": consoleOrgID, "curl": curl("sk-ant-sid-fake-expired")}, sess.opt())
	wantErr(t, w, 400, "login_required", "")
	if !strings.Contains(w.Body.String(), "rejected this session") || strings.Contains(w.Body.String(), "sk-ant-sid") {
		t.Fatalf("error: %s", w.Body)
	}
	if c, _ := e.st.ConsoleConnection(t.Context(), a.ID); c != nil {
		t.Fatal("a failed verification created a connection")
	}

	w = e.req("POST", path, body, sess.opt())
	if w.Code != 200 || strings.Contains(w.Body.String(), "sk-ant-sid") || strings.Contains(w.Body.String(), "session_encrypted") {
		t.Fatalf("import: %d %s", w.Code, w.Body)
	}
	out := decodeJSON[struct {
		Connection store.ConsoleConnection `json:"connection"`
		Account    accountView             `json:"account"`
	}](t, w)
	if c := out.Connection; c.Status != "connected" || c.OrganizationID != consoleOrgID || c.Provider != "anthropic" || !c.HasSession || c.Snapshot == nil {
		t.Fatalf("connection: %+v", c)
	}
	if v := out.Account; v.Console == nil || v.CreditRemainingUSD == nil || *v.CreditRemainingUSD != 10 || v.CreditBasis == nil || *v.CreditBasis != "console_balance" || v.ConsoleStale {
		t.Fatalf("account: %+v", v)
	}
	state := e.req("GET", "/admin/api/state", nil, sess.opt())
	if strings.Contains(state.Body.String(), "sk-ant-sid") || strings.Contains(state.Body.String(), "console_hosted") {
		t.Fatal("state leaks the session or helper fields")
	}

	// Sync now reads at once with the (rotated) stored session.
	fake.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: consoleOrgID, Session: fake.CurrentSession("anthropic"), BalanceUSD: 7.5, Rotate: true})
	w = e.req("POST", "/admin/api/accounts/"+a.ID+"/sync-credit", map[string]any{}, sess.opt())
	v := decodeJSON[accountView](t, w)
	if w.Code != 200 || v.Console == nil || v.Console.Status != "connected" || v.CreditRemainingUSD == nil || *v.CreditRemainingUSD != 7.5 {
		t.Fatalf("sync: %d %s", w.Code, w.Body)
	}
	// A signed-out session asks for a new import and keeps the last balance.
	fake.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: consoleOrgID, Session: "sk-ant-sid-fake-elsewhere"})
	v = decodeJSON[accountView](t, e.req("POST", "/admin/api/accounts/"+a.ID+"/sync-credit", map[string]any{}, sess.opt()))
	if v.Console.Status != "needs_reconnect" || v.Console.ErrorCode != "login_required" || v.Console.HasSession || *v.CreditRemainingUSD != 7.5 {
		t.Fatalf("signed out: %+v", v.Console)
	}
	n := len(fake.Requests(""))
	if w := e.req("POST", "/admin/api/accounts/"+a.ID+"/sync-credit", map[string]any{}, sess.opt()); w.Code != 200 || len(fake.Requests("")) != n {
		t.Fatalf("sync without a session: %d, %d reads", w.Code, len(fake.Requests(""))-n)
	}

	wantErr(t, e.req("DELETE", "/admin/api/accounts/acct_nope/console", nil, sess.opt()), 404, "not_found", "")
	if w := e.req("DELETE", "/admin/api/accounts/"+a.ID+"/console", nil, sess.opt()); w.Code != 200 {
		t.Fatalf("disconnect: %d %s", w.Code, w.Body)
	}
	if c, _ := e.st.ConsoleConnection(t.Context(), a.ID); c != nil {
		t.Fatal("disconnect kept the connection")
	}
	// Imports, syncs and the disconnect are audited without the session.
	if ev := lastAudit(t, e, "account.console_import"); ev.ActorRole != "superadmin" || details(t, ev)["organization_id"] != consoleOrgID ||
		details(t, ev)["available_usd"] != 10.0 {
		t.Fatalf("console_import audit = %+v", ev)
	}
	lastAudit(t, e, "account.console_disconnect")
	lastAudit(t, e, "account.sync_credit")
	if dump := auditDump(t, e); strings.Contains(dump, "sk-ant-sid") || strings.Contains(dump, "sessionKey") || strings.Contains(dump, "curl") {
		t.Fatalf("billing session in the audit log: %s", dump)
	}
}

func TestImportOpenAIBillingSession(t *testing.T) {
	e := newEnv(t, nil)
	sess := e.session(superMail)
	fake := testupstream.New()
	t.Cleanup(fake.Close)
	e.p.SetBillingSessions(billingsession.New(e.st, nil, billingsession.Origins{Anthropic: fake.URL(), OpenAI: fake.URL()}, time.Minute, nil))
	fake.SetBillingSession("openai", &testupstream.BillingSession{Organization: "org-AbCdEf123456", Session: "sess-fake-portal-token", BalanceUSD: 12.5})
	a := decodeJSON[accountView](t, e.req("POST", "/admin/api/accounts", map[string]any{"provider": "openai", "name": "oa", "api_key": "sk-test"}, sess.opt()))
	path := "/admin/api/accounts/" + a.ID + "/console/import"
	wantErr(t, e.req("POST", path, map[string]any{"organization_id": "org-AbCdEf123456",
		"curl": "curl '" + fake.URL() + "/v1/dashboard/billing/credit_grants' -H 'authorization: Bearer sess-fake-portal-token' -H 'openai-organization: org-Other123456'"}, sess.opt()),
		400, "organization_mismatch", "")
	w := e.req("POST", path, map[string]any{"organization_id": "org-AbCdEf123456",
		"curl": "curl '" + fake.URL() + "/v1/dashboard/billing/subscription' -H 'authorization: Bearer sess-fake-portal-token'"}, sess.opt())
	if w.Code != 200 || strings.Contains(w.Body.String(), "sess-fake") {
		t.Fatalf("import: %d %s", w.Code, w.Body)
	}
	fake.SetBillingSession("openai", &testupstream.BillingSession{Organization: "org-AbCdEf123456", Session: "sess-fake-portal-token", Challenge: true})
	v := decodeJSON[accountView](t, e.req("POST", "/admin/api/accounts/"+a.ID+"/sync-credit", map[string]any{}, sess.opt()))
	if v.Console.Status != "error" || v.Console.ErrorCode != "blocked" || !v.Console.HasSession || *v.CreditRemainingUSD != 12.5 {
		t.Fatalf("blocked: %+v", v.Console)
	}
}
