package store

import (
	"database/sql"
	"strings"
	"testing"
	"time"
)

func TestFirstFullDay(t *testing.T) {
	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		at   time.Time
		want time.Time
	}{
		{day.Add(15 * time.Hour), day.Add(24 * time.Hour)},
		{day, day.Add(24 * time.Hour)}, // strictly after: the bucket starting at ms is not counted
		{day.Add(-time.Millisecond), day},
	} {
		if got := FirstFullDay(tc.at.UnixMilli()); got != tc.want.UnixMilli() {
			t.Errorf("FirstFullDay(%v) = %v, want %v", tc.at, time.UnixMilli(got).UTC(), tc.want)
		}
	}
}

// creditFixture: credit of $100 entered at 2026-11-20 15:00 UTC on an
// anthropic account with an admin key.
func creditFixture(t *testing.T) (*fixture, Account, func(at time.Time, cost int64)) {
	f := newFixture(t)
	f.c.t = time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC)
	a, err := f.s.UpdateAccount(ctx, f.acct.ID, AccountInput{CreditMicros: set(int64(100_000_000)), AdminKey: p("sk-ant-admin01-secret")})
	if err != nil || !a.HasAdminKey || a.CreditSource != CreditManual {
		t.Fatalf("set credit: %+v %v", a, err)
	}
	rec := func(at time.Time, cost int64) {
		f.record(t, UsageEvent{AccountID: a.ID, StartedAt: at.UnixMilli(), CostMicros: &cost})
	}
	return f, a, rec
}

func credit(t *testing.T, f *fixture, id string) (*Credit, Account) {
	t.Helper()
	a, err := f.s.GetAccount(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	c, err := f.s.AccountCredit(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	return c, a
}

func TestAccountCreditGatewayOnly(t *testing.T) {
	f, a, rec := creditFixture(t)
	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	rec(day.Add(14*time.Hour), 9_000_000) // before the credit was entered
	rec(day.Add(16*time.Hour), 2_000_000)
	rec(day.Add(30*time.Hour), 3_000_000)
	c, _ := credit(t, f, a.ID)
	if c.Basis != CreditBasisGateway || c.SpentMicros != 5_000_000 || c.RemainingMicros != 95_000_000 || c.ProviderSpendMicros != nil {
		t.Fatalf("credit = %+v", c)
	}
	// Spend beyond the credit floors at zero.
	rec(day.Add(31*time.Hour), 200_000_000)
	if c, _ := credit(t, f, a.ID); c.RemainingMicros != 0 {
		t.Fatalf("overspent credit = %+v", c)
	}
	// No credit: nil.
	f.s.UpdateAccount(ctx, a.ID, AccountInput{CreditMicros: &sql.Null[int64]{}})
	if c, _ := credit(t, f, a.ID); c != nil {
		t.Fatalf("cleared credit = %+v", c)
	}
}

func TestAccountCreditProviderSpend(t *testing.T) {
	f, a, rec := creditFixture(t)
	day := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	d1, d3 := day.Add(24*time.Hour), day.Add(72*time.Hour)
	// Partial first day (Nov 20, from 15:00): gateway only. The provider's
	// Nov 20 bucket would include spend from before the top-up.
	rec(day.Add(10*time.Hour), 50_000_000) // pre-top-up, never counted
	rec(day.Add(16*time.Hour), 1_000_000)
	// Nov 21-22: provider reports 10 (gateway saw 4 of it).
	rec(d1.Add(time.Hour), 4_000_000)
	// Nov 23, not reported yet (lag): gateway fills it.
	rec(d3.Add(time.Hour), 2_000_000)
	spend, through := int64(10_000_000), d3.UnixMilli()
	if err := f.s.SetProviderSpend(ctx, a.ID, *a.CreditSetAt, &spend, &through); err != nil {
		t.Fatal(err)
	}
	c, got := credit(t, f, a.ID)
	if got.ProviderSpendMicros == nil || *got.ProviderSpendMicros != spend || *got.ProviderSpendThrough != through ||
		got.CreditSyncedAt == nil || got.CreditSyncError != "" {
		t.Fatalf("account after SetProviderSpend: %+v", got)
	}
	// 1 (partial day, gateway) + 10 (provider) + 2 (gateway after through) = 13.
	if c.Basis != CreditBasisProviderSpend || c.SpentMicros != 13_000_000 || c.RemainingMicros != 87_000_000 ||
		c.ProviderSpendMicros == nil || *c.ProviderSpendMicros != 10_000_000 {
		t.Fatalf("credit = %+v", c)
	}

	// A report that is low (still settling) never counts less than the gateway saw.
	low := int64(1_000_000)
	f.s.SetProviderSpend(ctx, a.ID, *a.CreditSetAt, &low, &through)
	if c, _ := credit(t, f, a.ID); c.SpentMicros != 7_000_000 || c.Basis != CreditBasisProviderSpend {
		t.Fatalf("low report credit = %+v", c)
	}

	// Through not past D1 (no whole day reported): gateway basis.
	early := d1.UnixMilli()
	f.s.SetProviderSpend(ctx, a.ID, *a.CreditSetAt, &spend, &early)
	if c, _ := credit(t, f, a.ID); c.Basis != CreditBasisGateway || c.SpentMicros != 7_000_000 {
		t.Fatalf("no whole day credit = %+v", c)
	}

	// A sync that read an older credit_set_at changes nothing.
	f.s.SetProviderSpend(ctx, a.ID, *a.CreditSetAt-1, &spend, &through)
	if _, got := credit(t, f, a.ID); *got.ProviderSpendThrough != early {
		t.Fatalf("stale sync was applied: %+v", got)
	}

	// Entering a new credit resets the provider spend and the sync error.
	f.s.RecordCreditSync(ctx, a.ID, "boom")
	f.c.add(time.Hour)
	a2, err := f.s.UpdateAccount(ctx, a.ID, AccountInput{CreditMicros: set(int64(50_000_000))})
	if err != nil || a2.ProviderSpendMicros != nil || a2.ProviderSpendThrough != nil || a2.CreditSyncError != "" || a2.CreditSource != CreditManual {
		t.Fatalf("new credit: %+v %v", a2, err)
	}
	if _, got := credit(t, f, a.ID); got.ProviderSpendMicros != nil || got.CreditSyncError != "" || !got.HasAdminKey {
		t.Fatalf("stored after new credit: %+v", got)
	}
}

func TestAccountCreditProviderBalance(t *testing.T) {
	f, a, rec := creditFixture(t)
	f.c.add(2 * time.Hour)
	rec(f.c.t.Add(-time.Minute), 3_000_000) // already in the balance
	if err := f.s.SetProviderBalance(ctx, a.ID, 40_000_000); err != nil {
		t.Fatal(err)
	}
	rec(f.c.t.Add(time.Minute), 1_500_000)
	c, got := credit(t, f, a.ID)
	if got.CreditSource != CreditProviderBalance || *got.CreditMicros != 40_000_000 || *got.CreditSetAt != f.c.t.UnixMilli() ||
		*got.CreditSyncedAt != f.c.t.UnixMilli() {
		t.Fatalf("account = %+v", got)
	}
	if c.Basis != CreditBasisProviderBalance || c.SpentMicros != 1_500_000 || c.RemainingMicros != 38_500_000 {
		t.Fatalf("credit = %+v", c)
	}
	// Provider spend is ignored for a provider balance, and cannot be written.
	spend, through := int64(99_000_000), f.c.t.Add(72*time.Hour).UnixMilli()
	f.s.SetProviderSpend(ctx, a.ID, *got.CreditSetAt, &spend, &through)
	if c, _ := credit(t, f, a.ID); c.SpentMicros != 1_500_000 {
		t.Fatalf("provider spend counted on a balance: %+v", c)
	}
	// An admin entry switches back to manual.
	if a2, _ := f.s.UpdateAccount(ctx, a.ID, AccountInput{CreditMicros: set(int64(1))}); a2.CreditSource != CreditManual {
		t.Fatalf("manual entry: %+v", a2)
	}
	wantStatus(t, f.s.SetProviderBalance(ctx, "acct_missing", 1), 404)
}

func TestMarkAccountOutOfCredit(t *testing.T) {
	f, a, _ := creditFixture(t)
	f.c.add(time.Hour)
	if err := f.s.MarkAccountOutOfCredit(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	c, got := credit(t, f, a.ID)
	if *got.CreditMicros != 0 || *got.CreditSetAt != f.c.t.UnixMilli() || got.CreditSyncError != OutOfCreditMessage ||
		got.CreditSource != CreditManual || c.RemainingMicros != 0 {
		t.Fatalf("out of credit: %+v %+v", got, c)
	}
	// An account without a credit is left alone.
	if err := f.s.MarkAccountOutOfCredit(ctx, f.acc2.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.s.GetAccount(ctx, f.acc2.ID); got.CreditMicros != nil || got.CreditSyncError != "" {
		t.Fatalf("account without credit changed: %+v", got)
	}
}

func TestAdminKey(t *testing.T) {
	f := newFixture(t)
	const admin = "sk-ant-admin01-topsecret"
	a, err := f.s.CreateAccount(ctx, AccountInput{Provider: p("anthropic"), Name: p("A"), APIKey: p("sk-api"), AdminKey: p(admin)})
	if err != nil || !a.HasAdminKey {
		t.Fatalf("create: %+v %v", a, err)
	}
	if n := count(t, f.s.db, "SELECT COUNT(*) FROM upstream_accounts WHERE admin_key_encrypted LIKE ?", "%"+admin+"%"); n != 0 {
		t.Fatal("admin key stored in plain text")
	}
	ca, err := f.s.GetCreditAccount(ctx, a.ID)
	if err != nil || ca.AdminKey != admin || ca.APIKey != "sk-api" {
		t.Fatalf("credit account: %+v %v", ca, err)
	}
	// "" keeps it; a key with spaces is rejected; new + clear together is rejected.
	if a, _ = f.s.UpdateAccount(ctx, a.ID, AccountInput{AdminKey: p(" ")}); !a.HasAdminKey {
		t.Fatal("blank admin key cleared it")
	}
	_, err = f.s.UpdateAccount(ctx, a.ID, AccountInput{AdminKey: p("a b")})
	wantStatus(t, err, 400)
	_, err = f.s.UpdateAccount(ctx, a.ID, AccountInput{AdminKey: p("x"), ClearAdminKey: true})
	wantStatus(t, err, 400)
	// A new base URL needs the admin key again, or its removal.
	_, err = f.s.UpdateAccount(ctx, a.ID, AccountInput{BaseURL: p("https://proxy.test"), APIKey: p("sk-api2")})
	wantStatus(t, err, 400)
	if a, err = f.s.UpdateAccount(ctx, a.ID, AccountInput{BaseURL: p("https://proxy.test"), APIKey: p("sk-api2"), ClearAdminKey: true}); err != nil || a.HasAdminKey {
		t.Fatalf("move + clear: %+v %v", a, err)
	}
	if a, err = f.s.UpdateAccount(ctx, a.ID, AccountInput{AdminKey: p("sk-admin-2")}); err != nil || !a.HasAdminKey {
		t.Fatalf("set again: %+v %v", a, err)
	}
	if ca, _ := f.s.GetCreditAccount(ctx, a.ID); ca.AdminKey != "sk-admin-2" {
		t.Fatalf("admin key = %q", ca.AdminKey)
	}

	// Env-managed accounts take an admin key; moving their base URL from
	// the environment drops it.
	if err := f.s.SyncEnvAccounts(ctx, "openai", "", []string{"sk-env"}); err != nil {
		t.Fatal(err)
	}
	env, err := f.s.UpdateAccount(ctx, "env_openai_1", AccountInput{AdminKey: p("sk-admin-env")})
	if err != nil || !env.HasAdminKey {
		t.Fatalf("env admin key: %+v %v", env, err)
	}
	f.s.SyncEnvAccounts(ctx, "openai", "", []string{"sk-env"})
	if env, _ = f.s.GetAccount(ctx, "env_openai_1"); !env.HasAdminKey {
		t.Fatal("env resync with the same base URL dropped the admin key")
	}
	f.s.SyncEnvAccounts(ctx, "openai", "https://proxy.test", []string{"sk-env"})
	if env, _ = f.s.GetAccount(ctx, "env_openai_1"); env.HasAdminKey {
		t.Fatal("env base URL change kept the admin key")
	}
	if list, _ := f.s.ListCreditAccounts(ctx); len(list) < 3 {
		t.Fatalf("credit accounts: %d", len(list))
	}
	for _, l := range []string{a.CreditSyncError, env.CreditSyncError} {
		if strings.Contains(l, "sk-") {
			t.Fatal("secret in sync error")
		}
	}
}
