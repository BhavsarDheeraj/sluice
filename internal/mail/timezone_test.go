package mail

import (
	"regexp"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // zone names resolve on hosts without a zone database

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// Times in the email read in the configured zone, with its abbreviation.
func TestEmailTimesUseTheConfiguredZone(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	winter := time.Date(2026, 3, 5, 14, 30, 0, 0, time.UTC).UnixMilli()
	summer := time.Date(2026, 7, 4, 2, 5, 0, 0, time.UTC).UnixMilli()
	e := keyEmail{Request: store.AccessRequest{Email: "alex@example.com"}, App: store.App{Name: "Studio"},
		Key: store.APIKey{Name: "k", Prefix: "gw_abc", CreatedAt: winter, ExpiresAt: &summer}, Secret: "gw_abc_secret"}
	for _, tc := range []struct {
		loc               *time.Location
		approved, expires string
	}{
		{nil, "5 Mar 2026, 14:30 UTC", "4 Jul 2026, 02:05 UTC"}, // the default
		{time.UTC, "5 Mar 2026, 14:30 UTC", "4 Jul 2026, 02:05 UTC"},
		{ny, "5 Mar 2026, 09:30 EST", "3 Jul 2026, 22:05 EDT"},
	} {
		e.Loc = tc.loc
		m := renderKeyEmail(e)
		for _, body := range []string{m.Text, m.HTML} {
			if !strings.Contains(body, tc.approved) || !strings.Contains(body, tc.expires) || strings.Contains(body, "IST") {
				t.Errorf("%v: want %q and %q in:\n%s", tc.loc, tc.approved, tc.expires, body)
			}
		}
		if !strings.Contains(m.Text, "Approved: "+tc.approved+"\n") || !strings.Contains(m.Text, "Expires: "+tc.expires+"\n") {
			t.Errorf("%v: text rows wrong:\n%s", tc.loc, m.Text)
		}
	}
}

// The notifier passes its zone on: UTC unless SetTimezone says otherwise.
func TestNotifierTimezone(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		loc  *time.Location
		want string
	}{{nil, `Approved: \d+ \w+ \d{4}, \d\d:\d\d UTC\n`}, {ny, `Approved: \d+ \w+ \d{4}, \d\d:\d\d E[SD]T\n`}} {
		f := setup(t)
		f.n.SetTimezone(tc.loc) // nil keeps the default
		stop := f.run(t)
		f.n.KeyIssued(t.Context(), f.q, f.sec, store.Actor{Email: "nina@example.com", Role: "admin"})
		waitFor(t, func() bool { return len(f.audits(t)) == 1 })
		stop()
		sent, _, _ := f.acs.snapshot()
		if len(sent) != 1 || !regexp.MustCompile(tc.want).MatchString(sent[0].Content.PlainText) {
			t.Errorf("%v: text lacks %s:\n%+v", tc.loc, tc.want, sent)
		}
	}
}
