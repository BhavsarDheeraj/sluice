package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

// OfficialBaseURL is the default upstream base URL per provider.
var OfficialBaseURL = map[string]string{
	"anthropic": "https://api.anthropic.com",
	"openai":    "https://api.openai.com",
}

const (
	StatusOK        = "ok"
	StatusExhausted = "exhausted"
	StatusDisabled  = "disabled"

	envRemovedReason = "Key removed from the environment."

	CreditManual          = "manual"
	CreditProviderBalance = "provider_balance"

	// OutOfCreditMessage is recorded as the credit sync error when the
	// router sees the provider refuse a request for lack of credit.
	OutOfCreditMessage = "Provider reported the account is out of credit."
)

const acctCols = `id, provider, name, base_url, priority, enabled, managed, monthly_budget_micros, status, status_reason,
	status_until, last_error, last_error_at, last_used_at, created_at, api_key_encrypted <> '', credit_micros, credit_set_at,
	credit_source, admin_key_encrypted <> '', provider_spend_micros, provider_spend_through, credit_synced_at, credit_sync_error`

func scanAccount(r scanner) (Account, error) { return scanAccountWith(r) }

// scanAccountWith scans acctCols followed by the extra columns into extra.
func scanAccountWith(r scanner, extra ...any) (Account, error) {
	var a Account
	var b, until, errAt, used, credit, creditAt, pSpend, pThrough, synced sql.Null[int64]
	dst := []any{&a.ID, &a.Provider, &a.Name, &a.BaseURL, &a.Priority, &a.Enabled, &a.Managed, &b, &a.Status,
		&a.StatusReason, &until, &a.LastError, &errAt, &used, &a.CreatedAt, &a.HasKey, &credit, &creditAt,
		&a.CreditSource, &a.HasAdminKey, &pSpend, &pThrough, &synced, &a.CreditSyncError}
	err := r.Scan(append(dst, extra...)...)
	a.MonthlyBudgetMicros, a.StatusUntil, a.LastErrorAt, a.LastUsedAt = ptrOf(b), ptrOf(until), ptrOf(errAt), ptrOf(used)
	a.CreditMicros, a.CreditSetAt = ptrOf(credit), ptrOf(creditAt)
	a.ProviderSpendMicros, a.ProviderSpendThrough, a.CreditSyncedAt = ptrOf(pSpend), ptrOf(pThrough), ptrOf(synced)
	return a, err
}

// ListAccounts returns every upstream account ordered by provider, then priority.
func (s *Store) ListAccounts(ctx context.Context) ([]Account, error) {
	return queryAll(ctx, s.db, scanAccount, "SELECT "+acctCols+" FROM upstream_accounts ORDER BY provider, priority, created_at, id")
}

func (s *Store) GetAccount(ctx context.Context, id string) (Account, error) {
	a, err := scanAccount(s.db.QueryRowContext(ctx, "SELECT "+acctCols+" FROM upstream_accounts WHERE id = ?", id))
	if isNoRows(err) {
		return Account{}, notFound("Account")
	}
	return a, err
}

// GetAccountSecret returns the account with its decrypted API key.
func (s *Store) GetAccountSecret(ctx context.Context, id string) (core.Account, error) {
	var a core.Account
	var enc string
	err := s.db.QueryRowContext(ctx, "SELECT id, provider, name, base_url, api_key_encrypted FROM upstream_accounts WHERE id = ?", id).
		Scan(&a.ID, &a.Provider, &a.Name, &a.BaseURL, &enc)
	if isNoRows(err) {
		return core.Account{}, notFound("Account")
	}
	if err != nil {
		return core.Account{}, err
	}
	if enc != "" {
		if a.APIKey, err = decrypt(s.aead, enc); err != nil {
			return core.Account{}, err
		}
	}
	return a, nil
}

func validBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 1000 || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", invalid("base_url", "Base URL must be an absolute URL without credentials, query or fragment.")
	}
	switch h := u.Hostname(); {
	case u.Scheme == "https":
	case u.Scheme == "http" && (h == "localhost" || h == "127.0.0.1" || h == "::1"):
	default:
		return "", invalid("base_url", "Base URL must use HTTPS (HTTP only for localhost).")
	}
	return strings.TrimRight(raw, "/"), nil
}

func validProvider(p string) error {
	if _, ok := OfficialBaseURL[p]; !ok {
		return invalid("provider", "Provider must be anthropic or openai.")
	}
	return nil
}

func (s *Store) CreateAccount(ctx context.Context, in AccountInput) (Account, error) {
	if in.Provider == nil {
		return Account{}, invalid("provider", "Provider must be anthropic or openai.")
	}
	if err := validProvider(*in.Provider); err != nil {
		return Account{}, err
	}
	if in.APIKey == nil || strings.TrimSpace(*in.APIKey) == "" {
		return Account{}, invalid("api_key", "API key is required.")
	}
	if in.Name == nil {
		return Account{}, invalid("name", "Account name is required.")
	}
	a := Account{ID: newID("acct"), Provider: *in.Provider, BaseURL: OfficialBaseURL[*in.Provider], Priority: 100,
		Enabled: true, Managed: "db", Status: StatusOK, CreatedAt: s.ms(), CreditSource: CreditManual}
	enc, err := s.applyAccount(&a, in)
	if err != nil {
		return Account{}, err
	}
	adminEnc, err := s.adminKey(in)
	if err != nil {
		return Account{}, err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO upstream_accounts (id, provider, name, base_url, api_key_encrypted, priority,
		enabled, managed, monthly_budget_micros, status, created_at, credit_micros, credit_set_at, admin_key_encrypted)
		VALUES (?, ?, ?, ?, ?, ?, ?, 'db', ?, 'ok', ?, ?, ?, ?)`,
		a.ID, a.Provider, a.Name, a.BaseURL, enc, a.Priority, b2i(a.Enabled), nullable(a.MonthlyBudgetMicros), a.CreatedAt,
		nullable(a.CreditMicros), nullable(a.CreditSetAt), adminEnc)
	a.HasKey, a.HasAdminKey = true, adminEnc != ""
	return a, err
}

// UpdateAccount edits an account. An empty or nil APIKey keeps the current
// key; a new key resets the status to ok. Env-managed accounts accept
// everything except BaseURL and APIKey, which come from the environment; the
// admin key is always the portal's to set. A new credit balance makes the
// credit manual and drops the synced provider spend.
func (s *Store) UpdateAccount(ctx context.Context, id string, in AccountInput) (Account, error) {
	a, err := s.GetAccount(ctx, id)
	if err != nil {
		return Account{}, err
	}
	if in.Provider != nil && *in.Provider != a.Provider {
		return Account{}, invalid("provider", "The provider of an account cannot be changed.")
	}
	if in.APIKey != nil && strings.TrimSpace(*in.APIKey) == "" {
		in.APIKey = nil
	}
	if a.Managed == "env" && (in.BaseURL != nil || in.APIKey != nil) {
		return Account{}, invalid("managed", "This account's key and base URL come from environment variables; change them on the server.")
	}
	oldBase := a.BaseURL
	enc, err := s.applyAccount(&a, in)
	if err != nil {
		return Account{}, err
	}
	// The stored key only ever goes to the host it was entered for: a new
	// base URL needs the key re-entered, or anyone with portal access could
	// point the account at their own server and receive the secret.
	if a.BaseURL != oldBase && enc == "" {
		return Account{}, invalid("api_key", "Changing the base URL requires entering the API key again.")
	}
	adminEnc, err := s.adminKey(in)
	if err != nil {
		return Account{}, err
	}
	// The same goes for the admin key: it stays only if re-entered.
	if a.BaseURL != oldBase && adminEnc == "" && a.HasAdminKey && !in.ClearAdminKey {
		return Account{}, invalid("admin_key", "Changing the base URL requires entering the admin key again (or removing it).")
	}
	if enc != "" {
		a.Status, a.StatusReason, a.StatusUntil, a.HasKey = StatusOK, "", nil, true
	}
	switch {
	case adminEnc != "":
		a.HasAdminKey = true
	case in.ClearAdminKey:
		a.HasAdminKey = false
	}
	if in.CreditMicros != nil {
		a.CreditSource, a.ProviderSpendMicros, a.ProviderSpendThrough, a.CreditSyncError = CreditManual, nil, nil, ""
	}
	_, err = s.db.ExecContext(ctx, `UPDATE upstream_accounts SET name = ?, base_url = ?, priority = ?, enabled = ?,
		monthly_budget_micros = ?, api_key_encrypted = CASE WHEN ? = '' THEN api_key_encrypted ELSE ? END,
		admin_key_encrypted = CASE WHEN ? <> '' THEN ? WHEN ? THEN '' ELSE admin_key_encrypted END,
		status = ?, status_reason = ?, status_until = ?, credit_micros = ?, credit_set_at = ?, credit_source = ?,
		provider_spend_micros = ?, provider_spend_through = ?, credit_sync_error = ? WHERE id = ?`,
		a.Name, a.BaseURL, a.Priority, b2i(a.Enabled), nullable(a.MonthlyBudgetMicros), enc, enc,
		adminEnc, adminEnc, b2i(in.ClearAdminKey),
		a.Status, a.StatusReason, nullable(a.StatusUntil), nullable(a.CreditMicros), nullable(a.CreditSetAt), a.CreditSource,
		nullable(a.ProviderSpendMicros), nullable(a.ProviderSpendThrough), a.CreditSyncError, id)
	return a, err
}

// adminKey validates in.AdminKey and returns it encrypted ("" if absent).
func (s *Store) adminKey(in AccountInput) (string, error) {
	if in.AdminKey == nil || strings.TrimSpace(*in.AdminKey) == "" {
		return "", nil
	}
	if in.ClearAdminKey {
		return "", invalid("admin_key", "Either enter a new admin key or remove it, not both.")
	}
	key := strings.TrimSpace(*in.AdminKey)
	if !validKey(key) {
		return "", invalid("admin_key", "Admin key must be at most 2000 characters without spaces or control characters.")
	}
	return encrypt(s.aead, key), nil
}

func validKey(key string) bool {
	return len(key) <= 2000 && !strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r == 0x7f })
}

// applyAccount validates in onto a and returns the encrypted new key ("" if unchanged).
func (s *Store) applyAccount(a *Account, in AccountInput) (string, error) {
	var err error
	if in.Name != nil {
		if a.Name, err = text("name", "Account name", *in.Name, 80, true); err != nil {
			return "", err
		}
	}
	if in.BaseURL != nil {
		if strings.TrimSpace(*in.BaseURL) == "" {
			a.BaseURL = OfficialBaseURL[a.Provider]
		} else if a.BaseURL, err = validBaseURL(*in.BaseURL); err != nil {
			return "", err
		}
	}
	if in.Priority != nil {
		if *in.Priority < 0 || *in.Priority > 1_000_000 {
			return "", invalid("priority", "Priority must be between 0 and 1000000.")
		}
		a.Priority = *in.Priority
	}
	if in.Enabled != nil {
		a.Enabled = *in.Enabled
	}
	a.MonthlyBudgetMicros = applyNull(a.MonthlyBudgetMicros, in.MonthlyBudgetMicros)
	if err := budget("monthly_budget", a.MonthlyBudgetMicros); err != nil {
		return "", err
	}
	if in.CreditMicros != nil {
		a.CreditMicros = applyNull(a.CreditMicros, in.CreditMicros)
		if a.CreditMicros != nil && *a.CreditMicros < 0 {
			return "", invalid("credit", "Credit balance cannot be negative.")
		}
		a.CreditSetAt = nil
		if a.CreditMicros != nil {
			now := s.ms()
			a.CreditSetAt = &now
		}
	}
	if in.APIKey == nil {
		return "", nil
	}
	key := strings.TrimSpace(*in.APIKey)
	if !validKey(key) {
		return "", invalid("api_key", "API key must be at most 2000 characters without spaces or control characters.")
	}
	return encrypt(s.aead, key), nil
}

// DeleteAccount removes a DB-managed account. Usage history keeps its account_id.
func (s *Store) DeleteAccount(ctx context.Context, id string) error {
	a, err := s.GetAccount(ctx, id)
	if err != nil {
		return err
	}
	if a.Managed == "env" {
		return invalid("managed", "Environment-managed accounts cannot be deleted; remove the key from the environment instead.")
	}
	_, err = s.db.ExecContext(ctx, "DELETE FROM upstream_accounts WHERE id = ?", id)
	return err
}

// SyncEnvAccounts upserts env-managed accounts env_<provider>_<n> (1-based)
// for keys, keeping admin edits of priority/enabled/budget. A changed key
// resets the status. Rows beyond len(keys) are disabled; they are re-enabled
// when a key reappears at their index.
func (s *Store) SyncEnvAccounts(ctx context.Context, provider, baseURL string, keys []string) error {
	if err := validProvider(provider); err != nil {
		return err
	}
	if baseURL == "" {
		baseURL = OfficialBaseURL[provider]
	}
	baseURL = strings.TrimRight(baseURL, "/")
	type row struct {
		enc, reason string
		enabled     bool
	}
	existing := map[string]row{}
	rows, err := s.db.QueryContext(ctx, "SELECT id, api_key_encrypted, status_reason, enabled FROM upstream_accounts WHERE managed = 'env' AND provider = ?", provider)
	if err != nil {
		return err
	}
	for rows.Next() {
		var id string
		var r row
		if err := rows.Scan(&id, &r.enc, &r.reason, &r.enabled); err != nil {
			rows.Close()
			return err
		}
		existing[id] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	now := s.ms()
	return s.tx(ctx, func(tx *sql.Tx) error {
		want := map[string]bool{}
		for i, key := range keys {
			key = strings.TrimSpace(key)
			if key == "" {
				continue
			}
			id := fmt.Sprintf("env_%s_%d", provider, i+1)
			want[id] = true
			cur, ok := existing[id]
			if !ok {
				if _, err := tx.ExecContext(ctx, `INSERT INTO upstream_accounts (id, provider, name, base_url, api_key_encrypted,
					priority, enabled, managed, status, created_at) VALUES (?, ?, ?, ?, ?, 100, 1, 'env', 'ok', ?)`,
					id, provider, fmt.Sprintf("%s env key %d", provider, i+1), baseURL, encrypt(s.aead, key), now); err != nil {
					return err
				}
				continue
			}
			if old, err := decrypt(s.aead, cur.enc); err != nil || old != key {
				if _, err := tx.ExecContext(ctx, `UPDATE upstream_accounts SET api_key_encrypted = ?, status = 'ok', status_reason = '',
					status_until = NULL, last_error = '' WHERE id = ?`, encrypt(s.aead, key), id); err != nil {
					return err
				}
			}
			// A stored admin key belongs to the old host: drop it when the
			// environment moves the account elsewhere.
			if _, err := tx.ExecContext(ctx, `UPDATE upstream_accounts SET base_url = ?,
				admin_key_encrypted = CASE WHEN base_url = ? THEN admin_key_encrypted ELSE '' END,
				enabled = CASE WHEN status_reason = ? THEN 1 ELSE enabled END,
				status_reason = CASE WHEN status_reason = ? THEN '' ELSE status_reason END WHERE id = ?`,
				baseURL, baseURL, envRemovedReason, envRemovedReason, id); err != nil {
				return err
			}
		}
		for id := range existing {
			if !want[id] {
				if _, err := tx.ExecContext(ctx, "UPDATE upstream_accounts SET enabled = 0, status_reason = ? WHERE id = ?", envRemovedReason, id); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// SetAccountStatus persists an account's health. A non-empty lastErr also
// records last_error and last_error_at.
func (s *Store) SetAccountStatus(ctx context.Context, id, status, reason string, until *int64, lastErr string) error {
	switch status {
	case StatusOK, StatusExhausted, StatusDisabled:
	default:
		return invalid("status", "Unknown account status %q.", status)
	}
	reason, lastErr = clip(reason, 500), clip(lastErr, 500)
	res, err := s.db.ExecContext(ctx, `UPDATE upstream_accounts SET status = ?, status_reason = ?, status_until = ?,
		last_error = CASE WHEN ? = '' THEN last_error ELSE ? END,
		last_error_at = CASE WHEN ? = '' THEN last_error_at ELSE ? END WHERE id = ?`,
		status, reason, nullable(until), lastErr, lastErr, lastErr, s.ms(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return notFound("Account")
	}
	return nil
}

// TouchAccount records last_used_at, at most once a minute per account.
func (s *Store) TouchAccount(ctx context.Context, id string) error {
	if !s.shouldTouch("a:" + id) {
		return nil
	}
	_, err := s.db.ExecContext(ctx, "UPDATE upstream_accounts SET last_used_at = ? WHERE id = ?", s.ms(), id)
	return err
}
