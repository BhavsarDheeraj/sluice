package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func rawDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestFreshSchema(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "data")
	s := open(t, dir)
	for _, tc := range []struct {
		q    string
		want int
	}{
		{"PRAGMA user_version", schemaVersion},
		{"PRAGMA busy_timeout", 5000},
		{"PRAGMA foreign_keys", 1},
		{"SELECT COUNT(*) FROM apps", 0},
		{"SELECT COUNT(*) FROM app_users", 0},
		{"SELECT COUNT(*) FROM api_keys", 0},
		{"SELECT COUNT(*) FROM upstream_accounts", 0},
		{"SELECT COUNT(*) FROM model_aliases WHERE builtin = 1", 5},
		{"SELECT COUNT(*) FROM model_prices", len(defaultPrices())},
		{"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'", 21},
		{"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name LIKE 'telegram_%'", 7},
		{"SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'audit_events_%'", 2},
		{"SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name LIKE 'usage_%'", 5},
	} {
		if got := count(t, s.db, tc.q); got != tc.want {
			t.Errorf("%s = %d, want %d", tc.q, got, tc.want)
		}
	}
	var mode string
	s.db.QueryRow("PRAGMA journal_mode").Scan(&mode)
	if mode != "wal" {
		t.Errorf("journal_mode %q", mode)
	}
	for path, want := range map[string]os.FileMode{
		dir: 0o700, filepath.Join(dir, "sluice.sqlite"): 0o600,
	} {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: mode %v (%v), want %v", path, st.Mode().Perm(), err, want)
		}
	}
	// The key file is used only when no env key is given.
	if _, err := os.Stat(filepath.Join(dir, "sluice.sqlite.key")); !os.IsNotExist(err) {
		t.Errorf("key file created despite env key: %v", err)
	}
}

func TestKeyFile(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	acct, err := s.CreateAccount(ctx, AccountInput{Provider: p("openai"), Name: p("o"), APIKey: p("sk-test")})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if st, err := os.Stat(filepath.Join(dir, "sluice.sqlite.key")); err != nil || st.Size() != 32 || st.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", st, err)
	}
	s, err = Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, err := s.GetAccountSecret(ctx, acct.ID); err != nil || got.APIKey != "sk-test" {
		t.Fatalf("secret after reopen: %+v %v", got, err)
	}
}

func TestReopenKeepsEdits(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	edited := Alias{Alias: "fast", Kind: "chat", Description: "edited", Targets: []AliasTarget{{"openai", "gpt-6-luna"}}}
	if _, err := s.UpsertAlias(ctx, edited); err != nil {
		t.Fatal(err)
	}
	pr, _ := s.PriceFor("gpt-6-luna")
	pr.InputMicros = 1
	if _, err := s.UpsertPrice(ctx, pr); err != nil {
		t.Fatal(err)
	}
	app, err := s.CreateApp(ctx, AppInput{Name: p("A")})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	s = open(t, dir)
	if a, ok := s.AliasFor("fast"); !ok || a.Description != "edited" || len(a.Targets) != 1 || !a.Builtin {
		t.Fatalf("alias edit lost: %+v", a)
	}
	if pr, _ := s.PriceFor("gpt-6-luna"); pr.InputMicros != 1 {
		t.Fatalf("price edit lost: %+v", pr)
	}
	if _, err := s.GetApp(ctx, app.ID); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s.db, "SELECT COUNT(*) FROM model_aliases"); n != 5 {
		t.Fatalf("aliases after reopen: %d", n)
	}
}

// Deleting a built-in is an edit too: reopening (every restart, and every
// nightly backup) must not bring it back. A built-in never seeded before
// (one added by a newer release) still is.
func TestReopenKeepsDeletedBuiltins(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	if err := s.DeleteAlias(ctx, "embed-large"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeletePrice(ctx, "gpt-6-luna"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DELETE FROM platform_meta WHERE key = 'seeded:alias:fast'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DELETE FROM model_aliases WHERE alias = 'fast'`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	for range 2 {
		s = open(t, dir)
		if _, ok := s.AliasFor("embed-large"); ok {
			t.Fatal("deleted alias embed-large is back after reopen")
		}
		if _, ok := s.PriceFor("gpt-6-luna"); ok {
			t.Fatal("deleted price gpt-6-luna is back after reopen")
		}
		if _, ok := s.AliasFor("fast"); !ok {
			t.Fatal("never-seeded built-in fast was not seeded")
		}
		s.Close()
	}
}

// A database this binary cannot read is refused instead of being opened on
// the wrong schema: one stamped by a newer release, and a non-empty file with
// no version at all.
func TestUnsupportedSchema(t *testing.T) {
	for name, setup := range map[string]string{
		"newer version":         fmt.Sprintf("PRAGMA user_version=%d", schemaVersion+1),
		"negative version":      "PRAGMA user_version=-1",
		"unversioned non-empty": "CREATE TABLE apps (id TEXT PRIMARY KEY)",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			db := rawDB(t, filepath.Join(dir, DBFile))
			if _, err := db.Exec(setup); err != nil {
				t.Fatal(err)
			}
			db.Close()
			if s, err := Open(dir, testKey); err == nil {
				s.Close()
				t.Fatal("Open succeeded")
			}
		})
	}
}

// There is one schema version, so there is nothing to upgrade from yet; a
// reopen leaves the stamp alone.
func TestSchemaVersion(t *testing.T) {
	if schemaVersion != 1 || len(upgrades) != 0 {
		t.Fatalf("schemaVersion = %d with %d upgrades; add an upgrade test with each new version", schemaVersion, len(upgrades))
	}
	dir := t.TempDir()
	open(t, dir).Close()
	s := open(t, dir)
	if v := count(t, s.db, "PRAGMA user_version"); v != schemaVersion {
		t.Fatalf("user_version after reopen = %d", v)
	}
}

// portal_users carries the password hash and the OpenID Connect identity, and
// the database itself refuses a second superadmin.
func TestPortalUsersSchema(t *testing.T) {
	s := newStore(t)
	if n := count(t, s.db, `SELECT COUNT(*) FROM pragma_table_info('portal_users')
		WHERE name IN ('password_hash','oidc_issuer','oidc_subject') AND "notnull" = 1 AND dflt_value = ?`, "''"); n != 3 {
		t.Fatalf("sign-in columns = %d, want 3", n)
	}
	if n := count(t, s.db, "SELECT COUNT(*) FROM pragma_table_info('portal_users') WHERE name IN ('tenant_id','object_id')"); n != 0 {
		t.Fatal("Entra columns still present")
	}
	if n := count(t, s.db, "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('oidc_transactions','sso_transactions')"); n != 1 {
		t.Fatalf("transaction tables = %d, want only oidc_transactions", n)
	}
	insert := "INSERT INTO portal_users (email, role, created_at) VALUES (?, ?, 1)"
	for _, tc := range []struct {
		email, role string
		ok          bool
	}{
		{"a@example.com", "superadmin", true}, {"b@example.com", "admin", true}, {"c@example.com", "admin", true},
		{"d@example.com", "member", true}, {"e@example.com", "superadmin", false}, {"f@example.com", "owner", false},
	} {
		if _, err := s.db.Exec(insert, tc.email, tc.role); (err == nil) != tc.ok {
			t.Errorf("insert %s as %s: err = %v, want ok=%v", tc.email, tc.role, err, tc.ok)
		}
	}
}
