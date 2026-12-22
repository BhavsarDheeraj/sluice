package router

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"

	_ "modernc.org/sqlite"
)

// Concurrent requests share one probe of a passed exhaustion: the others go
// straight to the next account instead of all hitting the dead one.
func TestPassedExhaustionProbedOnce(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "p0", 0, nil)
	e.acct("anthropic", "p1", 1, nil)
	e.st.SetAccountStatus(bg, e.ids["p0"], store.StatusExhausted, "credit", ptr(e.clk.Now().Add(-time.Minute).UnixMilli()), "")
	e.anth.queue("p0", outcome{delay: 100 * time.Millisecond, err: &core.UpstreamError{Kind: core.ErrExhausted, Message: "still out of credit"}})
	const n = 30
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for range n {
		wg.Go(func() {
			s, _, err := e.r.Open(bg, e.route("fast"), &core.Request{})
			if err == nil {
				s.Close()
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	p0 := 0
	for _, k := range e.anth.keys() {
		if k == "p0" {
			p0++
		}
	}
	if p0 != 1 {
		t.Fatalf("p0 called %d times, want one probe", p0)
	}
}

// A request whose account snapshot predates another request marking an
// account exhausted (or disabled) does not try that account again.
func TestStatusSharedWithInFlightRequests(t *testing.T) {
	for _, kind := range []core.ErrorKind{core.ErrExhausted, core.ErrAuth} {
		e := newEnv(t, Options{})
		e.acct("anthropic", "x", 0, nil)
		e.acct("anthropic", "y", 1, nil)
		rt := e.route("fast")
		stale, err := e.r.newRequest(bg, rt, func(core.Target) bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		e.anth.queue("x", outcome{err: &core.UpstreamError{Kind: kind, Message: "dead"}})
		if name, _, err := e.open("fast"); err != nil || name != "y" {
			t.Fatalf("kind %d: served %q %v", kind, name, err)
		}
		c, ok := e.r.next(stale)
		if !ok || c.acct.ID != e.ids["y"] {
			t.Fatalf("kind %d: stale request picked %s", kind, c.acct.Name)
		}
		// An admin reset after the failure wins over the in-memory status.
		e.st.SetAccountStatus(bg, e.ids["x"], store.StatusOK, "", nil, "")
		if name, _, err := e.open("fast"); err != nil || name != "x" {
			t.Fatalf("kind %d: after reset served %q %v", kind, name, err)
		}
	}
}

// A probe whose account secret fails to load must still end the probe, or
// the account is never retried after it recovers.
func TestProbeEndsWhenSecretFailsToLoad(t *testing.T) {
	e := newEnv(t, Options{})
	e.acct("anthropic", "p0", 0, nil)
	e.acct("anthropic", "p1", 1, nil)
	e.st.SetAccountStatus(bg, e.ids["p0"], store.StatusExhausted, "credit", ptr(e.clk.Now().Add(-time.Minute).UnixMilli()), "")
	db, err := sql.Open("sqlite", filepath.Join(e.dir, store.DBFile))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("UPDATE upstream_accounts SET api_key_encrypted = 'corrupt' WHERE id = ?", e.ids["p0"]); err != nil {
		t.Fatal(err)
	}
	if served, _, err := e.open("fast"); err != nil || served != "p1" {
		t.Fatalf("served %q err %v, want p1", served, err)
	}
	key := "p0"
	if _, err := e.st.UpdateAccount(bg, e.ids["p0"], store.AccountInput{APIKey: &key}); err != nil {
		t.Fatal(err)
	}
	// Still a passed exhaustion, so the next request is a probe again.
	e.st.SetAccountStatus(bg, e.ids["p0"], store.StatusExhausted, "credit", ptr(e.clk.Now().Add(-time.Minute).UnixMilli()), "")
	if served, _, err := e.open("fast"); err != nil || served != "p0" {
		t.Fatalf("served %q err %v, want the recovered p0 probed", served, err)
	}
}
