package portal

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// callbackError is the auth_error code a refused callback redirects with
// ("" when the callback did not end on the sign-in screen with one).
func callbackError(w *httptest.ResponseRecorder) string {
	code, ok := strings.CutPrefix(w.Header().Get("Location"), "/platform?auth_error=")
	if !ok || w.Code != http.StatusSeeOther {
		return ""
	}
	return code
}

func asUser(email, sub string) func(map[string]any) {
	return func(c map[string]any) { c["email"], c["sub"] = email, sub }
}

// ---------- sign-in settings ----------

func TestSignInSettingsAPI(t *testing.T) {
	e := newEnv(t, nil)
	sup := e.owner()
	get := func() signInView { return decodeJSON[signInView](t, e.req("GET", "/admin/api/signin", nil, sup.opt())) }
	if v := get(); v.Enabled || v.HasSecret || v.Issuer != "" || v.Label != "Continue with SSO" || v.RedirectURI != redirect ||
		v.AllowedDomains == nil || len(v.AllowedDomains) != 0 || v.PasswordlessUsers != 0 {
		t.Fatalf("settings before setup = %+v", v)
	}
	good := func(edit func(map[string]any)) map[string]any {
		b := map[string]any{"issuer": e.idp.issuer(), "client_id": clientID, "client_secret": secret}
		if edit != nil {
			edit(b)
		}
		return b
	}
	for _, tc := range []struct {
		name  string
		body  map[string]any
		param string
	}{
		{"no issuer", good(func(b map[string]any) { delete(b, "issuer") }), "issuer"},
		{"issuer without a scheme", good(func(b map[string]any) { b["issuer"] = "accounts.example.com" }), "issuer"},
		{"plain http issuer", good(func(b map[string]any) { b["issuer"] = "http://accounts.example.com" }), "issuer"},
		{"issuer with a query", good(func(b map[string]any) { b["issuer"] = "https://accounts.example.com?tenant=1" }), "issuer"},
		{"issuer with a fragment", good(func(b map[string]any) { b["issuer"] = "https://accounts.example.com#x" }), "issuer"},
		{"issuer with credentials", good(func(b map[string]any) { b["issuer"] = "https://u:p@accounts.example.com" }), "issuer"},
		{"no client id", good(func(b map[string]any) { b["client_id"] = " " }), "client_id"},
		{"no secret on the first save", good(func(b map[string]any) { delete(b, "client_secret") }), "client_secret"},
		{"long label", good(func(b map[string]any) { b["label"] = strings.Repeat("x", 41) }), "label"},
		{"bad domain", good(func(b map[string]any) { b["allowed_domains"] = "example.com, not a domain" }), "allowed_domains"},
		{"domain without a dot", good(func(b map[string]any) { b["allowed_domains"] = []string{"localhost"} }), "allowed_domains"},
		{"domains of the wrong type", good(func(b map[string]any) { b["allowed_domains"] = 7 }), "allowed_domains"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantErr(t, e.req("PUT", "/admin/api/signin", tc.body, sup.opt()), 400, "invalid_request", tc.param)
		})
	}
	if si, _ := e.st.GetSignIn(t.Context()); si != nil {
		t.Fatalf("a refused save stored settings: %+v", si)
	}
	if st := authStatus(e); st["oidc"].(map[string]any)["enabled"] != false {
		t.Fatalf("status = %v", st)
	}

	// Save. Domains come as a comma-separated string or a list, and are
	// lowercased and de-duplicated. The secret never comes back.
	w := e.req("PUT", "/admin/api/signin", good(func(b map[string]any) {
		b["label"], b["allowed_domains"] = " Continue with Example ", " Example.com, @corp.example.org ,example.com,"
	}), sup.opt())
	v := decodeJSON[signInView](t, w)
	if w.Code != 200 || !v.Enabled || !v.HasSecret || v.Issuer != e.idp.issuer() || v.ClientID != clientID || v.Label != "Continue with Example" ||
		strings.Join(v.AllowedDomains, " ") != "example.com corp.example.org" || v.RedirectURI != redirect {
		t.Fatalf("save = %d %s", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), secret) || strings.Contains(w.Body.String(), "client_secret") {
		t.Fatalf("save response carries the secret: %s", w.Body)
	}
	for _, path := range []string{"/admin/api/signin", "/admin/api/state", "/admin/api/auth/status", "/admin/api/audit"} {
		if w := e.req("GET", path, nil, sup.opt()); w.Code != 200 || strings.Contains(w.Body.String(), secret) {
			t.Fatalf("GET %s = %d, or it carries the secret", path, w.Code)
		}
	}
	ev := lastAudit(t, e, "signin.enable")
	if d := details(t, ev); ev.ActorEmail != superMail || d["issuer"] != e.idp.issuer() || d["client_id"] != clientID || d["secret_changed"] != true {
		t.Fatalf("signin.enable = %+v", ev)
	}
	if st := authStatus(e)["oidc"].(map[string]any); st["enabled"] != true || st["label"] != "Continue with Example" {
		t.Fatalf("status after save = %v", st)
	}
	if si, _ := e.st.GetSignIn(t.Context()); si.ClientSecret != secret {
		t.Fatalf("stored secret = %q", si.ClientSecret)
	}

	// An edit without a secret keeps the stored one, unless the issuer
	// changes: the secret must not travel to a server it was not typed for.
	w = e.req("PUT", "/admin/api/signin", good(func(b map[string]any) {
		delete(b, "client_secret")
		b["allowed_domains"] = []string{"example.com"}
	}), sup.opt())
	if v := decodeJSON[signInView](t, w); w.Code != 200 || !v.HasSecret || v.Label != "Continue with SSO" || len(v.AllowedDomains) != 1 {
		t.Fatalf("edit = %d %s", w.Code, w.Body)
	}
	if si, _ := e.st.GetSignIn(t.Context()); si.ClientSecret != secret {
		t.Fatalf("secret after an edit = %q", si.ClientSecret)
	}
	if d := details(t, lastAudit(t, e, "signin.update")); d["secret_changed"] != false || d["previous_issuer"] != e.idp.issuer() {
		t.Fatalf("signin.update = %v", d)
	}
	wantErr(t, e.req("PUT", "/admin/api/signin", good(func(b map[string]any) {
		delete(b, "client_secret")
		b["issuer"] = "https://attacker.example"
	}), sup.opt()), 400, "invalid_request", "client_secret")
	if si, _ := e.st.GetSignIn(t.Context()); si.Issuer != e.idp.issuer() {
		t.Fatalf("issuer moved without the secret: %q", si.Issuer)
	}

	// The card warns how many people would be locked out without the provider.
	e.st.AddPortalUser(t.Context(), "sso-only@example.com", "member", "")
	e.st.AddPortalUser(t.Context(), "gone@example.com", "member", "")
	e.st.SetPortalUserActive(t.Context(), "gone@example.com", false)
	if v := get(); v.PasswordlessUsers != 1 {
		t.Fatalf("passwordless users = %d, want 1", v.PasswordlessUsers)
	}

	// Remove: the button disappears and the flow answers unconfigured.
	_, pending := e.startLogin()
	w = e.req("DELETE", "/admin/api/signin", nil, sup.opt())
	if v := decodeJSON[signInView](t, w); w.Code != 200 || v.Enabled || v.HasSecret || v.Issuer != "" {
		t.Fatalf("remove = %d %s", w.Code, w.Body)
	}
	if d := details(t, lastAudit(t, e, "signin.disable")); d["issuer"] != e.idp.issuer() {
		t.Fatalf("signin.disable = %v", d)
	}
	if st := authStatus(e)["oidc"].(map[string]any); st["enabled"] != false || st["label"] != "Continue with SSO" {
		t.Fatalf("status after remove = %v", st)
	}
	if w := e.req("GET", "/admin/auth/login", nil); callbackError(w) != "unconfigured" || cookie(w, stateCookie) != nil {
		t.Fatalf("login after remove = %d %q", w.Code, w.Header().Get("Location"))
	}
	// A login that was in flight cannot finish either.
	w = e.req("GET", "/admin/auth/callback?code=x&state="+url.QueryEscape(pending.Value), nil, withCookie(pending))
	if callbackError(w) != "unconfigured" || cookie(w, sessionCookie) != nil {
		t.Fatalf("in-flight callback after remove = %q", w.Header().Get("Location"))
	}
	rows := len(auditRows(t, e))
	if w := e.req("DELETE", "/admin/api/signin", nil, sup.opt()); w.Code != 200 || len(auditRows(t, e)) != rows {
		t.Fatalf("second remove = %d, %d new audit rows", w.Code, len(auditRows(t, e))-rows)
	}
	if dump := auditDump(t, e); strings.Contains(dump, secret) {
		t.Fatalf("client secret in the audit log: %s", dump)
	}

	// Members cannot read or change the settings (admins: see the matrix).
	if _, err := e.st.EnsureMember(t.Context(), memberMail); err != nil {
		t.Fatal(err)
	}
	m := e.session(memberMail)
	wantErr(t, e.req("GET", "/admin/api/signin", nil, m.opt()), 403, "admin_required", "")
	wantErr(t, e.req("PUT", "/admin/api/signin", good(nil), m.opt()), 403, "admin_required", "")
}

// The redirect URI to register follows SLUICE_PUBLIC_URL when it is set.
func TestSignInRedirectURI(t *testing.T) {
	for _, tc := range []struct {
		name string
		vars map[string]string
		host string
		want string
	}{
		{"request origin", nil, "localhost:8787", "http://localhost:8787/admin/auth/callback"},
		{"another local host", nil, "127.0.0.1:9000", "http://127.0.0.1:9000/admin/auth/callback"},
		{"public url", map[string]string{"SLUICE_PUBLIC_URL": "https://sluice.example.com"}, "localhost:8787", "https://sluice.example.com/admin/auth/callback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, tc.vars)
			s := e.session(superMail)
			if v := decodeJSON[signInView](t, e.req("GET", "/admin/api/signin", nil, s.opt(), withHost(tc.host))); v.RedirectURI != tc.want {
				t.Fatalf("redirect_uri = %q, want %q", v.RedirectURI, tc.want)
			}
		})
	}
}

func TestSignInDiscoveryTest(t *testing.T) {
	e := newEnv(t, nil)
	sup := e.owner()
	probe := func(body map[string]any) map[string]any {
		t.Helper()
		w := e.req("POST", "/admin/api/signin/test", body, sup.opt())
		if w.Code != 200 {
			t.Fatalf("test = %d %s", w.Code, w.Body)
		}
		return decodeJSON[map[string]any](t, w)
	}
	// Not a provider: the answer names the status, never the body.
	notIdP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal-page-contents", http.StatusNotFound)
	}))
	t.Cleanup(notIdP.Close)
	// A discovery document that names another issuer.
	var liar *httptest.Server
	liar = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"issuer": "https://someone-else.example", "authorization_endpoint": liar.URL + "/a",
			"token_endpoint": liar.URL + "/t", "jwks_uri": liar.URL + "/k"})
	}))
	t.Cleanup(liar.Close)
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()

	wantErr(t, e.req("POST", "/admin/api/signin/test", map[string]any{}, sup.opt()), 400, "invalid_request", "issuer")
	wantErr(t, e.req("POST", "/admin/api/signin/test", map[string]any{"issuer": "http://accounts.example.com"}, sup.opt()), 400, "invalid_request", "issuer")
	before, _ := e.idp.count()
	for _, tc := range []struct {
		name, issuer string
		ok           bool
		mention      string
	}{
		{"working provider", e.idp.issuer(), true, ""},
		{"not a provider", notIdP.URL, false, "404 Not Found"},
		{"issuer mismatch", liar.URL, false, "issuer"},
		{"unreachable", down.URL, false, "connect"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := probe(map[string]any{"issuer": " " + tc.issuer + " "})
			msg, _ := res["error"].(string)
			if res["ok"] != tc.ok || res["issuer"] != tc.issuer || !strings.Contains(msg, tc.mention) || strings.Contains(msg, "internal-page-contents") {
				t.Fatalf("test = %v", res)
			}
			if tc.ok && (res["authorization_endpoint"] != tc.issuer+"/authorize" || res["token_endpoint"] != tc.issuer+"/token") {
				t.Fatalf("endpoints = %v", res)
			}
			ev := lastAudit(t, e, "signin.test")
			if d := details(t, ev); d["issuer"] != tc.issuer || d["ok"] != tc.ok || ev.ActorEmail != superMail {
				t.Fatalf("signin.test = %+v", ev)
			}
		})
	}
	if after, _ := e.idp.count(); after != before+1 {
		t.Fatalf("discovery fetched %d times, want once", after-before)
	}
	// Testing saves nothing; without an issuer the saved one is tested.
	if si, _ := e.st.GetSignIn(t.Context()); si != nil {
		t.Fatalf("a test stored settings: %+v", si)
	}
	e.st.PutSignIn(t.Context(), e.signIn())
	if res := probe(map[string]any{}); res["ok"] != true || res["issuer"] != e.idp.issuer() {
		t.Fatalf("test of the saved issuer = %v", res)
	}
}

// ---------- the OpenID Connect flow ----------

func TestOIDCLoginRedirectAndTransaction(t *testing.T) {
	e := newOIDCEnv(t, nil)
	loc, sc := e.startLogin()
	if sc.Path != "/admin/auth" || !sc.HttpOnly || sc.SameSite != http.SameSiteLaxMode || sc.MaxAge != 300 || sc.Secure {
		t.Fatalf("state cookie = %+v", sc)
	}
	u, _ := url.Parse(loc)
	q := u.Query()
	if !strings.HasPrefix(loc, e.idp.issuer()+"/authorize?") || q.Get("state") != sc.Value || q.Get("response_type") != "code" ||
		q.Get("client_id") != clientID || q.Get("redirect_uri") != redirect || q.Get("scope") != "openid email profile" ||
		q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) != 43 || len(q.Get("nonce")) < 43 {
		t.Fatalf("authorize redirect = %q", loc)
	}
	if strings.Contains(loc, secret) {
		t.Fatal("client secret in the authorize redirect")
	}
	// Stored by hash only, single use.
	ctx := t.Context()
	if _, _, ok, _ := e.st.TakeOIDCTransaction(ctx, sc.Value); ok {
		t.Fatal("transaction stored under the raw state")
	}
	nonce, verifier, ok, err := e.st.TakeOIDCTransaction(ctx, hashHex(sc.Value))
	if err != nil || !ok || nonce != q.Get("nonce") || len(verifier) < 43 {
		t.Fatalf("transaction = %q %q %v %v", nonce, verifier, ok, err)
	}
	if _, _, ok, _ := e.st.TakeOIDCTransaction(ctx, hashHex(sc.Value)); ok {
		t.Fatal("transaction reusable")
	}
	// Every login gets fresh state, nonce and verifier.
	loc2, _ := e.startLogin()
	u2, _ := url.Parse(loc2)
	for _, k := range []string{"state", "nonce", "code_challenge"} {
		if q.Get(k) == u2.Query().Get(k) {
			t.Errorf("%s reused across logins", k)
		}
	}
	// The discovery document is fetched once, not per login.
	if n, _ := e.idp.count(); n != 1 {
		t.Fatalf("discovery fetched %d times", n)
	}
}

func TestOIDCLoginRedirects(t *testing.T) {
	// Off: both ends of the flow lead back to the password form.
	e := newEnv(t, nil)
	if w := e.req("GET", "/admin/auth/login", nil); callbackError(w) != "unconfigured" || cookie(w, stateCookie) != nil {
		t.Fatalf("unconfigured login = %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := e.req("GET", "/admin/auth/callback?code=x&state=y", nil); callbackError(w) != "failed" {
		t.Fatalf("unconfigured callback = %q", w.Header().Get("Location"))
	}
	if n, _ := e.idp.count(); n != 0 {
		t.Fatal("the provider was contacted while single sign-on is off")
	}

	// With a public URL, a login on another host is sent to it first, so the
	// state cookie lands on the host the provider redirects back to.
	const public = "https://sluice.example.com"
	e = newOIDCEnv(t, map[string]string{"SLUICE_PUBLIC_URL": public})
	w := e.req("GET", "/admin/auth/login", nil, withHost("127.0.0.1:8787"))
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != public+"/admin/auth/login" || cookie(w, stateCookie) != nil {
		t.Fatalf("non-canonical login = %d %q", w.Code, w.Header().Get("Location"))
	}
	onPublic := withHost("sluice.example.com")
	loc, sc := e.startLogin(onPublic)
	if u, _ := url.Parse(loc); u.Query().Get("redirect_uri") != public+"/admin/auth/callback" || !sc.Secure {
		t.Fatalf("public login = %q, secure cookie %v", loc, sc.Secure)
	}
	w = e.login(nil, onPublic)
	if c := cookie(w, sessionCookie); c == nil || !c.Secure || w.Header().Get("Location") != "/platform" {
		t.Fatalf("public callback = %q, cookie %+v", w.Header().Get("Location"), c)
	}
}

func TestOIDCLogin(t *testing.T) {
	e := newOIDCEnv(t, nil)
	w := e.login(nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/platform" || w.Header().Get("Cache-Control") != "no-store" ||
		w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("callback = %d %q", w.Code, w.Header().Get("Location"))
	}
	if c := cookie(w, stateCookie); c == nil || c.MaxAge >= 0 || c.Path != "/admin/auth" {
		t.Fatalf("state cookie not cleared: %+v", c)
	}
	sc := cookie(w, sessionCookie)
	if sc == nil || sc.Path != "/admin" || !sc.HttpOnly || sc.SameSite != http.SameSiteStrictMode || sc.MaxAge != 8*3600 || sc.Secure {
		t.Fatalf("session cookie = %+v", sc)
	}
	// The identity is bound on the first sign-in.
	u, _ := e.st.GetPortalUser(t.Context(), superMail)
	if u == nil || u.Role != "superadmin" || !u.Active || u.OIDCIssuer != e.idp.issuer() || u.OIDCSubject != subOne || u.LastLoginAt == nil {
		t.Fatalf("owner row = %+v", u)
	}
	s := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/state", nil, withCookie(sc)))
	if pu := s["portalUser"].(map[string]any); pu["email"] != superMail || pu["role"] != "superadmin" || pu["has_password"] != false || s["csrf"] == "" {
		t.Fatalf("state portal user = %v", s["portalUser"])
	}
	// The same identity signs in again; another subject for that email does not.
	if w := e.login(nil); cookie(w, sessionCookie) == nil {
		t.Fatal("second login failed")
	}
	w = e.login(func(c map[string]any) { c["sub"] = subTwo })
	if callbackError(w) != "identity_mismatch" || cookie(w, sessionCookie) != nil {
		t.Fatalf("subject takeover: %q", w.Header().Get("Location"))
	}
	if u, _ := e.st.GetPortalUser(t.Context(), superMail); u.OIDCSubject != subOne {
		t.Fatalf("a refused sign-in rebound the identity: %+v", u)
	}
	if _, tokens := e.idp.count(); tokens != 3 {
		t.Fatalf("token endpoint called %d times for 3 logins", tokens)
	}
}

func TestOIDCClaims(t *testing.T) {
	asAdmin := asUser(adminMail, subTwo)
	addAdmin := func(e *env) { e.st.AddPortalUser(t.Context(), adminMail, "admin", "") }
	cases := []struct {
		name   string
		setup  func(e *env)
		mutate func(map[string]any)
		want   string // "" = signed in, else the auth_error code
	}{
		{"owner", nil, nil, ""},
		{"email in another case", nil, func(c map[string]any) { c["email"] = " BOSS@Example.com " }, ""},
		{"email_verified true", nil, func(c map[string]any) { c["email_verified"] = true }, ""},
		{"email_verified true as a string", nil, func(c map[string]any) { c["email_verified"] = "true" }, ""},
		{"email_verified false", nil, func(c map[string]any) { c["email_verified"] = false }, "email_unverified"},
		{"email_verified false as a string", nil, func(c map[string]any) { c["email_verified"] = "false" }, "email_unverified"},
		{"email_verified of another type", nil, func(c map[string]any) { c["email_verified"] = 1 }, "failed"},
		{"email from preferred_username", nil, func(c map[string]any) { delete(c, "email"); c["preferred_username"] = "Boss@example.com" }, ""},
		{"email wins over preferred_username", nil, func(c map[string]any) { c["preferred_username"] = "intruder@example.com" }, ""},
		{"preferred_username that is not an email", nil, func(c map[string]any) { delete(c, "email"); c["preferred_username"] = "boss" }, "no_email"},
		{"no email", nil, func(c map[string]any) { delete(c, "email") }, "no_email"},
		{"malformed email", nil, func(c map[string]any) { c["email"] = "boss@example" }, "no_email"},
		// Provider-specific claims mean nothing any more.
		{"entra claims are ignored", nil, func(c map[string]any) {
			c["tid"], c["oid"], c["idp"], c["acct"], c["xms_edov"] = "not-a-guid", "not-a-guid", "live.com", 1, false
		}, ""},
		{"missing subject", nil, func(c map[string]any) { delete(c, "sub") }, "failed"},
		{"wrong nonce", nil, func(c map[string]any) { c["nonce"] = "other" }, "failed"},
		{"missing nonce", nil, func(c map[string]any) { delete(c, "nonce") }, "failed"},
		{"wrong audience", nil, func(c map[string]any) { c["aud"] = "another-client" }, "failed"},
		{"wrong issuer", nil, func(c map[string]any) { c["iss"] = "https://accounts.example.com" }, "failed"},
		{"expired", nil, func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() }, "failed"},
		{"bad signature", func(e *env) { e.idp.signWith = rsaAlt }, nil, "failed"},
		{"no id_token", func(e *env) { e.idp.noIDTok = true }, nil, "failed"},
		{"unknown email", nil, asAdmin, "no_access"},
		{"admin granted", addAdmin, asAdmin, ""},
		{"admin disabled", func(e *env) {
			addAdmin(e)
			e.st.SetPortalUserActive(t.Context(), adminMail, false)
		}, asAdmin, "no_access"},
		{"admin bound to another subject", func(e *env) {
			addAdmin(e)
			e.st.BindOIDCIdentity(t.Context(), adminMail, e.idp.issuer(), subOne)
		}, asAdmin, "identity_mismatch"},
		{"admin bound at another issuer", func(e *env) {
			addAdmin(e)
			e.st.BindOIDCIdentity(t.Context(), adminMail, "https://old-idp.example.com", "old-subject")
		}, asAdmin, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newOIDCEnv(t, nil)
			if tc.setup != nil {
				tc.setup(e)
			}
			w := e.login(tc.mutate)
			signedIn := cookie(w, sessionCookie) != nil
			if signedIn != (tc.want == "") || w.Code != http.StatusSeeOther {
				t.Fatalf("session = %v, want error %q (%d %q)", signedIn, tc.want, w.Code, w.Header().Get("Location"))
			}
			if got := callbackError(w); got != tc.want {
				t.Fatalf("auth_error = %q, want %q", got, tc.want)
			}
			// Every refusal here came after a real round trip, so it is audited.
			if tc.want != "" {
				if ev := lastAudit(t, e, "auth.denied"); details(t, ev)["method"] != "oidc" || details(t, ev)["reason"] == "" {
					t.Fatalf("auth.denied = %+v", ev)
				}
			}
		})
	}
}

func TestOIDCCallbackRejectsBadRequests(t *testing.T) {
	cases := []struct {
		name string
		// edit returns the callback query and cookie to send.
		edit   func(code, state string, sc *http.Cookie) (string, *http.Cookie)
		tokens int // expected token endpoint calls
	}{
		{"no cookie", func(code, state string, _ *http.Cookie) (string, *http.Cookie) {
			return "code=" + code + "&state=" + state, nil
		}, 0},
		{"state mismatch", func(code, state string, sc *http.Cookie) (string, *http.Cookie) {
			return "code=" + code + "&state=" + state + "x", sc
		}, 0},
		{"missing state", func(code, _ string, sc *http.Cookie) (string, *http.Cookie) { return "code=" + code, sc }, 0},
		{"idp error", func(code, state string, sc *http.Cookie) (string, *http.Cookie) {
			return "error=access_denied&code=" + code + "&state=" + state, sc
		}, 0},
		{"empty code", func(_, state string, sc *http.Cookie) (string, *http.Cookie) { return "state=" + state, sc }, 0},
		{"long code", func(_, state string, sc *http.Cookie) (string, *http.Cookie) {
			return "code=" + strings.Repeat("a", 4097) + "&state=" + state, sc
		}, 0},
		{"control char code", func(_, state string, sc *http.Cookie) (string, *http.Cookie) {
			return "code=a%0Ab&state=" + state, sc
		}, 0},
		{"unknown code", func(_, state string, sc *http.Cookie) (string, *http.Cookie) {
			return "code=forged&state=" + state, sc
		}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newOIDCEnv(t, nil)
			loc, sc := e.startLogin()
			code, state := e.idp.authorize(loc, nil)
			q, c := tc.edit(url.QueryEscape(code), url.QueryEscape(state), sc)
			var opts []reqOpt
			if c != nil {
				opts = append(opts, withCookie(c))
			}
			w := e.req("GET", "/admin/auth/callback?"+q, nil, opts...)
			if callbackError(w) != "failed" || cookie(w, sessionCookie) != nil {
				t.Fatalf("callback = %d %q", w.Code, w.Header().Get("Location"))
			}
			if c := cookie(w, stateCookie); c == nil || c.MaxAge >= 0 {
				t.Fatal("state cookie not cleared on failure")
			}
			if _, tokens := e.idp.count(); tokens != tc.tokens {
				t.Fatalf("token calls = %d, want %d", tokens, tc.tokens)
			}
		})
	}
}

func TestOIDCReplayExpiryAndPKCE(t *testing.T) {
	e := newOIDCEnv(t, nil)
	loc, sc := e.startLogin()
	code, state := e.idp.authorize(loc, nil)
	cb := "/admin/auth/callback?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(state)
	if w := e.req("GET", cb, nil, withCookie(sc)); cookie(w, sessionCookie) == nil {
		t.Fatalf("first callback failed: %q", w.Header().Get("Location"))
	}
	// The transaction is single use, even with a fresh code for the same state.
	e.idp.mu.Lock()
	e.idp.codes["again"] = &grant{challenge: "x"}
	e.idp.mu.Unlock()
	if w := e.req("GET", "/admin/auth/callback?code=again&state="+url.QueryEscape(state), nil, withCookie(sc)); cookie(w, sessionCookie) != nil {
		t.Fatal("replayed state accepted")
	}
	if _, tokens := e.idp.count(); tokens != 1 {
		t.Fatalf("a replayed state reached the token endpoint (%d calls)", tokens)
	}

	// An expired transaction is refused before the token exchange.
	e = newOIDCEnv(t, nil)
	e.p.now = func() time.Time { return time.Now().Add(-10 * time.Minute) }
	loc, sc = e.startLogin()
	e.p.now = time.Now
	code, state = e.idp.authorize(loc, nil)
	w := e.req("GET", "/admin/auth/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), nil, withCookie(sc))
	if _, tokens := e.idp.count(); cookie(w, sessionCookie) != nil || tokens != 0 {
		t.Fatalf("expired transaction accepted (tokens=%d)", tokens)
	}

	// The verifier sent to the token endpoint must match the challenge from
	// the authorize redirect.
	e = newOIDCEnv(t, nil)
	loc, sc = e.startLogin()
	code, state = e.idp.authorize(loc, nil)
	e.idp.mu.Lock()
	e.idp.codes[code].challenge = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	e.idp.mu.Unlock()
	w = e.req("GET", "/admin/auth/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), nil, withCookie(sc))
	if _, tokens := e.idp.count(); cookie(w, sessionCookie) != nil || tokens != 1 {
		t.Fatal("PKCE mismatch accepted")
	}
}

// Who may sign in: people on the Portal access page, plus anyone on an
// allowed email domain, who joins as a read-only member.
func TestOIDCAllowedDomains(t *testing.T) {
	ctx := t.Context()
	const stranger = "stranger@example.com"

	// No domains listed: an unknown email is refused and leaves no row.
	e := newOIDCEnv(t, nil)
	w := e.login(asUser(stranger, subTwo))
	if callbackError(w) != "no_access" || cookie(w, sessionCookie) != nil {
		t.Fatalf("unknown email = %q", w.Header().Get("Location"))
	}
	if u, _ := e.st.GetPortalUser(ctx, stranger); u != nil {
		t.Fatalf("a refused sign-in created %+v", u)
	}
	ev := lastAudit(t, e, "auth.denied")
	if ev.ActorEmail != stranger || ev.ActorRole != "" || details(t, ev)["reason"] != "no portal access" {
		t.Fatalf("auth.denied = %+v", ev)
	}

	e = newOIDCEnv(t, nil, "example.com", "corp.example.org")
	for _, tc := range []struct {
		name, email string
		verified    any // nil = claim absent
		want        string
	}{
		{"allowed domain", stranger, nil, ""},
		{"allowed domain, verified", "v@corp.example.org", true, ""},
		{"allowed domain in another case", "Caps@EXAMPLE.com", nil, ""},
		{"allowed domain, unverified", "u@example.com", false, "email_unverified"},
		{"another domain", "x@gmail.com", nil, "no_access"},
		{"subdomain", "x@mail.example.com", nil, "no_access"},
		{"lookalike suffix", "x@example.com.evil.test", nil, "no_access"},
		{"lookalike prefix", "x@notexample.com", nil, "no_access"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := e.login(func(c map[string]any) {
				c["email"], c["sub"] = tc.email, "sub-"+tc.name
				if tc.verified != nil {
					c["email_verified"] = tc.verified
				}
			})
			if got := callbackError(w); got != tc.want || (cookie(w, sessionCookie) != nil) != (tc.want == "") {
				t.Fatalf("auth_error = %q, want %q", got, tc.want)
			}
			u, _ := e.st.GetPortalUser(ctx, tc.email)
			if tc.want != "" {
				if u != nil {
					t.Fatalf("a refused sign-in created %+v", u)
				}
				return
			}
			if u == nil || u.Role != "member" || !u.Active || u.HasPassword || u.OIDCIssuer != e.idp.issuer() || u.OIDCSubject != "sub-"+tc.name {
				t.Fatalf("joined member = %+v", u)
			}
			ev := lastAudit(t, e, "portal_user.join")
			if d := details(t, ev); ev.ActorEmail != u.Email || ev.ActorRole != "member" || d["role"] != "member" || d["domain"] == "" {
				t.Fatalf("portal_user.join = %+v", ev)
			}
		})
	}
	// Joining happens once: a second sign-in is an ordinary one.
	joins := func() (n int) {
		for _, ev := range auditRows(t, e) {
			if ev.Action == "portal_user.join" && ev.TargetID == stranger {
				n++
			}
		}
		return n
	}
	if w := e.login(asUser(stranger, "sub-allowed domain")); cookie(w, sessionCookie) == nil || joins() != 1 {
		t.Fatalf("second sign-in of a joined member: %q, %d join events", w.Header().Get("Location"), joins())
	}
	// The member view: no admin data.
	st := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/state", nil, e.session(stranger).opt()))
	if st["portalUser"].(map[string]any)["role"] != "member" || st["accounts"] != nil || st["portalUsers"] != nil {
		t.Fatalf("joined member state = %v", st)
	}
	// A member the owner removed stays out, allowed domain or not.
	if _, err := e.st.SetPortalUserActive(ctx, stranger, false); err != nil {
		t.Fatal(err)
	}
	if w := e.login(asUser(stranger, "sub-allowed domain")); callbackError(w) != "no_access" {
		t.Fatalf("removed member = %q", w.Header().Get("Location"))
	}
	// Somebody the owner added keeps their role, whatever their domain.
	e.st.AddPortalUser(ctx, "ops@partner.example.net", "admin", "")
	if w := e.login(asUser("ops@partner.example.net", "partner")); cookie(w, sessionCookie) == nil {
		t.Fatalf("added person outside the domains = %q", w.Header().Get("Location"))
	}
	if u, _ := e.st.GetPortalUser(ctx, "ops@partner.example.net"); u.Role != "admin" {
		t.Fatalf("role after sign-in = %+v", u)
	}
	// Narrowing the list applies to the next sign-in, without a new discovery.
	before, _ := e.idp.count()
	if err := e.st.PutSignIn(ctx, e.signIn("corp.example.org")); err != nil {
		t.Fatal(err)
	}
	if w := e.login(asUser("late@example.com", "late")); callbackError(w) != "no_access" {
		t.Fatalf("sign-in from a domain no longer listed = %q", w.Header().Get("Location"))
	}
	if after, _ := e.idp.count(); after != before {
		t.Fatalf("a domain change refetched discovery %d times", after-before)
	}
}

// The owner switches provider on the Settings page: the new one is used at
// once, and identities bound at the old issuer are bound again.
func TestOIDCIssuerChange(t *testing.T) {
	e := newEnv(t, nil)
	sup := e.owner()
	first := e.idp
	save := func(issuer string) {
		t.Helper()
		w := e.req("PUT", "/admin/api/signin", map[string]any{"issuer": issuer, "client_id": clientID, "client_secret": secret}, sup.opt())
		if w.Code != 200 {
			t.Fatalf("save %s = %d %s", issuer, w.Code, w.Body)
		}
	}
	save(first.issuer())
	if w := e.login(nil); cookie(w, sessionCookie) == nil {
		t.Fatalf("login at the first provider = %q", w.Header().Get("Location"))
	}
	if u, _ := e.st.GetPortalUser(t.Context(), superMail); u.OIDCIssuer != first.issuer() || u.OIDCSubject != subOne || !u.HasPassword {
		t.Fatalf("bound at the first provider = %+v", u)
	}

	// A provider whose issuer is a path, as many hosted ones are.
	second := newIdPAt(t, "/realms/main")
	save(second.issuer())
	e.idp = second
	loc, _ := e.startLogin()
	if !strings.HasPrefix(loc, second.issuer()+"/authorize?") {
		t.Fatalf("login after the change went to %q", loc)
	}
	// The same person has another subject there: bound again, not refused.
	if w := e.login(func(c map[string]any) { c["sub"] = "subject-at-second" }); cookie(w, sessionCookie) == nil {
		t.Fatalf("login at the second provider = %q", w.Header().Get("Location"))
	}
	if u, _ := e.st.GetPortalUser(t.Context(), superMail); u.OIDCIssuer != second.issuer() || u.OIDCSubject != "subject-at-second" {
		t.Fatalf("not rebound: %+v", u)
	}
	// From then on the new binding holds.
	if w := e.login(func(c map[string]any) { c["sub"] = subOne }); callbackError(w) != "identity_mismatch" {
		t.Fatalf("old subject at the new provider = %q", w.Header().Get("Location"))
	}
	// The password still works throughout.
	if w := e.passwordLogin(superMail, goodPass); w.Code != 200 {
		t.Fatalf("password sign-in = %d", w.Code)
	}
}

// A provider that takes the client secret as form fields only.
func TestOIDCClientSecretPost(t *testing.T) {
	e := newOIDCEnv(t, nil)
	e.idp.postOnly = true
	if w := e.login(nil); cookie(w, sessionCookie) == nil {
		t.Fatalf("login = %q", w.Header().Get("Location"))
	}
	if _, tokens := e.idp.count(); tokens != 1 {
		t.Fatalf("the code was sent %d times", tokens)
	}
}

// The provider is unreachable: the sign-in screen says so, the password form
// keeps working, and sign-in recovers without a restart.
func TestOIDCProviderDown(t *testing.T) {
	e := newEnv(t, nil)
	e.owner()
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	e.st.PutSignIn(t.Context(), store.SignIn{Issuer: down.URL, ClientID: clientID, ClientSecret: secret, Label: "SSO"})
	if w := e.req("GET", "/admin/auth/login", nil); callbackError(w) != "unavailable" || cookie(w, stateCookie) != nil {
		t.Fatalf("login with the provider down = %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := e.passwordLogin(superMail, goodPass); w.Code != 200 {
		t.Fatalf("password sign-in with the provider down = %d", w.Code)
	}
	e.st.PutSignIn(t.Context(), e.signIn())
	if w := e.login(nil); cookie(w, sessionCookie) == nil {
		t.Fatalf("login after the provider came back = %q", w.Header().Get("Location"))
	}
}

func TestOIDCRateLimitPerIP(t *testing.T) {
	e := newOIDCEnv(t, nil)
	now := time.Now()
	e.p.now = func() time.Time { return now }
	a, b := withRemote("203.0.113.1:5000"), withRemote("203.0.113.2:5000")
	for i := range loginLimit {
		if w := e.req("GET", "/admin/auth/login", nil, a); w.Code != http.StatusFound {
			t.Fatalf("attempt %d = %d", i+1, w.Code)
		}
	}
	limited := func(opts ...reqOpt) bool {
		return callbackError(e.req("GET", "/admin/auth/login", nil, opts...)) == "rate_limited"
	}
	if !limited(a) {
		t.Fatal("21st attempt not limited")
	}
	if limited(b) {
		t.Fatal("another IP was limited")
	}
	// The password form shares the counter.
	wantErr(t, e.passwordLogin(superMail, "x", a), 429, "rate_limited", "")
	// Behind the local proxy the rightmost X-Forwarded-For entry is the client.
	viaProxy := func(xff string) []reqOpt {
		return []reqOpt{withRemote("127.0.0.1:40000"), withHeader("X-Forwarded-For", xff)}
	}
	if !limited(viaProxy("198.51.100.9, 203.0.113.1")...) {
		t.Fatal("proxied client IP not used")
	}
	if limited(viaProxy("203.0.113.1, 198.51.100.7")...) {
		t.Fatal("spoofable leftmost X-Forwarded-For entry used")
	}
	// XFF from a non-proxy peer is ignored.
	if !limited(a, withHeader("X-Forwarded-For", "198.51.100.200")) {
		t.Fatal("XFF honoured from a remote peer")
	}
	// The window expires.
	now = now.Add(loginWindow)
	if limited(a) {
		t.Fatal("limit did not expire")
	}

	// A successful sign-in resets the counter for that IP.
	for range loginLimit - 2 {
		e.req("GET", "/admin/auth/login", nil, a)
	}
	if w := e.login(nil, a); cookie(w, sessionCookie) == nil {
		t.Fatalf("login failed: %q", w.Header().Get("Location"))
	}
	for i := range loginLimit {
		if limited(a) {
			t.Fatalf("attempt %d limited after a successful login", i+1)
		}
	}
}

func TestLimiterPrunes(t *testing.T) {
	l := limiter{hits: map[string]*window{}}
	now := time.Now()
	for i := range 10_001 {
		l.allow(string(rune(i)), now)
	}
	l.allow("fresh", now.Add(loginWindow))
	if len(l.hits) != 1 {
		t.Fatalf("hits = %d, want stale entries pruned", len(l.hits))
	}
}
