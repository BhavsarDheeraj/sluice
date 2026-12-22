package portal

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// ---------- sign-in settings (superadmin only, enforced by the route) ----------
//
// GET, PUT and DELETE /admin/api/signin manage the optional OpenID Connect
// provider. The client secret is write-only: it is stored encrypted and no
// response or audit row ever carries it.

const (
	defaultSignInLabel = "Continue with SSO"
	maxSignInDomains   = 50
)

var domainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// signInView is the settings as the Settings page sees them.
type signInView struct {
	Enabled        bool     `json:"enabled"`
	Issuer         string   `json:"issuer"`
	ClientID       string   `json:"client_id"`
	HasSecret      bool     `json:"has_secret"`
	Label          string   `json:"label"`
	AllowedDomains []string `json:"allowed_domains"`
	// RedirectURI is what to register with the provider.
	RedirectURI string `json:"redirect_uri"`
	// PasswordlessUsers counts active accounts that can only sign in through
	// the provider, and so lose access if it is removed.
	PasswordlessUsers int `json:"passwordless_users"`
}

func (p *Portal) viewSignIn(r *http.Request) (signInView, error) {
	v := signInView{Label: defaultSignInLabel, AllowedDomains: []string{}, RedirectURI: p.publicOrigin(r) + callbackPath}
	si, err := p.st.GetSignIn(r.Context())
	if err != nil {
		return v, err
	}
	if si != nil {
		v.Enabled, v.Issuer, v.ClientID, v.HasSecret, v.Label = true, si.Issuer, si.ClientID, si.ClientSecret != "", si.Label
		v.AllowedDomains = append(v.AllowedDomains, si.AllowedDomains...)
	}
	users, err := p.st.ListPortalUsers(r.Context())
	if err != nil {
		return v, err
	}
	for _, u := range users {
		if u.Active && !u.HasPassword {
			v.PasswordlessUsers++
		}
	}
	return v, nil
}

func (p *Portal) getSignIn(w http.ResponseWriter, r *http.Request, _ *store.Session) error {
	v, err := p.viewSignIn(r)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

// domainList accepts a JSON array of domains or one comma-separated string.
type domainList []string

func (d *domainList) UnmarshalJSON(b []byte) error {
	var list []string
	if err := json.Unmarshal(b, &list); err != nil {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		list = strings.Split(s, ",")
	}
	*d = list
	return nil
}

// checkIssuer validates an issuer URL: https, or http on this machine only,
// because the client secret and the tokens travel to it.
func checkIssuer(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if raw == "" || len(raw) > 500 || err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		!(u.Scheme == "https" || u.Scheme == "http" && isLoopbackHost(u.Hostname())) {
		return "", invalidParam("issuer", "Enter the issuer as an https URL without query or fragment, like https://accounts.example.com.")
	}
	return raw, nil
}

func isLoopbackHost(h string) bool { return h == "localhost" || h == "127.0.0.1" || h == "::1" }

func cleanDomains(in []string) ([]string, error) {
	out := []string{}
	for _, d := range in {
		d = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(d)), "@")
		if d == "" || slices.Contains(out, d) {
			continue
		}
		if len(d) > 253 || !domainRe.MatchString(d) {
			return nil, invalidParam("allowed_domains", "%q is not a domain name like example.com.", clipText(d, 60))
		}
		out = append(out, d)
	}
	if len(out) > maxSignInDomains {
		return nil, invalidParam("allowed_domains", "List at most %d domains.", maxSignInDomains)
	}
	return out, nil
}

func clipText(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
}

func (p *Portal) putSignIn(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	var b struct {
		Issuer         string     `json:"issuer"`
		ClientID       string     `json:"client_id"`
		ClientSecret   string     `json:"client_secret"`
		Label          string     `json:"label"`
		AllowedDomains domainList `json:"allowed_domains"`
	}
	if err := decode(w, r, &b); err != nil {
		return err
	}
	issuer, err := checkIssuer(b.Issuer)
	if err != nil {
		return err
	}
	in := store.SignIn{Issuer: issuer, ClientID: strings.TrimSpace(b.ClientID), ClientSecret: strings.TrimSpace(b.ClientSecret),
		Label: strings.TrimSpace(b.Label)}
	if in.ClientID == "" || len(in.ClientID) > 255 || hasControl(in.ClientID) {
		return invalidParam("client_id", "Enter the client ID the provider gave this gateway.")
	}
	if len(in.ClientSecret) > 1024 || hasControl(in.ClientSecret) {
		return invalidParam("client_secret", "The client secret is too long or has control characters.")
	}
	if in.Label == "" {
		in.Label = defaultSignInLabel
	}
	if len([]rune(in.Label)) > 40 || hasControl(in.Label) {
		return invalidParam("label", "Keep the button label to 40 characters.")
	}
	if in.AllowedDomains, err = cleanDomains(b.AllowedDomains); err != nil {
		return err
	}
	ctx := r.Context()
	before, err := p.st.GetSignIn(ctx)
	if err != nil {
		return err
	}
	// The stored secret belongs to the stored issuer. Sending it to another
	// one would hand it to whoever runs that server, so a new issuer needs
	// the secret typed again.
	if in.ClientSecret == "" && (before == nil || before.ClientSecret == "" || before.Issuer != in.Issuer) {
		return invalidParam("client_secret", "Enter the client secret for this issuer.")
	}
	if err := p.st.PutSignIn(ctx, in); err != nil {
		return err
	}
	p.forgetOIDC()
	d := map[string]any{"issuer": in.Issuer, "client_id": in.ClientID, "label": in.Label, "allowed_domains": in.AllowedDomains,
		"secret_changed": in.ClientSecret != ""}
	if before == nil {
		p.audit(r, s, "signin.enable", "signin", "oidc", "Turned on single sign-on through "+in.Issuer, d)
	} else {
		d["previous_issuer"] = before.Issuer
		p.audit(r, s, "signin.update", "signin", "oidc", "Changed the single sign-on settings ("+in.Issuer+")", d)
	}
	return p.getSignIn(w, r, s)
}

func (p *Portal) deleteSignIn(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	before, err := p.st.GetSignIn(r.Context())
	if err != nil {
		return err
	}
	if _, err := p.st.DeleteSignIn(r.Context()); err != nil {
		return err
	}
	p.forgetOIDC()
	if before != nil {
		p.audit(r, s, "signin.disable", "signin", "oidc", "Turned off single sign-on through "+before.Issuer,
			map[string]any{"issuer": before.Issuer, "client_id": before.ClientID})
	}
	return p.getSignIn(w, r, s)
}

// testSignIn fetches an issuer's discovery document and reports whether the
// gateway can use it. The issuer comes from the body, so settings can be
// tested before they are saved; without one the saved issuer is tested.
func (p *Portal) testSignIn(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	var b struct {
		Issuer string `json:"issuer"`
	}
	if err := decode(w, r, &b); err != nil {
		return err
	}
	if strings.TrimSpace(b.Issuer) == "" {
		si, err := p.st.GetSignIn(r.Context())
		if err != nil {
			return err
		}
		if si == nil {
			return invalidParam("issuer", "Enter an issuer URL to test.")
		}
		b.Issuer = si.Issuer
	}
	issuer, err := checkIssuer(b.Issuer)
	if err != nil {
		return err
	}
	res := map[string]any{"ok": true, "issuer": issuer}
	provider, err := p.discover(issuer)
	if err != nil {
		msg := discoveryError(err)
		p.log.Warn("portal: oidc discovery test failed", "issuer", issuer, "err", msg)
		res["ok"], res["error"] = false, msg
	} else {
		ep := provider.Endpoint()
		res["authorization_endpoint"], res["token_endpoint"] = ep.AuthURL, ep.TokenURL
		if ep.AuthURL == "" || ep.TokenURL == "" {
			res["ok"], res["error"] = false, "The discovery document names no authorization or token endpoint."
		}
	}
	outcome := "passed"
	if res["ok"] != true {
		outcome = "failed"
	}
	p.audit(r, s, "signin.test", "signin", "oidc", fmt.Sprintf("Tested single sign-on discovery for %s: %s", issuer, outcome),
		map[string]any{"issuer": issuer, "ok": res["ok"]})
	writeJSON(w, http.StatusOK, res)
	return nil
}

// statusBody matches the error go-oidc makes of a non-200 answer: the status
// line followed by the response body.
var statusBody = regexp.MustCompile(`^(\d{3} [A-Za-z -]+): `)

// discoveryError is a discovery failure in words fit to show: without the
// response body, which may come from a server that is not a provider at all.
func discoveryError(err error) string {
	msg := strings.TrimPrefix(err.Error(), "oidc discovery: ")
	if m := statusBody.FindStringSubmatch(msg); m != nil {
		return "The issuer answered " + m[1] + " for its discovery document."
	}
	return clipText(msg, 300)
}

// oidcEnabled reports whether people can sign in through a provider, which
// is what makes an account without a password usable.
func (p *Portal) oidcEnabled(r *http.Request) (bool, error) {
	si, err := p.st.GetSignIn(r.Context())
	return si != nil, err
}
