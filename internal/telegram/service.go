// Package telegram runs the access-request approvals bot. The superadmin
// connects a bot token in the console; admins link their private chats with a
// one-time code; every new request is sent to each linked admin chat with
// Approve / Customize / Reject buttons, and every copy is edited once the
// request is decided anywhere. Keys issued from Telegram are sent back as a
// spoiler that deletes itself after 30 minutes.
//
// Updates arrive by long polling (getUpdates), so the gateway needs no public
// webhook. The loop picks up a new or removed token without a restart.
package telegram

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/portal"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

const (
	// pollTimeout is the getUpdates long-poll wait (seconds).
	pollTimeout = 50
	// clientTimeout must exceed pollTimeout, or every idle poll would fail.
	clientTimeout = 75 * time.Second
	// SecretTTL is how long a message carrying a key's secret stays in the chat.
	SecretTTL = 30 * time.Minute
	// sweepEvery is how often due deletions and missed decisions are handled.
	sweepEvery = 30 * time.Second
	// callTimeout bounds one non-polling Bot API call.
	callTimeout = 15 * time.Second
	// okEvery throttles "last contact" writes while polling succeeds.
	okEvery = time.Minute
	// flushWaitMax is the longest 429 retry_after FlushSecrets waits out, up
	// to flushAttempts tries, while the console request waits.
	flushWaitMax  = 5 * time.Second
	flushAttempts = 3
)

// Service is the bot. Its methods are safe for concurrent use; Run drives it.
type Service struct {
	st     *store.Store
	api    *client
	log    *slog.Logger
	mailer portal.KeyMailer // nil: approvals send no email
	now    func() time.Time
	loc    *time.Location // times in messages are shown in it

	pollTimeout int // seconds
	sweepEvery  time.Duration
	backoffMin  time.Duration
	backoffMax  time.Duration
	secretTTL   time.Duration

	reload chan struct{}
	jobs   chan func(context.Context)

	mu sync.Mutex // serialises update handling and jobs touching the same messages
}

// New builds the bot. base is the Bot API origin (config.TelegramAPIBase);
// hc nil uses a client whose timeout exceeds the long-poll wait.
func New(st *store.Store, base string, hc *http.Client, log *slog.Logger) *Service {
	if hc == nil {
		hc = &http.Client{Timeout: clientTimeout}
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Service{st: st, api: &client{base: base, hc: hc}, log: log, now: time.Now, loc: time.UTC,
		pollTimeout: pollTimeout, sweepEvery: sweepEvery, backoffMin: time.Second, backoffMax: time.Minute, secretTTL: SecretTTL,
		reload: make(chan struct{}, 1), jobs: make(chan func(context.Context), 256)}
}

// SetTimezone sets the zone that times in messages are shown in
// (config.Location; UTC until then). Call it before Run.
func (s *Service) SetTimezone(loc *time.Location) {
	if loc != nil {
		s.loc = loc
	}
}

// SetMailer makes approvals from Telegram email the key too. Call it before Run.
func (s *Service) SetMailer(m portal.KeyMailer) { s.mailer = m }

// ---------- what the portal calls ----------

// CheckToken asks Telegram who a token belongs to (getMe). A refused token
// is a 400 for the console; an unreachable Telegram a 502.
func (s *Service) CheckToken(ctx context.Context, token string) (store.TelegramIdentity, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var me User
	err := s.api.call(ctx, token, "getMe", map[string]any{}, &me)
	switch code := apiCode(err); {
	case err == nil && me.IsBot && me.ID > 0 && me.Username != "":
		return store.TelegramIdentity{ID: me.ID, Username: me.Username, Name: me.name()}, nil
	case err == nil:
		return store.TelegramIdentity{}, invalidToken("Telegram says this token does not belong to a bot.")
	case code == http.StatusUnauthorized || code == http.StatusNotFound:
		return store.TelegramIdentity{}, invalidToken("Telegram rejected this token. Copy it again from @BotFather.")
	default:
		s.log.Warn("telegram: getMe failed", "err", err)
		return store.TelegramIdentity{}, core.Errf(http.StatusBadGateway, "telegram_unavailable", "Could not reach Telegram to check the token. Try again.")
	}
}

func invalidToken(msg string) error {
	e := core.Errf(http.StatusBadRequest, "invalid_request", "%s", msg)
	e.Param = "token"
	return e
}

// Reload makes the polling loop re-read the bot configuration.
func (s *Service) Reload() {
	select {
	case s.reload <- struct{}{}:
	default:
	}
}

// RequestFiled sends a new request to every linked admin chat, in the background.
func (s *Service) RequestFiled(q store.AccessRequest) {
	s.enqueue(func(ctx context.Context) { s.notify(ctx, q.ID) })
}

// RequestDecided edits every Telegram copy of a decided request, in the background.
func (s *Service) RequestDecided(id string) {
	s.enqueue(func(ctx context.Context) { s.finish(ctx, id) })
}

// ChatUnlinked tells a chat it was unlinked from the console, in the background.
func (s *Service) ChatUnlinked(chatID int64, by string) {
	s.enqueue(func(ctx context.Context) {
		s.say(ctx, chatID, fmt.Sprintf("This chat was unlinked from the gateway console by %s. Link it again from Settings → Telegram → <b>Link my Telegram</b>.", h(by)))
	})
}

// FlushSecrets deletes every message still showing a key's secret now, with
// the current token. The console calls it before replacing or removing the
// bot, because a new bot cannot delete the old bot's messages and the
// schedule is wiped with the old bot. A short 429 is waited out. When a
// failure that may pass (Telegram unreachable, rate limiting, 5xx) leaves
// such messages in the chat, it returns a 502 so the console refuses the
// change and nothing is forgotten. A token Telegram rejects, or a message it
// refuses to delete for good, can never be deleted, so neither blocks.
func (s *Service) FlushSecrets(ctx context.Context) error {
	for attempt := 1; ; attempt++ {
		err := s.deleteDue(ctx, math.MaxInt64)
		if err == nil {
			return nil
		}
		if !transient(err) {
			s.log.Warn("telegram: some messages showing a key cannot be deleted", "err", err)
			return nil
		}
		var ae *APIError
		if errors.As(err, &ae) && ae.Code == http.StatusTooManyRequests && ae.RetryAfter > 0 &&
			time.Duration(ae.RetryAfter)*time.Second <= flushWaitMax && attempt < flushAttempts {
			sleep(ctx, time.Duration(ae.RetryAfter)*time.Second)
			if ctx.Err() == nil {
				continue
			}
		}
		return core.Errf(http.StatusBadGateway, "telegram_unavailable",
			"Telegram messages that still show an API key could not be deleted (Telegram is unreachable or busy). Try again in a minute; changing the bot now would leave them in the chat.")
	}
}

// enqueue never blocks: a full queue drops the job (the periodic sweep still
// catches decisions; a dropped notification is logged).
func (s *Service) enqueue(job func(context.Context)) {
	select {
	case s.jobs <- job:
	default:
		s.log.Warn("telegram: job queue full; notification dropped")
	}
}

// ---------- the loops ----------

// Run polls for updates, runs queued jobs and sweeps due deletions until ctx
// ends.
func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); s.work(ctx) }()
	go func() { defer wg.Done(); s.supervise(ctx) }()
	wg.Wait()
}

func (s *Service) work(ctx context.Context) {
	t := time.NewTicker(s.sweepEvery)
	defer t.Stop()
	s.sweep(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-s.jobs:
			s.guard(ctx, job)
		case <-t.C:
			s.sweep(ctx)
		}
	}
}

// guard runs fn under the handling lock and keeps a panic from killing the bot.
func (s *Service) guard(ctx context.Context, fn func(context.Context)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("telegram: handler panic", "panic", fmt.Sprint(r))
		}
	}()
	fn(ctx)
}

// sweep deletes due secret messages, catches up on decisions made while the
// bot was down or a job was dropped, and purges stale bot state.
func (s *Service) sweep(ctx context.Context) {
	s.deleteDue(ctx, s.now().UnixMilli())
	ids, err := s.st.DecidedTelegramRequests(ctx)
	if err != nil && ctx.Err() == nil {
		s.log.Error("telegram: sweep", "err", err)
	}
	for _, id := range ids {
		s.guard(ctx, func(ctx context.Context) { s.finish(ctx, id) })
	}
	if err := s.st.PurgeTelegram(ctx); err != nil && ctx.Err() == nil {
		s.log.Error("telegram: purge", "err", err)
	}
}

// supervise runs one polling loop per configured token and restarts it when
// the configuration changes.
func (s *Service) supervise(ctx context.Context) {
	for {
		token, bot, offset, err := s.st.TelegramToken(ctx)
		if err != nil && ctx.Err() == nil {
			s.log.Error("telegram: read bot configuration", "err", err)
		}
		if token == "" {
			select {
			case <-ctx.Done():
				return
			case <-s.reload:
				continue
			}
		}
		pctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); s.poll(pctx, token, bot, offset) }()
		select {
		case <-ctx.Done():
			cancel()
			<-done
			return
		case <-s.reload:
			cancel()
			<-done
		}
	}
}

// poll long-polls getUpdates for one token until ctx ends. getUpdates fails
// while a webhook is set, so the webhook is removed once first.
func (s *Service) poll(ctx context.Context, token string, bot *store.TelegramBot, offset int64) {
	s.log.Info("telegram: bot polling", "bot", bot.Username)
	failures := 0
	lastOK := time.Time{}
	fail := func(what string, err error) {
		failures++
		msg := describe(what, err)
		s.log.Warn("telegram: "+what+" failed", "err", err, "failures", failures)
		if serr := s.st.SetTelegramStatus(context.WithoutCancel(ctx), bot.BotID, msg); serr != nil {
			s.log.Error("telegram: record status", "err", serr)
		}
		lastOK = time.Time{}
		sleep(ctx, s.delay(failures, err))
	}
	for ctx.Err() == nil {
		cctx, cancel := context.WithTimeout(ctx, callTimeout)
		err := s.api.call(cctx, token, "deleteWebhook", map[string]any{"drop_pending_updates": false}, nil)
		cancel()
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return
		}
		fail("deleteWebhook", err)
	}
	failures = 0
	for ctx.Err() == nil {
		var updates []Update
		err := s.api.call(ctx, token, "getUpdates", map[string]any{"offset": offset, "timeout": s.pollTimeout,
			"allowed_updates": []string{"message", "callback_query"}}, &updates)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			fail("getUpdates", err)
			continue
		}
		if failures > 0 || time.Since(lastOK) >= okEvery {
			if err := s.st.SetTelegramStatus(ctx, bot.BotID, ""); err != nil {
				s.log.Error("telegram: record status", "err", err)
			}
			lastOK = time.Now()
		}
		failures = 0
		for _, u := range updates {
			s.guard(ctx, func(ctx context.Context) { s.handle(ctx, token, bot, u) })
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			if err := s.st.SetTelegramOffset(context.WithoutCancel(ctx), bot.BotID, offset); err != nil {
				s.log.Error("telegram: save offset", "err", err)
			}
		}
	}
}

// delay is the backoff after the n-th consecutive failure: doubling from
// backoffMin up to backoffMax, Telegram's retry_after on 429, and the
// maximum straight away for a revoked token or a competing poller (409).
func (s *Service) delay(n int, err error) time.Duration {
	var ae *APIError
	if errors.As(err, &ae) {
		switch {
		case ae.Code == http.StatusTooManyRequests && ae.RetryAfter > 0:
			return min(time.Duration(ae.RetryAfter)*time.Second, 10*s.backoffMax)
		case ae.Code == http.StatusUnauthorized || ae.Code == http.StatusNotFound:
			return s.backoffMax
		case ae.Code == http.StatusConflict:
			n += 3
		}
	}
	d := s.backoffMin << min(n-1, 16)
	return min(d, s.backoffMax)
}

// describe is the status shown in the console for a polling failure.
func describe(what string, err error) string {
	var ae *APIError
	if errors.As(err, &ae) {
		switch ae.Code {
		case http.StatusUnauthorized, http.StatusNotFound:
			return "Telegram rejected the bot token. Replace it with a fresh one from @BotFather."
		case http.StatusConflict:
			return "Another program is reading this bot's updates (or set a webhook). Stop it, or give the gateway its own bot."
		case http.StatusTooManyRequests:
			return "Telegram is rate limiting the bot; retrying."
		}
		return fmt.Sprintf("%s: %d %s", what, ae.Code, ae.Description)
	}
	return what + ": Telegram is unreachable; retrying."
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// token reads the current bot token for background jobs ("" when none).
func (s *Service) token(ctx context.Context) (string, *store.TelegramBot) {
	token, bot, _, err := s.st.TelegramToken(ctx)
	if err != nil {
		s.log.Error("telegram: read bot configuration", "err", err)
		return "", nil
	}
	return token, bot
}

// say sends a plain HTML message with the current token, logging failures.
func (s *Service) say(ctx context.Context, chatID int64, text string) {
	token, _ := s.token(ctx)
	if token == "" {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	if _, err := s.api.send(cctx, token, chatID, text, nil); err != nil {
		s.log.Warn("telegram: send failed", "chat_id", chatID, "err", err)
	}
}

// deleteDue deletes scheduled messages due by before. A message Telegram
// says is already gone, or can no longer be deleted (older than 48 h), is
// forgotten. Any other failure keeps its row for a later sweep (until
// PurgeTelegram drops it after Telegram's 48-hour window); a failure that hits
// every call with this token (see botWide) also ends the pass. It returns the
// failure that ended the pass, else the last per-message failure, else nil.
func (s *Service) deleteDue(ctx context.Context, before int64) error {
	token, _ := s.token(ctx)
	if token == "" {
		return nil
	}
	const batch = 50
	var failed error
	skip := map[[2]int64]bool{} // rows that failed in this pass
	for {
		limit := len(skip) + batch
		due, err := s.st.DueTelegramDeletions(ctx, before, limit)
		if err != nil {
			if ctx.Err() == nil {
				s.log.Error("telegram: due deletions", "err", err)
			}
			return err
		}
		progress := false
		for _, m := range due {
			key := [2]int64{m.ChatID, m.MessageID}
			if skip[key] {
				continue
			}
			cctx, cancel := context.WithTimeout(ctx, callTimeout)
			err := s.api.remove(cctx, token, m.ChatID, m.MessageID)
			cancel()
			if err != nil && !messageGone(err) {
				s.log.Warn("telegram: delete secret message failed; will retry", "chat_id", m.ChatID, "message_id", m.MessageID, "err", err)
				if botWide(err) {
					return err
				}
				failed = err
				skip[key] = true
				continue
			}
			if err != nil {
				s.log.Info("telegram: secret message already gone", "chat_id", m.ChatID, "message_id", m.MessageID, "err", err)
			}
			if err := s.st.DoneTelegramDeletion(ctx, m.ChatID, m.MessageID); err != nil {
				s.log.Error("telegram: forget deletion", "err", err)
				return err
			}
			progress = true
		}
		if len(due) < limit || !progress {
			return failed
		}
	}
}

// messageGone reports whether a deleteMessage failure is final: the message
// is already gone, or Telegram no longer lets the bot delete it. Everything
// else (rate limiting, server errors, a token being rotated) may pass.
func messageGone(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != http.StatusBadRequest {
		return false
	}
	d := strings.ToLower(ae.Description)
	return strings.Contains(d, "message to delete not found") || strings.Contains(d, "message can't be deleted")
}

// botWide reports whether a failure would hit every call made with the token
// right now: Telegram unreachable, rate limiting (429), its own errors (5xx)
// or a token it rejects (401/404).
func botWide(err error) bool {
	switch c := apiCode(err); {
	case c == 0, c == http.StatusTooManyRequests, c == http.StatusUnauthorized, c == http.StatusNotFound, c >= 500:
		return true
	}
	return false
}

// transient reports whether a failure may pass if tried again shortly.
func transient(err error) bool {
	switch c := apiCode(err); {
	case c == 0, c == http.StatusTooManyRequests, c >= 500:
		return true
	}
	return false
}
