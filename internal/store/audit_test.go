package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestAuditAppendOnlyAndRedacted(t *testing.T) {
	s := newStore(t)
	c := withClock(s, mustTime(t, "2026-11-26T10:00:00Z"))
	secret := NewKeySecret()
	boss := Actor{Email: "Boss@Example.com", Role: "superadmin", Via: ViaPortal, IP: "10.0.0.1", UserAgent: "test-agent"}
	if err := s.RecordAudit(ctx, boss, "key.create", "key", "key_1", "Created key with "+secret, map[string]any{
		"name": "prod", "prefix": secret[:10], "secret": secret, "api_key": "sk-ant-abcdefghijklmnopqrstuvwxyz",
		"api_key_replaced": true, "has_session": true, "nested": []any{map[string]any{"note": "leaked " + secret}},
	}); err != nil {
		t.Fatal(err)
	}
	c.add(time.Second)
	if err := s.RecordAudit(ctx, Actor{Email: "ops@example.com", Role: "admin", Via: ViaTelegram}, "request.approve", "request", "req_1", "Approved", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordAudit(ctx, Actor{}, "account.console_import", "account", "acct_1", "CLI import", "plain"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordAudit(ctx, Actor{Via: "carrier-pigeon"}, "x", "", "", "", nil); err == nil {
		t.Fatal("unknown via accepted")
	}

	var dump strings.Builder
	rows, err := s.db.Query("SELECT summary || details FROM audit_events")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var v string
		rows.Scan(&v)
		dump.WriteString(v)
	}
	rows.Close()
	if strings.Contains(dump.String(), secret) || strings.Contains(dump.String(), "sk-ant-abcdefghijklmnop") {
		t.Fatalf("secret stored in the audit log: %s", dump.String())
	}

	all, more, err := s.ListAudit(ctx, AuditFilter{})
	if err != nil || more || len(all) != 3 {
		t.Fatalf("list = %d %v %v", len(all), more, err)
	}
	if all[0].Via != ViaSystem || all[1].Via != ViaTelegram || all[2].ActorEmail != "boss@example.com" || all[2].IP != "10.0.0.1" ||
		all[2].UserAgent != "test-agent" || all[2].At != mustTime(t, "2026-11-26T10:00:00Z").UnixMilli() {
		t.Fatalf("rows = %+v", all)
	}
	var d map[string]any
	if err := json.Unmarshal(all[2].Details, &d); err != nil {
		t.Fatal(err)
	}
	if d["secret"] != "[redacted]" || d["api_key"] != "[redacted]" || d["prefix"] != secret[:10] || d["api_key_replaced"] != true ||
		d["has_session"] != true || d["name"] != "prod" {
		t.Fatalf("details = %v", d)
	}
	if string(all[0].Details) != `{"value":"plain"}` {
		t.Fatalf("scalar details = %s", all[0].Details)
	}

	for _, tc := range []struct {
		f    AuditFilter
		want []string
		more bool
	}{
		{AuditFilter{Actor: "BOSS@example.com"}, []string{"key.create"}, false},
		{AuditFilter{ActionPrefix: "request."}, []string{"request.approve"}, false},
		{AuditFilter{ActionPrefix: "key.create"}, []string{"key.create"}, false},
		{AuditFilter{ActionPrefix: "key.c%"}, nil, false},
		{AuditFilter{TargetID: "acct_1"}, []string{"account.console_import"}, false},
		{AuditFilter{Limit: 1}, []string{"account.console_import"}, true},
		{AuditFilter{Before: all[0].ID, Limit: 1}, []string{"request.approve"}, true},
		{AuditFilter{Before: all[1].ID}, []string{"key.create"}, false},
	} {
		got, more, err := s.ListAudit(ctx, tc.f)
		if err != nil {
			t.Fatal(err)
		}
		var actions []string
		for _, e := range got {
			actions = append(actions, e.Action)
		}
		if strings.Join(actions, ",") != strings.Join(tc.want, ",") || more != tc.more {
			t.Errorf("%+v = %v more=%v, want %v more=%v", tc.f, actions, more, tc.want, tc.more)
		}
	}

	for _, q := range []string{"UPDATE audit_events SET summary = 'x'", "DELETE FROM audit_events", "DELETE FROM audit_events WHERE id = 1"} {
		if _, err := s.db.Exec(q); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s: err = %v", q, err)
		}
	}
	// Usage retention leaves the audit log alone.
	if _, err := s.PruneUsage(ctx, mustTime(t, "2030-01-01T00:00:00Z").UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s.db, "SELECT COUNT(*) FROM audit_events"); n != 3 {
		t.Fatalf("audit rows after prune = %d", n)
	}
}

func mustTime(t *testing.T, v string) time.Time {
	t.Helper()
	tm, err := time.Parse(time.RFC3339, v)
	if err != nil {
		t.Fatal(err)
	}
	return tm
}
