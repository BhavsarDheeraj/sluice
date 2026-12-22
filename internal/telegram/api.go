package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// The small slice of the Bot API the approvals bot uses
// (https://core.telegram.org/bots/api). Every call is a JSON POST to
// {base}/bot{token}/{method}.

// APIError is an answer with "ok": false.
type APIError struct {
	Code        int    // error_code (HTTP status)
	Description string // Telegram's description; never contains the token
	RetryAfter  int    // seconds, on 429
}

func (e *APIError) Error() string {
	return fmt.Sprintf("telegram: %d %s", e.Code, e.Description)
}

// apiCode is the Bot API error code of err, or 0 for transport failures.
func apiCode(err error) int {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return 0
}

// User is a Telegram user or bot.
type User struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Username  string `json:"username"`
}

func (u User) name() string { return strings.TrimSpace(u.FirstName + " " + u.LastName) }

// Chat is where a message lives; the bot only talks in "private" chats.
type Chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

// Message is an incoming or sent message.
type Message struct {
	MessageID int64    `json:"message_id"`
	From      *User    `json:"from"`
	Chat      Chat     `json:"chat"`
	Date      int64    `json:"date"`
	Text      string   `json:"text"`
	ReplyTo   *Message `json:"reply_to_message"`
}

// CallbackQuery is a press on an inline button.
type CallbackQuery struct {
	ID      string   `json:"id"`
	From    User     `json:"from"`
	Message *Message `json:"message"`
	Data    string   `json:"data"`
}

// Update is one getUpdates item (only message and callback_query are asked for).
type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
}

// Button is an inline keyboard button.
type Button struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
}

// Keyboard is an inline keyboard.
type Keyboard struct {
	InlineKeyboard [][]Button `json:"inline_keyboard"`
}

// forceReply asks the client to reply to the message.
type forceReply struct {
	ForceReply  bool   `json:"force_reply"`
	Placeholder string `json:"input_field_placeholder,omitempty"`
}

// maxAnswer bounds a Bot API response body.
const maxAnswer = 4 << 20

type client struct {
	base string
	hc   *http.Client
}

// call POSTs params to method and decodes the result into out (if non-nil).
// Errors never carry the token: transport errors (whose text would include
// the request URL) are rebuilt from their cause.
func (c *client) call(ctx context.Context, token, method string, params, out any) error {
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/bot"+token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("telegram %s: bad request", method)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := c.hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("telegram %s: %s", method, strings.ReplaceAll(err.Error(), token, "[token]"))
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxAnswer))
	if err != nil {
		return fmt.Errorf("telegram %s: read answer: %w", method, err)
	}
	var env struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  *struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return &APIError{Code: res.StatusCode, Description: "unreadable answer"}
	}
	if !env.OK {
		e := &APIError{Code: env.ErrorCode, Description: strings.ReplaceAll(env.Description, token, "[token]")}
		if e.Code == 0 {
			e.Code = res.StatusCode
		}
		if env.Parameters != nil {
			e.RetryAfter = env.Parameters.RetryAfter
		}
		return e
	}
	if out != nil {
		if err := json.Unmarshal(env.Result, out); err != nil {
			return fmt.Errorf("telegram %s: unexpected result", method)
		}
	}
	return nil
}

func (c *client) send(ctx context.Context, token string, chatID int64, text string, markup any) (*Message, error) {
	p := map[string]any{"chat_id": chatID, "text": text, "parse_mode": "HTML", "link_preview_options": map[string]bool{"is_disabled": true}}
	if markup != nil {
		p["reply_markup"] = markup
	}
	var m Message
	if err := c.call(ctx, token, "sendMessage", p, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// edit replaces a message's text and keyboard; a nil keyboard removes it.
// "message is not modified" counts as success.
func (c *client) edit(ctx context.Context, token string, chatID, messageID int64, text string, kb *Keyboard) error {
	p := map[string]any{"chat_id": chatID, "message_id": messageID, "text": text, "parse_mode": "HTML",
		"link_preview_options": map[string]bool{"is_disabled": true}}
	if kb != nil {
		p["reply_markup"] = kb
	}
	err := c.call(ctx, token, "editMessageText", p, nil)
	var ae *APIError
	if errors.As(err, &ae) && strings.Contains(ae.Description, "message is not modified") {
		return nil
	}
	return err
}

func (c *client) answer(ctx context.Context, token, callbackID, text string, alert bool) error {
	p := map[string]any{"callback_query_id": callbackID}
	if text != "" {
		p["text"], p["show_alert"] = text, alert
	}
	return c.call(ctx, token, "answerCallbackQuery", p, nil)
}

func (c *client) remove(ctx context.Context, token string, chatID, messageID int64) error {
	return c.call(ctx, token, "deleteMessage", map[string]any{"chat_id": chatID, "message_id": messageID}, nil)
}
