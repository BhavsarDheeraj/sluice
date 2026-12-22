package mail

// This file is the SMTP transport: one connection per message to a
// submission server, with TLS and AUTH, built on net/smtp.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	netmail "net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// SMTPOptions says which server an SMTPClient talks to (config.SMTP) and the
// sender address.
type SMTPOptions struct {
	Host     string // hostname or IP, without brackets
	Port     int
	Username string // "" = no AUTH
	Password string
	// ImplicitTLS is smtps://: TLS from the first byte. Without it the client
	// upgrades the connection with STARTTLS and refuses to go on if the
	// server does not offer it.
	ImplicitTLS bool
	From        string // sender address, e.g. sluice@example.com
}

// SMTPClient sends email through one SMTP server.
//
// Encryption is never optional away from the machine itself: an smtps://
// server is spoken to over TLS from the first byte, and an smtp:// server
// must offer STARTTLS, or nothing is sent (no AUTH, no message). Only a
// loopback host (localhost, 127.0.0.0/8, ::1) is spoken to in plain text,
// for a local relay; STARTTLS is not attempted there, because such relays
// rarely hold a certificate that verifies.
type SMTPClient struct {
	host, addr  string
	user, pass  string
	implicitTLS bool
	from        string
	domain      string   // of from, for Message-ID
	secrets     []string // never to appear in an error

	// Policy and plumbing, replaced in tests.
	plainOK     func(host string) bool // may this host be spoken to without TLS?
	tlsConfig   *tls.Config            // nil: the system roots
	helo        string
	dialTimeout time.Duration
	ioTimeout   time.Duration // the whole exchange after connecting
	now         func() time.Time
}

var heloRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)

// NewSMTPClient builds a client. Nothing is dialled until Send.
func NewSMTPClient(o SMTPOptions) (*SMTPClient, error) {
	if o.Host == "" || o.Port < 1 || o.Port > 65535 {
		return nil, errors.New("smtp: a host and a port between 1 and 65535 are required")
	}
	if (o.Username == "") != (o.Password == "") {
		return nil, errors.New("smtp: a user and a password are required together")
	}
	if err := checkAddress("sender", Address{Email: o.From}); err != nil {
		return nil, fmt.Errorf("smtp: %w", err)
	}
	helo, err := os.Hostname()
	if err != nil || !heloRe.MatchString(helo) {
		helo = "localhost"
	}
	c := &SMTPClient{host: o.Host, addr: net.JoinHostPort(o.Host, strconv.Itoa(o.Port)), user: o.Username, pass: o.Password,
		implicitTLS: o.ImplicitTLS, from: o.From, domain: o.From[strings.LastIndexByte(o.From, '@')+1:],
		plainOK: loopback, helo: helo, dialTimeout: 15 * time.Second, ioTimeout: 60 * time.Second, now: time.Now}
	if o.Password != "" {
		// The password, and the forms it travels in (AUTH PLAIN, AUTH LOGIN).
		c.secrets = []string{o.Password, base64.StdEncoding.EncodeToString([]byte("\x00" + o.Username + "\x00" + o.Password)),
			base64.StdEncoding.EncodeToString([]byte(o.Password))}
	}
	return c, nil
}

// From is the sender address.
func (c *SMTPClient) From() string { return c.from }

// Transport is "smtp".
func (c *SMTPClient) Transport() string { return TransportSMTP }

// errPolicy is a refusal of ours, not the server's: retrying cannot help.
type errPolicy struct{ msg string }

func (e *errPolicy) Error() string { return e.msg }

// Send delivers one message to the server and returns its Message-ID.
//
// Failures are classified for the notifier's retries: a network error or a
// 4xx reply is temporary (Retry), a 5xx reply or a refusal of ours (no
// STARTTLS, an untrusted certificate, a bad address) is final.
//
// One window is neither. SMTP has no idempotency key, so the server cannot
// recognise a second copy of a message. Once it has answered DATA with 354,
// the message is being handed over; if the connection then breaks, times out
// or is cancelled before a definite reply to the end of the message arrives,
// the server may already have accepted it. Sending again could put the same
// API key in the inbox twice, so that case is reported as Ambiguous and is
// never retried: it is treated as "sent, or failed for good", and the audit
// row says the outcome is unknown. requestID is used as the Message-ID, the
// same on every try, so a receiver that de-duplicates by it still can.
func (c *SMTPClient) Send(ctx context.Context, m Message, requestID string, firstSent time.Time) (string, error) {
	raw, msgID, rcpts, err := c.compose(m, requestID, firstSent)
	if err != nil {
		return "", &SendError{Transport: TransportSMTP, Msg: err.Error()}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	dctx, cancel := context.WithTimeout(ctx, c.dialTimeout)
	conn, err := c.connect(dctx)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", c.failure("connect", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(c.ioTimeout))
	// A cancelled ctx (shutdown, an abandoned test email) unblocks the exchange.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	stage, handedOver := "greeting", false
	err = func() error {
		cl, err := smtp.NewClient(conn, c.host)
		if err != nil {
			return err
		}
		stage = "EHLO"
		if err := cl.Hello(c.helo); err != nil {
			return err
		}
		if !c.implicitTLS && !c.plainOK(c.host) {
			stage = "STARTTLS"
			if ok, _ := cl.Extension("STARTTLS"); !ok {
				return &errPolicy{"the server does not offer STARTTLS; nothing was sent, because the connection would not be encrypted " +
					"(use smtps:// for a TLS-only port)"}
			}
			if err := cl.StartTLS(c.tlsCfg()); err != nil {
				return err
			}
		}
		if c.user != "" {
			stage = "AUTH"
			a, err := c.auth(cl)
			if err != nil {
				return err
			}
			if err := cl.Auth(a); err != nil {
				return err
			}
		}
		stage = "MAIL FROM"
		if err := cl.Mail(c.from); err != nil {
			return err
		}
		stage = "RCPT TO"
		for _, r := range rcpts {
			if err := cl.Rcpt(r); err != nil {
				return err
			}
		}
		stage = "DATA"
		w, err := cl.Data()
		if err != nil {
			return err
		}
		stage, handedOver = "message", true
		if _, err := w.Write(raw); err != nil {
			return err
		}
		if err := w.Close(); err != nil { // sends the final "." and reads the reply
			return err
		}
		_ = cl.Quit() // the message is accepted; a lost goodbye changes nothing
		return nil
	}()
	if err == nil {
		return msgID, nil
	}
	var reply *textproto.Error
	var policy *errPolicy
	switch {
	case errors.As(err, &reply) && handedOver && reply.Code/100 == 2:
		return msgID, nil // accepted with a 2xx other than 250
	case errors.As(err, &reply), errors.As(err, &policy):
		return "", c.failure(stage, err)
	case handedOver:
		return "", &SendError{Transport: TransportSMTP, Ambiguous: true,
			Msg: "the connection was lost after the message was handed to the server and before its answer arrived (" + c.clean(err.Error()) +
				"); the email may or may not have been delivered, and it is not sent again because SMTP cannot tell a second copy from the first"}
	case ctx.Err() != nil:
		return "", ctx.Err()
	}
	return "", c.failure(stage, err)
}

// failure turns an error met at stage into a SendError: an SMTP reply is
// temporary when 4xx, a refusal of ours or an untrusted certificate is
// final, anything else is the network and worth another try.
func (c *SMTPClient) failure(stage string, err error) *SendError {
	se := &SendError{Transport: TransportSMTP}
	var reply *textproto.Error
	var policy *errPolicy
	var cert *tls.CertificateVerificationError
	switch {
	case errors.As(err, &reply):
		se.Status, se.Msg, se.Retry = reply.Code, c.clean(reply.Msg)+" (at "+stage+")", reply.Code >= 400 && reply.Code < 500
	case errors.As(err, &policy):
		se.Msg = policy.msg
	case errors.As(err, &cert):
		se.Msg = stage + ": the server's TLS certificate is not trusted: " + c.clean(err.Error())
	default:
		se.Msg, se.Retry = stage+": "+c.clean(err.Error()), true
	}
	return se
}

// clean makes server or network text safe and short for logs and the audit
// log: one line, no credentials.
func (c *SMTPClient) clean(s string) string {
	for _, secret := range c.secrets {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func (c *SMTPClient) connect(ctx context.Context) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", c.addr)
	if err != nil || !c.implicitTLS {
		return conn, err
	}
	tc := tls.Client(conn, c.tlsCfg())
	if err := tc.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, err
	}
	return tc, nil
}

func (c *SMTPClient) tlsCfg() *tls.Config {
	cfg := &tls.Config{}
	if c.tlsConfig != nil {
		cfg = c.tlsConfig.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = c.host
	}
	if cfg.MinVersion == 0 {
		cfg.MinVersion = tls.VersionTLS12
	}
	return cfg
}

// auth picks the login mechanism: PLAIN, or LOGIN for servers that offer
// only that. Send has already made sure the connection is encrypted or
// local, so both may carry the password.
func (c *SMTPClient) auth(cl *smtp.Client) (smtp.Auth, error) {
	_, offered := cl.Extension("AUTH")
	mechs := strings.Fields(strings.ToUpper(offered))
	switch {
	case slices.Contains(mechs, "PLAIN"):
		return plainAuth{c.user, c.pass}, nil
	case slices.Contains(mechs, "LOGIN"):
		return &loginAuth{user: c.user, pass: c.pass}, nil
	}
	return nil, &errPolicy{"the server does not offer AUTH PLAIN or AUTH LOGIN, so the user and password cannot be used"}
}

type plainAuth struct{ user, pass string }

func (a plainAuth) Start(*smtp.ServerInfo) (string, []byte, error) {
	return "PLAIN", []byte("\x00" + a.user + "\x00" + a.pass), nil
}

func (a plainAuth) Next(_ []byte, more bool) ([]byte, error) {
	if more {
		return nil, errors.New("unexpected challenge during AUTH PLAIN")
	}
	return nil, nil
}

// loginAuth is the unregistered but common AUTH LOGIN: the server asks for
// the user, then the password.
type loginAuth struct {
	user, pass string
	step       int
}

func (a *loginAuth) Start(*smtp.ServerInfo) (string, []byte, error) { return "LOGIN", nil, nil }

func (a *loginAuth) Next(_ []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	a.step++
	switch a.step {
	case 1:
		return []byte(a.user), nil
	case 2:
		return []byte(a.pass), nil
	}
	return nil, errors.New("unexpected challenge during AUTH LOGIN")
}

// ---------- the message ----------

var messageIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// compose builds the RFC 5322 message (CRLF line endings, 7-bit clean) and
// the envelope recipients. Every value that ends up in a header is checked
// first: a line break in an address or the subject would let its author add
// headers or recipients of their own.
func (c *SMTPClient) compose(m Message, requestID string, firstSent time.Time) (raw []byte, msgID string, rcpts []string, err error) {
	if len(m.To) == 0 {
		return nil, "", nil, errors.New("no recipients")
	}
	seen := map[string]bool{}
	lists := map[string]string{}
	for _, l := range []struct {
		name string
		list []Address
		rcpt bool
	}{{"To", m.To, true}, {"Cc", m.CC, true}, {"Reply-To", m.ReplyTo, false}} {
		var parts []string
		for _, a := range l.list {
			if err := checkAddress(l.name, a); err != nil {
				return nil, "", nil, err
			}
			parts = append(parts, (&netmail.Address{Name: a.Name, Address: a.Email}).String())
			if k := strings.ToLower(a.Email); l.rcpt && !seen[k] {
				seen[k] = true
				rcpts = append(rcpts, a.Email)
			}
		}
		lists[l.name] = strings.Join(parts, ",\r\n ") // one address per line
	}
	if err := checkHeaderText("subject", m.Subject); err != nil {
		return nil, "", nil, err
	}
	if !messageIDRe.MatchString(requestID) {
		requestID = newRequestID()
	}
	msgID = "<" + requestID + "@" + c.domain + ">"
	if firstSent.IsZero() {
		firstSent = c.now()
	}

	var b bytes.Buffer
	header := func(name, value string) {
		if value != "" {
			b.WriteString(name + ": " + value + "\r\n")
		}
	}
	header("Date", firstSent.UTC().Format("Mon, 02 Jan 2006 15:04:05 -0700"))
	header("From", c.from)
	header("To", lists["To"])
	header("Cc", lists["Cc"])
	header("Reply-To", lists["Reply-To"])
	b.WriteString(fold("Subject: "+encodeSubject(m.Subject, 75-len("Subject: "))) + "\r\n")
	header("Message-ID", msgID)
	header("MIME-Version", "1.0")

	part := func(w io.Writer, body string) error {
		qp := quotedprintable.NewWriter(w) // lines of at most 76 bytes, ending in CRLF
		if _, err := qp.Write([]byte(body)); err != nil {
			return err
		}
		return qp.Close()
	}
	partHeader := func(ct string) textproto.MIMEHeader {
		return textproto.MIMEHeader{"Content-Type": {ct + "; charset=utf-8"}, "Content-Transfer-Encoding": {"quoted-printable"}}
	}
	if m.HTML == "" {
		header("Content-Type", "text/plain; charset=utf-8")
		header("Content-Transfer-Encoding", "quoted-printable")
		b.WriteString("\r\n")
		if err := part(&b, m.Text); err != nil {
			return nil, "", nil, err
		}
		return b.Bytes(), msgID, rcpts, nil
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	// Least faithful first: a reader shows the last part it can display.
	for _, p := range []struct{ ct, body string }{{"text/plain", m.Text}, {"text/html", m.HTML}} {
		w, err := mw.CreatePart(partHeader(p.ct))
		if err == nil {
			err = part(w, p.body)
		}
		if err != nil {
			return nil, "", nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", nil, err
	}
	header("Content-Type", "multipart/alternative;\r\n boundary=\""+mw.Boundary()+"\"")
	b.WriteString("\r\n")
	b.Write(body.Bytes())
	return b.Bytes(), msgID, rcpts, nil
}

// checkAddress accepts a plain ASCII mailbox, user@domain, and a display
// name without control characters.
func checkAddress(kind string, a Address) error {
	e := a.Email
	at := strings.LastIndexByte(e, '@')
	if e == "" || len(e) > 254 || at < 1 || at == len(e)-1 || strings.Count(e, "@") != 1 || strings.ContainsAny(e, "<>()[],;:\\\"") {
		return fmt.Errorf("the %s address %s is not a plain email address", kind, quoteShort(e))
	}
	for _, r := range e {
		if r <= ' ' || r >= 0x7f {
			return fmt.Errorf("the %s address %s has a space, line break, control or non-ASCII character", kind, quoteShort(e))
		}
	}
	return checkHeaderText(kind+" name", a.Name)
}

// checkHeaderText refuses control characters, above all CR and LF, in text
// bound for a header.
func checkHeaderText(kind, s string) error {
	for _, r := range s {
		if r < ' ' || r == 0x7f {
			return fmt.Errorf("the %s %s has a line break or control character", kind, quoteShort(s))
		}
	}
	return nil
}

func quoteShort(s string) string {
	if len(s) > 80 {
		s = s[:80] + "…"
	}
	return strconv.Quote(s)
}

// encodeSubject leaves a plain ASCII subject alone and writes any other as
// RFC 2047 encoded-words ("=?utf-8?q?…?="), split with spaces that fold can
// break at. A word is at most 75 bytes, the first at most first, so that
// with "Subject: " before it no line passes 76; a character is never split
// between two words. (mime.QEncoding makes every word 75 bytes long, which
// puts the first line over the limit.)
func encodeSubject(s string, first int) string {
	plain := !strings.Contains(s, "=?") // text that looks encoded is encoded too, so it reads as written
	for i := 0; plain && i < len(s); i++ {
		plain = s[i] >= ' ' && s[i] < 0x7f
	}
	if plain {
		return s
	}
	const open, end = "=?utf-8?q?", "?="
	var b strings.Builder
	b.WriteString(open)
	n, limit := len(open)+len(end), first
	for _, r := range s {
		var enc string
		switch {
		case r == ' ':
			enc = "_"
		case r >= '0' && r <= '9', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', strings.ContainsRune("!*+-/", r):
			enc = string(r)
		default:
			for _, c := range []byte(string(r)) {
				enc += fmt.Sprintf("=%02X", c)
			}
		}
		if n+len(enc) > limit {
			b.WriteString(end + " " + open)
			n, limit = len(open)+len(end), 75
		}
		b.WriteString(enc)
		n += len(enc)
	}
	b.WriteString(end)
	return b.String()
}

// fold breaks a header line at its spaces so that no line is longer than 76
// bytes where a space allows it (RFC 5322 2.2.3). Unfolding gives back the
// line unchanged.
func fold(line string) string {
	var b strings.Builder
	n := 0 // bytes on the current line
	for i, word := range strings.Split(line, " ") {
		switch {
		case i == 0:
		case i > 1 && word != "" && n+1+len(word) > 76: // never straight after "Name:"
			b.WriteString("\r\n ")
			n = 1
		default:
			b.WriteByte(' ')
			n++
		}
		b.WriteString(word)
		n += len(word)
	}
	return b.String()
}
