package store

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
)

// Audit channels: where an audited action came from.
const (
	ViaPortal   = "portal"
	ViaTelegram = "telegram"
	ViaSystem   = "system"
	ViaCLI      = "cli"
)

// Actor is who performed an audited action, and from where. Role is the
// portal role at the time (superadmin, admin or member), or "" when unknown
// (a refused sign-in, the server CLI).
type Actor struct {
	Email     string
	Role      string
	Via       string // ViaPortal, ViaTelegram, ViaSystem or ViaCLI
	IP        string
	UserAgent string
}

// AuditEvent is one row of the append-only audit log. Details is a JSON
// object (before/after of changed fields, limits, expiry, models, budget);
// it never holds secrets.
type AuditEvent struct {
	ID         int64           `json:"id"`
	At         int64           `json:"at"` // ms epoch
	ActorEmail string          `json:"actor_email"`
	ActorRole  string          `json:"actor_role"`
	Via        string          `json:"via"`
	Action     string          `json:"action"`
	TargetType string          `json:"target_type"`
	TargetID   string          `json:"target_id"`
	Summary    string          `json:"summary"`
	Details    json.RawMessage `json:"details"`
	IP         string          `json:"ip"`
	UserAgent  string          `json:"user_agent"`
}

// AuditFilter selects audit rows for ListAudit, newest first.
type AuditFilter struct {
	Actor        string // exact actor email, case-insensitive
	ActionPrefix string // "key." or a whole action such as "key.create"
	TargetID     string
	Before       int64 // cursor: only rows with id < Before (0 = newest)
	Limit        int   // 1..200, default 50
}

// auditDDL is the append-only audit log. Ids only grow (AUTOINCREMENT), so
// they double as the paging cursor; the triggers refuse every UPDATE and
// DELETE, so not even a bug in this binary can rewrite history. Rows are kept
// for ever (usage retention does not touch them).
const auditDDL = `
CREATE TABLE IF NOT EXISTS audit_events (id INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL,
  actor_email TEXT NOT NULL DEFAULT '' COLLATE NOCASE, actor_role TEXT NOT NULL DEFAULT '',
  via TEXT NOT NULL CHECK(via IN ('portal','telegram','system','cli')), action TEXT NOT NULL,
  target_type TEXT NOT NULL DEFAULT '', target_id TEXT NOT NULL DEFAULT '', summary TEXT NOT NULL DEFAULT '',
  details TEXT NOT NULL DEFAULT '{}', ip TEXT NOT NULL DEFAULT '', user_agent TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS audit_events_at ON audit_events(at);
CREATE INDEX IF NOT EXISTS audit_events_actor ON audit_events(actor_email, id);
CREATE TRIGGER IF NOT EXISTS audit_events_no_update BEFORE UPDATE ON audit_events
  BEGIN SELECT RAISE(ABORT, 'audit_events is append-only'); END;
CREATE TRIGGER IF NOT EXISTS audit_events_no_delete BEFORE DELETE ON audit_events
  BEGIN SELECT RAISE(ABORT, 'audit_events is append-only'); END;`

const maxAuditDetails = 16 << 10

// secretValue matches gateway key secrets (gw_ + 43 chars; the 10-char
// prefix shown in the console stays readable) and provider API keys.
var secretValue = regexp.MustCompile(`(gw_|sk-)[A-Za-z0-9_\-]{16,}`)

// secretField reports whether a details key names secret material. Only
// string values under such keys are redacted, so flags like has_session or
// api_key_replaced stay readable.
func secretField(k string) bool {
	k = strings.ToLower(k)
	for _, s := range []string{"secret", "password", "token", "cookie", "csrf", "curl", "encrypted", "api_key", "admin_key",
		"session", "authorization", "key_hash", "credential"} {
		if strings.Contains(k, s) {
			return true
		}
	}
	return false
}

// scrub redacts secret-looking values anywhere in v (decoded JSON).
func scrub(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if s, ok := x.(string); ok && s != "" && secretField(k) {
				t[k] = "[redacted]"
				continue
			}
			t[k] = scrub(x)
		}
	case []any:
		for i, x := range t {
			t[i] = scrub(x)
		}
	case string:
		return secretValue.ReplaceAllString(t, "[redacted]")
	}
	return v
}

// auditDetails encodes details as a JSON object with secrets redacted.
func auditDetails(details any) (string, error) {
	if details == nil {
		return "{}", nil
	}
	b, err := json.Marshal(details)
	if err != nil {
		return "", err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return "", err
	}
	if _, ok := v.(map[string]any); !ok {
		v = map[string]any{"value": v}
	}
	if b, err = json.Marshal(scrub(v)); err != nil {
		return "", err
	}
	if len(b) > maxAuditDetails {
		return `{"truncated":true}`, nil
	}
	return string(b), nil
}

// RecordAudit appends one row to the audit log. details is any
// JSON-encodable value (normally a map); keys that name secret material and
// values shaped like API keys are redacted before it is stored, but callers
// must still never pass secrets. Rows cannot be edited or deleted.
func (s *Store) RecordAudit(ctx context.Context, a Actor, action, targetType, targetID, summary string, details any) error {
	d, err := auditDetails(details)
	if err != nil {
		return err
	}
	if a.Via == "" {
		a.Via = ViaSystem
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO audit_events (at, actor_email, actor_role, via, action, target_type, target_id,
		summary, details, ip, user_agent) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.ms(), clip(normEmail(a.Email), 254), clip(a.Role, 32), a.Via, clip(action, 64), clip(targetType, 32), clip(targetID, 200),
		clip(secretValue.ReplaceAllString(summary, "[redacted]"), 500), d, clip(a.IP, 64), clip(a.UserAgent, 300))
	return err
}

// ListAudit returns audit rows newest first, and whether older rows match.
func (s *Store) ListAudit(ctx context.Context, f AuditFilter) ([]AuditEvent, bool, error) {
	if f.Limit <= 0 {
		f.Limit = 50
	}
	if f.Limit > 200 {
		f.Limit = 200
	}
	q := `SELECT id, at, actor_email, actor_role, via, action, target_type, target_id, summary, details, ip, user_agent
		FROM audit_events WHERE 1 = 1`
	var args []any
	if f.Actor != "" {
		q += " AND actor_email = ?"
		args = append(args, normEmail(f.Actor))
	}
	if f.ActionPrefix != "" {
		q += " AND substr(action, 1, ?) = ?"
		args = append(args, len(f.ActionPrefix), f.ActionPrefix)
	}
	if f.TargetID != "" {
		q += " AND target_id = ?"
		args = append(args, f.TargetID)
	}
	if f.Before > 0 {
		q += " AND id < ?"
		args = append(args, f.Before)
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, f.Limit+1)
	rows, err := queryAll(ctx, s.rdb, func(r scanner) (AuditEvent, error) {
		var e AuditEvent
		var details string
		err := r.Scan(&e.ID, &e.At, &e.ActorEmail, &e.ActorRole, &e.Via, &e.Action, &e.TargetType, &e.TargetID,
			&e.Summary, &details, &e.IP, &e.UserAgent)
		e.Details = json.RawMessage(details)
		return e, err
	}, q, args...)
	if err != nil {
		return nil, false, err
	}
	more := len(rows) > f.Limit
	if more {
		rows = rows[:f.Limit]
	}
	if rows == nil {
		rows = []AuditEvent{}
	}
	return rows, more, nil
}
