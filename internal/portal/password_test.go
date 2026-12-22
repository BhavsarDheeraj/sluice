package portal

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/password"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

func authStatus(e *env) map[string]any {
	return decodeJSON[map[string]any](e.t, e.req("GET", "/admin/api/auth/status", nil))
}

// The first visitor creates the owner; after that the setup endpoint is shut.
func TestOwnerSetup(t *testing.T) {
	e := newEnv(t, nil)
	if st := authStatus(e); st["setup_required"] != true || st["oidc"].(map[string]any)["enabled"] != false ||
		st["oidc"].(map[string]any)["label"] != "Continue with SSO" {
		t.Fatalf("status before setup = %v", st)
	}
	for _, tc := range []struct {
		name  string
		body  any
		opts  []reqOpt
		code  int
		err   string
		param string
	}{
		{"no email", map[string]any{"password": goodPass}, nil, 400, "invalid_request", "email"},
		{"bad email", map[string]any{"email": "boss", "password": goodPass}, nil, 400, "invalid_request", "email"},
		{"no password", map[string]any{"email": superMail}, nil, 400, "invalid_request", "password"},
		{"short password", map[string]any{"email": superMail, "password": "123456789"}, nil, 400, "invalid_request", "password"},
		{"long password", map[string]any{"email": superMail, "password": strings.Repeat("a", 257)}, nil, 400, "invalid_request", "password"},
		{"password of the wrong type", `{"email":"boss@example.com","password":12345678901}`, nil, 400, "invalid_request", "password"},
		{"form post", "email=boss%40example.com&password=correct+horse+battery",
			[]reqOpt{withHeader("Content-Type", "application/x-www-form-urlencoded")}, 415, "invalid_content_type", ""},
		{"another origin", map[string]any{"email": superMail, "password": goodPass}, []reqOpt{withHeader("Origin", "https://evil.test")}, 403, "invalid_origin", ""},
		{"cross-site fetch", map[string]any{"email": superMail, "password": goodPass}, []reqOpt{withHeader("Sec-Fetch-Site", "cross-site")}, 403, "invalid_origin", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := e.req("POST", "/admin/auth/setup", tc.body, tc.opts...)
			wantErr(t, w, tc.code, tc.err, tc.param)
			if cookie(w, sessionCookie) != nil {
				t.Fatal("a refused setup set a session cookie")
			}
		})
	}
	if owner, _ := e.st.SuperadminEmail(t.Context()); owner != "" || len(auditRows(t, e)) != 0 {
		t.Fatalf("refused setups left an owner %q or audit rows", owner)
	}

	w := e.req("POST", "/admin/auth/setup", map[string]any{"email": " Boss@Example.com ", "password": goodPass},
		withHeader("Origin", portalURL), withHeader("Sec-Fetch-Site", "same-origin"))
	if w.Code != http.StatusCreated || w.Header().Get("Cache-Control") != "no-store" || strings.Contains(w.Body.String(), "csrf") {
		t.Fatalf("setup = %d %s", w.Code, w.Body)
	}
	sc := cookie(w, sessionCookie)
	if sc == nil || sc.Path != "/admin" || !sc.HttpOnly || sc.SameSite != http.SameSiteStrictMode || sc.MaxAge != 8*3600 || sc.Secure {
		t.Fatalf("session cookie = %+v", sc)
	}
	s := e.sessionOf(w)
	st := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/state", nil, s.opt()))
	if pu := st["portalUser"].(map[string]any); pu["email"] != superMail || pu["role"] != "superadmin" || pu["has_password"] != true {
		t.Fatalf("owner state = %v", pu)
	}
	u, _ := e.st.GetPortalUser(t.Context(), superMail)
	if u == nil || u.Role != "superadmin" || !u.HasPassword || u.LastLoginAt == nil {
		t.Fatalf("owner row = %+v", u)
	}
	// The stored hash is the self-describing PBKDF2 string, never the password.
	hash, _, _, _ := e.st.PortalPassword(t.Context(), superMail)
	if !strings.HasPrefix(hash, "pbkdf2-sha256$") || strings.Contains(hash, goodPass) || !password.Verify(hash, goodPass) {
		t.Fatalf("stored hash = %q", hash)
	}
	if ev := lastAudit(t, e, "auth.setup"); ev.ActorEmail != superMail || ev.ActorRole != "superadmin" || ev.TargetID != superMail {
		t.Fatalf("auth.setup = %+v", ev)
	}
	if d := details(t, lastAudit(t, e, "auth.login")); d["method"] != "password" || d["role"] != "superadmin" {
		t.Fatalf("auth.login = %v", d)
	}
	if dump := auditDump(t, e); strings.Contains(dump, goodPass) || strings.Contains(dump, "pbkdf2") {
		t.Fatalf("password material in the audit log: %s", dump)
	}

	// Once there is an owner, setup is refused whatever it is sent.
	if st := authStatus(e); st["setup_required"] != false {
		t.Fatalf("status after setup = %v", st)
	}
	for _, body := range []map[string]any{
		{"email": "intruder@example.com", "password": goodPass}, {"email": superMail, "password": "another password"}, {},
	} {
		w := e.req("POST", "/admin/auth/setup", body)
		wantErr(t, w, 409, "setup_complete", "")
		if cookie(w, sessionCookie) != nil {
			t.Fatal("refused setup signed somebody in")
		}
	}
	if u, _ := e.st.GetPortalUser(t.Context(), "intruder@example.com"); u != nil {
		t.Fatal("second setup created a user")
	}
	if w := e.passwordLogin(superMail, goodPass); w.Code != 200 {
		t.Fatalf("owner password changed by a refused setup: %d", w.Code)
	}
}

// Two browsers finishing the first-run form at once: one owner, one 409.
func TestOwnerSetupRace(t *testing.T) {
	e := newEnv(t, nil)
	const n = 6
	codes := make([]int, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			codes[i] = e.req("POST", "/admin/auth/setup", map[string]any{"email": "racer" + strconv.Itoa(i) + "@example.com", "password": goodPass}).Code
		})
	}
	wg.Wait()
	created := 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
		default:
			t.Fatalf("setup codes = %v", codes)
		}
	}
	users, _ := e.st.ListPortalUsers(t.Context())
	if created != 1 || len(users) != 1 || users[0].Role != "superadmin" {
		t.Fatalf("%d setups succeeded, users = %+v", created, users)
	}
}

func TestPasswordLogin(t *testing.T) {
	e := newEnv(t, nil)
	e.owner()
	ctx := t.Context()
	hash, _ := password.Hash(goodPass)
	for email, role := range map[string]string{adminMail: "admin", memberMail: "member", "off@example.com": "admin"} {
		if _, err := e.st.AddPortalUser(ctx, email, role, hash); err != nil {
			t.Fatal(err)
		}
	}
	e.st.SetPortalUserActive(ctx, "off@example.com", false)
	if _, err := e.st.AddPortalUser(ctx, "sso-only@example.com", "member", ""); err != nil {
		t.Fatal(err)
	}
	before := len(auditRows(t, e))

	// Every refusal reads the same, whatever its cause.
	var first string
	for _, tc := range []struct{ name, email, pw string }{
		{"wrong password", superMail, "not the password"},
		{"unknown email", "nobody@example.com", goodPass},
		{"disabled user", "off@example.com", goodPass},
		{"user without a password", "sso-only@example.com", goodPass},
		{"empty password", superMail, ""},
		{"password of another user", superMail, "x" + goodPass},
		{"not an email", "boss", goodPass},
		{"empty email", "", goodPass},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := e.passwordLogin(tc.email, tc.pw)
			wantErr(t, w, 401, "invalid_credentials", "")
			if cookie(w, sessionCookie) != nil {
				t.Fatal("refused sign-in set a cookie")
			}
			if first == "" {
				first = w.Body.String()
			} else if w.Body.String() != first {
				t.Fatalf("refusal differs by cause:\n%s\n%s", first, w.Body)
			}
		})
	}
	if n := len(auditRows(t, e)); n != before {
		t.Fatalf("refused sign-ins wrote %d audit rows", n-before)
	}

	for _, tc := range []struct {
		name string
		body any
		opts []reqOpt
		code int
		err  string
	}{
		{"form post", "email=boss%40example.com&password=correct+horse+battery",
			[]reqOpt{withHeader("Content-Type", "application/x-www-form-urlencoded")}, 415, "invalid_content_type"},
		{"text/plain json", `{"email":"boss@example.com","password":"correct horse battery"}`,
			[]reqOpt{withHeader("Content-Type", "text/plain")}, 415, "invalid_content_type"},
		{"another origin", map[string]any{"email": superMail, "password": goodPass}, []reqOpt{withHeader("Origin", "https://evil.test")}, 403, "invalid_origin"},
		{"cross-site fetch", map[string]any{"email": superMail, "password": goodPass}, []reqOpt{withHeader("Sec-Fetch-Site", "cross-site")}, 403, "invalid_origin"},
		{"not an object", `["boss@example.com"]`, nil, 400, "invalid_json"},
		{"unknown host", map[string]any{"email": superMail, "password": goodPass}, []reqOpt{withHost("evil.test")}, 421, "misdirected_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := e.req("POST", "/admin/auth/password", tc.body, tc.opts...)
			wantErr(t, w, tc.code, tc.err, "")
			if cookie(w, sessionCookie) != nil {
				t.Fatal("refused sign-in set a cookie")
			}
		})
	}
	// Credentials are never read from a URL.
	if w := e.req("GET", "/admin/auth/password?email="+superMail+"&password=correct+horse+battery", nil); w.Code < 400 || cookie(w, sessionCookie) != nil {
		t.Fatalf("GET sign-in = %d", w.Code)
	}

	for email, role := range map[string]string{superMail: "superadmin", adminMail: "admin", memberMail: "member"} {
		w := e.passwordLogin(" "+strings.ToUpper(email)+" ", goodPass, withHeader("Origin", portalURL), withHeader("User-Agent", "browser/2"))
		if got := decodeJSON[map[string]string](t, w); w.Code != 200 || got["email"] != email || got["role"] != role || len(got) != 2 {
			t.Fatalf("%s sign-in = %d %s", email, w.Code, w.Body)
		}
		sc := cookie(w, sessionCookie)
		if sc == nil || sc.Path != "/admin" || !sc.HttpOnly || sc.SameSite != http.SameSiteStrictMode || sc.MaxAge != 8*3600 || sc.Secure {
			t.Fatalf("session cookie = %+v", sc)
		}
		s := e.sessionOf(w)
		st := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/state", nil, s.opt()))
		if pu := st["portalUser"].(map[string]any); pu["email"] != email || pu["role"] != role {
			t.Fatalf("state = %v", pu)
		}
		ev := lastAudit(t, e, "auth.login")
		if d := details(t, ev); ev.ActorEmail != email || ev.ActorRole != role || ev.UserAgent != "browser/2" || d["method"] != "password" {
			t.Fatalf("auth.login = %+v", ev)
		}
	}
	if dump := auditDump(t, e); strings.Contains(dump, goodPass) || strings.Contains(dump, "pbkdf2") {
		t.Fatalf("password material in the audit log: %s", dump)
	}
}

func TestPasswordLoginSecureCookie(t *testing.T) {
	e := newEnv(t, map[string]string{"SLUICE_PUBLIC_URL": "https://sluice.example.com"})
	w := e.req("POST", "/admin/auth/setup", map[string]any{"email": superMail, "password": goodPass}, withHost("sluice.example.com"),
		withHeader("Origin", "https://sluice.example.com"))
	if c := cookie(w, sessionCookie); w.Code != 201 || c == nil || !c.Secure {
		t.Fatalf("setup on an https public URL = %d, cookie %+v", w.Code, c)
	}
	w = e.passwordLogin(superMail, goodPass, withHost("sluice.example.com"))
	if c := cookie(w, sessionCookie); w.Code != 200 || c == nil || !c.Secure {
		t.Fatalf("sign-in on an https public URL = %d, cookie %+v", w.Code, c)
	}
}

// An unknown email costs one hash, like a wrong password, so the answer time
// does not say which emails exist.
func TestUnknownEmailSpendsTheHashingTime(t *testing.T) {
	e := newEnv(t, nil)
	defer func(n int) { password.Iterations = n }(password.Iterations)
	password.Iterations = 300_000
	e.owner()
	timed := func(email string) time.Duration {
		best := time.Hour
		for range 3 {
			start := time.Now()
			wantErr(t, e.passwordLogin(email, "not the password"), 401, "invalid_credentials", "")
			best = min(best, time.Since(start))
		}
		return best
	}
	// A different email each time: five misses would lock one out.
	known := timed(superMail)
	unknown := min(timed("nobody-1@example.com"), timed("nobody-2@example.com"))
	if unknown < known/3 || known < unknown/3 {
		t.Fatalf("a wrong password took %v, an unknown email %v", known, unknown)
	}
}

func TestLockout(t *testing.T) {
	e := newEnv(t, nil)
	e.owner()
	now := time.Now()
	e.p.now = func() time.Time { return now }
	ctx := t.Context()
	wrong := func(email string) *httptest.ResponseRecorder { return e.passwordLogin(email, "not the password") }

	// Four misses, then the right password: the count starts over.
	for range lockoutFails - 1 {
		wantErr(t, wrong(superMail), 401, "invalid_credentials", "")
	}
	if w := e.passwordLogin(superMail, goodPass); w.Code != 200 {
		t.Fatalf("sign-in after four misses = %d", w.Code)
	}
	for range lockoutFails - 1 {
		wantErr(t, wrong(superMail), 401, "invalid_credentials", "")
	}
	if len(auditRows(t, e)) != 3 { // setup, two sign-ins
		t.Fatalf("misses were audited: %s", auditDump(t, e))
	}

	// The fifth miss locks the email, also for the right password and for
	// other addresses of the same client.
	wantErr(t, wrong(strings.ToUpper(superMail)), 401, "invalid_credentials", "")
	for _, pw := range []string{goodPass, "not the password"} {
		w := e.passwordLogin(superMail, pw, withRemote("198.51.100.7:1"))
		wantErr(t, w, 429, "too_many_attempts", "")
		if w.Header().Get("Retry-After") != "900" || cookie(w, sessionCookie) != nil {
			t.Fatalf("locked answer: Retry-After %q", w.Header().Get("Retry-After"))
		}
	}
	ev := lastAudit(t, e, "auth.lockout")
	if ev.ActorEmail != superMail || ev.ActorRole != "" || ev.TargetID != superMail || details(t, ev)["wrong_passwords"] != float64(lockoutFails) {
		t.Fatalf("auth.lockout = %+v", ev)
	}
	rows := len(auditRows(t, e))

	// Another user is not affected.
	hash, _ := password.Hash(goodPass)
	e.st.AddPortalUser(ctx, adminMail, "admin", hash)
	if w := e.passwordLogin(adminMail, goodPass); w.Code != 200 {
		t.Fatalf("other user during a lockout = %d", w.Code)
	}
	rows++

	// An unknown email locks the same way, so a lock says nothing about
	// whether the account exists, but it writes no audit row.
	for range lockoutFails {
		wantErr(t, wrong("nobody@example.com"), 401, "invalid_credentials", "")
	}
	wantErr(t, wrong("nobody@example.com"), 429, "too_many_attempts", "")
	if got := len(auditRows(t, e)); got != rows {
		t.Fatalf("locking an unknown email wrote %d audit rows", got-rows)
	}

	// Retry-After counts down, and the lock ends after 15 minutes.
	now = now.Add(10*time.Minute + 30*time.Second)
	if w := wrong(superMail); w.Code != 429 || w.Header().Get("Retry-After") != "270" {
		t.Fatalf("mid-lock = %d, Retry-After %q", w.Code, w.Header().Get("Retry-After"))
	}
	now = now.Add(5 * time.Minute)
	if w := e.passwordLogin(superMail, goodPass); w.Code != 200 {
		t.Fatalf("sign-in after the lock = %d %s", w.Code, w.Body)
	}

	// Misses spread over more than 15 minutes never add up to a lock.
	for range 3 {
		for range lockoutFails - 1 {
			wantErr(t, wrong(adminMail), 401, "invalid_credentials", "")
		}
		now = now.Add(lockoutWindow)
	}
	if w := e.passwordLogin(adminMail, goodPass); w.Code != 200 {
		t.Fatalf("sign-in after slow misses = %d", w.Code)
	}
}

func TestLockoutIsBounded(t *testing.T) {
	l := lockout{fails: map[string]*failures{}}
	now := time.Now()
	// One locked email, then far more one-off emails than the map may hold.
	for range lockoutFails {
		l.fail("victim@example.com", now)
	}
	for i := range lockoutMax + 500 {
		l.fail("spray"+strconv.Itoa(i)+"@example.com", now)
	}
	if len(l.fails) > lockoutMax {
		t.Fatalf("lockout tracks %d emails, limit %d", len(l.fails), lockoutMax)
	}
	if l.locked("victim@example.com", now) != lockoutWindow {
		t.Fatal("pruning unlocked a locked email")
	}
	// Stale entries go first once the window has passed.
	l.fail("fresh@example.com", now.Add(lockoutWindow))
	l.fail("fresh2@example.com", now.Add(lockoutWindow))
	if len(l.fails) > 3 {
		t.Fatalf("stale entries kept: %d", len(l.fails))
	}
	l.clear("fresh@example.com")
	if l.locked("fresh@example.com", now) != 0 || l.locked("nobody@example.com", now) != 0 {
		t.Fatal("cleared or unknown email is locked")
	}
}

// The per-IP limiter covers password sign-in and the first-run setup.
func TestPasswordRateLimitPerIP(t *testing.T) {
	e := newEnv(t, nil)
	now := time.Now()
	e.p.now = func() time.Time { return now }
	a, b := withRemote("203.0.113.1:5000"), withRemote("203.0.113.2:5000")
	for i := range loginLimit {
		wantErr(t, e.req("POST", "/admin/auth/setup", map[string]any{"email": "x", "password": goodPass}, a), 400, "invalid_request", "email")
		_ = i
	}
	w := e.req("POST", "/admin/auth/setup", map[string]any{"email": superMail, "password": goodPass}, a)
	wantErr(t, w, 429, "rate_limited", "")
	if w.Header().Get("Retry-After") != "300" {
		t.Fatalf("Retry-After = %q", w.Header().Get("Retry-After"))
	}
	if owner, _ := e.st.SuperadminEmail(t.Context()); owner != "" {
		t.Fatal("a rate-limited setup created the owner")
	}
	if w := e.req("POST", "/admin/auth/setup", map[string]any{"email": superMail, "password": goodPass}, b); w.Code != 201 {
		t.Fatalf("setup from another address = %d", w.Code)
	}

	// Sign-in: a different unknown email each time, so no lockout interferes.
	now = now.Add(loginWindow)
	for i := range loginLimit {
		wantErr(t, e.passwordLogin("nobody"+strconv.Itoa(i)+"@example.com", "x", a), 401, "invalid_credentials", "")
	}
	wantErr(t, e.passwordLogin(superMail, goodPass, a), 429, "rate_limited", "")
	// A request that never reaches the handler does not count.
	for range loginLimit + 1 {
		e.req("POST", "/admin/auth/password", map[string]any{"email": superMail, "password": "x"}, b, withHeader("Origin", "https://evil.test"))
	}
	if w := e.passwordLogin(superMail, goodPass, b); w.Code != 200 {
		t.Fatalf("sign-in from another address = %d %s", w.Code, w.Body)
	}
	// A successful sign-in resets the count for its address; the window expires.
	for range loginLimit - 1 {
		e.passwordLogin("nobody@example.org", "x", b)
	}
	now = now.Add(loginWindow)
	if w := e.passwordLogin(superMail, goodPass, a); w.Code != 200 {
		t.Fatalf("sign-in after the window = %d", w.Code)
	}
}

func TestChangePassword(t *testing.T) {
	e := newEnv(t, nil)
	e.owner()
	ctx := t.Context()
	hash, _ := password.Hash(goodPass)
	e.st.AddPortalUser(ctx, memberMail, "member", hash)
	e.st.AddPortalUser(ctx, "sso-only@example.com", "member", "")
	const next = "a brand new password"

	mine := e.sessionOf(e.passwordLogin(memberMail, goodPass))
	other := e.sessionOf(e.passwordLogin(memberMail, goodPass))
	boss := e.sessionOf(e.passwordLogin(superMail, goodPass))
	change := func(s sess, cur, nw any) *httptest.ResponseRecorder {
		return e.req("POST", "/admin/api/password", map[string]any{"current": cur, "new": nw}, s.opt())
	}
	for _, tc := range []struct {
		name     string
		cur, nw  any
		code     int
		err, par string
	}{
		{"wrong current", "not the password", next, 403, "wrong_password", "current"},
		{"short new", goodPass, "too short", 400, "invalid_request", "new"},
		{"long new", goodPass, strings.Repeat("x", 257), 400, "invalid_request", "new"},
		{"missing new", goodPass, "", 400, "invalid_request", "new"},
		{"same as current", goodPass, goodPass, 400, "invalid_request", "new"},
		{"new of the wrong type", goodPass, 1234567890, 400, "invalid_request", "new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantErr(t, change(mine, tc.cur, tc.nw), tc.code, tc.err, tc.par)
		})
	}
	wantErr(t, e.req("POST", "/admin/api/password", map[string]any{"current": goodPass, "new": next}), 401, "admin_login_required", "")
	wantErr(t, e.req("POST", "/admin/api/password", map[string]any{"current": goodPass, "new": next}, withCookie(mine.cookie)), 403, "csrf_required", "")
	if w := e.passwordLogin(memberMail, goodPass); w.Code != 200 {
		t.Fatalf("refused changes altered the password: %d", w.Code)
	}

	// A member changes their own password: this session stays, the others end.
	extra := e.sessionOf(e.passwordLogin(memberMail, goodPass))
	if w := change(mine, goodPass, next); w.Code != 200 {
		t.Fatalf("change = %d %s", w.Code, w.Body)
	}
	if w := e.req("GET", "/admin/api/state", nil, mine.opt()); w.Code != 200 {
		t.Fatalf("the changing session ended: %d", w.Code)
	}
	for name, s := range map[string]sess{"other device": other, "later device": extra} {
		wantErr(t, e.req("GET", "/admin/api/state", nil, s.opt()), 401, "admin_login_required", "")
		_ = name
	}
	if w := e.req("GET", "/admin/api/state", nil, boss.opt()); w.Code != 200 {
		t.Fatalf("another user's session ended: %d", w.Code)
	}
	wantErr(t, e.passwordLogin(memberMail, goodPass), 401, "invalid_credentials", "")
	if w := e.passwordLogin(memberMail, next); w.Code != 200 {
		t.Fatalf("sign-in with the new password = %d", w.Code)
	}
	ev := lastAudit(t, e, "auth.password_changed")
	if ev.ActorEmail != memberMail || ev.ActorRole != "member" || ev.TargetID != memberMail {
		t.Fatalf("auth.password_changed = %+v", ev)
	}
	if dump := auditDump(t, e); strings.Contains(dump, next) || strings.Contains(dump, goodPass) || strings.Contains(dump, "pbkdf2") {
		t.Fatalf("password material in the audit log: %s", dump)
	}

	// An account that signs in through single sign-on has no password to change.
	tok, csrf, _ := e.st.CreateSession(ctx, "sso-only@example.com")
	ssoOnly := sess{&http.Cookie{Name: sessionCookie, Value: tok}, csrf}
	wantErr(t, change(ssoOnly, "", next), 409, "no_password", "")
	if st := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/state", nil, ssoOnly.opt())); st["portalUser"].(map[string]any)["has_password"] != false {
		t.Fatalf("state of a passwordless user = %v", st["portalUser"])
	}

	// Guessing the current password from a stolen session locks the account.
	for range lockoutFails {
		wantErr(t, change(boss, "a guess at it", next), 403, "wrong_password", "current")
	}
	w := change(boss, goodPass, next)
	wantErr(t, w, 429, "too_many_attempts", "")
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("no Retry-After on a locked change")
	}
	if ev := lastAudit(t, e, "auth.lockout"); ev.ActorEmail != superMail {
		t.Fatalf("auth.lockout = %+v", ev)
	}
}

// The owner resets passwords on the Portal access page, and adds people with
// a starting password.
func TestPasswordReset(t *testing.T) {
	e := newEnv(t, nil)
	sup := e.owner()
	const start, reset = "starting password", "reset by the owner"
	w := e.req("POST", "/admin/api/portal-users", map[string]any{"email": memberMail, "role": "member", "password": start}, sup.opt())
	if u := decodeJSON[map[string]any](t, w); w.Code != 201 || u["has_password"] != true || u["role"] != "member" {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	if d := details(t, lastAudit(t, e, "portal_user.add")); d["has_password"] != true || d["password"] != nil {
		t.Fatalf("portal_user.add details = %v", d)
	}
	m1 := e.sessionOf(e.passwordLogin(memberMail, start))
	m2 := e.sessionOf(e.passwordLogin(memberMail, start))

	// Members and admins cannot reset anybody.
	wantErr(t, e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": memberMail, "password": reset}, m1.opt()), 403, "admin_required", "")
	adm := e.session(adminMail)
	wantErr(t, e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": memberMail, "password": reset}, adm.opt()), 403, "superadmin_required", "")
	wantErr(t, e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": "ghost@example.com", "password": reset}, sup.opt()), 404, "not_found", "")

	before := len(auditRows(t, e))
	w = e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": strings.ToUpper(memberMail), "password": reset}, sup.opt())
	if u := decodeJSON[map[string]any](t, w); w.Code != 200 || u["has_password"] != true || u["role"] != "member" || strings.Contains(w.Body.String(), reset) {
		t.Fatalf("reset = %d %s", w.Code, w.Body)
	}
	// One audit row, for the reset alone, naming who did it to whom.
	rows := auditRows(t, e)
	ev := lastAudit(t, e, "portal_user.password_reset")
	if len(rows) != before+1 || ev.ActorEmail != superMail || ev.TargetID != memberMail || len(details(t, ev)) != 1 {
		t.Fatalf("portal_user.password_reset = %+v (%d new rows)", ev, len(rows)-before)
	}
	// Every session of that user ends; the old password is gone.
	for _, s := range []sess{m1, m2} {
		wantErr(t, e.req("GET", "/admin/api/state", nil, s.opt()), 401, "admin_login_required", "")
	}
	wantErr(t, e.passwordLogin(memberMail, start), 401, "invalid_credentials", "")
	if w := e.passwordLogin(memberMail, reset); w.Code != 200 {
		t.Fatalf("sign-in with the reset password = %d", w.Code)
	}

	// A reset together with a role change writes both events.
	w = e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": memberMail, "role": "admin", "password": start}, sup.opt())
	if u := decodeJSON[map[string]any](t, w); w.Code != 200 || u["role"] != "admin" {
		t.Fatalf("role and password = %d %s", w.Code, w.Body)
	}
	if got := len(auditRows(t, e)); got != before+4 { // reset, sign-in, update, reset
		t.Fatalf("audit rows = %d, want %d: %s", got, before+4, auditDump(t, e))
	}

	// A reset lifts a lockout, so the owner can let somebody back in.
	for range lockoutFails {
		e.passwordLogin(memberMail, "not the password")
	}
	wantErr(t, e.passwordLogin(memberMail, start), 429, "too_many_attempts", "")
	e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": memberMail, "password": reset}, sup.opt())
	if w := e.passwordLogin(memberMail, reset); w.Code != 200 {
		t.Fatalf("sign-in after a reset during a lockout = %d", w.Code)
	}

	// The owner resets their own password here too and stays signed in, but
	// nothing else about the owner can change.
	elsewhere := e.sessionOf(e.passwordLogin(superMail, goodPass))
	if w := e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": superMail, "password": reset}, sup.opt()); w.Code != 200 {
		t.Fatalf("owner self-reset = %d %s", w.Code, w.Body)
	}
	if w := e.req("GET", "/admin/api/state", nil, sup.opt()); w.Code != 200 {
		t.Fatalf("owner signed out by their own reset: %d", w.Code)
	}
	wantErr(t, e.req("GET", "/admin/api/state", nil, elsewhere.opt()), 401, "admin_login_required", "")
	wantErr(t, e.req("PATCH", "/admin/api/portal-users", map[string]any{"email": superMail, "password": reset, "active": false}, sup.opt()), 400, "invalid_request", "email")

	// Re-granting an existing person with a password resets it as well.
	w = e.req("POST", "/admin/api/portal-users", map[string]any{"email": memberMail, "role": "member", "password": "granted once more"}, sup.opt())
	if u := decodeJSON[map[string]any](t, w); w.Code != 200 || u["role"] != "member" {
		t.Fatalf("re-grant with a password = %d %s", w.Code, w.Body)
	}
	if w := e.passwordLogin(memberMail, "granted once more"); w.Code != 200 {
		t.Fatalf("sign-in after a re-grant = %d", w.Code)
	}
	if dump := auditDump(t, e); strings.Contains(dump, reset) || strings.Contains(dump, start) || strings.Contains(dump, "granted once more") ||
		strings.Contains(dump, "pbkdf2") {
		t.Fatalf("password material in the audit log: %s", dump)
	}
}

// A person without a password can only be added while single sign-on is on.
func TestAddPersonWithoutPassword(t *testing.T) {
	e := newEnv(t, nil)
	sup := e.owner()
	body := map[string]any{"email": "sso-only@example.com", "role": "member"}
	wantErr(t, e.req("POST", "/admin/api/portal-users", body, sup.opt()), 400, "invalid_request", "password")
	if err := e.st.PutSignIn(t.Context(), e.signIn()); err != nil {
		t.Fatal(err)
	}
	w := e.req("POST", "/admin/api/portal-users", body, sup.opt())
	if u := decodeJSON[store.PortalUser](t, w); w.Code != 201 || u.HasPassword || u.Role != "member" {
		t.Fatalf("add without a password = %d %s", w.Code, w.Body)
	}
	wantErr(t, e.passwordLogin("sso-only@example.com", ""), 401, "invalid_credentials", "")
	// They sign in through the provider instead.
	if w := e.login(func(c map[string]any) { c["email"] = "sso-only@example.com" }); cookie(w, sessionCookie) == nil {
		t.Fatalf("single sign-on for a passwordless person = %q", w.Header().Get("Location"))
	}
}
