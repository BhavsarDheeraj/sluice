package portal

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// fakeBot records what the portal asks of the Telegram bot.
type fakeBot struct {
	mu       sync.Mutex
	ids      map[string]store.TelegramIdentity // token -> bot
	reloads  int
	flushes  int
	flushErr error // returned by FlushSecrets
	filed    []string
	decided  []string
	unlinked []int64
}

func (b *fakeBot) CheckToken(_ context.Context, token string) (store.TelegramIdentity, error) {
	if id, ok := b.ids[token]; ok {
		return id, nil
	}
	e := core.Errf(http.StatusBadRequest, "invalid_request", "Telegram rejected this token.")
	e.Param = "token"
	return store.TelegramIdentity{}, e
}
func (b *fakeBot) Reload() { b.mu.Lock(); b.reloads++; b.mu.Unlock() }
func (b *fakeBot) FlushSecrets(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.flushes++
	return b.flushErr
}
func (b *fakeBot) RequestFiled(q store.AccessRequest) {
	b.mu.Lock()
	b.filed = append(b.filed, q.ID)
	b.mu.Unlock()
}
func (b *fakeBot) RequestDecided(id string) {
	b.mu.Lock()
	b.decided = append(b.decided, id)
	b.mu.Unlock()
}
func (b *fakeBot) ChatUnlinked(chatID int64, _ string) {
	b.mu.Lock()
	b.unlinked = append(b.unlinked, chatID)
	b.mu.Unlock()
}

const (
	botToken   = "123456:AAportal-test-token_abcdef"
	otherToken = "777777:AAother-bot-token_abcdefg"
)

func telegramEnv(t *testing.T) (*env, *fakeBot) {
	e := newEnv(t, nil)
	b := &fakeBot{ids: map[string]store.TelegramIdentity{
		botToken:   {ID: 123456, Username: "gw_bot", Name: "Gateway"},
		otherToken: {ID: 777777, Username: "other_bot"},
	}}
	e.p.SetTelegramBot(b)
	e.mux = http.NewServeMux()
	e.p.Register(e.mux)
	return e, b
}

func TestTelegramBotConfig(t *testing.T) {
	e, b := telegramEnv(t)
	sup, adm := e.session(superMail), e.session(adminMail)

	v := decodeJSON[telegramView](t, e.req("GET", "/admin/api/telegram", nil, adm.opt()))
	if !v.Available || v.Bot != nil || len(v.Links) != 0 {
		t.Fatalf("empty view: %+v", v)
	}
	wantErr(t, e.req("POST", "/admin/api/telegram/link", map[string]any{}, adm.opt()), 409, "telegram_not_configured", "")

	for _, bad := range []string{"", "nope", "abc:AAAAAAAAAAAAAAAAAAAAAAAA", "123:short", "123:AAAAAAAAAAAAAAAAAAAAAA/../x", "123:AAAAAAAAAAAAAAAAAAAAAAAA?x"} {
		wantErr(t, e.req("PUT", "/admin/api/telegram/bot", map[string]any{"token": bad}, sup.opt()), 400, "invalid_request", "token")
	}
	wantErr(t, e.req("PUT", "/admin/api/telegram/bot", map[string]any{"token": "999:AAunknown-token-value_00000"}, sup.opt()), 400, "invalid_request", "token")

	w := e.req("PUT", "/admin/api/telegram/bot", map[string]any{"token": " " + botToken + " "}, sup.opt())
	if w.Code != 200 || strings.Contains(w.Body.String(), "AAportal") {
		t.Fatalf("set = %d %s", w.Code, w.Body)
	}
	if b.reloads != 1 || b.flushes != 0 {
		t.Fatalf("reloads %d flushes %d", b.reloads, b.flushes)
	}
	v = decodeJSON[telegramView](t, e.req("GET", "/admin/api/telegram", nil, adm.opt()))
	if v.Bot == nil || v.Bot.Username != "gw_bot" || v.BotURL != "https://t.me/gw_bot" {
		t.Fatalf("view: %+v", v)
	}
	if got := e.req("GET", "/admin/api/telegram", nil, sup.opt()).Body.String(); strings.Contains(got, "AAportal") || strings.Contains(got, "token") {
		t.Fatalf("view leaks the token: %s", got)
	}

	// Links: each admin links their own chat with a one-time t.me link.
	w = e.req("POST", "/admin/api/telegram/link", map[string]any{}, adm.opt())
	link := decodeJSON[struct {
		URL       string `json:"url"`
		ExpiresAt int64  `json:"expires_at"`
	}](t, w)
	if w.Code != 201 || !strings.HasPrefix(link.URL, "https://t.me/gw_bot?start=") || link.ExpiresAt == 0 {
		t.Fatalf("link = %d %+v", w.Code, link)
	}
	code := strings.TrimPrefix(link.URL, "https://t.me/gw_bot?start=")
	if email, ok, _ := e.st.TakeTelegramLinkCode(context.Background(), code); !ok || email != adminMail {
		t.Fatalf("code: %q %v", email, ok)
	}
	e.st.LinkTelegramChat(context.Background(), 11, adminMail, "ops", "Ops")
	e.st.LinkTelegramChat(context.Background(), 12, superMail, "boss", "Boss")

	if v := decodeJSON[telegramView](t, e.req("GET", "/admin/api/telegram", nil, adm.opt())); len(v.Links) != 1 || v.Links[0].ChatID != 11 {
		t.Fatalf("admin sees: %+v", v.Links)
	}
	if v := decodeJSON[telegramView](t, e.req("GET", "/admin/api/telegram", nil, sup.opt())); len(v.Links) != 2 {
		t.Fatalf("superadmin sees: %+v", v.Links)
	}
	// An admin cannot unlink someone else's chat (or learn it exists).
	wantErr(t, e.req("DELETE", "/admin/api/telegram/links/12", nil, adm.opt()), 404, "not_found", "")
	wantErr(t, e.req("DELETE", "/admin/api/telegram/links/x", nil, adm.opt()), 400, "invalid_request", "chat_id")
	if w := e.req("DELETE", "/admin/api/telegram/links/11", nil, adm.opt()); w.Code != 204 {
		t.Fatalf("own unlink = %d %s", w.Code, w.Body)
	}
	if w := e.req("DELETE", "/admin/api/telegram/links/12", nil, sup.opt()); w.Code != 204 {
		t.Fatalf("superadmin unlink = %d %s", w.Code, w.Body)
	}
	if len(b.unlinked) != 2 {
		t.Fatalf("chats told: %v", b.unlinked)
	}
	// Members have no Telegram endpoints.
	e.st.EnsureMember(context.Background(), memberMail)
	m := e.session(memberMail)
	wantErr(t, e.req("GET", "/admin/api/telegram", nil, m.opt()), 403, "admin_required", "")
	wantErr(t, e.req("POST", "/admin/api/telegram/link", map[string]any{}, m.opt()), 403, "admin_required", "")

	// Replacing the bot flushes secrets the old one sent; same bot does not.
	e.req("PUT", "/admin/api/telegram/bot", map[string]any{"token": botToken}, sup.opt())
	if b.flushes != 0 {
		t.Fatal("flushed for the same bot")
	}
	// A flush that may still succeed later blocks the switch, so the old
	// bot's scheduled deletions are not wiped.
	b.flushErr = core.Errf(http.StatusBadGateway, "telegram_unavailable", "Telegram is busy.")
	wantErr(t, e.req("PUT", "/admin/api/telegram/bot", map[string]any{"token": otherToken}, sup.opt()), 502, "telegram_unavailable", "")
	if bot, _ := e.st.GetTelegramBot(context.Background()); bot == nil || bot.Username != "gw_bot" || b.flushes != 1 || b.reloads != 2 {
		t.Fatalf("switched despite a failed flush: %+v flushes %d reloads %d", bot, b.flushes, b.reloads)
	}
	b.flushErr = nil
	e.req("PUT", "/admin/api/telegram/bot", map[string]any{"token": otherToken}, sup.opt())
	if b.flushes != 2 {
		t.Fatal("did not flush before switching bots")
	}
	b.flushErr = core.Errf(http.StatusBadGateway, "telegram_unavailable", "Telegram is busy.")
	wantErr(t, e.req("DELETE", "/admin/api/telegram/bot", nil, sup.opt()), 502, "telegram_unavailable", "")
	if bot, _ := e.st.GetTelegramBot(context.Background()); bot == nil {
		t.Fatal("removed despite a failed flush")
	}
	b.flushErr = nil
	if w := e.req("DELETE", "/admin/api/telegram/bot", nil, sup.opt()); w.Code != 204 {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	if b.flushes != 4 || b.reloads != 4 {
		t.Fatalf("after delete: flushes %d reloads %d", b.flushes, b.reloads)
	}
	wantErr(t, e.req("DELETE", "/admin/api/telegram/bot", nil, sup.opt()), 404, "not_found", "")

	// Audit: who did it, via the portal, and never the token.
	var actions []string
	for _, ev := range auditRows(t, e) {
		if strings.HasPrefix(ev.Action, "telegram.") {
			actions = append(actions, ev.Action+":"+ev.ActorEmail)
			if strings.Contains(string(ev.Details)+ev.Summary, "AAportal") || strings.Contains(string(ev.Details)+ev.Summary, "AAother") {
				t.Fatalf("token in audit: %+v", ev)
			}
			if ev.Via != store.ViaPortal {
				t.Fatalf("via: %+v", ev)
			}
		}
	}
	want := "telegram.bot.set:" + superMail + " telegram.unlink:" + adminMail + " telegram.unlink:" + superMail + " telegram.bot.set:" + superMail +
		" telegram.bot.set:" + superMail + " telegram.bot.delete:" + superMail
	if got := strings.Join(actions, " "); got != want {
		t.Fatalf("audit actions:\n got %s\nwant %s", got, want)
	}
}

func TestTelegramHooksAndPendingSummary(t *testing.T) {
	e, b := telegramEnv(t)
	adm := e.session(adminMail)
	e.st.EnsureMember(context.Background(), memberMail)
	m := e.session(memberMail)

	if s := decodeJSON[store.PendingSummary](t, e.req("GET", "/admin/api/requests/pending-summary", nil, adm.opt())); s.Count != 0 {
		t.Fatalf("empty: %+v", s)
	}
	wantErr(t, e.req("GET", "/admin/api/requests/pending-summary", nil, m.opt()), 403, "admin_required", "")
	q1 := decodeJSON[store.AccessRequest](t, e.req("POST", "/admin/api/requests", map[string]any{"kind": "key", "app_id": e.appID}, m.opt()))
	q2 := decodeJSON[store.AccessRequest](t, e.req("POST", "/admin/api/requests", map[string]any{"kind": "app", "app_name": "Bot"}, m.opt()))
	q3 := decodeJSON[store.AccessRequest](t, e.req("POST", "/admin/api/requests", map[string]any{"kind": "app", "app_name": "Other"}, m.opt()))
	w := e.req("GET", "/admin/api/requests/pending-summary", nil, adm.opt())
	if s := decodeJSON[store.PendingSummary](t, w); s.Count != 3 || s.Newest == nil || s.Newest.ID != q3.ID || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("summary: %+v", s)
	}
	e.req("POST", "/admin/api/requests/"+q1.ID+"/approve", map[string]any{}, adm.opt())
	e.req("POST", "/admin/api/requests/"+q2.ID+"/reject", map[string]any{}, adm.opt())
	e.req("POST", "/admin/api/requests/"+q3.ID+"/cancel", map[string]any{}, m.opt())
	if strings.Join(b.filed, ",") != q1.ID+","+q2.ID+","+q3.ID || strings.Join(b.decided, ",") != q1.ID+","+q2.ID+","+q3.ID {
		t.Fatalf("filed %v decided %v", b.filed, b.decided)
	}
}

func TestTelegramUnavailable(t *testing.T) {
	e := newEnv(t, nil)
	sup := e.session(superMail)
	if v := decodeJSON[telegramView](t, e.req("GET", "/admin/api/telegram", nil, sup.opt())); v.Available {
		t.Fatal("available without a bot")
	}
	wantErr(t, e.req("PUT", "/admin/api/telegram/bot", map[string]any{"token": botToken}, sup.opt()), 503, "telegram_unavailable", "")
	wantErr(t, e.req("POST", "/admin/api/telegram/link", map[string]any{}, sup.opt()), 503, "telegram_unavailable", "")
}
