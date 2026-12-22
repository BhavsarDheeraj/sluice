package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
)

// schemaVersion is stamped into PRAGMA user_version. The project has shipped
// a single schema so far; a later change bumps this and adds its statements
// to upgrades.
const schemaVersion = 1

const ddl = `
CREATE TABLE apps (id TEXT PRIMARY KEY, name TEXT NOT NULL, description TEXT NOT NULL DEFAULT '',
  default_model TEXT NOT NULL, allowed_models TEXT NOT NULL DEFAULT '[]', active INTEGER NOT NULL DEFAULT 1,
  monthly_budget_micros INTEGER, rpm_limit INTEGER, created_at INTEGER NOT NULL);
CREATE TABLE app_users (id TEXT PRIMARY KEY, app_id TEXT NOT NULL REFERENCES apps(id), name TEXT NOT NULL,
  external_id TEXT NOT NULL, email TEXT NOT NULL DEFAULT '', active INTEGER NOT NULL DEFAULT 1,
  monthly_budget_micros INTEGER, created_at INTEGER NOT NULL, UNIQUE(app_id, external_id));
CREATE TABLE api_keys (id TEXT PRIMARY KEY, app_id TEXT NOT NULL REFERENCES apps(id),
  user_id TEXT REFERENCES app_users(id), name TEXT NOT NULL, prefix TEXT NOT NULL, key_hash TEXT NOT NULL UNIQUE,
  created_at INTEGER NOT NULL, last_used_at INTEGER, revoked_at INTEGER,
  monthly_budget_micros INTEGER, rpm_limit INTEGER, allowed_models TEXT, expires_at INTEGER);
CREATE TABLE upstream_accounts (id TEXT PRIMARY KEY,
  provider TEXT NOT NULL CHECK(provider IN ('anthropic','openai')), name TEXT NOT NULL, base_url TEXT NOT NULL,
  api_key_encrypted TEXT NOT NULL DEFAULT '', priority INTEGER NOT NULL DEFAULT 100, enabled INTEGER NOT NULL DEFAULT 1,
  managed TEXT NOT NULL DEFAULT 'db' CHECK(managed IN ('db','env')), monthly_budget_micros INTEGER,
  status TEXT NOT NULL DEFAULT 'ok' CHECK(status IN ('ok','exhausted','disabled')), status_reason TEXT NOT NULL DEFAULT '',
  status_until INTEGER, last_error TEXT NOT NULL DEFAULT '', last_error_at INTEGER, last_used_at INTEGER,
  created_at INTEGER NOT NULL, credit_micros INTEGER, credit_set_at INTEGER,
  admin_key_encrypted TEXT NOT NULL DEFAULT '',
  credit_source TEXT NOT NULL DEFAULT 'manual' CHECK(credit_source IN ('manual','provider_balance')),
  provider_spend_micros INTEGER, provider_spend_through INTEGER, credit_synced_at INTEGER,
  credit_sync_error TEXT NOT NULL DEFAULT '');
CREATE TABLE model_aliases (alias TEXT PRIMARY KEY, description TEXT NOT NULL DEFAULT '',
  targets TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('chat','embedding')), builtin INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE model_prices (model TEXT PRIMARY KEY, provider TEXT NOT NULL,
  input_micros INTEGER NOT NULL, output_micros INTEGER NOT NULL, cache_read_micros INTEGER NOT NULL,
  cache_write_micros INTEGER NOT NULL, long_threshold INTEGER, long_input_micros INTEGER, long_output_micros INTEGER,
  long_cache_read_micros INTEGER, long_cache_write_micros INTEGER, updated_at INTEGER NOT NULL);
CREATE TABLE usage_events (id TEXT PRIMARY KEY, app_id TEXT NOT NULL REFERENCES apps(id),
  user_id TEXT REFERENCES app_users(id), key_id TEXT REFERENCES api_keys(id), model TEXT, provider TEXT,
  upstream_model TEXT, account_id TEXT, attempts INTEGER NOT NULL DEFAULT 0, status INTEGER NOT NULL, error_code TEXT,
  started_at INTEGER NOT NULL, duration_ms INTEGER NOT NULL, stream INTEGER NOT NULL,
  input_tokens INTEGER, output_tokens INTEGER, cached_tokens INTEGER, cache_write_tokens INTEGER,
  reasoning_tokens INTEGER, total_tokens INTEGER, cost_micros INTEGER, web_searches INTEGER);
CREATE INDEX usage_time ON usage_events(started_at);
CREATE INDEX usage_app_time ON usage_events(app_id, started_at);
CREATE INDEX usage_user_time ON usage_events(user_id, started_at);
CREATE INDEX usage_key_time ON usage_events(key_id, started_at);
CREATE INDEX usage_account_time ON usage_events(account_id, started_at);
` + portalUsersDDL + `
CREATE TABLE sessions (token_hash TEXT PRIMARY KEY, csrf TEXT NOT NULL, email TEXT NOT NULL,
  expires_at INTEGER NOT NULL);
CREATE TABLE oidc_transactions (state_hash TEXT PRIMARY KEY, nonce TEXT NOT NULL,
  code_verifier TEXT NOT NULL, expires_at INTEGER NOT NULL);
CREATE TABLE platform_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
` + consoleDDL + requestsDDL + auditDDL + telegramDDL

// portalUsersDDL holds the people who may sign in. Exactly one row is the
// superadmin (the owner): the unique index refuses a second one. members only
// read their own keys and usage; admins manage the gateway. password_hash is
// empty for an account that signs in through OpenID Connect only, and
// (oidc_issuer, oidc_subject) is the identity bound on the first such sign-in.
const portalUsersDDL = `CREATE TABLE portal_users (email TEXT PRIMARY KEY COLLATE NOCASE,
  role TEXT NOT NULL CHECK(role IN ('superadmin','admin','member')), active INTEGER NOT NULL DEFAULT 1,
  password_hash TEXT NOT NULL DEFAULT '', oidc_issuer TEXT NOT NULL DEFAULT '', oidc_subject TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL, last_login_at INTEGER);
CREATE UNIQUE INDEX portal_users_one_superadmin ON portal_users(role) WHERE role = 'superadmin';`

// consoleDDL holds each account's imported billing session (encrypted,
// bound to the account id), its read status and the last good snapshot.
const consoleDDL = `CREATE TABLE console_connections (
  account_id TEXT PRIMARY KEY REFERENCES upstream_accounts(id) ON DELETE CASCADE,
  organization_id TEXT NOT NULL, session_encrypted TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT 'connected' CHECK(status IN ('connected','needs_reconnect','error')),
  last_attempt_at INTEGER, last_success_at INTEGER, exhausted_at INTEGER, requested_at INTEGER NOT NULL DEFAULT 0,
  error_code TEXT NOT NULL DEFAULT '', snapshot TEXT NOT NULL DEFAULT '');`

// requestsDDL holds members' requests for a key on an app or for a new app.
// An approved request keeps the issued key's secret (encrypted, bound to the
// request id) so the requester can read it in the portal.
const requestsDDL = `
CREATE TABLE access_requests (id TEXT PRIMARY KEY, email TEXT NOT NULL COLLATE NOCASE,
  kind TEXT NOT NULL CHECK(kind IN ('key','app')), app_id TEXT REFERENCES apps(id), app_name TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'pending'
  CHECK(status IN ('pending','approved','rejected','cancelled')),
  key_id TEXT REFERENCES api_keys(id), secret_encrypted TEXT NOT NULL DEFAULT '', decided_by TEXT NOT NULL DEFAULT '',
  decision_note TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, decided_at INTEGER);
CREATE INDEX access_requests_email ON access_requests(email, created_at);`

// upgrades[v] moves a database from user_version v to v+1. It is empty while
// there is only one schema version.
var upgrades = map[int]string{}

// ensureSchema creates every table on a fresh database (user_version 0), or
// applies upgrades in order, and stamps it with schemaVersion. A database
// stamped by a newer binary is refused.
func (s *Store) ensureSchema(ctx context.Context) error {
	var ver int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&ver); err != nil {
		return err
	}
	switch {
	case ver == schemaVersion:
		return nil
	case ver < 0 || ver > schemaVersion:
		return fmt.Errorf("database schema version %d is not supported by this binary (want %d)", ver, schemaVersion)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		if ver == 0 {
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				return err
			}
		} else {
			for v := ver; v < schemaVersion; v++ {
				if _, err := tx.ExecContext(ctx, upgrades[v]); err != nil {
					return fmt.Errorf("upgrade schema %d -> %d: %w", v, v+1, err)
				}
			}
		}
		_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion))
		return err
	})
}

type seedAlias struct {
	alias, kind, desc string
	targets           []AliasTarget
}

func builtinAliases() []seedAlias {
	t := func(pairs ...string) []AliasTarget {
		var out []AliasTarget
		for i := 0; i < len(pairs); i += 2 {
			out = append(out, AliasTarget{Provider: pairs[i], Model: pairs[i+1]})
		}
		return out
	}
	best := t("anthropic", "claude-opus-5-5", "openai", "gpt-6.2-sol")
	balanced := t("anthropic", "claude-sonnet-5-5", "openai", "gpt-6.1-terra")
	fast := t("anthropic", "claude-haiku-5-5", "openai", "gpt-6-luna")
	return []seedAlias{
		{"best", "chat", "Most capable tier (Claude Opus, GPT Sol fallback).", best},
		{"balanced", "chat", "Default tier (Claude Sonnet, GPT Terra fallback).", balanced},
		{"fast", "chat", "Fast, low-cost tier (Claude Haiku, GPT Luna fallback).", fast},
		{"embed", "embedding", "Text embeddings (small).", t("openai", "text-embedding-3-small")},
		{"embed-large", "embedding", "Text embeddings (large).", t("openai", "text-embedding-3-large")},
	}
}

// seed inserts each built-in row once per database, ever: a platform_meta
// marker records that it was seeded, so an admin's edit or delete survives
// every later boot (and the backup command, which opens the store too), while
// a built-in added by a newer release still arrives.
func (s *Store) seed(ctx context.Context) error {
	now := s.ms()
	return s.tx(ctx, func(tx *sql.Tx) error {
		first := func(key string) (bool, error) {
			res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO platform_meta (key, value) VALUES (?, '1')`, "seeded:"+key)
			if err != nil {
				return false, err
			}
			n, err := res.RowsAffected()
			return n == 1, err
		}
		for _, a := range builtinAliases() {
			if ok, err := first("alias:" + a.alias); err != nil || !ok {
				if err != nil {
					return err
				}
				continue
			}
			targets, _ := json.Marshal(a.targets)
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO model_aliases (alias, description, targets, kind, builtin, created_at, updated_at)
				VALUES (?, ?, ?, ?, 1, ?, ?)`, a.alias, a.desc, string(targets), a.kind, now, now); err != nil {
				return err
			}
		}
		for _, p := range defaultPrices() {
			if ok, err := first("price:" + p.Model); err != nil || !ok {
				if err != nil {
					return err
				}
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO model_prices (model, provider, input_micros, output_micros,
				cache_read_micros, cache_write_micros, long_threshold, long_input_micros, long_output_micros,
				long_cache_read_micros, long_cache_write_micros, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				p.Model, p.Provider, p.InputMicros, p.OutputMicros, p.CacheReadMicros, p.CacheWriteMicros,
				nullable(p.LongThreshold), nullable(p.LongInputMicros), nullable(p.LongOutputMicros),
				nullable(p.LongCacheReadMicros), nullable(p.LongCacheWriteMicros), now); err != nil {
				return err
			}
		}
		return nil
	})
}
