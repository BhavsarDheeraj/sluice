package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// fakeTG is a Bot API stand-in: it records every call and answers like
// Telegram for the methods the bot uses.
type fakeTG struct {
	t     *testing.T
	srv   *httptest.Server
	token string // the only token it accepts

	mu       sync.Mutex
	calls    []call
	nextMsg  int64
	updates  []Update
	failNext map[string][]failure // method -> answers for its next calls
	webhook  bool
	wake     chan struct{}
}

// failure is an injected error answer: Telegram's JSON error, or raw (e.g.
// an HTML page from its front end) when set.
type failure struct {
	status     int
	desc       string
	retryAfter int
	raw        string
}

type call struct {
	Token  string
	Method string
	Params map[string]any
}

const tgToken = "123456:AAtest-token-value_abcdefg"

func newFakeTG(t *testing.T) *fakeTG {
	f := &fakeTG{t: t, token: tgToken, nextMsg: 100, failNext: map[string][]failure{}, webhook: true, wake: make(chan struct{}, 1)}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeTG) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/bot")
	token, method, _ := strings.Cut(path, "/")
	var params map[string]any
	json.NewDecoder(r.Body).Decode(&params)
	f.mu.Lock()
	f.calls = append(f.calls, call{token, method, params})
	var inj failure
	if q := f.failNext[method]; len(q) > 0 {
		inj, f.failNext[method] = q[0], q[1:]
	}
	f.mu.Unlock()
	reply := func(v any) { json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": v}) }
	fail := func(code int, desc string) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]any{"ok": false, "error_code": code, "description": desc})
	}
	if token != f.token {
		fail(401, "Unauthorized")
		return
	}
	switch {
	case inj.raw != "":
		w.WriteHeader(inj.status)
		io.WriteString(w, inj.raw)
		return
	case inj.status != 0:
		w.WriteHeader(inj.status)
		e := map[string]any{"ok": false, "error_code": inj.status, "description": inj.desc}
		if inj.retryAfter > 0 {
			e["parameters"] = map[string]any{"retry_after": inj.retryAfter}
		}
		json.NewEncoder(w).Encode(e)
		return
	}
	switch method {
	case "getMe":
		reply(map[string]any{"id": 123456, "is_bot": true, "first_name": "Gateway", "username": "gw_bot"})
	case "deleteWebhook":
		f.mu.Lock()
		f.webhook = false
		f.mu.Unlock()
		reply(true)
	case "getUpdates":
		f.mu.Lock()
		if f.webhook {
			f.mu.Unlock()
			fail(409, "Conflict: can't use getUpdates method while webhook is active")
			return
		}
		off := int64(params["offset"].(float64))
		f.mu.Unlock()
		deadline := time.After(time.Duration(params["timeout"].(float64)) * time.Second)
		for {
			f.mu.Lock()
			var out []Update
			for _, u := range f.updates {
				if u.UpdateID >= off {
					out = append(out, u)
				}
			}
			f.mu.Unlock()
			if len(out) > 0 {
				reply(out)
				return
			}
			select {
			case <-f.wake:
			case <-deadline:
				reply([]Update{})
				return
			case <-r.Context().Done():
				return
			}
		}
	case "sendMessage", "editMessageText":
		f.mu.Lock()
		id := int64(0)
		if method == "sendMessage" {
			f.nextMsg++
			id = f.nextMsg
		} else {
			id = int64(params["message_id"].(float64))
		}
		f.mu.Unlock()
		reply(map[string]any{"message_id": id, "chat": map[string]any{"id": params["chat_id"], "type": "private"}, "date": 1})
	case "answerCallbackQuery", "deleteMessage":
		reply(true)
	default:
		fail(404, "Not Found")
	}
}

// push queues an update for getUpdates.
func (f *fakeTG) push(u Update) {
	f.mu.Lock()
	f.updates = append(f.updates, u)
	f.mu.Unlock()
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

func (f *fakeTG) fail(method string, status int) {
	f.failWith(method, failure{status: status, desc: "Injected failure"})
}

// failWith queues error answers for the next calls to method.
func (f *fakeTG) failWith(method string, fs ...failure) {
	f.mu.Lock()
	f.failNext[method] = append(f.failNext[method], fs...)
	f.mu.Unlock()
}

// take returns and clears the recorded calls to method ("" = all).
func (f *fakeTG) take(method string) []call {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out, keep []call
	for _, c := range f.calls {
		if method == "" || c.Method == method {
			out = append(out, c)
		} else {
			keep = append(keep, c)
		}
	}
	f.calls = keep
	return out
}

func (f *fakeTG) count(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c.Method == method {
			n++
		}
	}
	return n
}

// waitFor polls until cond holds or fails the test after 5 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---------- fixture ----------

const (
	bossMail  = "boss@example.com"
	opsMail   = "ops@example.com"
	memMail   = "m@example.com"
	bossChat  = int64(1001)
	opsChat   = int64(1002)
	strangers = int64(1003)
)

type fixture struct {
	t   *testing.T
	st  *store.Store
	tg  *fakeTG
	svc *Service
	bot *store.TelegramBot
	app store.App
}

var ctx = context.Background()

func newFixture(t *testing.T) *fixture {
	t.Helper()
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	tg := newFakeTG(t)
	svc := New(st, tg.srv.URL, tg.srv.Client(), nil)
	svc.pollTimeout, svc.backoffMin, svc.backoffMax = 1, 5*time.Millisecond, 20*time.Millisecond
	if err := st.UpsertSuperadmin(ctx, bossMail); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddPortalUser(ctx, opsMail, "admin", ""); err != nil {
		t.Fatal(err)
	}
	id, err := svc.CheckToken(ctx, tgToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetTelegramBot(ctx, tgToken, id, bossMail); err != nil {
		t.Fatal(err)
	}
	bot, _ := st.GetTelegramBot(ctx)
	for chat, email := range map[int64]string{bossChat: bossMail, opsChat: opsMail} {
		if _, err := st.LinkTelegramChat(ctx, chat, email, "u", "N"); err != nil {
			t.Fatal(err)
		}
	}
	name, model := "Wiki", "balanced"
	app, err := st.CreateApp(ctx, store.AppInput{Name: &name, DefaultModel: &model})
	if err != nil {
		t.Fatal(err)
	}
	tg.take("")
	return &fixture{t: t, st: st, tg: tg, svc: svc, bot: bot, app: app}
}

func (f *fixture) message(chat int64, text string, replyTo int64) {
	m := &Message{MessageID: 1, From: &User{ID: chat, FirstName: "Ann", Username: "ann"}, Chat: Chat{ID: chat, Type: "private"}, Text: text}
	if replyTo != 0 {
		m.ReplyTo = &Message{MessageID: replyTo}
	}
	f.svc.handle(ctx, tgToken, f.bot, Update{Message: m})
}

func (f *fixture) press(chat, msgID int64, data string) {
	f.svc.handle(ctx, tgToken, f.bot, Update{CallbackQuery: &CallbackQuery{ID: "cq", From: User{ID: chat},
		Message: &Message{MessageID: msgID, Chat: Chat{ID: chat, Type: "private"}}, Data: data}})
}

// request files a key request and sends it to every admin chat; it returns
// the request and the message id each chat got.
func (f *fixture) request(kind string) (store.AccessRequest, map[int64]int64) {
	f.t.Helper()
	appID, appName := f.app.ID, ""
	if kind == "app" {
		appID, appName = "", "Slack bot"
	}
	q, err := f.st.CreateAccessRequest(ctx, memMail, kind, appID, appName, "for the docs search")
	if err != nil {
		f.t.Fatal(err)
	}
	f.svc.notify(ctx, q.ID)
	msgs := map[int64]int64{}
	for _, c := range f.tg.take("sendMessage") {
		msgs[int64(c.Params["chat_id"].(float64))] = 0
	}
	ms, _ := f.st.TelegramMessages(ctx, q.ID)
	for _, m := range ms {
		msgs[m.ChatID] = m.MessageID
	}
	return q, msgs
}

// lastText is the text of the latest call to method.
func lastParams(t *testing.T, calls []call) map[string]any {
	t.Helper()
	if len(calls) == 0 {
		t.Fatal("no calls")
	}
	return calls[len(calls)-1].Params
}

func buttons(p map[string]any) []string {
	var out []string
	rm, _ := p["reply_markup"].(map[string]any)
	rows, _ := rm["inline_keyboard"].([]any)
	for _, row := range rows {
		for _, b := range row.([]any) {
			out = append(out, b.(map[string]any)["text"].(string)+"="+b.(map[string]any)["callback_data"].(string))
		}
	}
	return out
}

func findButton(t *testing.T, p map[string]any, label string) string {
	t.Helper()
	for _, b := range buttons(p) {
		text, data, _ := strings.Cut(b, "=")
		if strings.Contains(text, label) {
			return data
		}
	}
	t.Fatalf("no %q button in %v", label, buttons(p))
	return ""
}
