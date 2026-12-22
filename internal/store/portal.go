package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"regexp"
	"strings"
	"time"
)

const SessionTTL = 8 * time.Hour

var emailRe = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)

func normEmail(e string) string { return strings.ToLower(strings.TrimSpace(e)) }

const portalCols = "email, role, active, password_hash <> '', oidc_issuer, oidc_subject, created_at, last_login_at"

func scanPortalUser(r scanner) (PortalUser, error) {
	var u PortalUser
	var last sql.Null[int64]
	err := r.Scan(&u.Email, &u.Role, &u.Active, &u.HasPassword, &u.OIDCIssuer, &u.OIDCSubject, &u.CreatedAt, &last)
	u.LastLoginAt = ptrOf(last)
	return u, err
}

func checkEmail(email string) error {
	if len(email) > 254 || !emailRe.MatchString(email) {
		return invalid("email", "Enter a valid email address.")
	}
	return nil
}

// upsertSuperadmin makes email the single superadmin inside tx: every other
// superadmin row becomes an admin first, then the row is created, or promoted
// and re-enabled. A non-nil hash also replaces the password.
func (s *Store) upsertSuperadmin(ctx context.Context, tx *sql.Tx, email string, hash *string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE portal_users SET role = 'admin' WHERE role = 'superadmin' AND email <> ?`, email); err != nil {
		return err
	}
	h := ""
	if hash != nil {
		h = *hash
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO portal_users (email, role, active, password_hash, created_at) VALUES (?, 'superadmin', 1, ?, ?)
		ON CONFLICT(email) DO UPDATE SET role = 'superadmin', active = 1,
		password_hash = CASE WHEN ? THEN excluded.password_hash ELSE password_hash END`, email, h, s.ms(), hash != nil)
	return err
}

// UpsertSuperadmin makes email the single superadmin (the owner): the row is
// created if missing, or promoted and re-enabled, and any other superadmin
// becomes an admin. The password is left as it is.
func (s *Store) UpsertSuperadmin(ctx context.Context, email string) error {
	email = normEmail(email)
	if err := checkEmail(email); err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error { return s.upsertSuperadmin(ctx, tx, email, nil) })
}

// RecoverSuperadmin is UpsertSuperadmin plus a new password hash, and it ends
// every session of email. The recovery CLI uses it.
func (s *Store) RecoverSuperadmin(ctx context.Context, email, passwordHash string) error {
	email = normEmail(email)
	if err := checkEmail(email); err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if err := s.upsertSuperadmin(ctx, tx, email, &passwordHash); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE email = ?", email)
		return err
	})
}

// CreateOwner creates the first superadmin with a password hash. It is the
// first-run setup: once any superadmin exists it fails with a 409
// *ValidationError (code setup_complete), also when two setups race, because
// the check and the insert share one transaction.
func (s *Store) CreateOwner(ctx context.Context, email, passwordHash string) error {
	email = normEmail(email)
	if err := checkEmail(email); err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM portal_users WHERE role = 'superadmin'").Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return &ValidationError{Status: 409, Code: "setup_complete", Message: "This gateway already has an owner. Sign in instead."}
		}
		return s.upsertSuperadmin(ctx, tx, email, &passwordHash)
	})
}

// SuperadminEmail is the owner's email, or "" while none exists.
func (s *Store) SuperadminEmail(ctx context.Context) (string, error) {
	var email string
	err := s.db.QueryRowContext(ctx, "SELECT email FROM portal_users WHERE role = 'superadmin'").Scan(&email)
	if isNoRows(err) {
		return "", nil
	}
	return email, err
}

// GetPortalUser returns nil, nil when the email has no portal row.
func (s *Store) GetPortalUser(ctx context.Context, email string) (*PortalUser, error) {
	u, err := scanPortalUser(s.db.QueryRowContext(ctx, "SELECT "+portalCols+" FROM portal_users WHERE email = ?", normEmail(email)))
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *Store) ListPortalUsers(ctx context.Context) ([]PortalUser, error) {
	return queryAll(ctx, s.db, scanPortalUser, "SELECT "+portalCols+" FROM portal_users ORDER BY role DESC, email COLLATE NOCASE")
}

func portalRole(role string) error {
	if role != "admin" && role != "member" {
		return invalid("role", "Role must be admin or member.")
	}
	return nil
}

// AddPortalUser grants email portal access as an admin or a read-only member.
// passwordHash is the hash of the starting password; "" makes an account that
// can only sign in through OpenID Connect. The store checks the shape and
// duplicates (409); whether an empty hash is acceptable is the portal's job.
func (s *Store) AddPortalUser(ctx context.Context, email, role, passwordHash string) (PortalUser, error) {
	email = normEmail(email)
	if err := checkEmail(email); err != nil {
		return PortalUser{}, err
	}
	if err := portalRole(role); err != nil {
		return PortalUser{}, err
	}
	res, err := s.db.ExecContext(ctx, "INSERT OR IGNORE INTO portal_users (email, role, active, password_hash, created_at) VALUES (?, ?, 1, ?, ?)",
		email, role, passwordHash, s.ms())
	if err != nil {
		return PortalUser{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return PortalUser{}, conflict("email", "This account already has portal access.")
	}
	u, err := s.GetPortalUser(ctx, email)
	if err != nil {
		return PortalUser{}, err
	}
	return *u, nil
}

// EnsureMember gives email read-only member access if it has no portal row
// yet, and reports whether it created one. An existing row, including a
// disabled one, is left alone. The portal calls it for a first OpenID Connect
// sign-in from an allowed email domain.
func (s *Store) EnsureMember(ctx context.Context, email string) (created bool, err error) {
	res, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO portal_users (email, role, active, created_at) VALUES (?, 'member', 1, ?)`,
		normEmail(email), s.ms())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// PortalPassword returns the stored password hash of email ("" when the
// account has none) and whether the account is active. ok is false when the
// email has no portal row.
func (s *Store) PortalPassword(ctx context.Context, email string) (hash string, active, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT password_hash, active FROM portal_users WHERE email = ?", normEmail(email)).Scan(&hash, &active)
	if isNoRows(err) {
		return "", false, false, nil
	}
	return hash, active, err == nil, err
}

// SetPortalPassword replaces the password hash of email and ends that user's
// sessions, except the one opened with keepToken ("" ends them all).
func (s *Store) SetPortalPassword(ctx context.Context, email, passwordHash, keepToken string) error {
	email = normEmail(email)
	return s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "UPDATE portal_users SET password_hash = ? WHERE email = ?", passwordHash, email)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return notFound("Portal user")
		}
		keep := ""
		if keepToken != "" {
			keep = hashHex(keepToken)
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM sessions WHERE email = ? AND token_hash <> ?", email, keep)
		return err
	})
}

// SetPortalUserActive enables or disables a portal user. The portal refuses
// it for the superadmin. Disabling ends the user's sessions, because
// GetSession requires active=1.
func (s *Store) SetPortalUserActive(ctx context.Context, email string, active bool) (PortalUser, error) {
	res, err := s.db.ExecContext(ctx, "UPDATE portal_users SET active = ? WHERE email = ?", b2i(active), normEmail(email))
	if err != nil {
		return PortalUser{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return PortalUser{}, notFound("Portal user")
	}
	u, err := s.GetPortalUser(ctx, email)
	if err != nil {
		return PortalUser{}, err
	}
	return *u, nil
}

// SetPortalUserRole switches a portal user between admin and member. The
// change applies to live sessions, which read the role on every request.
func (s *Store) SetPortalUserRole(ctx context.Context, email, role string) (PortalUser, error) {
	if err := portalRole(role); err != nil {
		return PortalUser{}, err
	}
	res, err := s.db.ExecContext(ctx, "UPDATE portal_users SET role = ? WHERE email = ? AND role <> 'superadmin'", role, normEmail(email))
	if err != nil {
		return PortalUser{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return PortalUser{}, notFound("Portal user")
	}
	u, err := s.GetPortalUser(ctx, email)
	if err != nil {
		return PortalUser{}, err
	}
	return *u, nil
}

// MemberUserIDs lists the app users registered under email, active or not, so a
// member still sees the history of a disabled one.
func (s *Store) MemberUserIDs(ctx context.Context, email string) ([]string, error) {
	return queryAll(ctx, s.db, func(sc scanner) (string, error) {
		var id string
		return id, sc.Scan(&id)
	}, "SELECT id FROM app_users WHERE email = ? COLLATE NOCASE ORDER BY id", normEmail(email))
}

// BindOIDCIdentity binds the OpenID Connect identity (issuer, subject) to
// email on its first sign-in through that issuer. A later sign-in from the
// same issuer with another subject is refused with a 403 *ValidationError
// (identity_mismatch): the address now belongs to a different account at the
// provider. A sign-in from a different issuer (the owner switched provider)
// binds the new identity instead.
func (s *Store) BindOIDCIdentity(ctx context.Context, email, issuer, subject string) error {
	email = normEmail(email)
	u, err := s.GetPortalUser(ctx, email)
	if err != nil {
		return err
	}
	if u == nil {
		return &ValidationError{Status: 403, Code: "portal_access_denied", Message: "This account has not been granted portal access."}
	}
	if u.OIDCIssuer == issuer && u.OIDCSubject != "" && u.OIDCSubject != subject {
		return &ValidationError{Status: 403, Code: "identity_mismatch", Message: "This account does not match the identity granted portal access."}
	}
	_, err = s.db.ExecContext(ctx, "UPDATE portal_users SET oidc_issuer = ?, oidc_subject = ? WHERE email = ?", issuer, subject, email)
	return err
}

func (s *Store) TouchLogin(ctx context.Context, email string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE portal_users SET last_login_at = ? WHERE email = ?", s.ms(), normEmail(email))
	return err
}

func randToken(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// CreateSession starts an 8-hour portal session and purges expired ones. Only
// the token's hash is stored.
func (s *Store) CreateSession(ctx context.Context, email string) (token, csrf string, err error) {
	token, csrf = randToken(32), randToken(24)
	now := s.ms()
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE expires_at < ?", now); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO sessions (token_hash, csrf, email, expires_at) VALUES (?, ?, ?, ?)",
			hashHex(token), csrf, normEmail(email), now+SessionTTL.Milliseconds())
		return err
	})
	if err != nil {
		return "", "", err
	}
	return token, csrf, nil
}

// GetSession returns the live session for token, or nil, nil if it is
// unknown, expired, or its portal user is inactive.
func (s *Store) GetSession(ctx context.Context, token string) (*Session, error) {
	var ss Session
	err := s.db.QueryRowContext(ctx, `SELECT u.email, u.role, s.csrf, s.expires_at, u.password_hash <> '' FROM sessions s
		JOIN portal_users u ON u.email = s.email WHERE s.token_hash = ? AND s.expires_at > ? AND u.active = 1`,
		hashHex(token), s.ms()).Scan(&ss.Email, &ss.Role, &ss.CSRF, &ss.ExpiresAt, &ss.HasPassword)
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ss, nil
}

func (s *Store) DeleteSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE token_hash = ?", hashHex(token))
	return err
}

// PutOIDCTransaction stores a login transaction keyed by the caller-hashed
// state and purges expired ones. expires is ms epoch.
func (s *Store) PutOIDCTransaction(ctx context.Context, stateHash, nonce, verifier string, expires int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM oidc_transactions WHERE expires_at < ?", s.ms()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO oidc_transactions (state_hash, nonce, code_verifier, expires_at) VALUES (?, ?, ?, ?)",
			stateHash, nonce, verifier, expires)
		return err
	})
}

// TakeOIDCTransaction consumes a transaction atomically; ok is false if it is
// unknown, expired or already used.
func (s *Store) TakeOIDCTransaction(ctx context.Context, stateHash string) (nonce, verifier string, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, "DELETE FROM oidc_transactions WHERE state_hash = ? AND expires_at > ? RETURNING nonce, code_verifier",
		stateHash, s.ms()).Scan(&nonce, &verifier)
	if isNoRows(err) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return nonce, verifier, true, nil
}
