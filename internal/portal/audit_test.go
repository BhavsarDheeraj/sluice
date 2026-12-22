package portal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// auditRows reads the whole audit log, oldest first.
func auditRows(t *testing.T, e *env) []store.AuditEvent {
	t.Helper()
	var out []store.AuditEvent
	before := int64(0)
	for {
		rows, more, err := e.st.ListAudit(context.Background(), store.AuditFilter{Before: before, Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		out = append(rows, out...)
		if !more {
			break
		}
		before = rows[len(rows)-1].ID
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// auditDump is every column of every audit row, for leak checks.
func auditDump(t *testing.T, e *env) string {
	t.Helper()
	b, err := json.Marshal(auditRows(t, e))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// lastAudit returns the newest row with action.
func lastAudit(t *testing.T, e *env, action string) store.AuditEvent {
	t.Helper()
	rows := auditRows(t, e)
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Action == action {
			return rows[i]
		}
	}
	t.Fatalf("no %s audit row in %v", action, rows)
	return store.AuditEvent{}
}

func details(t *testing.T, ev store.AuditEvent) map[string]any {
	t.Helper()
	var d map[string]any
	if err := json.Unmarshal(ev.Details, &d); err != nil {
		t.Fatalf("details %s: %v", ev.Details, err)
	}
	return d
}

// Admins run access (requests, apps, users, keys) and read everything; only
// the superadmin touches upstream accounts, aliases, prices and portal users.
func TestAdminPermissionMatrix(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	sup, adm := e.session(superMail), e.session(adminMail)
	acct := decodeJSON[accountView](t, e.req("POST", "/admin/api/accounts", map[string]any{"provider": "anthropic", "name": "prod", "api_key": "sk-ant-owner-only-key"}, sup.opt()))
	if acct.ID == "" {
		t.Fatal("superadmin could not create an account")
	}
	before := len(auditRows(t, e))

	owner := []struct {
		method, path string
		body         any
	}{
		{"POST", "/admin/api/accounts", map[string]any{"provider": "openai", "name": "x", "api_key": "sk-x"}},
		{"PATCH", "/admin/api/accounts/" + acct.ID, map[string]any{"name": "renamed"}},
		{"DELETE", "/admin/api/accounts/" + acct.ID, nil},
		{"POST", "/admin/api/accounts/" + acct.ID + "/test", map[string]any{}},
		{"POST", "/admin/api/accounts/" + acct.ID + "/reset", map[string]any{}},
		{"POST", "/admin/api/accounts/" + acct.ID + "/sync-credit", map[string]any{}},
		{"DELETE", "/admin/api/accounts/" + acct.ID + "/console", nil},
		{"POST", "/admin/api/accounts/" + acct.ID + "/console/import", map[string]any{"organization_id": consoleOrgID, "curl": "curl x"}},
		{"PUT", "/admin/api/aliases/team/chat", map[string]any{"kind": "chat", "targets": []map[string]string{{"provider": "anthropic", "model": "m"}}}},
		{"DELETE", "/admin/api/aliases/fast", nil},
		{"PUT", "/admin/api/prices/gpt-x", map[string]any{"provider": "openai", "input_usd": 1}},
		{"DELETE", "/admin/api/prices/claude-haiku-5-5", nil},
		{"POST", "/admin/api/portal-users", map[string]any{"email": "new@example.com", "role": "admin", "password": goodPass}},
		{"PATCH", "/admin/api/portal-users", map[string]any{"email": adminMail, "role": "member"}},
		{"PATCH", "/admin/api/portal-users", map[string]any{"email": superMail, "password": goodPass}},
		{"GET", "/admin/api/signin", nil},
		{"PUT", "/admin/api/signin", map[string]any{"issuer": "https://idp.example.com", "client_id": "c", "client_secret": "s"}},
		{"DELETE", "/admin/api/signin", nil},
		{"POST", "/admin/api/signin/test", map[string]any{"issuer": "https://idp.example.com"}},
		{"PUT", "/admin/api/telegram/bot", map[string]any{"token": "123:AAaaaaaaaaaaaaaaaaaaaaaaa"}},
		{"DELETE", "/admin/api/telegram/bot", nil},
	}
	for _, r := range owner {
		t.Run("admin "+r.method+" "+r.path, func(t *testing.T) {
			wantErr(t, e.req(r.method, r.path, r.body, adm.opt()), 403, "superadmin_required", "")
		})
	}
	if a, _ := e.st.GetAccount(ctx, acct.ID); a.Name != "prod" {
		t.Fatalf("admin changed the account: %+v", a)
	}
	if _, ok := e.st.AliasFor("fast"); !ok {
		t.Fatal("admin deleted an alias")
	}
	if u, _ := e.st.GetPortalUser(ctx, adminMail); u.Role != "admin" {
		t.Fatal("admin changed their own role")
	}
	if n := len(auditRows(t, e)); n != before {
		t.Fatalf("refused requests were audited: %d new rows", n-before)
	}

	// Reads: everything except secrets, and the audit log.
	w := e.req("GET", "/admin/api/state", nil, adm.opt())
	st := decodeJSON[map[string]any](t, w)
	if w.Code != 200 || len(st["accounts"].([]any)) != 1 || len(st["aliases"].([]any)) == 0 || len(st["prices"].([]any)) == 0 || len(st["portalUsers"].([]any)) != 2 {
		t.Fatalf("admin state = %d %v", w.Code, st)
	}
	if strings.Contains(w.Body.String(), "sk-ant-owner-only-key") || strings.Contains(w.Body.String(), "encrypted") {
		t.Fatalf("admin state leaks a secret: %s", w.Body)
	}
	for _, path := range []string{"/admin/api/models", "/admin/api/audit", "/admin/api/usage"} {
		if w := e.req("GET", path, nil, adm.opt()); w.Code != 200 {
			t.Fatalf("admin GET %s = %d %s", path, w.Code, w.Body)
		}
	}

	// Day-to-day access work.
	app := decodeJSON[appView](t, e.req("POST", "/admin/api/apps", map[string]any{"name": "Admin app", "default_model": "fast"}, adm.opt()))
	if w := e.req("PATCH", "/admin/api/apps/"+app.ID, map[string]any{"description": "Edited"}, adm.opt()); w.Code != 200 {
		t.Fatalf("admin update app = %d %s", w.Code, w.Body)
	}
	user := decodeJSON[userView](t, e.req("POST", "/admin/api/users", map[string]any{"app_id": app.ID, "name": "Nina", "external_id": "nina"}, adm.opt()))
	if w := e.req("PATCH", "/admin/api/users/"+user.ID, map[string]any{"name": "Nina R"}, adm.opt()); w.Code != 200 {
		t.Fatalf("admin update user = %d %s", w.Code, w.Body)
	}
	w = e.req("POST", "/admin/api/keys", map[string]any{"app_id": app.ID, "name": "svc"}, adm.opt())
	if w.Code != 201 {
		t.Fatalf("admin create key = %d %s", w.Code, w.Body)
	}
	key := decodeJSON[struct{ Key keyView }](t, w).Key
	if w := e.req("PATCH", "/admin/api/keys/"+key.ID, map[string]any{"rpm_limit": 10}, adm.opt()); w.Code != 200 {
		t.Fatalf("admin update key = %d %s", w.Code, w.Body)
	}
	if w := e.req("DELETE", "/admin/api/keys/"+key.ID, nil, adm.opt()); w.Code != 200 {
		t.Fatalf("admin revoke key = %d %s", w.Code, w.Body)
	}
	if _, err := e.st.EnsureMember(ctx, memberMail); err != nil {
		t.Fatal(err)
	}
	m := e.session(memberMail)
	q1 := decodeJSON[store.AccessRequest](t, e.req("POST", "/admin/api/requests", map[string]any{"kind": "key", "app_id": app.ID}, m.opt()))
	q2 := decodeJSON[store.AccessRequest](t, e.req("POST", "/admin/api/requests", map[string]any{"kind": "app", "app_name": "Other"}, m.opt()))
	if w := e.req("POST", "/admin/api/requests/"+q1.ID+"/approve", map[string]any{}, adm.opt()); w.Code != 200 {
		t.Fatalf("admin approve = %d %s", w.Code, w.Body)
	}
	if w := e.req("POST", "/admin/api/requests/"+q2.ID+"/reject", map[string]any{"note": "no"}, adm.opt()); w.Code != 200 {
		t.Fatalf("admin reject = %d %s", w.Code, w.Body)
	}

	// Members: read-only, and no audit log.
	wantErr(t, e.req("GET", "/admin/api/audit", nil, m.opt()), 403, "admin_required", "")
	wantErr(t, e.req("PUT", "/admin/api/prices/gpt-x", map[string]any{"provider": "openai"}, m.opt()), 403, "admin_required", "")
	// There is no way to change the audit log through the API.
	for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
		wantErr(t, e.req(method, "/admin/api/audit", map[string]any{}, sup.opt()), 404, "not_found", "")
	}
}

// Every mutation leaves one audit row naming who did it, with what changed,
// and no secret ever lands in the log.
func TestAuditTrail(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	sup, adm := e.session(superMail), e.session(adminMail)
	ua := withHeader("User-Agent", "audit-test/1.0")
	expires := time.Now().Add(30 * 24 * time.Hour).UnixMilli()

	w := e.req("POST", "/admin/api/keys", map[string]any{"app_id": e.appID, "name": "prod backend", "monthly_budget_usd": 12.5,
		"rpm_limit": 30, "allowed_models": []string{"fast"}, "expires_at": expires}, adm.opt(), ua, withRemote("203.0.113.9:4000"))
	created := decodeJSON[struct {
		Key    keyView
		Secret string
	}](t, w)
	if w.Code != 201 || !strings.HasPrefix(created.Secret, "gw_") {
		t.Fatalf("create key = %d %s", w.Code, w.Body)
	}
	ev := lastAudit(t, e, "key.create")
	d := details(t, ev)
	if ev.ActorEmail != adminMail || ev.ActorRole != "admin" || ev.Via != store.ViaPortal || ev.TargetType != "key" || ev.TargetID != created.Key.ID ||
		ev.IP != "203.0.113.9" || ev.UserAgent != "audit-test/1.0" || !strings.Contains(ev.Summary, "prod backend") || !strings.Contains(ev.Summary, `"Test app"`) {
		t.Fatalf("key.create row = %+v", ev)
	}
	if d["monthly_budget_usd"] != 12.5 || d["rpm_limit"] != 30.0 || d["expires_at"] != float64(expires) || d["prefix"] != created.Key.Prefix ||
		d["app_id"] != e.appID || len(d["allowed_models"].([]any)) != 1 {
		t.Fatalf("key.create details = %v", d)
	}

	if w := e.req("PATCH", "/admin/api/keys/"+created.Key.ID, map[string]any{"rpm_limit": nil, "monthly_budget_usd": 20}, adm.opt()); w.Code != 200 {
		t.Fatalf("update key = %d %s", w.Code, w.Body)
	}
	c := details(t, lastAudit(t, e, "key.update"))["changes"].(map[string]any)
	if len(c) != 2 || c["rpm_limit"].(map[string]any)["from"] != 30.0 || c["rpm_limit"].(map[string]any)["to"] != nil ||
		c["monthly_budget_usd"].(map[string]any)["to"] != 20.0 {
		t.Fatalf("key.update changes = %v", c)
	}
	e.req("DELETE", "/admin/api/keys/"+created.Key.ID, nil, adm.opt())
	if ev := lastAudit(t, e, "key.revoke"); ev.TargetID != created.Key.ID || details(t, ev)["already_revoked"] != false {
		t.Fatalf("key.revoke = %+v", ev)
	}

	// An approval issues a key: its secret stays out of the log too.
	if _, err := e.st.EnsureMember(ctx, memberMail); err != nil {
		t.Fatal(err)
	}
	m := e.session(memberMail)
	q := decodeJSON[store.AccessRequest](t, e.req("POST", "/admin/api/requests", map[string]any{"kind": "key", "app_id": e.appID, "reason": "homework"}, m.opt()))
	if ev := lastAudit(t, e, "request.create"); ev.ActorEmail != memberMail || ev.ActorRole != "member" || details(t, ev)["reason"] != "homework" {
		t.Fatalf("request.create = %+v", ev)
	}
	w = e.req("POST", "/admin/api/requests/"+q.ID+"/approve", map[string]any{"expires_at": expires, "rpm_limit": 5, "note": "ok"}, adm.opt())
	approved := decodeJSON[struct {
		Request store.AccessRequest
		Secret  string
	}](t, w)
	ev = lastAudit(t, e, "request.approve")
	if d := details(t, ev); ev.ActorRole != "admin" || d["requester"] != memberMail || d["key_id"] != approved.Request.KeyID || d["key_name"] != "dev · Test app" || d["rpm_limit"] != 5.0 ||
		d["expires_at"] != float64(expires) || d["note"] != "ok" {
		t.Fatalf("request.approve = %+v %v", ev, d)
	}
	q2 := decodeJSON[store.AccessRequest](t, e.req("POST", "/admin/api/requests", map[string]any{"kind": "app", "app_name": "Bot"}, m.opt()))
	e.req("POST", "/admin/api/requests/"+q2.ID+"/cancel", map[string]any{}, m.opt())
	if ev := lastAudit(t, e, "request.cancel"); ev.TargetID != q2.ID || ev.ActorEmail != memberMail {
		t.Fatalf("request.cancel = %+v", ev)
	}
	q3 := decodeJSON[store.AccessRequest](t, e.req("POST", "/admin/api/requests", map[string]any{"kind": "app", "app_name": "Bot 2"}, m.opt()))
	e.req("POST", "/admin/api/requests/"+q3.ID+"/reject", map[string]any{"note": "use Bot"}, sup.opt())
	if ev := lastAudit(t, e, "request.reject"); ev.ActorRole != "superadmin" || details(t, ev)["note"] != "use Bot" {
		t.Fatalf("request.reject = %+v", ev)
	}

	// Apps and users record before/after.
	e.req("PATCH", "/admin/api/apps/"+e.appID, map[string]any{"monthly_budget_usd": 50, "active": false}, adm.opt())
	c = details(t, lastAudit(t, e, "app.update"))["changes"].(map[string]any)
	if len(c) != 2 || c["active"].(map[string]any)["from"] != true || c["monthly_budget_usd"].(map[string]any)["to"] != 50.0 {
		t.Fatalf("app.update changes = %v", c)
	}
	e.req("PATCH", "/admin/api/apps/"+e.appID, map[string]any{"active": true}, adm.opt())
	u := decodeJSON[userView](t, e.req("POST", "/admin/api/users", map[string]any{"app_id": e.appID, "name": "Nina", "external_id": "nina"}, adm.opt()))
	e.req("PATCH", "/admin/api/users/"+u.ID, map[string]any{"email": "nina@example.com"}, adm.opt())
	if c := details(t, lastAudit(t, e, "user.update"))["changes"].(map[string]any); len(c) != 1 || c["email"] == nil {
		t.Fatalf("user.update changes = %v", c)
	}
	lastAudit(t, e, "user.create")

	// Owner actions: account keys are write-only and never logged.
	acct := decodeJSON[accountView](t, e.req("POST", "/admin/api/accounts", map[string]any{"provider": "anthropic", "name": "prod",
		"api_key": "sk-ant-api03-very-secret-upstream-key", "admin_key": "sk-ant-admin01-very-secret-admin-key", "monthly_budget_usd": 100}, sup.opt()))
	if d := details(t, lastAudit(t, e, "account.create")); d["name"] != "prod" || d["has_key"] != true || d["has_admin_key"] != true || d["monthly_budget_usd"] != 100.0 {
		t.Fatalf("account.create details = %v", d)
	}
	e.req("PATCH", "/admin/api/accounts/"+acct.ID, map[string]any{"api_key": "sk-ant-api03-another-secret-upstream-key", "priority": 5}, sup.opt())
	ev = lastAudit(t, e, "account.update")
	if d := details(t, ev); d["api_key_replaced"] != true || d["changes"].(map[string]any)["priority"] == nil || !strings.Contains(ev.Summary, "api key replaced") {
		t.Fatalf("account.update = %+v %v", ev, d)
	}
	e.health.ok = true
	e.req("POST", "/admin/api/accounts/"+acct.ID+"/test", map[string]any{}, sup.opt())
	e.req("POST", "/admin/api/accounts/"+acct.ID+"/reset", map[string]any{}, sup.opt())
	e.req("PUT", "/admin/api/aliases/team/chat", map[string]any{"kind": "chat", "targets": []map[string]string{{"provider": "anthropic", "model": "claude-haiku-5-5"}}}, sup.opt())
	e.req("PUT", "/admin/api/aliases/team/chat", map[string]any{"kind": "chat", "description": "Team", "targets": []map[string]string{{"provider": "anthropic", "model": "claude-haiku-5-5"}}}, sup.opt())
	e.req("DELETE", "/admin/api/aliases/team/chat", nil, sup.opt())
	e.req("PUT", "/admin/api/prices/gpt-x", map[string]any{"provider": "openai", "input_usd": 1, "output_usd": 2}, sup.opt())
	e.req("PUT", "/admin/api/prices/gpt-x", map[string]any{"provider": "openai", "input_usd": 1.5, "output_usd": 2}, sup.opt())
	e.req("DELETE", "/admin/api/prices/gpt-x", nil, sup.opt())
	e.req("DELETE", "/admin/api/accounts/"+acct.ID, nil, sup.opt())
	e.req("POST", "/admin/api/portal-users", map[string]any{"email": "new@example.com", "role": "member", "password": goodPass}, sup.opt())
	e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": "new@example.com", "role": "admin", "active": false}, sup.opt())
	if c := details(t, lastAudit(t, e, "price.update"))["changes"].(map[string]any); len(c) != 1 || c["input_usd"].(map[string]any)["to"] != 1.5 || c["input_micros"] != nil {
		t.Fatalf("price.update changes = %v", c)
	}
	if c := details(t, lastAudit(t, e, "alias.update"))["changes"].(map[string]any); len(c) != 1 || c["description"] == nil {
		t.Fatalf("alias.update changes = %v", c)
	}
	ev = lastAudit(t, e, "portal_user.update")
	if c := details(t, ev)["changes"].(map[string]any); ev.ActorRole != "superadmin" || len(c) != 2 || !strings.Contains(ev.Summary, "role member → admin") ||
		!strings.Contains(ev.Summary, "access removed") {
		t.Fatalf("portal_user.update = %+v", ev)
	}
	for _, a := range []string{"account.test", "account.reset", "account.delete", "alias.create", "alias.delete", "price.create", "price.delete", "portal_user.add"} {
		lastAudit(t, e, a)
	}

	e.req("POST", "/admin/api/logout", nil, adm.opt())
	if ev := lastAudit(t, e, "auth.logout"); ev.ActorEmail != adminMail || ev.ActorRole != "admin" {
		t.Fatalf("auth.logout = %+v", ev)
	}

	dump := auditDump(t, e)
	for _, secret := range []string{created.Secret, approved.Secret, "very-secret-upstream-key", "another-secret", "very-secret-admin-key", sup.csrf, adm.csrf,
		sup.cookie.Value, adm.cookie.Value} {
		if secret == "" || strings.Contains(dump, secret) {
			t.Fatalf("secret %q in the audit log: %s", secret, dump)
		}
	}
}

// Sign-ins and refused sign-ins are audited; a forged callback is not.
func TestAuditSignIns(t *testing.T) {
	e := newOIDCEnv(t, nil)
	if w := e.login(nil, withHeader("User-Agent", "browser/1")); cookie(w, sessionCookie) == nil {
		t.Fatalf("login = %d %s", w.Code, w.Header().Get("Location"))
	}
	ev := lastAudit(t, e, "auth.login")
	if d := details(t, ev); ev.ActorEmail != superMail || ev.ActorRole != "superadmin" || ev.UserAgent != "browser/1" || d["role"] != "superadmin" ||
		d["method"] != "oidc" {
		t.Fatalf("auth.login = %+v", ev)
	}

	e.login(func(c map[string]any) { c["sub"] = subTwo })
	ev = lastAudit(t, e, "auth.denied")
	if d := details(t, ev); ev.ActorEmail != superMail || ev.ActorRole != "" || d["reason"] != "identity mismatch" || d["method"] != "oidc" ||
		ev.Summary != "Sign-in refused: identity mismatch" {
		t.Fatalf("auth.denied = %+v", ev)
	}
	e.login(func(c map[string]any) { c["email"] = "x@gmail.com" })
	if ev := lastAudit(t, e, "auth.denied"); ev.ActorEmail != "x@gmail.com" || details(t, ev)["reason"] != "no portal access" {
		t.Fatalf("auth.denied unknown email = %+v", ev)
	}
	n := len(auditRows(t, e))
	// A callback with a forged state never reached the IdP: logged, not audited.
	e.req("GET", "/admin/auth/callback?code=x&state=forged", nil, withCookie(&http.Cookie{Name: stateCookie, Value: "forged"}))
	e.req("GET", "/admin/auth/callback?code=x&state=a", nil, withCookie(&http.Cookie{Name: stateCookie, Value: "b"}))
	if got := len(auditRows(t, e)); got != n {
		t.Fatalf("forged callbacks wrote %d audit rows", got-n)
	}
	if dump := auditDump(t, e); strings.Contains(dump, "id_token") || strings.Contains(dump, secret) {
		t.Fatal("token material in the audit log")
	}
}

func TestAuditAPI(t *testing.T) {
	e := newEnv(t, nil)
	sup, adm := e.session(superMail), e.session(adminMail)
	for i := range 5 {
		e.req("POST", "/admin/api/apps", map[string]any{"name": "App " + string(rune('A'+i)), "default_model": "fast"}, adm.opt())
	}
	e.req("POST", "/admin/api/keys", map[string]any{"app_id": e.appID, "name": "k"}, sup.opt())

	type page struct {
		Events     []store.AuditEvent `json:"events"`
		HasMore    bool               `json:"has_more"`
		NextBefore int64              `json:"next_before"`
	}
	get := func(q url.Values, s sess) page {
		t.Helper()
		w := e.req("GET", "/admin/api/audit?"+q.Encode(), nil, s.opt())
		if w.Code != 200 {
			t.Fatalf("audit %s = %d %s", q.Encode(), w.Code, w.Body)
		}
		return decodeJSON[page](t, w)
	}
	all := get(url.Values{}, adm)
	if len(all.Events) != 6 || all.HasMore || all.Events[0].Action != "key.create" {
		t.Fatalf("audit = %+v", all)
	}
	p1 := get(url.Values{"limit": {"4"}}, sup)
	if len(p1.Events) != 4 || !p1.HasMore || p1.NextBefore != p1.Events[3].ID {
		t.Fatalf("page 1 = %+v", p1)
	}
	p2 := get(url.Values{"limit": {"4"}, "before": {itoa(p1.NextBefore)}}, sup)
	if len(p2.Events) != 2 || p2.HasMore || p2.Events[0].ID >= p1.NextBefore {
		t.Fatalf("page 2 = %+v", p2)
	}
	if p := get(url.Values{"actor": {"OPS@example.com"}}, adm); len(p.Events) != 5 {
		t.Fatalf("by actor = %d", len(p.Events))
	}
	if p := get(url.Values{"action": {"key."}}, adm); len(p.Events) != 1 || p.Events[0].ActorEmail != superMail {
		t.Fatalf("by action = %+v", p.Events)
	}
	if p := get(url.Values{"target_id": {all.Events[1].TargetID}}, adm); len(p.Events) != 1 {
		t.Fatalf("by target = %+v", p.Events)
	}
	for _, q := range []string{"before=x", "before=-1", "limit=0", "limit=201", "limit=x"} {
		wantErr(t, e.req("GET", "/admin/api/audit?"+q, nil, adm.opt()), 400, "invalid_filter", "")
	}
	wantErr(t, e.req("GET", "/admin/api/audit", nil), 401, "admin_login_required", "")
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }
