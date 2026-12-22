package telegram

import (
	"regexp"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // zone names resolve on hosts without a zone database

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// Times in messages read in the configured zone, with its abbreviation.
func TestMessageTimesUseTheConfiguredZone(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	filed := time.Date(2026, 3, 5, 14, 30, 0, 0, time.UTC).UnixMilli()
	decided := time.Date(2026, 7, 4, 2, 5, 0, 0, time.UTC).UnixMilli()
	q := store.AccessRequest{Kind: "key", Email: "alex@example.com", AppName: "Wiki", CreatedAt: filed, Status: "approved",
		DecidedBy: "ops@example.com", DecidedAt: &decided}
	k := store.APIKey{Name: "k", Prefix: "gw_abc", ExpiresAt: &decided}
	now := time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC) // already New Year's Eve evening in New York, 1 Jan in Tokyo
	for _, tc := range []struct {
		loc                              *time.Location
		filed, decided, expires, in7Days string
	}{
		{time.UTC, "5 Mar 2026 14:30 UTC", "4 Jul 2026 02:05 UTC", "4 Jul 2026", "7 Jan 2027"},
		{ny, "5 Mar 2026 09:30 EST", "3 Jul 2026 22:05 EDT", "3 Jul 2026", "7 Jan 2027"},
		{time.FixedZone("JST", 9*3600), "5 Mar 2026 23:30 JST", "4 Jul 2026 11:05 JST", "4 Jul 2026", "8 Jan 2027"},
	} {
		if got := requestHeader(q, tc.loc); !strings.HasSuffix(got, "\n<b>Filed:</b> "+tc.filed) {
			t.Errorf("%v: header = %q", tc.loc, got)
		}
		if got := decidedText(q, tc.loc); !strings.HasSuffix(got, "by ops@example.com · "+tc.decided) {
			t.Errorf("%v: decided = %q", tc.loc, got)
		}
		if got := secretText(q, store.App{Name: "Wiki"}, k, "s", SecretTTL, nil, tc.loc); !strings.Contains(got, "\n<b>Expires:</b> "+tc.expires+"\n") {
			t.Errorf("%v: key message = %q", tc.loc, got)
		}
		if got := expiryLabel("7d", now, tc.loc); got != "7 days (until "+tc.in7Days+")" {
			t.Errorf("%v: expiry label = %q", tc.loc, got)
		}
	}
}

// The bot shows UTC until SetTimezone, then the zone it was given.
func TestBotTimezone(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		loc  *time.Location
		want string
	}{{nil, `<b>Filed:</b> \d+ \w+ \d{4} \d\d:\d\d UTC$`}, {ny, `<b>Filed:</b> \d+ \w+ \d{4} \d\d:\d\d E[SD]T$`}} {
		f := newFixture(t)
		f.svc.SetTimezone(tc.loc) // nil keeps the default
		q, err := f.st.CreateAccessRequest(ctx, memMail, "key", f.app.ID, "", "for the docs search")
		if err != nil {
			t.Fatal(err)
		}
		f.svc.notify(ctx, q.ID)
		sent := f.tg.take("sendMessage")
		if len(sent) == 0 {
			t.Fatal("no request message")
		}
		for _, c := range sent {
			if text := c.Params["text"].(string); !regexp.MustCompile(tc.want).MatchString(text) {
				t.Errorf("%v: message = %q", tc.loc, text)
			}
		}
	}
}
