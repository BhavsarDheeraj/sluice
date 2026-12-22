package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

func auditRows(t *testing.T, st *store.Store, action string) []store.AuditEvent {
	t.Helper()
	ev, _, err := st.ListAudit(ctx, store.AuditFilter{ActionPrefix: action, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func TestLinkChat(t *testing.T) {
	f := newFixture(t)
	code, _, err := f.st.CreateTelegramLinkCode(ctx, opsMail)
	if err != nil {
		t.Fatal(err)
	}
	f.message(strangers, "/start "+code, 0)
	if l, _ := f.st.GetTelegramLink(ctx, strangers); l == nil || l.Email != opsMail || l.Username != "ann" {
		t.Fatalf("link: %+v", l)
	}
	if p := lastParams(t, f.tg.take("sendMessage")); !strings.Contains(p["text"].(string), "Linked to <b>ops@example.com</b>") {
		t.Fatalf("reply: %v", p["text"])
	}
	ev := auditRows(t, f.st, "telegram.link")
	if len(ev) != 1 || ev[0].Via != store.ViaTelegram || ev[0].ActorEmail != opsMail || ev[0].ActorRole != "admin" {
		t.Fatalf("audit: %+v", ev)
	}
	// One use only.
	f.st.UnlinkTelegramChat(ctx, strangers)
	f.message(strangers, "/start "+code, 0)
	if l, _ := f.st.GetTelegramLink(ctx, strangers); l != nil {
		t.Fatal("code linked twice")
	}
	// A code issued while admin does not link once demoted.
	code, _, _ = f.st.CreateTelegramLinkCode(ctx, opsMail)
	f.st.SetPortalUserRole(ctx, opsMail, "member")
	f.message(strangers, "/start "+code, 0)
	if l, _ := f.st.GetTelegramLink(ctx, strangers); l != nil {
		t.Fatal("member linked")
	}
	// Groups are ignored.
	f.tg.take("")
	f.svc.handle(ctx, tgToken, f.bot, Update{Message: &Message{From: &User{ID: 5}, Chat: Chat{ID: -5, Type: "group"}, Text: "/pending"}})
	if n := len(f.tg.take("")); n != 0 {
		t.Fatalf("answered a group: %d calls", n)
	}
	// /unlink from the chat itself.
	f.message(bossChat, "/unlink", 0)
	if l, _ := f.st.GetTelegramLink(ctx, bossChat); l != nil {
		t.Fatal("still linked")
	}
	if ev := auditRows(t, f.st, "telegram.unlink"); len(ev) != 1 || ev[0].ActorEmail != bossMail || ev[0].Via != store.ViaTelegram {
		t.Fatalf("unlink audit: %+v", ev)
	}
}

func TestNotifyAndOneTapApprove(t *testing.T) {
	f := newFixture(t)
	// A linked member never gets requests.
	f.st.AddPortalUser(ctx, memMail, "member", "")
	f.st.LinkTelegramChat(ctx, strangers, memMail, "", "")
	q, msgs := f.request("key")
	if len(msgs) != 2 || msgs[bossChat] == 0 || msgs[opsChat] == 0 {
		t.Fatalf("notified chats: %v", msgs)
	}

	f.press(opsChat, msgs[opsChat], cb("ok", q.ID, ""))
	got, _ := f.st.GetAccessRequest(ctx, q.ID)
	if got.Status != "approved" || got.DecidedBy != opsMail {
		t.Fatalf("request: %+v", got)
	}
	k, err := f.st.GetKey(ctx, got.KeyID)
	if err != nil || k.AppID != f.app.ID || k.ExpiresAt == nil || k.AllowedModels != nil || k.MonthlyBudgetMicros != nil || k.RPMLimit != nil {
		t.Fatalf("key: %+v %v", k, err)
	}
	if days := time.Until(time.UnixMilli(*k.ExpiresAt)).Hours() / 24; days < 89 || days > 90.1 {
		t.Fatalf("expiry %.1f days", days)
	}
	// The key goes to the approving chat only, as a spoiler, and is scheduled for deletion.
	sent := f.tg.take("sendMessage")
	if len(sent) != 1 || int64(sent[0].Params["chat_id"].(float64)) != opsChat {
		t.Fatalf("sent: %+v", sent)
	}
	text := sent[0].Params["text"].(string)
	if !strings.Contains(text, "<tg-spoiler><code>gw_") || !strings.Contains(text, "deletes itself in 30 minutes") {
		t.Fatalf("secret message: %s", text)
	}
	due, _ := f.st.DueTelegramDeletions(ctx, time.Now().Add(31*time.Minute).UnixMilli(), 10)
	if len(due) != 1 || due[0].ChatID != opsChat {
		t.Fatalf("deletion: %+v", due)
	}
	// Both copies now show the decision without buttons.
	edits := f.tg.take("editMessageText")
	if len(edits) != 2 {
		t.Fatalf("edits: %d", len(edits))
	}
	for _, e := range edits {
		if !strings.Contains(e.Params["text"].(string), "Approved</b> by ops@example.com") || e.Params["reply_markup"] != nil {
			t.Fatalf("edit: %+v", e.Params)
		}
	}
	ev := auditRows(t, f.st, "request.approve")
	if len(ev) != 1 || ev[0].Via != store.ViaTelegram || ev[0].ActorEmail != opsMail || ev[0].ActorRole != "admin" {
		t.Fatalf("audit: %+v", ev)
	}
	var d map[string]any
	json.Unmarshal(ev[0].Details, &d)
	if d["key_prefix"] != k.Prefix || d["requester"] != memMail || d["telegram_chat_id"] == nil {
		t.Fatalf("audit details: %v", d)
	}
	secret := text[strings.Index(text, "<tg-spoiler><code>")+18 : strings.Index(text, "</code></tg-spoiler>")]
	if strings.Contains(string(ev[0].Details), secret) {
		t.Fatal("secret in audit")
	}

	// The other admin's stale button now just shows the decision.
	f.press(bossChat, msgs[bossChat], cb("ok", q.ID, ""))
	if a := f.tg.take("answerCallbackQuery"); len(a) == 0 || !strings.Contains(a[len(a)-1].Params["text"].(string), "already") {
		t.Fatalf("stale press: %+v", a)
	}
	if n := len(auditRows(t, f.st, "request.approve")); n != 1 {
		t.Fatalf("approved twice: %d", n)
	}

	// Due deletions run; Telegram's "already gone" also clears the row.
	f.svc.deleteDue(ctx, time.Now().Add(time.Hour).UnixMilli())
	if del := f.tg.take("deleteMessage"); len(del) != 1 {
		t.Fatalf("deletes: %+v", del)
	}
	if due, _ := f.st.DueTelegramDeletions(ctx, time.Now().Add(time.Hour).UnixMilli(), 10); len(due) != 0 {
		t.Fatalf("deletion not cleared: %+v", due)
	}
}

func TestCustomizeApprove(t *testing.T) {
	f := newFixture(t)
	q, msgs := f.request("key")
	m := msgs[bossChat]
	f.press(bossChat, m, cb("cu", q.ID, ""))
	panel := lastParams(t, f.tg.take("editMessageText"))
	if !strings.Contains(panel["text"].(string), "Key settings") {
		t.Fatalf("panel: %v", panel["text"])
	}
	f.press(bossChat, m, findButton(t, panel, "7d"))
	f.press(bossChat, m, findButton(t, panel, "fast"))
	f.press(bossChat, m, findButton(t, panel, "60/min"))
	f.press(bossChat, m, findButton(t, panel, "✏️ $"))
	prompt := f.tg.take("sendMessage")
	if len(prompt) != 1 || prompt[0].Params["reply_markup"].(map[string]any)["force_reply"] != true {
		t.Fatalf("budget prompt: %+v", prompt)
	}
	promptID := f.tg.nextMsg
	f.message(bossChat, "abc", promptID)
	if retry := f.tg.take("sendMessage"); len(retry) != 2 { // error + new prompt
		t.Fatalf("bad budget: %+v", retry)
	}
	f.message(bossChat, "$25.50", 0) // answers the latest prompt even without a reply
	panel = lastParams(t, f.tg.take("editMessageText"))
	for _, want := range []string{"<b>Expiry:</b> 7 days", "<b>Models:</b> fast", "$25.50/month", "60/min"} {
		if !strings.Contains(panel["text"].(string), want) {
			t.Fatalf("panel missing %q: %s", want, panel["text"])
		}
	}
	f.press(bossChat, m, findButton(t, panel, "Issue key"))
	got, _ := f.st.GetAccessRequest(ctx, q.ID)
	k, err := f.st.GetKey(ctx, got.KeyID)
	if err != nil || got.Status != "approved" || *k.MonthlyBudgetMicros != 25_500_000 || *k.RPMLimit != 60 ||
		len(k.AllowedModels) != 1 || k.AllowedModels[0] != "fast" {
		t.Fatalf("key: %+v %v", k, err)
	}
	if days := time.Until(time.UnixMilli(*k.ExpiresAt)).Hours() / 24; days < 6.9 || days > 7.1 {
		t.Fatalf("expiry %.1f days", days)
	}
	if d, _ := f.st.TelegramDraft(ctx, q.ID, bossChat); d != "" {
		t.Fatal("draft kept after decision")
	}
}

func TestAppRequests(t *testing.T) {
	f := newFixture(t)
	// One tap creates the requested app with the "balanced" default model.
	q, msgs := f.request("app")
	f.press(bossChat, msgs[bossChat], cb("ok", q.ID, ""))
	got, _ := f.st.GetAccessRequest(ctx, q.ID)
	app, err := f.st.GetApp(ctx, got.AppID)
	if err != nil || got.Status != "approved" || app.Name != "Slack bot" || app.DefaultModel != "balanced" {
		t.Fatalf("new app: %+v %+v %v", got, app, err)
	}

	// Customize can put the key on an existing app instead.
	f.tg.take("")
	q2, err := f.st.CreateAccessRequest(ctx, "x@example.com", "app", "", "Docs search", "")
	if err != nil {
		t.Fatal(err)
	}
	f.svc.notify(ctx, q2.ID)
	ms, _ := f.st.TelegramMessages(ctx, q2.ID)
	var m int64
	for _, x := range ms {
		if x.ChatID == opsChat {
			m = x.MessageID
		}
	}
	f.press(opsChat, m, cb("cu", q2.ID, ""))
	panel := lastParams(t, f.tg.take("editMessageText"))
	f.press(opsChat, m, findButton(t, panel, "App: create"))
	apps := lastParams(t, f.tg.take("editMessageText"))
	f.press(opsChat, m, findButton(t, apps, "Wiki"))
	panel = lastParams(t, f.tg.take("editMessageText"))
	if !strings.Contains(panel["text"].(string), "existing “Wiki”") {
		t.Fatalf("panel: %s", panel["text"])
	}
	f.press(opsChat, m, findButton(t, panel, "Issue key"))
	got, _ = f.st.GetAccessRequest(ctx, q2.ID)
	if got.Status != "approved" || got.AppID != f.app.ID {
		t.Fatalf("existing app: %+v", got)
	}
}

func TestReject(t *testing.T) {
	f := newFixture(t)
	q, msgs := f.request("key")
	f.press(opsChat, msgs[opsChat], cb("rj", q.ID, ""))
	if p := f.tg.take("sendMessage"); len(p) != 1 || !strings.Contains(p[0].Params["text"].(string), "Reason for rejecting") {
		t.Fatalf("prompt: %+v", p)
	}
	prompt := f.tg.nextMsg
	f.message(opsChat, "Use the shared key <b>instead</b>", prompt)
	got, _ := f.st.GetAccessRequest(ctx, q.ID)
	if got.Status != "rejected" || got.DecisionNote != "Use the shared key <b>instead</b>" || got.DecidedBy != opsMail {
		t.Fatalf("rejected: %+v", got)
	}
	for _, e := range f.tg.take("editMessageText") {
		if strings.Contains(e.Params["text"].(string), "<b>instead</b>") {
			t.Fatal("note not escaped")
		}
	}
	if ev := auditRows(t, f.st, "request.reject"); len(ev) != 1 || ev[0].Via != store.ViaTelegram {
		t.Fatalf("audit: %+v", ev)
	}

	if del := f.tg.take("deleteMessage"); len(del) != 1 {
		t.Fatalf("answered prompt not deleted: %+v", del)
	}
	q2, msgs2 := f.request("app")
	f.press(bossChat, msgs2[bossChat], cb("rj", q2.ID, ""))
	f.press(bossChat, msgs2[bossChat], cb("bk", q2.ID, "")) // back: the prompt goes away
	if del := f.tg.take("deleteMessage"); len(del) != 1 {
		t.Fatalf("prompt not deleted: %+v", del)
	}
	f.message(bossChat, "late reason", 0)
	if got, _ := f.st.GetAccessRequest(ctx, q2.ID); got.Status != "pending" {
		t.Fatal("rejected after Back")
	}
	f.press(bossChat, msgs2[bossChat], cb("rn", q2.ID, ""))
	if got, _ := f.st.GetAccessRequest(ctx, q2.ID); got.Status != "rejected" || got.DecisionNote != "" {
		t.Fatalf("reject without reason: %+v", got)
	}
}

func TestPermissionsAtActionTime(t *testing.T) {
	f := newFixture(t)
	q, msgs := f.request("key")
	f.st.SetPortalUserRole(ctx, opsMail, "member")
	f.press(opsChat, msgs[opsChat], cb("ok", q.ID, ""))
	if a := lastParams(t, f.tg.take("answerCallbackQuery")); !strings.Contains(a["text"].(string), "no longer a gateway admin") {
		t.Fatalf("answer: %v", a)
	}
	f.message(opsChat, "/pending", 0)
	if p := lastParams(t, f.tg.take("sendMessage")); !strings.Contains(p["text"].(string), "no longer a gateway admin") {
		t.Fatalf("pending: %v", p["text"])
	}
	// Someone pressing a button in a chat that is not theirs, or on a message
	// the bot never sent for this request, gets nowhere.
	f.svc.handle(ctx, tgToken, f.bot, Update{CallbackQuery: &CallbackQuery{ID: "x", From: User{ID: 9},
		Message: &Message{MessageID: msgs[bossChat], Chat: Chat{ID: bossChat, Type: "private"}}, Data: cb("ok", q.ID, "")}})
	f.press(bossChat, 999, cb("ok", q.ID, ""))
	f.press(strangers, msgs[bossChat], cb("ok", q.ID, ""))
	f.press(bossChat, msgs[bossChat], "garbage")
	if got, _ := f.st.GetAccessRequest(ctx, q.ID); got.Status != "pending" {
		t.Fatalf("decided by an unauthorised press: %+v", got)
	}
	f.st.SetPortalUserActive(ctx, bossMail, false)
	f.press(bossChat, msgs[bossChat], cb("ok", q.ID, ""))
	if got, _ := f.st.GetAccessRequest(ctx, q.ID); got.Status != "pending" {
		t.Fatal("disabled admin decided")
	}
}

func TestPendingAndConsoleDecisions(t *testing.T) {
	f := newFixture(t)
	q, _ := f.request("key")
	f.message(bossChat, "/pending", 0)
	sent := f.tg.take("sendMessage")
	if len(sent) != 1 || !strings.Contains(sent[0].Params["text"].(string), memMail) || len(buttons(sent[0].Params)) != 3 {
		t.Fatalf("pending: %+v", sent)
	}
	if ms, _ := f.st.TelegramMessages(ctx, q.ID); len(ms) != 3 {
		t.Fatalf("messages remembered: %d", len(ms))
	}
	// Decided in the console: the sweep edits every copy, then forgets them.
	if _, err := f.st.RejectAccessRequest(ctx, q.ID, opsMail, "no"); err != nil {
		t.Fatal(err)
	}
	f.svc.sweep(ctx)
	if e := f.tg.take("editMessageText"); len(e) != 3 || !strings.Contains(e[0].Params["text"].(string), "Rejected</b> by ops@example.com") {
		t.Fatalf("edits: %+v", e)
	}
	if ms, _ := f.st.TelegramMessages(ctx, q.ID); len(ms) != 0 {
		t.Fatal("messages kept")
	}
	f.message(bossChat, "/pending", 0)
	if p := lastParams(t, f.tg.take("sendMessage")); !strings.Contains(p["text"].(string), "No open requests") {
		t.Fatalf("empty: %v", p["text"])
	}
	// A transport failure keeps the copies for the next sweep.
	q2, _ := f.request("app")
	f.st.CancelAccessRequest(ctx, q2.ID, memMail)
	f.tg.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) })
	f.svc.finish(ctx, q2.ID)
	if ms, _ := f.st.TelegramMessages(ctx, q2.ID); len(ms) != 2 {
		t.Fatalf("messages after failed edit: %d", len(ms))
	}
}

func TestCheckToken(t *testing.T) {
	f := newFixture(t)
	if id, err := f.svc.CheckToken(ctx, tgToken); err != nil || id.ID != 123456 || id.Username != "gw_bot" || id.Name != "Gateway" {
		t.Fatalf("ok: %+v %v", id, err)
	}
	var ge *core.GatewayError
	if _, err := f.svc.CheckToken(ctx, "999:AAwrong-token-value_000000"); !errors.As(err, &ge) || ge.Status != 400 || ge.Param != "token" {
		t.Fatalf("refused: %v", err)
	}
	f.tg.srv.Close()
	_, err := f.svc.CheckToken(ctx, tgToken)
	if !errors.As(err, &ge) || ge.Status != 502 {
		t.Fatalf("unreachable: %v", err)
	}
	// Transport errors never carry the token (the URL contains it).
	err = f.svc.api.call(ctx, tgToken, "getMe", map[string]any{}, nil)
	if err == nil || strings.Contains(err.Error(), tgToken) || strings.Contains(err.Error(), "AAtest") {
		t.Fatalf("leaky error: %v", err)
	}
}

func TestRunPollsAndReloads(t *testing.T) {
	f := newFixture(t)
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); f.svc.Run(runCtx) }()
	t.Cleanup(func() { cancel(); <-done })

	code, _, _ := f.st.CreateTelegramLinkCode(ctx, opsMail)
	f.tg.push(Update{UpdateID: 500, Message: &Message{MessageID: 1, From: &User{ID: strangers, FirstName: "Z"},
		Chat: Chat{ID: strangers, Type: "private"}, Text: "/start " + code}})
	waitFor(t, "link over polling", func() bool { l, _ := f.st.GetTelegramLink(ctx, strangers); return l != nil })
	waitFor(t, "offset saved", func() bool { _, _, off, _ := f.st.TelegramToken(ctx); return off == 501 })
	if f.tg.count("deleteWebhook") != 1 {
		t.Fatal("webhook not removed before polling")
	}
	waitFor(t, "status ok", func() bool { b, _ := f.st.GetTelegramBot(ctx); return b.LastOKAt != nil })

	// Queued notification from the portal.
	q, _ := f.st.CreateAccessRequest(ctx, memMail, "key", f.app.ID, "", "")
	f.svc.RequestFiled(q)
	waitFor(t, "notifications", func() bool { ms, _ := f.st.TelegramMessages(ctx, q.ID); return len(ms) == 3 })

	// A rejected token is recorded and retried with backoff.
	f.tg.mu.Lock()
	f.tg.token = "other"
	f.tg.mu.Unlock()
	f.tg.push(Update{UpdateID: 501}) // wake the long poll
	waitFor(t, "error status", func() bool {
		b, _ := f.st.GetTelegramBot(ctx)
		return strings.Contains(b.LastError, "rejected the bot token")
	})
	b, _ := f.st.GetTelegramBot(ctx)
	if strings.Contains(b.LastError, tgToken) {
		t.Fatal("token in status")
	}

	// Removing the bot stops polling.
	f.st.DeleteTelegramBot(ctx)
	f.svc.Reload()
	time.Sleep(100 * time.Millisecond)
	f.tg.take("")
	time.Sleep(200 * time.Millisecond)
	if n := f.tg.count("getUpdates"); n != 0 {
		t.Fatalf("still polling after removal: %d calls", n)
	}
}

func TestDelay(t *testing.T) {
	s := &Service{backoffMin: time.Second, backoffMax: time.Minute}
	for _, tc := range []struct {
		n    int
		err  error
		want time.Duration
	}{
		{1, errors.New("x"), time.Second},
		{3, errors.New("x"), 4 * time.Second},
		{30, errors.New("x"), time.Minute},
		{1, &APIError{Code: 429, RetryAfter: 7}, 7 * time.Second},
		{1, &APIError{Code: 401}, time.Minute},
		{1, &APIError{Code: 409}, 8 * time.Second},
	} {
		if got := s.delay(tc.n, tc.err); got != tc.want {
			t.Errorf("delay(%d, %v) = %v, want %v", tc.n, tc.err, got, tc.want)
		}
	}
}

func TestParseUSD(t *testing.T) {
	for in, want := range map[string]int64{"25": 25_000_000, "$25.50": 25_500_000, " 0.01 ": 10_000} {
		if got, err := parseUSD(in); err != nil || got != want {
			t.Errorf("%q = %d %v", in, got, err)
		}
	}
	for _, in := range []string{"", "0", "-5", "abc", "NaN", "Inf", "2000000"} {
		if _, err := parseUSD(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

func TestCallbackDataFits(t *testing.T) {
	q := store.AccessRequest{ID: "req_" + strings.Repeat("a", 8) + "-aaaa-aaaa-aaaa-" + strings.Repeat("a", 12), Kind: "app", AppName: strings.Repeat("n", 120)}
	d := &draft{Expiry: "90d", Aliases: []string{"a", "b"}, Chat: []string{"a"}}
	for i := range 30 {
		d.Apps = append(d.Apps, appRef{ID: "app_x", Name: strings.Repeat("x", 200)})
		_ = i
	}
	for _, view := range []string{"", "apps", "dm"} {
		d.View, d.Page = view, 3
		for _, b := range buttons(map[string]any{"reply_markup": toMap(panelKeyboard(q, d))}) {
			if _, data, _ := strings.Cut(b, "="); len(data) > 64 {
				t.Fatalf("callback_data %d bytes: %s", len(data), data)
			}
		}
	}
}

func toMap(v any) map[string]any {
	b, _ := json.Marshal(v)
	var m map[string]any
	json.Unmarshal(b, &m)
	return m
}

func TestSecretDeletionRetries(t *testing.T) {
	f := newFixture(t)
	past := time.Now().Add(-time.Minute).UnixMilli()
	for _, id := range []int64{501, 502, 503} {
		if err := f.st.ScheduleTelegramDeletion(ctx, opsChat, id, past); err != nil {
			t.Fatal(err)
		}
	}
	left := func() []int64 {
		t.Helper()
		due, err := f.st.DueTelegramDeletions(ctx, math.MaxInt64, 10)
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, m := range due {
			ids = append(ids, m.MessageID)
		}
		return ids
	}
	now := time.Now().UnixMilli()
	// Failures that may pass keep every row; one that hits the whole bot ends the pass.
	for _, fl := range []failure{
		{status: 429, desc: "Too Many Requests: retry after 5", retryAfter: 5},
		{status: 502, raw: "<html><body>502 Bad Gateway</body></html>"},
		{status: 500, desc: "Internal Server Error"},
		{status: 401, desc: "Unauthorized"},
	} {
		f.tg.failWith("deleteMessage", fl)
		if err := f.svc.deleteDue(ctx, now); err == nil {
			t.Fatalf("%d: no error", fl.status)
		}
		if n := len(f.tg.take("deleteMessage")); n != 1 {
			t.Fatalf("%d: %d deletes after a bot-wide failure", fl.status, n)
		}
		if ids := left(); len(ids) != 3 {
			t.Fatalf("%d: rows forgotten: %v", fl.status, ids)
		}
	}
	// Only "not found" / "can't be deleted" are final; a per-message refusal
	// is retried later without holding up the others.
	f.tg.failWith("deleteMessage",
		failure{status: 400, desc: "Bad Request: message to delete not found"},
		failure{status: 403, desc: "Forbidden: bot was blocked by the user"})
	if err := f.svc.deleteDue(ctx, now); apiCode(err) != 403 {
		t.Fatalf("pass: %v", err)
	}
	if ids := left(); len(ids) != 1 || ids[0] != 502 {
		t.Fatalf("left: %v", ids)
	}
	f.tg.failWith("deleteMessage", failure{status: 400, desc: "Bad Request: message can't be deleted"})
	if err := f.svc.deleteDue(ctx, now); err != nil || len(left()) != 0 {
		t.Fatalf("can't be deleted: %v %v", err, left())
	}

	// FlushSecrets deletes what is not due yet, waits out a short 429, and
	// refuses (502) while a failure that may pass leaves a message behind.
	later := time.Now().Add(time.Hour).UnixMilli()
	f.st.ScheduleTelegramDeletion(ctx, opsChat, 601, later)
	f.tg.take("")
	f.tg.failWith("deleteMessage", failure{status: 429, desc: "Too Many Requests", retryAfter: 1})
	if err := f.svc.FlushSecrets(ctx); err != nil || len(left()) != 0 || f.tg.count("deleteMessage") != 2 {
		t.Fatalf("flush after 429: %v left %v", err, left())
	}
	f.st.ScheduleTelegramDeletion(ctx, opsChat, 602, later)
	f.tg.failWith("deleteMessage", failure{status: 502, raw: "<html>Bad Gateway</html>"})
	var ge *core.GatewayError
	if err := f.svc.FlushSecrets(ctx); !errors.As(err, &ge) || ge.Status != 502 || len(left()) != 1 {
		t.Fatalf("flush during an outage: %v left %v", err, left())
	}
	f.tg.failWith("deleteMessage", failure{status: 429, desc: "Too Many Requests"})
	if err := f.svc.FlushSecrets(ctx); !errors.As(err, &ge) || len(left()) != 1 {
		t.Fatalf("flush while rate limited: %v left %v", err, left())
	}
	// A rejected token can never delete them, so it does not block the change.
	f.tg.failWith("deleteMessage", failure{status: 401, desc: "Unauthorized"})
	if err := f.svc.FlushSecrets(ctx); err != nil {
		t.Fatalf("flush with a rejected token: %v", err)
	}
	if err := f.svc.FlushSecrets(ctx); err != nil || len(left()) != 0 {
		t.Fatalf("flush: %v left %v", err, left())
	}
}

func TestStalePanelNeverIssuesUnseenSettings(t *testing.T) {
	f := newFixture(t)
	q, msgs := f.request("key")
	a := msgs[bossChat]
	f.press(bossChat, a, cb("cu", q.ID, ""))
	panel := lastParams(t, f.tg.take("editMessageText"))
	f.press(bossChat, a, findButton(t, panel, "7d"))
	f.press(bossChat, a, findButton(t, panel, "60/min"))
	f.tg.take("")

	// /pending posts copy B; Customize on B starts a fresh draft and puts
	// panel A back to the plain request.
	f.message(bossChat, "/pending", 0)
	b := f.tg.nextMsg
	f.tg.take("")
	f.press(bossChat, b, cb("cu", q.ID, ""))
	edits := f.tg.take("editMessageText")
	if len(edits) != 2 || int64(edits[0].Params["message_id"].(float64)) != a || strings.Contains(edits[0].Params["text"].(string), "Key settings") {
		t.Fatalf("old panel not reset: %+v", edits)
	}

	// Issue key on (a stale render of) panel A refuses and redraws A with
	// what would be issued.
	f.press(bossChat, a, cb("is", q.ID, ""))
	if got, _ := f.st.GetAccessRequest(ctx, q.ID); got.Status != "pending" {
		t.Fatalf("issued from a stale panel: %+v", got)
	}
	if ans := lastParams(t, f.tg.take("answerCallbackQuery")); !strings.Contains(ans["text"].(string), "out of date") || ans["show_alert"] != true {
		t.Fatalf("answer: %v", ans)
	}
	redrawn := lastParams(t, f.tg.take("editMessageText"))
	if int64(redrawn["message_id"].(float64)) != a || !strings.Contains(redrawn["text"].(string), "<b>Expiry:</b> 90 days") {
		t.Fatalf("redraw: %v", redrawn)
	}
	// Index buttons on panel B now point into A's draft: refused too.
	f.press(bossChat, b, cb("mo", q.ID, "0"))
	if d, _ := f.st.TelegramDraft(ctx, q.ID, bossChat); !strings.Contains(d, fmt.Sprintf(`"m":%d`, b)) || strings.Contains(d, `"mo":["`) {
		t.Fatalf("draft after stale index press: %s", d)
	}
	f.tg.take("")

	// After /unlink and relinking, old panels have no draft: refused again.
	f.press(bossChat, b, findButton(t, panel, "30d"))
	f.message(bossChat, "/unlink", 0)
	f.st.LinkTelegramChat(ctx, bossChat, bossMail, "u", "N")
	f.tg.take("")
	f.press(bossChat, b, cb("is", q.ID, ""))
	if got, _ := f.st.GetAccessRequest(ctx, q.ID); got.Status != "pending" {
		t.Fatalf("issued without a draft: %+v", got)
	}
	// Once the admin has seen the panel, Issue key works.
	f.press(bossChat, b, cb("is", q.ID, ""))
	if got, _ := f.st.GetAccessRequest(ctx, q.ID); got.Status != "approved" {
		t.Fatalf("not issued from a current panel: %+v", got)
	}
}

func TestReplyAnswersOnlyItsOwnRequest(t *testing.T) {
	f := newFixture(t)
	q1, m1 := f.request("key")
	q2, m2 := f.request("app")
	f.press(opsChat, m1[opsChat], cb("rj", q1.ID, ""))
	f.tg.take("")

	// A reply to R2's message must not answer R1's open reject prompt.
	f.message(opsChat, "checking with the team", m2[opsChat])
	for _, q := range []store.AccessRequest{q1, q2} {
		if got, _ := f.st.GetAccessRequest(ctx, q.ID); got.Status != "pending" {
			t.Fatalf("decided by an unrelated reply: %+v", got)
		}
	}
	if p := lastParams(t, f.tg.take("sendMessage")); !strings.Contains(p["text"].(string), "not waiting for an answer") {
		t.Fatalf("reply: %v", p["text"])
	}
	// A reply to R1's own message answers R1's prompt.
	f.message(opsChat, "use the shared key", m1[opsChat])
	if got, _ := f.st.GetAccessRequest(ctx, q1.ID); got.Status != "rejected" || got.DecisionNote != "use the shared key" {
		t.Fatalf("reply to the request: %+v", got)
	}

	// Customize drops the open prompt and deletes its message; a late reply
	// to that message changes nothing, even with another prompt open.
	f.press(opsChat, m2[opsChat], cb("rj", q2.ID, ""))
	stale := f.tg.nextMsg
	f.press(opsChat, m2[opsChat], cb("cu", q2.ID, ""))
	if del := f.tg.take("deleteMessage"); len(del) == 0 || int64(lastParams(t, del)["message_id"].(float64)) != stale {
		t.Fatalf("prompt message kept: %+v", del)
	}
	q3, err := f.st.CreateAccessRequest(ctx, "x@example.com", "key", f.app.ID, "", "")
	if err != nil {
		t.Fatal(err)
	}
	f.svc.notify(ctx, q3.ID)
	m3 := map[int64]int64{}
	ms, _ := f.st.TelegramMessages(ctx, q3.ID)
	for _, m := range ms {
		m3[m.ChatID] = m.MessageID
	}
	f.press(opsChat, m3[opsChat], cb("rj", q3.ID, ""))
	f.tg.take("")
	f.message(opsChat, "late reason", stale)
	for _, q := range []store.AccessRequest{q2, q3} {
		if got, _ := f.st.GetAccessRequest(ctx, q.ID); got.Status != "pending" {
			t.Fatalf("decided by a reply to a dropped prompt: %+v", got)
		}
	}
}
