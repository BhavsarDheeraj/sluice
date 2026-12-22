package store

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/pricing"
	_ "modernc.org/sqlite"
)

// DBFile is the database file name inside the data dir; the key file is DBFile + ".key".
const DBFile = "sluice.sqlite"

const touchEvery = time.Minute // last_used_at write throttle

type Store struct {
	db   *sql.DB // the single writer connection; also used inside transactions
	rdb  *sql.DB // query_only pool for reports and key lookups, so they never wait behind the writer
	path string
	aead cipher.AEAD
	now  func() time.Time

	aliases atomic.Pointer[map[string]Alias]
	prices  atomic.Pointer[map[string]Price]

	spend spendCache

	testHookAfterInsert func() // widens the insert/increment window in race tests

	touchMu sync.Mutex
	touched map[string]int64 // key/account id -> last last_used_at write (ms)
}

type App struct {
	ID                  string   `json:"id"`
	Name                string   `json:"name"`
	Description         string   `json:"description"`
	DefaultModel        string   `json:"default_model"`
	AllowedModels       []string `json:"allowed_models"`
	Active              bool     `json:"active"`
	MonthlyBudgetMicros *int64   `json:"monthly_budget_micros"`
	RPMLimit            *int     `json:"rpm_limit"`
	CreatedAt           int64    `json:"created_at"`
}

type AppUser struct {
	ID                  string `json:"id"`
	AppID               string `json:"app_id"`
	Name                string `json:"name"`
	ExternalID          string `json:"external_id"`
	Email               string `json:"email"`
	Active              bool   `json:"active"`
	MonthlyBudgetMicros *int64 `json:"monthly_budget_micros"`
	CreatedAt           int64  `json:"created_at"`
}

type APIKey struct {
	ID                  string   `json:"id"`
	AppID               string   `json:"app_id"`
	UserID              *string  `json:"user_id"`
	Name                string   `json:"name"`
	Prefix              string   `json:"prefix"`
	CreatedAt           int64    `json:"created_at"`
	LastUsedAt          *int64   `json:"last_used_at"`
	RevokedAt           *int64   `json:"revoked_at"`
	MonthlyBudgetMicros *int64   `json:"monthly_budget_micros"`
	RPMLimit            *int     `json:"rpm_limit"`
	AllowedModels       []string `json:"allowed_models"` // nil = inherit app
	ExpiresAt           *int64   `json:"expires_at"`     // ms epoch; nil = never
}

// Account is an upstream account without its secret.
type Account struct {
	ID                  string `json:"id"`
	Provider            string `json:"provider"`
	Name                string `json:"name"`
	BaseURL             string `json:"base_url"`
	Priority            int    `json:"priority"`
	Enabled             bool   `json:"enabled"`
	Managed             string `json:"managed"`
	MonthlyBudgetMicros *int64 `json:"monthly_budget_micros"`
	Status              string `json:"status"`
	StatusReason        string `json:"status_reason"`
	StatusUntil         *int64 `json:"status_until"`
	LastError           string `json:"last_error"`
	LastErrorAt         *int64 `json:"last_error_at"`
	LastUsedAt          *int64 `json:"last_used_at"`
	CreatedAt           int64  `json:"created_at"`
	HasKey              bool   `json:"has_key"`
	CreditMicros        *int64 `json:"credit_micros"` // balance as last entered by an admin or read from the provider
	CreditSetAt         *int64 `json:"credit_set_at"` // when CreditMicros was entered or read (ms)
	// CreditSource is CreditManual (entered by an admin) or
	// CreditProviderBalance (read from the provider by the credit syncer).
	CreditSource string `json:"credit_source"`
	HasAdminKey  bool   `json:"has_admin_key"` // a provider Admin key is stored for billing reads
	// ProviderSpendMicros is the provider-reported cost of the complete UTC
	// day buckets from the first whole day after CreditSetAt up to
	// ProviderSpendThrough (ms, exclusive); nil until a sync has counted one.
	ProviderSpendMicros  *int64 `json:"provider_spend_micros"`
	ProviderSpendThrough *int64 `json:"provider_spend_through"`
	CreditSyncedAt       *int64 `json:"credit_synced_at"` // last credit sync attempt (ms)
	CreditSyncError      string `json:"credit_sync_error"`
}

type AliasTarget struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type Alias struct {
	Alias       string        `json:"alias"`
	Description string        `json:"description"`
	Kind        string        `json:"kind"`
	Targets     []AliasTarget `json:"targets"`
	Builtin     bool          `json:"builtin"`
	UpdatedAt   int64         `json:"updated_at"`
}

// Price is defined in package pricing so that pricing.Cost can take it
// without importing store.
type Price = pricing.Price

type UsageEvent struct {
	ID               string  `json:"id"`
	AppID            string  `json:"app_id"`
	UserID           *string `json:"user_id"`
	KeyID            *string `json:"key_id"`
	Model            string  `json:"model"`
	Provider         string  `json:"provider"`
	UpstreamModel    string  `json:"upstream_model"`
	AccountID        string  `json:"account_id"`
	Attempts         int     `json:"attempts"`
	Status           int     `json:"status"`
	ErrorCode        string  `json:"error_code"`
	StartedAt        int64   `json:"started_at"`
	DurationMS       int64   `json:"duration_ms"`
	Stream           bool    `json:"stream"`
	InputTokens      *int    `json:"input_tokens"`
	OutputTokens     *int    `json:"output_tokens"`
	CachedTokens     *int    `json:"cached_tokens"`
	CacheWriteTokens *int    `json:"cache_write_tokens"`
	ReasoningTokens  *int    `json:"reasoning_tokens"`
	TotalTokens      *int    `json:"total_tokens"`
	CostMicros       *int64  `json:"cost_micros"`
	WebSearches      *int    `json:"web_searches"`
}

// PortalUser is a person who may sign in to the portal. The password hash
// never leaves the store through this struct: HasPassword only says whether
// one is set (false = the account signs in through OpenID Connect only).
type PortalUser struct {
	Email       string `json:"email"`
	Role        string `json:"role"`
	Active      bool   `json:"active"`
	HasPassword bool   `json:"has_password"`
	// OIDCIssuer and OIDCSubject are the identity bound on the first OpenID
	// Connect sign-in ("" until then).
	OIDCIssuer  string `json:"oidc_issuer"`
	OIDCSubject string `json:"oidc_subject"`
	CreatedAt   int64  `json:"created_at"`
	LastLoginAt *int64 `json:"last_login_at"`
}

type Session struct {
	Email     string `json:"email"`
	Role      string `json:"role"`
	CSRF      string `json:"csrf"`
	ExpiresAt int64  `json:"expires_at"`
	// HasPassword is false for an account that signs in through OpenID
	// Connect only, which therefore has no password to change.
	HasPassword bool `json:"has_password"`
}

// ValidationError is a client-caused failure with an HTTP status
// (400, 403, 404 or 409) for the portal/api to render.
type ValidationError struct {
	Status  int
	Code    string
	Message string
	Param   string
}

func (e *ValidationError) Error() string { return e.Message }

func invalid(param, format string, a ...any) error {
	return &ValidationError{Status: 400, Code: "invalid_request", Message: fmt.Sprintf(format, a...), Param: param}
}

func notFound(what string) error {
	return &ValidationError{Status: 404, Code: "not_found", Message: what + " not found."}
}

func conflict(param, format string, a ...any) error {
	return &ValidationError{Status: 409, Code: "conflict", Message: fmt.Sprintf(format, a...), Param: param}
}

// Open opens (creating if needed) <dataDir>/sluice.sqlite, creates the
// schema on a fresh database and seeds built-in rows. encKeyB64 is the base64 32-byte secrets
// key; when empty the key file <db>.key is used (and created if missing).
func Open(dataDir, encKeyB64 string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(dataDir, DBFile)
	aead, err := loadKey(path+".key", encKeyB64)
	if err != nil {
		return nil, err
	}
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() +
		"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetConnMaxIdleTime(0)
	s := &Store{db: db, path: path, aead: aead, now: time.Now, touched: map[string]int64{}}
	if err := s.init(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	// WAL lets readers run alongside the writer; query_only keeps this pool read-only.
	if s.rdb, err = sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+
		"?_pragma=busy_timeout(5000)&_pragma=query_only(1)"); err != nil {
		db.Close()
		return nil, err
	}
	s.rdb.SetMaxOpenConns(4)
	if err := os.Chmod(path, 0o600); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) init(ctx context.Context) error {
	if err := s.ensureSchema(ctx); err != nil {
		return fmt.Errorf("store: schema: %w", err)
	}
	if err := s.seed(ctx); err != nil {
		return fmt.Errorf("store: seed: %w", err)
	}
	if err := s.reloadAliases(ctx); err != nil {
		return err
	}
	return s.reloadPrices(ctx)
}

func (s *Store) Close() error {
	if s.rdb != nil {
		s.rdb.Close()
	}
	return s.db.Close()
}

// Ping checks both connection pools answer a query.
func (s *Store) Ping(ctx context.Context) error {
	var one int
	if err := s.db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return err
	}
	return s.rdb.QueryRowContext(ctx, "SELECT 1").Scan(&one)
}

// Backup writes a consistent copy of the database to dest (which must not exist).
func (s *Store) Backup(ctx context.Context, dest string) error {
	if _, err := os.Stat(dest); err == nil {
		return fmt.Errorf("store: backup destination %s already exists", dest)
	}
	_, err := s.db.ExecContext(ctx, "VACUUM INTO ?", dest)
	return err
}

func (s *Store) ms() int64 { return s.now().UnixMilli() }

// SetClock replaces the store's clock. The demo seeder (test/demo/seed) uses
// it to write a believable month of history; the gateway never calls it.
func (s *Store) SetClock(now func() time.Time) { s.now = now }

func hashHex(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

func newID(prefix string) string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return fmt.Sprintf("%s_%s-%s-%s-%s-%s", prefix, h[0:8], h[8:12], h[12:16], h[16:20], h[20:])
}

// tx runs fn in a transaction. fn must use only tx: the pool has one
// connection, so touching s.db inside fn would deadlock.
func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// nullable converts an optional value to a driver value (nil = NULL).
func nullable[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func ptrOf[T any](n sql.Null[T]) *T {
	if !n.Valid {
		return nil
	}
	v := n.V
	return &v
}

// applyNull applies a tri-state input field to the current value.
func applyNull[T any](cur *T, in *sql.Null[T]) *T {
	if in == nil {
		return cur
	}
	return ptrOf(*in)
}

// clip truncates v to at most n runes.
func clip(v string, n int) string {
	for i := range v {
		if n == 0 {
			return v[:i]
		}
		n--
	}
	return v
}

func isNoRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }
