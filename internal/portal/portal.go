// Package portal serves the admin console: the embedded /platform SPA,
// sign-in under /admin/auth (email and password, plus an optional OpenID
// Connect provider the owner sets up in the portal), and the
// session-authenticated admin JSON API under /admin/api.
package portal

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/config"
	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
	"github.com/BhavsarDheeraj/sluice/web"
)

// HealthSource is the router's view of upstream accounts. *router.Router
// provides Health and ResetAccount; the integrator adapts its health type to
// AccountHealth.
type HealthSource interface {
	// Health returns the in-memory state of every account the router knows.
	Health() []AccountHealth
	// ResetAccount clears the account's in-memory cooldown, failure streak
	// and model skips.
	ResetAccount(id string)
	// TestAccount sends a 1-token request with the account's key to its
	// provider's cheapest model, bypassing pool selection, cooldowns and
	// budgets, and reports whether it succeeded and how long it took. A
	// failed request returns ok=false with the error (an
	// *core.UpstreamError for upstream failures; its message must name no
	// secrets).
	TestAccount(ctx context.Context, id string) (ok bool, latencyMS int64, err error)
	// AvailableModels asks every enabled account's provider which models its
	// key can call and merges the answers. Results are cached for a few
	// minutes; refresh forces a new fetch.
	AvailableModels(ctx context.Context, refresh bool) (ModelCatalog, error)
}

// CreditSyncer reads account credit from the providers' billing APIs
// (*creditsync.Syncer). SyncAccount records provider failures on the
// account and returns an error only when the sync itself could not run.
type CreditSyncer interface {
	SyncAccount(ctx context.Context, id string) error
}

// ModelCatalog is the merged upstream model list behind GET /admin/api/models.
type ModelCatalog struct {
	Models    []AvailableModel `json:"models"`
	Errors    []CatalogError   `json:"errors"`
	FetchedAt int64            `json:"fetched_at"` // ms epoch
}

// AvailableModel is one upstream model and the accounts that can call it.
type AvailableModel struct {
	Provider    string   `json:"provider"`
	Model       string   `json:"model"`
	DisplayName string   `json:"display_name,omitempty"`
	Kind        string   `json:"kind"`
	Accounts    []string `json:"accounts"` // account ids
}

// CatalogError is an account whose model list could not be fetched.
type CatalogError struct {
	AccountID string `json:"account_id"`
	Message   string `json:"message"`
}

// AccountHealth is the router's in-memory state for one account, merged into
// each account in GET /admin/api/state under "health".
type AccountHealth struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	// Status is the router's live view: ok, cooldown, exhausted or disabled.
	Status              string `json:"status"`
	CooldownUntil       int64  `json:"cooldown_until,omitempty"` // ms epoch, 0 = none
	ConsecutiveFailures int    `json:"consecutive_failures"`
	TokensRemaining     int    `json:"tokens_remaining"`   // -1 unknown
	RequestsRemaining   int    `json:"requests_remaining"` // -1 unknown
	RateLimitReset      int64  `json:"rate_limit_reset,omitempty"`
}

const (
	sessionCookie = "sluice_admin"
	stateCookie   = "sluice_oidc_state"
	callbackPath  = "/admin/auth/callback" // the only OpenID Connect redirect path
	maxBody       = 64 << 10
	oidcTTL       = 5 * time.Minute
	loginLimit    = 20
	loginWindow   = 5 * time.Minute

	csp = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self'; " +
		"frame-ancestors 'none'; base-uri 'none'; form-action 'self'"
)

// Portal serves /, /platform/* and /admin/*.
type Portal struct {
	cfg      config.Config
	st       *store.Store
	health   HealthSource
	credit   CreditSyncer    // nil: POST .../sync-credit answers 503 (without a billing session)
	billing  BillingSessions // nil: billing-session import answers 503
	telegram TelegramBot     // nil: Telegram endpoints answer 503
	mailer   KeyMailer       // nil: approvals send no email
	log      *slog.Logger
	now      func() time.Time

	// httpClient talks to the OpenID Connect provider; tests replace it.
	httpClient *http.Client

	// oidc is the provider built from the saved sign-in settings. It is
	// built on first use and rebuilt when the settings change.
	oidcMu sync.Mutex
	oidc   *oidcClient

	limiter limiter // sign-in attempts per client IP
	lockout lockout // wrong passwords per email
	assets  map[string]asset
}

type asset struct {
	body        []byte
	contentType string
	etag        string
}

// New builds the portal. health may be nil (no live health; test and reset
// then only touch the store).
func New(cfg config.Config, st *store.Store, health HealthSource, log *slog.Logger) *Portal {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	p := &Portal{cfg: cfg, st: st, health: health, log: log, now: time.Now,
		httpClient: &http.Client{Timeout: 15 * time.Second}, limiter: limiter{hits: map[string]*window{}},
		lockout: lockout{fails: map[string]*failures{}}, assets: map[string]asset{}}
	for name, ct := range map[string]string{
		"index.html": "text/html; charset=utf-8", "app.js": "text/javascript; charset=utf-8",
		"style.css": "text/css; charset=utf-8", "docs.md": "text/markdown; charset=utf-8", "icon.svg": "image/svg+xml",
	} {
		b, err := fs.ReadFile(web.FS, name)
		if err != nil {
			panic("portal: embedded asset missing: " + name)
		}
		p.addAsset(name, ct, b)
	}
	return p
}

func (p *Portal) addAsset(name, contentType string, b []byte) {
	sum := sha256.Sum256(b)
	p.assets[name] = asset{body: b, contentType: contentType, etag: `"` + hex.EncodeToString(sum[:8]) + `"`}
}

// SetCreditSyncer enables POST /admin/api/accounts/{id}/sync-credit. Call
// it before Register.
func (p *Portal) SetCreditSyncer(c CreditSyncer) { p.credit = c }

// Register mounts the portal routes on mux.
func (p *Portal) Register(mux *http.ServeMux) {
	handle := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, p.hostCheck(h)) }
	handle("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/platform", http.StatusFound)
	})
	handle("GET /platform", p.serveAsset("index.html", true))
	handle("GET /platform/{$}", p.serveAsset("index.html", true))
	for f := range p.assets {
		if f != "index.html" {
			handle("GET /platform/"+f, p.serveAsset(f, false))
		}
	}

	handle("GET /admin/api/auth/status", p.authStatus)
	handle("POST /admin/auth/setup", p.public(p.setup))
	handle("POST /admin/auth/password", p.public(p.passwordLogin))
	handle("GET /admin/auth/login", p.login)
	handle("GET "+callbackPath, p.callback)

	type handler = func(http.ResponseWriter, *http.Request, *store.Session) error
	// Members (read-only) may only load their own state and usage, file and
	// withdraw access requests, read keys issued for them, change their own
	// password, and sign out.
	member := func(pattern string, h handler) { handle(pattern, p.authed(memberAccess, h)) }
	// Admins run day-to-day access: requests, apps, app users and keys, and
	// read everything else, including the audit log.
	admin := func(pattern string, h handler) { handle(pattern, p.authed(adminAccess, h)) }
	// Only the superadmin (the owner) changes upstream accounts and billing
	// sessions, model aliases and prices, who may use the portal and how
	// they sign in.
	superadmin := func(pattern string, h handler) { handle(pattern, p.authed(ownerAccess, h)) }
	member("GET /admin/api/state", p.state)
	member("GET /admin/api/usage", p.usage)
	member("GET /admin/api/usage/export", p.exportUsage)
	member("POST /admin/api/logout", p.logout)
	member("POST /admin/api/password", p.changePassword)
	member("POST /admin/api/requests", p.createRequest)
	member("POST /admin/api/requests/{id}/cancel", p.cancelRequest)
	member("GET /admin/api/requests/{id}/secret", p.requestSecret)
	admin("POST /admin/api/requests/{id}/approve", p.approveRequest)
	admin("POST /admin/api/requests/{id}/reject", p.rejectRequest)
	admin("POST /admin/api/apps", p.createApp)
	admin("PATCH /admin/api/apps/{id}", p.updateApp)
	admin("POST /admin/api/users", p.createUser)
	admin("PATCH /admin/api/users/{id}", p.updateUser)
	admin("POST /admin/api/keys", p.createKey)
	admin("PATCH /admin/api/keys/{id}", p.updateKey)
	admin("DELETE /admin/api/keys/{id}", p.revokeKey)
	admin("GET /admin/api/models", p.availableModels)
	admin("GET /admin/api/audit", p.auditLog)
	admin("GET /admin/api/requests/pending-summary", p.pendingSummary)
	admin("GET /admin/api/telegram", p.telegramStatus)
	admin("GET /admin/api/email", p.emailStatus)
	admin("POST /admin/api/telegram/link", p.createTelegramLink)
	admin("DELETE /admin/api/telegram/links/{chat_id}", p.deleteTelegramLink)
	superadmin("POST /admin/api/accounts", p.createAccount)
	superadmin("PATCH /admin/api/accounts/{id}", p.updateAccount)
	superadmin("DELETE /admin/api/accounts/{id}", p.deleteAccount)
	superadmin("POST /admin/api/accounts/{id}/test", p.testAccount)
	superadmin("POST /admin/api/accounts/{id}/reset", p.resetAccount)
	superadmin("POST /admin/api/accounts/{id}/sync-credit", p.syncCredit)
	superadmin("DELETE /admin/api/accounts/{id}/console", p.disconnectConsole)
	superadmin("POST /admin/api/accounts/{id}/console/import", p.importConsole)
	// Alias names may contain a slash (team/chat), so take the rest of the path.
	superadmin("PUT /admin/api/aliases/{alias...}", p.putAlias)
	superadmin("DELETE /admin/api/aliases/{alias...}", p.deleteAlias)
	superadmin("PUT /admin/api/prices/{model...}", p.putPrice)
	superadmin("DELETE /admin/api/prices/{model...}", p.deletePrice)
	superadmin("POST /admin/api/portal-users", p.addPortalUser)
	superadmin("PATCH /admin/api/portal-users", p.setPortalUser)
	superadmin("GET /admin/api/signin", p.getSignIn)
	superadmin("PUT /admin/api/signin", p.putSignIn)
	superadmin("DELETE /admin/api/signin", p.deleteSignIn)
	superadmin("POST /admin/api/signin/test", p.testSignIn)
	superadmin("PUT /admin/api/telegram/bot", p.putTelegramBot)
	superadmin("POST /admin/api/email/test", p.testEmail)
	superadmin("DELETE /admin/api/telegram/bot", p.deleteTelegramBot)
	admin("/admin/", func(http.ResponseWriter, *http.Request, *store.Session) error {
		return core.Errf(http.StatusNotFound, "not_found", "Admin endpoint not found.")
	})
}

func (p *Portal) hostCheck(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !p.cfg.HostAllowed(r.Host) {
			writeErr(w, p.log, core.Errf(http.StatusMisdirectedRequest, "misdirected_request", "Unknown host."))
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (p *Portal) serveAsset(name string, page bool) http.HandlerFunc {
	a := p.assets[name]
	return func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", a.contentType)
		h.Set("Content-Security-Policy", csp)
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		if page {
			h.Set("Cache-Control", "no-store")
		} else {
			h.Set("Cache-Control", "no-cache")
			h.Set("ETag", a.etag)
			if inm := r.Header.Get("If-None-Match"); inm != "" && slices.Contains(splitTrim(inm), a.etag) {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		w.Write(a.body)
	}
}

// access is the least role a route needs.
type access int

const (
	memberAccess access = iota // members, admins and the superadmin
	adminAccess                // admins and the superadmin
	ownerAccess                // the superadmin only
)

// authed enforces Origin / Sec-Fetch-Site, the session cookie, the role the
// route needs and, on mutations, the CSRF token, then renders the handler's
// error if any.
func (p *Portal) authed(need access, h func(http.ResponseWriter, *http.Request, *store.Session) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		err := func() error {
			if err := p.sameSite(r); err != nil {
				return err
			}
			var sess *store.Session
			if c, err := r.Cookie(sessionCookie); err == nil && c.Value != "" {
				s, err := p.st.GetSession(r.Context(), c.Value)
				if err != nil {
					return err
				}
				sess = s
			}
			if sess == nil {
				return core.Errf(http.StatusUnauthorized, "admin_login_required", "Sign in to manage this gateway.")
			}
			switch {
			case sess.Role != "superadmin" && sess.Role != "admin" && !(need == memberAccess && sess.Role == "member"):
				return core.Errf(http.StatusForbidden, "admin_required", "Your account has read-only access.")
			case need == ownerAccess && sess.Role != "superadmin":
				return core.Errf(http.StatusForbidden, "superadmin_required", "Only the gateway owner (superadmin) can change this.")
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead &&
				!equalSecret(r.Header.Get("X-CSRF-Token"), sess.CSRF) {
				return core.Errf(http.StatusForbidden, "csrf_required", "Refresh the platform and try again.")
			}
			return h(w, r, sess)
		}()
		if err != nil {
			writeErr(w, p.log, err)
		}
	}
}

// sameSite refuses a request another site made the browser send: one whose
// Origin is not this portal, or that the browser marked cross-site.
func (p *Portal) sameSite(r *http.Request) error {
	if o := r.Header.Get("Origin"); o != "" && !p.originAllowed(r, o) {
		return core.Errf(http.StatusForbidden, "invalid_origin", "Admin requests must come from this platform.")
	}
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return core.Errf(http.StatusForbidden, "invalid_origin", "Cross-site admin requests are not allowed.")
	}
	return nil
}

// public wraps a sign-in endpoint that runs before any session exists. It
// applies the same Origin / Sec-Fetch-Site checks as authed, so a form on
// another site cannot sign a visitor in, and renders the handler's error.
func (p *Portal) public(h func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		err := p.sameSite(r)
		if err == nil {
			err = h(w, r)
		}
		if err != nil {
			writeErr(w, p.log, err)
		}
	}
}

func (p *Portal) originAllowed(r *http.Request, origin string) bool {
	origin = strings.ToLower(origin)
	return origin == "http://"+strings.ToLower(r.Host) || origin == p.requestOrigin(r) || slices.Contains(p.cfg.PublicOrigins, origin)
}

// publicOrigin is the origin people reach the portal on: SLUICE_PUBLIC_URL
// when set, else the origin of the current request (its Host has passed
// hostCheck). The OpenID Connect redirect URI is built on it.
func (p *Portal) publicOrigin(r *http.Request) string {
	if p.cfg.PublicURL != "" {
		return p.cfg.PublicURL
	}
	return p.requestOrigin(r)
}

// requestOrigin is the origin the browser used, honouring X-Forwarded-Proto
// from the local reverse proxy.
func (p *Portal) requestOrigin(r *http.Request) string {
	host := strings.ToLower(r.Host)
	scheme := "http"
	xfp, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	if r.TLS != nil || strings.EqualFold(strings.TrimSpace(xfp), "https") || slices.Contains(p.cfg.PublicOrigins, "https://"+host) {
		scheme = "https"
	}
	return scheme + "://" + host
}

// clientIP is the peer address, or the proxy-appended (rightmost)
// X-Forwarded-For entry when the peer is the local reverse proxy.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		if parts := splitTrim(r.Header.Get("X-Forwarded-For")); len(parts) > 0 && net.ParseIP(parts[len(parts)-1]) != nil {
			return parts[len(parts)-1]
		}
	}
	return host
}

// ---------- login rate limit ----------

type window struct {
	start time.Time
	n     int
}

// limiter is a fixed-window counter per client IP.
type limiter struct {
	mu   sync.Mutex
	hits map[string]*window
}

func (l *limiter) allow(ip string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.hits) > 10_000 {
		for k, w := range l.hits {
			if now.Sub(w.start) >= loginWindow {
				delete(l.hits, k)
			}
		}
	}
	w := l.hits[ip]
	if w == nil || now.Sub(w.start) >= loginWindow {
		w = &window{start: now}
		l.hits[ip] = w
	}
	if w.n >= loginLimit {
		return false
	}
	w.n++
	return true
}

func (l *limiter) reset(ip string) {
	l.mu.Lock()
	delete(l.hits, ip)
	l.mu.Unlock()
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// writeErr renders err in the OpenAI error shape. Store validation errors
// keep their status; anything else is a logged 500.
func writeErr(w http.ResponseWriter, log *slog.Logger, err error) {
	var ge *core.GatewayError
	var ve *store.ValidationError
	switch {
	case errors.As(err, &ge):
	case errors.As(err, &ve):
		ge = core.Errf(ve.Status, ve.Code, "%s", ve.Message)
		ge.Param = ve.Param
	default:
		log.Error("portal: internal error", "err", err)
		ge = core.Errf(http.StatusInternalServerError, "internal_error", "Something went wrong. Try again.")
	}
	var param any
	if ge.Param != "" {
		param = ge.Param
	}
	writeJSON(w, ge.Status, map[string]any{"error": map[string]any{"message": ge.Message, "type": ge.Type, "param": param, "code": ge.Code}})
}

func equalSecret(a, b string) bool {
	return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func hashHex(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

func splitTrim(v string) []string {
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}
