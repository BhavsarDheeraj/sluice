// Command gateway is the OpenAI-compatible LLM gateway.
//
//	gateway [serve]        run the server (default)
//	gateway backup <dest>  write a consistent copy of the database to dest
//	gateway billing-import -account <id> -org <org>
//	                       import a billing session from a "Copy as cURL"
//	                       request read on stdin (verified before it is saved)
//	gateway passwd -email <email> [-superadmin]
//	                       set a portal user's password, read from stdin;
//	                       -superadmin also makes them the owner (recovery)
//	gateway version        print the build version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // SLUICE_TIMEZONE works on hosts without a zone database

	"github.com/BhavsarDheeraj/sluice/internal/anthropic"
	"github.com/BhavsarDheeraj/sluice/internal/api"
	"github.com/BhavsarDheeraj/sluice/internal/billingsession"
	"github.com/BhavsarDheeraj/sluice/internal/config"
	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/creditsync"
	"github.com/BhavsarDheeraj/sluice/internal/mail"
	"github.com/BhavsarDheeraj/sluice/internal/openai"
	"github.com/BhavsarDheeraj/sluice/internal/password"
	"github.com/BhavsarDheeraj/sluice/internal/portal"
	"github.com/BhavsarDheeraj/sluice/internal/router"
	"github.com/BhavsarDheeraj/sluice/internal/store"
	"github.com/BhavsarDheeraj/sluice/internal/telegram"
)

// version is stamped with -ldflags "-X main.version=<sha>".
var version = "dev"

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "sluice:", err)
		os.Exit(1)
	}
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "version", "-version", "--version":
		fmt.Fprintln(stdout, version)
		return nil
	case "backup":
		if len(args) != 1 {
			return errors.New("usage: sluice backup <dest>")
		}
		return backup(args[0])
	case "billing-import":
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		return billingImport(ctx, args, stdin, stdout)
	case "passwd":
		return passwd(context.Background(), args, stdin, stdout, stderr)
	case "serve":
		if len(args) != 0 {
			return fmt.Errorf("serve takes no arguments")
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		return serve(ctx, stderr)
	default:
		return fmt.Errorf("unknown command %q (want serve, backup, billing-import, passwd or version)", cmd)
	}
}

// pruneUsage deletes usage rows older than the retention window shortly after
// start and then daily, until ctx ends.
func pruneUsage(ctx context.Context, st *store.Store, days int, log *slog.Logger) {
	t := time.NewTimer(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		cutoff := time.Now().AddDate(0, 0, -days)
		n, err := st.PruneUsage(ctx, cutoff.UnixMilli())
		if err != nil && ctx.Err() == nil {
			log.Error("usage retention", "err", err)
		} else if n > 0 {
			log.Info("usage retention", "deleted", n, "before", cutoff.Format(time.DateOnly))
		}
		t.Reset(24 * time.Hour)
	}
}

func backup(dest string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if _, err := os.Stat(dest); err == nil {
		return fmt.Errorf("%s already exists", dest)
	}
	st, err := store.Open(cfg.DataDir, cfg.EncryptionKey)
	if err != nil {
		return err
	}
	defer st.Close()
	return st.Backup(context.Background(), dest)
}

// billingImport verifies and stores a billing session for one account, the
// same way the portal's Import billing session does. The request is read
// from stdin so it never appears in the process list or shell history, and
// only the outcome is printed, never the session.
func billingImport(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) error {
	fs := flag.NewFlagSet("billing-import", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	account := fs.String("account", "", "upstream account id")
	org := fs.String("org", "", "billing organization id")
	if err := fs.Parse(args); err != nil || *account == "" || *org == "" || fs.NArg() != 0 {
		return errors.New("usage: sluice billing-import -account <id> -org <org>  (paste the request copied as cURL on stdin)")
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, billingsession.MaxCurlBytes+1))
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DataDir, cfg.EncryptionKey)
	if err != nil {
		return err
	}
	defer st.Close()
	svc := billingsession.New(st, nil, billingsession.Origins{Anthropic: cfg.BillingAnthropicOrigin, OpenAI: cfg.BillingOpenAIOrigin}, 0, nil)
	c, err := svc.Import(ctx, *account, *org, string(raw))
	if err != nil {
		var be *billingsession.Error
		if errors.As(err, &be) {
			return fmt.Errorf("%s: %s", be.Code, billingsession.Message(be.Code))
		}
		return err
	}
	// The CLI has no portal identity: the row says only that it came from
	// the server shell. A failed audit write never undoes the import.
	summary := "Imported a billing session from the server CLI for account " + *account
	if a, err := st.GetAccount(ctx, *account); err == nil {
		summary = fmt.Sprintf("Imported a billing session from the server CLI for %s account %q", a.Provider, a.Name)
	}
	if err := st.RecordAudit(ctx, store.Actor{Via: store.ViaCLI}, "account.console_import", "account", *account, summary,
		portal.ConsoleAuditDetails(c)); err != nil {
		fmt.Fprintf(os.Stderr, "warning: audit log not written: %v\n", err)
	}
	fmt.Fprintf(stdout, "status: %s\n", c.Status)
	if c.Snapshot != nil {
		fmt.Fprintf(stdout, "available_usd: %.2f\n", float64(c.Snapshot.Available(time.Now().UnixMilli()))/1e6)
	}
	return nil
}

// mailSender builds the configured mail transport: an SMTP server, Azure
// Communication Services, or nil when email is off. The SMTP URL and the ACS
// key are secrets, so no error quotes them.
func mailSender(cfg config.Config) (mail.Sender, error) {
	switch cfg.EmailTransport() {
	case mail.TransportSMTP:
		c, err := mail.NewSMTPClient(mail.SMTPOptions{Host: cfg.SMTP.Host, Port: cfg.SMTP.Port, Username: cfg.SMTP.Username,
			Password: cfg.SMTP.Password, ImplicitTLS: cfg.SMTP.ImplicitTLS, From: cfg.EmailFrom})
		if err != nil {
			return nil, fmt.Errorf("SLUICE_SMTP_URL: %w", err)
		}
		return c, nil
	case mail.TransportACS:
		c, err := mail.NewClient(cfg.ACSConnectionString, cfg.EmailFrom, nil)
		if err != nil {
			return nil, fmt.Errorf("SLUICE_ACS_CONNECTION_STRING: %w", err)
		}
		return c, nil
	}
	return nil, nil
}

// maxPasswordLine bounds the line passwd reads: the longest password in
// UTF-8, with room to spare.
const maxPasswordLine = 4 << 10

// passwdArgs parses the passwd flags.
func passwdArgs(args []string) (email string, superadmin bool, err error) {
	fs := flag.NewFlagSet("passwd", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	e := fs.String("email", "", "portal user's email")
	su := fs.Bool("superadmin", false, "make this user the owner")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || strings.TrimSpace(*e) == "" {
		return "", false, errors.New("usage: sluice passwd -email <email> [-superadmin]  (type or pipe the new password on stdin)")
	}
	return strings.ToLower(strings.TrimSpace(*e)), *su, nil
}

// passwd sets a portal user's password from the server shell: the way back
// in when the owner forgot theirs. The password is read from stdin (one
// line), so it never appears in the process list or shell history, and only
// the outcome is printed. With -superadmin the user is created as, or
// promoted to, the single owner; any other owner becomes an admin.
func passwd(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	email, superadmin, err := passwdArgs(args)
	if err != nil {
		return err
	}
	fmt.Fprintf(stderr, "New password for %s (%d to %d characters), then Enter: ", email, password.MinLength, password.MaxLength)
	raw, err := readLine(stdin, maxPasswordLine)
	if err != nil {
		return err
	}
	hash, err := password.Hash(password.ReadLine(raw))
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := store.Open(cfg.DataDir, cfg.EncryptionKey)
	if err != nil {
		return err
	}
	defer st.Close()
	summary := "Set the password of " + email + " from the server CLI"
	if superadmin {
		summary = "Made " + email + " the owner and set their password from the server CLI"
		err = st.RecoverSuperadmin(ctx, email, hash)
	} else {
		err = st.SetPortalPassword(ctx, email, hash, "")
		if ve, ok := errors.AsType[*store.ValidationError](err); ok && ve.Status == http.StatusNotFound {
			return fmt.Errorf("no portal user %s (add -superadmin to create them as the owner)", email)
		}
	}
	if err != nil {
		return err
	}
	// The CLI has no portal identity: the row says only that it came from
	// the server shell. A failed audit write never undoes the change.
	if err := st.RecordAudit(ctx, store.Actor{Via: store.ViaCLI}, "portal_user.password_reset", "portal_user", email, summary,
		map[string]any{"email": email, "superadmin": superadmin}); err != nil {
		fmt.Fprintf(stderr, "warning: audit log not written: %v\n", err)
	}
	u, err := st.GetPortalUser(ctx, email)
	if err != nil || u == nil {
		return fmt.Errorf("read back %s: %v", email, err)
	}
	fmt.Fprintf(stdout, "password set for %s (%s); their sessions were ended\n", u.Email, u.Role)
	return nil
}

// readLine reads stdin up to the first newline, without reading past it, and
// fails when the line is longer than limit.
func readLine(r io.Reader, limit int) ([]byte, error) {
	var line []byte
	buf := make([]byte, 1)
	for len(line) <= limit {
		n, err := r.Read(buf)
		if n == 1 {
			if buf[0] == '\n' {
				return line, nil
			}
			line = append(line, buf[0])
		}
		if err == io.EOF {
			return line, nil
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, errors.New("the password line is too long")
}

// serve runs the gateway until ctx is cancelled (SIGINT/SIGTERM), then drains.
func serve(ctx context.Context, logOut io.Writer) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(logOut, &slog.HandlerOptions{Level: cfg.LogLevel}))
	slog.SetDefault(log)

	st, err := store.Open(cfg.DataDir, cfg.EncryptionKey)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	for _, env := range []struct {
		provider, baseURL string
		keys              []string
	}{
		{"anthropic", cfg.AnthropicBaseURL, cfg.AnthropicAPIKeys},
		{"openai", cfg.OpenAIBaseURL, cfg.OpenAIAPIKeys},
	} {
		if err := st.SyncEnvAccounts(ctx, env.provider, env.baseURL, env.keys); err != nil {
			return fmt.Errorf("sync %s env accounts: %w", env.provider, err)
		}
	}
	providers := map[string]core.Provider{
		"anthropic": anthropic.New(nil),
		"openai":    openai.New(nil),
	}
	rt := router.New(st, providers, router.Options{MaxAttempts: cfg.MaxAttempts, FirstByteTimeout: cfg.FirstByteTimeout, Log: log})
	apiSrv := api.New(cfg, st, rt, log)
	apiSrv.Version = version

	mux := http.NewServeMux()
	apiSrv.Register(mux)
	credit := creditsync.New(st, nil, log)
	pt := portal.New(cfg, st, &healthSource{rt: rt, st: st, providers: providers, timeout: cfg.FirstByteTimeout}, log)
	pt.SetCreditSyncer(credit)
	sessions := billingsession.New(st, nil, billingsession.Origins{Anthropic: cfg.BillingAnthropicOrigin, OpenAI: cfg.BillingOpenAIOrigin},
		cfg.CreditSyncInterval, log)
	pt.SetBillingSessions(sessions)
	bot := telegram.New(st, cfg.TelegramAPIBase, nil, log)
	bot.SetTimezone(cfg.Location)
	pt.SetTelegramBot(bot)
	var mailer *mail.Notifier
	mc, err := mailSender(cfg)
	if err != nil {
		return err
	}
	if mc != nil {
		// The owner is a stored role, so it is looked up for every email.
		owner := func() string {
			email, err := st.SuperadminEmail(context.Background())
			if err != nil {
				log.Warn("mail: look up the owner", "err", err)
			}
			return email
		}
		mailer = mail.NewNotifier(st, mc, owner, cfg.PublicURL, log)
		mailer.SetTimezone(cfg.Location)
		pt.SetMailer(mailer)
		bot.SetMailer(mailer)
	}
	pt.Register(mux)

	ln, err := net.Listen("tcp", cfg.Addr())
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	log.Info("gateway listening", "addr", ln.Addr().String(), "version", version,
		"anthropic_env_keys", len(cfg.AnthropicAPIKeys), "openai_env_keys", len(cfg.OpenAIAPIKeys),
		"credit_sync_interval", cfg.CreditSyncInterval.String(), "email_from", cfg.EmailFrom)
	log.Info("approval notifications", "email_transport", cfg.EmailTransport(), "timezone", cfg.Timezone)

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	// The credit syncer stops (and finishes its writes) before the store closes.
	syncCtx, stopSync := context.WithCancel(ctx)
	syncDone := make(chan struct{})
	defer func() { stopSync(); <-syncDone }()
	if cfg.CreditSyncInterval > 0 {
		go func() { credit.Run(syncCtx, cfg.CreditSyncInterval); close(syncDone) }()
	} else {
		close(syncDone)
	}
	// Billing-session reads stop (and save rotated cookies) before the store closes.
	sessionsDone := make(chan struct{})
	defer func() { stopSync(); <-sessionsDone }()
	go func() { defer close(sessionsDone); sessions.Run(syncCtx) }()
	// The Telegram bot (idle until a token is configured) stops before the store closes.
	botDone := make(chan struct{})
	defer func() { stopSync(); <-botDone }()
	go func() { defer close(botDone); bot.Run(syncCtx) }()
	// Queued approval emails get a last try before the store closes.
	mailDone := make(chan struct{})
	defer func() { stopSync(); <-mailDone }()
	go func() { defer close(mailDone); mailer.Run(syncCtx) }()
	pruneDone := make(chan struct{})
	defer func() { stopSync(); <-pruneDone }() // runs before the store closes
	go func() { defer close(pruneDone); pruneUsage(syncCtx, st, cfg.UsageRetentionDays, log) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}

	log.Info("shutting down")
	// api.Shutdown makes new /v1 requests fail fast, waits up to 25 s for
	// in-flight streams, then cancels them; http.Server.Shutdown then closes
	// the listener and idle connections and waits for handlers to return.
	done := make(chan struct{})
	go func() { apiSrv.Shutdown(); close(done) }()
	sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = srv.Shutdown(sctx)
	<-done
	if err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	log.Info("stopped")
	return nil
}
