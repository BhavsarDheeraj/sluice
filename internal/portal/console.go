package portal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/billingsession"
	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// BillingSessions imports and reads accounts' billing sessions
// (*billingsession.Service).
type BillingSessions interface {
	// Import verifies the pasted request by reading a balance with it and
	// only then stores it. Failures are *billingsession.Error or store errors.
	Import(ctx context.Context, accountID, organization, curl string) (*store.ConsoleConnection, error)
	// Sync reads the account's stored session now; ok is false without one.
	Sync(ctx context.Context, accountID string) (ok bool, err error)
}

// SetBillingSessions enables billing-session import and reads. Call it
// before Register.
func (p *Portal) SetBillingSessions(b BillingSessions) { p.billing = b }

// billingReadWait bounds a portal-triggered read (a read itself takes at
// most 30 s, plus any wait for a background read of the same account).
const billingReadWait = 45 * time.Second

// importConsole verifies a browser billing request pasted as "Copy as cURL"
// before it replaces anything. The pasted text is never stored, logged or
// returned; only the session parts of it are kept, encrypted.
func (p *Portal) importConsole(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	var in struct {
		OrganizationID string `json:"organization_id"`
		Curl           string `json:"curl"`
	}
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if p.billing == nil {
		return core.Errf(http.StatusServiceUnavailable, "billing_session_unavailable", "Billing session import is not available.")
	}
	ctx, cancel := context.WithTimeout(r.Context(), billingReadWait)
	defer cancel()
	c, err := p.billing.Import(ctx, r.PathValue("id"), in.OrganizationID, in.Curl)
	if err != nil {
		return billingError(err)
	}
	a, err := p.st.GetAccount(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	// Only the outcome is audited; the pasted request never is.
	p.audit(r, s, "account.console_import", "account", a.ID, fmt.Sprintf("Imported a billing session for %s account %q", a.Provider, a.Name),
		ConsoleAuditDetails(c))
	v, err := p.viewAccount(r.Context(), a, p.healthMap())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"connection": c, "account": v})
	return nil
}

// billingError turns a failed import into a 400 with a fixed message that
// never echoes the pasted request.
func billingError(err error) error {
	var be *billingsession.Error
	if !errors.As(err, &be) {
		return err
	}
	code := be.Code
	if code == billingsession.CodeUnavailable {
		code = billingsession.CodeInvalidImport
	}
	return core.Errf(http.StatusBadRequest, code, "%s", billingsession.Message(be.Code))
}

func (p *Portal) disconnectConsole(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	a, err := p.st.GetAccount(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	before, err := p.st.ConsoleConnection(r.Context(), a.ID)
	if err != nil {
		return err
	}
	if err := p.st.DeleteConsoleConnection(r.Context(), a.ID); err != nil {
		return err
	}
	d := map[string]any{"was_connected": before != nil}
	if before != nil {
		d["organization_id"], d["status"] = before.OrganizationID, before.Status
	}
	p.audit(r, s, "account.console_disconnect", "account", a.ID, fmt.Sprintf("Disconnected the billing session of %s account %q", a.Provider, a.Name), d)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return nil
}

// ConsoleAuditDetails is what the audit log keeps of a billing-session
// import: the organization, status and balance read, never the session.
func ConsoleAuditDetails(c *store.ConsoleConnection) map[string]any {
	d := map[string]any{}
	if c == nil {
		return d
	}
	d["organization_id"], d["status"], d["error_code"] = c.OrganizationID, c.Status, c.ErrorCode
	if c.Snapshot != nil {
		d["available_usd"] = float64(c.Snapshot.Available(c.Snapshot.ObservedAt)) / 1e6
	}
	return d
}
