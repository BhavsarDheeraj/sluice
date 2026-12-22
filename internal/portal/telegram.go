package portal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// ---------- Telegram approvals bot ----------
//
// The superadmin connects one bot (a BotFather token, stored encrypted and
// never shown again). Each admin links their own private chat with a
// one-time t.me link; new requests are then pushed to every linked admin
// chat, where they can be approved or rejected. The bot itself lives in
// package telegram, which imports this one; the portal reaches it through
// TelegramBot.

// TelegramBot is what the portal needs from the approvals bot.
type TelegramBot interface {
	// CheckToken asks Telegram who a token belongs to (getMe). Errors are
	// already shaped for the console (400 refused token, 502 unreachable).
	CheckToken(ctx context.Context, token string) (store.TelegramIdentity, error)
	// Reload makes the bot pick up a new, replaced or removed token.
	Reload()
	// FlushSecrets deletes every message still showing a key's secret,
	// before the token that sent them is replaced or removed. An error
	// (already shaped for the console) means some may still be deleted
	// later, so the change must not go ahead.
	FlushSecrets(ctx context.Context) error
	// RequestFiled, RequestDecided and ChatUnlinked queue Telegram messages;
	// they never block.
	RequestFiled(q store.AccessRequest)
	RequestDecided(id string)
	ChatUnlinked(chatID int64, by string)
}

// SetTelegramBot enables the Telegram endpoints. Call it before Register.
func (p *Portal) SetTelegramBot(b TelegramBot) { p.telegram = b }

func (p *Portal) requestFiled(q store.AccessRequest) {
	if p.telegram != nil {
		p.telegram.RequestFiled(q)
	}
}

func (p *Portal) requestDecided(id string) {
	if p.telegram != nil {
		p.telegram.RequestDecided(id)
	}
}

func (p *Portal) needTelegram() error {
	if p.telegram == nil {
		return core.Errf(http.StatusServiceUnavailable, "telegram_unavailable", "The Telegram bot is not available in this gateway.")
	}
	return nil
}

// telegramView is the Settings → Telegram card. Admins see only their own
// links; the superadmin sees everyone's.
type telegramView struct {
	Available bool                 `json:"available"`
	Bot       *store.TelegramBot   `json:"bot"`
	BotURL    string               `json:"bot_url"`
	Links     []store.TelegramLink `json:"links"`
}

func (p *Portal) telegramStatus(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	v := telegramView{Available: p.telegram != nil, Links: []store.TelegramLink{}}
	bot, err := p.st.GetTelegramBot(r.Context())
	if err != nil {
		return err
	}
	v.Bot = bot
	if bot != nil {
		v.BotURL = "https://t.me/" + url.PathEscape(bot.Username)
	}
	links, err := p.st.ListTelegramLinks(r.Context())
	if err != nil {
		return err
	}
	for _, l := range links {
		if s.Role == "superadmin" || strings.EqualFold(l.Email, s.Email) {
			v.Links = append(v.Links, l)
		}
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func (p *Portal) putTelegramBot(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	if err := p.needTelegram(); err != nil {
		return err
	}
	var b struct {
		Token string `json:"token"`
	}
	if err := decode(w, r, &b); err != nil {
		return err
	}
	token := strings.TrimSpace(b.Token)
	if !validBotToken(token) {
		return invalidParam("token", "Paste the token @BotFather gave you; it looks like 123456789:AA… .")
	}
	id, err := p.telegram.CheckToken(r.Context(), token)
	if err != nil {
		return err
	}
	cur, err := p.st.GetTelegramBot(r.Context())
	if err != nil {
		return err
	}
	if cur != nil && cur.BotID != id.ID {
		// A new bot cannot delete what the old one sent.
		if err := p.telegram.FlushSecrets(r.Context()); err != nil {
			return err
		}
	}
	prev, err := p.st.SetTelegramBot(r.Context(), token, id, s.Email)
	if err != nil {
		return err
	}
	p.telegram.Reload()
	bot, err := p.st.GetTelegramBot(r.Context())
	if err != nil {
		return err
	}
	d := map[string]any{"bot_id": id.ID, "username": id.Username, "name": id.Name}
	summary := "Connected Telegram bot @" + id.Username
	switch {
	case prev != nil && prev.BotID == id.ID:
		summary = "Replaced the token of Telegram bot @" + id.Username
	case prev != nil:
		summary = fmt.Sprintf("Replaced Telegram bot @%s with @%s (linked chats were removed)", prev.Username, id.Username)
		d["previous_bot_id"], d["previous_username"] = prev.BotID, prev.Username
	}
	p.log.Info("telegram bot configured", "bot", id.Username, "by", s.Email)
	p.audit(r, s, "telegram.bot.set", "telegram_bot", strconv.FormatInt(id.ID, 10), summary, d)
	writeJSON(w, http.StatusOK, bot)
	return nil
}

// validBotToken checks the shape of a BotFather token ("<bot id>:<secret>")
// before it is sent anywhere, so the token cannot alter the API path.
func validBotToken(t string) bool {
	id, secret, ok := strings.Cut(t, ":")
	if !ok || len(t) > 128 || len(secret) < 20 || id == "" {
		return false
	}
	for _, c := range id {
		if c < '0' || c > '9' {
			return false
		}
	}
	for _, c := range secret {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func (p *Portal) deleteTelegramBot(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	if p.telegram != nil {
		if err := p.telegram.FlushSecrets(r.Context()); err != nil {
			return err
		}
	}
	prev, err := p.st.DeleteTelegramBot(r.Context())
	if err != nil {
		return err
	}
	if p.telegram != nil {
		p.telegram.Reload()
	}
	p.log.Info("telegram bot removed", "bot", prev.Username, "by", s.Email)
	p.audit(r, s, "telegram.bot.delete", "telegram_bot", strconv.FormatInt(prev.BotID, 10),
		"Disconnected Telegram bot @"+prev.Username+" (linked chats were removed)", map[string]any{"bot_id": prev.BotID, "username": prev.Username})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// createTelegramLink issues a one-time t.me link that links the chat it is
// opened in to the signed-in admin.
func (p *Portal) createTelegramLink(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	if err := p.needTelegram(); err != nil {
		return err
	}
	bot, err := p.st.GetTelegramBot(r.Context())
	if err != nil {
		return err
	}
	if bot == nil {
		return core.Errf(http.StatusConflict, "telegram_not_configured", "The owner has not connected a Telegram bot yet.")
	}
	code, expires, err := p.st.CreateTelegramLinkCode(r.Context(), s.Email)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"url":        "https://t.me/" + url.PathEscape(bot.Username) + "?start=" + url.QueryEscape(code),
		"expires_at": expires,
	})
	return nil
}

func (p *Portal) deleteTelegramLink(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	chatID, err := strconv.ParseInt(r.PathValue("chat_id"), 10, 64)
	if err != nil {
		return invalidParam("chat_id", "Unknown chat.")
	}
	l, err := p.st.GetTelegramLink(r.Context(), chatID)
	if err != nil {
		return err
	}
	// Admins unlink only their own chats (and must not learn others exist).
	if l == nil || (s.Role != "superadmin" && !strings.EqualFold(l.Email, s.Email)) {
		return core.Errf(http.StatusNotFound, "not_found", "Linked chat not found.")
	}
	if _, err := p.st.UnlinkTelegramChat(r.Context(), chatID); err != nil {
		var ve *store.ValidationError
		if errors.As(err, &ve) && ve.Status == http.StatusNotFound {
			return core.Errf(http.StatusNotFound, "not_found", "Linked chat not found.")
		}
		return err
	}
	if p.telegram != nil {
		p.telegram.ChatUnlinked(chatID, s.Email)
	}
	who := "@" + l.Username
	if l.Username == "" {
		who = strconv.FormatInt(chatID, 10)
	}
	p.audit(r, s, "telegram.unlink", "telegram_chat", strconv.FormatInt(chatID, 10),
		fmt.Sprintf("Unlinked Telegram chat %s from %s", who, l.Email),
		map[string]any{"chat_id": chatID, "email": l.Email, "tg_username": l.Username})
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// pendingSummary is the console's cheap poll for browser notifications.
func (p *Portal) pendingSummary(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	sum, err := p.st.PendingRequestSummary(r.Context())
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, sum)
	return nil
}
