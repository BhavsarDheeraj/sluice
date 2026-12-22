package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// ---------- validation helpers ----------

func text(param, label string, v string, max int, required bool) (string, error) {
	v = strings.TrimSpace(v)
	if required && v == "" {
		return "", invalid(param, "%s is required.", label)
	}
	if utf8.RuneCountInString(v) > max || strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", invalid(param, "%s must be at most %d characters with no control characters.", label, max)
	}
	return v, nil
}

func budget(param string, v *int64) error {
	if v != nil && *v < 0 {
		return invalid(param, "Monthly budget cannot be negative.")
	}
	return nil
}

func rpm(param string, v *int) error {
	if v != nil && (*v < 1 || *v > 1_000_000) {
		return invalid(param, "RPM limit must be between 1 and 1000000.")
	}
	return nil
}

var directRef = regexp.MustCompile(`^(anthropic|openai)/(\*|[A-Za-z0-9][A-Za-z0-9._:-]{0,127})$`)

// checkAllowed validates an allowed_models list: known aliases or direct refs.
func (s *Store) checkAllowed(param string, list []string) ([]string, error) {
	if len(list) > 200 {
		return nil, invalid(param, "At most 200 allowed models.")
	}
	seen := map[string]bool{}
	out := make([]string, 0, len(list))
	for _, m := range list {
		m = strings.TrimSpace(m)
		if seen[m] {
			continue
		}
		if _, ok := s.AliasFor(m); !ok && !directRef.MatchString(m) {
			return nil, invalid(param, "Unknown model %q. Use an alias, anthropic/<model>, openai/<model> or <provider>/*.", m)
		}
		seen[m] = true
		out = append(out, m)
	}
	return out, nil
}

func marshalList(l []string) string {
	if l == nil {
		l = []string{}
	}
	b, _ := json.Marshal(l)
	return string(b)
}

func unmarshalList(s sql.NullString) []string {
	if !s.Valid {
		return nil
	}
	out := []string{}
	json.Unmarshal([]byte(s.String), &out)
	return out
}

// ---------- apps ----------

const appCols = "id, name, description, default_model, allowed_models, active, monthly_budget_micros, rpm_limit, created_at"

type scanner interface{ Scan(...any) error }

func scanApp(r scanner) (App, error) {
	var a App
	var allowed sql.NullString
	var b sql.Null[int64]
	var l sql.Null[int]
	err := r.Scan(&a.ID, &a.Name, &a.Description, &a.DefaultModel, &allowed, &a.Active, &b, &l, &a.CreatedAt)
	a.AllowedModels, a.MonthlyBudgetMicros, a.RPMLimit = unmarshalList(allowed), ptrOf(b), ptrOf(l)
	if a.AllowedModels == nil {
		a.AllowedModels = []string{}
	}
	return a, err
}

func queryAll[T any](ctx context.Context, db *sql.DB, scan func(scanner) (T, error), q string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) ListApps(ctx context.Context) ([]App, error) {
	return queryAll(ctx, s.db, scanApp, "SELECT "+appCols+" FROM apps ORDER BY created_at DESC, id")
}

func (s *Store) GetApp(ctx context.Context, id string) (App, error) {
	a, err := scanApp(s.db.QueryRowContext(ctx, "SELECT "+appCols+" FROM apps WHERE id = ?", id))
	if isNoRows(err) {
		return App{}, notFound("App")
	}
	return a, err
}

func (s *Store) CreateApp(ctx context.Context, in AppInput) (App, error) {
	a := App{ID: newID("app"), DefaultModel: "balanced", AllowedModels: []string{}, Active: true, CreatedAt: s.ms()}
	if in.Name == nil {
		return App{}, invalid("name", "App name is required.")
	}
	return s.saveApp(ctx, a, in, true)
}

func (s *Store) UpdateApp(ctx context.Context, id string, in AppInput) (App, error) {
	a, err := s.GetApp(ctx, id)
	if err != nil {
		return App{}, err
	}
	return s.saveApp(ctx, a, in, false)
}

func (s *Store) saveApp(ctx context.Context, a App, in AppInput, create bool) (App, error) {
	var err error
	if in.Name != nil {
		if a.Name, err = text("name", "App name", *in.Name, 120, true); err != nil {
			return App{}, err
		}
	}
	if in.Description != nil {
		if a.Description, err = text("description", "Description", *in.Description, 500, false); err != nil {
			return App{}, err
		}
	}
	if in.DefaultModel != nil {
		a.DefaultModel = strings.TrimSpace(*in.DefaultModel)
	}
	if in.DefaultModel != nil || create {
		if al, ok := s.AliasFor(a.DefaultModel); !ok || al.Kind != "chat" {
			return App{}, invalid("default_model", "Default model must be a chat model alias.")
		}
	}
	if in.AllowedModels != nil {
		if a.AllowedModels, err = s.checkAllowed("allowed_models", *in.AllowedModels); err != nil {
			return App{}, err
		}
	}
	if len(a.AllowedModels) > 0 && !contains(a.AllowedModels, a.DefaultModel) {
		return App{}, invalid("allowed_models", "The default model must be one of the allowed models.")
	}
	if in.Active != nil {
		a.Active = *in.Active
	}
	a.MonthlyBudgetMicros = applyNull(a.MonthlyBudgetMicros, in.MonthlyBudgetMicros)
	a.RPMLimit = applyNull(a.RPMLimit, in.RPMLimit)
	if err := budget("monthly_budget", a.MonthlyBudgetMicros); err != nil {
		return App{}, err
	}
	if err := rpm("rpm_limit", a.RPMLimit); err != nil {
		return App{}, err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO apps (`+appCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, description=excluded.description, default_model=excluded.default_model,
		allowed_models=excluded.allowed_models, active=excluded.active, monthly_budget_micros=excluded.monthly_budget_micros,
		rpm_limit=excluded.rpm_limit`,
		a.ID, a.Name, a.Description, a.DefaultModel, marshalList(a.AllowedModels), b2i(a.Active),
		nullable(a.MonthlyBudgetMicros), nullable(a.RPMLimit), a.CreatedAt)
	return a, err
}

func contains(l []string, v string) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

// ---------- app users ----------

const userCols = "id, app_id, name, external_id, email, active, monthly_budget_micros, created_at"

func scanUser(r scanner) (AppUser, error) {
	var u AppUser
	var b sql.Null[int64]
	err := r.Scan(&u.ID, &u.AppID, &u.Name, &u.ExternalID, &u.Email, &u.Active, &b, &u.CreatedAt)
	u.MonthlyBudgetMicros = ptrOf(b)
	return u, err
}

func (s *Store) ListAppUsers(ctx context.Context, appID string) ([]AppUser, error) {
	return queryAll(ctx, s.db, scanUser, "SELECT "+userCols+" FROM app_users WHERE ? = '' OR app_id = ? ORDER BY created_at DESC, id", appID, appID)
}

// GetAppUser returns one app user, active or not (404 when unknown).
func (s *Store) GetAppUser(ctx context.Context, id string) (AppUser, error) {
	return s.getUser(ctx, id)
}

func (s *Store) getUser(ctx context.Context, id string) (AppUser, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, "SELECT "+userCols+" FROM app_users WHERE id = ?", id))
	if isNoRows(err) {
		return AppUser{}, notFound("User")
	}
	return u, err
}

// FindAppUser finds a user of appID by external_id (preferred) or id,
// active or not. It returns nil, nil when there is none.
func (s *Store) FindAppUser(ctx context.Context, appID, ref string) (*AppUser, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, "SELECT "+userCols+` FROM app_users
		WHERE app_id = ? AND (external_id = ? OR id = ?) ORDER BY external_id = ? DESC LIMIT 1`, appID, ref, ref, ref))
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *Store) CreateAppUser(ctx context.Context, in AppUserInput) (AppUser, error) {
	if in.AppID == nil {
		return AppUser{}, invalid("app_id", "App ID is required.")
	}
	if _, err := s.GetApp(ctx, *in.AppID); err != nil {
		return AppUser{}, err
	}
	if in.Name == nil || in.ExternalID == nil {
		return AppUser{}, invalid("name", "Name and external ID are required.")
	}
	return s.saveUser(ctx, AppUser{ID: newID("usr"), AppID: *in.AppID, Active: true, CreatedAt: s.ms()}, in)
}

func (s *Store) UpdateAppUser(ctx context.Context, id string, in AppUserInput) (AppUser, error) {
	u, err := s.getUser(ctx, id)
	if err != nil {
		return AppUser{}, err
	}
	if in.AppID != nil && *in.AppID != u.AppID {
		return AppUser{}, invalid("app_id", "A user cannot be moved to a different app.")
	}
	return s.saveUser(ctx, u, in)
}

func (s *Store) saveUser(ctx context.Context, u AppUser, in AppUserInput) (AppUser, error) {
	var err error
	if in.Name != nil {
		if u.Name, err = text("name", "User name", *in.Name, 120, true); err != nil {
			return AppUser{}, err
		}
	}
	if in.ExternalID != nil {
		if u.ExternalID, err = text("external_id", "External user ID", *in.ExternalID, 128, true); err != nil {
			return AppUser{}, err
		}
	}
	if in.Email != nil {
		if u.Email, err = text("email", "Email", *in.Email, 254, false); err != nil {
			return AppUser{}, err
		}
	}
	if in.Active != nil {
		u.Active = *in.Active
	}
	u.MonthlyBudgetMicros = applyNull(u.MonthlyBudgetMicros, in.MonthlyBudgetMicros)
	if err := budget("monthly_budget", u.MonthlyBudgetMicros); err != nil {
		return AppUser{}, err
	}
	var dup int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM app_users WHERE app_id = ? AND external_id = ? AND id <> ?",
		u.AppID, u.ExternalID, u.ID).Scan(&dup); err != nil {
		return AppUser{}, err
	}
	if dup > 0 {
		return AppUser{}, conflict("external_id", "That external user ID already exists in this app.")
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO app_users (`+userCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, external_id=excluded.external_id, email=excluded.email,
		active=excluded.active, monthly_budget_micros=excluded.monthly_budget_micros`,
		u.ID, u.AppID, u.Name, u.ExternalID, u.Email, b2i(u.Active), nullable(u.MonthlyBudgetMicros), u.CreatedAt)
	return u, err
}

// ---------- API keys ----------

const keyCols = "id, app_id, user_id, name, prefix, created_at, last_used_at, revoked_at, monthly_budget_micros, rpm_limit, allowed_models, expires_at"

func scanKey(r scanner) (APIKey, error) {
	var k APIKey
	var user sql.Null[string]
	var last, revoked, b, exp sql.Null[int64]
	var l sql.Null[int]
	var allowed sql.NullString
	err := r.Scan(&k.ID, &k.AppID, &user, &k.Name, &k.Prefix, &k.CreatedAt, &last, &revoked, &b, &l, &allowed, &exp)
	k.ExpiresAt = ptrOf(exp)
	k.UserID, k.LastUsedAt, k.RevokedAt = ptrOf(user), ptrOf(last), ptrOf(revoked)
	k.MonthlyBudgetMicros, k.RPMLimit, k.AllowedModels = ptrOf(b), ptrOf(l), unmarshalList(allowed)
	return k, err
}

func (s *Store) ListKeys(ctx context.Context, appID string) ([]APIKey, error) {
	return queryAll(ctx, s.db, scanKey, "SELECT "+keyCols+" FROM api_keys WHERE ? = '' OR app_id = ? ORDER BY created_at DESC, id", appID, appID)
}

// GetKey returns one key, revoked or not, without its secret (404 when unknown).
func (s *Store) GetKey(ctx context.Context, id string) (APIKey, error) { return s.getKey(ctx, id) }

func (s *Store) getKey(ctx context.Context, id string) (APIKey, error) {
	k, err := scanKey(s.db.QueryRowContext(ctx, "SELECT "+keyCols+" FROM api_keys WHERE id = ?", id))
	if isNoRows(err) {
		return APIKey{}, notFound("Key")
	}
	return k, err
}

// NewKeySecret returns a fresh "gw_" + base64url(32 bytes) secret.
func NewKeySecret() string {
	b := make([]byte, 32)
	rand.Read(b)
	return "gw_" + base64.RawURLEncoding.EncodeToString(b)
}

// CreateKey issues a key and returns it with its secret, which is never stored.
func (s *Store) CreateKey(ctx context.Context, in KeyInput) (APIKey, string, error) {
	app, err := s.GetApp(ctx, in.AppID)
	if err != nil {
		return APIKey{}, "", err
	}
	if !app.Active {
		return APIKey{}, "", invalid("app_id", "Enable the app before issuing a key.")
	}
	if in.UserID != nil && *in.UserID == "" {
		in.UserID = nil
	}
	if in.UserID != nil {
		u, err := s.getUser(ctx, *in.UserID)
		if err != nil || u.AppID != app.ID || !u.Active {
			return APIKey{}, "", invalid("user_id", "Choose an active user in this app.")
		}
	}
	name, err := text("name", "Key name", in.Name, 120, true)
	if err != nil {
		return APIKey{}, "", err
	}
	if err := budget("monthly_budget", in.MonthlyBudgetMicros); err != nil {
		return APIKey{}, "", err
	}
	if err := rpm("rpm_limit", in.RPMLimit); err != nil {
		return APIKey{}, "", err
	}
	var allowed any
	if in.AllowedModels != nil {
		l, err := s.checkAllowed("allowed_models", in.AllowedModels)
		if err != nil {
			return APIKey{}, "", err
		}
		in.AllowedModels, allowed = l, marshalList(l)
	}
	if err := s.expiry(in.ExpiresAt); err != nil {
		return APIKey{}, "", err
	}
	secret := NewKeySecret()
	k := APIKey{ID: newID("key"), AppID: app.ID, UserID: in.UserID, Name: name, Prefix: secret[:10], CreatedAt: s.ms(),
		MonthlyBudgetMicros: in.MonthlyBudgetMicros, RPMLimit: in.RPMLimit, AllowedModels: in.AllowedModels, ExpiresAt: in.ExpiresAt}
	_, err = s.db.ExecContext(ctx, `INSERT INTO api_keys (id, app_id, user_id, name, prefix, key_hash, created_at,
		monthly_budget_micros, rpm_limit, allowed_models, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		k.ID, k.AppID, nullable(k.UserID), k.Name, k.Prefix, hashHex(secret), k.CreatedAt,
		nullable(k.MonthlyBudgetMicros), nullable(k.RPMLimit), allowed, nullable(k.ExpiresAt))
	if err != nil {
		return APIKey{}, "", err
	}
	return k, secret, nil
}

func (s *Store) UpdateKey(ctx context.Context, id string, in KeyLimitsInput) (APIKey, error) {
	k, err := s.getKey(ctx, id)
	if err != nil {
		return APIKey{}, err
	}
	if in.Name != nil {
		if k.Name, err = text("name", "Key name", *in.Name, 120, true); err != nil {
			return APIKey{}, err
		}
	}
	k.MonthlyBudgetMicros = applyNull(k.MonthlyBudgetMicros, in.MonthlyBudgetMicros)
	k.RPMLimit = applyNull(k.RPMLimit, in.RPMLimit)
	if err := budget("monthly_budget", k.MonthlyBudgetMicros); err != nil {
		return APIKey{}, err
	}
	if err := rpm("rpm_limit", k.RPMLimit); err != nil {
		return APIKey{}, err
	}
	if in.AllowedModels != nil {
		k.AllowedModels = nil
		if in.AllowedModels.Valid {
			if k.AllowedModels, err = s.checkAllowed("allowed_models", in.AllowedModels.V); err != nil {
				return APIKey{}, err
			}
		}
	}
	if in.ExpiresAt != nil {
		k.ExpiresAt = applyNull(k.ExpiresAt, in.ExpiresAt)
		if err := s.expiry(k.ExpiresAt); err != nil {
			return APIKey{}, err
		}
	}
	var allowed any
	if k.AllowedModels != nil {
		allowed = marshalList(k.AllowedModels)
	}
	_, err = s.db.ExecContext(ctx, `UPDATE api_keys SET name = ?, monthly_budget_micros = ?, rpm_limit = ?, allowed_models = ?,
		expires_at = ? WHERE id = ?`,
		k.Name, nullable(k.MonthlyBudgetMicros), nullable(k.RPMLimit), allowed, nullable(k.ExpiresAt), id)
	return k, err
}

// maxKeyLifetime caps how far ahead a key's expiry may be set.
const maxKeyLifetime = 5 * 365 * 24 * time.Hour

// expiry checks a key expiry (nil = never) is in the future and within maxKeyLifetime.
func (s *Store) expiry(at *int64) error {
	if at == nil {
		return nil
	}
	now := s.ms()
	if *at <= now {
		return invalid("expires_at", "Choose an expiry date in the future.")
	}
	if *at > now+maxKeyLifetime.Milliseconds() {
		return invalid("expires_at", "A key can be valid for at most 5 years.")
	}
	return nil
}

// RevokeKey soft-deletes a key; revoking twice keeps the first timestamp.
func (s *Store) RevokeKey(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, "UPDATE api_keys SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?", s.ms(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return notFound("Key")
	}
	return nil
}

// ---------- identity ----------

// Identity is who a request authenticated as.
type Identity struct {
	App  App
	User *AppUser
	Key  APIKey
}

// ErrKeyExpired is returned by AuthenticateKey for a valid key past its expiry.
var ErrKeyExpired = errors.New("api key expired")

// AuthenticateKey resolves a gateway API key secret. It returns nil, nil when
// the key is unknown or revoked, or its app or bound user is inactive, and
// ErrKeyExpired when it has expired.
func (s *Store) AuthenticateKey(ctx context.Context, secret string) (*Identity, error) {
	if !strings.HasPrefix(secret, "gw_") || len(secret) > 256 {
		return nil, nil
	}
	h := hashHex(secret)
	k, err := scanKey(s.rdb.QueryRowContext(ctx, "SELECT "+keyCols+" FROM api_keys WHERE key_hash = ? AND revoked_at IS NULL", h))
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if k.ExpiresAt != nil && *k.ExpiresAt <= s.ms() {
		return nil, ErrKeyExpired
	}
	app, err := s.GetApp(ctx, k.AppID)
	if err != nil || !app.Active {
		return nil, ignoreNotFound(err)
	}
	id := &Identity{App: app, Key: k}
	if k.UserID != nil {
		u, err := s.getUser(ctx, *k.UserID)
		if err != nil || !u.Active {
			return nil, ignoreNotFound(err)
		}
		id.User = &u
	}
	if s.shouldTouch("k:" + k.ID) {
		if _, err := s.db.ExecContext(ctx, "UPDATE api_keys SET last_used_at = ? WHERE id = ?", s.ms(), k.ID); err != nil {
			return nil, err
		}
	}
	return id, nil
}

func ignoreNotFound(err error) error {
	if v, ok := err.(*ValidationError); ok && v.Status == 404 {
		return nil
	}
	return err
}

// shouldTouch reports whether a last_used_at write for id is due (at most once per touchEvery).
func (s *Store) shouldTouch(id string) bool {
	now := s.ms()
	s.touchMu.Lock()
	defer s.touchMu.Unlock()
	if now-s.touched[id] < touchEvery.Milliseconds() {
		return false
	}
	s.touched[id] = now
	return true
}
