package telegram

import (
	"context"
	"strings"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

type fakeMailer struct {
	secret string
	by     store.Actor
	q      store.AccessRequest
}

func (f *fakeMailer) Enabled() bool     { return true }
func (f *fakeMailer) From() string      { return "sluice@example.com" }
func (f *fakeMailer) Transport() string { return "smtp" }
func (f *fakeMailer) Recipients(requester, approver string) (string, []string) {
	return requester, []string{"owner@example.com", approver}
}
func (f *fakeMailer) KeyIssued(_ context.Context, q store.AccessRequest, secret string, by store.Actor) []string {
	f.q, f.secret, f.by = q, secret, by
	to, cc := f.Recipients(q.Email, by.Email)
	return append([]string{to}, cc...)
}
func (f *fakeMailer) SendTest(context.Context, string) error { return nil }

// Approving from Telegram emails the key too, and the key message says to whom.
func TestTelegramApproveEmailsTheKey(t *testing.T) {
	f := newFixture(t)
	fm := &fakeMailer{}
	f.svc.SetMailer(fm)
	q, msgs := f.request("key")
	f.press(opsChat, msgs[opsChat], cb("ok", q.ID, ""))
	sent := f.tg.take("sendMessage")
	if len(sent) != 1 {
		t.Fatalf("sent: %+v", sent)
	}
	text := sent[0].Params["text"].(string)
	secret := text[strings.Index(text, "<tg-spoiler><code>")+18 : strings.Index(text, "</code></tg-spoiler>")]
	if fm.q.ID != q.ID || fm.secret != secret || fm.by.Email != opsMail || fm.by.Role != "admin" || fm.by.Via != store.ViaTelegram {
		t.Fatalf("mailer got %+v %+v", fm.q, fm.by)
	}
	if !strings.Contains(text, "📧 Emailing it to "+q.Email+", cc owner@example.com, "+opsMail+".") {
		t.Fatalf("key message: %s", text)
	}
}
