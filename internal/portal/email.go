package portal

import (
	"context"
	"errors"
	"net/http"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// ---------- approval emails ----------
//
// When an admin approves a request (here or from Telegram), the key is
// emailed to the requester with the superadmin and the approver copied. The
// sender lives in package mail; it is configured from the environment and
// sends through an SMTP server or Azure Communication Services.

// KeyMailer is what the portal (and the Telegram bot) need from the mailer.
type KeyMailer interface {
	Enabled() bool
	From() string
	// Transport is how emails are sent: "smtp" or "acs" ("" when disabled).
	Transport() string
	// Recipients is who an approval email goes to: To, then CC.
	Recipients(requester, approver string) (to string, cc []string)
	// KeyIssued queues the key email and returns its addresses (nil: not sent).
	KeyIssued(ctx context.Context, q store.AccessRequest, secret string, by store.Actor) []string
	// SendTest sends one test email and waits until it is accepted.
	SendTest(ctx context.Context, to string) error
}

// SetMailer enables approval emails. Call it before Register.
func (p *Portal) SetMailer(m KeyMailer) { p.mailer = m }

func (p *Portal) mailOn() bool { return p.mailer != nil && p.mailer.Enabled() }

// emailStatus tells admins whether approvals email the key, and to whom.
func (p *Portal) emailStatus(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	out := map[string]any{"enabled": p.mailOn(), "transport": "", "from": "", "cc": []string{}}
	if p.mailOn() {
		_, cc := p.mailer.Recipients("", s.Email)
		out["transport"], out["from"], out["cc"] = p.mailer.Transport(), p.mailer.From(), cc
		owner, err := p.st.SuperadminEmail(r.Context())
		if err != nil {
			return err
		}
		out["superadmin"] = owner
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// testEmail sends a test email to the signed-in superadmin.
func (p *Portal) testEmail(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	if !p.mailOn() {
		return core.Errf(http.StatusServiceUnavailable, "email_unavailable", "Email is not configured on this gateway.")
	}
	if err := p.mailer.SendTest(r.Context(), s.Email); err != nil {
		p.log.Warn("mail: test email failed", "err", err)
		msg := "The mail server did not accept the test email. Check the gateway log."
		if errors.Is(err, context.DeadlineExceeded) {
			msg = "The mail server did not answer in time. Try again."
		}
		return core.Errf(http.StatusBadGateway, "email_failed", "%s", msg)
	}
	p.audit(r, s, "email.test", "email", p.mailer.From(), "Sent a test email to "+s.Email,
		map[string]any{"to": s.Email, "from": p.mailer.From(), "transport": p.mailer.Transport()})
	writeJSON(w, http.StatusOK, map[string]any{"sent_to": s.Email})
	return nil
}
