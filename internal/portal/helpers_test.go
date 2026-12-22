package portal

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/config"
	"github.com/BhavsarDheeraj/sluice/internal/password"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

const (
	clientID  = "sluice-portal"
	secret    = "client-secret"
	portalURL = "http://localhost:8787"
	redirect  = portalURL + "/admin/auth/callback"
	superMail = "boss@example.com"
	adminMail = "ops@example.com"
	subOne    = "subject-one"
	subTwo    = "subject-two"
	goodPass  = "correct horse battery"
)

// Hashing at the real work factor would take seconds per sign-in under the
// race detector; stored hashes carry their own count, so nothing else changes.
func init() { password.Iterations = 1_000 }

// ---------- fake OpenID Connect provider ----------

type grant struct {
	challenge, nonce string
	mutate           func(map[string]any)
}

// fakeIdP is a generic provider: discovery, JWKS, and a token endpoint that
// checks the client, the redirect URI and the PKCE verifier. The tests play
// the browser at the authorization endpoint.
type fakeIdP struct {
	t        *testing.T
	srv      *httptest.Server
	path     string // issuer path under the server ("" or "/realms/main")
	key      *rsa.PrivateKey
	signWith *rsa.PrivateKey // nil = key
	noIDTok  bool
	postOnly bool   // the token endpoint takes the client secret as form fields only
	redirect string // the redirect URI the token endpoint expects

	mu          sync.Mutex
	codes       map[string]*grant
	next        func(map[string]any) // claim edits for the next authorization
	tokens      int                  // token endpoint calls
	discoveries int                  // discovery document fetches
}

var (
	keyOnce        sync.Once
	rsaKey, rsaAlt *rsa.PrivateKey
)

func newIdP(t *testing.T) *fakeIdP { return newIdPAt(t, "") }

// newIdPAt serves the provider under path, like providers whose issuer is
// not the bare host.
func newIdPAt(t *testing.T, path string) *fakeIdP {
	keyOnce.Do(func() {
		rsaKey, _ = rsa.GenerateKey(rand.Reader, 2048)
		rsaAlt, _ = rsa.GenerateKey(rand.Reader, 2048)
	})
	f := &fakeIdP{t: t, path: path, key: rsaKey, codes: map[string]*grant{}, redirect: redirect}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+path+"/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.discoveries++
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		doc := map[string]any{"issuer": f.issuer(), "authorization_endpoint": f.issuer() + "/authorize",
			"token_endpoint": f.issuer() + "/token", "jwks_uri": f.issuer() + "/keys",
			"response_types_supported": []string{"code"}, "subject_types_supported": []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"}, "code_challenge_methods_supported": []string{"S256"}}
		if f.postOnly {
			doc["token_endpoint_auth_methods_supported"] = []string{"client_secret_post"}
		}
		json.NewEncoder(w).Encode(doc)
	})
	mux.HandleFunc("GET "+path+"/keys", func(w http.ResponseWriter, r *http.Request) {
		pub := f.key.PublicKey
		json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes())}}})
	})
	mux.HandleFunc("GET "+path+"/authorize", f.consent)
	mux.HandleFunc("POST "+path+"/token", f.token)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (f *fakeIdP) issuer() string { return f.srv.URL + f.path }

func (f *fakeIdP) count() (discoveries, tokens int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.discoveries, f.tokens
}

// consent is the authorization endpoint. The fake has no sign-in page: it
// checks the request like a provider would and sends the browser straight
// back with a code bound to the PKCE challenge and nonce.
func (f *fakeIdP) consent(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	for k, want := range map[string]string{"response_type": "code", "client_id": clientID, "redirect_uri": f.redirect,
		"code_challenge_method": "S256", "scope": "openid email profile"} {
		if q.Get(k) != want {
			http.Error(w, fmt.Sprintf("authorize %s = %q, want %q", k, q.Get(k), want), http.StatusBadRequest)
			return
		}
	}
	if len(q.Get("state")) < 43 || len(q.Get("nonce")) < 43 || len(q.Get("code_challenge")) != 43 {
		http.Error(w, "authorize needs state, nonce and an S256 code_challenge", http.StatusBadRequest)
		return
	}
	code := rand.Text()
	f.mu.Lock()
	f.codes[code] = &grant{challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), mutate: f.next}
	f.next = nil
	f.mu.Unlock()
	http.Redirect(w, r, f.redirect+"?"+url.Values{"code": {code}, "state": {q.Get("state")}}.Encode(), http.StatusFound)
}

// authorize plays the browser: it follows the portal's redirect to the
// authorization endpoint and returns the code and state the provider sends
// back. mutate edits the claims of the id_token that code will buy.
func (f *fakeIdP) authorize(location string, mutate func(map[string]any)) (code, state string) {
	f.t.Helper()
	if !strings.HasPrefix(location, f.issuer()+"/authorize?") {
		f.t.Fatalf("authorize location = %q", location)
	}
	f.mu.Lock()
	f.next = mutate
	f.mu.Unlock()
	browser := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := browser.Get(location)
	if err != nil {
		f.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	back, err := url.Parse(res.Header.Get("Location"))
	if res.StatusCode != http.StatusFound || err != nil || !strings.HasPrefix(back.String(), f.redirect+"?") {
		f.t.Fatalf("authorize = %d %q %s", res.StatusCode, res.Header.Get("Location"), body)
	}
	return back.Query().Get("code"), back.Query().Get("state")
}

func (f *fakeIdP) token(w http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	f.mu.Lock()
	f.tokens++
	g := f.codes[r.Form.Get("code")]
	delete(f.codes, r.Form.Get("code"))
	f.mu.Unlock()
	// A client authenticates with HTTP Basic, or with form fields when that
	// is the only method the provider advertises.
	id, sec, basic := r.BasicAuth()
	if f.postOnly {
		id, sec = r.Form.Get("client_id"), r.Form.Get("client_secret")
	}
	if basic == f.postOnly {
		id = ""
	}
	sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
	if g == nil || r.Form.Get("grant_type") != "authorization_code" || id != clientID ||
		sec != secret || r.Form.Get("redirect_uri") != f.redirect || b64(sum[:]) != g.challenge {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid_grant"}`))
		return
	}
	now := time.Now()
	claims := map[string]any{"iss": f.issuer(), "aud": clientID, "iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(time.Hour).Unix(),
		"nonce": g.nonce, "sub": subOne, "email": superMail, "name": "Boss"}
	if g.mutate != nil {
		g.mutate(claims)
	}
	res := map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 3600}
	if !f.noIDTok {
		res["id_token"] = f.sign(claims)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(res)
}

func (f *fakeIdP) sign(claims map[string]any) string {
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"})
	c, _ := json.Marshal(claims)
	in := b64(h) + "." + b64(c)
	sum := sha256.Sum256([]byte(in))
	k := f.key
	if f.signWith != nil {
		k = f.signWith
	}
	sig, err := rsa.SignPKCS1v15(rand.Reader, k, crypto.SHA256, sum[:])
	if err != nil {
		f.t.Fatal(err)
	}
	return in + "." + b64(sig)
}

// ---------- fake router health ----------

type fakeHealth struct {
	mu      sync.Mutex
	health  []AccountHealth
	resets  []string
	ok      bool
	latency int64
	err     error
	catalog ModelCatalog
	refresh []bool
}

func (h *fakeHealth) AvailableModels(_ context.Context, refresh bool) (ModelCatalog, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refresh = append(h.refresh, refresh)
	return h.catalog, nil
}

func (h *fakeHealth) Health() []AccountHealth {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]AccountHealth(nil), h.health...)
}

func (h *fakeHealth) ResetAccount(id string) {
	h.mu.Lock()
	h.resets = append(h.resets, id)
	h.mu.Unlock()
}

func (h *fakeHealth) TestAccount(_ context.Context, _ string) (bool, int64, error) {
	return h.ok, h.latency, h.err
}

// ---------- test environment ----------

type env struct {
	t      *testing.T
	p      *Portal
	st     *store.Store
	mux    *http.ServeMux
	idp    *fakeIdP
	health *fakeHealth
	appID  string // an app created for tests that need one
}

// newEnv builds a portal on an empty store with the given SLUICE_* variables
// (nil = defaults). Nobody exists yet and single sign-on is off.
func newEnv(t *testing.T, vars map[string]string) *env {
	t.Helper()
	cfg, err := config.Parse(func(k string) string { return vars[k] })
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	name := "Test app"
	app, err := st.CreateApp(t.Context(), store.AppInput{Name: &name})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, st: st, mux: http.NewServeMux(), idp: newIdP(t), health: &fakeHealth{}, appID: app.ID}
	e.p = New(cfg, st, e.health, nil)
	e.p.httpClient = e.idp.srv.Client()
	e.p.Register(e.mux)
	return e
}

// signIn is the settings that point the portal at the fake provider.
func (e *env) signIn(domains ...string) store.SignIn {
	return store.SignIn{Issuer: e.idp.issuer(), ClientID: clientID, ClientSecret: secret, Label: "Continue with Example", AllowedDomains: domains}
}

// newOIDCEnv is newEnv with an owner (superMail) and single sign-on set up
// against the fake provider, as the owner would on the Settings page.
func newOIDCEnv(t *testing.T, vars map[string]string, domains ...string) *env {
	t.Helper()
	e := newEnv(t, vars)
	if err := e.st.UpsertSuperadmin(t.Context(), superMail); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PutSignIn(t.Context(), e.signIn(domains...)); err != nil {
		t.Fatal(err)
	}
	if o := vars["SLUICE_PUBLIC_URL"]; o != "" {
		e.idp.redirect = o + "/admin/auth/callback"
	}
	return e
}

// owner runs the first-run setup for superMail with goodPass and returns the
// session it starts.
func (e *env) owner() sess {
	e.t.Helper()
	w := e.req("POST", "/admin/auth/setup", map[string]any{"email": superMail, "password": goodPass})
	if w.Code != http.StatusCreated {
		e.t.Fatalf("setup = %d %s", w.Code, w.Body)
	}
	return e.sessionOf(w)
}

// sessionOf reads the session cookie a sign-in response set and fetches its
// CSRF token from the state endpoint.
func (e *env) sessionOf(w *httptest.ResponseRecorder) sess {
	e.t.Helper()
	c := cookie(w, sessionCookie)
	if c == nil {
		e.t.Fatalf("no session cookie (%d %s)", w.Code, w.Body)
	}
	st := e.req("GET", "/admin/api/state", nil, withCookie(c))
	if st.Code != http.StatusOK {
		e.t.Fatalf("state = %d %s", st.Code, st.Body)
	}
	return sess{c, decodeJSON[map[string]any](e.t, st)["csrf"].(string)}
}

// passwordLogin posts email and password to the sign-in endpoint.
func (e *env) passwordLogin(email, pw string, opts ...reqOpt) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.req("POST", "/admin/auth/password", map[string]any{"email": email, "password": pw}, opts...)
}

type reqOpt func(*http.Request)

func withCookie(c *http.Cookie) reqOpt { return func(r *http.Request) { r.AddCookie(c) } }
func withHeader(k, v string) reqOpt    { return func(r *http.Request) { r.Header.Set(k, v) } }
func withRemote(a string) reqOpt       { return func(r *http.Request) { r.RemoteAddr = a } }
func withHost(h string) reqOpt         { return func(r *http.Request) { r.Host = h } }

// req sends body (a string is sent raw, anything else as JSON) to the portal.
func (e *env) req(method, path string, body any, opts ...reqOpt) *httptest.ResponseRecorder {
	e.t.Helper()
	var rd *bytes.Reader
	switch b := body.(type) {
	case nil:
		rd = bytes.NewReader(nil)
	case string:
		rd = bytes.NewReader([]byte(b))
	default:
		j, err := json.Marshal(b)
		if err != nil {
			e.t.Fatal(err)
		}
		rd = bytes.NewReader(j)
	}
	r := httptest.NewRequest(method, portalURL+path, rd)
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	for _, o := range opts {
		o(r)
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, r)
	return w
}

type sess struct {
	cookie *http.Cookie
	csrf   string
}

func (s sess) opt() reqOpt {
	return func(r *http.Request) {
		r.AddCookie(s.cookie)
		r.Header.Set("X-CSRF-Token", s.csrf)
	}
}

// session grants email portal access (superadmin when it is superMail) and
// opens a session directly in the store.
func (e *env) session(email string) sess {
	e.t.Helper()
	ctx := context.Background()
	if email == superMail {
		if err := e.st.UpsertSuperadmin(ctx, email); err != nil {
			e.t.Fatal(err)
		}
	} else if u, _ := e.st.GetPortalUser(ctx, email); u == nil {
		if _, err := e.st.AddPortalUser(ctx, email, "admin", ""); err != nil {
			e.t.Fatal(err)
		}
	}
	tok, csrf, err := e.st.CreateSession(ctx, email)
	if err != nil {
		e.t.Fatal(err)
	}
	return sess{&http.Cookie{Name: sessionCookie, Value: tok}, csrf}
}

func cookie(w *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// startLogin runs GET /admin/auth/login and returns the redirect and state cookie.
func (e *env) startLogin(opts ...reqOpt) (string, *http.Cookie) {
	e.t.Helper()
	w := e.req("GET", "/admin/auth/login", nil, opts...)
	if w.Code != http.StatusFound {
		e.t.Fatalf("login = %d %s", w.Code, w.Header().Get("Location"))
	}
	c := cookie(w, stateCookie)
	if c == nil {
		e.t.Fatal("no state cookie")
	}
	return w.Header().Get("Location"), c
}

// login runs the whole OpenID Connect flow with claims edited by mutate.
func (e *env) login(mutate func(map[string]any), opts ...reqOpt) *httptest.ResponseRecorder {
	e.t.Helper()
	loc, sc := e.startLogin(opts...)
	code, state := e.idp.authorize(loc, mutate)
	return e.req("GET", "/admin/auth/callback?code="+url.QueryEscape(code)+"&state="+url.QueryEscape(state), nil,
		append([]reqOpt{withCookie(sc)}, opts...)...)
}

func decodeJSON[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return v
}

type errBody struct {
	Error struct {
		Message, Type, Code string
		Param               *string
	}
}

// wantErr asserts an OpenAI-shaped error with status, code and (if set) param.
func wantErr(t *testing.T, w *httptest.ResponseRecorder, status int, code, param string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d, want %d: %s", w.Code, status, w.Body.String())
	}
	e := decodeJSON[errBody](t, w)
	if e.Error.Code != code || e.Error.Message == "" || e.Error.Type == "" {
		t.Fatalf("error = %+v, want code %q", e.Error, code)
	}
	if param != "" && (e.Error.Param == nil || *e.Error.Param != param) {
		t.Fatalf("param = %v, want %q (%s)", e.Error.Param, param, w.Body.String())
	}
}
