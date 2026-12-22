package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/portal"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// pendingListMax caps how many requests /pending sends.
const pendingListMax = 10

// handle processes one update. It runs under s.mu.
func (s *Service) handle(ctx context.Context, token string, bot *store.TelegramBot, u Update) {
	switch {
	case u.CallbackQuery != nil:
		s.onCallback(ctx, token, u.CallbackQuery)
	case u.Message != nil:
		s.onMessage(ctx, token, bot, u.Message)
	}
}

// bctx bounds the calls made while handling one update.
func bctx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, 2*callTimeout)
}

func (s *Service) reply(ctx context.Context, token string, chatID int64, text string, markup any) *Message {
	m, err := s.api.send(ctx, token, chatID, text, markup)
	if err != nil {
		s.log.Warn("telegram: send failed", "chat_id", chatID, "err", err)
		return nil
	}
	return m
}

// actor is the audit actor for a linked chat.
func actor(l *store.TelegramLink) store.Actor {
	return store.Actor{Email: l.Email, Role: l.Role, Via: store.ViaTelegram}
}

func (s *Service) audit(ctx context.Context, a store.Actor, action, targetType, targetID, summary string, details map[string]any) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.st.RecordAudit(ctx, a, action, targetType, targetID, summary, details); err != nil {
		s.log.Error("audit: could not record event", "err", err, "action", action, "actor", a.Email, "via", a.Via,
			"target_type", targetType, "target_id", targetID, "summary", summary)
	}
}

// ---------- messages ----------

func (s *Service) onMessage(ctx context.Context, token string, bot *store.TelegramBot, m *Message) {
	if m.Chat.Type != "private" || m.From == nil || m.From.IsBot {
		return // the bot only works in private chats
	}
	ctx, cancel := bctx(ctx)
	defer cancel()
	chatID := m.Chat.ID
	text := strings.TrimSpace(m.Text)
	cmd, arg, _ := strings.Cut(text, " ")
	cmd = strings.TrimSuffix(cmd, "@"+bot.Username)
	link, err := s.st.GetTelegramLink(ctx, chatID)
	if err != nil {
		s.log.Error("telegram: read link", "err", err)
		return
	}
	switch cmd {
	case "/start":
		if code := strings.TrimSpace(arg); code != "" {
			s.linkChat(ctx, token, m, code, link)
			return
		}
		if link != nil {
			s.reply(ctx, token, chatID, fmt.Sprintf("This chat is linked to <b>%s</b>. Send /pending to see open requests.", h(link.Email)), nil)
			return
		}
		s.reply(ctx, token, chatID, helpText, nil)
	case "/help":
		s.reply(ctx, token, chatID, helpText, nil)
	case "/unlink":
		if link == nil {
			s.reply(ctx, token, chatID, "This chat is not linked.", nil)
			return
		}
		if _, err := s.st.UnlinkTelegramChat(ctx, chatID); err != nil {
			s.log.Error("telegram: unlink", "err", err)
			s.reply(ctx, token, chatID, "Could not unlink this chat. Try again.", nil)
			return
		}
		s.audit(ctx, actor(link), "telegram.unlink", "telegram_chat", strconv.FormatInt(chatID, 10),
			fmt.Sprintf("Unlinked Telegram chat %s from %s", chatLabel(link.Username, link.Name, chatID), link.Email),
			map[string]any{"chat_id": chatID, "email": link.Email, "tg_username": link.Username})
		s.reply(ctx, token, chatID, "Unlinked. You will no longer get access requests here.", nil)
	case "/pending":
		if !s.admin(ctx, token, chatID, link) {
			return
		}
		s.listPending(ctx, token, chatID)
	default:
		if link == nil {
			s.reply(ctx, token, chatID, helpText, nil)
			return
		}
		if strings.HasPrefix(text, "/") || text == "" {
			s.reply(ctx, token, chatID, "Send /pending to see open requests, or /help.", nil)
			return
		}
		var replyTo int64
		if m.ReplyTo != nil {
			replyTo = m.ReplyTo.MessageID
		}
		// A plain message answers the chat's latest question. A reply answers
		// the question it replies to, or the open question of the request
		// whose message it replies to; never another request's question.
		p, err := s.st.TakeTelegramPrompt(ctx, chatID, replyTo)
		if err == nil && p == nil && replyTo != 0 {
			p, err = s.st.TakeTelegramRequestPrompt(ctx, chatID, replyTo)
		}
		if err != nil {
			s.log.Error("telegram: read prompt", "err", err)
			return
		}
		if p == nil && replyTo != 0 {
			s.reply(ctx, token, chatID, "That message is not waiting for an answer, so nothing was changed. Reply to my latest question, or send /pending.", nil)
			return
		}
		if p == nil {
			s.reply(ctx, token, chatID, "Send /pending to see open requests, or /help.", nil)
			return
		}
		if !s.admin(ctx, token, chatID, link) {
			return
		}
		s.answerPrompt(ctx, token, link, p, text)
	}
}

// admin reports whether the chat belongs to a current admin, telling the
// chat why not otherwise. Roles are read at action time: a link outlives
// the role it was created with.
func (s *Service) admin(ctx context.Context, token string, chatID int64, link *store.TelegramLink) bool {
	switch {
	case link == nil:
		s.reply(ctx, token, chatID, "This chat is not linked. "+linkHint, nil)
	case !link.IsAdmin():
		s.reply(ctx, token, chatID, fmt.Sprintf("%s is no longer a gateway admin, so this chat cannot decide requests.", h(link.Email)), nil)
	default:
		return true
	}
	return false
}

const linkHint = "Open the gateway console, go to Settings → Telegram and click <b>Link my Telegram</b>."

func chatLabel(username, name string, chatID int64) string {
	switch {
	case username != "":
		return "@" + username
	case name != "":
		return name
	}
	return strconv.FormatInt(chatID, 10)
}

func (s *Service) linkChat(ctx context.Context, token string, m *Message, code string, prev *store.TelegramLink) {
	chatID := m.Chat.ID
	email, ok, err := s.st.TakeTelegramLinkCode(ctx, code)
	if err != nil {
		s.log.Error("telegram: take link code", "err", err)
		s.reply(ctx, token, chatID, "Could not link this chat. Try again.", nil)
		return
	}
	if !ok {
		s.reply(ctx, token, chatID, "This link has expired or was already used. "+linkHint, nil)
		return
	}
	u, err := s.st.GetPortalUser(ctx, email)
	if err != nil {
		s.log.Error("telegram: read portal user", "err", err)
		return
	}
	if u == nil || !u.Active || (u.Role != "admin" && u.Role != "superadmin") {
		s.reply(ctx, token, chatID, fmt.Sprintf("%s is not a gateway admin, so this chat was not linked.", h(email)), nil)
		return
	}
	l, err := s.st.LinkTelegramChat(ctx, chatID, email, m.From.Username, m.From.name())
	if err != nil {
		s.log.Error("telegram: link chat", "err", err)
		s.reply(ctx, token, chatID, "Could not link this chat. Try again.", nil)
		return
	}
	details := map[string]any{"chat_id": chatID, "email": l.Email, "tg_username": l.Username, "tg_name": l.Name}
	if prev != nil && !strings.EqualFold(prev.Email, l.Email) {
		details["previous_email"] = prev.Email
	}
	s.audit(ctx, actor(&l), "telegram.link", "telegram_chat", strconv.FormatInt(chatID, 10),
		fmt.Sprintf("Linked Telegram chat %s to %s", chatLabel(l.Username, l.Name, chatID), l.Email), details)
	s.reply(ctx, token, chatID, fmt.Sprintf("✅ Linked to <b>%s</b>. New access requests will arrive here. Send /pending for the open ones, /unlink to stop.", h(l.Email)), nil)
}

func (s *Service) listPending(ctx context.Context, token string, chatID int64) {
	qs, err := s.st.ListPendingRequests(ctx, pendingListMax+1)
	if err != nil {
		s.log.Error("telegram: list pending", "err", err)
		return
	}
	if len(qs) == 0 {
		s.reply(ctx, token, chatID, "No open requests. 🎉", nil)
		return
	}
	more := len(qs) > pendingListMax
	if more {
		qs = qs[:pendingListMax]
	}
	for _, q := range qs {
		s.sendRequest(ctx, token, chatID, q)
	}
	if more {
		s.reply(ctx, token, chatID, fmt.Sprintf("Showing the oldest %d open requests. Decide some, then send /pending again.", pendingListMax), nil)
	}
}

// sendRequest sends a pending request with its buttons and remembers the
// message so it is edited when the request is decided.
func (s *Service) sendRequest(ctx context.Context, token string, chatID int64, q store.AccessRequest) {
	m := s.reply(ctx, token, chatID, requestHeader(q, s.loc), requestKeyboard(q.ID))
	if m == nil {
		return
	}
	if err := s.st.AddTelegramMessage(ctx, q.ID, chatID, m.MessageID); err != nil {
		s.log.Error("telegram: remember message", "err", err)
	}
}

// notify sends a new request to every linked admin chat.
func (s *Service) notify(ctx context.Context, id string) {
	token, _ := s.token(ctx)
	if token == "" {
		return
	}
	q, err := s.st.GetAccessRequest(ctx, id)
	if err != nil || q.Status != "pending" {
		return
	}
	chats, err := s.st.TelegramAdminChats(ctx)
	if err != nil {
		s.log.Error("telegram: admin chats", "err", err)
		return
	}
	for _, c := range chats {
		cctx, cancel := context.WithTimeout(ctx, callTimeout)
		s.sendRequest(cctx, token, c.ChatID, q)
		cancel()
	}
}

// finish edits every copy of a decided request to show the decision, removes
// their buttons and open prompts, and forgets them. A transport failure
// leaves them for the next sweep.
func (s *Service) finish(ctx context.Context, id string) {
	token, _ := s.token(ctx)
	if token == "" {
		return
	}
	q, err := s.st.GetAccessRequest(ctx, id)
	if err != nil || q.Status == "pending" {
		return
	}
	msgs, err := s.st.TelegramMessages(ctx, id)
	if err != nil {
		s.log.Error("telegram: request messages", "err", err)
		return
	}
	text := decidedText(q, s.loc)
	for _, m := range msgs {
		cctx, cancel := context.WithTimeout(ctx, callTimeout)
		err := s.api.edit(cctx, token, m.ChatID, m.MessageID, text, nil)
		cancel()
		if err != nil && apiCode(err) == 0 {
			s.log.Warn("telegram: update decided request failed; will retry", "request_id", id, "err", err)
			return
		}
	}
	prompts, err := s.st.ForgetTelegramRequest(ctx, id)
	if err != nil {
		s.log.Error("telegram: forget request", "err", err)
	}
	for _, p := range prompts {
		cctx, cancel := context.WithTimeout(ctx, callTimeout)
		_ = s.api.remove(cctx, token, p.ChatID, p.MessageID)
		cancel()
	}
}

// ---------- buttons ----------

func (s *Service) onCallback(ctx context.Context, token string, cq *CallbackQuery) {
	ctx, cancel := bctx(ctx)
	defer cancel()
	answer := func(text string, alert bool) {
		if err := s.api.answer(ctx, token, cq.ID, text, alert); err != nil {
			s.log.Debug("telegram: answer callback", "err", err)
		}
	}
	if cq.Message == nil || cq.Message.Chat.Type != "private" || cq.Message.Chat.ID != cq.From.ID {
		answer("", false)
		return
	}
	chatID, msgID := cq.Message.Chat.ID, cq.Message.MessageID
	op, id, arg := parseCB(cq.Data)
	if op == "nop" {
		answer("", false)
		return
	}
	link, err := s.st.GetTelegramLink(ctx, chatID)
	if err != nil {
		s.log.Error("telegram: read link", "err", err)
		answer("Something went wrong. Try again.", true)
		return
	}
	switch {
	case link == nil:
		answer("This chat is no longer linked to the gateway.", true)
		return
	case !link.IsAdmin():
		answer(link.Email+" is no longer a gateway admin.", true)
		return
	}
	// Only buttons on messages the bot sent for this request are honoured.
	if sent, err := s.st.TelegramMessageSent(ctx, id, chatID, msgID); err != nil || !sent {
		q, qerr := s.st.GetAccessRequest(ctx, id)
		if qerr == nil && q.Status != "pending" {
			_ = s.api.edit(ctx, token, chatID, msgID, decidedText(q, s.loc), nil)
			answer("This request was already decided.", false)
			return
		}
		answer("These buttons are out of date. Send /pending.", true)
		return
	}
	q, err := s.st.GetAccessRequest(ctx, id)
	if err != nil {
		answer("Request not found.", true)
		return
	}
	if q.Status != "pending" {
		_ = s.api.edit(ctx, token, chatID, msgID, decidedText(q, s.loc), nil)
		answer("Already "+statusWord(q)+".", false)
		s.finish(ctx, id)
		return
	}
	switch op {
	case "ok":
		in, err := s.defaults(ctx, q)
		if err != nil {
			answer(err.Error(), true)
			return
		}
		s.approve(ctx, token, link, q, in, answer)
	case "cu":
		for _, p := range s.dropPrompts(ctx, chatID, id) {
			_ = s.api.remove(ctx, token, p.ChatID, p.MessageID)
		}
		// One panel per request and chat: an older panel on another copy
		// goes back to the plain request, so it never shows settings that
		// no longer apply.
		if raw, err := s.st.TelegramDraft(ctx, id, chatID); err == nil && raw != "" {
			if old, err := decodeDraft(raw); err == nil && old.MessageID != 0 && old.MessageID != msgID {
				if err := s.api.edit(ctx, token, chatID, old.MessageID, requestHeader(q, s.loc), requestKeyboard(id)); err != nil {
					s.log.Debug("telegram: reset old panel", "err", err)
				}
			}
		}
		d, err := s.newDraft(ctx, q, chatID, msgID)
		if err != nil {
			answer(err.Error(), true)
			return
		}
		s.showPanel(ctx, token, chatID, q, d, answer)
	case "rj":
		if err := s.api.edit(ctx, token, chatID, msgID, requestHeader(q, s.loc)+"\n\n❌ <b>Rejecting.</b> Reply with a reason, or reject without one.", rejectKeyboard(id)); err != nil {
			s.log.Warn("telegram: edit", "err", err)
		}
		s.prompt(ctx, token, chatID, id, "reject", "Reason for rejecting "+h(q.Email)+"'s request? Reply to this message (they will see it).", "Reason")
		answer("", false)
	case "rn":
		s.reject(ctx, token, link, q, "", answer)
	case "bk":
		for _, p := range s.dropPrompts(ctx, chatID, id) {
			_ = s.api.remove(ctx, token, p.ChatID, p.MessageID)
		}
		if err := s.api.edit(ctx, token, chatID, msgID, requestHeader(q, s.loc), requestKeyboard(id)); err != nil {
			s.log.Warn("telegram: edit", "err", err)
		}
		answer("", false)
	case "is":
		d, ok, err := s.loadDraft(ctx, q, chatID, msgID)
		if err != nil {
			answer(err.Error(), true)
			return
		}
		if !ok {
			s.showPanel(ctx, token, chatID, q, d, func(string, bool) { answer(panelReset, true) })
			return
		}
		in, err := d.input(q, s.now())
		if err != nil {
			answer(err.Error(), true)
			return
		}
		s.approve(ctx, token, link, q, in, answer)
	case "ex", "mo", "bu", "rp", "ta", "pg", "vw", "dm":
		d, ok, err := s.loadDraft(ctx, q, chatID, msgID)
		if err != nil {
			answer(err.Error(), true)
			return
		}
		if !ok { // the button points into a snapshot that is gone
			s.showPanel(ctx, token, chatID, q, d, func(string, bool) { answer(panelReset, true) })
			return
		}
		switch ask := d.apply(op, arg); ask {
		case "budget":
			s.prompt(ctx, token, chatID, id, "budget", "Monthly budget for this key, in USD? Reply with a number, e.g. 25.", "25")
		case "rpm":
			s.prompt(ctx, token, chatID, id, "rpm", "Requests per minute for this key? Reply with a whole number, e.g. 120.", "120")
		}
		if err := s.st.PutTelegramDraft(ctx, id, chatID, d.encode()); err != nil {
			s.log.Error("telegram: save draft", "err", err)
			answer("Could not save that. Try again.", true)
			return
		}
		s.showPanel(ctx, token, chatID, q, d, answer)
	default:
		answer("These buttons are out of date. Send /pending.", true)
	}
}

func (s *Service) dropPrompts(ctx context.Context, chatID int64, id string) []store.TelegramMessage {
	ps, err := s.st.DropTelegramPrompts(ctx, chatID, id)
	if err != nil {
		s.log.Error("telegram: drop prompts", "err", err)
	}
	return ps
}

func statusWord(q store.AccessRequest) string {
	switch q.Status {
	case "cancelled":
		return "withdrawn"
	}
	return q.Status
}

// prompt asks a ForceReply question and remembers it.
func (s *Service) prompt(ctx context.Context, token string, chatID int64, id, kind, text, placeholder string) {
	m := s.reply(ctx, token, chatID, text, forceReply{ForceReply: true, Placeholder: placeholder})
	if m == nil {
		return
	}
	if err := s.st.AddTelegramPrompt(ctx, chatID, m.MessageID, id, kind); err != nil {
		s.log.Error("telegram: remember prompt", "err", err)
	}
}

func (s *Service) showPanel(ctx context.Context, token string, chatID int64, q store.AccessRequest, d *draft, answer func(string, bool)) {
	if err := s.api.edit(ctx, token, chatID, d.MessageID, requestHeader(q, s.loc)+draftSummary(q, d, s.now(), s.loc), panelKeyboard(q, d)); err != nil {
		s.log.Warn("telegram: show panel", "err", err)
	}
	answer("", false)
}

// answerPrompt handles the text an admin sent in answer to a prompt.
func (s *Service) answerPrompt(ctx context.Context, token string, link *store.TelegramLink, p *store.TelegramPrompt, text string) {
	chatID := link.ChatID
	_ = s.api.remove(ctx, token, chatID, p.MessageID)
	q, err := s.st.GetAccessRequest(ctx, p.RequestID)
	if err != nil {
		return
	}
	if q.Status != "pending" {
		s.reply(ctx, token, chatID, h(q.Email)+"'s request was already "+statusWord(q)+".", nil)
		s.finish(ctx, q.ID)
		return
	}
	notice := func(msg string, _ bool) {
		if msg != "" {
			s.reply(ctx, token, chatID, h(msg), nil)
		}
	}
	if p.Kind == "reject" {
		s.reject(ctx, token, link, q, text, notice)
		return
	}
	raw, err := s.st.TelegramDraft(ctx, q.ID, chatID)
	if err != nil || raw == "" {
		s.reply(ctx, token, chatID, "That panel has expired. Press Customize again.", nil)
		return
	}
	d, err := decodeDraft(raw)
	if err != nil {
		return
	}
	switch p.Kind {
	case "budget":
		v, err := parseUSD(text)
		if err != nil {
			s.reply(ctx, token, chatID, h(err.Error()), nil)
			s.prompt(ctx, token, chatID, q.ID, "budget", "Monthly budget for this key, in USD? Reply with a number, e.g. 25.", "25")
			return
		}
		d.Budget = &v
	case "rpm":
		v, err := strconv.Atoi(strings.TrimSpace(text))
		if err != nil || v < 1 || v > 1_000_000 {
			s.reply(ctx, token, chatID, "RPM limit must be a whole number between 1 and 1000000.", nil)
			s.prompt(ctx, token, chatID, q.ID, "rpm", "Requests per minute for this key? Reply with a whole number, e.g. 120.", "120")
			return
		}
		d.RPM = &v
	}
	if err := s.st.PutTelegramDraft(ctx, q.ID, chatID, d.encode()); err != nil {
		s.log.Error("telegram: save draft", "err", err)
		return
	}
	s.showPanel(ctx, token, chatID, q, d, func(string, bool) {})
}

// parseUSD reads a positive dollar amount ("25", "$25.50") as micros.
func parseUSD(text string) (int64, error) {
	t := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(text), "$"))
	v, err := strconv.ParseFloat(t, 64)
	if err != nil || v <= 0 || v > 1_000_000 || v != v {
		return 0, errors.New("Budget must be a dollar amount above 0, e.g. 25.")
	}
	return int64(v*1e6 + 0.5), nil
}

// ---------- decisions ----------

// errMessage is what an admin sees when the store refuses a decision.
func errMessage(err error) string {
	var ve *store.ValidationError
	if errors.As(err, &ve) {
		return ve.Message
	}
	return "Something went wrong. Try again, or use the console."
}

func (s *Service) reject(ctx context.Context, token string, link *store.TelegramLink, q store.AccessRequest, note string, answer func(string, bool)) {
	out, err := s.st.RejectAccessRequest(ctx, q.ID, link.Email, note)
	if err != nil {
		s.log.Warn("telegram: reject", "request_id", q.ID, "err", err)
		answer(errMessage(err), true)
		s.finish(ctx, q.ID)
		return
	}
	s.log.Info("access request rejected", "request_id", out.ID, "email", out.Email, "by", link.Email, "via", store.ViaTelegram)
	s.audit(ctx, actor(link), "request.reject", "request", out.ID, fmt.Sprintf("Rejected %s's request", out.Email),
		map[string]any{"requester": out.Email, "kind": out.Kind, "app_id": out.AppID, "app_name": out.AppName, "note": out.DecisionNote,
			"telegram_chat_id": link.ChatID})
	s.finish(ctx, q.ID)
	answer("Rejected.", false)
}

func (s *Service) approve(ctx context.Context, token string, link *store.TelegramLink, q store.AccessRequest, in store.ApproveInput, answer func(string, bool)) {
	out, secret, err := s.st.ApproveAccessRequest(ctx, q.ID, link.Email, in)
	if err != nil {
		s.log.Warn("telegram: approve", "request_id", q.ID, "err", err)
		answer(errMessage(err), true)
		s.finish(ctx, q.ID)
		return
	}
	s.log.Info("access request approved", "request_id", out.ID, "email", out.Email, "by", link.Email, "via", store.ViaTelegram,
		"app_id", out.AppID, "key_id", out.KeyID)
	d := portal.ApproveAuditDetails(out, in)
	d["telegram_chat_id"] = link.ChatID
	k, kerr := s.st.GetKey(ctx, out.KeyID)
	if kerr == nil {
		d["key_name"], d["key_prefix"] = k.Name, k.Prefix
	}
	app, aerr := s.st.GetApp(ctx, out.AppID)
	label := out.AppID
	if aerr == nil {
		label = fmt.Sprintf("%q", app.Name)
	}
	s.audit(ctx, actor(link), "request.approve", "request", out.ID, fmt.Sprintf("Approved %s's request: key on %s", out.Email, label), d)
	var emailed []string
	if s.mailer != nil {
		emailed = s.mailer.KeyIssued(ctx, out, secret, actor(link))
	}
	s.finish(ctx, q.ID)
	if kerr != nil || aerr != nil {
		answer("Approved. Open the console to see the key.", true)
		return
	}
	m := s.reply(ctx, token, link.ChatID, secretText(out, app, k, secret, s.secretTTL, emailed, s.loc), nil)
	if m == nil {
		answer("Approved, but the key could not be sent here. "+out.Email+" can see it in the console.", true)
		return
	}
	if err := s.st.ScheduleTelegramDeletion(ctx, link.ChatID, m.MessageID, s.now().Add(s.secretTTL).UnixMilli()); err != nil {
		s.log.Error("telegram: schedule secret deletion", "err", err)
	}
	answer("Key issued.", false)
}

// defaults is the one-tap approval: 90 days, every model, no budget or RPM
// limit, on the requested app (or a new app with the "balanced" default model).
func (s *Service) defaults(ctx context.Context, q store.AccessRequest) (store.ApproveInput, error) {
	d, err := s.newDraft(ctx, q, 0, 0)
	if err != nil {
		return store.ApproveInput{}, err
	}
	return d.input(q, s.now())
}

// newDraft starts a Customize panel with the defaults and snapshots of the
// aliases and apps its buttons point into.
func (s *Service) newDraft(ctx context.Context, q store.AccessRequest, chatID, msgID int64) (*draft, error) {
	aliases, err := s.st.ListAliases(ctx)
	if err != nil {
		return nil, errors.New("Could not read the model list. Try again.")
	}
	d := &draft{MessageID: msgID, Expiry: "90d"}
	for _, a := range aliases {
		d.Aliases = append(d.Aliases, a.Alias)
		if a.Kind != "embedding" {
			d.Chat = append(d.Chat, a.Alias)
		}
	}
	if q.Kind == "app" {
		switch {
		case contains(d.Chat, "balanced"):
			d.DefModel = "balanced"
		case len(d.Chat) > 0:
			d.DefModel = d.Chat[0]
		}
		apps, err := s.st.ListApps(ctx)
		if err != nil {
			return nil, errors.New("Could not read the app list. Try again.")
		}
		for _, a := range apps {
			if a.Active {
				d.Apps = append(d.Apps, appRef{ID: a.ID, Name: a.Name})
			}
		}
	}
	if chatID != 0 {
		if err := s.st.PutTelegramDraft(ctx, q.ID, chatID, d.encode()); err != nil {
			return nil, errors.New("Could not save the panel. Try again.")
		}
	}
	return d, nil
}

// panelReset is the alert for a press on a panel whose draft is gone.
const panelReset = "This panel was out of date, so nothing was changed. It now shows the default settings: check them, then press Issue key again."

// loadDraft returns the chat's draft for q when it was built on message
// msgID (ok true). Otherwise the panel on msgID is out of date: the draft
// expired, the chat was unlinked, or Customize was pressed on another copy of
// the request since. Then a fresh default draft is started on msgID and ok is
// false, so the caller redraws the panel instead of acting on settings (or
// button indexes) the admin never saw.
func (s *Service) loadDraft(ctx context.Context, q store.AccessRequest, chatID, msgID int64) (*draft, bool, error) {
	raw, err := s.st.TelegramDraft(ctx, q.ID, chatID)
	if err != nil {
		return nil, false, errors.New("Could not read the panel. Try again.")
	}
	if raw != "" {
		if d, err := decodeDraft(raw); err == nil && d.MessageID == msgID {
			return d, true, nil
		}
	}
	d, err := s.newDraft(ctx, q, chatID, msgID)
	return d, false, err
}

func decodeDraft(raw string) (*draft, error) {
	var d draft
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return nil, err
	}
	return &d, nil
}

func (d *draft) encode() string {
	b, _ := json.Marshal(d)
	return string(b)
}

// apply changes the draft for a button press and returns the prompt to ask,
// if any ("budget" or "rpm").
func (d *draft) apply(op, arg string) string {
	idx := func(n int) (int, bool) {
		i, err := strconv.Atoi(arg)
		return i, err == nil && i >= 0 && i < n
	}
	switch op {
	case "ex":
		if _, ok := expiryDur(arg); ok || arg == "nv" {
			d.Expiry = arg
		}
	case "mo":
		if arg == "a" {
			d.Models = nil
		} else if i, ok := idx(len(d.Aliases)); ok {
			a := d.Aliases[i]
			if contains(d.Models, a) {
				var keep []string
				for _, m := range d.Models {
					if m != a {
						keep = append(keep, m)
					}
				}
				d.Models = keep
			} else {
				d.Models = append(d.Models, a)
			}
		}
	case "bu":
		switch arg {
		case "0":
			d.Budget = nil
		case "c":
			return "budget"
		default:
			if v, err := strconv.ParseInt(arg, 10, 64); err == nil && v > 0 {
				m := v * 1_000_000
				d.Budget = &m
			}
		}
	case "rp":
		switch arg {
		case "0":
			d.RPM = nil
		case "c":
			return "rpm"
		default:
			if v, err := strconv.Atoi(arg); err == nil && v > 0 {
				d.RPM = &v
			}
		}
	case "vw":
		d.View, d.Page = "", 0
		if arg == "apps" || arg == "dm" {
			d.View = arg
		}
	case "pg":
		if i, err := strconv.Atoi(arg); err == nil && i >= 0 {
			d.Page = i
		}
	case "ta":
		if arg == "n" {
			d.AppID, d.AppName = "", ""
		} else if i, ok := idx(len(d.Apps)); ok {
			d.AppID, d.AppName = d.Apps[i].ID, d.Apps[i].Name
		}
		d.View = ""
	case "dm":
		if i, ok := idx(len(d.Chat)); ok {
			d.DefModel = d.Chat[i]
		}
		d.View = ""
	}
	return ""
}

// input turns the draft into the approval for q.
func (d *draft) input(q store.AccessRequest, now time.Time) (store.ApproveInput, error) {
	in := store.ApproveInput{AppID: q.AppID, MonthlyBudgetMicros: d.Budget, RPMLimit: d.RPM}
	if len(d.Models) > 0 {
		in.AllowedModels = append([]string{}, d.Models...)
	}
	if dur, ok := expiryDur(d.Expiry); ok {
		at := now.Add(dur).UnixMilli()
		in.ExpiresAt = &at
	}
	if q.Kind == "app" {
		if d.AppID != "" {
			in.AppID = d.AppID
		} else {
			if d.DefModel == "" {
				return in, errors.New("Choose a default model for the new app (Customize → Default model).")
			}
			name, model := q.AppName, d.DefModel
			in.NewApp = &store.AppInput{Name: &name, DefaultModel: &model}
		}
	}
	return in, nil
}
