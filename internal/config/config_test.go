package config

import (
	"encoding/base64"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // zone names resolve on hosts without a zone database
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDefaults(t *testing.T) {
	c, err := Parse(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := Config{Host: "127.0.0.1", Port: 8787, DataDir: "./data", Timeout: 600 * time.Second,
		FirstByteTimeout: 60 * time.Second, MaxConcurrent: 64, QueueTimeout: 30 * time.Second, MaxAttempts: 4, UsageRetentionDays: 180,
		CreditSyncInterval: 15 * time.Minute, BillingAnthropicOrigin: "https://platform.claude.com", BillingOpenAIOrigin: "https://api.openai.com",
		TelegramAPIBase: "https://api.telegram.org", Timezone: "UTC", Location: time.UTC, LogLevel: slog.LevelInfo}
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("defaults\n got %+v\nwant %+v", c, want)
	}
	if c.Addr() != "127.0.0.1:8787" || c.SecureCookies() {
		t.Fatalf("derived values wrong: %+v", c)
	}
}

func TestCreditSyncOff(t *testing.T) {
	for _, v := range []string{"0", "0s"} {
		c, err := Parse(env(map[string]string{"SLUICE_CREDIT_SYNC_INTERVAL": v}))
		if err != nil || c.CreditSyncInterval != 0 {
			t.Fatalf("%q: interval = %v, %v", v, c.CreditSyncInterval, err)
		}
	}
}

func TestBillingOrigins(t *testing.T) {
	c, err := Parse(env(nil))
	if err != nil || c.BillingAnthropicOrigin != "https://platform.claude.com" || c.BillingOpenAIOrigin != "https://api.openai.com" {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	for _, raw := range []string{"http://127.0.0.1:18791", "http://[::1]:18791/", "http://localhost:18791", "https://billing.example"} {
		c, err := Parse(env(map[string]string{"SLUICE_BILLING_ANTHROPIC_ORIGIN": raw, "SLUICE_BILLING_OPENAI_ORIGIN": raw}))
		if err != nil || c.BillingAnthropicOrigin != strings.TrimSuffix(raw, "/") || c.BillingOpenAIOrigin != c.BillingAnthropicOrigin {
			t.Fatalf("%s: %q %v", raw, c.BillingAnthropicOrigin, err)
		}
	}
	for _, raw := range []string{"http://remote.example", "https://x.example/path", "https://u:p@x.example", "https://x.example/?q=1", "https://x.example/#f", "ftp://x.example", "x.example"} {
		for _, k := range []string{"SLUICE_BILLING_ANTHROPIC_ORIGIN", "SLUICE_BILLING_OPENAI_ORIGIN"} {
			if _, err := Parse(env(map[string]string{k: raw})); err == nil {
				t.Fatalf("%s accepted %s", k, raw)
			}
		}
	}
}

func TestTelegramAPIBase(t *testing.T) {
	c, err := Parse(env(nil))
	if err != nil || c.TelegramAPIBase != "https://api.telegram.org" {
		t.Fatalf("default: %q %v", c.TelegramAPIBase, err)
	}
	for _, raw := range []string{"http://127.0.0.1:18792", "http://localhost:18792/", "https://tg.example"} {
		c, err := Parse(env(map[string]string{"SLUICE_TELEGRAM_API_BASE": raw}))
		if err != nil || c.TelegramAPIBase != strings.TrimSuffix(raw, "/") {
			t.Fatalf("%s: %q %v", raw, c.TelegramAPIBase, err)
		}
	}
	for _, raw := range []string{"http://api.telegram.org", "https://api.telegram.org/bot", "https://u:p@tg.example", "https://tg.example/?q=1", "tg.example"} {
		if _, err := Parse(env(map[string]string{"SLUICE_TELEGRAM_API_BASE": raw})); err == nil || !strings.Contains(err.Error(), "SLUICE_TELEGRAM_API_BASE") {
			t.Fatalf("accepted %s: %v", raw, err)
		}
	}
}

func TestLoadUsesProcessEnv(t *testing.T) {
	t.Setenv("SLUICE_PORT", "9000")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-never-read")
	c, err := Load()
	if err != nil || c.Port != 9000 || c.AnthropicAPIKeys != nil {
		t.Fatalf("Load = %+v, %v", c, err)
	}
}

func TestParseValues(t *testing.T) {
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	m := map[string]string{}
	for k, v := range map[string]string{
		"SLUICE_HOST": "0.0.0.0", "SLUICE_PORT": "1", "SLUICE_DATA_DIR": "/var/lib/gw",
		"SLUICE_PUBLIC_URL":             "https://GW.example.com/some/path",
		"SLUICE_ADDITIONAL_PUBLIC_URLS": " https://gw.example.com , http://10.0.0.5:8787/,,",
		"SLUICE_TIMEOUT_MS":             "120000", "SLUICE_FIRST_BYTE_TIMEOUT_MS": "5000", "SLUICE_MAX_CONCURRENT": "8",
		"SLUICE_QUEUE_TIMEOUT_MS": "0", "SLUICE_MAX_ATTEMPTS": "2", "SLUICE_CREDIT_SYNC_INTERVAL": "1h30m",
		"SLUICE_ANTHROPIC_API_KEYS": "a1, a2 ,", "SLUICE_OPENAI_API_KEYS": "o1",
		"SLUICE_ANTHROPIC_BASE_URL": "http://127.0.0.1:8790/", "SLUICE_OPENAI_BASE_URL": "https://proxy.test/v1",
		"SLUICE_PROVIDER_ENCRYPTION_KEY": key, "SLUICE_LOG_LEVEL": "DEBUG",
	} {
		m[k] = v
	}
	c, err := Parse(env(m))
	if err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		name      string
		got, want any
	}{
		{"host", c.Host, "0.0.0.0"}, {"port", c.Port, 1}, {"addr", c.Addr(), "0.0.0.0:1"},
		{"data", c.DataDir, "/var/lib/gw"},
		{"public", c.PublicURL, "https://gw.example.com"},
		{"additional", c.AdditionalPublicURLs, []string{"https://gw.example.com", "http://10.0.0.5:8787"}},
		{"origins", c.PublicOrigins, []string{"https://gw.example.com", "http://10.0.0.5:8787"}},
		{"timeout", c.Timeout, 2 * time.Minute}, {"firstbyte", c.FirstByteTimeout, 5 * time.Second},
		{"conc", c.MaxConcurrent, 8}, {"queue", c.QueueTimeout, time.Duration(0)}, {"attempts", c.MaxAttempts, 2},
		{"creditSync", c.CreditSyncInterval, 90 * time.Minute},
		{"akeys", c.AnthropicAPIKeys, []string{"a1", "a2"}}, {"okeys", c.OpenAIAPIKeys, []string{"o1"}},
		{"abase", c.AnthropicBaseURL, "http://127.0.0.1:8790"}, {"obase", c.OpenAIBaseURL, "https://proxy.test/v1"},
		{"enc", c.EncryptionKey, key}, {"level", c.LogLevel, slog.LevelDebug}, {"secure", c.SecureCookies(), true},
	}
	for _, ch := range checks {
		if !reflect.DeepEqual(ch.got, ch.want) {
			t.Errorf("%s = %#v, want %#v", ch.name, ch.got, ch.want)
		}
	}
}

func TestParseErrors(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"port text", map[string]string{"SLUICE_PORT": "http"}, "SLUICE_PORT"},
		{"port range", map[string]string{"SLUICE_PORT": "70000"}, "SLUICE_PORT"},
		{"timeout low", map[string]string{"SLUICE_TIMEOUT_MS": "5"}, "SLUICE_TIMEOUT_MS"},
		{"first byte > timeout", map[string]string{"SLUICE_TIMEOUT_MS": "10000", "SLUICE_FIRST_BYTE_TIMEOUT_MS": "20000"}, "must not exceed"},
		{"concurrency 0", map[string]string{"SLUICE_MAX_CONCURRENT": "0"}, "SLUICE_MAX_CONCURRENT"},
		{"queue negative", map[string]string{"SLUICE_QUEUE_TIMEOUT_MS": "-1"}, "SLUICE_QUEUE_TIMEOUT_MS"},
		{"attempts", map[string]string{"SLUICE_MAX_ATTEMPTS": "0"}, "SLUICE_MAX_ATTEMPTS"},
		{"credit sync text", map[string]string{"SLUICE_CREDIT_SYNC_INTERVAL": "often"}, "SLUICE_CREDIT_SYNC_INTERVAL"},
		{"credit sync short", map[string]string{"SLUICE_CREDIT_SYNC_INTERVAL": "10s"}, "SLUICE_CREDIT_SYNC_INTERVAL"},
		{"credit sync long", map[string]string{"SLUICE_CREDIT_SYNC_INTERVAL": "48h"}, "SLUICE_CREDIT_SYNC_INTERVAL"},
		{"credit sync negative", map[string]string{"SLUICE_CREDIT_SYNC_INTERVAL": "-5m"}, "SLUICE_CREDIT_SYNC_INTERVAL"},
		{"enc not base64", map[string]string{"SLUICE_PROVIDER_ENCRYPTION_KEY": "!!"}, "base64 of 32"},
		{"enc wrong size", map[string]string{"SLUICE_PROVIDER_ENCRYPTION_KEY": base64.StdEncoding.EncodeToString([]byte("short"))}, "base64 of 32"},
		{"public url", map[string]string{"SLUICE_PUBLIC_URL": "gw.example.com"}, "SLUICE_PUBLIC_URL"},
		{"public url creds", map[string]string{"SLUICE_PUBLIC_URL": "https://u:p@gw.example.com"}, "SLUICE_PUBLIC_URL"},
		{"additional url", map[string]string{"SLUICE_ADDITIONAL_PUBLIC_URLS": "https://ok.test,ftp://x"}, "ADDITIONAL"},
		{"base url query", map[string]string{"SLUICE_OPENAI_BASE_URL": "https://x.test?a=1"}, "SLUICE_OPENAI_BASE_URL"},
		{"base url scheme", map[string]string{"SLUICE_ANTHROPIC_BASE_URL": "ws://x.test"}, "SLUICE_ANTHROPIC_BASE_URL"},
		{"log level", map[string]string{"SLUICE_LOG_LEVEL": "loud"}, "SLUICE_LOG_LEVEL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse(env(tc.env))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want mention of %q", err, tc.want)
			}
		})
	}
	// Several problems are all reported.
	_, err := Parse(env(map[string]string{"SLUICE_PORT": "x", "SLUICE_LOG_LEVEL": "x"}))
	if err == nil || !strings.Contains(err.Error(), "SLUICE_PORT") || !strings.Contains(err.Error(), "SLUICE_LOG_LEVEL") {
		t.Fatalf("joined error = %v", err)
	}
}

// Cookies are Secure exactly when a public URL is https.
func TestSecureCookies(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want bool
	}{
		{"no public url", nil, false},
		{"http public url", map[string]string{"SLUICE_PUBLIC_URL": "http://localhost:8787"}, false},
		{"https public url", map[string]string{"SLUICE_PUBLIC_URL": "https://gw.example.com"}, true},
		{"https additional url", map[string]string{"SLUICE_PUBLIC_URL": "http://10.0.0.5:8787",
			"SLUICE_ADDITIONAL_PUBLIC_URLS": "https://gw.example.com"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := Parse(env(tc.env))
			if err != nil || c.SecureCookies() != tc.want {
				t.Fatalf("SecureCookies = %v, %v; want %v", c.SecureCookies(), err, tc.want)
			}
		})
	}
}

func TestHostAllowed(t *testing.T) {
	c, err := Parse(env(map[string]string{"SLUICE_PUBLIC_URL": "https://sluice.example.com",
		"SLUICE_ADDITIONAL_PUBLIC_URLS": "http://10.1.2.3:8787"}))
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]bool{
		"localhost": true, "localhost:8787": true, "127.0.0.1:1": true, "[::1]:8787": true, "LOCALHOST": true,
		"sluice.example.com": true, "Sluice.Example.COM:443": true, "10.1.2.3:8787": true,
		"": false, "evil.test": false, "sluice.example.com.evil.test": false, "127.0.0.2": false,
	} {
		if got := c.HostAllowed(host); got != want {
			t.Errorf("HostAllowed(%q) = %v, want %v", host, got, want)
		}
	}
	if !c.SecureCookies() {
		t.Error("https public URL should make cookies secure")
	}
}

func TestEmail(t *testing.T) {
	cs := "endpoint=https://my-resource.unitedstates.communication.azure.com/;accesskey=YWJjZA=="
	c, err := Parse(env(map[string]string{"SLUICE_ACS_CONNECTION_STRING": cs, "SLUICE_EMAIL_FROM": "Sluice@example.com"}))
	if err != nil || c.ACSConnectionString != cs || c.EmailFrom != "sluice@example.com" || c.EmailTransport() != "acs" || c.SMTP.Enabled() {
		t.Fatalf("email = %+v %v", c, err)
	}
	if c, err := Parse(env(nil)); err != nil || c.ACSConnectionString != "" || c.EmailFrom != "" || c.SMTP.Enabled() || c.EmailTransport() != "" {
		t.Fatalf("default = %v", err)
	}
	const smtpURL = "smtp://mailer:s3cr3t-pw@smtp.example.com"
	for _, m := range []map[string]string{
		{"SLUICE_ACS_CONNECTION_STRING": cs},
		{"SLUICE_SMTP_URL": smtpURL},
		{"SLUICE_EMAIL_FROM": "sluice@example.com"},
		{"SLUICE_ACS_CONNECTION_STRING": "accesskey=YWJjZA==", "SLUICE_EMAIL_FROM": "sluice@example.com"},
		{"SLUICE_ACS_CONNECTION_STRING": cs, "SLUICE_EMAIL_FROM": "gateway"},
		{"SLUICE_ACS_CONNECTION_STRING": cs, "SLUICE_EMAIL_FROM": "Gateway <sluice@example.com>"},
		{"SLUICE_SMTP_URL": smtpURL, "SLUICE_EMAIL_FROM": "Gateway <sluice@example.com>"},
		{"SLUICE_SMTP_URL": smtpURL, "SLUICE_ACS_CONNECTION_STRING": cs, "SLUICE_EMAIL_FROM": "sluice@example.com"},
	} {
		if _, err := Parse(env(m)); err == nil || !(strings.Contains(err.Error(), "SLUICE_EMAIL_") || strings.Contains(err.Error(), "SLUICE_SMTP_URL") ||
			strings.Contains(err.Error(), "SLUICE_ACS_CONNECTION_STRING")) {
			t.Errorf("%v: err = %v", m, err)
		} else if strings.Contains(err.Error(), "YWJjZA") || strings.Contains(err.Error(), "s3cr3t-pw") {
			t.Errorf("error leaks a secret: %v", err)
		}
	}
}

func TestSMTPURL(t *testing.T) {
	for raw, want := range map[string]SMTP{
		"smtp://smtp.example.com":                                 {Host: "smtp.example.com", Port: 587},
		"smtp://SMTP.Example.com:2525/":                           {Host: "smtp.example.com", Port: 2525},
		"smtps://smtp.example.com":                                {Host: "smtp.example.com", Port: 465, ImplicitTLS: true},
		"SMTPS://mailer:pw@smtp.example.com:8465":                 {Host: "smtp.example.com", Port: 8465, Username: "mailer", Password: "pw", ImplicitTLS: true},
		"smtp://127.0.0.1:1025":                                   {Host: "127.0.0.1", Port: 1025},
		"smtp://[::1]:25":                                         {Host: "::1", Port: 25},
		"smtp://apikey:SG.x%2Fy%3Az%40w%23v@smtp.example.com:587": {Host: "smtp.example.com", Port: 587, Username: "apikey", Password: "SG.x/y:z@w#v"},
		"smtp://ops%40example.com:p%20w@smtp.example.com":         {Host: "smtp.example.com", Port: 587, Username: "ops@example.com", Password: "p w"},
	} {
		c, err := Parse(env(map[string]string{"SLUICE_SMTP_URL": raw, "SLUICE_EMAIL_FROM": "sluice@example.com"}))
		if err != nil || c.SMTP != want || c.EmailTransport() != "smtp" || !c.SMTP.Enabled() {
			t.Errorf("%s: got %+v, %v; want %+v", raw, c.SMTP, err, want)
		}
	}
	if a := (SMTP{Host: "::1", Port: 25}).Addr(); a != "[::1]:25" {
		t.Errorf("Addr = %q", a)
	}
	for _, raw := range []string{
		"smtp.example.com:587",                         // no scheme
		"http://smtp.example.com",                      // wrong scheme
		"smtp://",                                      // no host
		"smtp://:587",                                  // no host
		"smtp://user:s3cr3t-pw@",                       // no host
		"smtp://smtp.example.com:0",                    // port out of range
		"smtp://smtp.example.com:70000",                // port out of range
		"smtp://smtp.example.com:",                     // empty port
		"smtp://smtp.example.com:smtp",                 // port not a number
		"smtp://user:s3cr3t-pw@smtp.example.com/inbox", // path
		"smtp://user:s3cr3t-pw@smtp.example.com?tls=0", // query
		"smtp://user:s3cr3t-pw@smtp.example.com?",      // empty query
		"smtp://user:s3cr3t-pw@smtp.example.com#x",     // fragment
		"smtp://user@smtp.example.com",                 // user without a password
		"smtp://:s3cr3t-pw@smtp.example.com",           // password without a user
		"smtp://user:s3cr3t-pw%0d%0a@smtp.example.com", // line break in the password
		"smtp://user:s3cr3t-pw@smtp.exa mple.com",      // space in the host
		"smtp:user:s3cr3t-pw@smtp.example.com",         // opaque
	} {
		_, err := Parse(env(map[string]string{"SLUICE_SMTP_URL": raw, "SLUICE_EMAIL_FROM": "sluice@example.com"}))
		if err == nil || !strings.Contains(err.Error(), "SLUICE_SMTP_URL must look like") {
			t.Errorf("%s: err = %v", raw, err)
		} else if strings.Contains(err.Error(), "s3cr3t-pw") || strings.Contains(err.Error(), "smtp.exa") {
			t.Errorf("%s: error quotes the URL: %v", raw, err)
		}
	}
}

func TestTimezone(t *testing.T) {
	c, err := Parse(env(nil))
	if err != nil || c.Timezone != "UTC" || c.Location != time.UTC {
		t.Fatalf("default = %q %v %v", c.Timezone, c.Location, err)
	}
	c, err = Parse(env(map[string]string{"SLUICE_TIMEZONE": " America/New_York "}))
	if err != nil || c.Timezone != "America/New_York" || c.Location.String() != "America/New_York" {
		t.Fatalf("New York = %q %v %v", c.Timezone, c.Location, err)
	}
	// A winter and a summer instant: the zone, not a fixed offset.
	if got := time.Date(2026, 1, 15, 17, 0, 0, 0, time.UTC).In(c.Location).Format("15:04 MST"); got != "12:00 EST" {
		t.Errorf("winter = %q", got)
	}
	if got := time.Date(2026, 7, 15, 17, 0, 0, 0, time.UTC).In(c.Location).Format("15:04 MST"); got != "13:00 EDT" {
		t.Errorf("summer = %q", got)
	}
	for _, bad := range []string{"IST", "Mars/Olympus", "Local", "local", "+05:30", "America/New York", "../etc/passwd"} {
		if _, err := Parse(env(map[string]string{"SLUICE_TIMEZONE": bad})); err == nil || !strings.Contains(err.Error(), "SLUICE_TIMEZONE") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}
