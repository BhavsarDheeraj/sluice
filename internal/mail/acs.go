package mail

// This file is the Azure Communication Services (ACS) Email transport. It
// calls the REST API directly with HMAC-SHA256 request signing, so there is
// no SDK and no extra process.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// apiVersion is the GA version of the ACS Email send API.
const apiVersion = "2023-03-31"

// Client sends email from one ACS resource and sender address.
type Client struct {
	endpoint *url.URL // https://<resource>.communication.azure.com
	key      []byte   // decoded access key
	from     string
	hc       *http.Client
	now      func() time.Time
}

// ParseConnectionString reads an ACS connection string,
// "endpoint=https://….communication.azure.com/;accesskey=…". The endpoint
// must be https (http only on a loopback host, for tests).
func ParseConnectionString(cs string) (endpoint *url.URL, key []byte, err error) {
	var ep, ak string
	for _, part := range strings.Split(strings.TrimSpace(cs), ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "endpoint":
			ep = strings.TrimSpace(v)
		case "accesskey":
			ak = strings.TrimSpace(v) // Cut splits at the first "=", so base64 padding stays
		}
	}
	if ep == "" || ak == "" {
		return nil, nil, errors.New("must look like endpoint=https://….communication.azure.com/;accesskey=…")
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, nil, errors.New("endpoint must be an origin like https://….communication.azure.com/")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && loopback(u.Hostname())) {
		return nil, nil, errors.New("endpoint must be https")
	}
	key, err = base64.StdEncoding.DecodeString(ak)
	if err != nil || len(key) == 0 {
		return nil, nil, errors.New("accesskey must be base64")
	}
	u.Path = ""
	return u, key, nil
}

func loopback(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// NewClient builds a client from a connection string and sender address (a
// MailFrom address of a domain linked to the resource, e.g. sluice@example.com).
// hc nil uses a 30 s timeout.
func NewClient(connectionString, from string, hc *http.Client) (*Client, error) {
	ep, key, err := ParseConnectionString(connectionString)
	if err != nil {
		return nil, err
	}
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{endpoint: ep, key: key, from: from, hc: hc, now: time.Now}, nil
}

// From is the sender address.
func (c *Client) From() string { return c.from }

// Transport is "acs".
func (c *Client) Transport() string { return TransportACS }

// Send submits one message. ACS accepts it (202) and delivers it on its own
// queue. requestID makes retries of the same message idempotent: pass the
// same id and firstSent on every try.
func (c *Client) Send(ctx context.Context, m Message, requestID string, firstSent time.Time) (operationID string, err error) {
	if len(m.To) == 0 {
		return "", &SendError{Transport: TransportACS, Msg: "no recipients"}
	}
	body := map[string]any{
		"senderAddress": c.from,
		"content":       map[string]string{"subject": m.Subject, "plainText": m.Text, "html": m.HTML},
		"recipients":    map[string]any{"to": m.To},
	}
	if len(m.CC) > 0 {
		body["recipients"].(map[string]any)["cc"] = m.CC
	}
	if len(m.ReplyTo) > 0 {
		body["replyTo"] = m.ReplyTo
	}
	b, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	pathAndQuery := "/emails:send?api-version=" + apiVersion
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint.Scheme+"://"+c.endpoint.Host+pathAndQuery, bytes.NewReader(b))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Repeatability-Request-ID", requestID)
	req.Header.Set("Repeatability-First-Sent", firstSent.UTC().Format(http.TimeFormat))
	c.sign(req, pathAndQuery, b)
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", &SendError{Transport: TransportACS, Msg: "request failed: " + scrub(err.Error()), Retry: true}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusOK {
		var op struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(raw, &op) == nil && op.ID != "" {
			return op.ID, nil
		}
		return resp.Header.Get("Operation-Id"), nil
	}
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &e)
	se := &SendError{Transport: TransportACS, Status: resp.StatusCode, Code: e.Error.Code, Msg: e.Error.Message}
	if se.Msg == "" {
		se.Msg = http.StatusText(resp.StatusCode)
	}
	se.Retry = resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 || resp.StatusCode == 408 // request timeout
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s > 0 {
		se.After = time.Duration(s) * time.Second
	}
	return "", se
}

// sign adds the HMAC-SHA256 headers ACS expects:
// StringToSign = VERB\nPathAndQuery\nx-ms-date;host;x-ms-content-sha256.
func (c *Client) sign(req *http.Request, pathAndQuery string, body []byte) {
	sum := sha256.Sum256(body)
	hash := base64.StdEncoding.EncodeToString(sum[:])
	date := c.now().UTC().Format(http.TimeFormat)
	host := c.endpoint.Host
	mac := hmac.New(sha256.New, c.key)
	mac.Write([]byte(req.Method + "\n" + pathAndQuery + "\n" + date + ";" + host + ";" + hash))
	req.Header.Set("x-ms-date", date)
	req.Header.Set("x-ms-content-sha256", hash)
	req.Header.Set("Authorization", "HMAC-SHA256 SignedHeaders=x-ms-date;host;x-ms-content-sha256&Signature="+
		base64.StdEncoding.EncodeToString(mac.Sum(nil)))
}

// scrub drops anything URL-like from a transport error (it never holds the
// key, but keeps logs short).
func scrub(s string) string {
	if i := strings.Index(s, "\": "); i >= 0 {
		return s[i+3:]
	}
	return s
}

// newRequestID is a random UUIDv4 for Repeatability-Request-ID.
func newRequestID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}
