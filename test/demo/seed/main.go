// Command seed fills an empty data directory with an invented month of
// traffic, so the console can be explored (and the README screenshots taken)
// without real accounts, people or numbers:
//
//	go run ./test/demo/seed -data ./demo-data
//
// Every name, email, key and figure it writes is made up. Upstream accounts
// point at -upstream (the local fake from `go run ./cmd/fakeupstream` by
// default), so a gateway started on this directory never calls a real API.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/password"
	"github.com/BhavsarDheeraj/sluice/internal/pricing"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

const (
	ownerEmail = "owner@demo.example"
	adminEmail = "ops@demo.example"
	demoPass   = "sluice-demo-pass"
	days       = 30
)

func main() {
	dataDir := flag.String("data", "", "empty directory to create the demo database in")
	upstream := flag.String("upstream", "http://127.0.0.1:8790", "base URL the demo accounts call (the local fake upstream)")
	flag.Parse()
	if err := run(context.Background(), *dataDir, *upstream); err != nil {
		fmt.Fprintln(os.Stderr, "seed:", err)
		os.Exit(1)
	}
}

func ptr[T any](v T) *T { return &v }

func usd(d float64) int64 { return int64(math.Round(d * 1e6)) }

func null[T any](v T) *sql.Null[T] { return &sql.Null[T]{V: v, Valid: true} }

type seeder struct {
	ctx context.Context
	st  *store.Store
	rng *rand.Rand
	at  time.Time // the store's clock while seeding
}

func run(ctx context.Context, dataDir, upstream string) error {
	if dataDir == "" {
		return errors.New("usage: seed -data <empty dir> [-upstream <url>]")
	}
	if _, err := os.Stat(filepath.Join(dataDir, store.DBFile)); err == nil {
		return fmt.Errorf("%s already holds a database; pick an empty directory", dataDir)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	st, err := store.Open(dataDir, "")
	if err != nil {
		return err
	}
	defer st.Close()
	now := time.Now().UTC()
	// A fixed seed: every run draws the same month, shifted to end today.
	s := &seeder{ctx: ctx, st: st, rng: rand.New(rand.NewPCG(7, 2026))}
	st.SetClock(func() time.Time { return s.at })
	start := now.Add(-days * 24 * time.Hour).Truncate(24 * time.Hour)
	s.at = start
	if err := s.seed(now, start, upstream); err != nil {
		return err
	}
	fmt.Printf("demo data written to %s\n  owner  %s / %s\n  admin  %s / %s\n", dataDir, ownerEmail, demoPass, adminEmail, demoPass)
	return nil
}

type demoApp struct {
	app    store.App
	key    store.APIKey
	weight float64            // share of traffic
	mix    map[string]float64 // alias -> share of this app's requests
	users  []demoUser
}

type demoUser struct {
	user   store.AppUser
	key    store.APIKey
	weight float64
}

func (s *seeder) seed(now, start time.Time, upstream string) error {
	ctx, st := s.ctx, s.st
	hash, err := password.Hash(demoPass)
	if err != nil {
		return err
	}
	if err := st.CreateOwner(ctx, ownerEmail, hash); err != nil {
		return err
	}
	owner := store.Actor{Email: ownerEmail, Role: "superadmin", Via: store.ViaPortal, IP: "198.51.100.24", UserAgent: "Mozilla/5.0"}
	admin := store.Actor{Email: adminEmail, Role: "admin", Via: store.ViaPortal, IP: "198.51.100.31", UserAgent: "Mozilla/5.0"}
	audit := func(a store.Actor, action, targetType, targetID, summary string) {
		if err := st.RecordAudit(ctx, a, action, targetType, targetID, summary, nil); err != nil {
			panic(err)
		}
	}
	audit(owner, "auth.setup", "portal_user", ownerEmail, "Created the owner account "+ownerEmail)

	// Upstream accounts: three credit balances drained in priority order, a
	// pay-as-you-go key behind them, and OpenAI last.
	account := func(provider, name string, priority int, credit, budget float64) store.Account {
		in := store.AccountInput{Provider: &provider, Name: &name, APIKey: ptr("sk-demo-not-a-real-key"), BaseURL: &upstream, Priority: &priority}
		if credit > 0 {
			in.CreditMicros = null(usd(credit))
		}
		if budget > 0 {
			in.MonthlyBudgetMicros = null(usd(budget))
		}
		a, err := st.CreateAccount(ctx, in)
		if err != nil {
			panic(err)
		}
		audit(owner, "account.create", "account", a.ID, fmt.Sprintf("Added %s account %q", provider, name))
		return a
	}
	promo := account("anthropic", "Launch promo credits", 10, 1000, 0)
	startup := account("anthropic", "Startup programme credits", 20, 25000, 0)
	account("anthropic", "Cloud partner credits", 30, 5000, 0)
	account("anthropic", "Pay-as-you-go", 100, 0, 2000)
	openai := account("openai", "OpenAI fallback", 100, 0, 500)

	s.at = start.Add(40 * time.Minute)
	for _, p := range []struct{ email, role string }{
		{adminEmail, "admin"}, {"ada.park@demo.example", "member"}, {"leo.marsh@demo.example", "member"},
		{"ines.costa@demo.example", "member"}, {"tom.becker@demo.example", "member"},
	} {
		if _, err := st.AddPortalUser(ctx, p.email, p.role, hash); err != nil {
			return err
		}
		audit(owner, "portal_user.add", "portal_user", p.email, fmt.Sprintf("Granted %s portal access as %s", p.email, p.role))
	}

	apps, err := s.apps(admin, audit)
	if err != nil {
		return err
	}

	// A month of requests. The promo credits run out part-way through; from
	// then on the next account in priority order serves the traffic.
	prices := map[string]pricing.Price{}
	for _, m := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-haiku-5-5", "text-embedding-3-small"} {
		p, ok := st.PriceFor(m)
		if !ok {
			return fmt.Errorf("no seeded price for %s", m)
		}
		prices[m] = p
	}
	upstreamModel := map[string]string{"best": "claude-opus-5-5", "balanced": "claude-sonnet-5-5", "fast": "claude-haiku-5-5", "embed": "text-embedding-3-small"}
	var promoSpent int64
	var promoGone time.Time
	n := 0
	for h := start; h.Before(now); h = h.Add(time.Hour) {
		day := int(h.Sub(start).Hours() / 24)
		// Office hours on weekdays, a slow climb over the month.
		load := 7.0 + 95*math.Exp(-math.Pow(float64(h.Hour())-11, 2)/18)
		if wd := h.Weekday(); wd == time.Saturday || wd == time.Sunday {
			load *= 0.25
		}
		load *= 0.7 + 0.6*float64(day)/days
		offsets := make([]time.Duration, int(load*(0.8+0.4*s.rng.Float64())))
		for i := range offsets {
			offsets[i] = time.Duration(s.rng.Int64N(int64(time.Hour)))
		}
		slices.Sort(offsets)
		for _, off := range offsets {
			at := h.Add(off)
			if !at.Before(now) {
				break
			}
			a := pick(s.rng, apps, func(a demoApp) float64 { return a.weight })
			alias := pickKey(s.rng, a.mix)
			e := store.UsageEvent{ID: fmt.Sprintf("demo_%06d", n), AppID: a.app.ID, KeyID: &a.key.ID, Model: alias,
				UpstreamModel: upstreamModel[alias], Provider: "anthropic", Attempts: 1, Status: 200, StartedAt: at.UnixMilli(), Stream: s.rng.Float64() < 0.6}
			n++
			if len(a.users) > 0 && s.rng.Float64() < 0.85 {
				u := pick(s.rng, a.users, func(u demoUser) float64 { return u.weight })
				e.UserID, e.KeyID = &u.user.ID, &u.key.ID
			}
			var u core.Usage
			switch alias {
			case "embed":
				e.Provider, e.AccountID, e.Stream = "openai", openai.ID, false
				u.InputTokens = 400 + s.rng.IntN(6000)
				e.DurationMS = 60 + s.rng.Int64N(200)
			default:
				in := map[string]int{"best": 120000, "balanced": 80000, "fast": 18000}[alias]
				out := map[string]int{"best": 6000, "balanced": 3200, "fast": 900}[alias]
				u.InputTokens = in/3 + s.rng.IntN(in*4/3)
				u.OutputTokens = out/3 + s.rng.IntN(out*4/3)
				// Most prompts reuse a cached prefix.
				if s.rng.Float64() < 0.7 {
					u.CachedTokens = u.InputTokens * (50 + s.rng.IntN(40)) / 100
				} else {
					u.CacheWriteTokens = u.InputTokens * (40 + s.rng.IntN(40)) / 100
				}
				e.DurationMS = 700 + int64(u.OutputTokens)*int64(2+s.rng.IntN(3))
				e.AccountID = startup.ID
				if promoGone.IsZero() {
					e.AccountID = promo.ID
				}
			}
			switch r := s.rng.Float64(); {
			case r < 0.006:
				e.Status, e.ErrorCode, e.AccountID, e.Provider, e.UpstreamModel, e.Attempts, e.DurationMS = 429, "rate_limit_exceeded", "", "", "", 0, 2
			case r < 0.009:
				e.Status, e.ErrorCode, e.Attempts = 503, "no_upstream_available", 4
			case r < 0.03 && alias != "embed":
				e.Attempts = 2 // a rate-limited account, answered by the next one
			}
			if e.Status == 200 {
				cost := pricing.Cost(prices[e.UpstreamModel], u)
				e.InputTokens, e.OutputTokens, e.CostMicros = &u.InputTokens, &u.OutputTokens, &cost
				e.CachedTokens, e.CacheWriteTokens = &u.CachedTokens, &u.CacheWriteTokens
				if e.AccountID == promo.ID {
					if promoSpent += cost; promoSpent >= usd(1000) {
						promoGone = at
					}
				}
			}
			if err := st.RecordUsage(ctx, e); err != nil {
				return err
			}
		}
	}

	// The promo account as the router leaves an account whose credit is gone.
	if !promoGone.IsZero() {
		s.at = promoGone
		const refusal = "Your credit balance is too low to access the Anthropic API."
		if err := st.SetAccountStatus(ctx, promo.ID, store.StatusExhausted, refusal, ptr(now.Add(55*time.Minute).UnixMilli()),
			"upstream 400 invalid_request_error: "+refusal); err != nil {
			return err
		}
		if err := st.MarkAccountOutOfCredit(ctx, promo.ID); err != nil {
			return err
		}
	}
	return s.requests(now, apps, admin, audit)
}

func (s *seeder) apps(admin store.Actor, audit func(store.Actor, string, string, string, string)) ([]demoApp, error) {
	ctx, st := s.ctx, s.st
	type userSpec struct {
		name, id string
		budget   float64
		weight   float64
	}
	specs := []struct {
		name, desc, model string
		budget            float64
		rpm               int
		weight            float64
		mix               map[string]float64
		users             []userSpec
	}{
		{"Support copilot", "Drafts replies for the support desk", "balanced", 800, 600, 0.36,
			map[string]float64{"balanced": 0.7, "fast": 0.25, "embed": 0.05},
			[]userSpec{{"Ada Park", "ada.park", 250, 0.4}, {"Leo Marsh", "leo.marsh", 160, 0.35}, {"Ines Costa", "ines.costa", 200, 0.25}}},
		{"Code review bot", "Reviews pull requests in CI", "best", 1500, 120, 0.2,
			map[string]float64{"best": 0.55, "balanced": 0.45}, nil},
		{"Docs search", "Answers questions over the product docs", "fast", 50, 300, 0.26,
			map[string]float64{"fast": 0.6, "embed": 0.4}, nil},
		{"Data extraction", "Nightly invoice and contract parsing", "balanced", 300, 60, 0.12,
			map[string]float64{"balanced": 0.6, "fast": 0.4}, nil},
		{"Playground", "Prompt experiments", "balanced", 300, 30, 0.06,
			map[string]float64{"best": 0.3, "balanced": 0.5, "fast": 0.2},
			[]userSpec{{"Tom Becker", "tom.becker", 120, 0.6}, {"Yuki Tan", "yuki.tan", 80, 0.4}}},
	}
	var out []demoApp
	for i, sp := range specs {
		s.at = s.at.Add(time.Duration(7+i) * time.Minute)
		app, err := st.CreateApp(ctx, store.AppInput{Name: &sp.name, Description: &sp.desc, DefaultModel: &sp.model,
			MonthlyBudgetMicros: null(usd(sp.budget)), RPMLimit: null(sp.rpm)})
		if err != nil {
			return nil, err
		}
		audit(admin, "app.create", "app", app.ID, fmt.Sprintf("Created app %q", app.Name))
		key, _, err := st.CreateKey(ctx, store.KeyInput{AppID: app.ID, Name: "production"})
		if err != nil {
			return nil, err
		}
		audit(admin, "key.create", "key", key.ID, fmt.Sprintf("Created key %q (%s…) on %s", key.Name, key.Prefix, app.Name))
		d := demoApp{app: app, key: key, weight: sp.weight, mix: sp.mix}
		for _, us := range sp.users {
			u, err := st.CreateAppUser(ctx, store.AppUserInput{AppID: &app.ID, Name: &us.name, ExternalID: &us.id,
				Email: ptr(us.id + "@demo.example"), MonthlyBudgetMicros: null(usd(us.budget))})
			if err != nil {
				return nil, err
			}
			uk, _, err := st.CreateKey(ctx, store.KeyInput{AppID: app.ID, UserID: &u.ID, Name: us.name + " laptop", RPMLimit: ptr(60),
				MonthlyBudgetMicros: ptr(usd(us.budget)), ExpiresAt: ptr(s.at.Add(90 * 24 * time.Hour).UnixMilli())})
			if err != nil {
				return nil, err
			}
			audit(admin, "user.create", "user", u.ID, fmt.Sprintf("Added app user %q (%s) to %s", u.Name, u.ExternalID, app.Name))
			d.users = append(d.users, demoUser{user: u, key: uk, weight: us.weight})
		}
		out = append(out, d)
	}
	return out, nil
}

// requests files the access requests of the last days: one approved, one
// rejected and two still waiting.
func (s *seeder) requests(now time.Time, apps []demoApp, admin store.Actor, audit func(store.Actor, string, string, string, string)) error {
	ctx, st := s.ctx, s.st
	member := func(email string) store.Actor {
		return store.Actor{Email: email, Role: "member", Via: store.ViaPortal, IP: "198.51.100.40"}
	}
	file := func(ago time.Duration, email, kind, appID, appName, reason string) (store.AccessRequest, error) {
		s.at = now.Add(-ago)
		q, err := st.CreateAccessRequest(ctx, email, kind, appID, appName, reason)
		if err == nil {
			what := "a key on " + appName
			if kind == "app" {
				what = fmt.Sprintf("a new app %q", appName)
			}
			audit(member(email), "request.create", "request", q.ID, "Requested "+what)
		}
		return q, err
	}
	docs, review := apps[2].app, apps[1].app
	q, err := file(52*time.Hour, "ines.costa@demo.example", "key", docs.ID, docs.Name, "Wiring the docs search into the help centre widget")
	if err != nil {
		return err
	}
	s.at = now.Add(-50 * time.Hour)
	if _, _, err := st.ApproveAccessRequest(ctx, q.ID, adminEmail, store.ApproveInput{AppID: docs.ID, KeyName: "Ines Costa · help centre",
		MonthlyBudgetMicros: ptr(usd(50)), RPMLimit: ptr(60), AllowedModels: []string{"fast", "embed"},
		ExpiresAt: ptr(s.at.Add(90 * 24 * time.Hour).UnixMilli()), Note: "Fast tier only, $50 a month"}); err != nil {
		return err
	}
	audit(admin, "request.approve", "request", q.ID, "Approved ines.costa@demo.example's request: key on "+docs.Name)
	if q, err = file(30*time.Hour, "tom.becker@demo.example", "key", review.ID, review.Name, "Want to try Opus on my own branches"); err != nil {
		return err
	}
	s.at = now.Add(-29 * time.Hour)
	if _, err := st.RejectAccessRequest(ctx, q.ID, adminEmail, "Use the Playground app for experiments"); err != nil {
		return err
	}
	audit(admin, "request.reject", "request", q.ID, "Rejected tom.becker@demo.example's request")
	if _, err := file(3*time.Hour, "leo.marsh@demo.example", "app", "", "Sales call summaries", "Summarise recorded sales calls into the CRM"); err != nil {
		return err
	}
	if _, err := file(40*time.Minute, "ada.park@demo.example", "key", review.ID, review.Name, "Running the review bot on the mobile repo"); err != nil {
		return err
	}
	s.at = now
	return nil
}

func pick[T any](r *rand.Rand, items []T, weight func(T) float64) T {
	total := 0.0
	for _, it := range items {
		total += weight(it)
	}
	x := r.Float64() * total
	for _, it := range items {
		if x -= weight(it); x < 0 {
			return it
		}
	}
	return items[len(items)-1]
}

// pickKey draws a key of m by weight, in a stable order.
func pickKey(r *rand.Rand, m map[string]float64) string {
	keys := []string{"best", "balanced", "fast", "embed"}
	return pick(r, keys, func(k string) float64 { return m[k] })
}
