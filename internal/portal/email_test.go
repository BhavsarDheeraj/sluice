package portal

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

type fakeMailer struct {
	mu     sync.Mutex
	issued []issuedMail
	tests  []string
	fail   error

	transport string // "" = smtp
}

type issuedMail struct {
	q      store.AccessRequest
	secret string
	by     store.Actor
}

func (f *fakeMailer) Enabled() bool { return true }
func (f *fakeMailer) From() string  { return "sluice@example.com" }
func (f *fakeMailer) Transport() string {
	if f.transport == "" {
		return "smtp"
	}
	return f.transport
}
func (f *fakeMailer) Recipients(requester, approver string) (string, []string) {
	cc := []string{superMail}
	if approver != superMail && approver != "" {
		cc = append(cc, approver)
	}
	return requester, cc
}
func (f *fakeMailer) KeyIssued(_ context.Context, q store.AccessRequest, secret string, by store.Actor) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issued = append(f.issued, issuedMail{q, secret, by})
	to, cc := f.Recipients(q.Email, by.Email)
	return append([]string{to}, cc...)
}
func (f *fakeMailer) SendTest(_ context.Context, to string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tests = append(f.tests, to)
	return f.fail
}

// Approving from the console emails the key to the requester, copying the
// owner and the approving admin, and says so in the response.
func TestApproveEmailsTheKey(t *testing.T) {
	e := newEnv(t, nil)
	fm := &fakeMailer{}
	e.p.SetMailer(fm)
	if _, err := e.st.EnsureMember(t.Context(), memberMail); err != nil {
		t.Fatal(err)
	}
	m, a := e.session(memberMail), e.session(adminMail)
	q := decodeJSON[store.AccessRequest](t, e.req("POST", "/admin/api/requests", map[string]any{"kind": "key", "app_id": e.appID}, m.opt()))
	w := e.req("POST", "/admin/api/requests/"+q.ID+"/approve", map[string]any{}, a.opt())
	if w.Code != 200 {
		t.Fatalf("approve = %d %s", w.Code, w.Body)
	}
	out := decodeJSON[struct {
		Secret    string   `json:"secret"`
		EmailedTo []string `json:"emailed_to"`
	}](t, w)
	if strings.Join(out.EmailedTo, ",") != memberMail+","+superMail+","+adminMail {
		t.Fatalf("emailed_to = %v", out.EmailedTo)
	}
	if len(fm.issued) != 1 || fm.issued[0].secret != out.Secret || fm.issued[0].q.ID != q.ID ||
		fm.issued[0].by.Email != adminMail || fm.issued[0].by.Role != "admin" || fm.issued[0].by.Via != store.ViaPortal {
		t.Fatalf("issued = %+v", fm.issued)
	}

	// Without a mailer the response still says where the key went: nowhere.
	e2 := newEnv(t, nil)
	if _, err := e2.st.EnsureMember(t.Context(), memberMail); err != nil {
		t.Fatal(err)
	}
	q2 := decodeJSON[store.AccessRequest](t, e2.req("POST", "/admin/api/requests", map[string]any{"kind": "key", "app_id": e2.appID}, e2.session(memberMail).opt()))
	w = e2.req("POST", "/admin/api/requests/"+q2.ID+"/approve", map[string]any{}, e2.session(adminMail).opt())
	if got := decodeJSON[map[string]any](t, w)["emailed_to"]; w.Code != 200 || len(got.([]any)) != 0 {
		t.Fatalf("no mailer: %d emailed_to=%v", w.Code, got)
	}
}

func TestEmailStatusAndTest(t *testing.T) {
	e := newEnv(t, nil)
	if _, err := e.st.EnsureMember(t.Context(), memberMail); err != nil {
		t.Fatal(err)
	}
	m, a, o := e.session(memberMail), e.session(adminMail), e.session(superMail)
	if st := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/email", nil, a.opt())); st["enabled"] != false || st["transport"] != "" {
		t.Fatalf("off status = %v", st)
	}
	wantErr(t, e.req("POST", "/admin/api/email/test", map[string]any{}, o.opt()), 503, "email_unavailable", "")

	fm := &fakeMailer{}
	e.p.SetMailer(fm)
	wantErr(t, e.req("GET", "/admin/api/email", nil, m.opt()), 403, "admin_required", "")
	st := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/email", nil, a.opt()))
	if st["enabled"] != true || st["transport"] != "smtp" || st["from"] != "sluice@example.com" || len(st["cc"].([]any)) != 2 {
		t.Fatalf("status = %v", st)
	}
	fm.transport = "acs"
	if st := decodeJSON[map[string]any](t, e.req("GET", "/admin/api/email", nil, a.opt())); st["transport"] != "acs" {
		t.Fatalf("acs status = %v", st)
	}
	wantErr(t, e.req("POST", "/admin/api/email/test", map[string]any{}, a.opt()), 403, "superadmin_required", "")
	if w := e.req("POST", "/admin/api/email/test", map[string]any{}, o.opt()); w.Code != 200 || len(fm.tests) != 1 || fm.tests[0] != superMail {
		t.Fatalf("test = %d %s %v", w.Code, w.Body, fm.tests)
	}
	evs, _, _ := e.st.ListAudit(t.Context(), store.AuditFilter{ActionPrefix: "email.", Limit: 5})
	if len(evs) != 1 || evs[0].Action != "email.test" || evs[0].ActorEmail != superMail {
		t.Fatalf("audit = %+v", evs)
	}
	// A failed test says so without naming a provider or echoing the reason,
	// which stays in the gateway log.
	for _, fail := range []error{errors.New("smtp email: 535 5.7.8 authentication failed (at AUTH)"), errors.New("acs email: HTTP 401 Denied: bad key"),
		context.DeadlineExceeded} {
		fm.fail = fail
		w := e.req("POST", "/admin/api/email/test", map[string]any{}, o.opt())
		if body := w.Body.String(); !strings.Contains(body, "The mail server did not") || strings.Contains(body, "Azure") || strings.Contains(body, "535") {
			t.Errorf("%v: body = %s", fail, body)
		}
		wantErr(t, w, 502, "email_failed", "")
	}
}
