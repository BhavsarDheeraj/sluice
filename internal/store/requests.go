package store

import (
	"context"
	"database/sql"
	"strings"
)

// AccessRequest is a member's request for a key on an existing app ("key") or
// for a new app ("app"). The secret of an approved request's key is never
// part of it; RequestSecret returns it to the requester.
type AccessRequest struct {
	ID           string `json:"id"`
	Email        string `json:"email"`
	Kind         string `json:"kind"`
	AppID        string `json:"app_id"`
	AppName      string `json:"app_name"`
	Reason       string `json:"reason"`
	Status       string `json:"status"`
	KeyID        string `json:"key_id"`
	DecidedBy    string `json:"decided_by"`
	DecisionNote string `json:"decision_note"`
	CreatedAt    int64  `json:"created_at"`
	DecidedAt    *int64 `json:"decided_at"`
}

// ApproveInput says how an admin fulfils a request: the key goes on AppID, or
// on a new app created from NewApp. The key belongs to an app user with the
// requester's email, created in that app if missing.
type ApproveInput struct {
	AppID               string
	NewApp              *AppInput
	KeyName             string
	MonthlyBudgetMicros *int64
	RPMLimit            *int
	AllowedModels       []string
	ExpiresAt           *int64
	Note                string
}

// maxPendingRequests caps how many open requests one person may have.
const maxPendingRequests = 5

const requestCols = `id, email, kind, COALESCE(app_id, ''), app_name, reason, status, COALESCE(key_id, ''),
  decided_by, decision_note, created_at, decided_at`

func scanRequest(r scanner) (AccessRequest, error) {
	var q AccessRequest
	var decided sql.Null[int64]
	err := r.Scan(&q.ID, &q.Email, &q.Kind, &q.AppID, &q.AppName, &q.Reason, &q.Status, &q.KeyID,
		&q.DecidedBy, &q.DecisionNote, &q.CreatedAt, &decided)
	q.DecidedAt = ptrOf(decided)
	return q, err
}

func (s *Store) getRequest(ctx context.Context, id string) (AccessRequest, error) {
	q, err := scanRequest(s.db.QueryRowContext(ctx, "SELECT "+requestCols+" FROM access_requests WHERE id = ?", id))
	if isNoRows(err) {
		return AccessRequest{}, notFound("Request")
	}
	return q, err
}

// ListAccessRequests lists requests newest first; email "" lists everyone's.
func (s *Store) ListAccessRequests(ctx context.Context, email string) ([]AccessRequest, error) {
	q := "SELECT " + requestCols + " FROM access_requests"
	args := []any{}
	if email != "" {
		q += " WHERE email = ?"
		args = append(args, normEmail(email))
	}
	return queryAll(ctx, s.db, scanRequest, q+" ORDER BY status = 'pending' DESC, created_at DESC, id DESC LIMIT 500", args...)
}

// CreateAccessRequest files a request for email. A key request names an active
// app; an app request names the app it wants.
func (s *Store) CreateAccessRequest(ctx context.Context, email, kind, appID, appName, reason string) (AccessRequest, error) {
	email = normEmail(email)
	q := AccessRequest{ID: newID("req"), Email: email, Kind: kind, Status: "pending", CreatedAt: s.ms()}
	var err error
	if q.Reason, err = text("reason", "Reason", reason, 500, false); err != nil {
		return AccessRequest{}, err
	}
	switch kind {
	case "key":
		app, err := s.GetApp(ctx, appID)
		if err != nil || !app.Active {
			return AccessRequest{}, invalid("app_id", "Choose an active app.")
		}
		q.AppID, q.AppName = app.ID, app.Name
	case "app":
		if q.AppName, err = text("app_name", "App name", appName, 120, true); err != nil {
			return AccessRequest{}, err
		}
	default:
		return AccessRequest{}, invalid("kind", "Request a key or an app.")
	}
	var pending, dup int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(kind = ? AND (app_id = ? OR (app_id IS NULL AND app_name = ? COLLATE NOCASE))), 0)
		FROM access_requests WHERE email = ? AND status = 'pending'`, kind, q.AppID, q.AppName, email).Scan(&pending, &dup); err != nil {
		return AccessRequest{}, err
	}
	if dup > 0 {
		return AccessRequest{}, conflict("app_id", "You already have a pending request for this.")
	}
	if pending >= maxPendingRequests {
		return AccessRequest{}, conflict("kind", "You have %d pending requests. Wait for an admin to answer them.", pending)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO access_requests (id, email, kind, app_id, app_name, reason, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 'pending', ?)`, q.ID, q.Email, q.Kind, nullable(nilIfEmpty(q.AppID)), q.AppName, q.Reason, q.CreatedAt)
	return q, err
}

func nilIfEmpty(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// decide moves a pending request to status. It reports 409 when the request
// was already decided (another admin, or the requester cancelled it).
func (s *Store) decide(ctx context.Context, id, status, by, note, appID, keyID, secretEnc string) (AccessRequest, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE access_requests SET status = ?, decided_by = ?, decision_note = ?, decided_at = ?,
		app_id = COALESCE(?, app_id), key_id = ?, secret_encrypted = ? WHERE id = ? AND status = 'pending'`,
		status, normEmail(by), note, s.ms(), nullable(nilIfEmpty(appID)), nullable(nilIfEmpty(keyID)), secretEnc, id)
	if err != nil {
		return AccessRequest{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.getRequest(ctx, id); err != nil {
			return AccessRequest{}, err
		}
		return AccessRequest{}, conflict("id", "This request has already been answered.")
	}
	return s.getRequest(ctx, id)
}

// CancelAccessRequest withdraws email's own pending request.
func (s *Store) CancelAccessRequest(ctx context.Context, id, email string) (AccessRequest, error) {
	q, err := s.getRequest(ctx, id)
	if err != nil || q.Email != normEmail(email) {
		return AccessRequest{}, notFound("Request")
	}
	return s.decide(ctx, id, "cancelled", email, "", "", "", "")
}

// RejectAccessRequest declines a pending request with an optional note.
func (s *Store) RejectAccessRequest(ctx context.Context, id, by, note string) (AccessRequest, error) {
	note, err := text("note", "Note", note, 500, false)
	if err != nil {
		return AccessRequest{}, err
	}
	return s.decide(ctx, id, "rejected", by, note, "", "", "")
}

// ApproveAccessRequest issues the key a pending request asked for (creating
// the app first for a new-app request when in.NewApp is set) and returns the
// request with the key's secret.
func (s *Store) ApproveAccessRequest(ctx context.Context, id, by string, in ApproveInput) (AccessRequest, string, error) {
	q, err := s.getRequest(ctx, id)
	if err != nil {
		return AccessRequest{}, "", err
	}
	if q.Status != "pending" {
		return AccessRequest{}, "", conflict("id", "This request has already been answered.")
	}
	note, err := text("note", "Note", in.Note, 500, false)
	if err != nil {
		return AccessRequest{}, "", err
	}
	if err := s.expiry(in.ExpiresAt); err != nil {
		return AccessRequest{}, "", err
	}
	var app App
	switch {
	case in.NewApp != nil:
		if app, err = s.CreateApp(ctx, *in.NewApp); err != nil {
			return AccessRequest{}, "", err
		}
	default:
		if in.AppID == "" {
			in.AppID = q.AppID
		}
		if in.AppID == "" {
			return AccessRequest{}, "", invalid("app_id", "Choose an app, or create a new one.")
		}
		if app, err = s.GetApp(ctx, in.AppID); err != nil {
			return AccessRequest{}, "", err
		}
	}
	user, err := s.requesterUser(ctx, app.ID, q.Email)
	if err != nil {
		return AccessRequest{}, "", err
	}
	name := strings.TrimSpace(in.KeyName)
	if name == "" {
		name = strings.SplitN(q.Email, "@", 2)[0] + " · " + app.Name
		if len(name) > 120 {
			name = name[:120]
		}
	}
	k, secret, err := s.CreateKey(ctx, KeyInput{AppID: app.ID, UserID: &user.ID, Name: name, MonthlyBudgetMicros: in.MonthlyBudgetMicros,
		RPMLimit: in.RPMLimit, AllowedModels: in.AllowedModels, ExpiresAt: in.ExpiresAt})
	if err != nil {
		return AccessRequest{}, "", err
	}
	out, err := s.decide(ctx, id, "approved", by, note, app.ID, k.ID, encryptBound(s.aead, secret, "request:"+id))
	if err != nil {
		// Lost a race with another decision: do not leave a key nobody asked for.
		_ = s.RevokeKey(ctx, k.ID)
		return AccessRequest{}, "", err
	}
	return out, secret, nil
}

// requesterUser returns the app user that owns a requester's keys in appID:
// one registered under that email (members see those users' keys), else a new one.
func (s *Store) requesterUser(ctx context.Context, appID, email string) (AppUser, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, "SELECT "+userCols+` FROM app_users
		WHERE app_id = ? AND email = ? COLLATE NOCASE ORDER BY active DESC, created_at LIMIT 1`, appID, email))
	if err == nil {
		if !u.Active {
			return AppUser{}, invalid("app_id", "%s is a disabled user in this app. Enable the user first.", email)
		}
		return u, nil
	}
	if !isNoRows(err) {
		return AppUser{}, err
	}
	name := strings.SplitN(email, "@", 2)[0]
	return s.CreateAppUser(ctx, AppUserInput{AppID: &appID, Name: &name, ExternalID: &email, Email: &email})
}

// RequestSecret returns the secret of email's approved request while its key
// is still live (not revoked, not expired).
func (s *Store) RequestSecret(ctx context.Context, id, email string) (string, error) {
	var owner, status, enc string
	var revoked, expires sql.Null[int64]
	err := s.db.QueryRowContext(ctx, `SELECT r.email, r.status, r.secret_encrypted, k.revoked_at, k.expires_at
		FROM access_requests r LEFT JOIN api_keys k ON k.id = r.key_id WHERE r.id = ?`, id).Scan(&owner, &status, &enc, &revoked, &expires)
	if isNoRows(err) || (err == nil && owner != normEmail(email)) {
		return "", notFound("Request")
	}
	if err != nil {
		return "", err
	}
	if status != "approved" || enc == "" {
		return "", conflict("id", "This request has no key to show.")
	}
	if revoked.Valid {
		return "", conflict("id", "This key has been revoked.")
	}
	if expires.Valid && expires.V <= s.ms() {
		return "", conflict("id", "This key has expired. Request a new one.")
	}
	return decryptBound(s.aead, enc, "request:"+id)
}
