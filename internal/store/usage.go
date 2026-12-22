package store

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"time"
)

// spendCache holds month-to-date cost per entity for the current UTC month.
// Entries are seeded from the DB on first use and incremented by RecordUsage.
// RecordUsage's insert and the seeding queries run under mu, so an event is
// never counted both by a seed query and by an increment.
type spendCache struct {
	mu    sync.Mutex
	month int64                       // ms epoch of the cached month's start
	m     map[string]map[string]int64 // column -> id -> micros
}

var spendCols = []string{"app_id", "user_id", "key_id", "account_id"}

func monthStart(t time.Time) int64 {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).UnixMilli()
}

// rollLocked resets the cache when the UTC month changed. Caller holds mu.
func (c *spendCache) rollLocked(now time.Time) {
	if m := monthStart(now); m != c.month || c.m == nil {
		c.month, c.m = m, map[string]map[string]int64{}
		for _, col := range spendCols {
			c.m[col] = map[string]int64{}
		}
	}
}

// spendLocked returns the month spend for col=id, seeding from the DB. Caller holds mu.
func (s *Store) spendLocked(ctx context.Context, col, id string) (int64, error) {
	if v, ok := s.spend.m[col][id]; ok {
		return v, nil
	}
	var v int64
	// col is one of spendCols, never user input.
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(cost_micros), 0) FROM usage_events WHERE "+col+" = ? AND started_at >= ?",
		id, s.spend.month).Scan(&v)
	if err != nil {
		return 0, err
	}
	s.spend.m[col][id] = v
	return v, nil
}

// RecordUsage inserts one usage event and adds its cost to the spend caches.
func (s *Store) RecordUsage(ctx context.Context, e UsageEvent) error {
	if e.ID == "" || e.AppID == "" {
		return invalid("id", "Usage event needs an id and app id.")
	}
	if e.TotalTokens == nil && e.InputTokens != nil && e.OutputTokens != nil {
		t := *e.InputTokens + *e.OutputTokens
		e.TotalTokens = &t
	}
	s.spend.mu.Lock()
	defer s.spend.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `INSERT INTO usage_events (id, app_id, user_id, key_id, model, provider, upstream_model,
		account_id, attempts, status, error_code, started_at, duration_ms, stream, input_tokens, output_tokens, cached_tokens,
		cache_write_tokens, reasoning_tokens, total_tokens, cost_micros, web_searches)
		VALUES (?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, 0))`,
		e.ID, e.AppID, nullable(e.UserID), nullable(e.KeyID), e.Model, e.Provider, e.UpstreamModel, e.AccountID, e.Attempts,
		e.Status, e.ErrorCode, e.StartedAt, e.DurationMS, b2i(e.Stream), nullable(e.InputTokens), nullable(e.OutputTokens),
		nullable(e.CachedTokens), nullable(e.CacheWriteTokens), nullable(e.ReasoningTokens), nullable(e.TotalTokens), nullable(e.CostMicros), derefInt(e.WebSearches))
	if err != nil {
		return err
	}
	if s.testHookAfterInsert != nil {
		s.testHookAfterInsert()
	}
	s.spend.rollLocked(s.now())
	if e.CostMicros == nil || *e.CostMicros == 0 || e.StartedAt < s.spend.month {
		return nil
	}
	for col, id := range map[string]*string{"app_id": &e.AppID, "user_id": e.UserID, "key_id": e.KeyID, "account_id": &e.AccountID} {
		if id == nil || *id == "" {
			continue
		}
		if v, ok := s.spend.m[col][*id]; ok {
			s.spend.m[col][*id] = v + *e.CostMicros
		}
	}
	return nil
}

type Spend struct {
	AppMicros  int64 `json:"app_micros"`
	UserMicros int64 `json:"user_micros"`
	KeyMicros  int64 `json:"key_micros"`
}

// MonthSpend returns calendar-month (UTC) cost for the app, user and key
// (nil user/key give 0).
func (s *Store) MonthSpend(ctx context.Context, appID string, userID, keyID *string) (Spend, error) {
	s.spend.mu.Lock()
	defer s.spend.mu.Unlock()
	s.spend.rollLocked(s.now())
	var sp Spend
	var err error
	if sp.AppMicros, err = s.spendLocked(ctx, "app_id", appID); err != nil {
		return Spend{}, err
	}
	if userID != nil {
		if sp.UserMicros, err = s.spendLocked(ctx, "user_id", *userID); err != nil {
			return Spend{}, err
		}
	}
	if keyID != nil {
		if sp.KeyMicros, err = s.spendLocked(ctx, "key_id", *keyID); err != nil {
			return Spend{}, err
		}
	}
	return sp, nil
}

// AccountMonthSpend returns calendar-month (UTC) cost routed through an upstream account.
func (s *Store) AccountMonthSpend(ctx context.Context, accountID string) (int64, error) {
	s.spend.mu.Lock()
	defer s.spend.mu.Unlock()
	s.spend.rollLocked(s.now())
	return s.spendLocked(ctx, "account_id", accountID)
}

// AccountSpendSince is the tracked cost on an account since ms (inclusive).
func (s *Store) AccountSpendSince(ctx context.Context, accountID string, ms int64) (int64, error) {
	var v int64
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(cost_micros), 0) FROM usage_events WHERE account_id = ? AND started_at >= ?",
		accountID, ms).Scan(&v)
	return v, err
}

// PruneUsage deletes usage rows that started before ms, in small batches so
// the writer is never held for long, and returns how many were removed.
// Month-to-date spend is unaffected as long as ms is before the current month.
func (s *Store) PruneUsage(ctx context.Context, before int64) (int64, error) {
	var total int64
	for {
		res, err := s.db.ExecContext(ctx, `DELETE FROM usage_events WHERE rowid IN
			(SELECT rowid FROM usage_events WHERE started_at < ? LIMIT 2000)`, before)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n < 2000 {
			return total, nil
		}
		select {
		case <-ctx.Done():
			return total, ctx.Err()
		case <-time.After(50 * time.Millisecond): // let queued writes in
		}
	}
}

// ---------- usage report ----------

type UsageSummary struct {
	Requests      int64 `json:"requests"`
	Errors        int64 `json:"errors"`
	InputTokens   int64 `json:"input_tokens"`
	OutputTokens  int64 `json:"output_tokens"`
	CachedTokens  int64 `json:"cached_tokens"`
	TotalTokens   int64 `json:"total_tokens"`
	CostMicros    int64 `json:"cost_micros"`
	WebSearches   int64 `json:"web_searches"`
	AvgDurationMS int64 `json:"avg_duration_ms"`
	// UnknownUsageRequests are successful requests whose upstream reported no
	// token counts; a failed request never has any and is not counted.
	UnknownUsageRequests int64 `json:"unknown_usage_requests"`
}

// UsageDay is one bucket of the activity series: a UTC day, or a UTC hour
// ("YYYY-MM-DDTHH") when the report covers a single day.
type UsageDay struct {
	Day        string `json:"day"`
	Requests   int64  `json:"requests"`
	Tokens     int64  `json:"tokens"`
	Errors     int64  `json:"errors"`
	CostMicros int64  `json:"cost_micros"`
}

// UsageGroup is one row of a breakdown. ID is "" for events without that
// dimension (e.g. no user); Name falls back to ID when the row is gone.
type UsageGroup struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Requests      int64  `json:"requests"`
	Errors        int64  `json:"errors"`
	InputTokens   int64  `json:"input_tokens"`
	OutputTokens  int64  `json:"output_tokens"`
	Tokens        int64  `json:"tokens"`
	CostMicros    int64  `json:"cost_micros"`
	WebSearches   int64  `json:"web_searches"`
	AvgDurationMS int64  `json:"avg_duration_ms"`
	LastAt        int64  `json:"last_at"`
}

type UsageEventRow struct {
	UsageEvent
	AppName     string `json:"app_name"`
	UserName    string `json:"user_name"`
	KeyName     string `json:"key_name"`
	AccountName string `json:"account_name"`
}

type UsageReport struct {
	Summary         UsageSummary    `json:"summary"`
	Bucket          string          `json:"bucket"` // "day" or "hour"
	Daily           []UsageDay      `json:"daily"`
	ByApp           []UsageGroup    `json:"by_app"`
	ByUser          []UsageGroup    `json:"by_user"`
	ByKey           []UsageGroup    `json:"by_key"`
	ByModel         []UsageGroup    `json:"by_model"`
	ByUpstreamModel []UsageGroup    `json:"by_upstream_model"`
	ByProvider      []UsageGroup    `json:"by_provider"`
	ByAccount       []UsageGroup    `json:"by_account"`
	ByError         []UsageGroup    `json:"by_error"`
	Events          []UsageEventRow `json:"events"`
	HasMore         bool            `json:"has_more"`
}

const eventsPage = 50

// usageWhere turns a filter into SQL conditions on usage_events e.
func (s *Store) usageWhere(f *UsageFilter) ([]string, []any, error) {
	if f.Days == 0 {
		f.Days = 7
	}
	if f.Days != 1 && f.Days != 7 && f.Days != 30 && f.Days != 90 {
		return nil, nil, invalid("days", "days must be 1, 7, 30 or 90.")
	}
	if f.Offset < 0 {
		return nil, nil, invalid("offset", "offset cannot be negative.")
	}
	var clauses []string
	var args []any
	if f.Day != "" {
		d, err := time.Parse(time.DateOnly, f.Day)
		if err != nil {
			return nil, nil, invalid("day", "day must be a date (YYYY-MM-DD).")
		}
		clauses = append(clauses, "e.started_at >= ?", "e.started_at < ?")
		args = append(args, d.UnixMilli(), d.Add(24*time.Hour).UnixMilli())
	} else {
		clauses = append(clauses, "e.started_at >= ?")
		args = append(args, s.ms()-int64(f.Days)*86_400_000)
	}
	for _, c := range []struct{ col, v string }{{"app_id", f.AppID}, {"user_id", f.UserID}, {"key_id", f.KeyID},
		{"provider", f.Provider}, {"account_id", f.AccountID}, {"model", f.Model}, {"upstream_model", f.UpstreamModel},
		{"error_code", f.ErrorCode}} {
		if c.v != "" {
			clauses = append(clauses, "e."+c.col+" = ?")
			args = append(args, c.v)
		}
	}
	switch f.Status {
	case "":
	case "ok":
		clauses = append(clauses, "e.status < 400")
	case "error":
		clauses = append(clauses, "e.status >= 400")
	default:
		return nil, nil, invalid("status", "status must be ok or error.")
	}
	if f.UserIn != nil {
		if len(f.UserIn) == 0 {
			clauses = append(clauses, "0")
		} else {
			clauses = append(clauses, "e.user_id IN (?"+strings.Repeat(", ?", len(f.UserIn)-1)+")")
			for _, id := range f.UserIn {
				args = append(args, id)
			}
		}
	}
	return clauses, args, nil
}

// Usage builds the portal usage report for the last f.Days days, or for the
// single UTC day f.Day.
func (s *Store) Usage(ctx context.Context, f UsageFilter) (UsageReport, error) {
	clauses, args, err := s.usageWhere(&f)
	if err != nil {
		return UsageReport{}, err
	}
	cond := strings.Join(clauses, " AND ")
	where := " FROM usage_events e WHERE " + cond
	var r UsageReport
	var avg float64
	err = s.rdb.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(status >= 400), 0), COALESCE(SUM(input_tokens), 0),
		COALESCE(SUM(output_tokens), 0), COALESCE(SUM(cached_tokens), 0), COALESCE(SUM(total_tokens), 0),
		COALESCE(SUM(cost_micros), 0), COALESCE(AVG(duration_ms), 0), COALESCE(SUM(total_tokens IS NULL AND status < 400), 0), COALESCE(SUM(web_searches), 0)`+where, args...).
		Scan(&r.Summary.Requests, &r.Summary.Errors, &r.Summary.InputTokens, &r.Summary.OutputTokens, &r.Summary.CachedTokens,
			&r.Summary.TotalTokens, &r.Summary.CostMicros, &avg, &r.Summary.UnknownUsageRequests, &r.Summary.WebSearches)
	if err != nil {
		return UsageReport{}, err
	}
	r.Summary.AvgDurationMS = int64(avg + 0.5)

	bucket := "'%Y-%m-%d'"
	r.Bucket = "day"
	if f.Day != "" || f.Days == 1 {
		r.Bucket, bucket = "hour", "'%Y-%m-%dT%H'"
	}
	if r.Daily, err = queryAll(ctx, s.rdb, func(sc scanner) (UsageDay, error) {
		var d UsageDay
		return d, sc.Scan(&d.Day, &d.Requests, &d.Tokens, &d.Errors, &d.CostMicros)
	}, `SELECT strftime(`+bucket+`, started_at / 1000, 'unixepoch') day, COUNT(*), COALESCE(SUM(total_tokens), 0),
		COALESCE(SUM(status >= 400), 0), COALESCE(SUM(cost_micros), 0)`+where+" GROUP BY day ORDER BY day", args...); err != nil {
		return UsageReport{}, err
	}

	group := func(idExpr, nameJoin, nameExpr, extra string) ([]UsageGroup, error) {
		return queryAll(ctx, s.rdb, func(sc scanner) (UsageGroup, error) {
			var g UsageGroup
			var avg float64
			err := sc.Scan(&g.ID, &g.Name, &g.Requests, &g.Errors, &g.InputTokens, &g.OutputTokens, &g.Tokens, &g.CostMicros,
				&g.WebSearches, &avg, &g.LastAt)
			g.AvgDurationMS = int64(avg + 0.5)
			return g, err
		}, `SELECT COALESCE(`+idExpr+`, '') gid, COALESCE(MAX(`+nameExpr+`), `+idExpr+`, ''), COUNT(*),
			COALESCE(SUM(e.status >= 400), 0), COALESCE(SUM(e.input_tokens), 0), COALESCE(SUM(e.output_tokens), 0),
			COALESCE(SUM(e.total_tokens), 0), COALESCE(SUM(e.cost_micros), 0), COALESCE(SUM(e.web_searches), 0),
			COALESCE(AVG(e.duration_ms), 0), MAX(e.started_at)
			FROM usage_events e `+nameJoin+` WHERE `+cond+extra+
			` GROUP BY gid ORDER BY 8 DESC, 7 DESC, 3 DESC, gid LIMIT 200`, args...)
	}
	for _, g := range []struct {
		dst                           *[]UsageGroup
		idExpr, join, nameExpr, extra string
	}{
		{&r.ByApp, "e.app_id", "LEFT JOIN apps x ON x.id = e.app_id", "x.name", ""},
		{&r.ByUser, "e.user_id", "LEFT JOIN app_users x ON x.id = e.user_id", "x.name", ""},
		{&r.ByKey, "e.key_id", "LEFT JOIN api_keys x ON x.id = e.key_id", "x.name", ""},
		{&r.ByModel, "e.model", "", "e.model", ""},
		{&r.ByUpstreamModel, "e.upstream_model", "", "e.upstream_model", ""},
		{&r.ByProvider, "e.provider", "", "e.provider", ""},
		{&r.ByAccount, "e.account_id", "LEFT JOIN upstream_accounts x ON x.id = e.account_id", "x.name", ""},
		{&r.ByError, "e.error_code", "", "e.error_code", " AND e.status >= 400"},
	} {
		if *g.dst, err = group(g.idExpr, g.join, g.nameExpr, g.extra); err != nil {
			return UsageReport{}, err
		}
	}

	evArgs := append(append([]any{}, args...), eventsPage+1, f.Offset)
	if r.Events, err = queryAll(ctx, s.rdb, scanEventRow, eventsSelect+cond+` ORDER BY e.started_at DESC, e.id DESC LIMIT ? OFFSET ?`, evArgs...); err != nil {
		return UsageReport{}, err
	}
	if len(r.Events) > eventsPage {
		r.Events, r.HasMore = r.Events[:eventsPage], true
	}
	return r, nil
}

const eventsSelect = `SELECT e.id, e.app_id, e.user_id, e.key_id, COALESCE(e.model, ''),
		COALESCE(e.provider, ''), COALESCE(e.upstream_model, ''), COALESCE(e.account_id, ''), e.attempts, e.status,
		COALESCE(e.error_code, ''), e.started_at, e.duration_ms, e.stream, e.input_tokens, e.output_tokens, e.cached_tokens,
		e.cache_write_tokens, e.reasoning_tokens, e.total_tokens, e.cost_micros, e.web_searches,
		COALESCE(a.name, ''), COALESCE(u.name, ''), COALESCE(k.name, ''), COALESCE(x.name, '')
		FROM usage_events e LEFT JOIN apps a ON a.id = e.app_id LEFT JOIN app_users u ON u.id = e.user_id
		LEFT JOIN api_keys k ON k.id = e.key_id LEFT JOIN upstream_accounts x ON x.id = e.account_id
		WHERE `

// UsageExportLimit caps the rows one export returns.
const UsageExportLimit = 100_000

// UsageEvents calls fn for each event matching f, newest first, up to
// UsageExportLimit rows. It reports whether rows were left out.
func (s *Store) UsageEvents(ctx context.Context, f UsageFilter, fn func(UsageEventRow) error) (truncated bool, err error) {
	clauses, args, err := s.usageWhere(&f)
	if err != nil {
		return false, err
	}
	rows, err := s.rdb.QueryContext(ctx, eventsSelect+strings.Join(clauses, " AND ")+
		` ORDER BY e.started_at DESC, e.id DESC LIMIT ?`, append(args, UsageExportLimit+1)...)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		if n++; n > UsageExportLimit {
			return true, rows.Err()
		}
		e, err := scanEventRow(rows)
		if err != nil {
			return false, err
		}
		if err := fn(e); err != nil {
			return false, err
		}
	}
	return false, rows.Err()
}

func scanEventRow(sc scanner) (UsageEventRow, error) {
	var r UsageEventRow
	e := &r.UsageEvent
	var user, key sql.Null[string]
	var in, out, cached, write, reasoning, total, searches sql.Null[int]
	var cost sql.Null[int64]
	err := sc.Scan(&e.ID, &e.AppID, &user, &key, &e.Model, &e.Provider, &e.UpstreamModel, &e.AccountID, &e.Attempts, &e.Status,
		&e.ErrorCode, &e.StartedAt, &e.DurationMS, &e.Stream, &in, &out, &cached, &write, &reasoning, &total, &cost, &searches,
		&r.AppName, &r.UserName, &r.KeyName, &r.AccountName)
	e.UserID, e.KeyID, e.CostMicros = ptrOf(user), ptrOf(key), ptrOf(cost)
	e.InputTokens, e.OutputTokens, e.CachedTokens = ptrOf(in), ptrOf(out), ptrOf(cached)
	e.CacheWriteTokens, e.ReasoningTokens, e.TotalTokens = ptrOf(write), ptrOf(reasoning), ptrOf(total)
	e.WebSearches = ptrOf(searches)
	return r, err
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}
