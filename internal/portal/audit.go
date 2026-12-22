package portal

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// ---------- audit log ----------
//
// Every successful mutation, sign-in, sign-out and refused sign-in is
// appended to audit_events. Store mutations each commit their own
// transaction, so the row is written right after the change commits, on a
// context the client cannot cancel. If that write fails the change stands and
// the full entry is logged at error level instead: an audit hiccup must not
// turn a committed change into an error the user would retry.

const auditWriteTimeout = 5 * time.Second

// actorOf is the signed-in portal user behind r.
func actorOf(r *http.Request, s *store.Session) store.Actor {
	a := store.Actor{Via: store.ViaPortal, IP: clientIP(r), UserAgent: r.UserAgent()}
	if s != nil {
		a.Email, a.Role = s.Email, s.Role
	}
	return a
}

// record appends an audit row for a, logging instead of failing when the row
// cannot be written. Other channels (a Telegram bot, background jobs) call it
// with their own Actor.Via.
func (p *Portal) record(ctx context.Context, a store.Actor, action, targetType, targetID, summary string, details any) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), auditWriteTimeout)
	defer cancel()
	if err := p.st.RecordAudit(ctx, a, action, targetType, targetID, summary, details); err != nil {
		p.log.Error("audit: could not record event", "err", err, "action", action, "actor", a.Email, "role", a.Role,
			"via", a.Via, "target_type", targetType, "target_id", targetID, "summary", summary)
	}
}

// audit records a successful portal mutation by the session's user.
func (p *Portal) audit(r *http.Request, s *store.Session, action, targetType, targetID, summary string, details any) {
	p.record(r.Context(), actorOf(r, s), action, targetType, targetID, summary, details)
}

// fields flattens a record to its JSON fields, minus skip. Money held in
// micros is shown in USD (monthly_budget_micros -> monthly_budget_usd).
func fields(v any, skip ...string) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return map[string]any{}
	}
	out := map[string]any{}
	for k, x := range m {
		if slices.Contains(skip, k) {
			continue
		}
		if name, ok := strings.CutSuffix(k, "_micros"); ok {
			if n, isNum := x.(float64); isNum {
				x = n / 1e6
			}
			k = name + "_usd"
		}
		out[k] = x
	}
	return out
}

// changes lists the fields that differ between two snapshots of a record as
// {"field": {"from": old, "to": new}}.
func changes(before, after any, skip ...string) map[string]any {
	b, a := fields(before, skip...), fields(after, skip...)
	out := map[string]any{}
	for k, v := range a {
		if old, ok := b[k]; !ok || !reflect.DeepEqual(old, v) {
			out[k] = map[string]any{"from": b[k], "to": v}
		}
	}
	for k, old := range b {
		if _, ok := a[k]; !ok {
			out[k] = map[string]any{"from": old, "to": nil}
		}
	}
	return out
}

// changedNames lists changed fields for a one-line summary.
func changedNames(c map[string]any) string {
	if len(c) == 0 {
		return "no changes"
	}
	names := make([]string, 0, len(c))
	for k := range c {
		names = append(names, k)
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// Runtime fields that change on their own and say nothing about who changed what.
var (
	keySkip     = []string{"id", "created_at", "last_used_at"}
	appSkip     = []string{"id", "created_at"}
	userSkip    = []string{"id", "created_at"}
	accountSkip = []string{"id", "created_at", "status", "status_reason", "status_until", "last_error", "last_error_at", "last_used_at",
		"credit_set_at", "provider_spend_micros", "provider_spend_through", "credit_synced_at", "credit_sync_error"}
	aliasSkip = []string{"updated_at"}
	priceSkip = []string{"updated_at"}
)

// auditLog serves GET /admin/api/audit to admins and the superadmin:
// ?actor=<email>&action=<prefix>&target_id=<id>&before=<id>&limit=<1..200>.
func (p *Portal) auditLog(w http.ResponseWriter, r *http.Request, _ *store.Session) error {
	q := r.URL.Query()
	f := store.AuditFilter{Actor: strings.TrimSpace(q.Get("actor")), ActionPrefix: strings.TrimSpace(q.Get("action")),
		TargetID: strings.TrimSpace(q.Get("target_id")), Limit: 50}
	bad := core.Errf(http.StatusBadRequest, "invalid_filter", "Choose a valid cursor and page size.")
	if v := q.Get("before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return bad
		}
		f.Before = n
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 200 {
			return bad
		}
		f.Limit = n
	}
	if len(f.Actor) > 254 || len(f.ActionPrefix) > 64 || len(f.TargetID) > 200 {
		return bad
	}
	events, more, err := p.st.ListAudit(r.Context(), f)
	if err != nil {
		return err
	}
	res := map[string]any{"events": events, "has_more": more}
	if more && len(events) > 0 {
		res["next_before"] = events[len(events)-1].ID
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}
