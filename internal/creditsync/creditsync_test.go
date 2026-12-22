package creditsync

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/billing"
	"github.com/BhavsarDheeraj/sluice/internal/store"
	"github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

const (
	apiKey   = "sk-test-api-key-0001"
	adminKey = "sk-ant-admin01-topsecret"
)

func newEnv(t *testing.T) (*store.Store, *testupstream.Server, *Syncer) {
	t.Helper()
	fake := testupstream.New()
	t.Cleanup(fake.Close)
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, fake, New(st, fake.Client(), nil)
}

func ptr[T any](v T) *T { return &v }

func account(t *testing.T, st *store.Store, provider, base string, in store.AccountInput) store.Account {
	t.Helper()
	in.Provider, in.BaseURL = &provider, &base
	if in.Name == nil {
		in.Name = ptr(provider + " acct")
	}
	if in.APIKey == nil {
		in.APIKey = ptr(apiKey)
	}
	a, err := st.CreateAccount(t.Context(), in)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func credit(usd int64) *sql.Null[int64] { return &sql.Null[int64]{V: usd * 1_000_000, Valid: true} }

func get(t *testing.T, st *store.Store, id string) (store.Account, *store.Credit) {
	t.Helper()
	a, err := st.GetAccount(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	c, err := st.AccountCredit(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	return a, c
}

func requests(fake *testupstream.Server, provider, path string) []testupstream.Recorded {
	var out []testupstream.Recorded
	for _, r := range fake.Requests(provider) {
		if r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func noSecrets(t *testing.T, s string) {
	t.Helper()
	for _, k := range []string{apiKey, adminKey} {
		if strings.Contains(s, k) {
			t.Fatalf("secret in %q", s)
		}
	}
}

func usage(t *testing.T, st *store.Store, appID, acct string, at time.Time, micros int64) {
	t.Helper()
	if err := st.RecordUsage(t.Context(), store.UsageEvent{ID: fmt.Sprintf("ev-%d-%d", at.UnixNano(), micros), AppID: appID,
		AccountID: acct, Status: 200, StartedAt: at.UnixMilli(), CostMicros: &micros}); err != nil {
		t.Fatal(err)
	}
}

// TestAnthropicProviderSpend: the credit is entered now; the syncer runs
// four days later and counts the settled whole days after the top-up day.
// Two accounts on one org (same admin key) share a single cost fetch.
func TestAnthropicProviderSpend(t *testing.T) {
	st, fake, s := newEnv(t)
	fake.SetAdminKey(testupstream.Anthropic, adminKey)
	a := account(t, st, "anthropic", fake.URL(), store.AccountInput{CreditMicros: credit(100), AdminKey: ptr(adminKey)})
	b := account(t, st, "anthropic", fake.URL()+"/", store.AccountInput{Name: ptr("second"), CreditMicros: credit(20), AdminKey: ptr(adminKey)})
	setAt := time.UnixMilli(*a.CreditSetAt).UTC()
	day := setAt.Truncate(24 * time.Hour)
	d1 := day.Add(24 * time.Hour)
	s.now = func() time.Time { return day.Add(4*24*time.Hour + 12*time.Hour) }

	fake.AddDailyCost(testupstream.Anthropic, day, 50_000_000) // the top-up day: pre-top-up spend, not counted
	fake.AddDailyCost(testupstream.Anthropic, d1, 1_250_000)
	fake.AddDailyCost(testupstream.Anthropic, d1, 750_000) // two result rows on one day are summed
	fake.AddDailyCost(testupstream.Anthropic, d1.Add(24*time.Hour), 3_000_000)
	fake.AddDailyCost(testupstream.Anthropic, d1.Add(48*time.Hour), 4_000_000)

	app, err := st.CreateApp(t.Context(), store.AppInput{Name: ptr("app")})
	if err != nil {
		t.Fatal(err)
	}
	usage(t, st, app.ID, a.ID, setAt.Add(time.Minute), 1_000_000)          // partial first day: gateway
	usage(t, st, app.ID, a.ID, d1.Add(time.Hour), 1_000_000)               // covered by the provider report
	usage(t, st, app.ID, a.ID, day.Add(4*24*time.Hour+time.Hour), 500_000) // after the last settled bucket
	if err := s.SyncAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(requests(fake, testupstream.Anthropic, testupstream.AnthropicCostPath)); n != 1 {
		t.Fatalf("cost fetches = %d, want 1 for one org", n)
	}
	r := requests(fake, testupstream.Anthropic, testupstream.AnthropicCostPath)[0]
	if r.Header.Get("x-api-key") != adminKey {
		t.Fatalf("cost report not fetched with the admin key")
	}
	got, c := get(t, st, a.ID)
	through := day.Add(4 * 24 * time.Hour).UnixMilli()
	if got.ProviderSpendMicros == nil || *got.ProviderSpendMicros != 9_000_000 || *got.ProviderSpendThrough != through ||
		got.CreditSyncedAt == nil || got.CreditSyncError != "" || got.CreditSource != store.CreditManual {
		t.Fatalf("account = %+v", got)
	}
	// 1 (partial day) + 9 (provider) + 0.5 (after through) = 10.5.
	if c.Basis != store.CreditBasisProviderSpend || c.SpentMicros != 10_500_000 || c.RemainingMicros != 89_500_000 {
		t.Fatalf("credit = %+v", c)
	}
	if got, _ := get(t, st, b.ID); got.ProviderSpendMicros == nil || *got.ProviderSpendMicros != 9_000_000 {
		t.Fatalf("second account on the org = %+v", got)
	}
}

func TestOpenAIBalance(t *testing.T) {
	st, fake, s := newEnv(t)
	fake.SetCreditGrants(50_000_000, 12_500_000)
	a := account(t, st, "openai", fake.URL(), store.AccountInput{})
	if err := s.SyncAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, c := get(t, st, a.ID)
	if got.CreditSource != store.CreditProviderBalance || got.CreditMicros == nil || *got.CreditMicros != 37_500_000 ||
		got.CreditSyncedAt == nil || got.CreditSyncError != "" {
		t.Fatalf("account = %+v", got)
	}
	if c.Basis != store.CreditBasisProviderBalance || c.RemainingMicros != 37_500_000 {
		t.Fatalf("credit = %+v", c)
	}
	if r := requests(fake, testupstream.OpenAI, testupstream.OpenAICreditGrantsPath); len(r) != 1 || r[0].Header.Get("Authorization") != "Bearer "+apiKey {
		t.Fatalf("grants requests = %+v", r)
	}
}

// Credit grants refusing a key is remembered for a day; a manual sync tries
// again and explains what is missing.
func TestOpenAIUnsupportedRemembered(t *testing.T) {
	st, fake, s := newEnv(t)
	a := account(t, st, "openai", fake.URL(), store.AccountInput{})
	for range 2 {
		if err := s.SyncAll(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(requests(fake, testupstream.OpenAI, testupstream.OpenAICreditGrantsPath)); n != 1 {
		t.Fatalf("grants tried %d times, want 1", n)
	}
	if got, _ := get(t, st, a.ID); got.CreditSyncedAt != nil || got.CreditSyncError != "" || got.Status != store.StatusOK {
		t.Fatalf("unsupported recorded as a failure: %+v", got)
	}
	// A day later it is tried again.
	now := time.Now().Add(25 * time.Hour)
	s.now = func() time.Time { return now }
	s.SyncAll(t.Context())
	if n := len(requests(fake, testupstream.OpenAI, testupstream.OpenAICreditGrantsPath)); n != 2 {
		t.Fatalf("grants tried %d times after a day, want 2", n)
	}
	if err := s.SyncAccount(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := get(t, st, a.ID)
	if n := len(requests(fake, testupstream.OpenAI, testupstream.OpenAICreditGrantsPath)); n != 3 {
		t.Fatalf("manual sync skipped grants: %d", n)
	}
	if !strings.Contains(got.CreditSyncError, "Admin key") || got.CreditSyncedAt == nil {
		t.Fatalf("manual sync message = %+v", got)
	}
	noSecrets(t, got.CreditSyncError)
	if err := s.SyncAccount(t.Context(), "acct_missing"); err == nil {
		t.Fatal("missing account synced")
	}
}

// With an admin key and a manual credit, OpenAI falls back to its cost
// report when credit grants refuses both keys. Today's partial bucket is
// left to the gateway.
func TestOpenAICostFallback(t *testing.T) {
	st, fake, s := newEnv(t)
	const oaiAdmin = "sk-admin-openai-0001"
	fake.SetAdminKey(testupstream.OpenAI, oaiAdmin)
	a := account(t, st, "openai", fake.URL()+"/v1", store.AccountInput{CreditMicros: credit(10), AdminKey: ptr(oaiAdmin)})
	day := time.UnixMilli(*a.CreditSetAt).UTC().Truncate(24 * time.Hour)
	s.now = func() time.Time { return day.Add(2*24*time.Hour + 6*time.Hour) }
	fake.AddDailyCost(testupstream.OpenAI, day.Add(24*time.Hour), 2_500_000)
	fake.AddDailyCost(testupstream.OpenAI, day.Add(48*time.Hour), 9_000_000) // today: not settled
	if err := s.SyncAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(requests(fake, testupstream.OpenAI, testupstream.OpenAICreditGrantsPath)); n != 2 {
		t.Fatalf("grants tries = %d, want admin + api key", n)
	}
	got, c := get(t, st, a.ID)
	if got.ProviderSpendMicros == nil || *got.ProviderSpendMicros != 2_500_000 || *got.ProviderSpendThrough != day.Add(48*time.Hour).UnixMilli() {
		t.Fatalf("account = %+v", got)
	}
	if c.Basis != store.CreditBasisProviderSpend || c.RemainingMicros != 7_500_000 {
		t.Fatalf("credit = %+v", c)
	}
}

// A normal API key in the admin key field: the error says an Admin key is
// needed, names no key, and does not touch the account's health. Fixing the
// key clears it.
func TestAuthErrorRecorded(t *testing.T) {
	st, fake, s := newEnv(t)
	fake.SetAdminKey(testupstream.Anthropic, adminKey)
	a := account(t, st, "anthropic", fake.URL(), store.AccountInput{CreditMicros: credit(5), AdminKey: ptr(apiKey)})
	if err := s.SyncAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	got, c := get(t, st, a.ID)
	if !strings.Contains(got.CreditSyncError, "Admin key") || got.CreditSyncedAt == nil || got.Status != store.StatusOK ||
		got.ProviderSpendMicros != nil || c.Basis != store.CreditBasisGateway {
		t.Fatalf("account = %+v %+v", got, c)
	}
	noSecrets(t, got.CreditSyncError)
	if _, err := st.UpdateAccount(t.Context(), a.ID, store.AccountInput{AdminKey: ptr(adminKey)}); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncAccount(t.Context(), a.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := get(t, st, a.ID); got.CreditSyncError != "" {
		t.Fatalf("error not cleared: %+v", got)
	}

	// Without a credit entered there is nothing to subtract from.
	b := account(t, st, "anthropic", fake.URL(), store.AccountInput{Name: ptr("b"), AdminKey: ptr(adminKey)})
	s.SyncAccount(t.Context(), b.ID)
	if got, _ := get(t, st, b.ID); !strings.Contains(got.CreditSyncError, "credit") {
		t.Fatalf("no-credit message = %q", got.CreditSyncError)
	}
	// Clearing the credit drops the synced provider spend.
	st.UpdateAccount(t.Context(), a.ID, store.AccountInput{CreditMicros: &sql.Null[int64]{}})
	if got, _ := get(t, st, a.ID); got.ProviderSpendMicros != nil {
		t.Fatalf("cleared credit kept provider spend: %+v", got)
	}
}

// One slow billing API does not hold the others past the call timeout.
func TestSlowAccountTimesOut(t *testing.T) {
	st, fake, s := newEnv(t)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	t.Cleanup(slow.Close)
	s.callTimeout = 200 * time.Millisecond
	fake.SetCreditGrants(3_000_000, 0)
	stuck := account(t, st, "openai", slow.URL, store.AccountInput{Name: ptr("slow")})
	ok := account(t, st, "openai", fake.URL(), store.AccountInput{Name: ptr("ok")})
	start := time.Now()
	if err := s.SyncAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("run took %v", d)
	}
	if got, _ := get(t, st, ok.ID); got.CreditSource != store.CreditProviderBalance || *got.CreditMicros != 3_000_000 {
		t.Fatalf("fast account = %+v", got)
	}
	if got, _ := get(t, st, stuck.ID); !strings.Contains(got.CreditSyncError, "timed out") {
		t.Fatalf("slow account error = %q", got.CreditSyncError)
	}
}

func TestRunsDoNotOverlap(t *testing.T) {
	st, fake, s := newEnv(t)
	fake.SetCreditGrants(1_000_000, 0)
	account(t, st, "openai", fake.URL(), store.AccountInput{})
	s.run <- struct{}{} // a run in progress
	if err := s.SyncAll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.Requests("")); n != 0 {
		t.Fatalf("overlapping run made %d requests", n)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := s.SyncAccount(ctx, "any"); err == nil {
		t.Fatal("SyncAccount did not wait for the running sync")
	}
	<-s.run
	// Run syncs at once and stops with its context.
	rctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { s.Run(rctx, time.Hour); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for len(fake.Requests("")) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	<-done
	if len(fake.Requests("")) == 0 {
		t.Fatal("Run did not sync")
	}
}

func TestSettled(t *testing.T) {
	day := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	b := func(i int, m int64) billing.Bucket {
		return billing.Bucket{Start: day.Add(time.Duration(i) * 24 * time.Hour), End: day.Add(time.Duration(i+1) * 24 * time.Hour), Micros: m}
	}
	d1 := day.Add(24 * time.Hour).UnixMilli()
	for _, tc := range []struct {
		name    string
		buckets []billing.Bucket
		cutoff  time.Time
		spend   int64
		through time.Time
	}{
		{"skips the top-up day", []billing.Bucket{b(0, 100), b(1, 1), b(2, 2)}, day.Add(72 * time.Hour), 3, day.Add(72 * time.Hour)},
		{"unsettled day left out", []billing.Bucket{b(1, 1), b(2, 2)}, day.Add(60 * time.Hour), 1, day.Add(48 * time.Hour)},
		{"stops at a gap", []billing.Bucket{b(1, 1), b(3, 5)}, day.Add(96 * time.Hour), 1, day.Add(48 * time.Hour)},
		{"none", []billing.Bucket{b(0, 1)}, day.Add(96 * time.Hour), 0, time.Time{}},
	} {
		spend, through := settled(tc.buckets, d1, tc.cutoff)
		if tc.through.IsZero() {
			if spend != nil || through != nil {
				t.Errorf("%s: got %v %v", tc.name, spend, through)
			}
			continue
		}
		if spend == nil || *spend != tc.spend || *through != tc.through.UnixMilli() {
			t.Errorf("%s: got %v %v", tc.name, spend, through)
		}
	}
}
