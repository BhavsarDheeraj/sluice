package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"strings"
	"time"
)

// ConsoleConnection is an account's billing-session connection: the
// organization it reads, the read status and the last good snapshot. The
// session itself is never part of it.
type ConsoleConnection struct {
	AccountID      string           `json:"account_id"`
	Provider       string           `json:"provider"`
	OrganizationID string           `json:"organization_id"`
	Status         string           `json:"status"` // connected, needs_reconnect or error
	LastAttemptAt  *int64           `json:"last_attempt_at"`
	LastSuccessAt  *int64           `json:"last_success_at"`
	ExhaustedAt    *int64           `json:"exhausted_at"`
	ErrorCode      string           `json:"error_code"`
	HasSession     bool             `json:"has_session"`
	Snapshot       *ConsoleSnapshot `json:"snapshot,omitempty"`
}

type ConsoleGrant struct {
	Name            string `json:"name"`
	RemainingMicros int64  `json:"remaining_micros"`
	ExpiresAt       int64  `json:"expires_at"` // ms epoch; 0 means no expiry
	APIEligible     bool   `json:"api_eligible"`
}

type ConsoleSnapshot struct {
	OrganizationID  string         `json:"organization_id"`
	ObservedAt      int64          `json:"observed_at"`
	Currency        string         `json:"currency"`
	PurchasedMicros int64          `json:"purchased_micros"`
	UnpaidMicros    int64          `json:"unpaid_micros"`
	Promotions      []ConsoleGrant `json:"promotions"`
}

// Available excludes expired and model/product-restricted promotional grants.
// Unpaid amounts remain separate: the console may restrict which credits
// settle them, so subtracting them here would invent a billing rule.
func (s ConsoleSnapshot) Available(now int64) int64 {
	total := s.PurchasedMicros
	for _, g := range s.Promotions {
		if g.APIEligible && (g.ExpiresAt == 0 || g.ExpiresAt > now) {
			total += g.RemainingMicros
		}
	}
	return total
}

var (
	organizationID       = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	openAIOrganizationID = regexp.MustCompile(`^org-[A-Za-z0-9]{8,64}$`)
)

// ConsoleOrganization validates and normalizes a billing organization for the
// account's provider. Anthropic UUIDs are case-insensitive; OpenAI IDs are not.
func ConsoleOrganization(provider, org string) (string, error) {
	org = strings.TrimSpace(org)
	switch provider {
	case "anthropic":
		if !organizationID.MatchString(org) {
			return "", invalid("organization_id", "Enter the organization UUID from Console Settings > Organization.")
		}
		return strings.ToLower(org), nil
	case "openai":
		if !openAIOrganizationID.MatchString(org) {
			return "", invalid("organization_id", "Enter the organization ID (org-…) from OpenAI Platform Settings > Organization.")
		}
		return org, nil
	}
	return "", invalid("provider", "Billing connections support Anthropic and OpenAI accounts.")
}

const consoleCols = `account_id, COALESCE((SELECT a.provider FROM upstream_accounts a WHERE a.id = console_connections.account_id), ''),
	organization_id, status, last_attempt_at, last_success_at, exhausted_at, error_code, session_encrypted <> '', snapshot`

func scanConsole(r scanner) (*ConsoleConnection, error) {
	c := new(ConsoleConnection)
	var attempt, success, exhausted sql.Null[int64]
	var raw string
	err := r.Scan(&c.AccountID, &c.Provider, &c.OrganizationID, &c.Status, &attempt, &success, &exhausted, &c.ErrorCode, &c.HasSession, &raw)
	c.LastAttemptAt, c.LastSuccessAt = ptrOf(attempt), ptrOf(success)
	c.ExhaustedAt = ptrOf(exhausted)
	if err == nil && raw != "" {
		err = json.Unmarshal([]byte(raw), &c.Snapshot)
	}
	return c, err
}

// ConsoleConnection returns the account's billing connection, or nil.
func (s *Store) ConsoleConnection(ctx context.Context, id string) (*ConsoleConnection, error) {
	c, err := scanConsole(s.db.QueryRowContext(ctx, "SELECT "+consoleCols+" FROM console_connections WHERE account_id = ?", id))
	if isNoRows(err) {
		return nil, nil
	}
	return c, err
}

// BillingSession is a stored billing session to read with. Version is an
// opaque marker of the stored session: UpdateBillingRead only lands when the
// session was not replaced (re-imported or disconnected) meanwhile.
type BillingSession struct {
	AccountID      string
	Provider       string
	OrganizationID string
	Session        []byte // the decrypted session JSON
	Version        string
}

// Billing session statuses.
const (
	ConsoleConnected      = "connected"
	ConsoleNeedsReconnect = "needs_reconnect"
	ConsoleError          = "error"
)

func sessionAD(accountID string) string { return "console_session:" + accountID }

func (s *Store) scanBillingSession(r scanner) (BillingSession, error) {
	var b BillingSession
	var enc string
	if err := r.Scan(&b.AccountID, &b.Provider, &b.OrganizationID, &enc); err != nil {
		return b, err
	}
	b.Version = enc
	plain, err := decryptBound(s.aead, enc, sessionAD(b.AccountID))
	b.Session = []byte(plain)
	return b, err
}

const billingSessionCols = `c.account_id, a.provider, c.organization_id, c.session_encrypted
	FROM console_connections c JOIN upstream_accounts a ON a.id = c.account_id`

// GetBillingSession returns the account's stored session, or nil when it
// has none (never imported, disconnected, or signed out).
func (s *Store) GetBillingSession(ctx context.Context, id string) (*BillingSession, error) {
	b, err := s.scanBillingSession(s.db.QueryRowContext(ctx, "SELECT "+billingSessionCols+
		" WHERE c.account_id = ? AND c.session_encrypted <> ''", id))
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// DueBillingSessions returns the sessions to read now: connected or failing
// ones whose last attempt is at least interval old, or for which a read was
// requested since. Signed-out sessions (needs_reconnect) wait for a re-import.
func (s *Store) DueBillingSessions(ctx context.Context, now time.Time, interval time.Duration) ([]BillingSession, error) {
	return queryAll(ctx, s.db, s.scanBillingSession, "SELECT "+billingSessionCols+`
		WHERE c.session_encrypted <> '' AND c.status IN ('connected','error')
		AND (c.last_attempt_at IS NULL OR ? - c.last_attempt_at >= ? OR c.requested_at > c.last_attempt_at)
		ORDER BY COALESCE(c.last_attempt_at, 0), c.account_id`, now.UnixMilli(), interval.Milliseconds())
}

// RequestBillingRead asks the poller to read the account's session on its
// next tick.
func (s *Store) RequestBillingRead(ctx context.Context, id string) error {
	return s.updateAccount(ctx, `UPDATE console_connections SET requested_at = MAX(COALESCE(last_attempt_at, 0) + 1, ?) WHERE account_id = ?`, s.ms(), id)
}

func (s *Store) validSnapshot(org string, snap ConsoleSnapshot) ([]byte, error) {
	const maxMoney = int64(1e15)
	if snap.OrganizationID != org || snap.Currency != "USD" || snap.ObservedAt <= 0 ||
		snap.PurchasedMicros < -maxMoney || snap.PurchasedMicros > maxMoney || snap.UnpaidMicros < 0 || snap.UnpaidMicros > maxMoney || len(snap.Promotions) > 100 {
		return nil, invalid("snapshot", "Billing read has an unexpected organization, currency or amount.")
	}
	for _, g := range snap.Promotions {
		if len(g.Name) > 200 || g.RemainingMicros < 0 || g.RemainingMicros > maxMoney || g.ExpiresAt < 0 {
			return nil, invalid("promotions", "Invalid promotional credit grant.")
		}
	}
	if snap.Promotions == nil {
		snap.Promotions = []ConsoleGrant{}
	}
	return json.Marshal(snap)
}

// SaveBillingSession stores a newly imported session with the snapshot it
// was verified with, replacing any earlier session, status and snapshot of
// the account. Call it only after a successful read.
func (s *Store) SaveBillingSession(ctx context.Context, id, org string, session []byte, snap ConsoleSnapshot) error {
	a, err := s.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	if org, err = ConsoleOrganization(a.Provider, org); err != nil {
		return err
	}
	raw, err := s.validSnapshot(org, snap)
	if err != nil {
		return err
	}
	if len(session) == 0 {
		return invalid("session", "Billing session is empty.")
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO console_connections (account_id, organization_id, session_encrypted, status,
		last_attempt_at, last_success_at, exhausted_at, requested_at, error_code, snapshot) VALUES (?, ?, ?, 'connected', ?, ?, NULL, 0, '', ?)
		ON CONFLICT(account_id) DO UPDATE SET organization_id = excluded.organization_id, session_encrypted = excluded.session_encrypted,
		status = 'connected', last_attempt_at = excluded.last_attempt_at, last_success_at = excluded.last_success_at,
		exhausted_at = NULL, requested_at = 0, error_code = '', snapshot = excluded.snapshot`,
		id, org, encryptBound(s.aead, string(session), sessionAD(id)), s.ms(), snap.ObservedAt, string(raw))
	return err
}

// UpdateBillingRead records a read of b: the session as it is after the read
// (rotated cookies), and either a snapshot (success; status connected) or a
// status and error code. needs_reconnect drops the session; the last good
// snapshot is kept in every case. status "" stores only the session and
// keeps the status (an interrupted read). Nothing changes if the session was
// replaced or removed since b was loaded.
func (s *Store) UpdateBillingRead(ctx context.Context, b BillingSession, session []byte, snap *ConsoleSnapshot, status, code string) error {
	enc := ""
	switch {
	case snap != nil:
		status, code = ConsoleConnected, ""
	case status == ConsoleError || status == ConsoleConnected:
	case status == "":
		if len(session) == 0 {
			return invalid("session", "Billing session is empty.")
		}
		_, err := s.db.ExecContext(ctx, `UPDATE console_connections SET session_encrypted = ? WHERE account_id = ? AND session_encrypted = ?`,
			encryptBound(s.aead, string(session), sessionAD(b.AccountID)), b.AccountID, b.Version)
		return err
	case status == ConsoleNeedsReconnect:
		session = nil
	default:
		return invalid("status", "Unknown billing session status.")
	}
	if len(session) > 0 {
		enc = encryptBound(s.aead, string(session), sessionAD(b.AccountID))
	} else if status != ConsoleNeedsReconnect {
		return invalid("session", "Billing session is empty.")
	}
	if snap == nil {
		_, err := s.db.ExecContext(ctx, `UPDATE console_connections SET session_encrypted = ?, status = ?, error_code = ?, last_attempt_at = ?
			WHERE account_id = ? AND session_encrypted = ?`, enc, status, clip(code, 64), s.ms(), b.AccountID, b.Version)
		return err
	}
	raw, err := s.validSnapshot(b.OrganizationID, *snap)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `UPDATE console_connections SET session_encrypted = ?, status = 'connected', error_code = '',
		last_attempt_at = ?, last_success_at = ?, exhausted_at = NULL, snapshot = ? WHERE account_id = ? AND session_encrypted = ?`,
		enc, s.ms(), snap.ObservedAt, string(raw), b.AccountID, b.Version)
	return err
}

// DeleteConsoleConnection removes the account's billing connection and its
// session.
func (s *Store) DeleteConsoleConnection(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM console_connections WHERE account_id = ?", id)
	return err
}

func (s *Store) consoleCredit(ctx context.Context, a Account) (*Credit, error) {
	c, err := s.ConsoleConnection(ctx, a.ID)
	if err != nil || c == nil || c.Snapshot == nil {
		return nil, err
	}
	snap := c.Snapshot
	var spent int64
	// A credit grant belongs to the organization, so include all linked keys.
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(cost_micros), 0) FROM usage_events WHERE started_at >= ?
		AND account_id IN (SELECT account_id FROM console_connections WHERE organization_id = ?)`, snap.ObservedAt, c.OrganizationID).Scan(&spent)
	if err != nil {
		return nil, err
	}
	available := snap.Available(s.ms())
	if c.ExhaustedAt != nil && *c.ExhaustedAt >= snap.ObservedAt {
		available = 0
	}
	return &Credit{Micros: available, SpentMicros: spent, RemainingMicros: max(0, available-spent), Basis: CreditBasisConsole}, nil
}
