package mail

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

var testKey = base64.StdEncoding.EncodeToString([]byte("a-very-secret-acs-access-key-012"))

// fakeACS checks each request's HMAC signature the way ACS does and answers
// with the next queued status (202 once the queue is empty).
type fakeACS struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	codes  []int
	sent   []sentMail
	idems  []string
	badSig int
}

type sentMail struct {
	Sender     string `json:"senderAddress"`
	Content    struct{ Subject, PlainText, HTML string }
	Recipients struct {
		To []Address `json:"to"`
		CC []Address `json:"cc"`
	} `json:"recipients"`
	ReplyTo []Address `json:"replyTo"`
}

func newFakeACS(t *testing.T, codes ...int) *fakeACS {
	f := &fakeACS{t: t, codes: codes}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeACS) cs() string { return "endpoint=" + f.srv.URL + "/;accesskey=" + testKey }

func (f *fakeACS) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	sum := sha256.Sum256(body)
	hash := base64.StdEncoding.EncodeToString(sum[:])
	key, _ := base64.StdEncoding.DecodeString(testKey)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(r.Method + "\n" + r.URL.RequestURI() + "\n" + r.Header.Get("x-ms-date") + ";" + r.Host + ";" + hash))
	want := "HMAC-SHA256 SignedHeaders=x-ms-date;host;x-ms-content-sha256&Signature=" + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	if r.URL.Path != "/emails:send" || r.URL.Query().Get("api-version") != apiVersion || r.Header.Get("x-ms-content-sha256") != hash ||
		r.Header.Get("Authorization") != want {
		f.badSig++
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"code":"Denied","message":"bad signature"}}`)
		return
	}
	f.idems = append(f.idems, r.Header.Get("Repeatability-Request-ID"))
	code := http.StatusAccepted
	if len(f.codes) > 0 {
		code, f.codes = f.codes[0], f.codes[1:]
	}
	if code != http.StatusAccepted {
		if code == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "0")
		}
		w.WriteHeader(code)
		io.WriteString(w, `{"error":{"code":"Nope","message":"refused"}}`)
		return
	}
	var m sentMail
	if err := json.Unmarshal(body, &m); err != nil {
		f.t.Errorf("body: %v", err)
	}
	f.sent = append(f.sent, m)
	w.Header().Set("Operation-Id", "op-1")
	w.WriteHeader(http.StatusAccepted)
	io.WriteString(w, `{"id":"op-1","status":"Running"}`)
}

func (f *fakeACS) snapshot() ([]sentMail, []string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentMail{}, f.sent...), append([]string{}, f.idems...), f.badSig
}

func TestParseConnectionString(t *testing.T) {
	ep, key, err := ParseConnectionString("endpoint=https://cs-x.unitedstates.communication.azure.com/;accesskey=" + testKey)
	if err != nil || ep.String() != "https://cs-x.unitedstates.communication.azure.com" || string(key) != "a-very-secret-acs-access-key-012" {
		t.Fatalf("parse = %v %q %v", ep, key, err)
	}
	for _, bad := range []string{"", "endpoint=https://x.example", "accesskey=" + testKey, "endpoint=http://x.example/;accesskey=" + testKey,
		"endpoint=https://x.example/path;accesskey=" + testKey, "endpoint=https://x.example/;accesskey=%%%"} {
		if _, _, err := ParseConnectionString(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
	if _, _, err := ParseConnectionString("endpoint=http://127.0.0.1:9/;accesskey=" + testKey); err != nil {
		t.Errorf("loopback http: %v", err)
	}
}

type fixture struct {
	st  *store.Store
	acs *fakeACS
	n   *Notifier
	q   store.AccessRequest
	sec string
}

// setup is a notifier that sends through a fake ACS answering with codes.
func setup(t *testing.T, codes ...int) *fixture {
	t.Helper()
	acs := newFakeACS(t, codes...)
	c, err := NewClient(acs.cs(), "sluice@example.com", acs.srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	f := setupWith(t, c)
	f.acs = acs
	return f
}

// setupWith is a store holding one approved key request and a notifier that
// sends through c.
func setupWith(t *testing.T, c Sender) *fixture {
	t.Helper()
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := t.Context()
	name, model := "Studio <Flow>", "balanced"
	app, err := st.CreateApp(ctx, store.AppInput{Name: &name, DefaultModel: &model})
	if err != nil {
		t.Fatal(err)
	}
	q, err := st.CreateAccessRequest(ctx, "alex.k@example.com", "key", app.ID, "", "For <eval> framework")
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(90 * 24 * time.Hour).UnixMilli()
	rpm, budget := 60, int64(25_000_000)
	q, secret, err := st.ApproveAccessRequest(ctx, q.ID, "nina@example.com",
		store.ApproveInput{ExpiresAt: &exp, RPMLimit: &rpm, MonthlyBudgetMicros: &budget, AllowedModels: []string{"fast", "balanced"}, Note: "Use it for evals only"})
	if err != nil {
		t.Fatal(err)
	}
	n := NewNotifier(st, c, func() string { return "Root@example.com" }, "https://sluice.example.com", nil)
	n.waits = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	return &fixture{st: st, n: n, q: q, sec: secret}
}

func (f *fixture) run(t *testing.T) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.n.Run(ctx); close(done) }()
	return func() { cancel(); <-done }
}

func (f *fixture) audits(t *testing.T) []store.AuditEvent {
	evs, _, err := f.st.ListAudit(t.Context(), store.AuditFilter{ActionPrefix: "email.", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("timed out")
}

func TestKeyEmailToRequesterCopiesOwnerAndApprover(t *testing.T) {
	f := setup(t)
	stop := f.run(t)
	defer stop()
	by := store.Actor{Email: "Nina@example.com", Role: "admin", Via: store.ViaTelegram}
	got := f.n.KeyIssued(t.Context(), f.q, f.sec, by)
	if strings.Join(got, ",") != "alex.k@example.com,root@example.com,nina@example.com" {
		t.Fatalf("recipients = %v", got)
	}
	waitFor(t, func() bool { return len(f.audits(t)) == 1 })
	sent, _, bad := f.acs.snapshot()
	if bad != 0 || len(sent) != 1 {
		t.Fatalf("sent %d, bad signatures %d", len(sent), bad)
	}
	m := sent[0]
	if m.Sender != "sluice@example.com" || len(m.Recipients.To) != 1 || m.Recipients.To[0].Email != "alex.k@example.com" ||
		len(m.Recipients.CC) != 2 || m.Recipients.CC[0].Email != "root@example.com" || m.Recipients.CC[1].Email != "nina@example.com" ||
		len(m.ReplyTo) != 1 || m.ReplyTo[0].Email != "nina@example.com" {
		t.Fatalf("addresses = %+v", m)
	}
	if m.Content.Subject != "Your API key for Studio <Flow> is ready" {
		t.Errorf("subject = %q", m.Content.Subject)
	}
	for _, want := range []string{f.sec, "Hi Alex,", "approved by nina@example.com (admin) from Telegram", "Use it for evals only",
		"fast, balanced", "$25 per month", "60 requests per minute", "https://sluice.example.com/v1", " UTC\n", "Copied to root@example.com, nina@example.com"} {
		if !strings.Contains(m.Content.PlainText, want) {
			t.Errorf("text lacks %q:\n%s", want, m.Content.PlainText)
		}
	}
	if !strings.Contains(m.Content.HTML, f.sec) || !strings.Contains(m.Content.HTML, "Studio &lt;Flow&gt;") || strings.Contains(m.Content.HTML, "<Flow>") ||
		strings.Contains(m.Content.HTML, "<eval>") {
		t.Errorf("html not escaped or lacks the key:\n%s", m.Content.HTML)
	}
	ev := f.audits(t)[0]
	if ev.Action != "email.key_sent" || ev.TargetID != f.q.ID || ev.Via != store.ViaSystem {
		t.Fatalf("audit = %+v", ev)
	}
	raw, _ := json.Marshal(ev)
	if !strings.Contains(string(raw), `"transport":"acs"`) || !strings.Contains(string(raw), `"operation_id":"op-1"`) {
		t.Errorf("audit details lack the transport or the operation id: %s", raw)
	}
	if strings.Contains(string(raw), f.sec) {
		t.Fatal("audit row holds the secret")
	}
}

func TestOwnerApprovingIsCopiedOnce(t *testing.T) {
	f := setup(t)
	to, cc := f.n.Recipients("alex.k@example.com", "ROOT@example.com")
	if to != "alex.k@example.com" || strings.Join(cc, ",") != "root@example.com" {
		t.Fatalf("to %q cc %v", to, cc)
	}
	// An owner approving their own request is not copied to themselves.
	if to, cc := f.n.Recipients("root@example.com", "root@example.com"); to != "root@example.com" || len(cc) != 0 {
		t.Fatalf("self: to %q cc %v", to, cc)
	}
}

func TestRetriesThrottlingAndServerErrorsWithOneRequestID(t *testing.T) {
	f := setup(t, http.StatusTooManyRequests, http.StatusServiceUnavailable)
	stop := f.run(t)
	defer stop()
	f.n.KeyIssued(t.Context(), f.q, f.sec, store.Actor{Email: "nina@example.com", Role: "admin", Via: store.ViaPortal})
	waitFor(t, func() bool { return len(f.audits(t)) == 1 })
	sent, idems, _ := f.acs.snapshot()
	if len(sent) != 1 || len(idems) != 3 || idems[0] == "" || idems[0] != idems[1] || idems[1] != idems[2] {
		t.Fatalf("sent %d, request ids %v", len(sent), idems)
	}
	if ev := f.audits(t)[0]; ev.Action != "email.key_sent" {
		t.Fatalf("audit = %+v", ev)
	}
}

func TestRefusedEmailIsNotRetriedAndIsAudited(t *testing.T) {
	f := setup(t, http.StatusBadRequest)
	stop := f.run(t)
	defer stop()
	f.n.KeyIssued(t.Context(), f.q, f.sec, store.Actor{Email: "nina@example.com", Role: "admin", Via: store.ViaPortal})
	waitFor(t, func() bool { return len(f.audits(t)) == 1 })
	_, idems, _ := f.acs.snapshot()
	ev := f.audits(t)[0]
	if len(idems) != 1 || ev.Action != "email.key_failed" {
		t.Fatalf("tries %d, audit %+v", len(idems), ev)
	}
}

func TestQueuedEmailGetsALastTryOnShutdown(t *testing.T) {
	f := setup(t)
	f.n.KeyIssued(t.Context(), f.q, f.sec, store.Actor{Email: "nina@example.com", Role: "admin"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // already shutting down when Run starts
	f.n.Run(ctx)
	if sent, _, _ := f.acs.snapshot(); len(sent) != 1 {
		t.Fatalf("sent %d", len(sent))
	}
}

func TestDisabledNotifierDoesNothing(t *testing.T) {
	var n *Notifier
	n.SetTimezone(time.UTC)
	if n.Enabled() || n.From() != "" || n.Transport() != "" || n.KeyIssued(t.Context(), store.AccessRequest{}, "x", store.Actor{}) != nil || n.SendTest(t.Context(), "a@b.c") == nil {
		t.Fatal("nil notifier must be inert")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	n.Run(ctx)
}

func TestSendTest(t *testing.T) {
	f := setup(t)
	if err := f.n.SendTest(t.Context(), "root@example.com"); err != nil {
		t.Fatal(err)
	}
	sent, _, _ := f.acs.snapshot()
	if len(sent) != 1 || sent[0].Recipients.To[0].Email != "root@example.com" || !strings.Contains(sent[0].Content.PlainText, "sluice@example.com") {
		t.Fatalf("sent = %+v", sent)
	}
}
