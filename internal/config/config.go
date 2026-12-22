// Package config parses and validates the gateway's SLUICE_* environment.
// ANTHROPIC_API_KEY, OPENAI_API_KEY and ANTHROPIC_BASE_URL are never read:
// they belong to the operator's own tools.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Config is the validated environment. Durations are already converted from
// their *_MS variables.
type Config struct {
	Host    string // SLUICE_HOST
	Port    int    // SLUICE_PORT
	DataDir string // SLUICE_DATA_DIR

	PublicURL            string   // SLUICE_PUBLIC_URL, normalised to its origin
	AdditionalPublicURLs []string // SLUICE_ADDITIONAL_PUBLIC_URLS, normalised to origins
	// PublicOrigins is PublicURL followed by AdditionalPublicURLs (deduplicated).
	PublicOrigins []string

	Timeout          time.Duration // SLUICE_TIMEOUT_MS
	FirstByteTimeout time.Duration // SLUICE_FIRST_BYTE_TIMEOUT_MS
	MaxConcurrent    int           // SLUICE_MAX_CONCURRENT
	QueueTimeout     time.Duration // SLUICE_QUEUE_TIMEOUT_MS
	MaxAttempts      int           // SLUICE_MAX_ATTEMPTS
	// UsageRetentionDays is how long per-request usage rows are kept
	// (SLUICE_USAGE_RETENTION_DAYS, 95..3650; reports cover at most 90 days).
	UsageRetentionDays int

	// CreditSyncInterval is how often account credit is read from the
	// providers (SLUICE_CREDIT_SYNC_INTERVAL, a Go duration; 0 = off).
	CreditSyncInterval time.Duration
	// Billing origins that imported billing sessions are read from
	// (SLUICE_BILLING_ANTHROPIC_ORIGIN, SLUICE_BILLING_OPENAI_ORIGIN). The
	// defaults are the real ones; overrides exist for tests and must be
	// https, or http on a loopback host.
	BillingAnthropicOrigin string
	BillingOpenAIOrigin    string
	// TelegramAPIBase is where the approvals bot calls the Telegram Bot API
	// (SLUICE_TELEGRAM_API_BASE, default https://api.telegram.org). The
	// override exists for tests: https, or http on a loopback host.
	TelegramAPIBase string

	// Email: approved requests' keys are emailed to the requester through an
	// SMTP server or Azure Communication Services (ACS). Exactly one transport
	// is set, together with EmailFrom, or none of the three (email off).
	SMTP                SMTP   // SLUICE_SMTP_URL, parsed; zero value = not configured
	ACSConnectionString string // SLUICE_ACS_CONNECTION_STRING ("endpoint=…;accesskey=…")
	EmailFrom           string // SLUICE_EMAIL_FROM, the sender address, lowercased

	// Timezone is the IANA zone that times in emails and Telegram messages
	// are shown in (SLUICE_TIMEZONE, default UTC); Location is it, loaded.
	Timezone string
	Location *time.Location

	AnthropicAPIKeys []string // SLUICE_ANTHROPIC_API_KEYS
	OpenAIAPIKeys    []string // SLUICE_OPENAI_API_KEYS
	AnthropicBaseURL string   // SLUICE_ANTHROPIC_BASE_URL ("" = official)
	OpenAIBaseURL    string   // SLUICE_OPENAI_BASE_URL ("" = official)

	EncryptionKey string // SLUICE_PROVIDER_ENCRYPTION_KEY ("" = key file)

	LogLevel slog.Level // SLUICE_LOG_LEVEL
}

// SMTP is the mail server parsed from SLUICE_SMTP_URL:
//
//	smtp://user:pass@host:587   STARTTLS is required (plain only on a loopback host)
//	smtps://user:pass@host:465  TLS from the first byte
//
// The user and password are optional and percent-encoded in the URL. The
// password is a secret: never log this struct.
type SMTP struct {
	Host        string // hostname or IP, lowercased, without brackets
	Port        int    // default 587 (smtp) or 465 (smtps)
	Username    string // "" = no AUTH
	Password    string
	ImplicitTLS bool // smtps://
}

// Enabled reports whether an SMTP server is configured.
func (s SMTP) Enabled() bool { return s.Host != "" }

// Addr is the server's host:port.
func (s SMTP) Addr() string { return net.JoinHostPort(s.Host, strconv.Itoa(s.Port)) }

// EmailTransport is the configured mail transport: "smtp", "acs" or ""
// (email off).
func (c Config) EmailTransport() string {
	switch {
	case c.SMTP.Enabled():
		return "smtp"
	case c.ACSConnectionString != "":
		return "acs"
	}
	return ""
}

// Addr is the listen address.
func (c Config) Addr() string { return net.JoinHostPort(c.Host, strconv.Itoa(c.Port)) }

// HostAllowed reports whether a request Host header is allowed: localhost,
// 127.0.0.1 or [::1] on any port, or the host of a public URL.
func (c Config) HostAllowed(host string) bool {
	h := strings.ToLower(host)
	if hn, _, err := net.SplitHostPort(h); err == nil {
		h = hn
	}
	h = strings.Trim(h, "[]")
	switch h {
	case "localhost", "127.0.0.1", "::1":
		return true
	case "":
		return false
	}
	for _, o := range c.PublicOrigins {
		if u, err := url.Parse(o); err == nil && u.Hostname() == h {
			return true
		}
	}
	return false
}

// SecureCookies reports whether portal cookies get the Secure flag: any
// public URL is https.
func (c Config) SecureCookies() bool {
	for _, o := range c.PublicOrigins {
		if strings.HasPrefix(o, "https://") {
			return true
		}
	}
	return false
}

// Load reads the process environment.
func Load() (Config, error) { return Parse(os.Getenv) }

var (
	emailCS  = regexp.MustCompile(`(?i)^\s*endpoint=https?://[^;\s]+;\s*accesskey=[A-Za-z0-9+/=]+;?\s*$`)
	domainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
)

// Parse builds a Config from getenv. Every problem is reported, joined.
func Parse(getenv func(string) string) (Config, error) {
	var errs []error
	fail := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	get := func(k string) string { return strings.TrimSpace(getenv(k)) }
	intVar := func(k string, def, lo, hi int) int {
		v := get(k)
		if v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < lo || n > hi {
			fail("%s must be an integer between %d and %d", k, lo, hi)
			return def
		}
		return n
	}
	msVar := func(k string, def, lo, hi int) time.Duration {
		return time.Duration(intVar(k, def, lo, hi)) * time.Millisecond
	}

	c := Config{
		Host:               orDefault(get("SLUICE_HOST"), "127.0.0.1"),
		Port:               intVar("SLUICE_PORT", 8787, 1, 65535),
		DataDir:            orDefault(get("SLUICE_DATA_DIR"), "./data"),
		Timeout:            msVar("SLUICE_TIMEOUT_MS", 600_000, 1_000, 24*3_600_000),
		FirstByteTimeout:   msVar("SLUICE_FIRST_BYTE_TIMEOUT_MS", 60_000, 100, 3_600_000),
		MaxConcurrent:      intVar("SLUICE_MAX_CONCURRENT", 64, 1, 100_000),
		QueueTimeout:       msVar("SLUICE_QUEUE_TIMEOUT_MS", 30_000, 0, 3_600_000),
		MaxAttempts:        intVar("SLUICE_MAX_ATTEMPTS", 4, 1, 32),
		UsageRetentionDays: intVar("SLUICE_USAGE_RETENTION_DAYS", 180, 95, 3650),
		CreditSyncInterval: 15 * time.Minute,
		AnthropicAPIKeys:   splitList(getenv("SLUICE_ANTHROPIC_API_KEYS")),
		OpenAIAPIKeys:      splitList(getenv("SLUICE_OPENAI_API_KEYS")),
		EncryptionKey:      get("SLUICE_PROVIDER_ENCRYPTION_KEY"),
	}
	for _, o := range []struct {
		key, def string
		dst      *string
	}{
		{"SLUICE_BILLING_ANTHROPIC_ORIGIN", "https://platform.claude.com", &c.BillingAnthropicOrigin},
		{"SLUICE_BILLING_OPENAI_ORIGIN", "https://api.openai.com", &c.BillingOpenAIOrigin},
		{"SLUICE_TELEGRAM_API_BASE", "https://api.telegram.org", &c.TelegramAPIBase},
	} {
		v := orDefault(get(o.key), o.def)
		if n, ok := billingOrigin(v); ok {
			*o.dst = n
		} else {
			fail("%s must be an https origin (http only on 127.0.0.1, ::1 or localhost) without path, query or credentials", o.key)
		}
	}
	if v := get("SLUICE_CREDIT_SYNC_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if v == "0" {
			d, err = 0, nil
		}
		if err != nil || d < 0 || (d > 0 && d < time.Minute) || d > 24*time.Hour {
			fail("SLUICE_CREDIT_SYNC_INTERVAL must be 0 (off) or a duration between 1m and 24h, like 15m")
		} else {
			c.CreditSyncInterval = d
		}
	}
	if c.FirstByteTimeout > c.Timeout {
		fail("SLUICE_FIRST_BYTE_TIMEOUT_MS must not exceed SLUICE_TIMEOUT_MS")
	}
	if c.EncryptionKey != "" {
		if k, err := base64.StdEncoding.DecodeString(c.EncryptionKey); err != nil || len(k) != 32 {
			fail("SLUICE_PROVIDER_ENCRYPTION_KEY must be base64 of 32 bytes")
		}
	}

	if v := get("SLUICE_PUBLIC_URL"); v != "" {
		if o, err := origin(v); err != nil {
			fail("SLUICE_PUBLIC_URL: %v", err)
		} else {
			c.PublicURL = o
		}
	}
	for _, v := range splitList(getenv("SLUICE_ADDITIONAL_PUBLIC_URLS")) {
		if o, err := origin(v); err != nil {
			fail("SLUICE_ADDITIONAL_PUBLIC_URLS: %v", err)
		} else {
			c.AdditionalPublicURLs = append(c.AdditionalPublicURLs, o)
		}
	}
	for _, o := range append([]string{c.PublicURL}, c.AdditionalPublicURLs...) {
		if o != "" && !slices.Contains(c.PublicOrigins, o) {
			c.PublicOrigins = append(c.PublicOrigins, o)
		}
	}

	for k, dst := range map[string]*string{"SLUICE_ANTHROPIC_BASE_URL": &c.AnthropicBaseURL, "SLUICE_OPENAI_BASE_URL": &c.OpenAIBaseURL} {
		if v := get(k); v != "" {
			if err := checkBaseURL(v); err != nil {
				fail("%s: %v", k, err)
			}
			*dst = strings.TrimRight(v, "/")
		}
	}

	smtpURL := get("SLUICE_SMTP_URL")
	c.ACSConnectionString, c.EmailFrom = get("SLUICE_ACS_CONNECTION_STRING"), strings.ToLower(get("SLUICE_EMAIL_FROM"))
	switch {
	case smtpURL == "" && c.ACSConnectionString == "" && c.EmailFrom == "":
	case smtpURL != "" && c.ACSConnectionString != "":
		fail("SLUICE_SMTP_URL and SLUICE_ACS_CONNECTION_STRING must not both be set: pick one way to send email")
	case smtpURL == "" && c.ACSConnectionString == "":
		fail("SLUICE_EMAIL_FROM needs SLUICE_SMTP_URL or SLUICE_ACS_CONNECTION_STRING")
	case c.EmailFrom == "":
		fail("SLUICE_EMAIL_FROM must be set with SLUICE_SMTP_URL or SLUICE_ACS_CONNECTION_STRING")
	default:
		if smtpURL != "" {
			// The URL holds the password, so the error never quotes it.
			if s, ok := parseSMTPURL(smtpURL); ok {
				c.SMTP = s
			} else {
				fail("SLUICE_SMTP_URL must look like smtp://user:pass@host:587 or smtps://user:pass@host:465 " +
					"(user and password optional and percent-encoded; no path or query)")
			}
		} else if !emailCS.MatchString(c.ACSConnectionString) {
			fail("SLUICE_ACS_CONNECTION_STRING must look like endpoint=https://….communication.azure.com/;accesskey=…")
		}
		if at := strings.LastIndex(c.EmailFrom, "@"); at < 1 || strings.Count(c.EmailFrom, "@") != 1 || !domainRe.MatchString(c.EmailFrom[at+1:]) ||
			strings.ContainsAny(c.EmailFrom, " \t<>,;\"") {
			fail("SLUICE_EMAIL_FROM must be an email address like sluice@example.com")
		}
	}

	c.Timezone, c.Location = "UTC", time.UTC
	if v := get("SLUICE_TIMEZONE"); v != "" {
		// "Local" would follow the host's zone, which is not a name.
		if loc, err := time.LoadLocation(v); err != nil || strings.EqualFold(v, "local") {
			fail("SLUICE_TIMEZONE must be an IANA time zone name like UTC, Europe/Berlin or America/New_York")
		} else {
			c.Timezone, c.Location = loc.String(), loc
		}
	}

	switch strings.ToLower(get("SLUICE_LOG_LEVEL")) {
	case "", "info":
		c.LogLevel = slog.LevelInfo
	case "debug":
		c.LogLevel = slog.LevelDebug
	case "warn", "warning":
		c.LogLevel = slog.LevelWarn
	case "error":
		c.LogLevel = slog.LevelError
	default:
		fail("SLUICE_LOG_LEVEL must be debug, info, warn or error")
	}
	if len(errs) > 0 {
		return Config{}, fmt.Errorf("config: %w", errors.Join(errs...))
	}
	return c, nil
}

// parseSMTPURL reads SLUICE_SMTP_URL. It reports only whether the URL is
// valid: a parse error would quote the URL, and with it the password.
func parseSMTPURL(raw string) (SMTP, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "smtp" && u.Scheme != "smtps") || u.Opaque != "" || u.Hostname() == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(u.Hostname(), " \t\r\n") {
		return SMTP{}, false
	}
	s := SMTP{Host: strings.ToLower(u.Hostname()), Port: 587, ImplicitTLS: u.Scheme == "smtps"}
	if s.ImplicitTLS {
		s.Port = 465
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return SMTP{}, false
		}
		s.Port = n
	} else if strings.HasSuffix(u.Host, ":") {
		return SMTP{}, false
	}
	if u.User != nil {
		s.Username = u.User.Username()
		s.Password, _ = u.User.Password()
		// A user without a password (or the reverse) is a typo, not a login.
		if s.Username == "" || s.Password == "" || strings.ContainsAny(s.Username+s.Password, "\r\n\x00") {
			return SMTP{}, false
		}
	}
	return s, true
}

func origin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("%q must be an absolute http(s) URL", raw)
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), nil
}

// billingOrigin validates and normalizes a billing origin (also used for the
// Telegram API base).
func billingOrigin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") ||
		!(u.Scheme == "https" || u.Scheme == "http" && isLoopback(strings.ToLower(u.Hostname()))) {
		return "", false
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), true
}

func checkBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		!(u.Scheme == "https" || u.Scheme == "http") {
		return fmt.Errorf("%q must be an absolute http(s) URL without credentials, query or fragment", raw)
	}
	return nil
}

func isLoopback(h string) bool { return h == "localhost" || h == "127.0.0.1" || h == "::1" }

func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
