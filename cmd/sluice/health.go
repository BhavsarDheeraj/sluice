package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/portal"
	"github.com/BhavsarDheeraj/sluice/internal/router"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// testModels is the cheapest chat model per provider, used by account tests.
var testModels = map[string]string{
	"anthropic": "claude-haiku-5-5",
	"openai":    "gpt-6-luna",
}

// healthSource adapts the router to portal.HealthSource and adds TestAccount.
type healthSource struct {
	rt        *router.Router
	st        *store.Store
	providers map[string]core.Provider
	timeout   time.Duration
	catalog   catalogCache
}

var _ portal.HealthSource = (*healthSource)(nil)

func (h *healthSource) Health() []portal.AccountHealth {
	rh := h.rt.Health()
	out := make([]portal.AccountHealth, 0, len(rh))
	for _, a := range rh {
		ph := portal.AccountHealth{ID: a.ID, Provider: a.Provider, Status: a.Status,
			ConsecutiveFailures: a.FailureStreak, TokensRemaining: -1, RequestsRemaining: -1}
		if a.CooldownUntil != nil {
			ph.CooldownUntil = *a.CooldownUntil
		}
		if rl := a.RateLimit; rl != nil {
			ph.TokensRemaining, ph.RequestsRemaining = rl.TokensRemaining, rl.RequestsRemaining
			if rl.Reset != nil {
				ph.RateLimitReset = *rl.Reset
			}
		}
		out = append(out, ph)
	}
	return out
}

func (h *healthSource) ResetAccount(id string) { h.rt.ResetAccount(id) }

// TestAccount sends a 1-token request straight to the account's provider,
// bypassing the pool, cooldowns and budgets. The stream is drained so that
// mid-stream errors count as failures.
func (h *healthSource) TestAccount(ctx context.Context, id string) (bool, int64, error) {
	acct, err := h.st.GetAccountSecret(ctx, id)
	if err != nil {
		return false, 0, err
	}
	p, ok := h.providers[acct.Provider]
	model := testModels[acct.Provider]
	if !ok || model == "" {
		return false, 0, fmt.Errorf("no adapter for provider %q", acct.Provider)
	}
	timeout := h.timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	req := &core.Request{MaxTokens: 1, Messages: []core.Message{{Role: "user", Parts: []core.Part{{Type: "text", Text: "ping"}}}}}
	st, err := p.Open(ctx, acct, model, req)
	if err == nil {
		for {
			if _, err = st.Next(); err != nil {
				break
			}
		}
		st.Close()
		if errors.Is(err, io.EOF) {
			err = nil
		}
	}
	latency := time.Since(start).Milliseconds()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			err = &core.UpstreamError{Kind: core.ErrUnavailable, Type: "api_error", Code: "upstream_timeout",
				Message: "The upstream did not answer in time."}
		}
		return false, latency, err
	}
	return true, latency, nil
}

// catalogTTL is how long a fetched model catalog is reused.
const catalogTTL = 10 * time.Minute

// catalogCache holds the last model catalog; mu also serialises fetches.
type catalogCache struct {
	mu  sync.Mutex
	at  time.Time
	cat portal.ModelCatalog
}

// AvailableModels lists each enabled account's models in parallel and
// merges them by provider and model id.
func (h *healthSource) AvailableModels(ctx context.Context, refresh bool) (portal.ModelCatalog, error) {
	h.catalog.mu.Lock()
	defer h.catalog.mu.Unlock()
	if !refresh && !h.catalog.at.IsZero() && time.Since(h.catalog.at) < catalogTTL {
		return h.catalog.cat, nil
	}
	accts, err := h.st.ListAccounts(ctx)
	if err != nil {
		return portal.ModelCatalog{}, err
	}
	type result struct {
		id     string
		models []core.ModelInfo
		err    error
	}
	var wg sync.WaitGroup
	results := make([]result, len(accts))
	for i, a := range accts {
		if !a.Enabled || !a.HasKey {
			continue
		}
		lister, ok := h.providers[a.Provider].(core.ModelLister)
		if !ok {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i].id = a.ID
			acct, err := h.st.GetAccountSecret(ctx, a.ID)
			if err != nil {
				results[i].err = err
				return
			}
			cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			results[i].models, results[i].err = lister.ListModels(cctx, acct)
		}()
	}
	wg.Wait()
	cat := portal.ModelCatalog{Models: []portal.AvailableModel{}, Errors: []portal.CatalogError{}, FetchedAt: time.Now().UnixMilli()}
	index := map[string]int{}
	for i, r := range results {
		if r.id == "" {
			continue
		}
		if r.err != nil {
			msg := r.err.Error()
			if ue, ok := errors.AsType[*core.UpstreamError](r.err); ok {
				msg = ue.Message
			}
			cat.Errors = append(cat.Errors, portal.CatalogError{AccountID: r.id, Message: msg})
			continue
		}
		for _, m := range r.models {
			key := accts[i].Provider + "/" + m.ID
			j, seen := index[key]
			if !seen {
				j = len(cat.Models)
				index[key] = j
				cat.Models = append(cat.Models, portal.AvailableModel{Provider: accts[i].Provider, Model: m.ID, DisplayName: m.DisplayName, Kind: m.Kind})
			}
			cat.Models[j].Accounts = append(cat.Models[j].Accounts, r.id)
		}
	}
	// Keep the last good list when every fetch failed (e.g. a network blip).
	if len(cat.Models) == 0 && len(cat.Errors) > 0 && len(h.catalog.cat.Models) > 0 {
		cat.Models = h.catalog.cat.Models
		cat.FetchedAt = h.catalog.cat.FetchedAt
	} else {
		h.catalog.at = time.Now()
	}
	h.catalog.cat = cat
	return cat, nil
}
