package billingsession

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
	"github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

type svcEnv struct {
	f      *testupstream.Server
	st     *store.Store
	svc    *Service
	an, oa string // account ids
}

func newSvcEnv(t *testing.T) *svcEnv {
	t.Helper()
	f := fakeConsole(t)
	st, err := store.Open(t.TempDir(), "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &svcEnv{f: f, st: st, svc: New(st, nil, Origins{Anthropic: f.URL(), OpenAI: f.URL()}, 15*time.Minute, nil)}
	for _, p := range []string{"anthropic", "openai"} {
		name, key := p, "sk-"+p+"-fake"
		a, err := st.CreateAccount(t.Context(), store.AccountInput{Provider: &p, Name: &name, APIKey: &key})
		if err != nil {
			t.Fatal(err)
		}
		if p == "anthropic" {
			e.an = a.ID
		} else {
			e.oa = a.ID
		}
	}
	return e
}

func (e *svcEnv) conn(t *testing.T, id string) *store.ConsoleConnection {
	t.Helper()
	c, err := e.st.ConsoleConnection(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (e *svcEnv) remaining(t *testing.T, id string) int64 {
	t.Helper()
	a, _ := e.st.GetAccount(t.Context(), id)
	c, err := e.st.AccountCredit(t.Context(), a)
	if err != nil || c == nil || c.Basis != store.CreditBasisConsole {
		t.Fatalf("credit = %+v %v", c, err)
	}
	return c.RemainingMicros
}

func TestImportVerifiesBeforeSaving(t *testing.T) {
	e := newSvcEnv(t)
	e.f.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: org, Session: "sk-ant-sid-fake-good", BalanceUSD: 204.99, Rotate: true})
	ctx := t.Context()
	good := curl(e.f.URL()+"/settings/billing", "cookie: sessionKey=sk-ant-sid-fake-good")
	for _, tc := range []struct {
		org, curl, code string
	}{
		{org, curl(e.f.URL()+"/settings/billing", "cookie: sessionKey=sk-ant-sid-fake-expired"), CodeLoginRequired},
		{org, "<!DOCTYPE html><html><body>Billing</body></html>", CodeInvalidImport},
		{org, curl("https://platform.claude.com/settings/billing", "cookie: sessionKey=x"), CodeInvalidImport},
		{"99999999-2222-4333-8444-555555555555", good, CodeOrganizationMismatch},
	} {
		_, err := e.svc.Import(ctx, e.an, tc.org, tc.curl)
		wantCode(t, err, tc.code)
	}
	if _, err := e.svc.Import(ctx, e.an, oaOrg, good); err == nil || strings.Contains(err.Error(), "sk-ant") {
		t.Fatalf("OpenAI org for an Anthropic account: %v", err)
	}
	if _, err := e.svc.Import(ctx, "acct_nope", org, good); err == nil {
		t.Fatal("unknown account accepted")
	}
	if e.conn(t, e.an) != nil {
		t.Fatal("a failed import created a connection")
	}
	// The mismatched read rotated the pasted cookie; sign in afresh.
	e.f.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: org, Session: "sk-ant-sid-fake-good", BalanceUSD: 204.99, Rotate: true})
	c, err := e.svc.Import(ctx, e.an, strings.ToUpper(org), good)
	if err != nil || c.Status != "connected" || !c.HasSession || c.OrganizationID != org || c.Snapshot == nil {
		t.Fatalf("import: %+v %v", c, err)
	}
	if got := e.remaining(t, e.an); got != 204_990_000 {
		t.Fatalf("remaining = %d", got)
	}
	// A failed re-import keeps the working connection.
	_, err = e.svc.Import(ctx, e.an, org, curl(e.f.URL()+"/settings/billing", "cookie: sessionKey=bad"))
	wantCode(t, err, CodeLoginRequired)
	if c := e.conn(t, e.an); c.Status != "connected" || !c.HasSession {
		t.Fatalf("failed re-import replaced the session: %+v", c)
	}
	// The stored session is the rotated one, and only session parts are kept.
	b, _ := e.st.GetBillingSession(ctx, e.an)
	if !strings.Contains(string(b.Session), e.f.CurrentSession("anthropic")) || strings.Contains(string(b.Session), "settings/billing") {
		t.Fatalf("stored session = %s", b.Session)
	}
}

func TestSyncAndPollingKeepRotatedCookies(t *testing.T) {
	e := newSvcEnv(t)
	ctx := t.Context()
	e.f.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: org, Session: "sk-ant-sid-fake-good", BalanceUSD: 50, Rotate: true})
	e.f.SetBillingSession("openai", &testupstream.BillingSession{Organization: oaOrg, Session: "sess-fake-openai-token", BalanceUSD: 12.5})
	if _, err := e.svc.Import(ctx, e.an, org, curl(e.f.URL()+"/settings/billing", "cookie: sessionKey=sk-ant-sid-fake-good")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Import(ctx, e.oa, oaOrg, curl(e.f.URL()+"/dashboard/billing/credit_grants", "authorization: Bearer sess-fake-openai-token")); err != nil {
		t.Fatal(err)
	}
	// Sync now: concurrent reads of one account are serialized, so each
	// uses the cookie the previous one was handed.
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if ok, err := e.svc.Sync(ctx, e.an); !ok || err != nil {
				t.Errorf("sync: %v %v", ok, err)
			}
		})
	}
	wg.Wait()
	if c := e.conn(t, e.an); c.Status != "connected" || c.ErrorCode != "" {
		t.Fatalf("after syncs: %+v", c)
	}
	// Nothing is due right after a read; a requested read is.
	if err := e.svc.PollOnce(ctx); err != nil || len(e.f.Requests("openai")) != 1 {
		t.Fatalf("poll: %v, %d openai reads", err, len(e.f.Requests("openai")))
	}
	e.f.SetBillingSession("openai", &testupstream.BillingSession{Organization: oaOrg, Session: "sess-fake-openai-token", BalanceUSD: 7.25})
	if err := e.st.RequestBillingRead(ctx, e.oa); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.PollOnce(ctx); err != nil || e.remaining(t, e.oa) != 7_250_000 {
		t.Fatalf("requested poll: %v", err)
	}
	// Due sessions are read by the poller with the latest cookies.
	poller := New(e.st, nil, Origins{Anthropic: e.f.URL(), OpenAI: e.f.URL()}, time.Nanosecond, nil)
	if err := poller.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if c := e.conn(t, e.an); c.Status != "connected" {
		t.Fatalf("poll with rotated cookie: %+v", c)
	}

	// A bot challenge is an error: the session stays and polling continues.
	e.f.SetBillingSession("openai", &testupstream.BillingSession{Organization: oaOrg, Session: "sess-fake-openai-token", BalanceUSD: 1, Challenge: true})
	if ok, err := e.svc.Sync(ctx, e.oa); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if c := e.conn(t, e.oa); c.Status != "error" || c.ErrorCode != "blocked" || !c.HasSession || e.remaining(t, e.oa) != 7_250_000 {
		t.Fatalf("blocked: %+v", c)
	}
	// The provider's out-of-credit refusal zeroes the balance until the next
	// good read.
	if err := e.st.MarkAccountOutOfCredit(ctx, e.oa); err != nil {
		t.Fatal(err)
	}
	if e.remaining(t, e.oa) != 0 {
		t.Fatal("exhaustion ignored")
	}
	e.f.SetBillingSession("openai", &testupstream.BillingSession{Organization: oaOrg, Session: "sess-fake-openai-token", BalanceUSD: 3})
	if err := poller.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if c := e.conn(t, e.oa); c.Status != "connected" || c.ExhaustedAt != nil || e.remaining(t, e.oa) != 3_000_000 {
		t.Fatalf("recovered: %+v", c)
	}

	// Signed out elsewhere: reconnect needed, session dropped, balance kept,
	// and no more reads until a new import.
	e.f.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: org, Session: "sk-ant-sid-fake-elsewhere", BalanceUSD: 1})
	if err := poller.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	c := e.conn(t, e.an)
	if c.Status != "needs_reconnect" || c.ErrorCode != "login_required" || c.HasSession || e.remaining(t, e.an) != 50_000_000 {
		t.Fatalf("signed out: %+v", c)
	}
	n := len(e.f.Requests("anthropic"))
	if ok, err := e.svc.Sync(ctx, e.an); ok || err != nil {
		t.Fatalf("sync without a session: %v %v", ok, err)
	}
	if err := poller.PollOnce(ctx); err != nil || len(e.f.Requests("anthropic")) != n {
		t.Fatalf("a signed-out session was read again: %v", err)
	}
}

// A session stored for one origin is never sent to another (the configured
// origin changed).
func TestStoredSessionStaysOnItsOrigin(t *testing.T) {
	e := newSvcEnv(t)
	e.f.SetBillingSession("openai", &testupstream.BillingSession{Organization: oaOrg, Session: "sess-fake-openai-token", BalanceUSD: 1})
	if _, err := e.svc.Import(t.Context(), e.oa, oaOrg, curl(e.f.URL()+"/dashboard/billing/credit_grants", "authorization: Bearer sess-fake-openai-token")); err != nil {
		t.Fatal(err)
	}
	other := fakeConsole(t)
	svc := New(e.st, nil, Origins{Anthropic: other.URL(), OpenAI: other.URL()}, time.Minute, nil)
	if ok, err := svc.Sync(t.Context(), e.oa); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if len(other.Requests("")) != 0 {
		t.Fatal("session sent to another origin")
	}
	if c := e.conn(t, e.oa); c.Status != "needs_reconnect" || c.ErrorCode != "invalid_import" {
		t.Fatalf("connection: %+v", c)
	}
}

func TestRunStopsWithContext(t *testing.T) {
	e := newSvcEnv(t)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { e.svc.Run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run ignored cancellation")
	}
	// Interval 0 means no polling.
	New(e.st, nil, Origins{}, 0, nil).Run(t.Context())
}
