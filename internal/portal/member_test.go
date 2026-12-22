package portal

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

const memberMail = "dev@example.com"

// A member (here one who joined through single sign-on on an allowed domain)
// sees only the keys and usage of the app users carrying their email, and
// cannot change anything.
func TestMemberIsReadOnlyAndScoped(t *testing.T) {
	e := newOIDCEnv(t, nil, "example.com")
	ctx := context.Background()
	mine, err := e.st.CreateAppUser(ctx, store.AppUserInput{AppID: &e.appID, Name: ptr("Dev"), ExternalID: ptr("dev"), Email: ptr("Dev@Example.com")})
	if err != nil {
		t.Fatal(err)
	}
	other, err := e.st.CreateAppUser(ctx, store.AppUserInput{AppID: &e.appID, Name: ptr("Other"), ExternalID: ptr("other"), Email: ptr("other@example.com")})
	if err != nil {
		t.Fatal(err)
	}
	myKey, _, err := e.st.CreateKey(ctx, store.KeyInput{AppID: e.appID, UserID: &mine.ID, Name: "mine"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.st.CreateKey(ctx, store.KeyInput{AppID: e.appID, UserID: &other.ID, Name: "theirs"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.st.CreateKey(ctx, store.KeyInput{AppID: e.appID, Name: "app-wide"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	cost := int64(1000)
	for i, u := range []string{mine.ID, other.ID} {
		uid := u
		if err := e.st.RecordUsage(ctx, store.UsageEvent{ID: "ev" + string(rune('a'+i)), AppID: e.appID, UserID: &uid, Model: "fast",
			AccountID: "env_anthropic_1", Status: 200, StartedAt: now, CostMicros: &cost}); err != nil {
			t.Fatal(err)
		}
	}

	// The first sign-in from an allowed domain provisions the member row.
	if w := e.login(func(c map[string]any) { c["email"] = memberMail; c["preferred_username"] = memberMail }); cookie(w, sessionCookie) == nil {
		t.Fatalf("member login = %d %q", w.Code, w.Header().Get("Location"))
	}
	if u, _ := e.st.GetPortalUser(ctx, memberMail); u == nil || u.Role != "member" {
		t.Fatalf("portal user = %+v", u)
	}
	s := e.session(memberMail)

	st := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/state", nil, s.opt()))
	if st["portalUser"].(map[string]any)["role"] != "member" || st["accounts"] != nil || st["aliases"] != nil || st["portalUsers"] != nil {
		t.Fatalf("member state leaks admin data: %v", st)
	}
	keys := st["keys"].([]any)
	if len(keys) != 1 || keys[0].(map[string]any)["id"] != myKey.ID {
		t.Fatalf("member keys = %v", keys)
	}
	usage := st["usage"].(map[string]any)
	if usage["summary"].(map[string]any)["requests"] != 1.0 || len(usage["by_account"].([]any)) != 0 {
		t.Fatalf("member usage = %v", usage)
	}
	if ev := usage["events"].([]any)[0].(map[string]any); ev["account_id"] != "" || ev["user_id"] != mine.ID {
		t.Fatalf("member event = %v", ev)
	}
	if u := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/usage?user_id="+other.ID, nil, s.opt())); u["summary"].(map[string]any)["requests"] != 0.0 {
		t.Fatalf("member read another user's usage: %v", u)
	}
	if len(usage["by_provider"].([]any)) != 0 {
		t.Fatalf("member sees providers: %v", usage["by_provider"])
	}
	// The export holds only the member's events, without account columns.
	if w := e.req("GET", "/admin/api/usage/export", nil, s.opt()); w.Code != 200 || strings.Count(w.Body.String(), "\n") != 2 ||
		strings.Contains(w.Body.String(), "account") || strings.Contains(w.Body.String(), "env_anthropic_1") {
		t.Fatalf("member export = %d %q", w.Code, w.Body)
	}

	for _, r := range []struct{ method, path string }{
		{"POST", "/admin/api/keys"}, {"PATCH", "/admin/api/keys/" + myKey.ID}, {"DELETE", "/admin/api/keys/" + myKey.ID},
		{"POST", "/admin/api/apps"}, {"POST", "/admin/api/users"}, {"GET", "/admin/api/models"},
		{"POST", "/admin/api/accounts"}, {"POST", "/admin/api/portal-users"},
	} {
		wantErr(t, e.req(r.method, r.path, map[string]any{"app_id": e.appID, "user_id": mine.ID, "name": "x"}, s.opt()), 403, "admin_required", "")
	}
	if w := e.req("POST", "/admin/api/logout", nil, s.opt()); w.Code != 200 {
		t.Fatalf("member logout = %d", w.Code)
	}

	// Anyone on an allowed domain signs in as a read-only member, with no keys yet.
	stranger := "stranger@example.com"
	if w := e.login(func(c map[string]any) {
		c["email"] = stranger
		c["preferred_username"] = stranger
	}); cookie(w, sessionCookie) == nil {
		t.Fatalf("domain login = %d %q", w.Code, w.Header().Get("Location"))
	}
	if u, _ := e.st.GetPortalUser(ctx, stranger); u == nil || u.Role != "member" {
		t.Fatalf("stranger portal user = %+v", u)
	}
	if st := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/state", nil, e.session(stranger).opt())); len(st["keys"].([]any)) != 0 ||
		len(st["catalog"].([]any)) != 1 {
		t.Fatalf("stranger state = %v", st)
	}

	// A disabled member stays disabled on the next login.
	if _, err := e.st.SetPortalUserActive(ctx, stranger, false); err != nil {
		t.Fatal(err)
	}
	if w := e.login(func(c map[string]any) {
		c["email"] = stranger
		c["preferred_username"] = stranger
	}); cookie(w, sessionCookie) != nil {
		t.Fatal("disabled member signed in")
	}
}

// A member requests a key on a shared app and a new app; an admin approves
// one and rejects the other; the member then reads the issued key and its expiry.
func TestAccessRequests(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	if _, err := e.st.EnsureMember(ctx, memberMail); err != nil {
		t.Fatal(err)
	}
	m, a := e.session(memberMail), e.session(adminMail)

	wantErr(t, e.req("POST", "/admin/api/requests", map[string]any{"kind": "key", "app_id": "app_nope"}, m.opt()), 400, "invalid_request", "app_id")
	wantErr(t, e.req("POST", "/admin/api/requests", map[string]any{"kind": "app"}, m.opt()), 400, "invalid_request", "app_name")
	w := e.req("POST", "/admin/api/requests", map[string]any{"kind": "key", "app_id": e.appID, "reason": "chat feature"}, m.opt())
	if w.Code != 201 {
		t.Fatalf("request key = %d %s", w.Code, w.Body)
	}
	keyReq := decodeJSON[store.AccessRequest](t, w)
	wantErr(t, e.req("POST", "/admin/api/requests", map[string]any{"kind": "key", "app_id": e.appID}, m.opt()), 409, "conflict", "app_id")
	w = e.req("POST", "/admin/api/requests", map[string]any{"kind": "app", "app_name": "Tutor bot"}, m.opt())
	if w.Code != 201 {
		t.Fatalf("request app = %d %s", w.Code, w.Body)
	}
	appReq := decodeJSON[store.AccessRequest](t, w)

	// Members cannot decide or read someone else's request.
	wantErr(t, e.req("POST", "/admin/api/requests/"+keyReq.ID+"/approve", map[string]any{}, m.opt()), 403, "admin_required", "")
	other := "other@example.com"
	if _, err := e.st.EnsureMember(ctx, other); err != nil {
		t.Fatal(err)
	}
	wantErr(t, e.req("GET", "/admin/api/requests/"+keyReq.ID+"/secret", nil, e.session(other).opt()), 404, "not_found", "")
	wantErr(t, e.req("GET", "/admin/api/requests/"+keyReq.ID+"/secret", nil, m.opt()), 409, "conflict", "id")

	if st := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/state", nil, a.opt())); len(st["requests"].([]any)) != 2 {
		t.Fatalf("admin requests = %v", st["requests"])
	}

	expires := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
	w = e.req("POST", "/admin/api/requests/"+keyReq.ID+"/approve", map[string]any{"expires_at": expires, "monthly_budget_usd": 5}, a.opt())
	if w.Code != 200 {
		t.Fatalf("approve = %d %s", w.Code, w.Body)
	}
	ok := decodeJSON[struct {
		Request store.AccessRequest `json:"request"`
		Secret  string              `json:"secret"`
	}](t, w)
	if ok.Request.Status != "approved" || ok.Request.KeyID == "" || ok.Secret == "" {
		t.Fatalf("approved = %+v", ok)
	}
	wantErr(t, e.req("POST", "/admin/api/requests/"+keyReq.ID+"/reject", map[string]any{}, a.opt()), 409, "conflict", "id")

	// The member sees the key (with expiry) and can read its secret.
	st := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/state", nil, m.opt()))
	keys := st["keys"].([]any)
	if len(keys) != 1 || keys[0].(map[string]any)["id"] != ok.Request.KeyID || keys[0].(map[string]any)["expires_at"] != float64(expires) {
		t.Fatalf("member keys = %v", keys)
	}
	sec := decodeJSON[map[string]string](t, e.req("GET", "/admin/api/requests/"+keyReq.ID+"/secret", nil, m.opt()))
	if sec["secret"] != ok.Secret {
		t.Fatalf("secret = %q", sec["secret"])
	}
	if id, err := e.st.AuthenticateKey(ctx, ok.Secret); err != nil || id == nil || id.User == nil || id.User.Email != memberMail {
		t.Fatalf("issued key identity = %+v %v", id, err)
	}

	// A new-app request: reject it, then the member cannot cancel it any more.
	if w := e.req("POST", "/admin/api/requests/"+appReq.ID+"/reject", map[string]any{"note": "use the shared app"}, a.opt()); w.Code != 200 {
		t.Fatalf("reject = %d %s", w.Code, w.Body)
	}
	wantErr(t, e.req("POST", "/admin/api/requests/"+appReq.ID+"/cancel", map[string]any{}, m.opt()), 409, "conflict", "id")

	// A second new-app request is approved by creating the app.
	w = e.req("POST", "/admin/api/requests", map[string]any{"kind": "app", "app_name": "Grader"}, m.opt())
	r2 := decodeJSON[store.AccessRequest](t, w)
	w = e.req("POST", "/admin/api/requests/"+r2.ID+"/approve", map[string]any{"new_app": map[string]any{"name": "Grader", "default_model": "fast"}}, a.opt())
	if w.Code != 200 {
		t.Fatalf("approve new app = %d %s", w.Code, w.Body)
	}
	if got := decodeJSON[map[string]any](t, w)["request"].(map[string]any); got["app_id"] == "" || got["app_id"] == e.appID {
		t.Fatalf("new app request = %v", got)
	}

	// A revoked key is no longer shown.
	if err := e.st.RevokeKey(ctx, ok.Request.KeyID); err != nil {
		t.Fatal(err)
	}
	wantErr(t, e.req("GET", "/admin/api/requests/"+keyReq.ID+"/secret", nil, m.opt()), 409, "conflict", "id")

	// Cancelling your own pending request works.
	w = e.req("POST", "/admin/api/requests", map[string]any{"kind": "app", "app_name": "Later"}, m.opt())
	r3 := decodeJSON[store.AccessRequest](t, w)
	if w := e.req("POST", "/admin/api/requests/"+r3.ID+"/cancel", map[string]any{}, m.opt()); w.Code != 200 || decodeJSON[map[string]any](t, w)["status"] != "cancelled" {
		t.Fatalf("cancel = %d %s", w.Code, w.Body)
	}
}

func TestSuperadminSetsMemberRole(t *testing.T) {
	e := newEnv(t, nil)
	s := e.session(superMail)
	if w := e.req("POST", "/admin/api/portal-users", map[string]any{"email": "viewer@example.com", "role": "member", "password": goodPass}, s.opt()); w.Code != 201 ||
		decodeJSON[map[string]any](t, w)["role"] != "member" {
		t.Fatalf("add member = %d %s", w.Code, w.Body)
	}
	if w := e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": "viewer@example.com", "role": "admin"}, s.opt()); w.Code != 200 ||
		decodeJSON[map[string]any](t, w)["role"] != "admin" {
		t.Fatalf("promote = %d %s", w.Code, w.Body)
	}
	wantErr(t, e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": "viewer@example.com", "role": "superadmin"}, s.opt()), 400, "invalid_request", "role")
	// An admin cannot grant roles.
	a := e.session(adminMail)
	wantErr(t, e.req("POST", "/admin/api/portal-users", map[string]any{"email": "x@example.com", "role": "member"}, a.opt()), 403, "superadmin_required", "")
}

func TestKeyExpiry(t *testing.T) {
	e := newEnv(t, nil)
	s := e.session(adminMail)
	past, future := time.Now().Add(-time.Minute).UnixMilli(), time.Now().Add(24*time.Hour).UnixMilli()
	wantErr(t, e.req("POST", "/admin/api/keys", map[string]any{"app_id": e.appID, "name": "old", "expires_at": past}, s.opt()), 400, "invalid_request", "expires_at")
	wantErr(t, e.req("POST", "/admin/api/keys", map[string]any{"app_id": e.appID, "name": "far", "expires_at": time.Now().AddDate(6, 0, 0).UnixMilli()}, s.opt()), 400, "invalid_request", "expires_at")
	w := e.req("POST", "/admin/api/keys", map[string]any{"app_id": e.appID, "name": "temp", "expires_at": future}, s.opt())
	if w.Code != 201 {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	k := decodeJSON[struct {
		Key    map[string]any `json:"key"`
		Secret string         `json:"secret"`
	}](t, w)
	if k.Key["expires_at"] != float64(future) {
		t.Fatalf("expires_at = %v", k.Key["expires_at"])
	}
	id := k.Key["id"].(string)
	if w := e.req("PATCH", "/admin/api/keys/"+id, map[string]any{"expires_at": nil}, s.opt()); w.Code != 200 || decodeJSON[map[string]any](t, w)["expires_at"] != nil {
		t.Fatalf("clear expiry = %d %s", w.Code, w.Body)
	}
	wantErr(t, e.req("PATCH", "/admin/api/keys/"+id, map[string]any{"expires_at": past}, s.opt()), 400, "invalid_request", "expires_at")
}
