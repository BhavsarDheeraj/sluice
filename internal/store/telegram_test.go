package store

import (
	"strings"
	"testing"
	"time"
)

func TestTelegramBotConfig(t *testing.T) {
	s := newStore(t)
	if b, err := s.GetTelegramBot(ctx); err != nil || b != nil {
		t.Fatalf("unconfigured: %+v %v", b, err)
	}
	if tok, b, _, err := s.TelegramToken(ctx); err != nil || tok != "" || b != nil {
		t.Fatalf("unconfigured token: %q %+v %v", tok, b, err)
	}
	_, err := s.SetTelegramBot(ctx, "1:x", TelegramIdentity{}, "boss@example.com")
	wantStatus(t, err, 400)

	const token = "123456:AAsecret-token-value_123"
	prev, err := s.SetTelegramBot(ctx, token, TelegramIdentity{ID: 123456, Username: "gw_bot", Name: "Gateway"}, "Boss@Example.com")
	if err != nil || prev != nil {
		t.Fatalf("set: %+v %v", prev, err)
	}
	if n := count(t, s.db, "SELECT COUNT(*) FROM telegram_bot WHERE token_encrypted LIKE ?", "%secret-token%"); n != 0 {
		t.Fatal("token stored in plain text")
	}
	tok, b, off, err := s.TelegramToken(ctx)
	if err != nil || tok != token || b.Username != "gw_bot" || b.ConfiguredBy != "boss@example.com" || off != 0 {
		t.Fatalf("token: %q %+v %d %v", tok, b, off, err)
	}
	// The token is bound to its row: copied elsewhere it does not decrypt.
	if _, err := decryptBound(s.aead, mustScalar(t, s, "SELECT token_encrypted FROM telegram_bot"), "account:x"); err == nil {
		t.Fatal("token decrypts under another binding")
	}

	if err := s.SetTelegramOffset(ctx, 123456, 50); err != nil {
		t.Fatal(err)
	}
	s.SetTelegramOffset(ctx, 123456, 10) // never moves back
	s.SetTelegramOffset(ctx, 999, 99)    // another bot: ignored
	if err := s.SetTelegramStatus(ctx, 123456, "getUpdates: 409 Conflict"); err != nil {
		t.Fatal(err)
	}
	q, _ := s.CreateAccessRequest(ctx, "m@example.com", "app", "", "Wiki bot", "")
	s.LinkTelegramChat(ctx, 42, "ops@example.com", "ops", "Ops")
	s.AddTelegramMessage(ctx, q.ID, 42, 7)

	// Same bot, new token: offset and links stay.
	prev, err = s.SetTelegramBot(ctx, "123456:AAnew-token-value_456789", TelegramIdentity{ID: 123456, Username: "gw_bot"}, "boss@example.com")
	if err != nil || prev == nil || prev.LastError != "getUpdates: 409 Conflict" {
		t.Fatalf("replace token: %+v %v", prev, err)
	}
	if _, _, off, _ := s.TelegramToken(ctx); off != 50 {
		t.Fatalf("offset after token change = %d", off)
	}
	if l, _ := s.ListTelegramLinks(ctx); len(l) != 1 {
		t.Fatalf("links after token change: %+v", l)
	}
	if b, _ := s.GetTelegramBot(ctx); b.LastError != "" {
		t.Fatalf("status not reset: %+v", b)
	}

	// Another bot: chat and message ids belong to the old one, so all goes.
	if _, err := s.SetTelegramBot(ctx, "777:AAother-token-value_00000", TelegramIdentity{ID: 777, Username: "other_bot"}, "boss@example.com"); err != nil {
		t.Fatal(err)
	}
	if _, _, off, _ := s.TelegramToken(ctx); off != 0 {
		t.Fatalf("offset after bot change = %d", off)
	}
	for _, tbl := range []string{"telegram_links", "telegram_messages"} {
		if n := count(t, s.db, "SELECT COUNT(*) FROM "+tbl); n != 0 {
			t.Fatalf("%s kept %d rows", tbl, n)
		}
	}

	removed, err := s.DeleteTelegramBot(ctx)
	if err != nil || removed.Username != "other_bot" {
		t.Fatalf("delete: %+v %v", removed, err)
	}
	_, err = s.DeleteTelegramBot(ctx)
	wantStatus(t, err, 404)
}

func mustScalar(t *testing.T, s *Store, q string) string {
	t.Helper()
	var v string
	if err := s.db.QueryRow(q).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestTelegramLinkCodesAndLinks(t *testing.T) {
	s := newStore(t)
	c := withClock(s, time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC))
	s.UpsertSuperadmin(ctx, "boss@example.com")
	s.AddPortalUser(ctx, "ops@example.com", "admin", "")
	s.AddPortalUser(ctx, "m@example.com", "member", "")

	code, exp, err := s.CreateTelegramLinkCode(ctx, "Ops@example.com")
	if err != nil || len(code) < 20 || exp != c.t.Add(TelegramLinkCodeTTL).UnixMilli() {
		t.Fatalf("code: %q %d %v", code, exp, err)
	}
	if n := count(t, s.db, "SELECT COUNT(*) FROM telegram_link_codes WHERE code_hash = ?", code); n != 0 {
		t.Fatal("code stored in plain text")
	}
	// A second code replaces the first.
	code2, _, _ := s.CreateTelegramLinkCode(ctx, "ops@example.com")
	if _, ok, _ := s.TakeTelegramLinkCode(ctx, code); ok {
		t.Fatal("replaced code still works")
	}
	email, ok, err := s.TakeTelegramLinkCode(ctx, code2)
	if err != nil || !ok || email != "ops@example.com" {
		t.Fatalf("take: %q %v %v", email, ok, err)
	}
	if _, ok, _ := s.TakeTelegramLinkCode(ctx, code2); ok {
		t.Fatal("code worked twice")
	}
	code3, _, _ := s.CreateTelegramLinkCode(ctx, "ops@example.com")
	c.add(TelegramLinkCodeTTL)
	if _, ok, _ := s.TakeTelegramLinkCode(ctx, code3); ok {
		t.Fatal("expired code works")
	}
	if _, ok, _ := s.TakeTelegramLinkCode(ctx, strings.Repeat("x", 100)); ok {
		t.Fatal("oversized code")
	}

	_, err = s.LinkTelegramChat(ctx, -100, "ops@example.com", "", "")
	wantStatus(t, err, 400)
	for _, l := range []struct {
		chat  int64
		email string
	}{{1, "boss@example.com"}, {2, "ops@example.com"}, {3, "m@example.com"}, {4, "gone@example.com"}} {
		if _, err := s.LinkTelegramChat(ctx, l.chat, l.email, "u", "N"); err != nil {
			t.Fatal(err)
		}
	}
	l, _ := s.GetTelegramLink(ctx, 2)
	if l == nil || !l.IsAdmin() || l.Role != "admin" {
		t.Fatalf("admin link: %+v", l)
	}
	adminChats := func() (ids []int64) {
		ls, err := s.TelegramAdminChats(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range ls {
			ids = append(ids, l.ChatID)
		}
		return ids
	}
	if got := adminChats(); len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("admin chats: %v", got)
	}
	// Roles are read live: a demoted or disabled admin stops getting requests.
	s.SetPortalUserRole(ctx, "ops@example.com", "member")
	if l, _ := s.GetTelegramLink(ctx, 2); l.IsAdmin() {
		t.Fatal("demoted admin still admin")
	}
	if got := adminChats(); len(got) != 1 {
		t.Fatalf("after demotion: %v", got)
	}
	s.SetPortalUserRole(ctx, "ops@example.com", "admin")
	s.SetPortalUserActive(ctx, "ops@example.com", false)
	if got := adminChats(); len(got) != 1 {
		t.Fatalf("after disable: %v", got)
	}
	if l, _ := s.GetTelegramLink(ctx, 4); l.IsAdmin() || l.Role != "" {
		t.Fatalf("link without portal user: %+v", l)
	}

	q, _ := s.CreateAccessRequest(ctx, "m@example.com", "app", "", "Wiki", "")
	s.PutTelegramDraft(ctx, q.ID, 2, "{}")
	s.AddTelegramPrompt(ctx, 2, 9, q.ID, "budget")
	if _, err := s.UnlinkTelegramChat(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.TelegramDraft(ctx, q.ID, 2); d != "" {
		t.Fatal("draft survived unlink")
	}
	if p, _ := s.TakeTelegramPrompt(ctx, 2, 0); p != nil {
		t.Fatal("prompt survived unlink")
	}
	_, err = s.UnlinkTelegramChat(ctx, 2)
	wantStatus(t, err, 404)
}

func TestTelegramRequestState(t *testing.T) {
	s := newStore(t)
	c := withClock(s, time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC))
	if sum, err := s.PendingRequestSummary(ctx); err != nil || sum.Count != 0 || sum.Newest != nil {
		t.Fatalf("empty summary: %+v %v", sum, err)
	}
	q1, _ := s.CreateAccessRequest(ctx, "a@example.com", "app", "", "One", "")
	c.add(time.Second)
	q2, _ := s.CreateAccessRequest(ctx, "b@example.com", "app", "", "Two", "")
	if sum, _ := s.PendingRequestSummary(ctx); sum.Count != 2 || sum.Newest.ID != q2.ID {
		t.Fatalf("summary: %+v", sum)
	}
	if l, _ := s.ListPendingRequests(ctx, 10); len(l) != 2 || l[0].ID != q1.ID {
		t.Fatalf("pending: %+v", l)
	}

	s.AddTelegramMessage(ctx, q1.ID, 1, 10)
	s.AddTelegramMessage(ctx, q1.ID, 1, 10) // idempotent
	s.AddTelegramMessage(ctx, q1.ID, 2, 11)
	if ok, _ := s.TelegramMessageSent(ctx, q1.ID, 2, 11); !ok {
		t.Fatal("sent message not found")
	}
	if ok, _ := s.TelegramMessageSent(ctx, q2.ID, 2, 11); ok {
		t.Fatal("message matched another request")
	}
	if ids, _ := s.DecidedTelegramRequests(ctx); len(ids) != 0 {
		t.Fatalf("decided before decision: %v", ids)
	}
	s.RejectAccessRequest(ctx, q1.ID, "boss@example.com", "")
	if ids, _ := s.DecidedTelegramRequests(ctx); len(ids) != 1 || ids[0] != q1.ID {
		t.Fatalf("decided: %v", ids)
	}

	// Prompts: by reply, else the chat's latest; one use; a day to answer.
	wantStatus(t, s.PutTelegramDraft(ctx, q1.ID, 1, strings.Repeat("x", 17<<10)), 400)
	wantStatus(t, s.AddTelegramPrompt(ctx, 1, 20, q1.ID, "bogus"), 400)
	s.AddTelegramPrompt(ctx, 1, 20, q1.ID, "reject")
	c.add(time.Second)
	s.AddTelegramPrompt(ctx, 1, 21, q2.ID, "budget")
	if p, _ := s.TakeTelegramPrompt(ctx, 1, 20); p == nil || p.Kind != "reject" || p.RequestID != q1.ID {
		t.Fatalf("by reply: %+v", p)
	}
	if p, _ := s.TakeTelegramPrompt(ctx, 1, 20); p != nil {
		t.Fatal("prompt used twice")
	}
	s.AddTelegramPrompt(ctx, 1, 22, q2.ID, "rpm")
	if p, _ := s.TakeTelegramPrompt(ctx, 1, 0); p == nil || p.MessageID != 22 {
		t.Fatalf("latest: %+v", p)
	}
	// A reply to a request's notification takes only that request's prompt.
	s.AddTelegramPrompt(ctx, 1, 25, q1.ID, "reject")
	s.AddTelegramPrompt(ctx, 2, 26, q2.ID, "rpm")
	if p, _ := s.TakeTelegramRequestPrompt(ctx, 2, 11); p != nil {
		t.Fatalf("took another request's prompt: %+v", p)
	}
	if p, _ := s.TakeTelegramRequestPrompt(ctx, 1, 11); p != nil {
		t.Fatalf("took a prompt for another chat's message: %+v", p)
	}
	if p, _ := s.TakeTelegramRequestPrompt(ctx, 1, 10); p == nil || p.MessageID != 25 {
		t.Fatalf("by request message: %+v", p)
	}
	if p, _ := s.TakeTelegramRequestPrompt(ctx, 1, 10); p != nil {
		t.Fatal("request prompt used twice")
	}
	s.DropTelegramPrompts(ctx, 2, q2.ID)
	s.AddTelegramPrompt(ctx, 1, 23, q1.ID, "reject")
	prompts, err := s.ForgetTelegramRequest(ctx, q1.ID)
	if err != nil || len(prompts) != 1 || prompts[0].MessageID != 23 {
		t.Fatalf("forget: %+v %v", prompts, err)
	}
	if m, _ := s.TelegramMessages(ctx, q1.ID); len(m) != 0 {
		t.Fatalf("messages after forget: %+v", m)
	}
	if dropped, _ := s.DropTelegramPrompts(ctx, 1, q2.ID); len(dropped) != 1 || dropped[0].MessageID != 21 {
		t.Fatalf("drop: %+v", dropped)
	}
	s.AddTelegramPrompt(ctx, 1, 24, q2.ID, "rpm")
	c.add(25 * time.Hour)
	if p, _ := s.TakeTelegramPrompt(ctx, 1, 24); p != nil {
		t.Fatal("stale prompt answered")
	}

	// Deletions come due in order and are purged past Telegram's 48 h window.
	now := c.t.UnixMilli()
	s.ScheduleTelegramDeletion(ctx, 1, 30, now+1000)
	s.ScheduleTelegramDeletion(ctx, 1, 31, now-1000)
	if due, _ := s.DueTelegramDeletions(ctx, now, 10); len(due) != 1 || due[0].MessageID != 31 {
		t.Fatalf("due: %+v", due)
	}
	s.DoneTelegramDeletion(ctx, 1, 31)
	s.PutTelegramDraft(ctx, q2.ID, 1, "{}")
	s.CreateTelegramLinkCode(ctx, "x@example.com")
	c.add(8 * 24 * time.Hour)
	if err := s.PurgeTelegram(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []string{"telegram_deletions", "telegram_drafts", "telegram_link_codes", "telegram_prompts"} {
		if n := count(t, s.db, "SELECT COUNT(*) FROM "+tbl); n != 0 {
			t.Fatalf("%s kept %d rows after purge", tbl, n)
		}
	}
}
