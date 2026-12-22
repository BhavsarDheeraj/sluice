package mail

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// Notifier emails an approved request's key to the requester, copying the
// superadmin and the admin who approved it. Sends run in the background with
// retries, so an approval never waits on email; every outcome is audited.
// A nil *Notifier (email not configured) does nothing.
type Notifier struct {
	st *store.Store
	c  Sender
	// superadmin looks up the owner's email for every email ("" = none yet):
	// the owner is a stored role that can change while the gateway runs.
	superadmin func() string
	publicURL  string
	loc        *time.Location // times in the emails are shown in it
	log        *slog.Logger
	now        func() time.Time

	// waits are the pauses before each retry (the server's Retry-After wins when longer).
	waits []time.Duration
	// finalTry bounds the last attempt made while shutting down.
	finalTry time.Duration

	jobs chan *job
	wg   sync.WaitGroup
}

type job struct {
	requestID string // access request id, for the audit row
	msg       Message
	idem      string // the same on every try: ACS's Repeatability-Request-ID, SMTP's Message-ID
	first     time.Time
	summary   string
	details   map[string]any
}

// NewNotifier builds the notifier, which sends through c (an *SMTPClient or
// the ACS *Client). superadmin returns the owner's email when an email is
// addressed (nil or "" = nobody to copy). publicURL is the console origin
// used for links and the base URL in the email ("" leaves them out). Times
// read in UTC until SetTimezone.
func NewNotifier(st *store.Store, c Sender, superadmin func() string, publicURL string, log *slog.Logger) *Notifier {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if superadmin == nil {
		superadmin = func() string { return "" }
	}
	return &Notifier{st: st, c: c, superadmin: superadmin, publicURL: strings.TrimRight(publicURL, "/"), loc: time.UTC, log: log, now: time.Now,
		waits:    []time.Duration{10 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute, 15 * time.Minute},
		finalTry: 10 * time.Second, jobs: make(chan *job, 256)}
}

// SetTimezone sets the zone that times in the emails are shown in
// (config.Location). Call it before Run.
func (n *Notifier) SetTimezone(loc *time.Location) {
	if n != nil && loc != nil {
		n.loc = loc
	}
}

// Enabled reports whether emails are sent.
func (n *Notifier) Enabled() bool { return n != nil && n.c != nil }

// Transport is how emails are sent: TransportSMTP, TransportACS, or "" when
// disabled.
func (n *Notifier) Transport() string {
	if !n.Enabled() {
		return ""
	}
	return n.c.Transport()
}

// From is the sender address ("" when disabled).
func (n *Notifier) From() string {
	if !n.Enabled() {
		return ""
	}
	return n.c.From()
}

// Recipients is who an approval email for requester, approved by approver,
// goes to: the requester, copying the superadmin and the approver (each once).
func (n *Notifier) Recipients(requester, approver string) (to string, cc []string) {
	to = strings.ToLower(strings.TrimSpace(requester))
	seen := map[string]bool{to: true}
	for _, a := range []string{n.superadmin(), approver} {
		a = strings.ToLower(strings.TrimSpace(a))
		if a != "" && !seen[a] {
			seen[a] = true
			cc = append(cc, a)
		}
	}
	return to, cc
}

// KeyIssued queues the email carrying the key just issued for q, approved by
// by. It returns the addresses the email goes to (To first), or nil when
// email is off or the email could not be prepared (the reason is logged and
// audited). The secret lives only in the queued message.
func (n *Notifier) KeyIssued(ctx context.Context, q store.AccessRequest, secret string, by store.Actor) []string {
	if !n.Enabled() {
		return nil
	}
	to, cc := n.Recipients(q.Email, by.Email)
	all := append([]string{to}, cc...)
	app, err := n.st.GetApp(ctx, q.AppID)
	if err == nil {
		var k store.APIKey
		if k, err = n.st.GetKey(ctx, q.KeyID); err == nil {
			msg := renderKeyEmail(keyEmail{Request: q, App: app, Key: k, Secret: secret, By: by, PublicURL: n.publicURL, CC: cc, Loc: n.loc})
			msg.To = []Address{{Email: to}}
			for _, a := range cc {
				msg.CC = append(msg.CC, Address{Email: a})
			}
			if by.Email != "" && !strings.EqualFold(by.Email, to) {
				msg.ReplyTo = []Address{{Email: strings.ToLower(by.Email)}}
			}
			j := &job{requestID: q.ID, msg: msg, idem: newRequestID(), first: n.now(),
				summary: fmt.Sprintf("Emailed %s the key for their request on %q", to, app.Name),
				details: map[string]any{"to": to, "cc": cc, "from": n.c.From(), "transport": n.c.Transport(), "requester": q.Email, "approved_by": by.Email,
					"approved_via": by.Via, "app_id": q.AppID, "key_id": q.KeyID, "key_prefix": k.Prefix}}
			select {
			case n.jobs <- j:
				return all
			default:
				err = errors.New("the email queue is full")
			}
		}
	}
	n.log.Error("mail: key email not queued", "request_id", q.ID, "err", err)
	n.audit("email.key_failed", q.ID, fmt.Sprintf("Could not email %s their key", to),
		map[string]any{"to": to, "cc": cc, "requester": q.Email, "approved_by": by.Email, "error": err.Error()})
	return nil
}

// SendTest sends a one-off test email to to, once, and waits for the mail
// server to accept it.
func (n *Notifier) SendTest(ctx context.Context, to string) error {
	if !n.Enabled() {
		return errors.New("email is not configured")
	}
	msg := renderTestEmail(n.publicURL, n.c.From())
	msg.To = []Address{{Email: to}}
	_, err := n.c.Send(ctx, msg, newRequestID(), n.now())
	return err
}

// Run sends queued emails until ctx ends, then makes one last bounded try at
// whatever is still queued or waiting to retry.
func (n *Notifier) Run(ctx context.Context) {
	if !n.Enabled() {
		<-ctx.Done()
		return
	}
	for {
		select {
		case j := <-n.jobs:
			n.wg.Add(1)
			go func() { defer n.wg.Done(); n.deliver(ctx, j) }()
		case <-ctx.Done():
		drain:
			for {
				select {
				case j := <-n.jobs:
					n.wg.Add(1)
					go func() { defer n.wg.Done(); n.deliver(ctx, j) }()
				default:
					break drain
				}
			}
			n.wg.Wait()
			return
		}
	}
}

// deliver tries j until the mail server accepts it, a refusal is final, or
// the retries run out. Once ctx ends it makes a single last try.
//
// A send whose outcome is unknown (SendError.Ambiguous: SMTP lost the
// connection after handing the message over) is never tried again, not even
// as the last try at shutdown: a second copy could not be told from the
// first. It is audited as failed with "delivery": "unknown".
func (n *Notifier) deliver(ctx context.Context, j *job) {
	var err error
	var se *SendError
	final := false
	for attempt := 0; ; attempt++ {
		sctx, cancel := ctx, context.CancelFunc(func() {})
		if ctx.Err() != nil {
			final = true
			sctx, cancel = context.WithTimeout(context.Background(), n.finalTry)
		}
		var id string
		id, err = n.c.Send(sctx, j.msg, j.idem, j.first)
		cancel()
		if err == nil {
			d := clone(j.details)
			d[idKey(n.c)], d["attempts"] = id, attempt+1
			n.log.Info("mail: key emailed", "request_id", j.requestID, "to", j.details["to"], "cc", j.details["cc"], idKey(n.c), id)
			n.audit("email.key_sent", j.requestID, j.summary, d)
			return
		}
		se = nil
		errors.As(err, &se)
		// A send cut short by shutdown gets its one final try.
		retry := se != nil && se.Retry || ctx.Err() != nil && !final
		if se != nil && se.Ambiguous {
			retry = false
		}
		if !retry || final || attempt >= len(n.waits) {
			break
		}
		wait := n.waits[attempt]
		if se != nil && se.After > wait {
			wait = se.After
		}
		if ctx.Err() == nil {
			n.log.Warn("mail: key email failed, retrying", "request_id", j.requestID, "attempt", attempt+1, "in", wait.String(), "err", err)
		}
		t := time.NewTimer(wait)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
		}
	}
	n.log.Error("mail: key email failed", "request_id", j.requestID, "to", j.details["to"], "err", err)
	d := clone(j.details)
	d["error"] = err.Error()
	summary := "Could not email " + fmt.Sprint(j.details["to"]) + " their key"
	if se != nil && se.Ambiguous {
		d["delivery"] = "unknown"
		summary = "The key email to " + fmt.Sprint(j.details["to"]) + " may not have arrived: the mail server never confirmed it, and it was not sent again"
	}
	n.audit("email.key_failed", j.requestID, summary, d)
}

// idKey names the transport's id for a sent message in the audit details.
func idKey(c Sender) string {
	if c.Transport() == TransportSMTP {
		return "message_id"
	}
	return "operation_id"
}

func (n *Notifier) audit(action, requestID, summary string, details map[string]any) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := n.st.RecordAudit(ctx, store.Actor{Role: "system", Via: store.ViaSystem}, action, "request", requestID, summary, details); err != nil {
		n.log.Error("mail: audit", "action", action, "err", err)
	}
}

func clone(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+2)
	for k, v := range m {
		out[k] = v
	}
	return out
}
