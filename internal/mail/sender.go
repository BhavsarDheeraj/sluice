// Package mail sends the gateway's emails: the key of an approved access
// request, and a test email. A message goes out through one Sender, either
// an SMTP server (smtp.go) or Azure Communication Services Email (acs.go).
package mail

import (
	"context"
	"fmt"
	"time"
)

// The mail transports, as reported by Sender.Transport.
const (
	TransportSMTP = "smtp"
	TransportACS  = "acs"
)

// Address is one recipient.
type Address struct {
	Email string `json:"address"`
	Name  string `json:"displayName,omitempty"`
}

// Message is one email. To must not be empty.
type Message struct {
	To      []Address
	CC      []Address
	ReplyTo []Address
	Subject string
	Text    string
	HTML    string
}

// Sender hands one message to a mail transport.
type Sender interface {
	// Send submits m and returns the transport's id for it (an ACS operation
	// id, an SMTP Message-ID). The caller passes the same requestID and
	// firstSent on every try of one message, so a transport that can
	// de-duplicate does.
	//
	// A failure the transport understood is a *SendError: its Retry field
	// says whether trying again may help. Any other error is the caller's
	// context ending before the message was handed over.
	Send(ctx context.Context, m Message, requestID string, firstSent time.Time) (id string, err error)
	// From is the sender address.
	From() string
	// Transport is TransportSMTP or TransportACS.
	Transport() string
}

// SendError is a failed send. Retry reports whether trying again may help
// (throttling, a temporary refusal, a server error, the network); After is
// the wait the server asked for.
type SendError struct {
	Transport string // TransportSMTP or TransportACS ("" reads as ACS)
	Status    int    // HTTP status (ACS) or SMTP reply code; 0 when there was no reply
	Code      string // ACS error code
	Msg       string
	Retry     bool
	After     time.Duration
	// Ambiguous marks a send whose outcome is unknown: the message was handed
	// to the server and the connection was lost before its answer arrived, so
	// it may or may not be delivered. Only SMTP sets it (see SMTPClient.Send);
	// Retry is then always false.
	Ambiguous bool
}

func (e *SendError) Error() string {
	switch {
	case e.Transport == TransportSMTP && e.Status == 0:
		return "smtp email: " + e.Msg
	case e.Transport == TransportSMTP:
		return fmt.Sprintf("smtp email: %d %s", e.Status, e.Msg)
	case e.Status == 0:
		return "acs email: " + e.Msg
	}
	return fmt.Sprintf("acs email: HTTP %d %s: %s", e.Status, e.Code, e.Msg)
}
