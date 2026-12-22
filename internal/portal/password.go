package portal

import (
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/password"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// ---------- email and password sign-in ----------
//
// Passwords are always on. The first visitor creates the owner (superadmin)
// account; after that the owner adds people on the Portal access page. A
// password or its hash is never logged or audited: only the events are.

const (
	lockoutFails  = 5                // wrong passwords before an email is locked
	lockoutWindow = 15 * time.Minute // how long failures are counted, and how long a lock lasts
	lockoutMax    = 10_000           // emails tracked at once
)

// failures counts the wrong passwords tried for one email.
type failures struct {
	n     int
	first time.Time // start of the counting window
	until time.Time // locked until then (zero = not locked)
}

func (f *failures) stale(now time.Time) bool {
	return !now.Before(f.until) && now.Sub(f.first) >= lockoutWindow
}

// lockout locks an email for lockoutWindow after lockoutFails wrong
// passwords. It lives in memory (a restart forgives everyone) and tracks at
// most lockoutMax emails. Unknown emails are counted like real ones, so a
// lock says nothing about whether an account exists.
type lockout struct {
	mu    sync.Mutex
	fails map[string]*failures
}

// locked returns how long email stays locked (0 = it is not).
func (l *lockout) locked(email string, now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if f := l.fails[email]; f != nil && now.Before(f.until) {
		return f.until.Sub(now)
	}
	return 0
}

// fail records a wrong password for email and reports whether this one
// locked it.
func (l *lockout) fail(email string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	f := l.fails[email]
	if f == nil || f.stale(now) {
		if len(l.fails) >= lockoutMax {
			l.prune(now)
		}
		f = &failures{first: now}
		l.fails[email] = f
	}
	if f.n++; f.n < lockoutFails {
		return false
	}
	f.n, f.first, f.until = 0, now, now.Add(lockoutWindow)
	return true
}

// prune makes room: stale entries go first, then, if the map is still full,
// entries that are not locked, and as a last resort anything.
func (l *lockout) prune(now time.Time) {
	for k, f := range l.fails {
		if f.stale(now) {
			delete(l.fails, k)
		}
	}
	for _, lockedToo := range []bool{false, true} {
		for k, f := range l.fails {
			if len(l.fails) < lockoutMax {
				return
			}
			if lockedToo || !now.Before(f.until) {
				delete(l.fails, k)
			}
		}
	}
}

func (l *lockout) clear(email string) {
	l.mu.Lock()
	delete(l.fails, email)
	l.mu.Unlock()
}

// tooMany is a 429 that tells the client when to come back.
func tooMany(w http.ResponseWriter, code string, wait time.Duration, format string, a ...any) error {
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(wait.Seconds())))))
	return core.Errf(http.StatusTooManyRequests, code, format, a...)
}

func minutes(d time.Duration) string {
	if m := int(math.Ceil(d.Minutes())); m > 1 {
		return fmt.Sprintf("%d minutes", m)
	}
	return "a minute"
}

// wrongPassword counts a wrong password for email. The lock it may cause is
// audited only when the email is a real portal user: sign-in needs no
// session, and an anonymous client must not be able to grow the never-pruned
// audit log at will.
func (p *Portal) wrongPassword(r *http.Request, email string, known bool, s *store.Session) {
	if !p.lockout.fail(email, p.now()) {
		return
	}
	p.log.Warn("portal: sign-in locked after repeated wrong passwords", "email", email, "ip", clientIP(r), "known", known)
	if known {
		a := actorOf(r, s)
		a.Email = email
		p.record(r.Context(), a, "auth.lockout", "portal_user", email,
			fmt.Sprintf("Sign-in for %s locked for %s after %d wrong passwords", email, minutes(lockoutWindow), lockoutFails),
			map[string]any{"wrong_passwords": lockoutFails, "locked_minutes": int(lockoutWindow.Minutes())})
	}
}

// credentials is the body of the two sign-in endpoints.
type credentials struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

func invalidPassword(param string) error {
	return invalidParam(param, "Use a password of %d to %d characters.", password.MinLength, password.MaxLength)
}

// startSession opens an 8-hour session for u, sets its cookie and audits the
// sign-in. method is how they proved who they are (password or oidc). The
// CSRF token is delivered by GET /admin/api/state.
func (p *Portal) startSession(w http.ResponseWriter, r *http.Request, email, role, method string) error {
	ctx := r.Context()
	token, _, err := p.st.CreateSession(ctx, email)
	if err != nil {
		return err
	}
	if err := p.st.TouchLogin(ctx, email); err != nil {
		p.log.Warn("portal: record last sign-in", "err", err)
	}
	p.limiter.reset(clientIP(r))
	p.setCookie(w, sessionCookie, token, "/admin", int(store.SessionTTL.Seconds()), http.SameSiteStrictMode)
	p.log.Info("portal: signed in", "email", email, "method", method)
	p.record(ctx, actorOf(r, &store.Session{Email: email, Role: role}), "auth.login", "portal_user", email,
		fmt.Sprintf("%s signed in as %s", email, role), map[string]any{"role": role, "method": method})
	return nil
}

// authStatus tells the sign-in screen what to show: the first-run owner
// form, and whether an OpenID Connect button exists.
func (p *Portal) authStatus(w http.ResponseWriter, r *http.Request) {
	owner, err := p.st.SuperadminEmail(r.Context())
	if err != nil {
		writeErr(w, p.log, err)
		return
	}
	si, err := p.st.GetSignIn(r.Context())
	if err != nil {
		writeErr(w, p.log, err)
		return
	}
	oidc := map[string]any{"enabled": false, "label": defaultSignInLabel}
	if si != nil {
		oidc["enabled"], oidc["label"] = true, si.Label
	}
	writeJSON(w, http.StatusOK, map[string]any{"setup_required": owner == "", "oidc": oidc})
}

// setup is the first run: it creates the owner account and signs it in.
// Once an owner exists it answers 409, also when two setups race (the store
// checks and inserts in one transaction).
func (p *Portal) setup(w http.ResponseWriter, r *http.Request) error {
	var b credentials
	if err := decode(w, r, &b); err != nil {
		return err
	}
	if !p.limiter.allow(clientIP(r), p.now()) {
		return tooMany(w, "rate_limited", loginWindow, "Too many attempts from this address. Wait a few minutes and try again.")
	}
	ctx := r.Context()
	if owner, err := p.st.SuperadminEmail(ctx); err != nil {
		return err
	} else if owner != "" {
		return &store.ValidationError{Status: http.StatusConflict, Code: "setup_complete", Message: "This gateway already has an owner. Sign in instead."}
	}
	email := strings.ToLower(strings.TrimSpace(b.Email))
	if !emailShape(email) {
		return invalidParam("email", "Enter a valid email address.")
	}
	hash, err := password.Hash(b.Password)
	if err != nil {
		return invalidPassword("password")
	}
	if err := p.st.CreateOwner(ctx, email, hash); err != nil {
		return err
	}
	p.record(ctx, actorOf(r, &store.Session{Email: email, Role: "superadmin"}), "auth.setup", "portal_user", email,
		"Created the owner account "+email, map[string]any{"email": email, "role": "superadmin"})
	if err := p.startSession(w, r, email, "superadmin", "password"); err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, map[string]string{"email": email, "role": "superadmin"})
	return nil
}

// passwordLogin signs in with an email and password. An unknown email, a
// wrong password, a disabled account and an account without a password all
// get the same 401, after the same hashing work.
func (p *Portal) passwordLogin(w http.ResponseWriter, r *http.Request) error {
	var b credentials
	if err := decode(w, r, &b); err != nil {
		return err
	}
	now := p.now()
	if !p.limiter.allow(clientIP(r), now) {
		return tooMany(w, "rate_limited", loginWindow, "Too many sign-in attempts from this address. Wait a few minutes and try again.")
	}
	email := strings.ToLower(strings.TrimSpace(b.Email))
	denied := core.Errf(http.StatusUnauthorized, "invalid_credentials", "That email and password do not match.")
	if !emailShape(email) {
		password.Waste(b.Password)
		return denied
	}
	if wait := p.lockout.locked(email, now); wait > 0 {
		return tooMany(w, "too_many_attempts", wait, "Too many wrong passwords for this email. Try again in %s.", minutes(wait))
	}
	ctx := r.Context()
	hash, active, known, err := p.st.PortalPassword(ctx, email)
	if err != nil {
		return err
	}
	ok := false
	if hash != "" {
		ok = password.Verify(hash, b.Password)
	} else {
		password.Waste(b.Password)
	}
	if !ok || !active {
		p.wrongPassword(r, email, known, nil)
		return denied
	}
	u, err := p.st.GetPortalUser(ctx, email)
	if err != nil {
		return err
	}
	if u == nil || !u.Active {
		return denied
	}
	p.lockout.clear(email)
	if err := p.startSession(w, r, u.Email, u.Role, "password"); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"email": u.Email, "role": u.Role})
	return nil
}

// changePassword lets any signed-in user, members included, replace their
// own password. It ends their other sessions.
func (p *Portal) changePassword(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	var b struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if err := decode(w, r, &b); err != nil {
		return err
	}
	if wait := p.lockout.locked(s.Email, p.now()); wait > 0 {
		return tooMany(w, "too_many_attempts", wait, "Too many wrong passwords. Try again in %s.", minutes(wait))
	}
	ctx := r.Context()
	hash, _, _, err := p.st.PortalPassword(ctx, s.Email)
	if err != nil {
		return err
	}
	if hash == "" {
		return core.Errf(http.StatusConflict, "no_password", "This account signs in through single sign-on and has no password. Ask the gateway owner to set one.")
	}
	if password.Check(b.New) != nil {
		return invalidPassword("new")
	}
	if !password.Verify(hash, b.Current) {
		p.wrongPassword(r, s.Email, true, s)
		e := core.Errf(http.StatusForbidden, "wrong_password", "The current password is not right.")
		e.Param = "current"
		return e
	}
	if b.New == b.Current {
		return invalidParam("new", "Choose a password that differs from the current one.")
	}
	next, err := password.Hash(b.New)
	if err != nil {
		return invalidPassword("new")
	}
	keep := ""
	if c, err := r.Cookie(sessionCookie); err == nil {
		keep = c.Value
	}
	if err := p.st.SetPortalPassword(ctx, s.Email, next, keep); err != nil {
		return err
	}
	p.lockout.clear(s.Email)
	p.audit(r, s, "auth.password_changed", "portal_user", s.Email, s.Email+" changed their password", nil)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return nil
}
