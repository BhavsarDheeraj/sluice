package store

import (
	"context"
	"time"
)

// Credit bases: what the spend subtracted from an account's credit is built from.
const (
	CreditBasisConsole = "console_balance"
	// CreditBasisProviderBalance: the credit was read from the provider; only
	// gateway spend since that read is subtracted.
	CreditBasisProviderBalance = "provider_balance"
	// CreditBasisProviderSpend: an admin entered the credit and the provider's
	// daily cost report covers whole days since then (gateway spend fills the
	// partial first day and the days the report has not settled yet).
	CreditBasisProviderSpend = "provider_spend"
	// CreditBasisGateway: an admin entered the credit; only the cost the
	// gateway tracked on this account since then is subtracted.
	CreditBasisGateway = "gateway"
)

const dayMS = int64(24 * time.Hour / time.Millisecond)

// FirstFullDay is the start (ms) of the first UTC day that begins strictly
// after ms. Provider cost buckets are UTC days, so the bucket holding ms
// would count spend from before the credit was entered.
func FirstFullDay(ms int64) int64 {
	return time.UnixMilli(ms).UTC().Truncate(24*time.Hour).UnixMilli() + dayMS
}

// Credit is an account's remaining credit.
type Credit struct {
	Micros              int64  // the credit as entered or read (credit_micros)
	SpentMicros         int64  // the cost subtracted from it
	RemainingMicros     int64  // Micros - SpentMicros, floored at 0
	ProviderSpendMicros *int64 // provider-reported cost counted (provider_spend basis only)
	Basis               string // CreditBasis*
}

// AccountCredit computes a's remaining credit, or nil when none is set.
//
//   - provider_balance: credit minus gateway spend since the read.
//   - manual with provider spend synced through T past the first full day D1:
//     credit minus max(gateway spend since set, gateway[set, D1) +
//     provider[D1, T) + gateway[T, now)). The max keeps a lagging or
//     incomplete report from ever counting less than the gateway saw.
//   - otherwise: credit minus gateway spend since set.
func (s *Store) AccountCredit(ctx context.Context, a Account) (*Credit, error) {
	if c, err := s.consoleCredit(ctx, a); c != nil || err != nil {
		return c, err
	}
	if a.CreditMicros == nil || a.CreditSetAt == nil {
		return nil, nil
	}
	set := *a.CreditSetAt
	d1 := FirstFullDay(set)
	through := d1
	useProvider := a.CreditSource != CreditProviderBalance && a.ProviderSpendMicros != nil &&
		a.ProviderSpendThrough != nil && *a.ProviderSpendThrough > d1
	if useProvider {
		through = *a.ProviderSpendThrough
	}
	var total, before, after int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(cost_micros), 0),
		COALESCE(SUM(CASE WHEN started_at < ? THEN cost_micros END), 0),
		COALESCE(SUM(CASE WHEN started_at >= ? THEN cost_micros END), 0)
		FROM usage_events WHERE account_id = ? AND started_at >= ?`, d1, through, a.ID, set).Scan(&total, &before, &after); err != nil {
		return nil, err
	}
	c := &Credit{Micros: *a.CreditMicros, SpentMicros: total, Basis: CreditBasisGateway}
	switch {
	case a.CreditSource == CreditProviderBalance:
		c.Basis = CreditBasisProviderBalance
	case useProvider:
		c.Basis = CreditBasisProviderSpend
		p := *a.ProviderSpendMicros
		c.ProviderSpendMicros = &p
		c.SpentMicros = max(total, before+p+after)
	}
	c.RemainingMicros = max(c.Micros-c.SpentMicros, 0)
	return c, nil
}

// CreditAccount is an account with the secrets the credit syncer needs.
type CreditAccount struct {
	Account
	APIKey, AdminKey string
}

const creditCols = acctCols + ", api_key_encrypted, admin_key_encrypted"

func (s *Store) scanCreditAccount(r scanner) (CreditAccount, error) {
	var c CreditAccount
	var enc, adminEnc string
	a, err := scanAccountWith(r, &enc, &adminEnc)
	if err != nil {
		return c, err
	}
	c.Account = a
	if enc != "" {
		if c.APIKey, err = decrypt(s.aead, enc); err != nil {
			return c, err
		}
	}
	if adminEnc != "" {
		if c.AdminKey, err = decrypt(s.aead, adminEnc); err != nil {
			return c, err
		}
	}
	return c, nil
}

// ListCreditAccounts returns every enabled account with its decrypted keys.
func (s *Store) ListCreditAccounts(ctx context.Context) ([]CreditAccount, error) {
	return queryAll(ctx, s.db, s.scanCreditAccount, "SELECT "+creditCols+" FROM upstream_accounts WHERE enabled = 1 ORDER BY provider, priority, created_at, id")
}

// GetCreditAccount returns one account (enabled or not) with its decrypted keys.
func (s *Store) GetCreditAccount(ctx context.Context, id string) (CreditAccount, error) {
	c, err := s.scanCreditAccount(s.db.QueryRowContext(ctx, "SELECT "+creditCols+" FROM upstream_accounts WHERE id = ?", id))
	if isNoRows(err) {
		return CreditAccount{}, notFound("Account")
	}
	return c, err
}

// SetProviderBalance records a balance read from the provider as the
// account's credit as of now. Synced provider spend is dropped (the balance
// already includes it) and the sync error cleared.
func (s *Store) SetProviderBalance(ctx context.Context, id string, availableMicros int64) error {
	now := s.ms()
	return s.updateAccount(ctx, `UPDATE upstream_accounts SET credit_source = ?, credit_micros = ?, credit_set_at = ?,
		provider_spend_micros = NULL, provider_spend_through = NULL, credit_synced_at = ?, credit_sync_error = ''
		WHERE id = ?`, CreditProviderBalance, max(availableMicros, 0), now, now, id)
}

// SetProviderSpend records the provider-reported cost of [FirstFullDay(creditSetAt),
// through) for a manual credit and clears the sync error. spend and through
// are nil when no whole day has been reported yet. Nothing changes when the
// credit was re-entered (credit_set_at moved) since the sync read it.
func (s *Store) SetProviderSpend(ctx context.Context, id string, creditSetAt int64, spend, through *int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE upstream_accounts SET provider_spend_micros = ?, provider_spend_through = ?,
		credit_synced_at = ?, credit_sync_error = '' WHERE id = ? AND credit_set_at = ? AND credit_source = ?`,
		nullable(spend), nullable(through), s.ms(), id, creditSetAt, CreditManual)
	return err
}

// RecordCreditSync stamps a sync attempt and its error ("" clears it). msg
// must name no secrets.
func (s *Store) RecordCreditSync(ctx context.Context, id, msg string) error {
	return s.updateAccount(ctx, "UPDATE upstream_accounts SET credit_synced_at = ?, credit_sync_error = ? WHERE id = ?",
		s.ms(), clip(msg, 500), id)
}

// MarkAccountOutOfCredit records that the provider refused a request for
// lack of credit: an account with a credit set now has 0 left as of now. The
// credit source is kept; synced provider spend is dropped. Accounts without
// a credit are left alone.
func (s *Store) MarkAccountOutOfCredit(ctx context.Context, id string) error {
	// Console snapshots may still show a positive balance while billing
	// propagates. Remember the authoritative refusal across linked org keys.
	if _, err := s.db.ExecContext(ctx, `UPDATE console_connections SET exhausted_at = ? WHERE organization_id =
		(SELECT organization_id FROM console_connections WHERE account_id = ?)`, s.ms(), id); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `UPDATE upstream_accounts SET credit_micros = 0, credit_set_at = ?,
		provider_spend_micros = NULL, provider_spend_through = NULL, credit_sync_error = ?
		WHERE id = ? AND credit_micros IS NOT NULL`, s.ms(), OutOfCreditMessage, id)
	return err
}

func (s *Store) updateAccount(ctx context.Context, q string, args ...any) error {
	res, err := s.db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return notFound("Account")
	}
	return nil
}
