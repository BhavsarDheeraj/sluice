package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const consoleOrg = "11111111-2222-4333-8444-555555555555"

// fakeSession is a synthetic billing session; the store treats it as opaque.
const fakeSession = `{"provider":"anthropic","cookies":[{"name":"sessionKey","value":"sk-ant-sid-fake-store-test"}]}`

func snapAt(at int64, purchased int64) ConsoleSnapshot {
	return ConsoleSnapshot{OrganizationID: consoleOrg, ObservedAt: at, Currency: "USD", PurchasedMicros: purchased}
}

func saveSession(t *testing.T, s *Store, id string, snap ConsoleSnapshot) *BillingSession {
	t.Helper()
	if err := s.SaveBillingSession(ctx, id, strings.ToUpper(consoleOrg), []byte(fakeSession), snap); err != nil {
		t.Fatal(err)
	}
	b, err := s.GetBillingSession(ctx, id)
	if err != nil || b == nil || string(b.Session) != fakeSession || b.OrganizationID != consoleOrg || b.Provider != "anthropic" {
		t.Fatalf("session: %+v %v", b, err)
	}
	return b
}

func TestConsoleCreditsOrganizationExpiryAndExhaustion(t *testing.T) {
	f, a, record := creditFixture(t)
	b, err := f.s.CreateAccount(ctx, AccountInput{Provider: p("anthropic"), Name: p("second key in same org"), APIKey: p("sk-other")})
	if err != nil {
		t.Fatal(err)
	}
	observed := f.c.t.UnixMilli()
	snap := snapAt(observed, 5_000_000)
	snap.UnpaidMicros = 640_000
	snap.Promotions = []ConsoleGrant{
		{Name: "API grant", RemainingMicros: 20_000_000, APIEligible: true, ExpiresAt: observed + 60_000},
		{Name: "Expired", RemainingMicros: 50_000_000, APIEligible: true, ExpiresAt: observed},
		{Name: "Restricted", RemainingMicros: 30_000_000, APIEligible: false},
	}
	sa := saveSession(t, f.s, a.ID, snap)
	saveSession(t, f.s, b.ID, snapAt(observed, 1))
	record(f.c.t.Add(time.Second), 1_000_000)
	cost := int64(2_000_000)
	f.record(t, UsageEvent{AccountID: b.ID, StartedAt: observed + 2000, CostMicros: &cost})
	c, _ := credit(t, f, a.ID)
	if c.Basis != "console_balance" || c.RemainingMicros != 22_000_000 {
		t.Fatalf("console credit: %+v", c)
	}
	// A failed read keeps the snapshot and the last successful time, and
	// stores the session as it came back (rotated cookies).
	f.c.add(30 * time.Second)
	if err := f.s.UpdateBillingRead(ctx, *sa, []byte(fakeSession+" "), nil, ConsoleError, "blocked"); err != nil {
		t.Fatal(err)
	}
	conn, _ := f.s.ConsoleConnection(ctx, a.ID)
	if conn.Status != "error" || conn.ErrorCode != "blocked" || *conn.LastSuccessAt != observed || *conn.LastAttemptAt != f.c.t.UnixMilli() || !conn.HasSession {
		t.Fatalf("connection: %+v", conn)
	}
	if cur, _ := f.s.GetBillingSession(ctx, a.ID); string(cur.Session) != fakeSession+" " {
		t.Fatal("rotated session not stored")
	}
	c, _ = credit(t, f, a.ID)
	if c.RemainingMicros != 22_000_000 {
		t.Fatal("failed read changed balance")
	}
	f.c.add(31 * time.Second)
	c, _ = credit(t, f, a.ID)
	if c.RemainingMicros != 2_000_000 {
		t.Fatalf("expired grant still counted: %+v", c)
	}
	// The provider's no-credit refusal zeroes every key of the org until the
	// next good read.
	if err := f.s.MarkAccountOutOfCredit(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a.ID, b.ID} {
		if c, _ = credit(t, f, id); c.RemainingMicros != 0 {
			t.Fatalf("%s: provider's no-credit refusal ignored: %+v", id, c)
		}
	}
	sa, _ = f.s.GetBillingSession(ctx, a.ID)
	f.c.add(time.Second)
	next := snapAt(f.c.t.UnixMilli(), 9_000_000)
	if err := f.s.UpdateBillingRead(ctx, *sa, []byte(fakeSession), &next, "", ""); err != nil {
		t.Fatal(err)
	}
	conn, _ = f.s.ConsoleConnection(ctx, a.ID)
	if c, _ = credit(t, f, a.ID); c.RemainingMicros != 9_000_000 || conn.Status != "connected" || conn.ErrorCode != "" || conn.ExhaustedAt != nil {
		t.Fatalf("good read after exhaustion: %+v %+v", c, conn)
	}
	raw, _ := json.Marshal(conn)
	if strings.Contains(string(raw), "sk-ant-sid") || strings.Contains(string(raw), "session_encrypted") {
		t.Fatalf("connection view leaks the session: %s", raw)
	}
	if n := count(t, f.s.db, "SELECT COUNT(*) FROM console_connections WHERE session_encrypted LIKE '%sk-ant-sid%'"); n != 0 {
		t.Fatal("session stored in clear")
	}
	if err := f.s.DeleteConsoleConnection(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if c, _ := f.s.ConsoleConnection(ctx, a.ID); c != nil {
		t.Fatal("disconnect kept the connection")
	}
	if b, _ := f.s.GetBillingSession(ctx, a.ID); b != nil {
		t.Fatal("disconnect kept the session")
	}
}

func TestBillingSessionPollingAndStatus(t *testing.T) {
	s := newStore(t)
	clk := withClock(s, time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC))
	a, _ := s.CreateAccount(ctx, AccountInput{Provider: p("anthropic"), Name: p("a"), APIKey: p("sk-a")})
	o, _ := s.CreateAccount(ctx, AccountInput{Provider: p("anthropic"), Name: p("o"), APIKey: p("sk-o")})
	sa := saveSession(t, s, a.ID, snapAt(clk.t.UnixMilli(), 1))
	saveSession(t, s, o.ID, snapAt(clk.t.UnixMilli(), 1))
	due := func(after time.Duration) []string {
		t.Helper()
		list, err := s.DueBillingSessions(ctx, clk.t.Add(after), 15*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, b := range list {
			ids = append(ids, b.AccountID)
		}
		return ids
	}
	if got := due(14 * time.Minute); len(got) != 0 {
		t.Fatalf("fresh imports are not due: %v", got)
	}
	if got := due(15 * time.Minute); len(got) != 2 {
		t.Fatalf("due after the interval: %v", got)
	}
	if err := s.RequestBillingRead(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	if got := due(time.Second); len(got) != 1 || got[0] != a.ID {
		t.Fatalf("a requested read is due at once: %v", got)
	}
	// A re-import (new version) wins over a read that started before it.
	clk.add(time.Second)
	saveSession(t, s, a.ID, snapAt(clk.t.UnixMilli(), 7))
	if err := s.UpdateBillingRead(ctx, *sa, []byte("stale"), nil, ConsoleNeedsReconnect, "login_required"); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.ConsoleConnection(ctx, a.ID); c.Status != "connected" || !c.HasSession {
		t.Fatalf("stale read replaced a new import: %+v", c)
	}
	// Signed out: the session is dropped and polling stops until re-import,
	// but the last good balance stays.
	sa, _ = s.GetBillingSession(ctx, a.ID)
	if err := s.UpdateBillingRead(ctx, *sa, []byte(fakeSession), nil, ConsoleNeedsReconnect, "login_required"); err != nil {
		t.Fatal(err)
	}
	c, _ := s.ConsoleConnection(ctx, a.ID)
	if c.Status != "needs_reconnect" || c.ErrorCode != "login_required" || c.HasSession || c.Snapshot == nil || c.Snapshot.PurchasedMicros != 7 {
		t.Fatalf("signed out: %+v", c)
	}
	if b, _ := s.GetBillingSession(ctx, a.ID); b != nil {
		t.Fatal("signed-out session kept")
	}
	if got := due(time.Hour); len(got) != 1 || got[0] != o.ID {
		t.Fatalf("needs_reconnect is not polled: %v", got)
	}
	// Errors keep polling.
	so, _ := s.GetBillingSession(ctx, o.ID)
	if err := s.UpdateBillingRead(ctx, *so, []byte(fakeSession), nil, ConsoleError, "timeout"); err != nil {
		t.Fatal(err)
	}
	if got := due(15 * time.Minute); len(got) != 1 {
		t.Fatalf("failing sessions are retried: %v", got)
	}
	if err := s.UpdateBillingRead(ctx, *so, []byte(fakeSession), nil, "bogus", ""); err == nil {
		t.Fatal("unknown status accepted")
	}
	// An interrupted read stores the session and keeps the status.
	so, _ = s.GetBillingSession(ctx, o.ID)
	if err := s.UpdateBillingRead(ctx, *so, []byte(fakeSession+"x"), nil, "", ""); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.ConsoleConnection(ctx, o.ID); c.Status != "error" || c.ErrorCode != "timeout" {
		t.Fatalf("interrupted read changed the status: %+v", c)
	}
	// Deleting the account deletes its connection and session.
	if err := s.DeleteAccount(ctx, o.ID); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s.db, "SELECT COUNT(*) FROM console_connections WHERE account_id = ?", o.ID); n != 0 {
		t.Fatal("account delete kept the session")
	}
}

func TestBillingSessionBoundToAccount(t *testing.T) {
	s := newStore(t)
	a, _ := s.CreateAccount(ctx, AccountInput{Provider: p("anthropic"), Name: p("a"), APIKey: p("sk-a")})
	b, _ := s.CreateAccount(ctx, AccountInput{Provider: p("anthropic"), Name: p("b"), APIKey: p("sk-b")})
	saveSession(t, s, a.ID, snapAt(s.ms(), 1))
	saveSession(t, s, b.ID, snapAt(s.ms(), 1))
	if _, err := s.db.Exec(`UPDATE console_connections SET session_encrypted = (SELECT session_encrypted FROM console_connections WHERE account_id = ?)
		WHERE account_id = ?`, a.ID, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetBillingSession(ctx, b.ID); err == nil {
		t.Fatal("a session copied to another account decrypted")
	}
}

func TestBillingSessionValidation(t *testing.T) {
	s := newStore(t)
	a, _ := s.CreateAccount(ctx, AccountInput{Provider: p("anthropic"), Name: p("test"), APIKey: p("sk-test")})
	valid := snapAt(s.ms(), 100)
	for name, mutate := range map[string]func(*ConsoleSnapshot){
		"wrong org":      func(v *ConsoleSnapshot) { v.OrganizationID = "other" },
		"currency":       func(v *ConsoleSnapshot) { v.Currency = "INR" },
		"huge overdraft": func(v *ConsoleSnapshot) { v.PurchasedMicros = -1e16 },
		"no timestamp":   func(v *ConsoleSnapshot) { v.ObservedAt = 0 },
		"bad grant":      func(v *ConsoleSnapshot) { v.Promotions = []ConsoleGrant{{RemainingMicros: -1}} },
		"huge unpaid":    func(v *ConsoleSnapshot) { v.UnpaidMicros = 1e16 },
		"too many":       func(v *ConsoleSnapshot) { v.Promotions = make([]ConsoleGrant, 101) },
		"long name":      func(v *ConsoleSnapshot) { v.Promotions = []ConsoleGrant{{Name: strings.Repeat("x", 201)}} },
		"negative date":  func(v *ConsoleSnapshot) { v.Promotions = []ConsoleGrant{{ExpiresAt: -1}} },
	} {
		t.Run(name, func(t *testing.T) {
			v := valid
			mutate(&v)
			if err := s.SaveBillingSession(ctx, a.ID, consoleOrg, []byte(fakeSession), v); err == nil {
				t.Fatal("invalid read accepted")
			}
		})
	}
	b, _ := s.CreateAccount(ctx, AccountInput{Provider: p("anthropic"), Name: p("overdrawn"), APIKey: p("sk-test-2")})
	overdrawn := valid
	overdrawn.PurchasedMicros = -2_010_000
	if err := s.SaveBillingSession(ctx, b.ID, consoleOrg, []byte(fakeSession), overdrawn); err != nil {
		t.Fatalf("overdrawn balance rejected: %v", err)
	}
	if err := s.SaveBillingSession(ctx, a.ID, consoleOrg, nil, valid); err == nil {
		t.Fatal("empty session accepted")
	}
	if err := s.SaveBillingSession(ctx, "acct_nope", consoleOrg, []byte(fakeSession), valid); err == nil {
		t.Fatal("unknown account accepted")
	}
	if c, _ := s.ConsoleConnection(ctx, a.ID); c != nil {
		t.Fatal("a rejected save created a connection")
	}
}

func TestConsoleOrganization(t *testing.T) {
	s := newStore(t)
	oa, _ := s.CreateAccount(ctx, AccountInput{Provider: p("openai"), Name: p("oa"), APIKey: p("sk-test")})
	snap := ConsoleSnapshot{OrganizationID: "org-AbCdEf123456", ObservedAt: s.ms(), Currency: "USD"}
	if err := s.SaveBillingSession(ctx, oa.ID, consoleOrg, []byte(fakeSession), snap); err == nil {
		t.Fatal("UUID accepted for an OpenAI organization")
	}
	if err := s.SaveBillingSession(ctx, oa.ID, " org-AbCdEf123456 ", []byte(fakeSession), snap); err != nil {
		t.Fatal(err)
	}
	c, _ := s.ConsoleConnection(ctx, oa.ID)
	if c.Provider != "openai" || c.OrganizationID != "org-AbCdEf123456" || c.Snapshot.Promotions == nil {
		t.Fatalf("OpenAI IDs are case-sensitive: %+v", c)
	}
	if _, err := ConsoleOrganization("anthropic", "org-AbCdEf123456"); err == nil {
		t.Fatal("OpenAI organization accepted for Anthropic")
	}
	if org, err := ConsoleOrganization("anthropic", strings.ToUpper(consoleOrg)); err != nil || org != consoleOrg {
		t.Fatalf("Anthropic UUIDs normalize to lower case: %q %v", org, err)
	}
}
