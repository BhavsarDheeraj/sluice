// Package creditsync keeps each upstream account's credit current from the
// providers' billing APIs, so admins need not type balances in:
//
//   - OpenAI: the legacy credit-grants summary, tried with the account's
//     admin key and then its API key. When it answers, its balance becomes the
//     account's credit (credit_source provider_balance). Keys it refuses are
//     not retried for a day.
//   - Otherwise, with an admin key and a credit entered by an admin: the
//     provider's daily cost report since the credit was entered. The
//     settled whole-day buckets are stored as provider spend, which the store
//     subtracts instead of the gateway's own estimate for those days.
//
// Failures are recorded on the account (credit_sync_error) and never mark
// the account unhealthy.
package creditsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/billing"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

const (
	// callTimeout bounds one billing fetch (one account's balance, or one
	// org's paginated cost report), so a slow provider cannot hold a run.
	callTimeout = 30 * time.Second
	// unsupportedTTL is how long a key refused by credit grants is not retried.
	unsupportedTTL = 24 * time.Hour
	// settleDelay: a cost bucket that ended less than this long ago may still
	// be filling in (the reports lag by hours), so it is left to the gateway.
	settleDelay = 3 * time.Hour
	// parallel is how many billing fetches a run makes at once.
	parallel = 4
)

// Syncer reads credit from the providers. Runs never overlap.
type Syncer struct {
	st  *store.Store
	hc  *http.Client
	log *slog.Logger
	now func() time.Time

	callTimeout time.Duration
	run         chan struct{} // one slot, held by the running sync

	mu          sync.Mutex
	unsupported map[string]time.Time // account id + key hash -> retry after
}

// New builds a syncer. hc nil uses a client with a 60 s timeout.
func New(st *store.Store, hc *http.Client, log *slog.Logger) *Syncer {
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Syncer{st: st, hc: hc, log: log, now: time.Now, callTimeout: callTimeout,
		run: make(chan struct{}, 1), unsupported: map[string]time.Time{}}
}

// Run syncs every enabled account now and then every interval until ctx ends.
func (s *Syncer) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := s.SyncAll(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("credit sync", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// SyncAll syncs every enabled account once. It returns at once if a sync is
// already running. Provider failures are recorded on the accounts; the error
// is only for the store.
func (s *Syncer) SyncAll(ctx context.Context) error {
	select {
	case s.run <- struct{}{}:
	default:
		return nil
	}
	defer func() { <-s.run }()
	accts, err := s.st.ListCreditAccounts(ctx)
	if err != nil {
		return err
	}
	return s.sync(ctx, accts, false)
}

// SyncAccount syncs one account now (enabled or not), waiting for a running
// sync to finish first. Keys remembered as unsupported are tried again, and
// an account with nothing to sync gets a message saying what is missing.
func (s *Syncer) SyncAccount(ctx context.Context, id string) error {
	select {
	case s.run <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.run }()
	a, err := s.st.GetCreditAccount(ctx, id)
	if err != nil {
		return err
	}
	return s.sync(ctx, []store.CreditAccount{a}, true)
}

// costGroup is the accounts that share one org's cost report.
type costGroup struct {
	provider, baseURL, adminKey string
	accts                       []store.CreditAccount
}

func (s *Syncer) sync(ctx context.Context, accts []store.CreditAccount, manual bool) error {
	// Billing-session balances are read by internal/billingsession; admin-key reports
	// must not replace their read time or generate unrelated sync warnings.
	filtered := make([]store.CreditAccount, 0, len(accts))
	for _, a := range accts {
		c, err := s.st.ConsoleConnection(ctx, a.ID)
		if err != nil {
			return err
		}
		if c == nil {
			filtered = append(filtered, a)
		}
	}
	accts = filtered
	var (
		mu     sync.Mutex
		errs   []error
		groups = map[string]*costGroup{}
		order  []string
	)
	fail := func(err error) {
		mu.Lock()
		errs = append(errs, err)
		mu.Unlock()
	}

	// OpenAI balances first: an account that has one needs nothing else.
	handled := make([]bool, len(accts))
	balanceErr := make([]error, len(accts))
	s.each(len(accts), func(i int) {
		if accts[i].Provider == "openai" {
			var err error
			handled[i], balanceErr[i], err = s.balance(ctx, accts[i], manual)
			if err != nil {
				fail(err)
			}
		}
	})

	for i, a := range accts {
		if handled[i] {
			continue
		}
		if a.AdminKey != "" && a.CreditMicros != nil && a.CreditSetAt != nil && a.CreditSource == store.CreditManual {
			k := a.Provider + "\x00" + a.BaseURL + "\x00" + a.AdminKey
			g := groups[k]
			if g == nil {
				g = &costGroup{provider: a.Provider, baseURL: a.BaseURL, adminKey: a.AdminKey}
				groups[k] = g
				order = append(order, k)
			}
			g.accts = append(g.accts, a)
			continue
		}
		msg := ""
		switch {
		case balanceErr[i] != nil:
			msg = message(balanceErr[i], a)
		case a.CreditSource == store.CreditProviderBalance:
			msg = "OpenAI no longer reports this account's balance to its keys; enter the credit manually or add an Admin key."
		case manual:
			msg = nothingToSync(a)
		}
		if msg != "" {
			if err := s.record(ctx, a, msg); err != nil {
				fail(err)
			}
		}
	}

	s.each(len(order), func(i int) {
		if err := s.costs(ctx, groups[order[i]]); err != nil {
			fail(err)
		}
	})
	return errors.Join(errs...)
}

// each runs f(0..n-1) with at most parallel calls at once.
func (s *Syncer) each(n int, f func(int)) {
	sem := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i := range n {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			f(i)
		})
	}
	wg.Wait()
}

// balance tries OpenAI credit grants with the admin key, then the API key.
// ok means the balance was stored; provErr is the last failure other than
// "unsupported"; err is a store failure.
func (s *Syncer) balance(ctx context.Context, a store.CreditAccount, manual bool) (ok bool, provErr, err error) {
	keys := []string{a.AdminKey}
	if a.APIKey != a.AdminKey {
		keys = append(keys, a.APIKey)
	}
	for _, key := range keys {
		if key == "" || (!manual && s.isUnsupported(a.ID, key)) {
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, s.callTimeout)
		bal, ferr := billing.OpenAICreditGrants(cctx, s.hc, a.BaseURL, key)
		cancel()
		switch {
		case ferr == nil:
			s.setUnsupported(a.ID, key, false)
			if err := s.st.SetProviderBalance(ctx, a.ID, bal.AvailableMicros); err != nil {
				return false, nil, err
			}
			return true, nil, nil
		case errors.Is(ferr, billing.ErrUnsupported):
			s.setUnsupported(a.ID, key, true)
		default:
			provErr = ferr
		}
	}
	return false, provErr, nil
}

// costs fetches one org's daily cost since the earliest credit in g and
// stores each account's provider spend.
func (s *Syncer) costs(ctx context.Context, g *costGroup) error {
	now := s.now()
	since := now
	for _, a := range g.accts {
		if t := time.UnixMilli(*a.CreditSetAt); t.Before(since) {
			since = t
		}
	}
	since = since.UTC().Truncate(24 * time.Hour)
	fetch := billing.AnthropicDailyCost
	if g.provider == "openai" {
		fetch = billing.OpenAIDailyCost
	}
	cctx, cancel := context.WithTimeout(ctx, s.callTimeout)
	buckets, ferr := fetch(cctx, s.hc, g.baseURL, g.adminKey, since, now)
	cancel()
	var errs []error
	for _, a := range g.accts {
		if ferr != nil {
			errs = append(errs, s.record(ctx, a, message(ferr, a)))
			continue
		}
		spend, through := settled(buckets, store.FirstFullDay(*a.CreditSetAt), now.Add(-settleDelay))
		errs = append(errs, s.st.SetProviderSpend(ctx, a.ID, *a.CreditSetAt, spend, through))
	}
	return errors.Join(errs...)
}

// settled sums the contiguous buckets from d1 (ms) that ended by cutoff and
// returns the sum and the end of the last one; nil, nil when there are none.
func settled(buckets []billing.Bucket, d1 int64, cutoff time.Time) (spend, through *int64) {
	next, sum, n := d1, int64(0), 0
	for _, b := range buckets {
		start := b.Start.UnixMilli()
		if start < next {
			continue
		}
		if start != next || b.End.After(cutoff) {
			break
		}
		sum += b.Micros
		next = b.End.UnixMilli()
		n++
	}
	if n == 0 {
		return nil, nil
	}
	return &sum, &next
}

func (s *Syncer) record(ctx context.Context, a store.CreditAccount, msg string) error {
	s.log.Warn("credit sync: "+msg, "account", a.ID, "provider", a.Provider)
	return s.st.RecordCreditSync(ctx, a.ID, msg)
}

// message is the admin-facing text for a billing failure, without any of
// the account's keys.
func message(err error, a store.CreditAccount) string {
	var msg string
	if be, ok := errors.AsType[*billing.Error](err); ok {
		msg = be.Message
	} else if errors.Is(err, context.DeadlineExceeded) {
		msg = "The provider's billing API timed out."
	} else {
		msg = "Could not read billing data from the provider."
	}
	for _, k := range []string{a.APIKey, a.AdminKey} {
		if k != "" {
			msg = strings.ReplaceAll(msg, k, "[redacted]")
		}
	}
	return msg
}

// nothingToSync says what an account needs before its credit can be synced.
func nothingToSync(a store.CreditAccount) string {
	name := "Anthropic"
	if a.Provider == "openai" {
		name = "OpenAI"
	}
	switch {
	case a.AdminKey == "" && a.Provider == "openai":
		return "OpenAI does not report this account's balance to its API key. Add an OpenAI Admin key to read its spend, or enter the credit manually."
	case a.AdminKey == "":
		return "Add an Anthropic Admin key (organization accounts only) to read this account's spend from Anthropic."
	default:
		return "Enter the account's current credit once; the gateway then subtracts the spend " + name + " reports."
	}
}

func memoKey(id, key string) string {
	sum := sha256.Sum256([]byte(key))
	return id + "\x00" + hex.EncodeToString(sum[:8])
}

func (s *Syncer) isUnsupported(id, key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	until, ok := s.unsupported[memoKey(id, key)]
	return ok && s.now().Before(until)
}

func (s *Syncer) setUnsupported(id, key string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if on {
		s.unsupported[memoKey(id, key)] = s.now().Add(unsupportedTTL)
	} else {
		delete(s.unsupported, memoKey(id, key))
	}
}
