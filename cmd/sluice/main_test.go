package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/anthropic"
	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/openai"
	"github.com/BhavsarDheeraj/sluice/internal/password"
	"github.com/BhavsarDheeraj/sluice/internal/router"
	"github.com/BhavsarDheeraj/sluice/internal/store"
	"github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

func TestRunArgs(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		out     string
		wantErr string
	}{
		{args: []string{"version"}, out: "dev\n"},
		{args: []string{"--version"}, out: "dev\n"},
		{args: []string{"bogus"}, wantErr: "unknown command"},
		{args: []string{"backup"}, wantErr: "usage: sluice backup"},
		{args: []string{"backup", "a", "b"}, wantErr: "usage: sluice backup"},
		{args: []string{"serve", "extra"}, wantErr: "no arguments"},
		{args: []string{"billing-import"}, wantErr: "usage: sluice billing-import"},
		{args: []string{"billing-import", "-account", "a"}, wantErr: "usage: sluice billing-import"},
		{args: []string{"billing-import", "-account", "a", "-org", "o", "extra"}, wantErr: "usage: sluice billing-import"},
		{args: []string{"passwd"}, wantErr: "usage: sluice passwd"},
		{args: []string{"passwd", "-superadmin"}, wantErr: "usage: sluice passwd"},
		{args: []string{"passwd", "-email", " "}, wantErr: "usage: sluice passwd"},
		{args: []string{"passwd", "-email", "a@example.com", "extra"}, wantErr: "usage: sluice passwd"},
		{args: []string{"passwd", "-email", "a@example.com", "-password", "on the command line"}, wantErr: "usage: sluice passwd"},
		{args: []string{"passwd", "a@example.com"}, wantErr: "usage: sluice passwd"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			var out bytes.Buffer
			err := run(tc.args, strings.NewReader(""), &out, &out)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || out.String() != tc.out {
				t.Fatalf("out = %q, err = %v", out.String(), err)
			}
		})
	}
}

func TestPasswdArgs(t *testing.T) {
	for _, tc := range []struct {
		args       []string
		email      string
		superadmin bool
		ok         bool
	}{
		{args: []string{"-email", "a@example.com"}, email: "a@example.com", ok: true},
		{args: []string{"-email", " Boss@Example.com ", "-superadmin"}, email: "boss@example.com", superadmin: true, ok: true},
		{args: []string{"-superadmin", "-email=a@example.com"}, email: "a@example.com", superadmin: true, ok: true},
		{args: []string{"--email", "a@example.com", "--superadmin=false"}, email: "a@example.com", ok: true},
		{args: nil},
		{args: []string{"-superadmin"}},
		{args: []string{"-email", ""}},
		{args: []string{"-email"}},
		{args: []string{"-email", "a@example.com", "b@example.com"}},
		{args: []string{"-email", "a@example.com", "-role", "admin"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			email, superadmin, err := passwdArgs(tc.args)
			if (err == nil) != tc.ok || email != tc.email || superadmin != tc.superadmin {
				t.Fatalf("passwdArgs = %q, %v, %v", email, superadmin, err)
			}
			if err != nil && !strings.Contains(err.Error(), "usage: sluice passwd") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestReadLine(t *testing.T) {
	for _, tc := range []struct {
		name, in, want string
		limit          int
		ok             bool
	}{
		{"one line", "secret-password\n", "secret-password", 64, true},
		{"only the first line", "first-line\nsecond\n", "first-line", 64, true},
		{"no newline", "piped-without-newline", "piped-without-newline", 64, true},
		{"empty", "", "", 64, true},
		{"at the limit", "12345678\n", "12345678", 8, true},
		{"over the limit", "123456789\n", "", 8, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readLine(strings.NewReader(tc.in), tc.limit)
			if (err == nil) != tc.ok || string(got) != tc.want {
				t.Fatalf("readLine = %q, %v", got, err)
			}
		})
	}
	// It stops at the newline, so an interactive terminal is not read further.
	r := strings.NewReader("first\nrest")
	if _, err := readLine(r, 64); err != nil || r.Len() != len("rest") {
		t.Fatalf("readLine read past the newline: %d bytes left, %v", r.Len(), err)
	}
}

// passwd is the way back in from the server shell.
func TestPasswdCommand(t *testing.T) {
	defer func(n int) { password.Iterations = n }(password.Iterations)
	password.Iterations = 1_000
	dir := t.TempDir()
	t.Setenv("SLUICE_DATA_DIR", dir)
	t.Setenv("SLUICE_PROVIDER_ENCRYPTION_KEY", "")
	ctx := context.Background()
	passwd := func(stdin string, args ...string) (stdout, stderr string, err error) {
		var out, errOut bytes.Buffer
		err = run(append([]string{"passwd"}, args...), strings.NewReader(stdin), &out, &errOut)
		return out.String(), errOut.String(), err
	}
	withStore := func(fn func(st *store.Store)) {
		t.Helper()
		st, err := store.Open(dir, "")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		fn(st)
	}
	verify := func(st *store.Store, email, pw string) bool {
		hash, _, _, _ := st.PortalPassword(ctx, email)
		return password.Verify(hash, pw)
	}
	const first, second, third = "the first password", "the second password", "a third password!"

	// A password that is too short or too long, or a user that does not
	// exist, changes nothing.
	for name, tc := range map[string]struct {
		stdin string
		args  []string
		want  string
	}{
		"short":        {"too short\n", []string{"-email", "boss@example.com", "-superadmin"}, "10 to 256"},
		"empty":        {"", []string{"-email", "boss@example.com", "-superadmin"}, "10 to 256"},
		"long":         {strings.Repeat("x", 257) + "\n", []string{"-email", "boss@example.com", "-superadmin"}, "10 to 256"},
		"endless line": {strings.Repeat("x", 1<<16), []string{"-email", "boss@example.com", "-superadmin"}, "too long"},
		"unknown user": {first + "\n", []string{"-email", "ghost@example.com"}, "no portal user ghost@example.com"},
		"bad email":    {first + "\n", []string{"-email", "not-an-email", "-superadmin"}, "valid email"},
	} {
		out, _, err := passwd(tc.stdin, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
			t.Fatalf("%s: out %q, err %v", name, out, err)
		}
	}
	withStore(func(st *store.Store) {
		if users, _ := st.ListPortalUsers(ctx); len(users) != 0 {
			t.Fatalf("refused commands created users: %+v", users)
		}
	})

	// -superadmin creates the owner on an empty gateway. The prompt goes to
	// stderr and the password is never echoed.
	out, errOut, err := passwd(first+"\n", "-email", "Boss@Example.com", "-superadmin")
	if err != nil || out != "password set for boss@example.com (superadmin); their sessions were ended\n" ||
		!strings.Contains(errOut, "New password for boss@example.com") || strings.Contains(out+errOut, first) {
		t.Fatalf("create owner: %q %q %v", out, errOut, err)
	}
	var token string
	withStore(func(st *store.Store) {
		if owner, _ := st.SuperadminEmail(ctx); owner != "boss@example.com" || !verify(st, owner, first) {
			t.Fatalf("owner = %q", owner)
		}
		if _, err := st.AddPortalUser(ctx, "ops@example.com", "admin", ""); err != nil {
			t.Fatal(err)
		}
		token, _, _ = st.CreateSession(ctx, "ops@example.com")
	})

	// Without -superadmin it sets the password of an existing user only, and
	// ends their sessions. A piped password needs no trailing newline.
	out, _, err = passwd(second, "-email", "ops@example.com")
	if err != nil || out != "password set for ops@example.com (admin); their sessions were ended\n" {
		t.Fatalf("set password: %q %v", out, err)
	}
	withStore(func(st *store.Store) {
		if u, _ := st.GetPortalUser(ctx, "ops@example.com"); u.Role != "admin" || !verify(st, u.Email, second) {
			t.Fatalf("ops = %+v", u)
		}
		if sess, _ := st.GetSession(ctx, token); sess != nil {
			t.Fatal("the session survived the new password")
		}
	})

	// -superadmin promotes an existing user and demotes the former owner.
	if out, _, err = passwd(third+"\r\n", "-superadmin", "-email", "ops@example.com"); err != nil ||
		out != "password set for ops@example.com (superadmin); their sessions were ended\n" {
		t.Fatalf("promote: %q %v", out, err)
	}
	withStore(func(st *store.Store) {
		if owner, _ := st.SuperadminEmail(ctx); owner != "ops@example.com" || !verify(st, owner, third) {
			t.Fatalf("owner after promotion = %q", owner)
		}
		if u, _ := st.GetPortalUser(ctx, "boss@example.com"); u.Role != "admin" || !verify(st, u.Email, first) {
			t.Fatalf("former owner = %+v", u)
		}
		// Each change is audited as a CLI action, without the password.
		rows, _, err := st.ListAudit(ctx, store.AuditFilter{})
		if err != nil || len(rows) != 3 {
			t.Fatalf("audit = %+v %v", rows, err)
		}
		for _, r := range rows {
			text := r.Summary + string(r.Details)
			if r.Via != store.ViaCLI || r.Action != "portal_user.password_reset" || r.ActorEmail != "" || strings.Contains(text, "pbkdf2") ||
				strings.Contains(text, first) || strings.Contains(text, second) || strings.Contains(text, third) {
				t.Fatalf("audit row = %+v", r)
			}
		}
		if rows[0].TargetID != "ops@example.com" || !strings.Contains(rows[0].Summary, "the owner") {
			t.Fatalf("newest audit row = %+v", rows[0])
		}
	})
}

func TestBackup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SLUICE_DATA_DIR", dir)
	dest := filepath.Join(t.TempDir(), "copy.sqlite")
	if err := run([]string{"backup", dest}, strings.NewReader(""), os.Stdout, os.Stderr); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(dest)
	if err != nil || !bytes.HasPrefix(b, []byte("SQLite format 3\x00")) {
		t.Fatalf("backup is not a SQLite file: %v", err)
	}
	// Refuses to overwrite.
	if err := run([]string{"backup", dest}, strings.NewReader(""), os.Stdout, os.Stderr); err == nil || !strings.Contains(err.Error(), "exists") {
		t.Fatalf("second backup: %v", err)
	}
}

func TestBillingImportCommand(t *testing.T) {
	dir := t.TempDir()
	fake := testupstream.New()
	t.Cleanup(fake.Close)
	const org, cookie = "11111111-2222-4333-8444-555555555555", "sk-ant-sid-fake-cli-secret"
	fake.SetBillingSession("anthropic", &testupstream.BillingSession{Organization: org, Session: cookie, BalanceUSD: 42.5})
	t.Setenv("SLUICE_DATA_DIR", dir)
	t.Setenv("SLUICE_BILLING_ANTHROPIC_ORIGIN", fake.URL())
	st, err := store.Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	p, name, key := "anthropic", "cli", "sk-test"
	a, err := st.CreateAccount(context.Background(), store.AccountInput{Provider: &p, Name: &name, APIKey: &key})
	st.Close()
	if err != nil {
		t.Fatal(err)
	}
	importWith := func(curl string) (string, error) {
		var out bytes.Buffer
		err := run([]string{"billing-import", "-account", a.ID, "-org", org}, strings.NewReader(curl), &out, &out)
		return out.String(), err
	}
	out, err := importWith("curl '" + fake.URL() + "/settings/billing' -H 'cookie: sessionKey=sk-ant-sid-fake-expired'")
	if err == nil || !strings.Contains(err.Error(), "login_required") || strings.Contains(err.Error(), "sk-ant-sid") || out != "" {
		t.Fatalf("expired session: %q %v", out, err)
	}
	out, err = importWith("curl '" + fake.URL() + "/settings/billing' \\\n  -H 'cookie: sessionKey=" + cookie + "'\n")
	if err != nil || out != "status: connected\navailable_usd: 42.50\n" {
		t.Fatalf("import: %q %v", out, err)
	}
	st, err = store.Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if c, err := st.ConsoleConnection(context.Background(), a.ID); err != nil || c == nil || c.Status != "connected" || !c.HasSession {
		t.Fatalf("connection: %+v %v", c, err)
	}
	// The import is audited as a CLI action, without the session.
	rows, _, err := st.ListAudit(context.Background(), store.AuditFilter{})
	if err != nil || len(rows) != 1 || rows[0].Via != store.ViaCLI || rows[0].Action != "account.console_import" || rows[0].TargetID != a.ID ||
		strings.Contains(string(rows[0].Details)+rows[0].Summary, "sk-ant-sid") {
		t.Fatalf("audit = %+v %v", rows, err)
	}
}

func newHealthSource(t *testing.T) (*healthSource, *testupstream.Server, map[string]string) {
	t.Helper()
	fake := testupstream.New()
	t.Cleanup(fake.Close)
	st, err := store.Open(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ids := map[string]string{}
	for _, p := range []string{"anthropic", "openai"} {
		name, key, base := p+" test", "sk-"+p+"-secret", fake.URL()
		a, err := st.CreateAccount(context.Background(), store.AccountInput{Provider: &p, Name: &name, APIKey: &key, BaseURL: &base})
		if err != nil {
			t.Fatal(err)
		}
		ids[p] = a.ID
	}
	providers := map[string]core.Provider{"anthropic": anthropic.New(fake.Client()), "openai": openai.New(fake.Client())}
	return &healthSource{rt: router.New(st, providers, router.Options{}), st: st, providers: providers}, fake, ids
}

func TestTestAccount(t *testing.T) {
	h, fake, ids := newHealthSource(t)
	for _, tc := range []struct {
		name, provider string
		script         *testupstream.Script
		wantOK         bool
		wantKind       core.ErrorKind
	}{
		{name: "anthropic ok", provider: "anthropic", wantOK: true},
		{name: "openai ok", provider: "openai", wantOK: true},
		{name: "anthropic bad key", provider: "anthropic", script: ptr(testupstream.Error(401, "", nil)), wantKind: core.ErrAuth},
		{name: "openai quota", provider: "openai", script: ptr(testupstream.OpenAIQuota("insufficient_quota")), wantKind: core.ErrExhausted},
		{name: "anthropic mid-stream error", provider: "anthropic", script: ptr(testupstream.MidStreamError("hi")), wantKind: core.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.script != nil {
				fake.Enqueue(tc.provider, *tc.script)
			}
			n := len(fake.Requests(tc.provider))
			ok, latency, err := h.TestAccount(context.Background(), ids[tc.provider])
			if ok != tc.wantOK || latency < 0 {
				t.Fatalf("ok = %v latency = %d err = %v", ok, latency, err)
			}
			if !tc.wantOK {
				var ue *core.UpstreamError
				if !errors.As(err, &ue) || ue.Kind != tc.wantKind {
					t.Fatalf("err = %#v, want kind %v", err, tc.wantKind)
				}
				if strings.Contains(ue.Message, "secret") {
					t.Fatalf("secret leaked: %q", ue.Message)
				}
			}
			reqs := fake.Requests(tc.provider)[n:]
			if len(reqs) != 1 {
				t.Fatalf("%d upstream requests", len(reqs))
			}
			if got := reqs[0].Body["model"]; got != testModels[tc.provider] {
				t.Fatalf("model = %v", got)
			}
		})
	}
	if ok, _, err := h.TestAccount(context.Background(), "nope"); ok || err == nil {
		t.Fatalf("unknown account: ok=%v err=%v", ok, err)
	}
}

func TestHealthMapping(t *testing.T) {
	h, _, ids := newHealthSource(t)
	got := h.Health()
	if len(got) != 2 {
		t.Fatalf("health = %+v", got)
	}
	for _, a := range got {
		if ids[a.Provider] != a.ID || a.Status != "ok" || a.TokensRemaining != -1 || a.RequestsRemaining != -1 {
			t.Errorf("health row = %+v", a)
		}
	}
	h.ResetAccount(ids["openai"]) // must not panic on a healthy account
}

func ptr[T any](v T) *T { return &v }

func TestAvailableModels(t *testing.T) {
	h, _, ids := newHealthSource(t)
	ctx := context.Background()
	// A third account that cannot be reached shows up as an error, not a failure.
	p, name, key, base := "openai", "broken", "sk-x", "http://127.0.0.1:1"
	bad, err := h.st.CreateAccount(ctx, store.AccountInput{Provider: &p, Name: &name, APIKey: &key, BaseURL: &base})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := h.AvailableModels(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, m := range cat.Models {
		got[m.Provider+"/"+m.Model+":"+m.Kind] = m.Accounts
	}
	for _, k := range []string{"anthropic/claude-opus-5-5:chat", "openai/gpt-6.2-sol:chat", "openai/text-embedding-3-small:embedding"} {
		if len(got[k]) != 1 {
			t.Fatalf("%s missing: %v", k, got)
		}
	}
	if got["anthropic/claude-opus-5-5:chat"][0] != ids["anthropic"] {
		t.Fatalf("accounts %v", got)
	}
	for k := range got {
		if strings.Contains(k, "whisper") || strings.Contains(k, "realtime") || strings.Contains(k, "dall-e") {
			t.Fatalf("non-text model listed: %s", k)
		}
	}
	if len(cat.Errors) != 1 || cat.Errors[0].AccountID != bad.ID {
		t.Fatalf("errors %+v", cat.Errors)
	}
	// Cached until refresh.
	first := cat.FetchedAt
	if again, _ := h.AvailableModels(ctx, false); again.FetchedAt != first {
		t.Fatal("cache not used")
	}
	enabled := false
	if _, err := h.st.UpdateAccount(ctx, bad.ID, store.AccountInput{Enabled: &enabled}); err != nil {
		t.Fatal(err)
	}
	if fresh, _ := h.AvailableModels(ctx, true); len(fresh.Errors) != 0 {
		t.Fatalf("disabled account still fetched: %+v", fresh.Errors)
	}
}
