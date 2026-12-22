package store

import (
	"context"
	"database/sql"
	"encoding/json"
)

// signInKey is the platform_meta row holding the OpenID Connect settings. It
// doubles as the additional data the client secret is encrypted with, so the
// ciphertext cannot be copied to another row.
const signInKey = "signin:oidc"

// SignIn is the optional OpenID Connect sign-in the owner sets up in the
// portal. ClientSecret is stored encrypted like upstream API keys and is
// never serialised.
type SignIn struct {
	Issuer       string `json:"issuer"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"-"`
	// Label is the text of the sign-in button.
	Label string `json:"label"`
	// AllowedDomains lists the email domains whose users may sign in without
	// being added first (they become members). Empty: only people already on
	// the Portal access page.
	AllowedDomains []string `json:"allowed_domains"`
}

type signInRow struct {
	SignIn
	SecretEncrypted string `json:"client_secret_encrypted"`
}

// GetSignIn returns the OpenID Connect settings, or nil, nil when none are
// saved.
func (s *Store) GetSignIn(ctx context.Context) (*SignIn, error) {
	return getSignIn(ctx, s, s.db)
}

func getSignIn(ctx context.Context, s *Store, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (*SignIn, error) {
	var raw string
	err := q.QueryRowContext(ctx, "SELECT value FROM platform_meta WHERE key = ?", signInKey).Scan(&raw)
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var row signInRow
	if err := json.Unmarshal([]byte(raw), &row); err != nil {
		return nil, err
	}
	if row.SecretEncrypted != "" {
		if row.ClientSecret, err = decryptBound(s.aead, row.SecretEncrypted, signInKey); err != nil {
			return nil, err
		}
	}
	if row.AllowedDomains == nil {
		row.AllowedDomains = []string{}
	}
	return &row.SignIn, nil
}

// PutSignIn saves the OpenID Connect settings. An empty ClientSecret keeps
// the stored one; validating the values is the portal's job.
func (s *Store) PutSignIn(ctx context.Context, in SignIn) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if in.ClientSecret == "" {
			cur, err := getSignIn(ctx, s, tx)
			if err != nil {
				return err
			}
			if cur != nil {
				in.ClientSecret = cur.ClientSecret
			}
		}
		row := signInRow{SignIn: in}
		if in.ClientSecret != "" {
			row.SecretEncrypted = encryptBound(s.aead, in.ClientSecret, signInKey)
		}
		if row.AllowedDomains == nil {
			row.AllowedDomains = []string{}
		}
		b, err := json.Marshal(row)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO platform_meta (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, signInKey, string(b))
		return err
	})
}

// DeleteSignIn removes the OpenID Connect settings and every login still in
// flight, and reports whether any settings were stored.
func (s *Store) DeleteSignIn(ctx context.Context) (bool, error) {
	var n int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "DELETE FROM platform_meta WHERE key = ?", signInKey)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		_, err = tx.ExecContext(ctx, "DELETE FROM oidc_transactions")
		return err
	})
	return n > 0, err
}
