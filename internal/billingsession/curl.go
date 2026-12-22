// Package billingsession reads a provider account's prepaid credit balance
// with the admin's own browser session, imported as the text of a browser
// "Copy as cURL" of a billing request. The text is lexed, never evaluated
// or executed: only a GET to the provider's billing origin with its session
// cookies (Anthropic Console) or dashboard session token (OpenAI Platform)
// is accepted, and only the session parts are kept.
package billingsession

import (
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// Default billing origins. Config may override them for tests only.
const (
	AnthropicOrigin = "https://platform.claude.com"
	OpenAIOrigin    = "https://api.openai.com"
)

// MaxCurlBytes caps the pasted request text.
const MaxCurlBytes = 32 * 1024

// Cookie is one session cookie, sent back to the origin on every read.
type Cookie struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// Session is what an import keeps: the provider, its billing origin, a few
// request headers (user-agent and accept-language; for OpenAI also the
// authorization session token and openai-organization) and the cookies.
// It is secret and is stored encrypted.
type Session struct {
	Provider string            `json:"provider"`
	Origin   string            `json:"origin"`
	Headers  map[string]string `json:"headers"`
	Cookies  []Cookie          `json:"cookies"`
}

// Error codes. Messages never echo the pasted request or the session.
const (
	CodeInvalidImport        = "invalid_import"
	CodeOrganizationMismatch = "organization_mismatch"
	CodeLoginRequired        = "login_required"
	CodeBlocked              = "blocked"
	CodeLayoutChanged        = "layout_changed"
	CodeTimeout              = "timeout"
	CodeUnavailable          = "unavailable"
)

// Error is a failed import or read. Code is one of the Code* constants.
type Error struct{ Code string }

func (e *Error) Error() string { return "billing session: " + e.Code }

func fail(code string) error { return &Error{Code: code} }

func invalid() error { return fail(CodeInvalidImport) }

// curlWords splits browser-generated cURL text into words like a POSIX shell
// would for the quoting a browser emits ('...', "...", $'...', backslash
// line continuations), and rejects anything a shell would treat as an
// operator. The first word must be curl and is dropped.
func curlWords(raw string) ([]string, error) {
	if len(raw) > MaxCurlBytes || strings.ContainsRune(raw, 0) {
		return nil, invalid()
	}
	r := []rune(raw)
	var (
		words   []string
		word    strings.Builder
		started bool
		quote   rune
		ansi    bool
	)
	for i := 0; i < len(r); i++ {
		c := r[i]
		if quote != 0 {
			if c == quote {
				quote, ansi = 0, false
				continue
			}
			if c == '\\' && (quote == '"' || ansi) {
				i++
				if i >= len(r) {
					return nil, invalid()
				}
				next := r[i]
				if next == '\n' {
					continue
				}
				if ansi {
					switch next {
					case 'n':
						next = '\n'
					case 'r':
						next = '\r'
					case 't':
						next = '\t'
					}
				}
				word.WriteRune(next)
				continue
			}
			word.WriteRune(c)
			continue
		}
		if c == '\\' {
			i++
			if i >= len(r) {
				return nil, invalid()
			}
			next := r[i]
			if next == '\n' {
				continue
			}
			if next == '\r' && i+1 < len(r) && r[i+1] == '\n' {
				i++
				continue
			}
			word.WriteRune(next)
			started = true
			continue
		}
		if c == '$' && i+1 < len(r) && r[i+1] == '\'' {
			quote, ansi, started = '\'', true, true
			i++
			continue
		}
		if c == '"' || c == '\'' {
			quote, started = c, true
			continue
		}
		if strings.ContainsRune(";|&<>`", c) {
			return nil, invalid()
		}
		if isSpace(c) {
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
			continue
		}
		word.WriteRune(c)
		started = true
	}
	if quote != 0 {
		return nil, invalid()
	}
	if started {
		words = append(words, word.String())
	}
	if len(words) == 0 || (words[0] != "curl" && words[0] != "curl.exe") {
		return nil, invalid()
	}
	return words[1:], nil
}

// isSpace matches JavaScript's \s.
func isSpace(c rune) bool { return unicode.IsSpace(c) || c == 0xfeff }

var (
	anthropicAPIPath = regexp.MustCompile(`(?i)^/api/organizations/([0-9a-f-]{36})/(?:prepaid/credits|invoiced_balance)$`)
	openAIDashPath   = regexp.MustCompile(`^/(?:v1/)?dashboard/`)
	sessionBearer    = regexp.MustCompile(`^Bearer sess-\S+$`)
	cookieName       = regexp.MustCompile("^[-!#$%&'*+.^_`|~0-9A-Za-z_]+$")
	harmlessFlags    = map[string]bool{"--compressed": true, "--globoff": true, "--location": true, "--silent": true, "--show-error": true, "--fail": true}
)

// ParseCurl turns a pasted "Copy as cURL" of a provider billing request into
// a Session. origin is the provider's billing origin; organization is the
// already-normalized organization ID the account belongs to.
func ParseCurl(raw, provider, organization, origin string) (*Session, error) {
	if origin == "" {
		return nil, invalid()
	}
	words, err := curlWords(raw)
	if err != nil {
		return nil, err
	}
	headers := map[string]string{}
	setHeader := func(h string) error {
		at := strings.IndexByte(h, ':')
		if at < 1 || strings.ContainsAny(h, "\r\n") {
			return invalid()
		}
		key, value := strings.ToLower(strings.TrimSpace(h[:at])), strings.TrimSpace(h[at+1:])
		if old, ok := headers[key]; ok && old != value {
			return invalid()
		}
		headers[key] = value
		return nil
	}
	var target *string
	method := "GET"
	for i := 0; i < len(words); i++ {
		arg := words[i]
		var value *string
		if eq := strings.IndexByte(arg, '='); strings.HasPrefix(arg, "--") && eq > 0 {
			v := arg[eq+1:]
			value, arg = &v, arg[:eq]
		}
		next := func() (string, error) {
			if value != nil {
				return *value, nil
			}
			i++
			if i >= len(words) {
				return "", invalid()
			}
			return words[i], nil
		}
		var v string
		switch arg {
		case "-H", "--header":
			if v, err = next(); err == nil {
				err = setHeader(v)
			}
		case "-b", "--cookie":
			if v, err = next(); err == nil {
				err = setHeader("cookie: " + v)
			}
		case "-A", "--user-agent":
			if v, err = next(); err == nil {
				err = setHeader("user-agent: " + v)
			}
		case "-X", "--request":
			method, err = next()
		case "--url":
			if target != nil {
				return nil, invalid()
			}
			if v, err = next(); err == nil {
				target = &v
			}
		default:
			switch {
			case harmlessFlags[arg] && value == nil:
			case strings.HasPrefix(arg, "-"):
				err = invalid()
			case target != nil:
				err = invalid()
			default:
				target = &arg
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if target == nil {
		return nil, invalid()
	}
	u, err := url.Parse(*target)
	if err != nil || u.Host == "" || method != "GET" || originOf(u) != normalizeOrigin(origin) || u.User != nil || u.Fragment != "" {
		return nil, invalid()
	}
	path := u.EscapedPath()
	if path == "" {
		path = "/"
	}
	switch provider {
	case "anthropic":
		specific := anthropicAPIPath.FindStringSubmatch(path)
		if path != "/settings/billing" && path != "/settings/organization" && specific == nil {
			return nil, invalid()
		}
		if specific != nil && !strings.EqualFold(specific[1], organization) {
			return nil, fail(CodeOrganizationMismatch)
		}
	case "openai":
		// Any dashboard request carries the browser session; credit_grants
		// is what is read, so the copied request need not be that one.
		if !openAIDashPath.MatchString(path) {
			return nil, invalid()
		}
		if o, ok := headers["openai-organization"]; ok && o != organization {
			return nil, fail(CodeOrganizationMismatch)
		}
		// The token after "sess-" is 8..8192 characters (RE2 caps repeats).
		if auth := headers["authorization"]; !sessionBearer.MatchString(auth) || len([]rune(auth)) < 20 || len([]rune(auth)) > 8204 {
			return nil, invalid()
		}
	default:
		return nil, invalid()
	}
	cookies := []Cookie{}
	for part := range strings.SplitSeq(headers["cookie"], ";") {
		if strings.TrimSpace(part) == "" {
			continue
		}
		at := strings.IndexByte(part, '=')
		if at < 1 {
			return nil, invalid()
		}
		name, value := strings.TrimSpace(part[:at]), strings.TrimSpace(part[at+1:])
		if !cookieName.MatchString(name) || strings.ContainsAny(value, "\r\n\x00") {
			return nil, invalid()
		}
		// Browsers send a name twice when cookies with different paths
		// match; the first is the most specific.
		if hasCookie(cookies, name) {
			continue
		}
		cookies = append(cookies, Cookie{Name: name, Value: value})
	}
	if provider == "anthropic" && len(cookies) == 0 {
		return nil, invalid()
	}
	kept := map[string]string{}
	for _, k := range []string{"user-agent", "accept-language"} {
		if v, ok := headers[k]; ok {
			kept[k] = v
		}
	}
	if provider == "openai" {
		kept["authorization"], kept["openai-organization"] = headers["authorization"], organization
	}
	return &Session{Provider: provider, Origin: normalizeOrigin(origin), Headers: kept, Cookies: cookies}, nil
}

func hasCookie(cs []Cookie, name string) bool {
	for _, c := range cs {
		if c.Name == name {
			return true
		}
	}
	return false
}

// originOf is the URL's origin as a browser serializes it: lower-case scheme
// and host, default port dropped.
func originOf(u *url.URL) string {
	scheme, host := strings.ToLower(u.Scheme), strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if p := u.Port(); p != "" && !(scheme == "https" && p == "443") && !(scheme == "http" && p == "80") {
		host += ":" + p
	}
	return scheme + "://" + host
}

func normalizeOrigin(o string) string {
	u, err := url.Parse(o)
	if err != nil || u.Host == "" {
		return o
	}
	return originOf(u)
}

// ValidOrigin reports whether o is a usable billing origin: https, or http
// on a loopback host (for tests), with no path, query, fragment or userinfo.
// It returns the normalized origin.
func ValidOrigin(o string) (string, bool) {
	u, err := url.Parse(o)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", false
	}
	h := strings.ToLower(u.Hostname())
	if !(u.Scheme == "https" || u.Scheme == "http" && (h == "127.0.0.1" || h == "::1" || h == "localhost")) {
		return "", false
	}
	return originOf(u), true
}
