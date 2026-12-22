package portal

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
	"github.com/BhavsarDheeraj/sluice/web"
)

func TestStaticAssets(t *testing.T) {
	e := newEnv(t, nil)
	if w := e.req("GET", "/", nil); w.Code != http.StatusFound || w.Header().Get("Location") != "/platform" {
		t.Fatalf("/ = %d %q", w.Code, w.Header().Get("Location"))
	}
	for _, tc := range []struct{ path, file, ctype string }{
		{"/platform", "index.html", "text/html; charset=utf-8"},
		{"/platform/", "index.html", "text/html; charset=utf-8"},
		{"/platform/app.js", "app.js", "text/javascript; charset=utf-8"},
		{"/platform/style.css", "style.css", "text/css; charset=utf-8"},
		{"/platform/docs.md", "docs.md", "text/markdown; charset=utf-8"},
		{"/platform/icon.svg", "icon.svg", "image/svg+xml"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			want, _ := fs.ReadFile(web.FS, tc.file)
			w := e.req("GET", tc.path, nil)
			h := w.Header()
			if w.Code != 200 || w.Body.String() != string(want) || h.Get("Content-Type") != tc.ctype {
				t.Fatalf("%d %q len %d", w.Code, h.Get("Content-Type"), w.Body.Len())
			}
			if h.Get("Content-Security-Policy") != csp || h.Get("X-Frame-Options") != "DENY" ||
				h.Get("Referrer-Policy") != "no-referrer" || h.Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("security headers %v", h)
			}
			if tc.file == "index.html" {
				if h.Get("Cache-Control") != "no-store" || h.Get("ETag") != "" {
					t.Fatalf("page caching %v", h)
				}
				return
			}
			etag := h.Get("ETag")
			if h.Get("Cache-Control") != "no-cache" || !strings.HasPrefix(etag, `"`) {
				t.Fatalf("asset caching %v", h)
			}
			if w := e.req("GET", tc.path, nil, withHeader("If-None-Match", `"other", `+etag)); w.Code != http.StatusNotModified || w.Body.Len() != 0 {
				t.Fatalf("conditional = %d", w.Code)
			}
			if w := e.req("HEAD", tc.path, nil); w.Code != 200 {
				t.Fatalf("HEAD = %d", w.Code)
			}
		})
	}
	if w := e.req("GET", "/platform/secret.go", nil); w.Code != http.StatusNotFound {
		t.Fatalf("unknown asset = %d", w.Code)
	}
	wantErr(t, e.req("GET", "/platform", nil, withHost("evil.test")), http.StatusMisdirectedRequest, "misdirected_request", "")
	wantErr(t, e.req("GET", "/admin/api/state", nil, withHost("evil.test")), http.StatusMisdirectedRequest, "misdirected_request", "")
}

func TestAdminGuards(t *testing.T) {
	e := newEnv(t, nil)
	s := e.session(superMail)
	cases := []struct {
		name   string
		method string
		opts   []reqOpt
		status int
		code   string
	}{
		{"no cookie", "GET", nil, 401, "admin_login_required"},
		{"unknown cookie", "GET", []reqOpt{withCookie(&http.Cookie{Name: sessionCookie, Value: "nope"})}, 401, "admin_login_required"},
		{"foreign origin", "GET", []reqOpt{s.opt(), withHeader("Origin", "https://evil.test")}, 403, "invalid_origin"},
		{"null origin", "GET", []reqOpt{s.opt(), withHeader("Origin", "null")}, 403, "invalid_origin"},
		{"cross-site fetch", "GET", []reqOpt{s.opt(), withHeader("Sec-Fetch-Site", "cross-site")}, 403, "invalid_origin"},
		{"origin checked before session", "GET", []reqOpt{withHeader("Origin", "https://evil.test")}, 403, "invalid_origin"},
		{"same origin", "GET", []reqOpt{s.opt(), withHeader("Origin", portalURL), withHeader("Sec-Fetch-Site", "same-origin")}, 200, ""},
		{"post without csrf", "POST", []reqOpt{withCookie(s.cookie)}, 403, "csrf_required"},
		{"post wrong csrf", "POST", []reqOpt{withCookie(s.cookie), withHeader("X-CSRF-Token", s.csrf+"x")}, 403, "csrf_required"},
		{"post csrf without session", "POST", []reqOpt{withHeader("X-CSRF-Token", s.csrf)}, 401, "admin_login_required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path, body := "/admin/api/state", any(nil)
			if tc.method == "POST" {
				path, body = "/admin/api/apps", map[string]any{"name": "x", "default_model": "balanced"}
			}
			w := e.req(tc.method, path, body, tc.opts...)
			if tc.code == "" {
				if w.Code != tc.status {
					t.Fatalf("status = %d: %s", w.Code, w.Body)
				}
				return
			}
			wantErr(t, w, tc.status, tc.code, "")
		})
	}
	// A configured public origin is accepted.
	vars := map[string]string{}
	vars["SLUICE_PUBLIC_URL"] = "https://sluice.example.com"
	e2 := newEnv(t, vars)
	s2 := e2.session(superMail)
	if w := e2.req("GET", "/admin/api/state", nil, s2.opt(), withHost("sluice.example.com"), withHeader("Origin", "https://sluice.example.com")); w.Code != 200 {
		t.Fatalf("public origin = %d %s", w.Code, w.Body)
	} else if base := decodeJSON[map[string]any](t, w)["gatewayBaseUrl"]; base != "https://sluice.example.com/v1" {
		t.Fatalf("gatewayBaseUrl = %v", base)
	}
	// Unknown admin routes need a session, then 404.
	wantErr(t, e.req("GET", "/admin/api/nope", nil), 401, "admin_login_required", "")
	wantErr(t, e.req("GET", "/admin/api/nope", nil, s.opt()), 404, "not_found", "")
	wantErr(t, e.req("GET", "/admin/api/apps", nil, s.opt()), 404, "not_found", "")
}

func TestLogoutAndDisabledSession(t *testing.T) {
	e := newEnv(t, nil)
	s := e.session(superMail)
	w := e.req("POST", "/admin/api/logout", nil, s.opt())
	if w.Code != 200 || decodeJSON[map[string]bool](t, w)["ok"] != true {
		t.Fatalf("logout = %d %s", w.Code, w.Body)
	}
	if c := cookie(w, sessionCookie); c == nil || c.MaxAge >= 0 || c.Path != "/admin" {
		t.Fatalf("logout cookie = %+v", c)
	}
	wantErr(t, e.req("GET", "/admin/api/state", nil, s.opt()), 401, "admin_login_required", "")

	sup, adm := e.session(superMail), e.session(adminMail)
	if w := e.req("GET", "/admin/api/state", nil, adm.opt()); w.Code != 200 {
		t.Fatalf("admin state = %d", w.Code)
	}
	if w := e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": adminMail, "active": false}, sup.opt()); w.Code != 200 {
		t.Fatalf("disable = %d %s", w.Code, w.Body)
	}
	wantErr(t, e.req("GET", "/admin/api/state", nil, adm.opt()), 401, "admin_login_required", "")
}

// The owner is a stored role: when somebody else becomes the superadmin, the
// former owner's live session is an admin's from the next request on.
func TestFormerSuperadminIsAdmin(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	s := e.session(superMail)
	if w := e.req("POST", "/admin/api/portal-users", map[string]any{"email": "x@example.com", "password": goodPass}, s.opt()); w.Code != 201 {
		t.Fatalf("owner add = %d %s", w.Code, w.Body)
	}
	if err := e.st.UpsertSuperadmin(ctx, "next@example.com"); err != nil {
		t.Fatal(err)
	}
	st := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/state", nil, s.opt()))
	if st["portalUser"].(map[string]any)["role"] != "admin" || len(st["portalUsers"].([]any)) != 3 {
		t.Fatalf("former owner state = %v", st["portalUser"])
	}
	wantErr(t, e.req("POST", "/admin/api/portal-users", map[string]any{"email": "y@example.com", "password": goodPass}, s.opt()), 403, "superadmin_required", "")
}

func TestBodyValidation(t *testing.T) {
	e := newEnv(t, nil)
	s := e.session(superMail)
	cases := []struct {
		name, body, ctype string
		status            int
		code, param       string
	}{
		{"text/plain", `{"name":"x"}`, "text/plain", 415, "invalid_content_type", ""},
		{"no content type", `{"name":"x"}`, "", 415, "invalid_content_type", ""},
		{"charset ok", `{"name":"A","default_model":"balanced"}`, "application/json; charset=utf-8", 201, "", ""},
		{"too large", `{"name":"` + strings.Repeat("a", maxBody) + `"}`, "application/json", 413, "request_too_large", ""},
		{"array", `[]`, "application/json", 400, "invalid_json", ""},
		{"empty", ``, "application/json", 400, "invalid_json", ""},
		{"broken", `{"name":`, "application/json", 400, "invalid_json", ""},
		{"trailing", `{"name":"a"} {}`, "application/json", 400, "invalid_json", ""},
		{"wrong type", `{"name":5}`, "application/json", 400, "invalid_request", "name"},
		{"wrong budget type", `{"name":"a","monthly_budget_usd":"5"}`, "application/json", 400, "invalid_request", "monthly_budget_usd"},
		{"fractional rpm", `{"name":"a","default_model":"balanced","rpm_limit":1.5}`, "application/json", 400, "invalid_request", "rpm_limit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := e.req("POST", "/admin/api/apps", tc.body, s.opt(), withHeader("Content-Type", tc.ctype))
			if tc.code == "" {
				if w.Code != tc.status {
					t.Fatalf("status %d: %s", w.Code, w.Body)
				}
				return
			}
			wantErr(t, w, tc.status, tc.code, tc.param)
		})
	}
}

func TestUSDConversion(t *testing.T) {
	for _, tc := range []struct {
		usd  float64
		want int64
		bad  bool
	}{
		{0, 0, false}, {1, 1_000_000, false}, {0.125, 125_000, false}, {2.5, 2_500_000, false}, {0.01, 10_000, false},
		{0.000001, 1, false}, {0.0000004, 0, false}, {0.0000006, 1, false}, {12.345678, 12_345_678, false},
		{1e9, 1e15, false}, {-0.01, 0, true}, {1e9 + 1, 0, true},
	} {
		got, err := usdToMicros("x", tc.usd)
		if (err != nil) != tc.bad || got != tc.want {
			t.Errorf("usdToMicros(%v) = %d, %v", tc.usd, got, err)
		}
	}
	for m, want := range map[int64]float64{0: 0, 1: 0.000001, 125_000: 0.125, 12_500_000: 12.5} {
		if usd(m) != want {
			t.Errorf("usd(%d) = %v", m, usd(m))
		}
	}
	if usdPtr(nil) != nil {
		t.Error("usdPtr(nil) != nil")
	}
}

func TestApps(t *testing.T) {
	e := newEnv(t, nil)
	s := e.session(adminMail)
	w := e.req("POST", "/admin/api/apps", map[string]any{"name": "Search", "description": "d", "default_model": "fast",
		"allowed_models": []string{"fast", "openai/*"}, "monthly_budget_usd": 12.5, "rpm_limit": 60}, s.opt())
	if w.Code != 201 {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	a := decodeJSON[map[string]any](t, w)
	if a["monthly_budget_usd"] != 12.5 || a["monthly_budget_micros"] != 12_500_000.0 || a["rpm_limit"] != 60.0 || a["active"] != true {
		t.Fatalf("created app = %v", a)
	}
	id := a["id"].(string)
	patch := func(body map[string]any) map[string]any {
		w := e.req("PATCH", "/admin/api/apps/"+id, body, s.opt())
		if w.Code != 200 {
			t.Fatalf("patch %v = %d %s", body, w.Code, w.Body)
		}
		return decodeJSON[map[string]any](t, w)
	}
	if a := patch(map[string]any{"name": "Search v2"}); a["monthly_budget_usd"] != 12.5 || a["rpm_limit"] != 60.0 || a["name"] != "Search v2" {
		t.Fatalf("absent fields changed: %v", a)
	}
	if a := patch(map[string]any{"monthly_budget_usd": nil, "rpm_limit": nil, "active": false}); a["monthly_budget_usd"] != nil || a["rpm_limit"] != nil || a["active"] != false {
		t.Fatalf("null did not clear: %v", a)
	}
	if a := patch(map[string]any{"allowed_models": nil}); len(a["allowed_models"].([]any)) != 0 {
		t.Fatalf("allowed_models null = %v", a["allowed_models"])
	}
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   map[string]any
		status int
		param  string
	}{
		{"negative budget", "POST", "/admin/api/apps", map[string]any{"name": "x", "default_model": "fast", "monthly_budget_usd": -1}, 400, "monthly_budget_usd"},
		{"huge budget", "PATCH", "/admin/api/apps/" + id, map[string]any{"monthly_budget_usd": 2e9}, 400, "monthly_budget_usd"},
		{"rpm zero", "PATCH", "/admin/api/apps/" + id, map[string]any{"rpm_limit": 0}, 400, "rpm_limit"},
		{"unknown default model", "POST", "/admin/api/apps", map[string]any{"name": "x", "default_model": "nope"}, 400, "default_model"},
		{"embedding default", "POST", "/admin/api/apps", map[string]any{"name": "x", "default_model": "embed"}, 400, "default_model"},
		{"unknown allowed model", "POST", "/admin/api/apps", map[string]any{"name": "x", "default_model": "fast", "allowed_models": []string{"gpt"}}, 400, "allowed_models"},
		{"empty name", "POST", "/admin/api/apps", map[string]any{"name": " ", "default_model": "fast"}, 400, "name"},
		{"unknown app", "PATCH", "/admin/api/apps/app_nope", map[string]any{"name": "x"}, 404, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := e.req(tc.method, tc.path, tc.body, s.opt())
			code := "invalid_request"
			if tc.status == 404 {
				code = "not_found"
			}
			wantErr(t, w, tc.status, code, tc.param)
		})
	}
}

func TestUsersAndKeys(t *testing.T) {
	e := newEnv(t, nil)
	s := e.session(adminMail)
	w := e.req("POST", "/admin/api/users", map[string]any{"app_id": e.appID, "name": "Ann", "external_id": "u-1",
		"email": "ann@example.com", "monthly_budget_usd": 0.5}, s.opt())
	if w.Code != 201 {
		t.Fatalf("create user = %d %s", w.Code, w.Body)
	}
	u := decodeJSON[map[string]any](t, w)
	if u["monthly_budget_usd"] != 0.5 || u["monthly_budget_micros"] != 500_000.0 {
		t.Fatalf("user = %v", u)
	}
	uid := u["id"].(string)
	wantErr(t, e.req("POST", "/admin/api/users", map[string]any{"app_id": e.appID, "name": "B", "external_id": "u-1"}, s.opt()), 409, "conflict", "external_id")
	wantErr(t, e.req("POST", "/admin/api/users", map[string]any{"app_id": "app_nope", "name": "B", "external_id": "u-2"}, s.opt()), 404, "not_found", "")
	wantErr(t, e.req("PATCH", "/admin/api/users/"+uid, map[string]any{"app_id": "other"}, s.opt()), 400, "invalid_request", "app_id")
	if w := e.req("PATCH", "/admin/api/users/"+uid, map[string]any{"monthly_budget_usd": nil, "active": false}, s.opt()); w.Code != 200 ||
		decodeJSON[map[string]any](t, w)["monthly_budget_usd"] != nil {
		t.Fatalf("patch user = %d %s", w.Code, w.Body)
	}
	e.req("PATCH", "/admin/api/users/"+uid, map[string]any{"active": true}, s.opt())

	// Keys: create with limits; the secret is returned once.
	w = e.req("POST", "/admin/api/keys", map[string]any{"app_id": e.appID, "user_id": uid, "name": "ci",
		"monthly_budget_usd": 3, "rpm_limit": 10, "allowed_models": []string{"fast"}}, s.opt())
	if w.Code != 201 {
		t.Fatalf("create key = %d %s", w.Code, w.Body)
	}
	kr := decodeJSON[struct {
		Key    map[string]any `json:"key"`
		Secret string         `json:"secret"`
	}](t, w)
	if !strings.HasPrefix(kr.Secret, "gw_") || kr.Key["prefix"] != kr.Secret[:10] || kr.Key["monthly_budget_usd"] != 3.0 ||
		kr.Key["rpm_limit"] != 10.0 || kr.Key["user_id"] != uid || len(kr.Key["allowed_models"].([]any)) != 1 {
		t.Fatalf("key = %+v", kr)
	}
	if strings.Contains(w.Body.String(), "hash") {
		t.Fatal("key hash leaked")
	}
	if id, _ := e.st.AuthenticateKey(context.Background(), kr.Secret); id == nil || id.Key.ID != kr.Key["id"] {
		t.Fatal("issued secret does not authenticate")
	}
	kid := kr.Key["id"].(string)
	w = e.req("POST", "/admin/api/keys", map[string]any{"app_id": e.appID, "user_id": "", "name": "svc",
		"monthly_budget_usd": nil, "rpm_limit": nil, "allowed_models": nil}, s.opt())
	if k := decodeJSON[struct{ Key map[string]any }](t, w).Key; w.Code != 201 || k["user_id"] != nil || k["allowed_models"] != nil || k["monthly_budget_usd"] != nil {
		t.Fatalf("service key = %d %s", w.Code, w.Body)
	}
	patchKey := func(body map[string]any) map[string]any {
		w := e.req("PATCH", "/admin/api/keys/"+kid, body, s.opt())
		if w.Code != 200 {
			t.Fatalf("patch key %v = %d %s", body, w.Code, w.Body)
		}
		return decodeJSON[map[string]any](t, w)
	}
	if k := patchKey(map[string]any{"name": "ci-2"}); k["monthly_budget_usd"] != 3.0 || k["rpm_limit"] != 10.0 || k["allowed_models"] == nil {
		t.Fatalf("absent limits changed: %v", k)
	}
	if k := patchKey(map[string]any{"monthly_budget_usd": 0.25, "rpm_limit": nil, "allowed_models": nil}); k["monthly_budget_micros"] != 250_000.0 ||
		k["rpm_limit"] != nil || k["allowed_models"] != nil {
		t.Fatalf("limits not applied: %v", k)
	}
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   map[string]any
		status int
		code   string
		param  string
	}{
		{"key unknown app", "POST", "/admin/api/keys", map[string]any{"app_id": "app_nope", "name": "x"}, 404, "not_found", ""},
		{"key missing name", "POST", "/admin/api/keys", map[string]any{"app_id": e.appID}, 400, "invalid_request", "name"},
		{"key foreign user", "POST", "/admin/api/keys", map[string]any{"app_id": e.appID, "user_id": "usr_nope", "name": "x"}, 400, "invalid_request", "user_id"},
		{"key negative budget", "POST", "/admin/api/keys", map[string]any{"app_id": e.appID, "name": "x", "monthly_budget_usd": -2}, 400, "invalid_request", "monthly_budget_usd"},
		{"key bad rpm", "POST", "/admin/api/keys", map[string]any{"app_id": e.appID, "name": "x", "rpm_limit": 0}, 400, "invalid_request", "rpm_limit"},
		{"key bad model", "PATCH", "/admin/api/keys/" + kid, map[string]any{"allowed_models": []string{"nope"}}, 400, "invalid_request", "allowed_models"},
		{"key move app", "PATCH", "/admin/api/keys/" + kid, map[string]any{"app_id": "x"}, 400, "invalid_request", "app_id"},
		{"key unknown", "PATCH", "/admin/api/keys/key_nope", map[string]any{"name": "x"}, 404, "not_found", ""},
		{"revoke unknown", "DELETE", "/admin/api/keys/key_nope", nil, 404, "not_found", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body any
			if tc.body != nil {
				body = tc.body
			}
			wantErr(t, e.req(tc.method, tc.path, body, s.opt()), tc.status, tc.code, tc.param)
		})
	}
	if w := e.req("DELETE", "/admin/api/keys/"+kid, nil, s.opt()); w.Code != 200 {
		t.Fatalf("revoke = %d %s", w.Code, w.Body)
	}
	if id, _ := e.st.AuthenticateKey(context.Background(), kr.Secret); id != nil {
		t.Fatal("revoked key still authenticates")
	}
}

func TestAccounts(t *testing.T) {
	e := newEnv(t, nil)
	s := e.session(superMail)
	const apiKey = "sk-ant-api03-supersecretvalue"
	w := e.req("POST", "/admin/api/accounts", map[string]any{"provider": "anthropic", "name": "prod", "api_key": apiKey,
		"priority": 5, "monthly_budget_usd": 100}, s.opt())
	if w.Code != 201 || strings.Contains(w.Body.String(), apiKey) {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	a := decodeJSON[map[string]any](t, w)
	id := a["id"].(string)
	if a["has_key"] != true || a["priority"] != 5.0 || a["monthly_budget_usd"] != 100.0 || a["base_url"] != store.OfficialBaseURL["anthropic"] ||
		a["month_spend_usd"] != 0.0 || a["managed"] != "db" {
		t.Fatalf("account = %v", a)
	}
	if sec, _ := e.st.GetAccountSecret(context.Background(), id); sec.APIKey != apiKey {
		t.Fatal("key not stored")
	}
	if err := e.st.RecordUsage(context.Background(), store.UsageEvent{ID: "req1", AppID: e.appID, Model: "best",
		Provider: "anthropic", UpstreamModel: "claude-opus-5-5", AccountID: id, Status: 200, StartedAt: e.st2now(), CostMicros: ptr[int64](1_500_000)}); err != nil {
		t.Fatal(err)
	}
	e.health.health = []AccountHealth{{ID: id, Provider: "anthropic", Status: "cooldown", CooldownUntil: 123, ConsecutiveFailures: 2,
		TokensRemaining: -1, RequestsRemaining: 7}}

	st := e.req("GET", "/admin/api/state", nil, s.opt())
	if strings.Contains(st.Body.String(), apiKey) || strings.Contains(st.Body.String(), "api_key_encrypted") {
		t.Fatal("state leaks the account secret")
	}
	accts := decodeJSON[struct{ Accounts []map[string]any }](t, st).Accounts
	if len(accts) != 1 || accts[0]["month_spend_usd"] != 1.5 || accts[0]["month_spend_micros"] != 1_500_000.0 {
		t.Fatalf("accounts = %v", accts)
	}
	if h := accts[0]["health"].(map[string]any); h["cooldown_until"] != 123.0 || h["consecutive_failures"] != 2.0 || h["requests_remaining"] != 7.0 {
		t.Fatalf("health = %v", h)
	}

	// PATCH: blank api_key keeps the key, null budget clears it.
	w = e.req("PATCH", "/admin/api/accounts/"+id, map[string]any{"api_key": "", "monthly_budget_usd": nil, "enabled": false, "base_url": ""}, s.opt())
	if w.Code != 200 || decodeJSON[map[string]any](t, w)["monthly_budget_usd"] != nil {
		t.Fatalf("patch = %d %s", w.Code, w.Body)
	}
	if sec, _ := e.st.GetAccountSecret(context.Background(), id); sec.APIKey != apiKey {
		t.Fatal("blank api_key replaced the key")
	}

	// Env-managed rows: only priority/enabled/budget; delete refused.
	if err := e.st.SyncEnvAccounts(context.Background(), "openai", "", []string{"sk-env"}); err != nil {
		t.Fatal(err)
	}
	if w := e.req("PATCH", "/admin/api/accounts/env_openai_1", map[string]any{"priority": 1, "monthly_budget_usd": 2}, s.opt()); w.Code != 200 {
		t.Fatalf("env patch = %d %s", w.Code, w.Body)
	}

	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   any
		status int
		code   string
		param  string
	}{
		{"bad provider", "POST", "/admin/api/accounts", map[string]any{"provider": "google", "name": "x", "api_key": "k"}, 400, "invalid_request", "provider"},
		{"missing key", "POST", "/admin/api/accounts", map[string]any{"provider": "openai", "name": "x"}, 400, "invalid_request", "api_key"},
		{"http base url", "POST", "/admin/api/accounts", map[string]any{"provider": "openai", "name": "x", "api_key": "k", "base_url": "http://evil.test"}, 400, "invalid_request", "base_url"},
		{"negative budget", "POST", "/admin/api/accounts", map[string]any{"provider": "openai", "name": "x", "api_key": "k", "monthly_budget_usd": -5}, 400, "invalid_request", "monthly_budget_usd"},
		{"bad priority", "PATCH", "/admin/api/accounts/" + id, map[string]any{"priority": -1}, 400, "invalid_request", "priority"},
		{"change provider", "PATCH", "/admin/api/accounts/" + id, map[string]any{"provider": "openai"}, 400, "invalid_request", "provider"},
		{"env base url", "PATCH", "/admin/api/accounts/env_openai_1", map[string]any{"base_url": "https://example.com"}, 400, "invalid_request", ""},
		{"env api key", "PATCH", "/admin/api/accounts/env_openai_1", map[string]any{"api_key": "sk-new"}, 400, "invalid_request", ""},
		{"negative credit", "PATCH", "/admin/api/accounts/" + id, map[string]any{"credit_usd": -1}, 400, "invalid_request", "credit_usd"},
		{"env delete", "DELETE", "/admin/api/accounts/env_openai_1", nil, 400, "invalid_request", ""},
		{"unknown patch", "PATCH", "/admin/api/accounts/acct_nope", map[string]any{"priority": 1}, 404, "not_found", ""},
		{"unknown delete", "DELETE", "/admin/api/accounts/acct_nope", nil, 404, "not_found", ""},
		{"unknown test", "POST", "/admin/api/accounts/acct_nope/test", map[string]any{}, 404, "not_found", ""},
		{"unknown reset", "POST", "/admin/api/accounts/acct_nope/reset", map[string]any{}, 404, "not_found", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantErr(t, e.req(tc.method, tc.path, tc.body, s.opt()), tc.status, tc.code, tc.param)
		})
	}

	// Credit: entered balance, counted down by tracked spend; env accounts can be renamed.
	if r := decodeJSON[map[string]any](t, e.req("PATCH", "/admin/api/accounts/"+id, map[string]any{"credit_usd": 12.5}, s.opt())); r["credit_usd"] != 12.5 || r["credit_remaining_usd"] != 12.5 || r["credit_spent_usd"] != 0.0 {
		t.Fatalf("credit = %v", r)
	}
	if r := decodeJSON[map[string]any](t, e.req("PATCH", "/admin/api/accounts/env_openai_1", map[string]any{"name": "OpenAI main"}, s.opt())); r["name"] != "OpenAI main" {
		t.Fatalf("env rename = %v", r)
	}

	// Test: success and an upstream failure.
	e.health.ok, e.health.latency = true, 42
	if r := decodeJSON[map[string]any](t, e.req("POST", "/admin/api/accounts/"+id+"/test", map[string]any{}, s.opt())); r["ok"] != true || r["latency_ms"] != 42.0 || r["error"] != nil {
		t.Fatalf("test ok = %v", r)
	}
	e.health.ok, e.health.err = false, &core.UpstreamError{Kind: core.ErrAuth, Status: 401, Type: "authentication_error", Code: "upstream_authentication_error", Message: "invalid x-api-key"}
	r := decodeJSON[map[string]any](t, e.req("POST", "/admin/api/accounts/"+id+"/test", map[string]any{}, s.opt()))
	if ev := r["error"].(map[string]any); r["ok"] != false || ev["message"] != "invalid x-api-key" || ev["code"] != "upstream_authentication_error" {
		t.Fatalf("test failure = %v", r)
	}
	e.health.err = errors.New("dial tcp: timeout")
	if r := decodeJSON[map[string]any](t, e.req("POST", "/admin/api/accounts/"+id+"/test", map[string]any{}, s.opt())); r["error"].(map[string]any)["message"] != "dial tcp: timeout" {
		t.Fatalf("test plain error = %v", r)
	}

	// Reset clears a persisted status and the router cooldown.
	until := int64(9_999_999_999_999)
	e.st.SetAccountStatus(context.Background(), id, store.StatusExhausted, "credit balance is too low", &until, "credit")
	w = e.req("POST", "/admin/api/accounts/"+id+"/reset", map[string]any{}, s.opt())
	if a := decodeJSON[map[string]any](t, w); w.Code != 200 || a["status"] != "ok" || a["status_reason"] != "" || a["status_until"] != nil {
		t.Fatalf("reset = %d %v", w.Code, a)
	}
	if len(e.health.resets) != 1 || e.health.resets[0] != id {
		t.Fatalf("router resets = %v", e.health.resets)
	}
	// Resetting an env row that was removed from the env keeps it disabled.
	e.st.SyncEnvAccounts(context.Background(), "openai", "", nil)
	e.req("POST", "/admin/api/accounts/env_openai_1/reset", map[string]any{}, s.opt())
	if a, _ := e.st.GetAccount(context.Background(), "env_openai_1"); a.Enabled || a.StatusReason == "" {
		t.Fatalf("env row after reset = %+v", a)
	}

	if w := e.req("DELETE", "/admin/api/accounts/"+id, nil, s.opt()); w.Code != 200 {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
}

func TestAccountsWithoutHealth(t *testing.T) {
	e := newEnv(t, nil)
	e.p.health = nil
	s := e.session(superMail)
	a := decodeJSON[map[string]any](t, e.req("POST", "/admin/api/accounts", map[string]any{"provider": "openai", "name": "o", "api_key": "sk-x"}, s.opt()))
	if a["health"] != nil {
		t.Fatalf("health without a source = %v", a["health"])
	}
	wantErr(t, e.req("POST", "/admin/api/accounts/"+a["id"].(string)+"/test", map[string]any{}, s.opt()), 503, "test_unavailable", "")
	if w := e.req("POST", "/admin/api/accounts/"+a["id"].(string)+"/reset", map[string]any{}, s.opt()); w.Code != 200 {
		t.Fatalf("reset without health = %d", w.Code)
	}
}

func TestAliasesAndPrices(t *testing.T) {
	e := newEnv(t, nil)
	s := e.session(superMail)
	targets := []map[string]string{{"provider": "anthropic", "model": "claude-sonnet-5-5"}, {"provider": "openai", "model": "gpt-6.1-terra"}}
	w := e.req("PUT", "/admin/api/aliases/team%2Fchat", map[string]any{"description": "d", "kind": "chat", "targets": targets}, s.opt())
	if w.Code != 200 {
		t.Fatalf("put alias = %d %s", w.Code, w.Body)
	}
	if a, ok := e.st.AliasFor("team/chat"); !ok || len(a.Targets) != 2 || a.Targets[0].Provider != "anthropic" || a.Builtin {
		t.Fatalf("alias = %+v %v", a, ok)
	}
	// A builtin alias can be edited and stays builtin.
	if w := e.req("PUT", "/admin/api/aliases/fast", map[string]any{"kind": "chat", "targets": targets[:1]}, s.opt()); w.Code != 200 ||
		decodeJSON[map[string]any](t, w)["builtin"] != true {
		t.Fatalf("builtin edit = %d %s", w.Code, w.Body)
	}
	for _, tc := range []struct {
		name   string
		method string
		path   string
		body   any
		status int
		code   string
		param  string
	}{
		{"bad kind", "PUT", "/admin/api/aliases/x", map[string]any{"kind": "image", "targets": targets}, 400, "invalid_request", "kind"},
		{"no targets", "PUT", "/admin/api/aliases/x", map[string]any{"kind": "chat"}, 400, "invalid_request", "targets"},
		{"bad target provider", "PUT", "/admin/api/aliases/x", map[string]any{"kind": "chat", "targets": []map[string]string{{"provider": "google", "model": "m"}}}, 400, "invalid_request", "targets"},
		{"reserved alias", "PUT", "/admin/api/aliases/default", map[string]any{"kind": "chat", "targets": targets}, 400, "invalid_request", "alias"},
		{"direct ref alias", "PUT", "/admin/api/aliases/openai%2Fgpt", map[string]any{"kind": "chat", "targets": targets}, 400, "invalid_request", "alias"},
		{"targets wrong type", "PUT", "/admin/api/aliases/x", `{"kind":"chat","targets":"best"}`, 400, "invalid_request", "targets"},
		{"delete used alias", "DELETE", "/admin/api/aliases/balanced", nil, 409, "conflict", "alias"},
		{"delete unknown alias", "DELETE", "/admin/api/aliases/nope", nil, 404, "not_found", ""},
		{"price bad provider", "PUT", "/admin/api/prices/m-1", map[string]any{"provider": "x", "input_usd": 1}, 400, "invalid_request", "provider"},
		{"price negative", "PUT", "/admin/api/prices/m-1", map[string]any{"provider": "openai", "input_usd": -1}, 400, "invalid_request", "input_usd"},
		{"price huge", "PUT", "/admin/api/prices/m-1", map[string]any{"provider": "openai", "output_usd": 1e10}, 400, "invalid_request", "output_usd"},
		{"price over store cap", "PUT", "/admin/api/prices/m-1", map[string]any{"provider": "openai", "output_usd": 1001}, 400, "invalid_request", "price"},
		{"price long negative", "PUT", "/admin/api/prices/m-1", map[string]any{"provider": "openai", "long_threshold": 10, "long_input_usd": -1}, 400, "invalid_request", "long_input_usd"},
		{"price bad threshold", "PUT", "/admin/api/prices/m-1", map[string]any{"provider": "openai", "long_threshold": 0}, 400, "invalid_request", "long_threshold"},
		{"price string", "PUT", "/admin/api/prices/m-1", `{"provider":"openai","input_usd":"1"}`, 400, "invalid_request", "input_usd"},
		{"delete unknown price", "DELETE", "/admin/api/prices/nope", nil, 404, "not_found", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantErr(t, e.req(tc.method, tc.path, tc.body, s.opt()), tc.status, tc.code, tc.param)
		})
	}
	if w := e.req("DELETE", "/admin/api/aliases/team%2Fchat", nil, s.opt()); w.Code != 200 {
		t.Fatalf("delete alias = %d %s", w.Code, w.Body)
	}
	if _, ok := e.st.AliasFor("team/chat"); ok {
		t.Fatal("alias not deleted")
	}

	w = e.req("PUT", "/admin/api/prices/gpt-7-test", map[string]any{"provider": "openai", "input_usd": 0.125, "output_usd": 2.5,
		"cache_read_usd": 0.01, "cache_write_usd": 0.000001, "long_threshold": 272000, "long_input_usd": 0.25, "long_output_usd": nil,
		"long_cache_read_usd": 0.02, "long_cache_write_usd": 5}, s.opt())
	if w.Code != 200 {
		t.Fatalf("put price = %d %s", w.Code, w.Body)
	}
	p, ok := e.st.PriceFor("gpt-7-test")
	if !ok || p.InputMicros != 125_000 || p.OutputMicros != 2_500_000 || p.CacheReadMicros != 10_000 || p.CacheWriteMicros != 1 ||
		*p.LongThreshold != 272000 || *p.LongInputMicros != 250_000 || p.LongOutputMicros != nil || *p.LongCacheReadMicros != 20_000 ||
		*p.LongCacheWriteMicros != 5_000_000 {
		t.Fatalf("price = %+v", p)
	}
	v := decodeJSON[map[string]any](t, w)
	if v["input_usd"] != 0.125 || v["output_usd"] != 2.5 || v["cache_write_usd"] != 0.000001 || v["long_input_usd"] != 0.25 ||
		v["long_output_usd"] != nil || v["long_cache_write_usd"] != 5.0 || v["input_micros"] != 125_000.0 {
		t.Fatalf("price view = %v", v)
	}
	// Seeded prices come back as USD per 1M tokens in state.
	prices := decodeJSON[struct{ Prices []map[string]any }](t, e.req("GET", "/admin/api/state", nil, s.opt())).Prices
	if len(prices) == 0 {
		t.Fatal("no prices in state")
	}
	for _, pr := range prices {
		if pr["model"] == "claude-haiku-5-5" && (pr["input_usd"] != 0.1 || pr["cache_write_usd"] != 0.125 || pr["long_output_usd"] != 2.5) {
			t.Fatalf("haiku price = %v", pr)
		}
	}
	if w := e.req("DELETE", "/admin/api/prices/gpt-7-test", nil, s.opt()); w.Code != 200 {
		t.Fatalf("delete price = %d", w.Code)
	}
	if _, ok := e.st.PriceFor("gpt-7-test"); ok {
		t.Fatal("price not deleted")
	}
}

func TestPortalUsers(t *testing.T) {
	e := newEnv(t, nil)
	sup, adm := e.session(superMail), e.session(adminMail)
	wantErr(t, e.req("POST", "/admin/api/portal-users", map[string]any{"email": "new@example.com"}, adm.opt()), 403, "superadmin_required", "")
	wantErr(t, e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": adminMail, "active": false}, adm.opt()), 403, "superadmin_required", "")

	w := e.req("POST", "/admin/api/portal-users", map[string]any{"email": " New@Example.com ", "password": goodPass}, sup.opt())
	if u := decodeJSON[map[string]any](t, w); w.Code != 201 || u["email"] != "new@example.com" || u["role"] != "admin" || u["active"] != true ||
		u["has_password"] != true || strings.Contains(w.Body.String(), "pbkdf2") {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	// Any valid email can be added: there is no domain rule.
	if w := e.req("POST", "/admin/api/portal-users", map[string]any{"email": "a@gmail.com", "role": "member", "password": goodPass}, sup.opt()); w.Code != 201 {
		t.Fatalf("add from another domain = %d %s", w.Code, w.Body)
	}
	for _, tc := range []struct {
		name   string
		method string
		body   any
		status int
		code   string
		param  string
	}{
		{"no local part", "POST", map[string]any{"email": "@example.com", "password": goodPass}, 400, "invalid_request", "email"},
		{"no domain dot", "POST", map[string]any{"email": "a@localhost", "password": goodPass}, 400, "invalid_request", "email"},
		{"missing email", "POST", map[string]any{"password": goodPass}, 400, "invalid_request", "email"},
		{"superadmin", "POST", map[string]any{"email": "BOSS@example.com", "password": goodPass}, 400, "invalid_request", "email"},
		{"no password without single sign-on", "POST", map[string]any{"email": "b@example.com"}, 400, "invalid_request", "password"},
		{"short password", "POST", map[string]any{"email": "b@example.com", "password": "too-short"}, 400, "invalid_request", "password"},
		{"long password", "POST", map[string]any{"email": "b@example.com", "password": strings.Repeat("x", 257)}, 400, "invalid_request", "password"},
		{"bad role", "POST", map[string]any{"email": "b@example.com", "role": "superadmin", "password": goodPass}, 400, "invalid_request", "role"},
		{"patch short password", "PATCH", map[string]any{"email": "new@example.com", "password": "short"}, 400, "invalid_request", "password"},
		{"patch superadmin role", "PATCH", map[string]any{"email": superMail, "role": "member"}, 400, "invalid_request", "email"},
		{"patch missing active", "PATCH", map[string]any{"email": "new@example.com"}, 400, "invalid_portal_user", ""},
		{"patch null active", "PATCH", map[string]any{"email": "new@example.com", "active": nil}, 400, "invalid_portal_user", ""},
		{"patch active string", "PATCH", `{"email":"new@example.com","active":"no"}`, 400, "invalid_request", "active"},
		{"patch superadmin", "PATCH", map[string]any{"email": superMail, "active": false}, 400, "invalid_request", "email"},
		{"patch unknown", "PATCH", map[string]any{"email": "ghost@example.com", "active": false}, 404, "not_found", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantErr(t, e.req(tc.method, "/admin/api/portal-users", tc.body, sup.opt()), tc.status, tc.code, tc.param)
		})
	}
	// Granting an account that already has access sets its role instead of failing.
	if w := e.req("POST", "/admin/api/portal-users", map[string]any{"email": "new@example.com", "role": "admin"}, sup.opt()); w.Code != 200 {
		t.Fatalf("re-grant same role = %d", w.Code)
	}
	w = e.req("POST", "/admin/api/portal-users", map[string]any{"email": "new@example.com", "role": "member"}, sup.opt())
	if u := decodeJSON[map[string]any](t, w); w.Code != 200 || u["role"] != "member" {
		t.Fatalf("re-grant as member = %d %v", w.Code, u)
	}
	w = e.req("POST", "/admin/api/portal-users", map[string]any{"email": "new@example.com", "role": "admin"}, sup.opt())
	if u := decodeJSON[map[string]any](t, w); w.Code != 200 || u["role"] != "admin" {
		t.Fatalf("promote existing member = %d %v", w.Code, u)
	}
	w = e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": "NEW@example.com", "active": false}, sup.opt())
	if u := decodeJSON[map[string]any](t, w); w.Code != 200 || u["active"] != false {
		t.Fatalf("disable = %d %v", w.Code, u)
	}
	// Granting a removed account restores it.
	w = e.req("POST", "/admin/api/portal-users", map[string]any{"email": "new@example.com", "role": "admin"}, sup.opt())
	if u := decodeJSON[map[string]any](t, w); w.Code != 200 || u["active"] != true || u["role"] != "admin" {
		t.Fatalf("re-grant removed = %d %v", w.Code, u)
	}
	e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": "new@example.com", "active": false}, sup.opt())
	st := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/state", nil, sup.opt()))
	if n := len(st["portalUsers"].([]any)); n != 4 {
		t.Fatalf("superadmin sees %d portal users", n)
	}
	if u, _ := e.st.GetPortalUser(context.Background(), "b@example.com"); u != nil {
		t.Fatalf("a refused add left a row: %+v", u)
	}
	// Admins see the list read-only.
	st = decodeJSON[map[string]any](t, e.req("GET", "/admin/api/state", nil, adm.opt()))
	if n := len(st["portalUsers"].([]any)); n != 4 {
		t.Fatalf("admin sees %d portal users", n)
	}
}

func TestStateAndUsage(t *testing.T) {
	e := newEnv(t, nil)
	s := e.session(adminMail)
	ctx := context.Background()
	for i, cost := range []int64{1_500_000, 250_000} {
		if err := e.st.RecordUsage(ctx, store.UsageEvent{ID: "r" + string(rune('a'+i)), AppID: e.appID, Model: "fast",
			Provider: "openai", UpstreamModel: "gpt-6-luna", Status: 200, StartedAt: e.st2now(), CostMicros: ptr(cost),
			InputTokens: ptr(10), OutputTokens: ptr(5), TotalTokens: ptr(15)}); err != nil {
			t.Fatal(err)
		}
	}
	w := e.req("GET", "/admin/api/state?days=7&provider=openai", nil, s.opt())
	if w.Code != 200 {
		t.Fatalf("state = %d %s", w.Code, w.Body)
	}
	st := decodeJSON[map[string]any](t, w)
	for _, k := range []string{"csrf", "portalUser", "portalUsers", "apps", "users", "keys", "accounts", "aliases", "prices", "gatewayBaseUrl", "usage"} {
		if _, ok := st[k]; !ok {
			t.Errorf("state lacks %q", k)
		}
	}
	for _, k := range []string{"users", "keys", "accounts"} {
		if l, ok := st[k].([]any); !ok || len(l) != 0 {
			t.Errorf("%s = %v, want []", k, st[k])
		}
	}
	if l, ok := st["portalUsers"].([]any); !ok || len(l) != 1 {
		t.Errorf("portalUsers = %v, want only the admin", st["portalUsers"])
	}
	if st["csrf"] != s.csrf || st["gatewayBaseUrl"] != portalURL+"/v1" {
		t.Fatalf("csrf/base = %v %v", st["csrf"], st["gatewayBaseUrl"])
	}
	u := st["usage"].(map[string]any)
	sum := u["summary"].(map[string]any)
	if sum["requests"] != 2.0 || sum["cost_usd"] != 1.75 || sum["cost_micros"] != 1_750_000.0 {
		t.Fatalf("summary = %v", sum)
	}
	if d := u["daily"].([]any)[0].(map[string]any); d["cost_usd"] != 1.75 {
		t.Fatalf("daily = %v", d)
	}
	if g := u["by_model"].([]any)[0].(map[string]any); g["cost_usd"] != 1.75 {
		t.Fatalf("by_model = %v", g)
	}
	if ev := u["events"].([]any); len(ev) != 2 || ev[0].(map[string]any)["cost_usd"] == nil {
		t.Fatalf("events = %v", ev)
	}
	// The filter applies to both endpoints.
	if u := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/usage?provider=anthropic", nil, s.opt())); u["summary"].(map[string]any)["requests"] != 0.0 {
		t.Fatalf("filtered usage = %v", u["summary"])
	}
	if w := e.req("GET", "/admin/api/usage?offset=50", nil, s.opt()); w.Code != 200 || len(decodeJSON[map[string]any](t, w)["events"].([]any)) != 0 {
		t.Fatalf("offset usage = %d %s", w.Code, w.Body)
	}
	// CSV export follows the same filters and neutralises formula-looking names.
	if w := e.req("GET", "/admin/api/usage/export?days=1", nil, s.opt()); w.Code != 200 ||
		!strings.HasPrefix(w.Header().Get("Content-Type"), "text/csv") || !strings.Contains(w.Header().Get("Content-Disposition"), "attachment") ||
		strings.Count(w.Body.String(), "\n") != 3 || !strings.Contains(strings.SplitN(w.Body.String(), "\n", 2)[0], "account_id") {
		t.Fatalf("export = %d %v %q", w.Code, w.Header(), w.Body)
	}
	if w := e.req("GET", "/admin/api/usage/export?provider=anthropic", nil, s.opt()); strings.Count(w.Body.String(), "\n") != 1 {
		t.Fatalf("filtered export = %q", w.Body)
	}
	if safeCell("=HYPERLINK()") != "'=HYPERLINK()" || safeCell("fast") != "fast" {
		t.Fatal("safeCell")
	}
	for _, q := range []string{"days=8", "days=x", "offset=-1", "offset=1000001", "offset=1.5", "day=2026-13-01", "status=bad"} {
		wantErr(t, e.req("GET", "/admin/api/usage?"+q, nil, s.opt()), 400, "invalid_filter", "")
		wantErr(t, e.req("GET", "/admin/api/state?"+q, nil, s.opt()), 400, "invalid_filter", "")
	}
}

func ptr[T any](v T) *T { return &v }

func (e *env) st2now() int64 { return e.p.now().UnixMilli() }

func TestAvailableModelsRoute(t *testing.T) {
	e := newEnv(t, nil)
	s := e.session(adminMail)
	e.health.catalog = ModelCatalog{Models: []AvailableModel{{Provider: "openai", Model: "gpt-6-luna", Kind: "chat", Accounts: []string{"env_openai_1"}}}, Errors: []CatalogError{}}
	r := decodeJSON[ModelCatalog](t, e.req("GET", "/admin/api/models?refresh=1", nil, s.opt()))
	if len(r.Models) != 1 || r.Models[0].Model != "gpt-6-luna" || len(e.health.refresh) != 1 || !e.health.refresh[0] {
		t.Fatalf("got %+v refresh %v", r, e.health.refresh)
	}
	if w := e.req("GET", "/admin/api/models", nil); w.Code != 401 {
		t.Fatalf("anonymous = %d", w.Code)
	}
}
