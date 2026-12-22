package portal

import (
	"fmt"
	"net/http"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// ---------- access requests ----------
//
// Members ask for a key on an existing app, or for a new app. An admin
// approves (issuing the key, and creating the app if asked) or rejects. The
// requester then reads the key, with its expiry, on their requests page.

func (p *Portal) createRequest(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	var b struct {
		Kind    string `json:"kind"`
		AppID   string `json:"app_id"`
		AppName string `json:"app_name"`
		Reason  string `json:"reason"`
	}
	if err := decode(w, r, &b); err != nil {
		return err
	}
	q, err := p.st.CreateAccessRequest(r.Context(), s.Email, b.Kind, b.AppID, b.AppName, b.Reason)
	if err != nil {
		return err
	}
	p.log.Info("access request filed", "request_id", q.ID, "email", q.Email, "kind", q.Kind, "app_id", q.AppID)
	p.audit(r, s, "request.create", "request", q.ID, requestSummary("Requested", q),
		map[string]any{"kind": q.Kind, "app_id": q.AppID, "app_name": q.AppName, "reason": q.Reason})
	p.requestFiled(q)
	writeJSON(w, http.StatusCreated, q)
	return nil
}

func (p *Portal) cancelRequest(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	q, err := p.st.CancelAccessRequest(r.Context(), r.PathValue("id"), s.Email)
	if err != nil {
		return err
	}
	p.audit(r, s, "request.cancel", "request", q.ID, requestSummary("Withdrew request for", q), map[string]any{"kind": q.Kind, "app_id": q.AppID})
	p.requestDecided(q.ID)
	writeJSON(w, http.StatusOK, q)
	return nil
}

// requestSecret shows the requester the key an admin issued for them.
func (p *Portal) requestSecret(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	secret, err := p.st.RequestSecret(r.Context(), r.PathValue("id"), s.Email)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]string{"secret": secret})
	return nil
}

type approveBody struct {
	AppID         string        `json:"app_id"`
	NewApp        *appBody      `json:"new_app"`
	KeyName       string        `json:"key_name"`
	Budget        usdOpt        `json:"monthly_budget_usd"`
	RPMLimit      opt[int]      `json:"rpm_limit"`
	AllowedModels opt[[]string] `json:"allowed_models"`
	ExpiresAt     opt[int64]    `json:"expires_at"` // ms epoch; null = never
	Note          string        `json:"note"`
}

func (p *Portal) approveRequest(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	var b approveBody
	if err := decode(w, r, &b); err != nil {
		return err
	}
	budget, err := b.Budget.microsPtr("monthly_budget_usd")
	if err != nil {
		return err
	}
	in := store.ApproveInput{AppID: b.AppID, KeyName: b.KeyName, MonthlyBudgetMicros: budget, Note: b.Note}
	if b.NewApp != nil {
		app, err := b.NewApp.input()
		if err != nil {
			return err
		}
		if app.Name == nil || app.DefaultModel == nil {
			return invalidParam("new_app", "A new app needs a name and a default model.")
		}
		in.NewApp = &app
	}
	if b.ExpiresAt.Set && !b.ExpiresAt.Null {
		in.ExpiresAt = &b.ExpiresAt.V
	}
	if b.RPMLimit.Set && !b.RPMLimit.Null {
		in.RPMLimit = &b.RPMLimit.V
	}
	if b.AllowedModels.Set && !b.AllowedModels.Null {
		in.AllowedModels = append([]string{}, b.AllowedModels.V...)
	}
	q, secret, err := p.st.ApproveAccessRequest(r.Context(), r.PathValue("id"), s.Email, in)
	if err != nil {
		return err
	}
	p.log.Info("access request approved", "request_id", q.ID, "email", q.Email, "by", s.Email, "app_id", q.AppID, "key_id", q.KeyID)
	d := ApproveAuditDetails(q, in)
	if k, err := p.st.GetKey(r.Context(), q.KeyID); err == nil {
		d["key_name"], d["key_prefix"] = k.Name, k.Prefix
	}
	p.audit(r, s, "request.approve", "request", q.ID, fmt.Sprintf("Approved %s's request: key on %s", q.Email, p.appLabel(r.Context(), q.AppID)), d)
	p.requestDecided(q.ID)
	emailed := []string{}
	if p.mailer != nil {
		if to := p.mailer.KeyIssued(r.Context(), q, secret, actorOf(r, s)); to != nil {
			emailed = to
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"request": q, "secret": secret, "emailed_to": emailed})
	return nil
}

func (p *Portal) rejectRequest(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	var b struct {
		Note string `json:"note"`
	}
	if err := decode(w, r, &b); err != nil {
		return err
	}
	q, err := p.st.RejectAccessRequest(r.Context(), r.PathValue("id"), s.Email, b.Note)
	if err != nil {
		return err
	}
	p.log.Info("access request rejected", "request_id", q.ID, "email", q.Email, "by", s.Email)
	p.audit(r, s, "request.reject", "request", q.ID, fmt.Sprintf("Rejected %s's request", q.Email),
		map[string]any{"requester": q.Email, "kind": q.Kind, "app_id": q.AppID, "app_name": q.AppName, "note": q.DecisionNote})
	p.requestDecided(q.ID)
	writeJSON(w, http.StatusOK, q)
	return nil
}

// catalogApp is what a member sees of every active app when choosing one to
// request a key for.
type catalogApp struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	DefaultModel string `json:"default_model"`
}

func appCatalog(apps []store.App) []catalogApp {
	out := []catalogApp{}
	for _, a := range apps {
		if a.Active {
			out = append(out, catalogApp{a.ID, a.Name, a.Description, a.DefaultModel})
		}
	}
	return out
}

func requestSummary(verb string, q store.AccessRequest) string {
	if q.Kind == "app" {
		return fmt.Sprintf("%s new app %q", verb, q.AppName)
	}
	return fmt.Sprintf("%s a key on %q", verb, q.AppName)
}

// ApproveAuditDetails is what the audit log keeps of an approval: who asked,
// where the key went and its limits and expiry, never the key's secret.
func ApproveAuditDetails(q store.AccessRequest, in store.ApproveInput) map[string]any {
	d := map[string]any{"requester": q.Email, "kind": q.Kind, "app_id": q.AppID, "key_id": q.KeyID, "key_name": in.KeyName,
		"monthly_budget_usd": nil, "rpm_limit": in.RPMLimit, "allowed_models": in.AllowedModels, "expires_at": in.ExpiresAt, "note": q.DecisionNote}
	if in.MonthlyBudgetMicros != nil {
		d["monthly_budget_usd"] = usd(*in.MonthlyBudgetMicros)
	}
	if in.NewApp != nil {
		d["new_app"] = true
		if in.NewApp.Name != nil {
			d["new_app_name"] = *in.NewApp.Name
		}
		if in.NewApp.DefaultModel != nil {
			d["new_app_default_model"] = *in.NewApp.DefaultModel
		}
	}
	return d
}
