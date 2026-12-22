package billingsession

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

func fakeConsole(t *testing.T) *testupstream.Server {
	t.Helper()
	f := testupstream.New()
	t.Cleanup(f.Close)
	return f
}

func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

func anthropicSession(t *testing.T, origin, cookie string) *Session {
	t.Helper()
	s, err := ParseCurl(curl(origin+"/settings/billing", "cookie: sessionKey="+cookie+"; __cf_bm=x", "user-agent: UA-test"), "anthropic", org, origin)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestReadAnthropicBillingPageAndRotation(t *testing.T) {
	f := fakeConsole(t)
	f.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: org, Session: "sk-ant-sid-fake-good", BalanceUSD: 204.99, Rotate: true})
	s := anthropicSession(t, f.URL(), "sk-ant-sid-fake-good")
	snap, err := Read(t.Context(), nil, s, org)
	if err != nil {
		t.Fatal(err)
	}
	// $5.00 purchased plus $199.99 API credit; a Claude Code-only grant is excluded.
	if snap.PurchasedMicros != 5_000_000 || snap.UnpaidMicros != 640_000 || snap.OrganizationID != org || snap.Available(time.Now().UnixMilli()) != 204_990_000 || len(snap.Promotions) != 2 {
		t.Fatalf("snapshot = %+v", snap)
	}
	var paths []string
	for _, r := range f.Requests("anthropic") {
		paths = append(paths, r.Path)
		if r.Header.Get("User-Agent") != "UA-test" || !strings.Contains(r.Header.Get("Cookie"), "__cf_bm=x") {
			t.Fatalf("request headers: %v", r.Header)
		}
	}
	if want := "/api/organizations/" + org + "/prepaid/credits /settings/organization /settings/billing /api/organizations/" + org + "/invoiced_balance"; strings.Join(paths, " ") != want {
		t.Fatalf("paths = %v", paths)
	}
	// Every response rotated the cookie; the session holds the last one,
	// which alone works for the next read.
	cur := f.CurrentSession("anthropic")
	if got := cookieValue(s, "sessionKey"); got != cur || cur == "sk-ant-sid-fake-good" {
		t.Fatalf("rotated cookie = %q, want %q", got, cur)
	}
	if _, err := Read(t.Context(), nil, s, org); err != nil {
		t.Fatal("read with the rotated cookie:", err)
	}
	_, err = Read(t.Context(), nil, anthropicSession(t, f.URL(), "sk-ant-sid-fake-good"), org)
	wantCode(t, err, CodeLoginRequired)
}

func cookieValue(s *Session, name string) string {
	for _, c := range s.Cookies {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

func TestReadAnthropicJSONRoute(t *testing.T) {
	f := fakeConsole(t)
	f.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: org, Session: "sk-ant-sid-fake", BalanceUSD: 12, JSONRoute: true})
	snap, err := Read(t.Context(), nil, anthropicSession(t, f.URL(), "sk-ant-sid-fake"), org)
	if err != nil || snap.Available(time.Now().UnixMilli()) != 12_000_000 {
		t.Fatalf("snapshot = %+v %v", snap, err)
	}
	for _, r := range f.Requests("anthropic") {
		if strings.HasPrefix(r.Path, "/settings/") {
			t.Fatal("the JSON route answered; pages were fetched anyway")
		}
	}
	// Another organization's session is not read as this one's.
	f.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: "99999999-2222-4333-8444-555555555555", Session: "sk-ant-sid-fake", BalanceUSD: 12})
	_, err = Read(t.Context(), nil, anthropicSession(t, f.URL(), "sk-ant-sid-fake"), org)
	wantCode(t, err, CodeOrganizationMismatch)
}

func TestReadBotChallengeIsBlocked(t *testing.T) {
	f := fakeConsole(t)
	f.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: org, Session: "x", Challenge: true})
	_, err := Read(t.Context(), nil, anthropicSession(t, f.URL(), "x"), org)
	wantCode(t, err, CodeBlocked)
	origin := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(403)
		w.Write([]byte("<title>Attention Required! | Cloudflare</title>"))
	})
	_, err = Read(t.Context(), nil, anthropicSession(t, origin, "x"), org)
	wantCode(t, err, CodeBlocked)
}

func TestReadOpenAICreditGrants(t *testing.T) {
	f := fakeConsole(t)
	f.SetBillingSession("openai", &testupstream.BillingSession{Organization: oaOrg, Session: "sess-fakeabcdefghij", BalanceUSD: 12.345})
	s, err := ParseCurl(curl(f.URL()+"/v1/dashboard/billing/subscription", "authorization: Bearer sess-fakeabcdefghij"), "openai", oaOrg, f.URL())
	if err != nil {
		t.Fatal(err)
	}
	snap, err := Read(t.Context(), nil, s, oaOrg)
	if err != nil || snap.PurchasedMicros != 12_345_000 || snap.OrganizationID != oaOrg || snap.Promotions == nil || snap.UnpaidMicros != 0 {
		t.Fatalf("snapshot = %+v %v", snap, err)
	}
	if reqs := f.Requests("openai"); len(reqs) != 1 || reqs[0].Path != "/dashboard/billing/credit_grants" {
		t.Fatalf("requests = %v", reqs)
	}
	f.SetBillingSession("openai", &testupstream.BillingSession{Organization: oaOrg, Session: "sess-other-session"})
	_, err = Read(t.Context(), nil, s, oaOrg)
	wantCode(t, err, CodeLoginRequired)

	// The /v1 route is the fallback; a different organization is refused.
	var seen []string
	origin := serve(t, func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path)
		if r.URL.Path != "/v1/dashboard/billing/credit_grants" {
			w.WriteHeader(404)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Openai-Organization", r.URL.Query().Get("org"))
		w.Write([]byte(`{"total_available":1.5,"currency":"usd"}`))
	})
	s.Origin = origin
	if snap, err := Read(t.Context(), nil, s, oaOrg); err != nil || snap.PurchasedMicros != 1_500_000 || len(seen) != 2 {
		t.Fatalf("fallback: %+v %v %v", snap, err, seen)
	}
	origin = serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Openai-Organization", "org-Someone1234")
		w.Write([]byte(`{"total_available":1.5}`))
	})
	s.Origin = origin
	_, err = Read(t.Context(), nil, s, oaOrg)
	wantCode(t, err, CodeOrganizationMismatch)
	// Live OpenAI answers with the organization's slug, which is not an id.
	origin = serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Openai-Organization", "acme-technologies")
		w.Write([]byte(`{"total_available":2.25}`))
	})
	s.Origin = origin
	if snap, err := Read(t.Context(), nil, s, oaOrg); err != nil || snap.PurchasedMicros != 2_250_000 {
		t.Fatalf("slug header: %+v %v", snap, err)
	}
	for _, body := range []string{`{"total_used":1}`, `{"total_available":-1}`, `{"total_available":"5"}`, `{"total_available":1e10}`, `{"total_available":1,"currency":"eur"}`, `[1]`, `null`, `{`} {
		origin = serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(body))
		})
		s.Origin = origin
		_, err = Read(t.Context(), nil, s, oaOrg)
		wantCode(t, err, CodeLayoutChanged)
	}
}

func TestReadFailureCodes(t *testing.T) {
	defer func(r, a time.Duration) { callTimeout, readTimeout = r, a }(callTimeout, readTimeout)
	callTimeout, readTimeout = 200*time.Millisecond, time.Second
	for name, tc := range map[string]struct {
		h    http.HandlerFunc
		code string
	}{
		"redirect is not followed": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/login", http.StatusFound)
		}, CodeLoginRequired},
		"401": {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }, CodeLoginRequired},
		"partial Flight data": {func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/settings/") {
				w.Write([]byte("<body>Organization ID: " + org + "</body><script>" + flightScripts(parseJSON([]byte(billingFixture)))[0] + "</script>"))
				return
			}
			if strings.HasSuffix(r.URL.Path, "/prepaid/credits") {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html>Log in</html>"))
		}, CodeLayoutChanged},
		"login page": {func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/prepaid/credits") {
				w.WriteHeader(404)
				return
			}
			w.Write([]byte("<button>Continue with Google</button>"))
		}, CodeLoginRequired},
		"server error": {func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(502) }, CodeUnavailable},
		"oversized page": {func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/prepaid/credits") {
				w.WriteHeader(404)
				return
			}
			w.Write([]byte(strings.Repeat("x", maxHTMLBody+1)))
		}, CodeLayoutChanged},
		"slow": {func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		}, CodeTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Read(t.Context(), nil, anthropicSession(t, serve(t, tc.h), "x"), org)
			wantCode(t, err, tc.code)
		})
	}
	// The invoiced_balance route must be JSON.
	origin := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/prepaid/credits") {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(billingFixture))
			return
		}
		w.Write([]byte("<html>Log in</html>"))
	})
	_, err := Read(t.Context(), nil, anthropicSession(t, origin, "x"), org)
	wantCode(t, err, CodeLoginRequired)
	// A cancelled context reports a timeout.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = Read(ctx, nil, anthropicSession(t, origin, "x"), org)
	wantCode(t, err, CodeTimeout)
}

func TestReadCookieUpdates(t *testing.T) {
	origin := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "__cf_bm", Value: "", MaxAge: -1})
		http.SetCookie(w, &http.Cookie{Name: "fresh", Value: "1"})
		http.SetCookie(w, &http.Cookie{Name: "foreign", Value: "1", Domain: "evil.example"})
		http.SetCookie(w, &http.Cookie{Name: "old", Value: "1", Expires: time.Unix(1, 0)})
		// A same-named cookie on a sub-path must not replace the root session cookie.
		http.SetCookie(w, &http.Cookie{Name: "sessionKey", Value: "narrow", Path: "/api/x"})
		http.SetCookie(w, &http.Cookie{Name: "scoped", Value: "1", Path: "/settings"})
		w.WriteHeader(401)
	})
	s := anthropicSession(t, origin, "keep")
	_, err := Read(t.Context(), nil, s, org)
	wantCode(t, err, CodeLoginRequired)
	if want := []Cookie{{"sessionKey", "keep"}, {"fresh", "1"}}; len(s.Cookies) != 2 || s.Cookies[0] != want[0] || s.Cookies[1] != want[1] {
		t.Fatalf("cookies = %v", s.Cookies)
	}
}

func TestReadRefusesUnsafeOrigins(t *testing.T) {
	for _, origin := range []string{"http://example.com", "https://x.example/path", "", "javascript:alert(1)"} {
		_, err := Read(t.Context(), nil, &Session{Provider: "anthropic", Origin: origin, Cookies: []Cookie{{"a", "b"}}}, org)
		wantCode(t, err, CodeInvalidImport)
	}
	_, err := Read(t.Context(), nil, &Session{Provider: "google", Origin: AnthropicOrigin}, org)
	wantCode(t, err, CodeInvalidImport)
}
