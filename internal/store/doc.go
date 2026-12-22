// Package store is the gateway's SQLite persistence layer: apps, app users,
// API keys, upstream accounts, model aliases and prices, usage events with
// in-memory month-spend caches, and the portal's users (with their password
// hashes), sessions, sign-in settings and OpenID Connect transactions. Open
// creates the schema on a fresh database (stamped with PRAGMA user_version)
// and seeds the built-in aliases and prices. Console connections store each account's imported
// billing session (encrypted like provider keys) and its last good snapshot.
// The audit log (RecordAudit, ListAudit) is append-only: triggers refuse
// every UPDATE and DELETE, and rows are kept for ever.
//
// Validation failures are returned as *ValidationError (Status 400, 403, 404
// or 409). Lookups that may legitimately miss (AuthenticateKey,
// FindAppUser, GetPortalUser, GetSession) return nil, nil instead.
//
// # Input structs
//
// Create and Update share one input struct per entity. A nil pointer field
// means "default" on create and "leave unchanged" on update. Nullable limit
// fields use *sql.Null[T]: nil = unchanged, &sql.Null[T]{} = clear (NULL,
// i.e. unlimited or inherit), &sql.Null[T]{V: v, Valid: true} = set v.
//
//	AppInput          Name, Description, DefaultModel *string; AllowedModels *[]string;
//	                  Active *bool; MonthlyBudgetMicros *sql.Null[int64]; RPMLimit *sql.Null[int]
//	AppUserInput      AppID, Name, ExternalID, Email *string; Active *bool;
//	                  MonthlyBudgetMicros *sql.Null[int64]   (AppID is fixed after create)
//	KeyInput          AppID string; UserID *string; Name string; MonthlyBudgetMicros *int64;
//	                  RPMLimit *int; AllowedModels []string (nil = inherit app)   (create only)
//	KeyLimitsInput    Name *string; MonthlyBudgetMicros *sql.Null[int64]; RPMLimit *sql.Null[int];
//	                  AllowedModels *sql.Null[[]string] (Valid false = inherit app)
//	AccountInput      Provider, Name, APIKey, BaseURL *string; Priority *int; Enabled *bool;
//	                  MonthlyBudgetMicros, CreditMicros *sql.Null[int64]; AdminKey *string;
//	                  ClearAdminKey bool   (APIKey/AdminKey nil or "" = keep on update;
//	                  Provider is fixed after create; env-managed rows accept
//	                  everything except APIKey and BaseURL)
//	UsageFilter       Days (1|7|30|90; 0 = 7) or Day; AppID, UserID, KeyID, Provider, AccountID, Model, UpstreamModel, ErrorCode, Status string; Offset int
//
// Aliases and prices are upserted with the Alias and Price structs directly.
package store

import "database/sql"

// AppInput creates or updates an app. AllowedModels holds aliases and direct
// refs ("anthropic/<model>", "openai/*"); an empty list allows every alias.
type AppInput struct {
	Name, Description, DefaultModel *string
	AllowedModels                   *[]string
	Active                          *bool
	MonthlyBudgetMicros             *sql.Null[int64]
	RPMLimit                        *sql.Null[int]
}

// AppUserInput creates or updates an app end-user.
type AppUserInput struct {
	AppID, Name, ExternalID, Email *string
	Active                         *bool
	MonthlyBudgetMicros            *sql.Null[int64]
}

// KeyInput issues a new API key. A nil UserID makes an app service key.
type KeyInput struct {
	AppID               string
	UserID              *string
	Name                string
	MonthlyBudgetMicros *int64
	RPMLimit            *int
	AllowedModels       []string // nil = inherit the app's list
	ExpiresAt           *int64   // ms epoch; nil = never expires
}

// KeyLimitsInput edits an existing key's name and limits.
type KeyLimitsInput struct {
	Name                *string
	MonthlyBudgetMicros *sql.Null[int64]
	RPMLimit            *sql.Null[int]
	AllowedModels       *sql.Null[[]string]
	ExpiresAt           *sql.Null[int64] // nil = unchanged, NULL = never
}

// AccountInput creates or updates an upstream account.
type AccountInput struct {
	Provider, Name, APIKey, BaseURL *string
	Priority                        *int
	Enabled                         *bool
	MonthlyBudgetMicros             *sql.Null[int64]
	// CreditMicros sets the provider credit balance as of now; Null clears it.
	// Either way the credit becomes manual again and synced provider spend is reset.
	CreditMicros *sql.Null[int64]
	// AdminKey stores a provider Admin key used only for billing reads (nil or
	// "" = unchanged); ClearAdminKey removes it. Both work on env-managed rows.
	AdminKey      *string
	ClearAdminKey bool
}

// UsageFilter selects usage events for Usage.
type UsageFilter struct {
	Days                                             int    // 1, 7, 30 or 90; ignored when Day is set
	Day                                              string // one UTC day, YYYY-MM-DD
	AppID, UserID, KeyID, Provider, AccountID, Model string
	UpstreamModel, ErrorCode                         string
	Status                                           string // "", "ok" (< 400) or "error" (>= 400)
	Offset                                           int
	// UserIn, when non-nil, limits events to these app users (empty = none).
	UserIn []string
}
