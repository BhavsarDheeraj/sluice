package store

import (
	"context"
	"database/sql"
	"time"
)

// ---------- Telegram approvals bot ----------
//
// The superadmin connects one bot (token encrypted, bound to "telegram:bot");
// admins link their private chats with a one-time code; every request
// notification the bot sends is remembered so all copies can be edited once
// the request is decided; and messages that show a key's secret are deleted
// on a schedule that survives restarts.

// telegramDDL holds the bot configuration (one row), linked admin chats,
// one-time link codes (hashed), sent request notifications, per-chat
// approval drafts, pending ForceReply prompts and scheduled deletions of the
// messages that carry a key's secret.
const telegramDDL = `
CREATE TABLE IF NOT EXISTS telegram_bot (id INTEGER PRIMARY KEY CHECK(id = 1), bot_id INTEGER NOT NULL, username TEXT NOT NULL,
  name TEXT NOT NULL DEFAULT '', token_encrypted TEXT NOT NULL, update_offset INTEGER NOT NULL DEFAULT 0,
  configured_by TEXT NOT NULL DEFAULT '', configured_at INTEGER NOT NULL, last_ok_at INTEGER,
  last_error TEXT NOT NULL DEFAULT '', last_error_at INTEGER);
CREATE TABLE IF NOT EXISTS telegram_links (chat_id INTEGER PRIMARY KEY, email TEXT NOT NULL COLLATE NOCASE,
  tg_username TEXT NOT NULL DEFAULT '', tg_name TEXT NOT NULL DEFAULT '', linked_at INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS telegram_links_email ON telegram_links(email);
CREATE TABLE IF NOT EXISTS telegram_link_codes (code_hash TEXT PRIMARY KEY, email TEXT NOT NULL COLLATE NOCASE,
  expires_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS telegram_messages (request_id TEXT NOT NULL REFERENCES access_requests(id), chat_id INTEGER NOT NULL,
  message_id INTEGER NOT NULL, created_at INTEGER NOT NULL, PRIMARY KEY(request_id, chat_id, message_id));
CREATE TABLE IF NOT EXISTS telegram_drafts (request_id TEXT NOT NULL REFERENCES access_requests(id), chat_id INTEGER NOT NULL,
  draft TEXT NOT NULL, updated_at INTEGER NOT NULL, PRIMARY KEY(request_id, chat_id));
CREATE TABLE IF NOT EXISTS telegram_prompts (chat_id INTEGER NOT NULL, message_id INTEGER NOT NULL,
  request_id TEXT NOT NULL REFERENCES access_requests(id), kind TEXT NOT NULL CHECK(kind IN ('reject','budget','rpm')),
  created_at INTEGER NOT NULL, PRIMARY KEY(chat_id, message_id));
CREATE TABLE IF NOT EXISTS telegram_deletions (chat_id INTEGER NOT NULL, message_id INTEGER NOT NULL, delete_at INTEGER NOT NULL,
  PRIMARY KEY(chat_id, message_id));
CREATE INDEX IF NOT EXISTS telegram_deletions_due ON telegram_deletions(delete_at);`

const (
	// TelegramLinkCodeTTL is how long a "Link my Telegram" code works.
	TelegramLinkCodeTTL = 10 * time.Minute
	// telegramPromptTTL is how long a ForceReply prompt waits for its answer.
	telegramPromptTTL = 24 * time.Hour
	// telegramDraftTTL is how long an untouched approval draft is kept.
	telegramDraftTTL = 7 * 24 * time.Hour
)

// TelegramBot is the connected bot, without its token.
type TelegramBot struct {
	BotID        int64  `json:"bot_id"`
	Username     string `json:"username"`
	Name         string `json:"name"`
	ConfiguredBy string `json:"configured_by"`
	ConfiguredAt int64  `json:"configured_at"`
	LastOKAt     *int64 `json:"last_ok_at"` // last successful getUpdates
	LastError    string `json:"last_error"`
	LastErrorAt  *int64 `json:"last_error_at"`
}

// TelegramIdentity is what getMe says about a bot token.
type TelegramIdentity struct {
	ID       int64
	Username string
	Name     string
}

// TelegramLink is a private chat linked to a portal user. Role and Active
// are the portal user's current values ("" and false when the row is gone).
type TelegramLink struct {
	ChatID   int64  `json:"chat_id"`
	Email    string `json:"email"`
	Username string `json:"tg_username"`
	Name     string `json:"tg_name"`
	LinkedAt int64  `json:"linked_at"`
	Role     string `json:"role"`
	Active   bool   `json:"active"`
}

// IsAdmin reports whether the linked portal user may still decide requests.
func (l TelegramLink) IsAdmin() bool {
	return l.Active && (l.Role == "admin" || l.Role == "superadmin")
}

// TelegramMessage is one bot message: a request notification, a prompt, or a
// secret message waiting to be deleted.
type TelegramMessage struct {
	RequestID string
	ChatID    int64
	MessageID int64
}

// TelegramPrompt is a ForceReply question waiting for an admin's answer.
type TelegramPrompt struct {
	ChatID    int64
	MessageID int64
	RequestID string
	Kind      string // reject, budget or rpm
	CreatedAt int64
}

const telegramBotCols = "bot_id, username, name, configured_by, configured_at, last_ok_at, last_error, last_error_at"

func scanTelegramBot(r scanner) (TelegramBot, error) {
	var b TelegramBot
	var ok, errAt sql.Null[int64]
	err := r.Scan(&b.BotID, &b.Username, &b.Name, &b.ConfiguredBy, &b.ConfiguredAt, &ok, &b.LastError, &errAt)
	b.LastOKAt, b.LastErrorAt = ptrOf(ok), ptrOf(errAt)
	return b, err
}

// GetTelegramBot returns the connected bot, or nil when none is configured.
func (s *Store) GetTelegramBot(ctx context.Context) (*TelegramBot, error) {
	b, err := scanTelegramBot(s.db.QueryRowContext(ctx, "SELECT "+telegramBotCols+" FROM telegram_bot WHERE id = 1"))
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &b, nil
}

// TelegramToken returns the bot token, the bot and the stored update offset;
// token is "" when no bot is configured.
func (s *Store) TelegramToken(ctx context.Context) (token string, bot *TelegramBot, offset int64, err error) {
	var enc string
	row := s.db.QueryRowContext(ctx, "SELECT token_encrypted, update_offset, "+telegramBotCols+" FROM telegram_bot WHERE id = 1")
	var b TelegramBot
	var ok, errAt sql.Null[int64]
	err = row.Scan(&enc, &offset, &b.BotID, &b.Username, &b.Name, &b.ConfiguredBy, &b.ConfiguredAt, &ok, &b.LastError, &errAt)
	if isNoRows(err) {
		return "", nil, 0, nil
	}
	if err != nil {
		return "", nil, 0, err
	}
	b.LastOKAt, b.LastErrorAt = ptrOf(ok), ptrOf(errAt)
	if token, err = decryptBound(s.aead, enc, "telegram:bot"); err != nil {
		return "", nil, 0, err
	}
	return token, &b, offset, nil
}

// wipeTelegram forgets everything tied to a bot: links, codes, sent
// messages, drafts, prompts and pending deletions (chat and message ids
// belong to one bot).
func wipeTelegram(ctx context.Context, tx *sql.Tx) error {
	for _, t := range []string{"telegram_links", "telegram_link_codes", "telegram_messages", "telegram_drafts", "telegram_prompts", "telegram_deletions"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+t); err != nil {
			return err
		}
	}
	return nil
}

// SetTelegramBot saves a bot token checked with getMe and returns the bot it
// replaced (nil if none). A different bot starts over: links and everything
// else tied to the old bot are dropped. The same bot with a new token keeps
// them.
func (s *Store) SetTelegramBot(ctx context.Context, token string, id TelegramIdentity, by string) (*TelegramBot, error) {
	if id.ID <= 0 || id.Username == "" {
		return nil, invalid("token", "Telegram did not identify this bot.")
	}
	var prev *TelegramBot
	err := s.tx(ctx, func(tx *sql.Tx) error {
		b, err := scanTelegramBot(tx.QueryRowContext(ctx, "SELECT "+telegramBotCols+" FROM telegram_bot WHERE id = 1"))
		switch {
		case err == nil:
			prev = &b
		case !isNoRows(err):
			return err
		}
		offset := int64(0)
		if prev == nil || prev.BotID != id.ID {
			if err := wipeTelegram(ctx, tx); err != nil {
				return err
			}
		} else if err := tx.QueryRowContext(ctx, "SELECT update_offset FROM telegram_bot WHERE id = 1").Scan(&offset); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO telegram_bot (id, bot_id, username, name, token_encrypted, update_offset,
			configured_by, configured_at) VALUES (1, ?, ?, ?, ?, ?, ?, ?)`, id.ID, clip(id.Username, 64), clip(id.Name, 128),
			encryptBound(s.aead, token, "telegram:bot"), offset, normEmail(by), s.ms())
		return err
	})
	return prev, err
}

// DeleteTelegramBot removes the bot and everything tied to it, returning the
// removed bot (404 when none was configured).
func (s *Store) DeleteTelegramBot(ctx context.Context) (TelegramBot, error) {
	var prev TelegramBot
	err := s.tx(ctx, func(tx *sql.Tx) error {
		b, err := scanTelegramBot(tx.QueryRowContext(ctx, "SELECT "+telegramBotCols+" FROM telegram_bot WHERE id = 1"))
		if isNoRows(err) {
			return notFound("Telegram bot")
		}
		if err != nil {
			return err
		}
		prev = b
		if _, err := tx.ExecContext(ctx, "DELETE FROM telegram_bot"); err != nil {
			return err
		}
		return wipeTelegram(ctx, tx)
	})
	return prev, err
}

// SetTelegramOffset stores the next getUpdates offset for botID (ignored if
// the bot was replaced meanwhile).
func (s *Store) SetTelegramOffset(ctx context.Context, botID, offset int64) error {
	_, err := s.db.ExecContext(ctx, "UPDATE telegram_bot SET update_offset = ? WHERE bot_id = ? AND update_offset < ?", offset, botID, offset)
	return err
}

// SetTelegramStatus records a successful poll (errMsg "") or the latest
// polling error for botID. The message must not contain the token.
func (s *Store) SetTelegramStatus(ctx context.Context, botID int64, errMsg string) error {
	var err error
	if errMsg == "" {
		_, err = s.db.ExecContext(ctx, "UPDATE telegram_bot SET last_ok_at = ?, last_error = '' WHERE bot_id = ?", s.ms(), botID)
	} else {
		_, err = s.db.ExecContext(ctx, "UPDATE telegram_bot SET last_error = ?, last_error_at = ? WHERE bot_id = ?", clip(errMsg, 300), s.ms(), botID)
	}
	return err
}

// CreateTelegramLinkCode issues a one-time code that links the chat it is
// sent from to email. Only its hash is stored; it works once, for
// TelegramLinkCodeTTL, and replaces the user's earlier code.
func (s *Store) CreateTelegramLinkCode(ctx context.Context, email string) (code string, expiresAt int64, err error) {
	code, email = randToken(18), normEmail(email)
	now := s.ms()
	expiresAt = now + TelegramLinkCodeTTL.Milliseconds()
	err = s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM telegram_link_codes WHERE expires_at <= ? OR email = ?", now, email); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO telegram_link_codes (code_hash, email, expires_at) VALUES (?, ?, ?)", hashHex(code), email, expiresAt)
		return err
	})
	if err != nil {
		return "", 0, err
	}
	return code, expiresAt, nil
}

// TakeTelegramLinkCode consumes a link code; ok is false when it is unknown,
// expired or already used.
func (s *Store) TakeTelegramLinkCode(ctx context.Context, code string) (email string, ok bool, err error) {
	if code == "" || len(code) > 64 {
		return "", false, nil
	}
	err = s.db.QueryRowContext(ctx, "DELETE FROM telegram_link_codes WHERE code_hash = ? AND expires_at > ? RETURNING email",
		hashHex(code), s.ms()).Scan(&email)
	if isNoRows(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return email, true, nil
}

const telegramLinkCols = `l.chat_id, l.email, l.tg_username, l.tg_name, l.linked_at, COALESCE(u.role, ''), COALESCE(u.active, 0)`
const telegramLinkFrom = ` FROM telegram_links l LEFT JOIN portal_users u ON u.email = l.email`

func scanTelegramLink(r scanner) (TelegramLink, error) {
	var l TelegramLink
	err := r.Scan(&l.ChatID, &l.Email, &l.Username, &l.Name, &l.LinkedAt, &l.Role, &l.Active)
	return l, err
}

// LinkTelegramChat links a private chat to email, replacing an earlier link
// of the same chat.
func (s *Store) LinkTelegramChat(ctx context.Context, chatID int64, email, username, name string) (TelegramLink, error) {
	if chatID <= 0 {
		return TelegramLink{}, invalid("chat_id", "Only private chats can be linked.")
	}
	if _, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO telegram_links (chat_id, email, tg_username, tg_name, linked_at)
		VALUES (?, ?, ?, ?, ?)`, chatID, normEmail(email), clip(username, 64), clip(name, 128), s.ms()); err != nil {
		return TelegramLink{}, err
	}
	l, err := s.GetTelegramLink(ctx, chatID)
	if err != nil || l == nil {
		return TelegramLink{}, err
	}
	return *l, nil
}

// GetTelegramLink returns the link of chatID, or nil when it is not linked.
func (s *Store) GetTelegramLink(ctx context.Context, chatID int64) (*TelegramLink, error) {
	l, err := scanTelegramLink(s.db.QueryRowContext(ctx, "SELECT "+telegramLinkCols+telegramLinkFrom+" WHERE l.chat_id = ?", chatID))
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// ListTelegramLinks lists every linked chat, by email.
func (s *Store) ListTelegramLinks(ctx context.Context) ([]TelegramLink, error) {
	return queryAll(ctx, s.db, scanTelegramLink, "SELECT "+telegramLinkCols+telegramLinkFrom+" ORDER BY l.email, l.linked_at")
}

// TelegramAdminChats lists the linked chats whose portal user is an active
// admin or the superadmin: the chats request notifications go to.
func (s *Store) TelegramAdminChats(ctx context.Context) ([]TelegramLink, error) {
	return queryAll(ctx, s.db, scanTelegramLink, "SELECT "+telegramLinkCols+telegramLinkFrom+
		" WHERE u.active = 1 AND u.role IN ('admin', 'superadmin') ORDER BY l.chat_id")
}

// UnlinkTelegramChat removes a chat's link and its drafts and prompts.
func (s *Store) UnlinkTelegramChat(ctx context.Context, chatID int64) (TelegramLink, error) {
	l, err := s.GetTelegramLink(ctx, chatID)
	if err != nil {
		return TelegramLink{}, err
	}
	if l == nil {
		return TelegramLink{}, notFound("Linked chat")
	}
	err = s.tx(ctx, func(tx *sql.Tx) error {
		for _, t := range []string{"telegram_links", "telegram_drafts", "telegram_prompts"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+t+" WHERE chat_id = ?", chatID); err != nil {
				return err
			}
		}
		return nil
	})
	return *l, err
}

// AddTelegramMessage remembers a notification sent for a request, so it can
// be edited when the request is decided.
func (s *Store) AddTelegramMessage(ctx context.Context, requestID string, chatID, messageID int64) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO telegram_messages (request_id, chat_id, message_id, created_at)
		VALUES (?, ?, ?, ?)`, requestID, chatID, messageID, s.ms())
	return err
}

// TelegramMessages lists the notifications sent for a request.
func (s *Store) TelegramMessages(ctx context.Context, requestID string) ([]TelegramMessage, error) {
	return queryAll(ctx, s.db, func(r scanner) (TelegramMessage, error) {
		var m TelegramMessage
		return m, r.Scan(&m.RequestID, &m.ChatID, &m.MessageID)
	}, "SELECT request_id, chat_id, message_id FROM telegram_messages WHERE request_id = ? ORDER BY chat_id, message_id", requestID)
}

// TelegramMessageSent reports whether a notification for requestID is
// remembered for message messageID in chatID.
func (s *Store) TelegramMessageSent(ctx context.Context, requestID string, chatID, messageID int64) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM telegram_messages WHERE request_id = ? AND chat_id = ? AND message_id = ?",
		requestID, chatID, messageID).Scan(&n)
	return n > 0, err
}

// DecidedTelegramRequests lists requests that are no longer pending but still
// have notifications to update (a decision the bot has not caught up on).
func (s *Store) DecidedTelegramRequests(ctx context.Context) ([]string, error) {
	return queryAll(ctx, s.db, func(r scanner) (string, error) {
		var id string
		return id, r.Scan(&id)
	}, `SELECT DISTINCT m.request_id FROM telegram_messages m JOIN access_requests r ON r.id = m.request_id
		WHERE r.status <> 'pending' ORDER BY m.request_id LIMIT 100`)
}

// ForgetTelegramRequest drops a decided request's notifications, drafts and
// prompts, returning the prompts (so their messages can be deleted).
func (s *Store) ForgetTelegramRequest(ctx context.Context, requestID string) ([]TelegramMessage, error) {
	var prompts []TelegramMessage
	err := s.tx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "DELETE FROM telegram_prompts WHERE request_id = ? RETURNING chat_id, message_id", requestID)
		if err != nil {
			return err
		}
		for rows.Next() {
			m := TelegramMessage{RequestID: requestID}
			if err := rows.Scan(&m.ChatID, &m.MessageID); err != nil {
				rows.Close()
				return err
			}
			prompts = append(prompts, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, t := range []string{"telegram_messages", "telegram_drafts"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+t+" WHERE request_id = ?", requestID); err != nil {
				return err
			}
		}
		return nil
	})
	return prompts, err
}

// TelegramDraft returns the approval draft an admin is building for a
// request in a chat ("" when there is none). The bot owns its format.
func (s *Store) TelegramDraft(ctx context.Context, requestID string, chatID int64) (string, error) {
	var d string
	err := s.db.QueryRowContext(ctx, "SELECT draft FROM telegram_drafts WHERE request_id = ? AND chat_id = ?", requestID, chatID).Scan(&d)
	if isNoRows(err) {
		return "", nil
	}
	return d, err
}

// PutTelegramDraft saves an approval draft (at most 16 KiB).
func (s *Store) PutTelegramDraft(ctx context.Context, requestID string, chatID int64, draft string) error {
	if len(draft) > 16<<10 {
		return invalid("draft", "Draft too large.")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO telegram_drafts (request_id, chat_id, draft, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(request_id, chat_id) DO UPDATE SET draft = excluded.draft, updated_at = excluded.updated_at`,
		requestID, chatID, draft, s.ms())
	return err
}

// AddTelegramPrompt remembers a ForceReply question sent to a chat.
func (s *Store) AddTelegramPrompt(ctx context.Context, chatID, messageID int64, requestID, kind string) error {
	if kind != "reject" && kind != "budget" && kind != "rpm" {
		return invalid("kind", "Unknown prompt.")
	}
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO telegram_prompts (chat_id, message_id, request_id, kind, created_at)
		VALUES (?, ?, ?, ?, ?)`, chatID, messageID, requestID, kind, s.ms())
	return err
}

// TakeTelegramPrompt consumes the prompt a chat message answers: the one it
// replies to, or (replyTo 0) the chat's latest prompt. nil when there is none
// or it is older than a day.
func (s *Store) TakeTelegramPrompt(ctx context.Context, chatID, replyTo int64) (*TelegramPrompt, error) {
	since := s.ms() - telegramPromptTTL.Milliseconds()
	if replyTo == 0 {
		return s.takeTelegramPrompt(ctx, `DELETE FROM telegram_prompts WHERE rowid = (SELECT rowid FROM telegram_prompts
			WHERE chat_id = ? AND created_at > ? ORDER BY created_at DESC, message_id DESC LIMIT 1)`, chatID, since)
	}
	return s.takeTelegramPrompt(ctx, "DELETE FROM telegram_prompts WHERE chat_id = ? AND message_id = ? AND created_at > ?",
		chatID, replyTo, since)
}

// TakeTelegramRequestPrompt consumes the chat's latest prompt for the
// request whose notification is messageID (an answer sent as a reply to the
// request rather than to the question). nil when messageID is not a request
// notification in the chat, or that request has no open prompt there.
func (s *Store) TakeTelegramRequestPrompt(ctx context.Context, chatID, messageID int64) (*TelegramPrompt, error) {
	return s.takeTelegramPrompt(ctx, `DELETE FROM telegram_prompts WHERE rowid = (SELECT p.rowid FROM telegram_prompts p
		JOIN telegram_messages m ON m.request_id = p.request_id AND m.chat_id = p.chat_id
		WHERE p.chat_id = ? AND m.message_id = ? AND p.created_at > ? ORDER BY p.created_at DESC, p.message_id DESC LIMIT 1)`,
		chatID, messageID, s.ms()-telegramPromptTTL.Milliseconds())
}

// takeTelegramPrompt runs a DELETE on telegram_prompts and returns the row it
// removed, or nil.
func (s *Store) takeTelegramPrompt(ctx context.Context, del string, args ...any) (*TelegramPrompt, error) {
	var p TelegramPrompt
	err := s.db.QueryRowContext(ctx, del+" RETURNING chat_id, message_id, request_id, kind, created_at", args...).
		Scan(&p.ChatID, &p.MessageID, &p.RequestID, &p.Kind, &p.CreatedAt)
	if isNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// DropTelegramPrompts forgets a chat's open prompts for a request (the admin
// moved on, e.g. pressed Back) and returns them so they can be deleted.
func (s *Store) DropTelegramPrompts(ctx context.Context, chatID int64, requestID string) ([]TelegramMessage, error) {
	return queryAll(ctx, s.db, func(r scanner) (TelegramMessage, error) {
		m := TelegramMessage{RequestID: requestID}
		return m, r.Scan(&m.ChatID, &m.MessageID)
	}, "DELETE FROM telegram_prompts WHERE chat_id = ? AND request_id = ? RETURNING chat_id, message_id", chatID, requestID)
}

// ScheduleTelegramDeletion records that a bot message must be deleted at at
// (ms epoch). Telegram lets bots delete their messages for 48 hours.
func (s *Store) ScheduleTelegramDeletion(ctx context.Context, chatID, messageID, at int64) error {
	_, err := s.db.ExecContext(ctx, "INSERT OR REPLACE INTO telegram_deletions (chat_id, message_id, delete_at) VALUES (?, ?, ?)",
		chatID, messageID, at)
	return err
}

// DueTelegramDeletions lists scheduled deletions due by before (ms epoch),
// oldest first.
func (s *Store) DueTelegramDeletions(ctx context.Context, before int64, limit int) ([]TelegramMessage, error) {
	return queryAll(ctx, s.db, func(r scanner) (TelegramMessage, error) {
		var m TelegramMessage
		return m, r.Scan(&m.ChatID, &m.MessageID)
	}, "SELECT chat_id, message_id FROM telegram_deletions WHERE delete_at <= ? ORDER BY delete_at, chat_id, message_id LIMIT ?", before, limit)
}

// DoneTelegramDeletion forgets a scheduled deletion (done, or no longer possible).
func (s *Store) DoneTelegramDeletion(ctx context.Context, chatID, messageID int64) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM telegram_deletions WHERE chat_id = ? AND message_id = ?", chatID, messageID)
	return err
}

// PurgeTelegram drops expired link codes, unanswered prompts older than a
// day, drafts untouched for a week, and deletions past Telegram's 48-hour
// window (they can no longer succeed).
func (s *Store) PurgeTelegram(ctx context.Context) error {
	now := s.ms()
	for _, q := range []struct {
		sql string
		arg int64
	}{
		{"DELETE FROM telegram_link_codes WHERE expires_at <= ?", now},
		{"DELETE FROM telegram_prompts WHERE created_at <= ?", now - telegramPromptTTL.Milliseconds()},
		{"DELETE FROM telegram_drafts WHERE updated_at <= ?", now - telegramDraftTTL.Milliseconds()},
		{"DELETE FROM telegram_deletions WHERE delete_at <= ?", now - (48 * time.Hour).Milliseconds()},
	} {
		if _, err := s.db.ExecContext(ctx, q.sql, q.arg); err != nil {
			return err
		}
	}
	return nil
}

// ---------- requests seen by the bot and the console's notifier ----------

// GetAccessRequest returns one request (404 when unknown).
func (s *Store) GetAccessRequest(ctx context.Context, id string) (AccessRequest, error) {
	return s.getRequest(ctx, id)
}

// ListPendingRequests lists pending requests, oldest first.
func (s *Store) ListPendingRequests(ctx context.Context, limit int) ([]AccessRequest, error) {
	return queryAll(ctx, s.db, scanRequest, "SELECT "+requestCols+" FROM access_requests WHERE status = 'pending' ORDER BY created_at, rowid LIMIT ?", limit)
}

// PendingSummary is the console's cheap poll for new requests.
type PendingSummary struct {
	Count  int            `json:"count"`
	Newest *AccessRequest `json:"newest"` // nil when nothing is pending
}

// PendingRequestSummary counts pending requests and returns the newest.
func (s *Store) PendingRequestSummary(ctx context.Context) (PendingSummary, error) {
	var out PendingSummary
	if err := s.rdb.QueryRowContext(ctx, "SELECT COUNT(*) FROM access_requests WHERE status = 'pending'").Scan(&out.Count); err != nil {
		return out, err
	}
	if out.Count == 0 {
		return out, nil
	}
	q, err := scanRequest(s.rdb.QueryRowContext(ctx, "SELECT "+requestCols+
		" FROM access_requests WHERE status = 'pending' ORDER BY created_at DESC, rowid DESC LIMIT 1"))
	if isNoRows(err) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	out.Newest = &q
	return out, nil
}
