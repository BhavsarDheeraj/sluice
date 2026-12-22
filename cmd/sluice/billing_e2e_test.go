package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/billingsession"
	"github.com/BhavsarDheeraj/sluice/internal/store"
	"github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

// lockedBuffer is a log sink the server goroutine and the test share.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type billingStack struct {
	t     *testing.T
	base  string
	token string
	csrf  string
	dir   string
	logs  *lockedBuffer
}

type e2eConsole struct {
	Status        string `json:"status"`
	ErrorCode     string `json:"error_code"`
	HasSession    bool   `json:"has_session"`
	LastAttemptAt *int64 `json:"last_attempt_at"`
	LastSuccessAt *int64 `json:"last_success_at"`
}

type e2eAccount struct {
	ID                 string      `json:"id"`
	Provider           string      `json:"provider"`
	CreditRemainingUSD *float64    `json:"credit_remaining_usd"`
	CreditBasis        *string     `json:"credit_basis"`
	Console            *e2eConsole `json:"console"`
}

func (s *billingStack) call(method, path string, body any) (int, []byte) {
	s.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, s.base+"/admin/api/"+path, rd)
	if err != nil {
		s.t.Fatal(err)
	}
	req.Header.Set("Cookie", "sluice_admin="+s.token)
	req.Header.Set("X-CSRF-Token", s.csrf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func (s *billingStack) account(id string) e2eAccount {
	s.t.Helper()
	code, b := s.call("GET", "state", nil)
	if code != 200 {
		s.t.Fatalf("state: %d %s", code, b)
	}
	var st struct {
		Accounts []e2eAccount `json:"accounts"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		s.t.Fatal(err)
	}
	for _, a := range st.Accounts {
		if a.ID == id {
			return a
		}
	}
	s.t.Fatalf("account %s not in state", id)
	return e2eAccount{}
}

// withStore opens a second handle on the running server's database, the
// way mksession and the billing-import command do.
func (s *billingStack) withStore(f func(*store.Store)) {
	s.t.Helper()
	st, err := store.Open(s.dir, "")
	if err != nil {
		s.t.Fatal(err)
	}
	defer st.Close()
	f(st)
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// startServe boots the real gateway (serve: handlers, credit sync, billing
// session poller) against fake billing consoles.
func startServe(t *testing.T, fakeURL string) *billingStack {
	t.Helper()
	old := billingsession.PollTick
	billingsession.PollTick = 50 * time.Millisecond
	t.Cleanup(func() { billingsession.PollTick = old })

	dir := t.TempDir()
	port := freePort(t)
	const admin = "admin@example.com"
	for k, v := range map[string]string{
		"SLUICE_HOST":                     "127.0.0.1",
		"SLUICE_PORT":                     strconv.Itoa(port),
		"SLUICE_DATA_DIR":                 dir,
		"SLUICE_PROVIDER_ENCRYPTION_KEY":  "",
		"SLUICE_ANTHROPIC_API_KEYS":       "",
		"SLUICE_OPENAI_API_KEYS":          "",
		"SLUICE_ANTHROPIC_BASE_URL":       fakeURL,
		"SLUICE_OPENAI_BASE_URL":          fakeURL,
		"SLUICE_BILLING_ANTHROPIC_ORIGIN": fakeURL,
		"SLUICE_BILLING_OPENAI_ORIGIN":    fakeURL,
		"SLUICE_CREDIT_SYNC_INTERVAL":     "1h",
		"SLUICE_LOG_LEVEL":                "debug",
	} {
		t.Setenv(k, v)
	}
	s := &billingStack{t: t, base: "http://127.0.0.1:" + strconv.Itoa(port), dir: dir, logs: &lockedBuffer{}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, s.logs) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("serve: %v", err)
			}
		case <-time.After(40 * time.Second):
			t.Error("serve did not stop")
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(s.logs.String(), "gateway listening") {
		select {
		case err := <-done:
			t.Fatalf("serve exited: %v\n%s", err, s.logs)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("gateway did not start:\n%s", s.logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.withStore(func(st *store.Store) {
		if err := st.UpsertSuperadmin(context.Background(), admin); err != nil {
			t.Fatal(err)
		}
		var err error
		if s.token, s.csrf, err = st.CreateSession(context.Background(), admin); err != nil {
			t.Fatal(err)
		}
	})
	return s
}

// eventually polls cond until it holds or 10 s pass.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestServeBillingSessionsEndToEnd(t *testing.T) {
	fake := testupstream.New()
	t.Cleanup(fake.Close)
	const (
		anOrg     = "11111111-2222-4333-8444-555555555555"
		anCookie  = "sk-ant-sid-fake-e2e-first"
		oaOrg     = "org-AbCdEf123456"
		oaSession = "sess-fake-e2e-token"
	)
	fake.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: anOrg, Session: anCookie, BalanceUSD: 204.99, Rotate: true})
	fake.SetBillingSession("openai", &testupstream.BillingSession{Organization: oaOrg, Session: oaSession, BalanceUSD: 12.5})
	s := startServe(t, fake.URL())

	create := func(provider, name string) string {
		code, b := s.call("POST", "accounts", map[string]any{"provider": provider, "name": name, "api_key": "sk-test-" + name})
		if code != 200 && code != 201 {
			t.Fatalf("create %s: %d %s", name, code, b)
		}
		var a e2eAccount
		_ = json.Unmarshal(b, &a)
		return a.ID
	}
	an, oa := create("anthropic", "an"), create("openai", "oa")

	// Import both sessions through the portal API (verify first).
	code, b := s.call("POST", "accounts/"+an+"/console/import", map[string]any{"organization_id": anOrg,
		"curl": "curl '" + fake.URL() + "/settings/billing' \\\n  -b 'sessionKey=" + anCookie + "; __cf_bm=x' \\\n  -H 'user-agent: UA'"})
	if code != 200 {
		t.Fatalf("anthropic import: %d %s", code, b)
	}
	code, b = s.call("POST", "accounts/"+oa+"/console/import", map[string]any{"organization_id": oaOrg,
		"curl": "curl '" + fake.URL() + "/dashboard/billing/credit_grants' -H 'authorization: Bearer " + oaSession + "' -H 'openai-organization: " + oaOrg + "'"})
	if code != 200 {
		t.Fatalf("openai import: %d %s", code, b)
	}
	for id, want := range map[string]float64{an: 204.99, oa: 12.5} {
		a := s.account(id)
		if a.Console == nil || a.Console.Status != "connected" || a.CreditBasis == nil || *a.CreditBasis != "console_balance" ||
			a.CreditRemainingUSD == nil || *a.CreditRemainingUSD != want {
			t.Fatalf("%s after import: %+v %+v", a.Provider, a, a.Console)
		}
	}

	// The import's read rotated the Anthropic cookie; the stored session
	// must hold the new value, not the pasted one.
	storedCookie := func() string {
		var v string
		s.withStore(func(st *store.Store) {
			b, err := st.GetBillingSession(context.Background(), an)
			if err != nil || b == nil {
				t.Fatalf("stored session: %v", err)
			}
			var sess billingsession.Session
			if err := json.Unmarshal(b.Session, &sess); err != nil {
				t.Fatal(err)
			}
			for _, c := range sess.Cookies {
				if c.Name == "sessionKey" {
					v = c.Value
				}
			}
		})
		return v
	}
	rotated := fake.CurrentSession("anthropic")
	if rotated == anCookie || storedCookie() != rotated {
		t.Fatal("the rotated cookie was not persisted after import")
	}

	// The poller reads a requested session with the persisted cookie (the
	// fake accepts only the newest one) and stores the next rotation.
	fake.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: anOrg, Session: rotated, BalanceUSD: 150, Rotate: true})
	s.withStore(func(st *store.Store) {
		if err := st.RequestBillingRead(context.Background(), an); err != nil {
			t.Fatal(err)
		}
	})
	eventually(t, "poller read with the rotated cookie", func() bool {
		a := s.account(an)
		return a.CreditRemainingUSD != nil && *a.CreditRemainingUSD == 150 && a.Console.Status == "connected"
	})
	if next := fake.CurrentSession("anthropic"); next == rotated || storedCookie() != next {
		t.Fatal("the poller did not persist the next rotation")
	}

	// Sync now reads at once (the interval is an hour).
	fake.SetBillingSession("openai", &testupstream.BillingSession{Organization: oaOrg, Session: oaSession, BalanceUSD: 7.25})
	code, b = s.call("POST", "accounts/"+oa+"/sync-credit", map[string]any{})
	var synced e2eAccount
	_ = json.Unmarshal(b, &synced)
	if code != 200 || synced.CreditRemainingUSD == nil || *synced.CreditRemainingUSD != 7.25 || synced.Console == nil || synced.Console.Status != "connected" {
		t.Fatalf("sync now: %d %s", code, b)
	}

	// The provider ends the Anthropic session: the next poll asks for a new
	// import, keeps the last balance and stops polling.
	fake.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: anOrg, Session: "sk-ant-sid-fake-elsewhere", BalanceUSD: 1})
	s.withStore(func(st *store.Store) {
		if err := st.RequestBillingRead(context.Background(), an); err != nil {
			t.Fatal(err)
		}
	})
	eventually(t, "needs_reconnect", func() bool { return s.account(an).Console.Status == "needs_reconnect" })
	a := s.account(an)
	if a.Console.ErrorCode != "login_required" || a.Console.HasSession || a.CreditRemainingUSD == nil || *a.CreditRemainingUSD != 150 {
		t.Fatalf("after sign-out: %+v %+v", a, a.Console)
	}
	n := len(fake.Requests(""))
	s.withStore(func(st *store.Store) {
		_ = st.RequestBillingRead(context.Background(), an)
		if due, err := st.DueBillingSessions(context.Background(), time.Now(), time.Nanosecond); err != nil || len(due) != 1 || due[0].AccountID != oa {
			t.Fatalf("due after sign-out: %+v %v", due, err)
		}
	})
	time.Sleep(10 * billingsession.PollTick)
	for _, r := range fake.Requests("")[n:] {
		if r.Provider == "anthropic" || strings.HasPrefix(r.Path, "/settings") || strings.HasPrefix(r.Path, "/api/organizations") {
			t.Fatalf("polled a signed-out session: %s %s", r.Method, r.Path)
		}
	}

	// Disconnect removes the connection.
	if code, b := s.call("DELETE", "accounts/"+oa+"/console", nil); code != 200 {
		t.Fatalf("disconnect: %d %s", code, b)
	}
	if s.account(oa).Console != nil {
		t.Fatal("disconnect kept the connection")
	}

	for _, secret := range []string{anCookie, rotated, oaSession, "sk-ant-sid-fake", "sess-fake"} {
		if strings.Contains(s.logs.String(), secret) {
			t.Fatalf("the gateway logged a session value")
		}
	}
}
