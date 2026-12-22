package billingsession

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// PollTick is how often the poller looks for due sessions. Tests shorten it.
var PollTick = time.Minute

// Origins are the providers' billing origins.
type Origins struct{ Anthropic, OpenAI string }

func (o Origins) of(provider string) string {
	switch provider {
	case "anthropic":
		return o.Anthropic
	case "openai":
		return o.OpenAI
	}
	return ""
}

// Service imports billing sessions and keeps their balances current. Reads
// of one account never overlap, so a rotated cookie is never lost to a
// concurrent read with the old one.
type Service struct {
	st       *store.Store
	client   *http.Client
	origins  Origins
	interval time.Duration
	log      *slog.Logger

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// New builds a service. client nil uses http.DefaultTransport; interval is
// the time between reads of one session (0 = no polling, reads on demand only).
func New(st *store.Store, client *http.Client, origins Origins, interval time.Duration, log *slog.Logger) *Service {
	if client == nil {
		client = &http.Client{}
	}
	if origins.Anthropic == "" {
		origins.Anthropic = AnthropicOrigin
	}
	if origins.OpenAI == "" {
		origins.OpenAI = OpenAIOrigin
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{st: st, client: client, origins: origins, interval: interval, log: log, locks: map[string]*sync.Mutex{}}
}

func (s *Service) lock(id string) func() {
	s.mu.Lock()
	l := s.locks[id]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[id] = l
	}
	s.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// Import verifies a pasted "Copy as cURL" billing request by reading a
// balance with it, and only then stores the session (replacing any earlier
// one) with that balance. A failed import changes nothing and returns an
// *Error. The pasted text and the session are never logged or returned.
func (s *Service) Import(ctx context.Context, accountID, organization, curl string) (*store.ConsoleConnection, error) {
	a, err := s.st.GetAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	org, err := store.ConsoleOrganization(a.Provider, organization)
	if err != nil {
		return nil, err
	}
	session, err := ParseCurl(curl, a.Provider, org, s.origins.of(a.Provider))
	if err != nil {
		return nil, err
	}
	defer s.lock(accountID)()
	snap, err := Read(ctx, s.client, session, org)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(session)
	if err != nil {
		return nil, err
	}
	if err := s.st.SaveBillingSession(ctx, accountID, org, raw, snap); err != nil {
		return nil, err
	}
	return s.st.ConsoleConnection(ctx, accountID)
}

// Sync reads the account's stored session now. ok is false when the account
// has no session to read with. Read failures are recorded on the connection,
// not returned; the error is for the store only.
func (s *Service) Sync(ctx context.Context, accountID string) (ok bool, err error) {
	defer s.lock(accountID)()
	b, err := s.st.GetBillingSession(ctx, accountID)
	if err != nil || b == nil {
		return false, err
	}
	return true, s.read(ctx, *b)
}

// read reads with b and records the outcome, including rotated cookies.
func (s *Service) read(ctx context.Context, b store.BillingSession) error {
	var session Session
	if err := json.Unmarshal(b.Session, &session); err != nil || session.Provider != b.Provider {
		return s.st.UpdateBillingRead(ctx, b, nil, nil, store.ConsoleNeedsReconnect, CodeInvalidImport)
	}
	var (
		snap    store.ConsoleSnapshot
		readErr error
	)
	// A session stored for another origin (the configured one changed) is
	// not sent anywhere.
	if want := s.origins.of(b.Provider); session.Origin != normalizeOrigin(want) {
		readErr = invalid()
	} else {
		snap, readErr = Read(ctx, s.client, &session, b.OrganizationID)
	}
	raw, err := json.Marshal(session)
	if err != nil {
		return err
	}
	// Record against a context that outlives a shutdown mid-read, so the
	// rotated cookies are not lost.
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if readErr == nil {
		return s.st.UpdateBillingRead(wctx, b, raw, &snap, store.ConsoleConnected, "")
	}
	if ctx.Err() != nil {
		// Shutting down: keep the cookies, but this was no failed read.
		return s.st.UpdateBillingRead(wctx, b, raw, nil, "", "")
	}
	code := ErrorCode(readErr)
	status := store.ConsoleError
	switch code {
	case CodeLoginRequired, CodeOrganizationMismatch, CodeInvalidImport:
		status = store.ConsoleNeedsReconnect
	}
	s.log.Warn("billing session read failed", "account", b.AccountID, "provider", b.Provider, "code", code)
	return s.st.UpdateBillingRead(wctx, b, raw, nil, status, code)
}

// PollOnce reads every due session, one at a time.
func (s *Service) PollOnce(ctx context.Context) error {
	due, err := s.st.DueBillingSessions(ctx, time.Now(), s.interval)
	if err != nil {
		return err
	}
	var errs []error
	for _, b := range due {
		if ctx.Err() != nil {
			break
		}
		unlock := s.lock(b.AccountID)
		// Reload under the lock: an import or Sync may have just replaced it.
		cur, err := s.st.GetBillingSession(ctx, b.AccountID)
		if err == nil && cur != nil && cur.Version == b.Version {
			err = s.read(ctx, *cur)
		}
		unlock()
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Run polls for due sessions every PollTick until ctx ends. It does nothing
// when the interval is 0.
func (s *Service) Run(ctx context.Context) {
	if s.interval <= 0 {
		return
	}
	t := time.NewTicker(PollTick)
	defer t.Stop()
	for {
		if err := s.PollOnce(ctx); err != nil && ctx.Err() == nil {
			s.log.Error("billing session poll", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
