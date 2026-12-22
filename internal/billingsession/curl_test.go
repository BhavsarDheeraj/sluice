package billingsession

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

const (
	org      = "11111111-2222-4333-8444-555555555555"
	oaOrg    = "org-AbCdEf123456"
	anOrigin = "https://platform.claude.com"
	oaOrigin = "https://api.openai.com"
)

// curl builds a "Copy as cURL (bash)" text the way browsers format it.
func curl(url string, headers ...string) string {
	var b strings.Builder
	b.WriteString("curl '" + url + "'")
	for _, h := range headers {
		b.WriteString(" \\\n  -H '" + h + "'")
	}
	b.WriteString(" \\\n  --compressed")
	return b.String()
}

func wantCode(t *testing.T, err error, code string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("err = %v, want %s", err, code)
	}
}

func TestCurlWordsLexesWithoutEvaluating(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{`curl 'https://x/a' -H $'a: b\'c' --compressed`, []string{"https://x/a", "-H", "a: b'c", "--compressed"}},
		{"curl \"https://x/a\" -H \"a: \\\"q\\\" \\$HOME\"", []string{"https://x/a", "-H", `a: "q" $HOME`}},
		{"curl.exe https://x/a \\\r\n -b 'k=v'", []string{"https://x/a", "-b", "k=v"}},
		{"curl $'a\\tb\\nc' ''", []string{"a\tb\nc", ""}},
		{"curl 'https://x/$(id)' -H 'x: `id`; rm -rf /'", []string{"https://x/$(id)", "-H", "x: `id`; rm -rf /"}},
		{"curl\u00a0https://x/a", []string{"https://x/a"}},
	} {
		got, err := curlWords(tc.raw)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q = %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
	for _, bad := range []string{
		"curl https://x; rm -rf /", "curl https://x | sh", "curl `id`", "curl https://x && echo", "wget https://x",
		`curl "unterminated`, "curl https://x > /tmp/f", "curl https://x < /etc/passwd", "curl https://x \\", "", "   ",
		"curl https://x/\x00", "curl '" + strings.Repeat("a", MaxCurlBytes) + "'",
		// A pasted page or JSON response instead of the request.
		"<!DOCTYPE html><html><body>Billing</body></html>",
		`{"object":"credit_summary","total_available":12.5}`,
	} {
		if _, err := curlWords(bad); err == nil {
			t.Errorf("accepted %q", bad[:min(len(bad), 60)])
		} else {
			wantCode(t, err, CodeInvalidImport)
		}
	}
}

func TestParseCurlAnthropic(t *testing.T) {
	ok, err := ParseCurl(curl(anOrigin+"/settings/billing?tab=1", "cookie: sessionKey=sk-ant-sid-fake; other=1", "user-agent: UA", "accept-language: en", "x-drop: me"), "anthropic", org, anOrigin)
	if err != nil {
		t.Fatal(err)
	}
	if want := []Cookie{{"sessionKey", "sk-ant-sid-fake"}, {"other", "1"}}; !reflect.DeepEqual(ok.Cookies, want) {
		t.Fatalf("cookies = %v", ok.Cookies)
	}
	if want := map[string]string{"user-agent": "UA", "accept-language": "en"}; !reflect.DeepEqual(ok.Headers, want) {
		t.Fatalf("unrelated headers are dropped: %v", ok.Headers)
	}
	if ok.Provider != "anthropic" || ok.Origin != anOrigin {
		t.Fatalf("session = %+v", ok)
	}

	// Chrome's current "Copy as cURL": --url, cookies in -b, and a name
	// repeated for cookies with different paths (the first is kept).
	chrome, err := ParseCurl("curl --url '"+anOrigin+"/settings/billing' \\\n  -b 'routingHint=first; sessionKey=sk-ant-sid-fake; routingHint=second' \\\n  -H 'sec-ch-ua: \"Chromium\";v=\"158\"'", "anthropic", org, anOrigin)
	if err != nil {
		t.Fatal(err)
	}
	if want := []Cookie{{"routingHint", "first"}, {"sessionKey", "sk-ant-sid-fake"}}; !reflect.DeepEqual(chrome.Cookies, want) {
		t.Fatalf("chrome cookies = %v", chrome.Cookies)
	}

	for _, good := range []string{
		curl(anOrigin+"/settings/organization", "cookie: a=b"),
		curl(anOrigin+"/api/organizations/"+strings.ToUpper(org)+"/prepaid/credits", "cookie: a=b"),
		curl(anOrigin+"/api/organizations/"+org+"/invoiced_balance", "cookie: a=b"),
		"curl --url=" + anOrigin + "/settings/billing --cookie=a=b --user-agent=UA -X GET --globoff --silent",
		"curl 'https://PLATFORM.claude.com:443/settings/billing' -H 'Cookie: a=b' -H 'cookie: a=b'",
	} {
		if _, err := ParseCurl(good, "anthropic", org, anOrigin); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
	for _, bad := range []string{
		curl("https://evil.example/settings/billing", "cookie: a=b"),
		curl("http://platform.claude.com/settings/billing", "cookie: a=b"),
		curl(anOrigin+":8443/settings/billing", "cookie: a=b"),
		curl(anOrigin + "/settings/billing"),
		curl(anOrigin+"/api/other", "cookie: a=b"),
		curl(anOrigin+"/settings/../api/other", "cookie: a=b"),
		curl("https://user:pw@platform.claude.com/settings/billing", "cookie: a=b"),
		curl(anOrigin+"/settings/billing#x", "cookie: a=b"),
		"curl '" + anOrigin + "/settings/billing' -X POST -H 'cookie: a=b'",
		"curl '" + anOrigin + "/settings/billing' -H 'cookie: a=b' -o /tmp/out",
		"curl '" + anOrigin + "/settings/billing' -H 'cookie: a=b' --data x",
		"curl '" + anOrigin + "/settings/billing' -H 'cookie: a=b' -K /etc/curlrc",
		"curl '" + anOrigin + "/settings/billing' '" + anOrigin + "/settings/organization' -H 'cookie: a=b'",
		"curl --url '" + anOrigin + "/settings/billing' --url '" + anOrigin + "/settings/billing' -H 'cookie: a=b'",
		"curl '" + anOrigin + "/settings/billing' -H 'cookie: a=b' -H 'cookie: c=d'",
		"curl '" + anOrigin + "/settings/billing' -H 'cookie: =b'",
		"curl '" + anOrigin + "/settings/billing' -H 'cookie: a b=c'",
		"curl '" + anOrigin + "/settings/billing' -H 'cookie: novalue'",
		"curl '" + anOrigin + "/settings/billing' -H $'cookie: a=b\\r\\nx: y'",
		"curl '" + anOrigin + "/settings/billing' -H 'nocolon'",
		"curl '" + anOrigin + "/settings/billing' -H",
		"curl '" + anOrigin + "/settings/billing' --compressed=yes -H 'cookie: a=b'",
		"curl -H 'cookie: a=b'",
	} {
		_, err := ParseCurl(bad, "anthropic", org, anOrigin)
		wantCode(t, err, CodeInvalidImport)
	}
	_, err = ParseCurl(curl(anOrigin+"/api/organizations/99999999-2222-4333-8444-555555555555/prepaid/credits", "cookie: a=b"), "anthropic", org, anOrigin)
	wantCode(t, err, CodeOrganizationMismatch)
	_, err = ParseCurl(curl(anOrigin+"/settings/billing", "cookie: a=b"), "google", org, anOrigin)
	wantCode(t, err, CodeInvalidImport)
	_, err = ParseCurl(curl(anOrigin+"/settings/billing", "cookie: a=b"), "anthropic", org, "")
	wantCode(t, err, CodeInvalidImport)
}

func TestParseCurlOpenAI(t *testing.T) {
	oa, err := ParseCurl(curl(oaOrigin+"/dashboard/organizations/x/usage?y=1", "authorization: Bearer sess-abcdefghij", "openai-organization: "+oaOrg, "user-agent: UA"), "openai", oaOrg, oaOrigin)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"authorization": "Bearer sess-abcdefghij", "openai-organization": oaOrg, "user-agent": "UA"}; !reflect.DeepEqual(oa.Headers, want) || len(oa.Cookies) != 0 {
		t.Fatalf("session = %+v", oa)
	}
	// Without the header the account's organization is sent.
	oa, err = ParseCurl(curl(oaOrigin+"/v1/dashboard/billing/subscription", "authorization: Bearer sess-abcdefghij"), "openai", oaOrg, oaOrigin)
	if err != nil || oa.Headers["openai-organization"] != oaOrg {
		t.Fatalf("session = %+v %v", oa, err)
	}
	for _, bad := range []string{
		curl(oaOrigin+"/v1/dashboard/billing/credit_grants", "authorization: Bearer sk-proj-apikey123"), // API keys are not sessions
		curl(oaOrigin+"/v1/dashboard/billing/credit_grants", "authorization: Bearer sess-short"),
		curl(oaOrigin + "/v1/dashboard/billing/credit_grants"),
		curl(oaOrigin+"/v1/models", "authorization: Bearer sess-abcdefghij"),
		curl("https://chatgpt.com/dashboard/x", "authorization: Bearer sess-abcdefghij"),
	} {
		_, err := ParseCurl(bad, "openai", oaOrg, oaOrigin)
		wantCode(t, err, CodeInvalidImport)
	}
	_, err = ParseCurl(curl(oaOrigin+"/v1/dashboard/billing/credit_grants", "authorization: Bearer sess-abcdefghij", "openai-organization: org-Other12345"), "openai", oaOrg, oaOrigin)
	wantCode(t, err, CodeOrganizationMismatch)
}

func TestValidOrigin(t *testing.T) {
	for in, want := range map[string]string{
		"https://platform.claude.com":     "https://platform.claude.com",
		"https://Platform.Claude.com:443": "https://platform.claude.com",
		"http://127.0.0.1:18791/":         "http://127.0.0.1:18791",
		"http://[::1]:80":                 "http://[::1]",
	} {
		if got, ok := ValidOrigin(in); !ok || got != want {
			t.Errorf("%s = %q %v", in, got, ok)
		}
	}
	for _, bad := range []string{"http://example.com", "https://x.example/p", "https://u@x.example", "https://x.example?q", "file:///etc", ""} {
		if _, ok := ValidOrigin(bad); ok {
			t.Errorf("accepted %s", bad)
		}
	}
}
