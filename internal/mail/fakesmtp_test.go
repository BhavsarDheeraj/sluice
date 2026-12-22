package mail

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"io"
	"math/big"
	"mime/quotedprintable"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeSMTP is an in-process SMTP server on 127.0.0.1: plain, STARTTLS or
// TLS from the first byte, with AUTH PLAIN and LOGIN and scripted replies.
type fakeSMTP struct {
	t    *testing.T
	ln   net.Listener
	port int
	tls  *tls.Config    // the server's side, with a self-signed certificate
	pool *x509.CertPool // trusts that certificate

	implicitTLS bool   // TLS from the first byte (smtps)
	startTLS    bool   // offer STARTTLS
	mechs       string // AUTH mechanisms offered, e.g. "PLAIN LOGIN" ("" = no AUTH)
	user, pass  string

	mu sync.Mutex
	// script queues replies per stage, one used per command: CONNECT, EHLO,
	// STARTTLS, AUTH, MAIL, RCPT, DATA, END (the end of the message). Besides
	// a reply line, a stage takes "DROP" (close the connection, no reply)
	// and END also "ACCEPT+DROP" (keep the message, then close with no
	// reply) and "ACCEPT+HANG" (keep it, then say nothing until the client
	// goes away).
	script map[string][]string
	msgs   []smtpMsg
	conns  int
	cmds   []string // every command line received, AUTH arguments included
	wg     sync.WaitGroup
}

// smtpMsg is one message the server took.
type smtpMsg struct {
	from   string
	rcpts  []string
	data   []byte // as sent, CRLF line endings, dots unstuffed
	tls    bool
	user   string // who authenticated ("" = nobody)
	bareLF bool   // a line did not end in CRLF
}

func newFakeSMTP(t *testing.T, configure func(*fakeSMTP)) *fakeSMTP {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "fake smtp"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"localhost"}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSMTP{t: t, pool: x509.NewCertPool(), script: map[string][]string{},
		tls: &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}}
	f.pool.AddCert(leaf)
	if configure != nil {
		configure(f)
	}
	if f.ln, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	f.port = f.ln.Addr().(*net.TCPAddr).Port
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			conn, err := f.ln.Accept()
			if err != nil {
				return
			}
			f.wg.Add(1)
			go func() { defer f.wg.Done(); f.serve(conn) }()
		}
	}()
	t.Cleanup(func() { f.ln.Close(); f.wg.Wait() })
	return f
}

// client is an SMTPClient for this server that trusts its certificate.
// remote true makes it treat 127.0.0.1 like any host on the network, which
// must be spoken to over TLS.
func (f *fakeSMTP) client(remote bool) *SMTPClient {
	f.t.Helper()
	c, err := NewSMTPClient(SMTPOptions{Host: "127.0.0.1", Port: f.port, Username: f.user, Password: f.pass, ImplicitTLS: f.implicitTLS,
		From: "sluice@example.com"})
	if err != nil {
		f.t.Fatal(err)
	}
	c.tlsConfig = &tls.Config{RootCAs: f.pool}
	c.dialTimeout, c.ioTimeout = 5*time.Second, 5*time.Second
	if remote {
		c.plainOK = func(string) bool { return false }
	}
	return c
}

func (f *fakeSMTP) queue(stage string, replies ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script[stage] = append(f.script[stage], replies...)
}

func (f *fakeSMTP) snapshot() (msgs []smtpMsg, conns int, cmds []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]smtpMsg{}, f.msgs...), f.conns, append([]string{}, f.cmds...)
}

// saw reports whether any command received starts with verb.
func (f *fakeSMTP) saw(verb string) bool {
	_, _, cmds := f.snapshot()
	for _, c := range cmds {
		if strings.HasPrefix(strings.ToUpper(c), verb) {
			return true
		}
	}
	return false
}

func (f *fakeSMTP) serve(conn net.Conn) {
	defer func() { conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	f.mu.Lock()
	f.conns++
	f.mu.Unlock()
	secure := f.implicitTLS
	if secure {
		tc := tls.Server(conn, f.tls)
		if tc.Handshake() != nil {
			return
		}
		conn = tc
	}
	r := bufio.NewReader(conn)
	// reply sends the stage's next scripted line, or def. ok: it was 2xx or
	// 3xx; open false: the script said to drop the connection.
	reply := func(stage, def string) (ok, open bool) {
		f.mu.Lock()
		line := def
		if q := f.script[stage]; len(q) > 0 {
			line, f.script[stage] = q[0], q[1:]
		}
		f.mu.Unlock()
		if line == "DROP" {
			return false, false
		}
		if _, err := conn.Write([]byte(line + "\r\n")); err != nil {
			return false, false
		}
		return line[0] == '2' || line[0] == '3', true
	}
	read := func() (string, bool) {
		line, err := r.ReadString('\n')
		if err != nil {
			return "", false
		}
		line = strings.TrimRight(line, "\r\n")
		f.mu.Lock()
		f.cmds = append(f.cmds, line)
		f.mu.Unlock()
		return line, true
	}
	if ok, open := reply("CONNECT", "220 fake.test ESMTP"); !ok || !open {
		return
	}
	var m smtpMsg
	for {
		line, ok := read()
		if !ok {
			return
		}
		verb, arg, _ := strings.Cut(line, " ")
		open := true
		switch strings.ToUpper(verb) {
		case "EHLO":
			lines := []string{"fake.test"}
			if f.startTLS && !secure {
				lines = append(lines, "STARTTLS")
			}
			if f.mechs != "" {
				lines = append(lines, "AUTH "+f.mechs)
			}
			lines = append(lines, "SIZE 1048576")
			def := ""
			for i, l := range lines {
				sep := "-"
				if i == len(lines)-1 {
					sep = " "
				}
				def += "250" + sep + l + "\r\n"
			}
			_, open = reply("EHLO", strings.TrimSuffix(def, "\r\n"))
		case "HELO":
			_, open = reply("EHLO", "250 fake.test")
		case "STARTTLS":
			if !f.startTLS || secure {
				_, open = reply("STARTTLS", "502 5.5.1 STARTTLS not offered")
				break
			}
			if ok, o := reply("STARTTLS", "220 2.0.0 go ahead"); !o {
				return
			} else if ok {
				tc := tls.Server(conn, f.tls)
				if tc.Handshake() != nil {
					return
				}
				conn, r, secure, m = tc, bufio.NewReader(tc), true, smtpMsg{}
			}
		case "AUTH":
			mech, initial, _ := strings.Cut(arg, " ")
			var user, pass string
			switch strings.ToUpper(mech) {
			case "PLAIN":
				raw, _ := base64.StdEncoding.DecodeString(initial)
				if parts := strings.Split(string(raw), "\x00"); len(parts) == 3 {
					user, pass = parts[1], parts[2]
				}
			case "LOGIN":
				for i, prompt := range []string{"334 VXNlcm5hbWU6", "334 UGFzc3dvcmQ6"} {
					if _, err := conn.Write([]byte(prompt + "\r\n")); err != nil {
						return
					}
					answer, ok := read()
					if !ok {
						return
					}
					raw, _ := base64.StdEncoding.DecodeString(answer)
					if i == 0 {
						user = string(raw)
					} else {
						pass = string(raw)
					}
				}
			}
			def := "535 5.7.8 authentication failed"
			if !strings.Contains(" "+f.mechs+" ", " "+strings.ToUpper(mech)+" ") {
				def = "504 5.5.4 mechanism not offered"
			} else if user == f.user && pass == f.pass && user != "" {
				def = "235 2.7.0 authenticated"
			}
			var ok bool
			if ok, open = reply("AUTH", def); ok {
				m.user = user
			}
		case "*":
			_, open = reply("", "501 5.0.0 cancelled")
		case "MAIL":
			var ok bool
			if ok, open = reply("MAIL", "250 2.1.0 ok"); ok {
				m.from, m.rcpts = between(line), nil
			}
		case "RCPT":
			var ok bool
			if ok, open = reply("RCPT", "250 2.1.5 ok"); ok {
				m.rcpts = append(m.rcpts, between(line))
			}
		case "DATA":
			ok, o := reply("DATA", "354 end with <CRLF>.<CRLF>")
			if !o {
				return
			}
			if !ok {
				break
			}
			var data []byte
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return // the client went away mid-message: nothing is kept
				}
				if l == ".\r\n" {
					break
				}
				if !strings.HasSuffix(l, "\r\n") {
					m.bareLF = true
				}
				data = append(data, strings.TrimPrefix(l, ".")...)
			}
			m.data, m.tls = data, secure
			f.mu.Lock()
			end := "250 2.0.0 queued"
			if q := f.script["END"]; len(q) > 0 {
				end, f.script["END"] = q[0], q[1:]
			}
			if end[0] == '2' || strings.HasPrefix(end, "ACCEPT+") {
				f.msgs = append(f.msgs, m)
			}
			f.mu.Unlock()
			switch end {
			case "DROP", "ACCEPT+DROP":
				return
			case "ACCEPT+HANG":
				r.ReadString('\n') // returns when the client closes the connection
				return
			}
			if _, err := conn.Write([]byte(end + "\r\n")); err != nil {
				return
			}
			m = smtpMsg{user: m.user}
		case "RSET", "NOOP":
			_, open = reply("", "250 2.0.0 ok")
		case "QUIT":
			reply("", "221 2.0.0 bye")
			return
		default:
			_, open = reply("", "500 5.5.2 what?")
		}
		if !open {
			return
		}
	}
}

// between is the address inside <> of a MAIL FROM or RCPT TO line.
func between(line string) string {
	i, j := strings.IndexByte(line, '<'), strings.IndexByte(line, '>')
	if i < 0 || j < i {
		return ""
	}
	return line[i+1 : j]
}

// newQPReader decodes a quoted-printable body.
func newQPReader(b []byte) io.Reader { return quotedprintable.NewReader(bytes.NewReader(b)) }
