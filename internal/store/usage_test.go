package store

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"
)

type fixture struct {
	s          *Store
	c          *clock
	app, app2  App
	user       AppUser
	key        APIKey
	acct, acc2 Account
}

func newFixture(t *testing.T) *fixture {
	s := newStore(t)
	f := &fixture{s: s, c: withClock(s, time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC))}
	f.app, _ = s.CreateApp(ctx, AppInput{Name: p("Alpha")})
	f.app2, _ = s.CreateApp(ctx, AppInput{Name: p("Beta")})
	f.user, _ = s.CreateAppUser(ctx, AppUserInput{AppID: &f.app.ID, Name: p("Ann"), ExternalID: p("ann")})
	f.key, _, _ = s.CreateKey(ctx, KeyInput{AppID: f.app.ID, UserID: &f.user.ID, Name: "ann key"})
	f.acct, _ = s.CreateAccount(ctx, AccountInput{Provider: p("anthropic"), Name: p("ant"), APIKey: p("k")})
	f.acc2, _ = s.CreateAccount(ctx, AccountInput{Provider: p("openai"), Name: p("oai"), APIKey: p("k")})
	return f
}

var seq int

func (f *fixture) record(t *testing.T, e UsageEvent) UsageEvent {
	t.Helper()
	seq++
	if e.ID == "" {
		e.ID = fmt.Sprintf("chatcmpl-%d", seq)
	}
	if e.AppID == "" {
		e.AppID = f.app.ID
	}
	if e.StartedAt == 0 {
		e.StartedAt = f.c.t.UnixMilli()
	}
	if e.Status == 0 {
		e.Status = 200
	}
	if err := f.s.RecordUsage(ctx, e); err != nil {
		t.Fatalf("RecordUsage: %v", err)
	}
	return e
}

func TestRecordUsageRoundTrip(t *testing.T) {
	f := newFixture(t)
	e := f.record(t, UsageEvent{UserID: &f.user.ID, KeyID: &f.key.ID, Model: "balanced", Provider: "anthropic",
		UpstreamModel: "claude-sonnet-5-5", AccountID: f.acct.ID, Attempts: 2, DurationMS: 120, Stream: true,
		InputTokens: p(100), OutputTokens: p(20), CachedTokens: p(50), CacheWriteTokens: p(10), ReasoningTokens: p(5), CostMicros: p(int64(42))})
	r, err := f.s.Usage(ctx, UsageFilter{})
	if err != nil || len(r.Events) != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	got := r.Events[0]
	if got.ID != e.ID || *got.TotalTokens != 120 || *got.CacheWriteTokens != 10 || *got.ReasoningTokens != 5 || *got.CostMicros != 42 ||
		!got.Stream || got.Attempts != 2 || got.UpstreamModel != "claude-sonnet-5-5" || *got.UserID != f.user.ID ||
		got.AppName != "Alpha" || got.UserName != "Ann" || got.KeyName != "ann key" || got.AccountName != "ant" || got.ErrorCode != "" {
		t.Fatalf("event: %+v", got)
	}
	// Failed, unattributed event: empty strings stored as NULL, read back as "".
	f.record(t, UsageEvent{Status: 499, ErrorCode: "client_closed"})
	if n := count(t, f.s.db, "SELECT COUNT(*) FROM usage_events WHERE model IS NULL AND account_id IS NULL AND total_tokens IS NULL"); n != 1 {
		t.Fatalf("NULLs not stored: %d", n)
	}
	if err := f.s.RecordUsage(ctx, UsageEvent{ID: e.ID, AppID: f.app.ID}); err == nil {
		t.Fatal("duplicate id accepted")
	}
	wantStatus(t, f.s.RecordUsage(ctx, UsageEvent{AppID: f.app.ID}), 400)
}

func TestMonthSpend(t *testing.T) {
	f := newFixture(t)
	s := f.s
	// Seeded from DB: events written before the cache exists, including last month.
	f.record(t, UsageEvent{UserID: &f.user.ID, KeyID: &f.key.ID, AccountID: f.acct.ID, CostMicros: p(int64(100))})
	f.record(t, UsageEvent{StartedAt: time.Date(2026, 10, 31, 23, 59, 0, 0, time.UTC).UnixMilli(), CostMicros: p(int64(1000)), AccountID: f.acct.ID})
	f.record(t, UsageEvent{AppID: f.app2.ID, CostMicros: p(int64(7)), AccountID: f.acc2.ID})
	f.record(t, UsageEvent{CostMicros: nil}) // unknown cost counts 0

	sp, err := s.MonthSpend(ctx, f.app.ID, &f.user.ID, &f.key.ID)
	if err != nil || sp != (Spend{AppMicros: 100, UserMicros: 100, KeyMicros: 100}) {
		t.Fatalf("seed: %+v %v", sp, err)
	}
	if sp, _ := s.MonthSpend(ctx, f.app.ID, nil, nil); sp != (Spend{AppMicros: 100}) {
		t.Fatalf("nil user/key: %+v", sp)
	}
	// Increment path.
	f.record(t, UsageEvent{KeyID: &f.key.ID, AccountID: f.acct.ID, CostMicros: p(int64(5))})
	f.record(t, UsageEvent{StartedAt: time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC).UnixMilli(), CostMicros: p(int64(999))}) // late, old month
	if sp, _ := s.MonthSpend(ctx, f.app.ID, &f.user.ID, &f.key.ID); sp != (Spend{AppMicros: 105, UserMicros: 100, KeyMicros: 105}) {
		t.Fatalf("increment: %+v", sp)
	}
	if v, _ := s.AccountMonthSpend(ctx, f.acct.ID); v != 105 {
		t.Fatalf("account: %d", v)
	}
	if v, _ := s.AccountMonthSpend(ctx, f.acc2.ID); v != 7 {
		t.Fatalf("account 2: %d", v)
	}
	if v, _ := s.AccountMonthSpend(ctx, "acct_none"); v != 0 {
		t.Fatalf("unknown account: %d", v)
	}
	// New UTC month resets.
	f.c.t = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if sp, _ := s.MonthSpend(ctx, f.app.ID, &f.user.ID, &f.key.ID); sp != (Spend{}) {
		t.Fatalf("after month roll: %+v", sp)
	}
	f.record(t, UsageEvent{CostMicros: p(int64(3))})
	if sp, _ := s.MonthSpend(ctx, f.app.ID, nil, nil); sp.AppMicros != 3 {
		t.Fatalf("new month increment: %+v", sp)
	}
}

// TestSpendRace runs RecordUsage concurrently with MonthSpend and
// AccountMonthSpend. Each writer has its own key and account whose cache
// entry is first seeded mid-stream, so an event counted both by a seed query
// and by an increment would leave the warm cache above the DB sum.
func TestSpendRace(t *testing.T) {
	f := newFixture(t)
	s := f.s
	const writers, per = 8, 40
	s.testHookAfterInsert = func() { time.Sleep(50 * time.Microsecond) }
	keys := make([]APIKey, writers)
	accts := make([]Account, writers)
	for w := range writers {
		keys[w], _, _ = s.CreateKey(ctx, KeyInput{AppID: f.app.ID, UserID: &f.user.ID, Name: fmt.Sprint("k", w)})
		accts[w], _ = s.CreateAccount(ctx, AccountInput{Provider: p("openai"), Name: p(fmt.Sprint("a", w)), APIKey: p("k")})
	}
	start := f.c.t.UnixMilli()
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(2)
		go func() { // writer
			defer wg.Done()
			for i := range per {
				e := UsageEvent{ID: fmt.Sprintf("race-%d-%d", w, i), AppID: f.app.ID, Status: 200, StartedAt: start,
					KeyID: &keys[w].ID, AccountID: accts[w].ID, CostMicros: p(int64(w + i + 1))}
				if i%2 == 0 {
					e.UserID = &f.user.ID
				}
				if err := s.RecordUsage(ctx, e); err != nil {
					t.Error(err)
				}
			}
		}()
		go func() { // reader: first seeds its entries partway through the writes
			defer wg.Done()
			time.Sleep(time.Duration(w+1) * time.Millisecond)
			for range per {
				if _, err := s.MonthSpend(ctx, f.app.ID, &f.user.ID, &keys[w].ID); err != nil {
					t.Error(err)
				}
				if _, err := s.AccountMonthSpend(ctx, accts[w].ID); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()

	sum := func(col, id string) int64 {
		return int64(count(t, s.db, "SELECT COALESCE(SUM(cost_micros), 0) FROM usage_events WHERE "+col+" = ?", id))
	}
	var total int64
	for w := range writers {
		var kw int64
		for i := range per {
			kw += int64(w + i + 1)
		}
		total += kw
		sp, err := s.MonthSpend(ctx, f.app.ID, &f.user.ID, &keys[w].ID)
		if err != nil || sp.KeyMicros != kw || sp.KeyMicros != sum("key_id", keys[w].ID) {
			t.Errorf("key %d: cache %d, want %d (%v)", w, sp.KeyMicros, kw, err)
		}
		if got, _ := s.AccountMonthSpend(ctx, accts[w].ID); got != kw {
			t.Errorf("account %d: cache %d, want %d", w, got, kw)
		}
	}
	sp, _ := s.MonthSpend(ctx, f.app.ID, &f.user.ID, nil)
	if sp.AppMicros != total || sp.AppMicros != sum("app_id", f.app.ID) || sp.UserMicros != sum("user_id", f.user.ID) {
		t.Fatalf("app/user cache %+v, want app %d user %d", sp, total, sum("user_id", f.user.ID))
	}
}

func TestUsageReport(t *testing.T) {
	f := newFixture(t)
	now := f.c.t
	day := func(d int) int64 { return now.Add(-time.Duration(d) * 24 * time.Hour).UnixMilli() }
	f.record(t, UsageEvent{StartedAt: day(0), Model: "balanced", Provider: "anthropic", AccountID: f.acct.ID, UserID: &f.user.ID, KeyID: &f.key.ID,
		InputTokens: p(10), OutputTokens: p(5), CachedTokens: p(2), CostMicros: p(int64(30)), DurationMS: 100})
	f.record(t, UsageEvent{StartedAt: day(1), Model: "fast", Provider: "openai", AccountID: f.acc2.ID,
		InputTokens: p(100), OutputTokens: p(50), CostMicros: p(int64(10)), DurationMS: 200})
	f.record(t, UsageEvent{StartedAt: day(1), Model: "fast", Status: 502, ErrorCode: "no_upstream_available", DurationMS: 301})
	f.record(t, UsageEvent{StartedAt: day(10), AppID: f.app2.ID, Model: "best", Provider: "anthropic", AccountID: f.acct.ID,
		InputTokens: p(1), OutputTokens: p(1), CostMicros: p(int64(1000))})
	f.record(t, UsageEvent{StartedAt: day(60), Model: "balanced", Provider: "anthropic", InputTokens: p(1), OutputTokens: p(1)})

	r, err := f.s.Usage(ctx, UsageFilter{Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	// The failed request has no token counts, which is expected of a failure:
	// only a success without them counts as unknown usage.
	want := UsageSummary{Requests: 3, Errors: 1, InputTokens: 110, OutputTokens: 55, CachedTokens: 2, TotalTokens: 165,
		CostMicros: 40, AvgDurationMS: 200}
	if r.Summary != want {
		t.Fatalf("summary %+v, want %+v", r.Summary, want)
	}
	if len(r.Daily) != 2 || r.Daily[0].Day != "2026-11-19" || r.Daily[0].Requests != 2 || r.Daily[0].Errors != 1 ||
		r.Daily[1].Day != "2026-11-20" || r.Daily[1].CostMicros != 30 {
		t.Fatalf("daily %+v", r.Daily)
	}
	if g := r.ByApp; len(g) != 1 || g[0].ID != f.app.ID || g[0].Name != "Alpha" || g[0].Requests != 3 || g[0].Errors != 1 || g[0].Tokens != 165 || g[0].CostMicros != 40 {
		t.Fatalf("by app %+v", r.ByApp)
	}
	if g := r.ByUser; len(g) != 2 || g[0].ID != f.user.ID || g[0].Name != "Ann" || g[0].Requests != 1 || g[0].Tokens != 15 || g[0].CostMicros != 30 || r.ByUser[1].ID != "" {
		t.Fatalf("by user %+v", r.ByUser)
	}
	if len(r.ByModel) != 2 || r.ByModel[0].ID != "balanced" || r.ByModel[1].ID != "fast" || r.ByModel[1].Requests != 2 || r.ByModel[1].Errors != 1 || r.ByModel[1].Tokens != 150 || r.ByModel[1].CostMicros != 10 {
		t.Fatalf("by model %+v", r.ByModel)
	}
	if len(r.ByAccount) != 3 || r.ByAccount[0].Name != "ant" || r.ByAccount[1].Name != "oai" || r.ByAccount[2].ID != "" {
		t.Fatalf("by account %+v", r.ByAccount)
	}
	if len(r.Events) != 3 || r.HasMore || r.Events[0].Model != "balanced" {
		t.Fatalf("events %+v", r.Events)
	}

	for name, tc := range map[string]struct {
		f        UsageFilter
		requests int64
	}{
		"30 days":  {UsageFilter{Days: 30}, 4},
		"90 days":  {UsageFilter{Days: 90}, 5},
		"app2":     {UsageFilter{Days: 30, AppID: f.app2.ID}, 1},
		"user":     {UsageFilter{Days: 30, UserID: f.user.ID}, 1},
		"key":      {UsageFilter{Days: 30, KeyID: f.key.ID}, 1},
		"provider": {UsageFilter{Days: 90, Provider: "anthropic"}, 3},
		"account":  {UsageFilter{Days: 30, AccountID: f.acct.ID}, 2},
		"model":    {UsageFilter{Days: 30, Model: "fast"}, 2},
		"combined": {UsageFilter{Days: 30, Model: "fast", Provider: "openai"}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			r, err := f.s.Usage(ctx, tc.f)
			if err != nil || r.Summary.Requests != tc.requests || int64(len(r.Events)) != tc.requests {
				t.Fatalf("requests %d (events %d), want %d: %v", r.Summary.Requests, len(r.Events), tc.requests, err)
			}
		})
	}
	for _, bad := range []UsageFilter{{Days: 2}, {Days: 365}, {Days: 7, Offset: -1}} {
		_, err := f.s.Usage(ctx, bad)
		wantStatus(t, err, 400)
	}

	// Paging: 50 per page, newest first.
	for i := range 60 {
		f.record(t, UsageEvent{ID: fmt.Sprintf("page-%02d", i), StartedAt: now.Add(-time.Duration(i) * time.Minute).UnixMilli()})
	}
	r, _ = f.s.Usage(ctx, UsageFilter{Days: 7})
	if len(r.Events) != 50 || !r.HasMore {
		t.Fatalf("page 1: %d %v", len(r.Events), r.HasMore)
	}
	r2, _ := f.s.Usage(ctx, UsageFilter{Days: 7, Offset: 50})
	if len(r2.Events) != 13 || r2.HasMore || r2.Events[0].StartedAt > r.Events[49].StartedAt {
		t.Fatalf("page 2: %d %v", len(r2.Events), r2.HasMore)
	}
}

func TestAccountCredit(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	a, err := f.s.CreateAccount(ctx, AccountInput{Provider: p("anthropic"), Name: p("A"), APIKey: p("k"), CreditMicros: set(int64(10_000_000))})
	if err != nil || a.CreditMicros == nil || *a.CreditMicros != 10_000_000 || a.CreditSetAt == nil {
		t.Fatalf("create with credit: %+v %v", a, err)
	}
	setAt := *a.CreditSetAt
	rec := func(id string, at, cost int64) {
		if err := f.s.RecordUsage(ctx, UsageEvent{ID: id, AppID: f.app.ID, AccountID: a.ID, Status: 200, StartedAt: at, CostMicros: &cost}); err != nil {
			t.Fatal(err)
		}
	}
	rec("before", setAt-1, 5_000_000) // before the balance was entered: not counted
	rec("after1", setAt, 1_500_000)
	rec("after2", setAt+10, 500_000)
	if got, _ := f.s.AccountSpendSince(ctx, a.ID, setAt); got != 2_000_000 {
		t.Fatalf("spend since = %d", got)
	}
	// Leaving credit out keeps it; a negative balance is rejected; null clears it.
	if a, _ = f.s.UpdateAccount(ctx, a.ID, AccountInput{Priority: p(5)}); a.CreditMicros == nil || *a.CreditSetAt != setAt {
		t.Fatalf("unrelated edit changed credit: %+v", a)
	}
	_, err = f.s.UpdateAccount(ctx, a.ID, AccountInput{CreditMicros: set(int64(-1))})
	wantStatus(t, err, 400)
	if a, _ = f.s.UpdateAccount(ctx, a.ID, AccountInput{CreditMicros: &sql.Null[int64]{}}); a.CreditMicros != nil || a.CreditSetAt != nil {
		t.Fatalf("clear credit: %+v", a)
	}
}

func TestPruneUsage(t *testing.T) {
	s := newStore(t)
	ctx := context.Background()
	app, err := s.CreateApp(ctx, AppInput{Name: p("A")})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4500; i++ {
		at := int64(1_000)
		if i%3 == 0 {
			at = 5_000
		}
		if err := s.RecordUsage(ctx, UsageEvent{ID: fmt.Sprintf("e%d", i), AppID: app.ID, Status: 200, StartedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	n, err := s.PruneUsage(ctx, 2_000)
	if err != nil || n != 3000 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if left := count(t, s.db, "SELECT COUNT(*) FROM usage_events"); left != 1500 {
		t.Fatalf("left %d", left)
	}
}

func TestUsageDrillDowns(t *testing.T) {
	f := newFixture(t)
	now := f.c.t
	yesterday := now.Add(-25 * time.Hour)
	f.record(t, UsageEvent{UserID: &f.user.ID, KeyID: &f.key.ID, Model: "fast", Provider: "anthropic", UpstreamModel: "claude-haiku-5-5",
		AccountID: f.acct.ID, DurationMS: 100, InputTokens: p(10), OutputTokens: p(5), WebSearches: p(2), CostMicros: p(int64(30))})
	f.record(t, UsageEvent{Model: "fast", Provider: "openai", UpstreamModel: "gpt-6-luna", AccountID: f.acc2.ID, DurationMS: 300,
		InputTokens: p(1), OutputTokens: p(1), CostMicros: p(int64(5))})
	f.record(t, UsageEvent{Model: "best", Status: 429, ErrorCode: "rate_limited", DurationMS: 50})
	f.record(t, UsageEvent{Model: "best", Status: 502, ErrorCode: "upstream_error", StartedAt: yesterday.UnixMilli()})

	r, err := f.s.Usage(ctx, UsageFilter{Days: 7})
	if err != nil {
		t.Fatal(err)
	}
	if r.Bucket != "day" || len(r.Daily) != 2 || len(r.ByKey) != 2 || len(r.ByProvider) != 3 || len(r.ByUpstreamModel) != 3 {
		t.Fatalf("report: bucket %q daily %d keys %v providers %v", r.Bucket, len(r.Daily), r.ByKey, r.ByProvider)
	}
	if len(r.ByError) != 2 || r.ByError[0].Errors != 1 {
		t.Fatalf("errors = %+v", r.ByError)
	}
	top := r.ByUpstreamModel[0]
	if top.ID != "claude-haiku-5-5" || top.WebSearches != 2 || top.InputTokens != 10 || top.OutputTokens != 5 || top.AvgDurationMS != 100 || top.LastAt != now.UnixMilli() {
		t.Fatalf("upstream group = %+v", top)
	}
	if m := r.ByModel; m[0].ID != "fast" || m[0].Requests != 2 || m[1].ID != "best" || m[1].Errors != 2 {
		t.Fatalf("models = %+v", m)
	}

	// Status, error code and upstream model narrow every part of the report.
	for _, c := range []struct {
		f    UsageFilter
		want int64
	}{
		{UsageFilter{Days: 7, Status: "error"}, 2}, {UsageFilter{Days: 7, Status: "ok"}, 2},
		{UsageFilter{Days: 7, ErrorCode: "rate_limited"}, 1}, {UsageFilter{Days: 7, UpstreamModel: "gpt-6-luna"}, 1},
		{UsageFilter{Days: 1}, 3}, {UsageFilter{Day: yesterday.Format(time.DateOnly)}, 1},
	} {
		r, err := f.s.Usage(ctx, c.f)
		if err != nil || r.Summary.Requests != c.want || int64(len(r.Events)) != c.want {
			t.Fatalf("%+v: %d events %d, %v", c.f, r.Summary.Requests, len(r.Events), err)
		}
	}
	// A single day is bucketed by hour.
	if r, _ := f.s.Usage(ctx, UsageFilter{Day: now.Format(time.DateOnly)}); r.Bucket != "hour" || len(r.Daily) != 1 || r.Daily[0].Day != "2026-11-20T12" {
		t.Fatalf("hourly = %q %+v", r.Bucket, r.Daily)
	}
	for _, bad := range []UsageFilter{{Days: 3}, {Day: "nope"}, {Status: "maybe"}} {
		_, err := f.s.Usage(ctx, bad)
		wantStatus(t, err, 400)
	}

	var ids []string
	truncated, err := f.s.UsageEvents(ctx, UsageFilter{Days: 7, Model: "best"}, func(e UsageEventRow) error { ids = append(ids, e.ID); return nil })
	if err != nil || truncated || len(ids) != 2 {
		t.Fatalf("export = %v %v %v", ids, truncated, err)
	}
}

func TestUnknownUsageCountsOnlySuccesses(t *testing.T) {
	f := newFixture(t)
	at := f.c.t.UnixMilli()
	f.record(t, UsageEvent{StartedAt: at, Model: "fast", Provider: "openai", AccountID: f.acc2.ID, Status: 200})
	f.record(t, UsageEvent{StartedAt: at, Model: "fast", Status: 429, ErrorCode: "rate_limit_exceeded"})
	r, err := f.s.Usage(ctx, UsageFilter{Days: 1})
	if err != nil {
		t.Fatal(err)
	}
	if r.Summary.Requests != 2 || r.Summary.Errors != 1 || r.Summary.UnknownUsageRequests != 1 {
		t.Fatalf("summary %+v, want 2 requests, 1 error, 1 without token counts", r.Summary)
	}
}
