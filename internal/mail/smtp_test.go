package mail

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	netmail "net/mail"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

const smtpUser, smtpPass = "mailer@example.com", "s3cr3t/pass word"

func withAuth(f *fakeSMTP) { f.mechs, f.user, f.pass = "PLAIN LOGIN", smtpUser, smtpPass }

var sample = Message{
	To:      []Address{{Email: "alex.k@example.com"}},
	CC:      []Address{{Email: "root@example.com", Name: "Röot Owner"}, {Email: "nina@example.com"}},
	ReplyTo: []Address{{Email: "nina@example.com"}},
	Subject: "Your API key for Café “Flow” is ready",
	Text:    "Hi Alex,\n\nYour key: gw_abc123\n.a line that starts with a dot\nNaïve café, a line long enough that quoted-printable has to wrap it somewhere past the seventy-sixth column.\n",
	HTML:    "<p>Hi Alex,</p>\n<p>Your key: <code>gw_abc123</code> — naïve café</p>\n",
}

// sendErr is the *SendError a failed Send must return.
func sendErr(t *testing.T, err error) *SendError {
	t.Helper()
	var se *SendError
	if !errors.As(err, &se) || se.Transport != TransportSMTP {
		t.Fatalf("err = %v (%T), want an SMTP *SendError", err, err)
	}
	return se
}

// parsed is a received message read back the way a mail client reads it.
type parsed struct {
	header netmail.Header
	ctype  string
	parts  []parsedPart
}

type parsedPart struct{ ctype, charset, body string }

func parseMail(t *testing.T, raw []byte) parsed {
	t.Helper()
	// CRLF everywhere, and no line near the 998-byte limit.
	for _, line := range strings.SplitAfter(string(raw), "\n") {
		if line != "" && (!strings.HasSuffix(line, "\r\n") || strings.Contains(strings.TrimSuffix(line, "\r\n"), "\r") || len(line) > 78) {
			t.Errorf("bad line (no CRLF, a stray CR, or longer than 78 bytes): %q", line)
		}
	}
	msg, err := netmail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("read message: %v\n%s", err, raw)
	}
	p := parsed{header: msg.Header}
	ct, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("content type: %v", err)
	}
	p.ctype = ct
	if !strings.HasPrefix(ct, "multipart/") {
		return p
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	for {
		// NextRawPart leaves the transfer encoding alone, so it can be checked.
		part, err := mr.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("next part: %v", err)
		}
		if cte := part.Header.Get("Content-Transfer-Encoding"); cte != "quoted-printable" {
			t.Errorf("part transfer encoding = %q", cte)
		}
		pct, pparams, err := mime.ParseMediaType(part.Header.Get("Content-Type"))
		if err != nil {
			t.Fatalf("part content type: %v", err)
		}
		enc, _ := io.ReadAll(part)
		for _, b := range enc {
			if b > 126 {
				t.Fatalf("%s part is not 7-bit clean", pct)
			}
		}
		body, err := io.ReadAll(newQPReader(enc))
		if err != nil {
			t.Fatalf("decode %s: %v", pct, err)
		}
		p.parts = append(p.parts, parsedPart{pct, pparams["charset"], strings.ReplaceAll(string(body), "\r\n", "\n")})
	}
	return p
}

func addresses(t *testing.T, h netmail.Header, key string) string {
	t.Helper()
	list, err := h.AddressList(key)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	var out []string
	for _, a := range list {
		out = append(out, strings.TrimSpace(a.Name+" <"+a.Address+">"))
	}
	return strings.Join(out, ", ")
}

// checkSample asserts m is the sample message, complete and well formed.
func checkSample(t *testing.T, m smtpMsg, id string) {
	t.Helper()
	if m.from != "sluice@example.com" || strings.Join(m.rcpts, ",") != "alex.k@example.com,root@example.com,nina@example.com" || m.bareLF {
		t.Fatalf("envelope from %q to %v, bare LF %v", m.from, m.rcpts, m.bareLF)
	}
	p := parseMail(t, m.data)
	h := p.header
	if got := addresses(t, h, "From"); got != "<sluice@example.com>" {
		t.Errorf("From = %q", got)
	}
	if got := addresses(t, h, "To"); got != "<alex.k@example.com>" {
		t.Errorf("To = %q", got)
	}
	if got := addresses(t, h, "Cc"); got != "Röot Owner <root@example.com>, <nina@example.com>" {
		t.Errorf("Cc = %q", got)
	}
	if got := addresses(t, h, "Reply-To"); got != "<nina@example.com>" {
		t.Errorf("Reply-To = %q", got)
	}
	if raw := h.Get("Subject"); !strings.HasPrefix(raw, "=?utf-8?q?") || strings.ContainsAny(raw, "é“") {
		t.Errorf("subject is not RFC 2047 encoded: %q", raw)
	}
	if got, err := new(mime.WordDecoder).DecodeHeader(h.Get("Subject")); err != nil || got != sample.Subject {
		t.Errorf("subject = %q, %v", got, err)
	}
	if d, err := h.Date(); err != nil || time.Since(d) > time.Hour || time.Since(d) < -time.Minute {
		t.Errorf("Date = %v, %v", d, err)
	}
	if got := h.Get("Message-Id"); got != id || !regexp.MustCompile(`^<[A-Za-z0-9._-]+@example\.com>$`).MatchString(got) {
		t.Errorf("Message-ID = %q, Send returned %q", got, id)
	}
	if h.Get("Mime-Version") != "1.0" || h.Get("Bcc") != "" {
		t.Errorf("MIME-Version %q, Bcc %q", h.Get("Mime-Version"), h.Get("Bcc"))
	}
	if p.ctype != "multipart/alternative" || len(p.parts) != 2 {
		t.Fatalf("content type %q with %d parts", p.ctype, len(p.parts))
	}
	if a := p.parts[0]; a.ctype != "text/plain" || a.charset != "utf-8" || a.body != sample.Text {
		t.Errorf("text part = %+v", a)
	}
	if a := p.parts[1]; a.ctype != "text/html" || a.charset != "utf-8" || a.body != sample.HTML {
		t.Errorf("html part = %+v", a)
	}
}

func TestSMTPSendsOverSTARTTLS(t *testing.T) {
	f := newFakeSMTP(t, func(f *fakeSMTP) { f.startTLS = true; withAuth(f) })
	id, err := f.client(true).Send(t.Context(), sample, "3f0e5c1a-0000-4000-8000-000000000001", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	msgs, conns, _ := f.snapshot()
	if len(msgs) != 1 || conns != 1 || !msgs[0].tls || msgs[0].user != smtpUser {
		t.Fatalf("messages %d, connections %d: %+v", len(msgs), conns, msgs)
	}
	if id != "<3f0e5c1a-0000-4000-8000-000000000001@example.com>" {
		t.Errorf("message id = %q", id)
	}
	checkSample(t, msgs[0], id)
	if !f.saw("STARTTLS") || !f.saw("AUTH PLAIN ") || !f.saw("QUIT") {
		t.Errorf("commands: %v", f.cmds)
	}
}

func TestSMTPSendsOverImplicitTLS(t *testing.T) {
	f := newFakeSMTP(t, func(f *fakeSMTP) { f.implicitTLS = true; withAuth(f) })
	id, err := f.client(true).Send(t.Context(), sample, "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	msgs, _, _ := f.snapshot()
	if len(msgs) != 1 || !msgs[0].tls || msgs[0].user != smtpUser || f.saw("STARTTLS") {
		t.Fatalf("messages: %+v, commands %v", msgs, f.cmds)
	}
	checkSample(t, msgs[0], id) // no request id: a random Message-ID
}

// A server that only offers AUTH LOGIN (Microsoft 365 does) still gets the login.
func TestSMTPFallsBackToAuthLogin(t *testing.T) {
	f := newFakeSMTP(t, func(f *fakeSMTP) { f.startTLS = true; withAuth(f); f.mechs = "LOGIN XOAUTH2" })
	if _, err := f.client(true).Send(t.Context(), sample, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if msgs, _, _ := f.snapshot(); len(msgs) != 1 || msgs[0].user != smtpUser || !f.saw("AUTH LOGIN") {
		t.Fatalf("messages: %+v, commands %v", msgs, f.cmds)
	}
	// Neither mechanism on offer: refused for good, before any login is tried.
	f = newFakeSMTP(t, func(f *fakeSMTP) { f.startTLS = true; withAuth(f); f.mechs = "XOAUTH2" })
	_, err := f.client(true).Send(t.Context(), sample, "", time.Time{})
	if se := sendErr(t, err); se.Retry || f.saw("AUTH") || f.saw("MAIL") {
		t.Fatalf("err = %v, commands %v", err, f.cmds)
	}
}

// A server on the network that does not offer STARTTLS gets nothing: no
// login, no message.
func TestSMTPRefusesToSendWithoutSTARTTLS(t *testing.T) {
	f := newFakeSMTP(t, withAuth)
	_, err := f.client(true).Send(t.Context(), sample, "", time.Time{})
	se := sendErr(t, err)
	if se.Retry || se.Ambiguous || !strings.Contains(se.Msg, "does not offer STARTTLS") {
		t.Fatalf("err = %+v", se)
	}
	if msgs, _, _ := f.snapshot(); len(msgs) != 0 || f.saw("AUTH") || f.saw("MAIL") {
		t.Fatalf("the client went on without TLS: %v", f.cmds)
	}

	// STARTTLS behind a certificate nobody vouches for is refused the same way.
	f = newFakeSMTP(t, func(f *fakeSMTP) { f.startTLS = true; withAuth(f) })
	c := f.client(true)
	c.tlsConfig = nil // the system roots do not know the fake's certificate
	_, err = c.Send(t.Context(), sample, "", time.Time{})
	if se := sendErr(t, err); se.Retry || !strings.Contains(se.Msg, "certificate is not trusted") {
		t.Fatalf("err = %+v", se)
	}
	if msgs, _, _ := f.snapshot(); len(msgs) != 0 || f.saw("AUTH") || f.saw("MAIL") {
		t.Fatalf("the client went on past a bad certificate: %v", f.cmds)
	}
	// And so is smtps:// behind one.
	f = newFakeSMTP(t, func(f *fakeSMTP) { f.implicitTLS = true; withAuth(f) })
	c = f.client(true)
	c.tlsConfig = nil
	_, err = c.Send(t.Context(), sample, "", time.Time{})
	if se := sendErr(t, err); se.Retry || !strings.Contains(se.Msg, "certificate is not trusted") {
		t.Fatalf("err = %+v", se)
	}
}

// The default policy: a loopback relay is spoken to in plain text, login
// included, and STARTTLS is not attempted even when offered.
func TestSMTPPlainOnLoopback(t *testing.T) {
	for _, offer := range []bool{false, true} {
		f := newFakeSMTP(t, func(f *fakeSMTP) { f.startTLS = offer; withAuth(f) })
		id, err := f.client(false).Send(t.Context(), sample, "", time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		msgs, _, _ := f.snapshot()
		if len(msgs) != 1 || msgs[0].tls || msgs[0].user != smtpUser || f.saw("STARTTLS") {
			t.Fatalf("offer %v: %+v, commands %v", offer, msgs, f.cmds)
		}
		checkSample(t, msgs[0], id)
	}
	// Without credentials there is no AUTH at all.
	f := newFakeSMTP(t, nil)
	if _, err := f.client(false).Send(t.Context(), sample, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if msgs, _, _ := f.snapshot(); len(msgs) != 1 || f.saw("AUTH") {
		t.Fatalf("messages %d, commands %v", len(msgs), f.cmds)
	}
	for h, want := range map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true, "127.0.0.2": true,
		"smtp.example.com": false, "10.0.0.5": false, "localhost.example.com": false, "": false} {
		if loopback(h) != want {
			t.Errorf("loopback(%q) = %v", h, !want)
		}
	}
}

func TestSMTPWrongPasswordIsPermanentAndNeverQuoted(t *testing.T) {
	f := newFakeSMTP(t, func(f *fakeSMTP) { f.startTLS = true; withAuth(f) })
	// A server that echoes what it was sent must not get the password into the log.
	plain := base64.StdEncoding.EncodeToString([]byte("\x00" + smtpUser + "\x00wrong " + smtpPass))
	f.queue("AUTH", "535 5.7.8 bad credentials: "+plain+" / wrong "+smtpPass+" / "+base64.StdEncoding.EncodeToString([]byte("wrong "+smtpPass)))
	c, err := NewSMTPClient(SMTPOptions{Host: "127.0.0.1", Port: f.port, Username: smtpUser, Password: "wrong " + smtpPass, From: "sluice@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	c.tlsConfig, c.plainOK = f.client(true).tlsConfig, func(string) bool { return false }
	_, err = c.Send(t.Context(), sample, "", time.Time{})
	se := sendErr(t, err)
	if se.Retry || se.Ambiguous || se.Status != 535 || !strings.Contains(se.Error(), "smtp email: 535 5.7.8 bad credentials") || !strings.Contains(se.Error(), "AUTH") {
		t.Fatalf("err = %+v", se)
	}
	for _, secret := range []string{smtpPass, plain, base64.StdEncoding.EncodeToString([]byte("wrong " + smtpPass))} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error holds a credential: %v", err)
		}
	}
	if msgs, _, _ := f.snapshot(); len(msgs) != 0 || f.saw("MAIL") {
		t.Fatalf("sent without a login: %v", f.cmds)
	}
	// The real wrong-password answer, without a script.
	f = newFakeSMTP(t, func(f *fakeSMTP) { f.startTLS = true; withAuth(f); f.pass = "something else" })
	c = f.client(true)
	c.pass = smtpPass
	if se := sendErr(t, func() error { _, err := c.Send(t.Context(), sample, "", time.Time{}); return err }()); se.Retry || se.Status != 535 {
		t.Fatalf("err = %+v", se)
	}
}

// Temporary and permanent replies at each stage, and a dead network.
func TestSMTPClassifiesFailures(t *testing.T) {
	for _, tc := range []struct {
		stage, reply string
		status       int
		retry        bool
	}{
		{"CONNECT", "421 4.3.2 too busy", 421, true},
		{"CONNECT", "554 5.7.1 go away", 554, false},
		{"MAIL", "451 4.3.0 try again later", 451, true},
		{"MAIL", "550 5.7.1 sender not allowed", 550, false},
		{"RCPT", "450 4.2.1 mailbox busy", 450, true},
		{"RCPT", "550 5.1.1 no such user", 550, false},
		{"DATA", "452 4.3.1 out of space", 452, true},
		{"DATA", "554 5.6.0 no", 554, false},
		{"END", "451 4.7.1 greylisted", 451, true},
		{"END", "552 5.3.4 too big", 552, false},
		{"MAIL", "DROP", 0, true}, // the connection breaks before the message is handed over
		{"DATA", "DROP", 0, true},
	} {
		f := newFakeSMTP(t, nil)
		f.queue(tc.stage, tc.reply)
		_, err := f.client(false).Send(t.Context(), sample, "", time.Time{})
		se := sendErr(t, err)
		if se.Status != tc.status || se.Retry != tc.retry || se.Ambiguous {
			t.Errorf("%s %q: err = %+v", tc.stage, tc.reply, se)
		}
		if msgs, _, _ := f.snapshot(); len(msgs) != 0 {
			t.Errorf("%s %q: the message was delivered anyway", tc.stage, tc.reply)
		}
	}
	// Nothing listening: worth another try.
	f := newFakeSMTP(t, nil)
	c := f.client(false)
	f.ln.Close()
	_, err := c.Send(t.Context(), sample, "", time.Time{})
	if se := sendErr(t, err); !se.Retry || se.Status != 0 || !strings.Contains(se.Msg, "connect") {
		t.Fatalf("err = %+v", se)
	}
	// A cancelled context before anything was handed over is the context's error.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Send(ctx, sample, "", time.Time{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	// A server that never greets runs into the I/O timeout.
	f = newFakeSMTP(t, nil)
	f.queue("CONNECT", "DROP")
	if _, err := f.client(false).Send(t.Context(), sample, "", time.Time{}); !sendErr(t, err).Retry {
		t.Fatalf("no greeting: %v", err)
	}
}

// SMTP cannot de-duplicate, so a send that may have gone through is not
// tried again.
func TestSMTPLostReplyAfterDataIsAmbiguous(t *testing.T) {
	for _, end := range []string{"ACCEPT+DROP", "DROP"} {
		f := newFakeSMTP(t, nil)
		f.queue("END", end)
		_, err := f.client(false).Send(t.Context(), sample, "", time.Time{})
		se := sendErr(t, err)
		if !se.Ambiguous || se.Retry || !strings.Contains(se.Msg, "may or may not have been delivered") {
			t.Errorf("%s: err = %+v", end, se)
		}
	}
	// A context that ends in that window is ambiguous too, not a plain
	// cancellation the notifier would retry.
	f := newFakeSMTP(t, nil)
	f.queue("END", "ACCEPT+HANG")
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		for len(func() []smtpMsg { m, _, _ := f.snapshot(); return m }()) == 0 {
			time.Sleep(2 * time.Millisecond)
		}
		cancel()
	}()
	_, err := f.client(false).Send(ctx, sample, "", time.Time{})
	if se := sendErr(t, err); !se.Ambiguous || se.Retry {
		t.Fatalf("cancelled after DATA: %+v", se)
	}
	// A reply that takes too long, likewise.
	f = newFakeSMTP(t, nil)
	f.queue("END", "ACCEPT+HANG")
	c := f.client(false)
	c.ioTimeout = 150 * time.Millisecond
	_, err = c.Send(t.Context(), sample, "", time.Time{})
	if se := sendErr(t, err); !se.Ambiguous || se.Retry {
		t.Fatalf("timed out after DATA: %+v", se)
	}
	// A 2xx other than 250 still means accepted.
	f = newFakeSMTP(t, nil)
	f.queue("END", "251 2.0.0 forwarded")
	if _, err := f.client(false).Send(t.Context(), sample, "", time.Time{}); err != nil {
		t.Fatalf("251: %v", err)
	}
}

func TestSMTPRejectsHeaderInjection(t *testing.T) {
	f := newFakeSMTP(t, nil)
	c := f.client(false)
	ok := Address{Email: "alex@example.com"}
	for name, m := range map[string]Message{
		"no recipients":        {Subject: "x", Text: "x"},
		"subject CRLF":         {To: []Address{ok}, Subject: "Hello\r\nBcc: eve@evil.example", Text: "x"},
		"subject LF":           {To: []Address{ok}, Subject: "Hello\nBcc: eve@evil.example", Text: "x"},
		"subject CR":           {To: []Address{ok}, Subject: "Hello\rBcc: eve@evil.example", Text: "x"},
		"subject NUL":          {To: []Address{ok}, Subject: "Hello\x00", Text: "x"},
		"to CRLF":              {To: []Address{{Email: "alex@example.com\r\nBcc: eve@evil.example"}}, Subject: "x", Text: "x"},
		"to LF then RCPT":      {To: []Address{{Email: "alex@example.com>\nRCPT TO:<eve@evil.example"}}, Subject: "x", Text: "x"},
		"to with a second one": {To: []Address{{Email: "alex@example.com, eve@evil.example"}}, Subject: "x", Text: "x"},
		"to angle brackets":    {To: []Address{{Email: "Alex <alex@example.com>"}}, Subject: "x", Text: "x"},
		"to no domain":         {To: []Address{{Email: "alex"}}, Subject: "x", Text: "x"},
		"to empty":             {To: []Address{{}}, Subject: "x", Text: "x"},
		"to non-ASCII":         {To: []Address{{Email: "álex@example.com"}}, Subject: "x", Text: "x"},
		"to name CRLF":         {To: []Address{{Email: "alex@example.com", Name: "Alex\r\nBcc: eve@evil.example"}}, Subject: "x", Text: "x"},
		"cc CRLF":              {To: []Address{ok}, CC: []Address{{Email: "root@example.com\r\nX-Evil: 1"}}, Subject: "x", Text: "x"},
		"reply-to CRLF":        {To: []Address{ok}, ReplyTo: []Address{{Email: "nina@example.com\r\nX-Evil: 1"}}, Subject: "x", Text: "x"},
	} {
		_, err := c.Send(t.Context(), m, "", time.Time{})
		if se := sendErr(t, err); se.Retry || se.Ambiguous {
			t.Errorf("%s: err = %+v", name, se)
		} else if strings.ContainsAny(se.Error(), "\r\n") {
			t.Errorf("%s: the error itself carries a line break: %q", name, se.Error())
		}
	}
	if _, conns, _ := f.snapshot(); conns != 0 {
		t.Fatalf("a refused message still reached the server (%d connections)", conns)
	}
	// A bad sender address or a half-set login is refused when the client is built.
	for _, o := range []SMTPOptions{
		{Host: "127.0.0.1", Port: 25, From: "sluice@example.com\r\nBcc: eve@evil.example"},
		{Host: "127.0.0.1", Port: 25, From: "Sluice <sluice@example.com>"},
		{Host: "127.0.0.1", Port: 25, From: "sluice@example.com", Username: "u"},
		{Host: "", Port: 25, From: "sluice@example.com"},
		{Host: "127.0.0.1", Port: 0, From: "sluice@example.com"},
	} {
		if _, err := NewSMTPClient(o); err == nil {
			t.Errorf("%+v: want error", o)
		}
	}
}

// The body survives as it was written: text only when there is no HTML, a
// long plain subject folded, a request id unfit for a Message-ID replaced.
func TestSMTPMessageShapes(t *testing.T) {
	f := newFakeSMTP(t, nil)
	long := "Your API key for " + strings.Repeat("a rather long application name ", 6) + "is ready"
	m := Message{To: []Address{{Email: "Alex.K@Example.com"}}, CC: []Address{{Email: "alex.k@example.com"}}, Subject: long, Text: "one\r\ntwo\n\n=3D stays literal\n"}
	id, err := f.client(false).Send(t.Context(), m, "not a <valid> id", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	msgs, _, _ := f.snapshot()
	got := msgs[0]
	// The same mailbox in To and Cc is one envelope recipient.
	if len(got.rcpts) != 1 || got.rcpts[0] != "Alex.K@Example.com" || !regexp.MustCompile(`^<[0-9a-f-]{36}@example\.com>$`).MatchString(id) {
		t.Fatalf("rcpts %v, id %q", got.rcpts, id)
	}
	p := parseMail(t, got.data)
	if p.ctype != "text/plain" || p.header.Get("Content-Transfer-Encoding") != "quoted-printable" || p.header.Get("Subject") != long {
		t.Fatalf("content type %q, subject %q", p.ctype, p.header.Get("Subject"))
	}
	if !bytes.Contains(got.data, []byte("Subject: Your API key for")) || !regexp.MustCompile(`(?m)^Subject: .*\r\n .*\r\n .*`).Match(got.data) {
		t.Errorf("the long subject is not folded:\n%s", got.data)
	}
	_, raw, _ := bytes.Cut(got.data, []byte("\r\n\r\n"))
	body, err := io.ReadAll(newQPReader(raw))
	if err != nil || strings.ReplaceAll(string(body), "\r\n", "\n") != "one\ntwo\n\n=3D stays literal\n" {
		t.Fatalf("body = %q, %v", body, err)
	}

	// A long subject with non-ASCII text: several encoded-words, none split
	// inside a character, every line within the limit (parseMail checks).
	wide := strings.Repeat("Schlüssel für “Café” · ", 9) + "=?utf-8?q?not_decoded?="
	if _, err := f.client(false).Send(t.Context(), Message{To: m.To, Subject: wide, Text: "x"}, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	msgs, _, _ = f.snapshot()
	p = parseMail(t, msgs[1].data)
	if got, err := new(mime.WordDecoder).DecodeHeader(p.header.Get("Subject")); err != nil || got != wide || strings.Count(p.header.Get("Subject"), "=?utf-8?q?") < 4 {
		t.Errorf("wide subject = %q, %v (raw %q)", got, err, p.header.Get("Subject"))
	}
	if s := "Plain ASCII: 100% ~ready~ (really)?"; encodeSubject(s, 66) != s {
		t.Errorf("an ASCII subject was encoded: %q", encodeSubject(s, 66))
	}

	for in, want := range map[string]string{
		"Subject: short":                                  "Subject: short",
		"Subject: " + strings.Repeat("x", 90):             "Subject: " + strings.Repeat("x", 90), // no space to break at
		"Subject: " + strings.Repeat("word ", 20) + "end": "",
	} {
		out := fold(in)
		if want != "" && out != want {
			t.Errorf("fold(%q) = %q", in, out)
		}
		for _, line := range strings.Split(out, "\r\n") {
			if want == "" && len(line) > 76 {
				t.Errorf("folded line too long: %q", line)
			}
		}
		if strings.ReplaceAll(out, "\r\n", "") != in {
			t.Errorf("unfolding %q does not give back %q", out, in)
		}
	}
}

// Through the notifier: temporary failures are retried until the server
// takes the message, exactly once.
func TestNotifierRetriesTemporarySMTPFailures(t *testing.T) {
	smtp := newFakeSMTP(t, func(f *fakeSMTP) { f.startTLS = true; withAuth(f) })
	smtp.queue("CONNECT", "421 4.3.2 too busy")
	smtp.queue("RCPT", "451 4.7.1 greylisted, try again")
	f := setupWith(t, smtp.client(true))
	stop := f.run(t)
	defer stop()
	got := f.n.KeyIssued(t.Context(), f.q, f.sec, store.Actor{Email: "Nina@example.com", Role: "admin", Via: store.ViaPortal})
	if strings.Join(got, ",") != "alex.k@example.com,root@example.com,nina@example.com" || f.n.Transport() != TransportSMTP {
		t.Fatalf("recipients = %v via %q", got, f.n.Transport())
	}
	waitFor(t, func() bool { return len(f.audits(t)) == 1 })
	msgs, conns, _ := smtp.snapshot()
	if len(msgs) != 1 || conns != 3 {
		t.Fatalf("delivered %d in %d connections", len(msgs), conns)
	}
	m := msgs[0]
	if m.from != "sluice@example.com" || strings.Join(m.rcpts, ",") != "alex.k@example.com,root@example.com,nina@example.com" || !m.tls {
		t.Fatalf("envelope = %+v", m)
	}
	p := parseMail(t, m.data)
	if addresses(t, p.header, "To") != "<alex.k@example.com>" || addresses(t, p.header, "Cc") != "<root@example.com>, <nina@example.com>" ||
		addresses(t, p.header, "Reply-To") != "<nina@example.com>" || p.header.Get("Subject") != "Your API key for Studio <Flow> is ready" {
		t.Fatalf("headers = %v", p.header)
	}
	if len(p.parts) != 2 || !strings.Contains(p.parts[0].body, f.sec) || !strings.Contains(p.parts[1].body, f.sec) ||
		!strings.Contains(p.parts[1].body, "Studio &lt;Flow&gt;") {
		t.Fatalf("parts = %+v", p.parts)
	}
	ev := f.audits(t)[0]
	var d map[string]any
	if err := json.Unmarshal(ev.Details, &d); err != nil {
		t.Fatal(err)
	}
	if ev.Action != "email.key_sent" || d["transport"] != "smtp" || d["attempts"] != float64(3) || d["message_id"] != p.header.Get("Message-Id") ||
		d["message_id"] == "" || d["operation_id"] != nil || strings.Contains(string(ev.Details), f.sec) || strings.Contains(string(ev.Details), smtpPass) {
		t.Fatalf("audit = %s %s", ev.Action, ev.Details)
	}
}

func TestNotifierDoesNotRetryPermanentSMTPFailures(t *testing.T) {
	smtp := newFakeSMTP(t, nil)
	smtp.queue("MAIL", "550 5.7.1 sender not allowed")
	f := setupWith(t, smtp.client(false))
	stop := f.run(t)
	defer stop()
	f.n.KeyIssued(t.Context(), f.q, f.sec, store.Actor{Email: "nina@example.com", Role: "admin", Via: store.ViaPortal})
	waitFor(t, func() bool { return len(f.audits(t)) == 1 })
	msgs, conns, _ := smtp.snapshot()
	ev := f.audits(t)[0]
	if len(msgs) != 0 || conns != 1 || ev.Action != "email.key_failed" || !strings.Contains(string(ev.Details), "550 5.7.1 sender not allowed") ||
		strings.Contains(string(ev.Details), `"delivery"`) {
		t.Fatalf("delivered %d in %d connections, audit %s %s", len(msgs), conns, ev.Action, ev.Details)
	}
}

// The ambiguous window through the notifier: one try, even at shutdown, and
// an audit row that says the outcome is unknown.
func TestNotifierNeverResendsAnAmbiguousSMTPSend(t *testing.T) {
	check := func(t *testing.T, f *fixture, smtp *fakeSMTP) {
		t.Helper()
		msgs, conns, _ := smtp.snapshot()
		evs := f.audits(t)
		// The server kept the one copy: a second try would have been a duplicate.
		if len(msgs) != 1 || conns != 1 || len(evs) != 1 {
			t.Fatalf("server kept %d in %d connections, %d audit rows", len(msgs), conns, len(evs))
		}
		if ev := evs[0]; ev.Action != "email.key_failed" || !strings.Contains(string(ev.Details), `"delivery":"unknown"`) ||
			!strings.Contains(string(ev.Details), "may or may not have been delivered") || !strings.Contains(ev.Summary, "may not have arrived") {
			t.Fatalf("audit = %s %q %s", ev.Action, ev.Summary, ev.Details)
		}
	}
	t.Run("reply lost", func(t *testing.T) {
		smtp := newFakeSMTP(t, nil)
		smtp.queue("END", "ACCEPT+DROP")
		f := setupWith(t, smtp.client(false))
		stop := f.run(t)
		defer stop()
		f.n.KeyIssued(t.Context(), f.q, f.sec, store.Actor{Email: "nina@example.com", Role: "admin"})
		waitFor(t, func() bool { return len(f.audits(t)) == 1 })
		time.Sleep(20 * time.Millisecond) // longer than every retry wait
		check(t, f, smtp)
	})
	t.Run("shutdown mid-send", func(t *testing.T) {
		smtp := newFakeSMTP(t, nil)
		smtp.queue("END", "ACCEPT+HANG")
		f := setupWith(t, smtp.client(false))
		stop := f.run(t)
		f.n.KeyIssued(t.Context(), f.q, f.sec, store.Actor{Email: "nina@example.com", Role: "admin"})
		waitFor(t, func() bool { m, _, _ := smtp.snapshot(); return len(m) == 1 })
		stop() // cancels the send in flight; Run returns once the last try is over
		check(t, f, smtp)
	})
}

// A send cut short by shutdown before the message was handed over is safe to
// try once more, as with ACS.
func TestNotifierLastTryOverSMTP(t *testing.T) {
	smtp := newFakeSMTP(t, nil)
	f := setupWith(t, smtp.client(false))
	f.n.KeyIssued(t.Context(), f.q, f.sec, store.Actor{Email: "nina@example.com", Role: "admin"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.n.Run(ctx)
	if msgs, _, _ := smtp.snapshot(); len(msgs) != 1 {
		t.Fatalf("delivered %d", len(msgs))
	}
	if err := f.n.SendTest(t.Context(), "root@example.com"); err != nil {
		t.Fatal(err)
	}
	msgs, _, _ := smtp.snapshot()
	if p := parseMail(t, msgs[1].data); len(msgs) != 2 || msgs[1].rcpts[0] != "root@example.com" || p.header.Get("Subject") != "Sluice test email" {
		t.Fatalf("test email = %+v", msgs[1])
	}
}
