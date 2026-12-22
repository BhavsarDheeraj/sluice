// Package router resolves client models to upstream targets, picks an upstream
// account per target, tracks account health (cooldowns, exhaustion, disabled
// keys, monthly budgets) and fails over between accounts and targets until a
// stream opens.
package router

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

const (
	defaultMaxAttempts = 4
	defaultFirstByte   = 60 * time.Second

	rateLimitDefault = 30 * time.Second
	rateLimitMax     = 10 * time.Minute
	backoffBase      = 5 * time.Second
	backoffMax       = 2 * time.Minute
	modelSkipFor     = 10 * time.Minute
	exhaustedDefault = time.Hour

	// affinityTTL matches Anthropic's prompt cache lifetime: each hit refreshes
	// both, so a busy conversation stays on its account. A prompt cache belongs
	// to one upstream account and cannot move, so routing follows the cache.
	affinityTTL    = 5 * time.Minute
	affinityPruneN = 10000
)

type Options struct {
	MaxAttempts      int           // upstream attempts per request (default 4)
	FirstByteTimeout time.Duration // per attempt, until the upstream first answers (default 60 s)
	Now              func() time.Time
	Log              *slog.Logger
}

// Result says where a request went. On failure it names the last attempt.
type Result struct {
	Target    core.Target
	AccountID string
	Attempts  int
}

type Router struct {
	st        *store.Store
	providers map[string]core.Provider
	opts      Options

	mu    sync.Mutex
	state map[string]*acctState // account id -> in-memory health
	seq   uint64                // orders account snapshots against status changes; under mu
	// affinity maps a prompt prefix (per app, model) to the account that last
	// served it, so the next request reuses that account's prompt cache.
	// convos does the same for one conversation.
	affinity map[string]affinityEntry
	convos   map[string]affinityEntry
}

type affinityEntry struct {
	acct  string
	until time.Time
}

type acctState struct {
	cooldownUntil time.Time
	streak        int // consecutive ErrUnavailable
	lastUsed      time.Time
	rl            core.RateLimit
	rlAt          time.Time
	modelSkip     map[string]time.Time // upstream model -> until
	errors        map[core.ErrorKind]int
	successes     int
	lastErr       string
	lastErrAt     time.Time

	// status is an exhausted/disabled status this process persisted after
	// statusSeq. It overrides account snapshots taken before it, so requests
	// already failing over don't retry the account; later snapshots (which
	// include admin resets) win.
	status      string
	statusUntil *int64
	statusSeq   uint64
	probing     bool // a request is probing this account's passed exhaustion
}

func New(st *store.Store, providers map[string]core.Provider, opts Options) *Router {
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = defaultMaxAttempts
	}
	if opts.FirstByteTimeout <= 0 {
		opts.FirstByteTimeout = defaultFirstByte
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = slog.New(slog.DiscardHandler)
	}
	return &Router{st: st, providers: providers, opts: opts, state: map[string]*acctState{},
		affinity: map[string]affinityEntry{}, convos: map[string]affinityEntry{}}
}

func (r *Router) now() time.Time { return r.opts.Now() }

// stateLocked returns the account's state, creating it. r.mu must be held.
func (r *Router) stateLocked(id string) *acctState {
	s := r.state[id]
	if s == nil {
		s = &acctState{modelSkip: map[string]time.Time{}, errors: map[core.ErrorKind]int{}}
		r.state[id] = s
	}
	return s
}

// ---------- public entry points ----------

// Open opens a chat stream on the first target/account that accepts it. The
// returned stream outlives ctx only as far as ctx itself does; Close it.
func (r *Router) Open(ctx context.Context, route Route, req *core.Request) (core.Stream, Result, error) {
	if route.Kind != KindChat {
		return nil, Result{}, wrongKind(route, KindChat)
	}
	var out core.Stream
	usable := func(t core.Target) bool { return r.providers[t.Provider] != nil }
	res, err := r.run(ctx, route, cacheAffinity(req), usable, func(ctx context.Context, t core.Target, acct core.Account) error {
		s, err := r.openAttempt(ctx, r.providers[t.Provider], acct, t.Model, req)
		if err != nil {
			return err
		}
		r.noteRateLimit(acct.ID, s.RateLimit())
		out = s
		return nil
	})
	return out, res, err
}

// Embed forwards an embeddings body, rewriting "model" to each target's
// upstream model. FirstByteTimeout bounds each whole attempt.
func (r *Router) Embed(ctx context.Context, route Route, body []byte) ([]byte, core.Usage, Result, error) {
	if route.Kind != KindEmbedding {
		return nil, core.Usage{}, Result{}, wrongKind(route, KindEmbedding)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return nil, core.Usage{}, Result{}, core.Errf(400, "invalid_json", "The request body must be a JSON object.")
	}
	var out []byte
	var usage core.Usage
	usable := func(t core.Target) bool { _, ok := r.providers[t.Provider].(core.Embedder); return ok }
	res, err := r.run(ctx, route, affinityKeys{}, usable, func(ctx context.Context, t core.Target, acct core.Account) error {
		fields["model"], _ = json.Marshal(t.Model)
		b, _ := json.Marshal(fields)
		actx, cancel := context.WithTimeout(ctx, r.opts.FirstByteTimeout)
		defer cancel()
		resp, u, err := r.providers[t.Provider].(core.Embedder).Embed(actx, acct, b)
		if err != nil && ctx.Err() == nil && errors.Is(actx.Err(), context.DeadlineExceeded) {
			return r.timeoutErr()
		}
		if err == nil {
			out, usage = resp, u
		}
		return err
	})
	return out, usage, res, err
}

// openAttempt bounds Open by FirstByteTimeout without bounding the stream: the
// adapter's HTTP request lives on actx, so actx is cancelled only by the timer
// or by the returned stream's Close. The timer covers the time until the
// upstream's first sign of life (headers or any event, pings included), not
// until its first content: a model may think for minutes before writing.
func (r *Router) openAttempt(ctx context.Context, p core.Provider, acct core.Account, model string, req *core.Request) (core.Stream, error) {
	const waiting, alive, timedOut = 0, 1, 2
	var state atomic.Int32
	actx, cancel := context.WithCancel(ctx)
	timer := time.AfterFunc(r.opts.FirstByteTimeout, func() {
		if state.CompareAndSwap(waiting, timedOut) {
			cancel()
		}
	})
	defer timer.Stop()
	actx = core.WithProgress(actx, func() { state.CompareAndSwap(waiting, alive) })
	s, err := p.Open(actx, acct, model, req)
	if !state.CompareAndSwap(waiting, alive) && state.Load() == timedOut {
		if s != nil {
			s.Close()
		}
		cancel()
		return nil, r.timeoutErr()
	}
	if err != nil {
		cancel()
		return nil, err
	}
	return &stream{Stream: s, cancel: cancel}, nil
}

func (r *Router) timeoutErr() *core.UpstreamError {
	return &core.UpstreamError{Kind: core.ErrUnavailable, Type: "api_error", Code: "upstream_timeout",
		Message: fmt.Sprintf("The upstream did not respond within %s.", r.opts.FirstByteTimeout)}
}

type stream struct {
	core.Stream
	cancel context.CancelFunc
}

func (s *stream) PartialUsage() *core.Usage {
	if p, ok := s.Stream.(core.PartialUsager); ok {
		return p.PartialUsage()
	}
	return nil
}

func (s *stream) Close() error {
	err := s.Stream.Close()
	s.cancel()
	return err
}

// ---------- failover loop ----------

type tryKey struct {
	acct   string
	target int
}

// request is the per-request failover state.
type request struct {
	route    Route
	seq      uint64 // taken before the account snapshot
	accts    []store.Account
	over     map[string]bool // at monthly budget
	dead     map[string]bool // exhausted/disabled during this request
	tried    map[tryKey]bool
	skip     []bool       // target unusable or ErrUnsupported
	fallback bool         // the all-cooldown bypass was used
	affinity affinityKeys // prompt fingerprints; zero for no cache affinity

	failures, rateLimits int
	lastErr              *core.UpstreamError
}

type candidate struct {
	acct     store.Account
	target   int
	cooldown time.Time // zero if not cooling down
	tokens   int
	lastUsed time.Time
	probe    bool // retrying a passed exhaustion
}

type attemptFunc func(ctx context.Context, t core.Target, acct core.Account) error

func (r *Router) run(ctx context.Context, route Route, affinity affinityKeys, usable func(core.Target) bool, try attemptFunc) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	rq, err := r.newRequest(ctx, route, usable)
	if err != nil {
		return Result{}, err
	}
	rq.affinity = affinity
	var res Result
	for res.Attempts < r.opts.MaxAttempts {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		c, ok := r.next(rq)
		if !ok {
			break
		}
		t := route.Targets[c.target]
		endProbe := func() {
			if c.probe {
				r.mu.Lock()
				r.stateLocked(c.acct.ID).probing = false
				r.mu.Unlock()
			}
		}
		secret, err := r.st.GetAccountSecret(ctx, c.acct.ID)
		if err != nil {
			endProbe()
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			r.opts.Log.Error("router: load account", "account", c.acct.ID, "err", err)
			rq.dead[c.acct.ID] = true
			continue
		}
		res = Result{Target: t, AccountID: c.acct.ID, Attempts: res.Attempts + 1}
		err = try(ctx, t, secret)
		if err == nil {
			r.succeeded(ctx, c.acct)
			r.remember(rq, c)
			endProbe()
			return res, nil
		}
		if ctx.Err() != nil {
			endProbe()
			return res, ctx.Err() // client gone or overall deadline: not the account's fault
		}
		ue := asUpstream(err)
		msg := ue.Message
		if len(msg) > 300 {
			msg = msg[:300]
		}
		r.opts.Log.Warn("router: upstream attempt failed", "request_id", core.RequestID(ctx), "route", route.Alias, "target", t.String(),
			"account", c.acct.ID, "attempt", res.Attempts, "kind", int(ue.Kind), "status", ue.Status, "code", ue.Code, "message", msg)
		if ue.Kind == core.ErrClient {
			endProbe()
			return res, ue
		}
		// The probe ends only once the outcome is recorded, so no other
		// request sees the old passed exhaustion and probes the account again.
		r.failed(ctx, rq, c, t, ue)
		endProbe()
	}
	return res, r.finalErr(rq)
}

func (r *Router) newRequest(ctx context.Context, route Route, usable func(core.Target) bool) (*request, error) {
	r.mu.Lock()
	r.seq++
	seq := r.seq
	r.mu.Unlock()
	all, err := r.st.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	rq := &request{route: route, seq: seq, over: map[string]bool{}, dead: map[string]bool{}, tried: map[tryKey]bool{},
		skip: make([]bool, len(route.Targets))}
	providers := map[string]bool{}
	for i, t := range route.Targets {
		rq.skip[i] = !usable(t)
		providers[t.Provider] = true
	}
	for _, a := range all {
		if !providers[a.Provider] {
			continue
		}
		rq.accts = append(rq.accts, a)
		if a.MonthlyBudgetMicros != nil {
			spent, err := r.st.AccountMonthSpend(ctx, a.ID)
			if err != nil {
				r.opts.Log.Error("router: account spend", "account", a.ID, "err", err)
			} else if spent >= *a.MonthlyBudgetMicros {
				rq.over[a.ID] = true
			}
		}
	}
	return rq, nil
}

// next picks the best untried account: healthy candidates first, in target
// order; if none is healthy, the account whose cooldown ends soonest, once
// per request. A later target is considered only when no account of an
// earlier target can still serve: rate limits, outages and failed attempts
// keep the request on the earlier target, so OpenAI is used only after every
// Anthropic account is exhausted, disabled, over budget or lacks the model.
func (r *Router) next(rq *request) (candidate, bool) {
	now := r.now()
	nowMS := now.UnixMilli()
	r.mu.Lock()
	defer r.mu.Unlock()
	var cooling []candidate
	for ti, t := range rq.route.Targets {
		if rq.skip[ti] {
			continue
		}
		var healthy []candidate
		alive := false
		for _, a := range rq.accts {
			if a.Provider != t.Provider || !a.Enabled || !a.HasKey || rq.over[a.ID] || rq.dead[a.ID] {
				continue
			}
			s := r.stateLocked(a.ID)
			status, until := a.Status, a.StatusUntil
			if s.status != "" && s.statusSeq > rq.seq {
				status, until = s.status, s.statusUntil
			}
			probe := false
			switch {
			case status == store.StatusOK:
			case status == store.StatusExhausted && until != nil && *until <= nowMS:
				if s.probing {
					alive = true // another request is finding out whether it recovered
					continue
				}
				probe = true // one request at a time finds out whether it recovered
			default:
				continue
			}
			if until, ok := s.modelSkip[t.Model]; ok {
				if now.Before(until) {
					continue
				}
				delete(s.modelSkip, t.Model)
			}
			alive = true
			if rq.tried[tryKey{a.ID, ti}] {
				continue
			}
			c := candidate{acct: a, target: ti, tokens: math.MaxInt, lastUsed: s.lastUsed, probe: probe}
			if c.lastUsed.IsZero() && a.LastUsedAt != nil {
				c.lastUsed = time.UnixMilli(*a.LastUsedAt)
			}
			if s.rl != (core.RateLimit{}) && s.rl.TokensRemaining >= 0 && (s.rl.Reset.IsZero() || now.Before(s.rl.Reset)) {
				c.tokens = s.rl.TokensRemaining
			}
			if now.Before(s.cooldownUntil) {
				c.cooldown = s.cooldownUntil
				cooling = append(cooling, c)
				continue
			}
			healthy = append(healthy, c)
		}
		if len(healthy) > 0 {
			slices.SortStableFunc(healthy, func(x, y candidate) int {
				return cmp.Or(cmp.Compare(x.acct.Priority, y.acct.Priority), cmp.Compare(y.tokens, x.tokens),
					x.lastUsed.Compare(y.lastUsed))
			})
			return r.pickLocked(rq, r.preferCachedLocked(rq, t, healthy, now), now), true
		}
		if alive && rq.route.Targets[ti].Provider != nextProvider(rq, ti) {
			break // this provider can still serve once it recovers: do not fall over
		}
	}
	if rq.fallback || len(cooling) == 0 {
		return candidate{}, false
	}
	rq.fallback = true
	best := slices.MinFunc(cooling, func(x, y candidate) int {
		return cmp.Or(x.cooldown.Compare(y.cooldown), cmp.Compare(x.target, y.target), cmp.Compare(x.acct.Priority, y.acct.Priority))
	})
	return r.pickLocked(rq, best, now), true
}

// nextProvider is the provider of the next usable target after ti, or "".
// Moving to another model of the same provider is not a provider switch.
func nextProvider(rq *request, ti int) string {
	for i := ti + 1; i < len(rq.route.Targets); i++ {
		if !rq.skip[i] {
			return rq.route.Targets[i].Provider
		}
	}
	return ""
}

func (r *Router) pickLocked(rq *request, c candidate, now time.Time) candidate {
	rq.tried[tryKey{c.acct.ID, c.target}] = true
	s := r.stateLocked(c.acct.ID)
	s.lastUsed = now
	s.probing = s.probing || c.probe
	return c
}

func (r *Router) succeeded(ctx context.Context, a store.Account) {
	r.mu.Lock()
	s := r.stateLocked(a.ID)
	s.streak = 0
	s.successes++
	recovered := a.Status != store.StatusOK || s.status != ""
	s.status, s.statusUntil = "", nil
	r.mu.Unlock()
	ctx = context.WithoutCancel(ctx)
	if recovered { // a passed exhaustion that worked again
		if err := r.st.SetAccountStatus(ctx, a.ID, store.StatusOK, "", nil, ""); err != nil {
			r.opts.Log.Error("router: reset account status", "account", a.ID, "err", err)
		}
	}
	if err := r.st.TouchAccount(ctx, a.ID); err != nil {
		r.opts.Log.Error("router: touch account", "account", a.ID, "err", err)
	}
}

func (r *Router) failed(ctx context.Context, rq *request, c candidate, t core.Target, ue *core.UpstreamError) {
	now := r.now()
	rq.failures++
	rq.lastErr = ue
	if ue.Kind == core.ErrRateLimit {
		rq.rateLimits++
	}
	r.mu.Lock()
	s := r.stateLocked(c.acct.ID)
	s.errors[ue.Kind]++
	s.lastErr, s.lastErrAt = ue.Error(), now
	switch ue.Kind {
	case core.ErrRateLimit:
		d := ue.RetryAfter
		if d <= 0 {
			d = rateLimitDefault
		}
		s.coolUntil(now.Add(min(d, rateLimitMax)))
	case core.ErrUnavailable:
		s.streak++
		d := backoffBase
		for i := 1; i < s.streak && d < backoffMax; i++ {
			d *= 2
		}
		s.coolUntil(now.Add(min(d, backoffMax)))
	case core.ErrModel:
		s.modelSkip[t.Model] = now.Add(modelSkipFor)
	case core.ErrUnsupported:
		rq.skip[c.target] = true
	}
	r.mu.Unlock()

	var status string
	var until *int64
	switch ue.Kind {
	case core.ErrExhausted:
		status = store.StatusExhausted
		u := exhaustedUntil(ue, now).UnixMilli()
		until = &u
	case core.ErrAuth:
		status = store.StatusDisabled
	default:
		return
	}
	rq.dead[c.acct.ID] = true
	rq.fallback = false // a used-up account may open the next provider
	reason := ue.Message
	if reason == "" {
		reason = ue.Code
	}
	r.opts.Log.Warn("router: account marked "+status, "account", c.acct.ID, "code", ue.Code, "until", until)
	if err := r.st.SetAccountStatus(context.WithoutCancel(ctx), c.acct.ID, status, reason, until, ue.Error()); err != nil {
		r.opts.Log.Error("router: persist account status", "account", c.acct.ID, "err", err)
	}
	// The provider says the prepaid balance is empty: whatever credit the
	// portal shows for this account is now 0.
	if ue.Kind == core.ErrExhausted && ue.OutOfCredit {
		if err := r.st.MarkAccountOutOfCredit(context.WithoutCancel(ctx), c.acct.ID); err != nil {
			r.opts.Log.Error("router: record out of credit", "account", c.acct.ID, "err", err)
		}
	}
	r.mu.Lock()
	r.seq++
	s = r.stateLocked(c.acct.ID)
	s.status, s.statusUntil, s.statusSeq = status, until, r.seq
	r.mu.Unlock()
}

func (s *acctState) coolUntil(t time.Time) {
	if t.After(s.cooldownUntil) {
		s.cooldownUntil = t
	}
}

// exhaustedUntil is the adapter's Until when it is in the future, else the
// 1st of next month for spend caps and +1 h otherwise.
func exhaustedUntil(ue *core.UpstreamError, now time.Time) time.Time {
	if ue.Until.After(now) {
		return ue.Until
	}
	c := strings.ToLower(ue.Code)
	if strings.Contains(c, "spend_limit") || strings.Contains(c, "billing_hard_limit") || strings.Contains(c, "usage_limit") {
		u := now.UTC()
		return time.Date(u.Year(), u.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	}
	return now.Add(exhaustedDefault)
}

func asUpstream(err error) *core.UpstreamError {
	var ue *core.UpstreamError
	if errors.As(err, &ue) {
		return ue
	}
	return &core.UpstreamError{Kind: core.ErrUnavailable, Type: "api_error", Code: "upstream_error", Message: "The upstream request failed."}
}

// finalErr builds the error once failover gives up (ErrClient returns earlier).
func (r *Router) finalErr(rq *request) error {
	if rq.failures > 0 && rq.failures == rq.rateLimits {
		now := r.now()
		var earliest time.Time
		r.mu.Lock()
		for _, a := range rq.accts {
			if s := r.state[a.ID]; s != nil && s.cooldownUntil.After(now) && (earliest.IsZero() || s.cooldownUntil.Before(earliest)) {
				earliest = s.cooldownUntil
			}
		}
		r.mu.Unlock()
		wait := time.Second
		if d := earliest.Sub(now); !earliest.IsZero() && d > wait {
			wait = (d + time.Second - 1).Truncate(time.Second) // round up
		}
		return &core.UpstreamError{Kind: core.ErrRateLimit, Status: 429, Type: "rate_limit_error", Code: "upstream_rate_limited",
			Message:    fmt.Sprintf("Every upstream account for `%s` is rate limited. Retry after %d s.", rq.route.Alias, int(wait/time.Second)),
			RetryAfter: wait}
	}
	msg := fmt.Sprintf("No upstream account is available for `%s` right now.", rq.route.Alias)
	if rq.lastErr != nil && rq.lastErr.Code != "" {
		msg += fmt.Sprintf(" Last upstream error: %s.", rq.lastErr.Code)
	}
	return core.Errf(503, "no_upstream_available", "%s", msg)
}

func (r *Router) noteRateLimit(id string, rl core.RateLimit) {
	if rl == (core.RateLimit{}) {
		return
	}
	r.mu.Lock()
	s := r.stateLocked(id)
	s.rl, s.rlAt = rl, r.now()
	r.mu.Unlock()
}

// ---------- portal ----------

// AccountHealth is an account's persisted status merged with the router's
// in-memory state. Times are ms epoch.
type AccountHealth struct {
	ID            string           `json:"id"`
	Provider      string           `json:"provider"`
	Status        string           `json:"status"` // ok | cooldown | exhausted | disabled
	StatusUntil   *int64           `json:"status_until"`
	CooldownUntil *int64           `json:"cooldown_until"`
	FailureStreak int              `json:"failure_streak"`
	Successes     int              `json:"successes"`
	Errors        map[string]int   `json:"errors"` // by kind: client, rate_limit, exhausted, auth, unavailable, model, unsupported
	LastError     string           `json:"last_error,omitempty"`
	LastErrorAt   *int64           `json:"last_error_at"`
	ModelSkips    map[string]int64 `json:"model_skips,omitempty"` // upstream model -> until
	RateLimit     *RateLimitHint   `json:"rate_limit"`
}

type RateLimitHint struct {
	RequestsRemaining int    `json:"requests_remaining"` // -1 unknown
	TokensRemaining   int    `json:"tokens_remaining"`   // -1 unknown
	Reset             *int64 `json:"reset"`
	SeenAt            int64  `json:"seen_at"`
}

var kindNames = map[core.ErrorKind]string{
	core.ErrClient: "client", core.ErrRateLimit: "rate_limit", core.ErrExhausted: "exhausted", core.ErrAuth: "auth",
	core.ErrUnavailable: "unavailable", core.ErrModel: "model", core.ErrUnsupported: "unsupported",
}

// Health lists every account with its effective status.
func (r *Router) Health() []AccountHealth {
	accts, err := r.st.ListAccounts(context.Background())
	if err != nil {
		r.opts.Log.Error("router: health", "err", err)
		return nil
	}
	now := r.now()
	ms := func(t time.Time) *int64 {
		if t.IsZero() {
			return nil
		}
		v := t.UnixMilli()
		return &v
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]AccountHealth, 0, len(accts))
	for _, a := range accts {
		h := AccountHealth{ID: a.ID, Provider: a.Provider, Status: a.Status, StatusUntil: a.StatusUntil, Errors: map[string]int{}}
		if s := r.state[a.ID]; s != nil {
			if now.Before(s.cooldownUntil) {
				h.CooldownUntil = ms(s.cooldownUntil)
				if h.Status == store.StatusOK {
					h.Status = "cooldown"
				}
			}
			h.FailureStreak, h.Successes, h.LastError, h.LastErrorAt = s.streak, s.successes, s.lastErr, ms(s.lastErrAt)
			for k, n := range s.errors {
				h.Errors[kindNames[k]] = n
			}
			for m, until := range s.modelSkip {
				if now.Before(until) {
					if h.ModelSkips == nil {
						h.ModelSkips = map[string]int64{}
					}
					h.ModelSkips[m] = until.UnixMilli()
				}
			}
			if !s.rlAt.IsZero() {
				h.RateLimit = &RateLimitHint{RequestsRemaining: s.rl.RequestsRemaining, TokensRemaining: s.rl.TokensRemaining,
					Reset: ms(s.rl.Reset), SeenAt: s.rlAt.UnixMilli()}
			}
		}
		out = append(out, h)
	}
	return out
}

// ResetAccount clears the account's in-memory cooldown, streak, model skips
// and hints, and resets a persisted exhausted/disabled status to ok.
func (r *Router) ResetAccount(id string) {
	r.mu.Lock()
	delete(r.state, id)
	r.mu.Unlock()
	if err := r.st.SetAccountStatus(context.Background(), id, store.StatusOK, "", nil, ""); err != nil {
		r.opts.Log.Error("router: reset account", "account", id, "err", err)
	}
}

// affinityKeys fingerprint what a provider's prompt cache is keyed on. A cache
// lives in one upstream account, so requests that share a fingerprint should
// share an account.
type affinityKeys struct {
	// prefix covers the app-scoped cache key, the tools and the leading system
	// messages: what every conversation of an app has in common.
	prefix string
	// convo adds the first turn, which identifies one conversation: clients
	// resend the history, so every later request starts with the same turn.
	convo string
}

func cacheAffinity(req *core.Request) affinityKeys {
	if req == nil || req.PromptCacheKey == "" {
		return affinityKeys{} // the api layer always sets it; internal callers opt out
	}
	h := sha256.New()
	h.Write([]byte(req.PromptCacheKey))
	for _, t := range req.Tools {
		fmt.Fprintf(h, "\x00t%s\x00%s\x00", t.Name, t.Description)
		h.Write(t.Parameters)
	}
	first := 0
	for ; first < len(req.Messages); first++ {
		m := req.Messages[first]
		if m.Role != "system" && m.Role != "developer" {
			break
		}
		for _, p := range m.Parts {
			fmt.Fprintf(h, "\x00s%s", p.Text)
		}
	}
	k := affinityKeys{prefix: hex.EncodeToString(h.Sum(nil)[:16])}
	if first < len(req.Messages) {
		m := req.Messages[first]
		fmt.Fprintf(h, "\x00m%s", m.Role)
		for _, p := range m.Parts {
			fmt.Fprintf(h, "\x00p%s", p.Text)
			if p.Image != nil {
				fmt.Fprintf(h, "\x00i%s\x00%d", p.Image.URL, len(p.Image.Data))
			}
		}
		k.convo = hex.EncodeToString(h.Sum(nil)[:16])
	}
	return k
}

func affinityKey(fingerprint string, t core.Target) string {
	return fingerprint + "|" + t.Provider + "|" + t.Model
}

// warmLocked returns the account that last served the fingerprint on t, while
// its prompt cache can still be alive. r.mu must be held.
func warmLocked(m map[string]affinityEntry, fingerprint string, t core.Target, now time.Time) (string, bool) {
	if fingerprint == "" {
		return "", false
	}
	e, ok := m[affinityKey(fingerprint, t)]
	return e.acct, ok && now.Before(e.until)
}

// preferCachedLocked picks the healthy account whose prompt cache is warm for
// this request, else healthy[0]. healthy is sorted. r.mu must be held.
//
// A running conversation stays on the account that holds its cache even when
// a better-priority account is healthy again: going back would write the whole
// history to a cold cache a second time. It ends there; the next conversation
// follows priority. The shared prefix alone is small and is written once per
// account, so it only decides between accounts of the best priority.
func (r *Router) preferCachedLocked(rq *request, t core.Target, healthy []candidate, now time.Time) candidate {
	if id, ok := warmLocked(r.convos, rq.affinity.convo, t, now); ok {
		for _, c := range healthy {
			if c.acct.ID == id {
				return c
			}
		}
	}
	if id, ok := warmLocked(r.affinity, rq.affinity.prefix, t, now); ok {
		for _, c := range healthy {
			if c.acct.Priority != healthy[0].acct.Priority {
				break
			}
			if c.acct.ID == id {
				return c
			}
		}
	}
	return healthy[0]
}

// remember records the account that served rq so the next request with the
// same prefix, or of the same conversation, goes back to its warm cache.
func (r *Router) remember(rq *request, c candidate) {
	if rq.affinity.prefix == "" {
		return
	}
	now := r.now()
	e := affinityEntry{acct: c.acct.ID, until: now.Add(affinityTTL)}
	t := rq.route.Targets[c.target]
	r.mu.Lock()
	defer r.mu.Unlock()
	putAffinity(r.affinity, affinityKey(rq.affinity.prefix, t), e, now)
	if rq.affinity.convo != "" {
		putAffinity(r.convos, affinityKey(rq.affinity.convo, t), e, now)
	}
}

// putAffinity stores e, keeping m under affinityPruneN entries: expired ones
// go first, then (all still warm) a tenth of the rest.
func putAffinity(m map[string]affinityEntry, key string, e affinityEntry, now time.Time) {
	if _, ok := m[key]; !ok && len(m) >= affinityPruneN {
		for k, old := range m {
			if !now.Before(old.until) {
				delete(m, k)
			}
		}
		for k := range m {
			if len(m) <= affinityPruneN*9/10 {
				break
			}
			delete(m, k)
		}
	}
	m[key] = e
}
