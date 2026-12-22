package testupstream

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func consoleGet(t *testing.T, s *Server, path string, h map[string]string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", s.URL()+path, nil)
	for k, v := range h {
		req.Header.Set(k, v)
	}
	c := s.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func TestFakeBillingConsoles(t *testing.T) {
	s := New()
	defer s.Close()
	const org = "11111111-2222-4333-8444-555555555555"
	post := func(body string) int {
		res, err := http.Post(s.URL()+"/_billing_session", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if st := post(`{"provider":"google"}`); st != 400 {
		t.Fatalf("bad provider = %d", st)
	}
	if res, _ := consoleGet(t, s, "/settings/billing", map[string]string{"Cookie": "sessionKey=x"}); res.StatusCode != 302 {
		t.Fatalf("unscripted console = %d", res.StatusCode)
	}
	if st := post(`{"provider":"anthropic","organization":"` + org + `","session":"sk-fake","balance_usd":3,"rotate":true}`); st != 204 {
		t.Fatalf("control = %d", st)
	}
	res, body := consoleGet(t, s, "/settings/organization", map[string]string{"Cookie": "sessionKey=sk-fake"})
	if res.StatusCode != 200 || !strings.Contains(body, org) || len(res.Cookies()) != 1 || res.Cookies()[0].Value != s.CurrentSession("anthropic") {
		t.Fatalf("organization page = %d %v", res.StatusCode, res.Cookies())
	}
	if res, _ := consoleGet(t, s, "/settings/billing", map[string]string{"Cookie": "sessionKey=sk-fake"}); res.StatusCode != 302 {
		t.Fatal("the rotated-out cookie still works")
	}
	res, body = consoleGet(t, s, "/settings/billing", map[string]string{"Cookie": "sessionKey=" + s.CurrentSession("anthropic")})
	if res.StatusCode != 200 || !strings.Contains(body, "self.__next_f.push") || !strings.Contains(body, "promo_tranches") {
		t.Fatalf("billing page = %d", res.StatusCode)
	}
	if res, body := consoleGet(t, s, "/api/organizations/"+org+"/invoiced_balance", map[string]string{"Cookie": "sessionKey=" + s.CurrentSession("anthropic")}); res.StatusCode != 200 || body != `{"amount":64,"currency":"USD"}` {
		t.Fatalf("invoiced = %d %s", res.StatusCode, body)
	}
	if res, _ := consoleGet(t, s, "/api/organizations/"+org+"/prepaid/credits", map[string]string{"Cookie": "sessionKey=" + s.CurrentSession("anthropic")}); res.StatusCode != 404 {
		t.Fatal("JSON route served without json_route")
	}

	post(`{"provider":"openai","organization":"org-Fake12345678","session":"sess-fake-token","balance_usd":12.5}`)
	h := map[string]string{"Authorization": "Bearer sess-fake-token", "OpenAI-Organization": "org-Fake12345678"}
	for _, path := range []string{"/dashboard/billing/credit_grants", OpenAICreditGrantsPath} {
		res, body := consoleGet(t, s, path, h)
		if res.StatusCode != 200 || !strings.Contains(body, `"total_available":12.5`) || res.Header.Get("OpenAI-Organization") != "org-Fake12345678" {
			t.Fatalf("%s = %d %s", path, res.StatusCode, body)
		}
	}
	if res, _ := consoleGet(t, s, "/dashboard/billing/credit_grants", map[string]string{"Authorization": "Bearer sess-other"}); res.StatusCode != 401 {
		t.Fatal("wrong session accepted")
	}
	post(`{"provider":"openai","organization":"org-Fake12345678","session":"sess-fake-token","challenge":true}`)
	if res, _ := consoleGet(t, s, "/dashboard/billing/credit_grants", h); res.StatusCode != 403 || res.Header.Get("Cf-Mitigated") != "challenge" {
		t.Fatalf("challenge = %d", res.StatusCode)
	}
	s.Reset()
	if s.CurrentSession("openai") != "" {
		t.Fatal("reset kept the billing consoles")
	}
}
