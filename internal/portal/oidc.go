package portal

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// ---------- optional sign-in through OpenID Connect ----------
//
// The owner may connect any OpenID Connect provider on the Settings page.
// The portal then offers an authorization-code flow with PKCE (S256), state
// and a nonce next to the password form. The provider says who somebody is;
// the Portal access page (plus, optionally, a list of email domains) says
// whether they may come in.

var emailRe = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)

func emailShape(e string) bool { return len(e) <= 254 && emailRe.MatchString(e) }

// oidcClient is a provider discovered from one version of the settings.
type oidcClient struct {
	settings store.SignIn
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
}

func (c *oidcClient) oauth(redirectURI string) *oauth2.Config {
	ep := c.provider.Endpoint()
	ep.AuthStyle = tokenAuthStyle(c.provider)
	return &oauth2.Config{ClientID: c.settings.ClientID, ClientSecret: c.settings.ClientSecret, RedirectURL: redirectURI,
		Endpoint: ep, Scopes: []string{oidc.ScopeOpenID, "email", "profile"}}
}

// tokenAuthStyle picks how the client secret is sent to the token endpoint
// from the discovery document: HTTP Basic, the OpenID Connect default, unless
// the provider lists only the form-field method. Choosing up front, instead
// of letting oauth2 probe, means a code is never redeemed twice.
func tokenAuthStyle(p *oidc.Provider) oauth2.AuthStyle {
	var doc struct {
		Methods []string `json:"token_endpoint_auth_methods_supported"`
	}
	if p.Claims(&doc) == nil && len(doc.Methods) > 0 && !slices.Contains(doc.Methods, "client_secret_basic") &&
		slices.Contains(doc.Methods, "client_secret_post") {
		return oauth2.AuthStyleInParams
	}
	return oauth2.AuthStyleInHeader
}

var errOIDCOff = errors.New("oidc sign-in is not configured")

// oidcProvider returns the client for the saved settings, or errOIDCOff when
// there are none. Discovery runs on first use and again whenever the issuer,
// client id or secret changed, so new settings apply without a restart.
func (p *Portal) oidcProvider(ctx context.Context) (*oidcClient, error) {
	si, err := p.st.GetSignIn(ctx)
	if err != nil {
		return nil, err
	}
	if si == nil {
		return nil, errOIDCOff
	}
	p.oidcMu.Lock()
	defer p.oidcMu.Unlock()
	// The label and the allowed domains need no new discovery.
	if c := p.oidc; c != nil && c.settings.Issuer == si.Issuer && c.settings.ClientID == si.ClientID && c.settings.ClientSecret == si.ClientSecret {
		return &oidcClient{settings: *si, provider: c.provider, verifier: c.verifier}, nil
	}
	provider, err := p.discover(si.Issuer)
	if err != nil {
		return nil, err
	}
	p.oidc = &oidcClient{settings: *si, provider: provider,
		verifier: provider.Verifier(&oidc.Config{ClientID: si.ClientID, Now: func() time.Time { return p.now() }})}
	return p.oidc, nil
}

// discover fetches the issuer's discovery document. The provider keeps the
// context for later key fetches, so it must not be a request's context; the
// HTTP client's own timeout bounds every call.
func (p *Portal) discover(issuer string) (*oidc.Provider, error) {
	provider, err := oidc.NewProvider(oidc.ClientContext(context.Background(), p.httpClient), issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc discovery: %w", err)
	}
	return provider, nil
}

// forgetOIDC drops the discovered provider after the settings changed.
func (p *Portal) forgetOIDC() {
	p.oidcMu.Lock()
	p.oidc = nil
	p.oidcMu.Unlock()
}

func randToken(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (p *Portal) authRedirect(w http.ResponseWriter, r *http.Request, location string, status int) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, location, status)
}

func (p *Portal) setCookie(w http.ResponseWriter, name, value, path string, maxAge int, sameSite http.SameSite) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: path, MaxAge: maxAge, HttpOnly: true,
		SameSite: sameSite, Secure: p.cfg.SecureCookies()})
}

// login starts an authorization-code + PKCE (S256) flow with a nonce.
func (p *Portal) login(w http.ResponseWriter, r *http.Request) {
	if si, err := p.st.GetSignIn(r.Context()); err == nil && si == nil {
		p.authRedirect(w, r, "/platform?auth_error=unconfigured", http.StatusSeeOther)
		return
	}
	// Keep cookies on the canonical host the redirect URI names.
	if po := p.cfg.PublicURL; po != "" && p.requestOrigin(r) != po {
		p.authRedirect(w, r, po+"/admin/auth/login", http.StatusSeeOther)
		return
	}
	if !p.limiter.allow(clientIP(r), p.now()) {
		p.authRedirect(w, r, "/platform?auth_error=rate_limited", http.StatusSeeOther)
		return
	}
	c, err := p.oidcProvider(r.Context())
	if err != nil {
		p.log.Error("portal: oidc provider", "err", err)
		p.authRedirect(w, r, "/platform?auth_error=unavailable", http.StatusSeeOther)
		return
	}
	state, nonce, verifier := randToken(32), randToken(32), oauth2.GenerateVerifier()
	if err := p.st.PutOIDCTransaction(r.Context(), hashHex(state), nonce, verifier, p.now().Add(oidcTTL).UnixMilli()); err != nil {
		p.log.Error("portal: store oidc transaction", "err", err)
		p.authRedirect(w, r, "/platform?auth_error=unavailable", http.StatusSeeOther)
		return
	}
	p.setCookie(w, stateCookie, state, "/admin/auth", int(oidcTTL.Seconds()), http.SameSiteLaxMode)
	p.authRedirect(w, r, c.oauth(p.publicOrigin(r)+callbackPath).AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)),
		http.StatusFound)
}

// callback finishes the flow, verifies the id_token, authorizes the portal
// user and starts a session.
func (p *Portal) callback(w http.ResponseWriter, r *http.Request) {
	p.setCookie(w, stateCookie, "", "/admin/auth", -1, http.SameSiteLaxMode)
	u, err := p.completeLogin(r)
	if err != nil {
		p.log.Warn("portal: sign-in rejected", "reason", err.Error(), "ip", clientIP(r))
		// Refusals after a real IdP round trip are audited. Earlier ones
		// (a bad or replayed state) need no login and are only logged, so an
		// anonymous client cannot grow the never-pruned audit log at will.
		code := "failed"
		if d, ok := errors.AsType[*denial](err); ok {
			a := actorOf(r, nil)
			a.Email = d.email
			p.record(r.Context(), a, "auth.denied", "portal_user", d.email, "Sign-in refused: "+d.reason(),
				map[string]any{"reason": d.reason(), "method": "oidc"})
			if d.code != "" {
				code = d.code
			}
		} else if errors.Is(err, errOIDCOff) {
			code = "unconfigured"
		}
		p.authRedirect(w, r, "/platform?auth_error="+code, http.StatusSeeOther)
		return
	}
	if err := p.startSession(w, r, u.Email, u.Role, "oidc"); err != nil {
		p.log.Error("portal: create session", "err", err)
		p.authRedirect(w, r, "/platform?auth_error=unavailable", http.StatusSeeOther)
		return
	}
	p.authRedirect(w, r, "/platform", http.StatusSeeOther)
}

// looseBool reads a boolean that some providers send as a string.
type looseBool bool

func (b *looseBool) UnmarshalJSON(d []byte) error {
	switch strings.ToLower(strings.Trim(string(d), `"`)) {
	case "true":
		*b = true
	case "false":
		*b = false
	default:
		return errors.New("not a boolean")
	}
	return nil
}

// idClaims are the standard claims the portal reads. The subject and issuer
// come from the verified token itself.
type idClaims struct {
	Email             string     `json:"email"`
	PreferredUsername string     `json:"preferred_username"`
	EmailVerified     *looseBool `json:"email_verified"`
}

// email is the address the claims name, lowercased: the email claim, or
// preferred_username when there is no email claim and it is shaped like one.
func (cl idClaims) email() string {
	if e := strings.ToLower(strings.TrimSpace(cl.Email)); e != "" {
		return e
	}
	if e := strings.ToLower(strings.TrimSpace(cl.PreferredUsername)); emailShape(e) {
		return e
	}
	return ""
}

// denial is a sign-in refused after the transaction was consumed, so after a
// real round trip through the provider. email is set once the claims named
// one; code is what the sign-in screen is told ("" = a generic failure).
type denial struct {
	email string
	code  string
	err   error
}

func (d *denial) Error() string { return d.err.Error() }
func (d *denial) Unwrap() error { return d.err }

// reason is a short cause for the audit log: the error up to its first
// detail, which never carries tokens or codes.
func (d *denial) reason() string {
	msg := d.err.Error()
	if i := strings.IndexAny(msg, ":("); i > 0 {
		msg = msg[:i]
	}
	msg = strings.TrimSpace(msg)
	if len(msg) > 100 {
		msg = msg[:100]
	}
	return msg
}

func (p *Portal) completeLogin(r *http.Request) (*store.PortalUser, error) {
	q := r.URL.Query()
	state := q.Get("state")
	c, err := r.Cookie(stateCookie)
	if err != nil || !equalSecret(state, c.Value) {
		return nil, errors.New("state mismatch")
	}
	if q.Has("error") {
		return nil, fmt.Errorf("idp error %.100q", q.Get("error"))
	}
	code := q.Get("code")
	if code == "" || len(code) > 4096 || strings.ContainsFunc(code, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return nil, errors.New("invalid code")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	oc, err := p.oidcProvider(ctx)
	if err != nil {
		return nil, err
	}
	nonce, verifier, ok, err := p.st.TakeOIDCTransaction(ctx, hashHex(state))
	if err != nil || !ok {
		return nil, fmt.Errorf("unknown or expired transaction (err=%v)", err)
	}
	return p.exchange(ctx, r, oc, code, nonce, verifier)
}

// exchange redeems the code, verifies the id_token and authorizes its
// claims. Every failure is a *denial.
func (p *Portal) exchange(ctx context.Context, r *http.Request, oc *oidcClient, code, nonce, verifier string) (*store.PortalUser, error) {
	ctx = oidc.ClientContext(ctx, p.httpClient)
	tok, err := oc.oauth(p.publicOrigin(r)+callbackPath).Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, &denial{err: fmt.Errorf("token exchange: %w", err)}
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return nil, &denial{err: errors.New("no id_token")}
	}
	idt, err := oc.verifier.Verify(ctx, raw)
	if err != nil {
		return nil, &denial{err: fmt.Errorf("id_token: %w", err)}
	}
	if !equalSecret(idt.Nonce, nonce) {
		return nil, &denial{err: errors.New("nonce mismatch")}
	}
	var cl idClaims
	if err := idt.Claims(&cl); err != nil {
		return nil, &denial{err: fmt.Errorf("claims: %w", err)}
	}
	return p.authorize(r, oc.settings, idt.Issuer, idt.Subject, cl)
}

// authorize decides whether the verified identity may sign in: somebody
// already on the Portal access page, or, when the owner listed email domains,
// anyone with an address on one of them (a first-timer joins as a read-only
// member). The (issuer, subject) pair is bound to the portal user on the
// first sign-in and must match afterwards.
func (p *Portal) authorize(r *http.Request, si store.SignIn, issuer, subject string, cl idClaims) (*store.PortalUser, error) {
	ctx := r.Context()
	email := cl.email()
	deny := func(code, format string, a ...any) (*store.PortalUser, error) {
		return nil, &denial{email: email, code: code, err: fmt.Errorf(format, a...)}
	}
	switch {
	case !emailShape(email):
		email = ""
		return deny("no_email", "no email claim")
	case cl.EmailVerified != nil && !bool(*cl.EmailVerified):
		return deny("email_unverified", "email not verified")
	case subject == "":
		return deny("", "missing subject")
	}
	u, err := p.st.GetPortalUser(ctx, email)
	if err != nil {
		return deny("", "portal user: %w", err)
	}
	if u == nil {
		domain := email[strings.LastIndexByte(email, '@')+1:]
		if !slices.Contains(si.AllowedDomains, domain) {
			return deny("no_access", "no portal access")
		}
		created, err := p.st.EnsureMember(ctx, email)
		if err != nil {
			return deny("", "portal user: %w", err)
		}
		if u, err = p.st.GetPortalUser(ctx, email); err != nil || u == nil {
			return deny("", "portal user: %v", err)
		}
		if created {
			p.record(ctx, actorOf(r, &store.Session{Email: u.Email, Role: u.Role}), "portal_user.join", "portal_user", u.Email,
				fmt.Sprintf("%s joined as a read-only member through single sign-on (@%s is an allowed domain)", u.Email, domain),
				map[string]any{"email": u.Email, "role": u.Role, "domain": domain})
		}
	}
	if !u.Active {
		return deny("no_access", "portal access removed")
	}
	if err := p.st.BindOIDCIdentity(ctx, email, issuer, subject); err != nil {
		if ve, ok := errors.AsType[*store.ValidationError](err); ok && ve.Code == "identity_mismatch" {
			return deny("identity_mismatch", "identity mismatch")
		}
		return deny("", "bind identity: %w", err)
	}
	return u, nil
}
