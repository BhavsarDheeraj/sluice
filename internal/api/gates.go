package api

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// rateLimiter is a fixed one-minute window counter per key and per app.
type rateLimiter struct {
	mu     sync.Mutex
	window int64 // unix minute of the current window
	counts map[string]int
}

// allow admits one request when every (id, limit) pair is under its limit,
// counting it against all of them. It returns the seconds until the window
// resets and which id was full when refused.
func (l *rateLimiter) allow(now time.Time, checks ...rpmCheck) (bool, int, string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if m := now.Unix() / 60; m != l.window || l.counts == nil {
		l.window, l.counts = m, map[string]int{}
	}
	for _, c := range checks {
		if l.counts[c.id] >= c.limit {
			return false, int(60 - now.Unix()%60), c.what
		}
	}
	for _, c := range checks {
		l.counts[c.id]++
	}
	return true, 0, ""
}

type rpmCheck struct {
	id, what string
	limit    int
}

// semaphore bounds concurrent upstream work; waiters queue for up to wait.
type semaphore struct {
	slots chan struct{}
	wait  time.Duration
}

func newSemaphore(n int, wait time.Duration) *semaphore {
	return &semaphore{slots: make(chan struct{}, max(n, 1)), wait: wait}
}

func (s *semaphore) acquire(ctx context.Context) error {
	select {
	case s.slots <- struct{}{}:
		return nil
	default:
	}
	if s.wait <= 0 {
		return busyErr()
	}
	t := time.NewTimer(s.wait)
	defer t.Stop()
	select {
	case s.slots <- struct{}{}:
		return nil
	case <-t.C:
		return busyErr()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *semaphore) release() { <-s.slots }

// byteBudget bounds the request bytes held in memory across requests, so a
// burst of large bodies queues (then gets 429) instead of exhausting memory.
type byteBudget struct {
	mu    sync.Mutex
	free  int64
	total int64
	freed chan struct{} // closed and replaced on every release
	wait  time.Duration
}

func newByteBudget(total int64, wait time.Duration) *byteBudget {
	return &byteBudget{free: total, total: total, freed: make(chan struct{}), wait: wait}
}

// acquire reserves n bytes (clamped to the budget) and returns their release.
func (b *byteBudget) acquire(ctx context.Context, n int64) (func(), error) {
	n = min(max(n, 1), b.total)
	var timeout <-chan time.Time
	for {
		b.mu.Lock()
		if b.free >= n {
			b.free -= n
			b.mu.Unlock()
			var once sync.Once
			return func() { once.Do(func() { b.release(n) }) }, nil
		}
		freed := b.freed
		b.mu.Unlock()
		if timeout == nil {
			if b.wait <= 0 {
				return nil, busyErr()
			}
			t := time.NewTimer(b.wait)
			defer t.Stop()
			timeout = t.C
		}
		select {
		case <-freed:
		case <-timeout:
			return nil, busyErr()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (b *byteBudget) release(n int64) {
	b.mu.Lock()
	b.free += n
	close(b.freed)
	b.freed = make(chan struct{})
	b.mu.Unlock()
}

func busyErr() *httpError {
	return &httpError{GatewayError: core.Errf(429, "gateway_busy", "The gateway is at its concurrency limit; retry shortly."), retryAfter: "1"}
}

// httpError is a GatewayError plus an optional Retry-After header value.
type httpError struct {
	*core.GatewayError
	retryAfter string
}

func (e *httpError) Unwrap() error { return e.GatewayError }

// checkRPM applies the key and app per-minute limits.
func (s *Server) checkRPM(id *store.Identity) error {
	var checks []rpmCheck
	if id.Key.RPMLimit != nil {
		checks = append(checks, rpmCheck{id: "k:" + id.Key.ID, what: "API key", limit: *id.Key.RPMLimit})
	}
	if id.App.RPMLimit != nil {
		checks = append(checks, rpmCheck{id: "a:" + id.App.ID, what: "app", limit: *id.App.RPMLimit})
	}
	if len(checks) == 0 {
		return nil
	}
	ok, wait, what := s.rpm.allow(s.now(), checks...)
	if ok {
		return nil
	}
	return &httpError{
		GatewayError: core.Errf(429, "rate_limit_exceeded", "The %s request-per-minute limit was reached. Retry after %d s.", what, wait),
		retryAfter:   strconv.Itoa(wait),
	}
}

// checkBudgets refuses when this month's spend has reached a key, user or
// app budget.
func (s *Server) checkBudgets(ctx context.Context, id *store.Identity) error {
	type budget struct {
		what  string
		limit *int64
		spent func(store.Spend) int64
	}
	var userID *string
	if id.User != nil {
		userID = &id.User.ID
	}
	keyID := &id.Key.ID
	list := []budget{{what: "app", limit: id.App.MonthlyBudgetMicros, spent: func(sp store.Spend) int64 { return sp.AppMicros }}}
	if id.User != nil {
		list = append(list, budget{what: "user", limit: id.User.MonthlyBudgetMicros, spent: func(sp store.Spend) int64 { return sp.UserMicros }})
	}
	list = append(list, budget{what: "API key", limit: id.Key.MonthlyBudgetMicros, spent: func(sp store.Spend) int64 { return sp.KeyMicros }})
	need := false
	for _, b := range list {
		need = need || b.limit != nil
	}
	if !need {
		return nil
	}
	sp, err := s.st.MonthSpend(ctx, id.App.ID, userID, keyID)
	if err != nil {
		return err
	}
	// Report the narrowest budget first: key, then user, then app.
	for i := len(list) - 1; i >= 0; i-- {
		b := list[i]
		if b.limit != nil && b.spent(sp) >= *b.limit {
			return &httpError{GatewayError: core.Errf(429, "budget_exceeded",
				"The %s monthly budget of %s is used up for this month.", b.what, usd(*b.limit))}
		}
	}
	return nil
}

func usd(micros int64) string { return fmt.Sprintf("$%.2f", float64(micros)/1e6) }
