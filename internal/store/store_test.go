package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestApps(t *testing.T) {
	s := newStore(t)
	tests := []struct {
		name   string
		in     AppInput
		status int
	}{
		{"minimal", AppInput{Name: p("A")}, 0},
		{"no name", AppInput{}, 400},
		{"blank name", AppInput{Name: p("  ")}, 400},
		{"long name", AppInput{Name: p(strings.Repeat("x", 121))}, 400},
		{"control chars", AppInput{Name: p("a\x00b")}, 400},
		{"unknown default", AppInput{Name: p("A"), DefaultModel: p("nope")}, 400},
		{"embedding default", AppInput{Name: p("A"), DefaultModel: p("embed")}, 400},
		{"slash alias unknown", AppInput{Name: p("A"), DefaultModel: p("team/chat")}, 400},
		{"best default ok", AppInput{Name: p("A"), DefaultModel: p("best")}, 0},
		{"allowed ok", AppInput{Name: p("A"), DefaultModel: p("fast"), AllowedModels: p([]string{"fast", "embed", "openai/*", "anthropic/claude-opus-5-5"})}, 0},
		{"default not allowed", AppInput{Name: p("A"), AllowedModels: p([]string{"fast"})}, 400},
		{"bad allowed", AppInput{Name: p("A"), AllowedModels: p([]string{"google/gemini"})}, 400},
		{"negative budget", AppInput{Name: p("A"), MonthlyBudgetMicros: set(int64(-1))}, 400},
		{"rpm zero", AppInput{Name: p("A"), RPMLimit: set(0)}, 400},
		{"limits", AppInput{Name: p("A"), MonthlyBudgetMicros: set(int64(5_000_000)), RPMLimit: set(60)}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := s.CreateApp(ctx, tt.in)
			wantStatus(t, err, tt.status)
			if err != nil {
				return
			}
			got, err := s.GetApp(ctx, a.ID)
			if err != nil || got.Name != a.Name || got.DefaultModel != a.DefaultModel || len(got.AllowedModels) != len(a.AllowedModels) || !got.Active {
				t.Fatalf("round trip: %+v vs %+v (%v)", got, a, err)
			}
		})
	}

	a, _ := s.CreateApp(ctx, AppInput{Name: p("Edit me"), Description: p("d"), MonthlyBudgetMicros: set(int64(10)), RPMLimit: set(5)})
	// nil fields keep; null clears.
	u, err := s.UpdateApp(ctx, a.ID, AppInput{Active: p(false), RPMLimit: null[int]()})
	if err != nil || u.Name != "Edit me" || u.Description != "d" || u.Active || u.RPMLimit != nil || *u.MonthlyBudgetMicros != 10 {
		t.Fatalf("update: %+v %v", u, err)
	}
	_, err = s.UpdateApp(ctx, "app_missing", AppInput{})
	wantStatus(t, err, 404)
	_, err = s.GetApp(ctx, "app_missing")
	wantStatus(t, err, 404)
	c := withClock(s, time.Now().Add(time.Hour))
	newest, _ := s.CreateApp(ctx, AppInput{Name: p("Newest")})
	c.add(time.Second)
	apps, _ := s.ListApps(ctx)
	if len(apps) < 3 || apps[0].ID != newest.ID {
		t.Fatalf("ListApps order (newest first): %v", apps)
	}
}

func TestUsersAndKeys(t *testing.T) {
	s := newStore(t)
	app, _ := s.CreateApp(ctx, AppInput{Name: p("A")})
	other, _ := s.CreateApp(ctx, AppInput{Name: p("B")})
	paused, _ := s.CreateApp(ctx, AppInput{Name: p("P"), Active: p(false)})

	u, err := s.CreateAppUser(ctx, AppUserInput{AppID: &app.ID, Name: p("Ann"), ExternalID: p("ann"), Email: p("a@x.com")})
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		in     AppUserInput
		status int
	}{
		"dup external":   {AppUserInput{AppID: &app.ID, Name: p("A2"), ExternalID: p("ann")}, 409},
		"same ext other": {AppUserInput{AppID: &other.ID, Name: p("A3"), ExternalID: p("ann")}, 0},
		"missing app":    {AppUserInput{AppID: p("app_x"), Name: p("x"), ExternalID: p("x")}, 404},
		"no app":         {AppUserInput{Name: p("x"), ExternalID: p("x")}, 400},
		"no external":    {AppUserInput{AppID: &app.ID, Name: p("x")}, 400},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.CreateAppUser(ctx, tc.in)
			wantStatus(t, err, tc.status)
		})
	}
	_, err = s.UpdateAppUser(ctx, u.ID, AppUserInput{AppID: &other.ID})
	wantStatus(t, err, 400)
	u2, err := s.UpdateAppUser(ctx, u.ID, AppUserInput{MonthlyBudgetMicros: set(int64(7))})
	if err != nil || *u2.MonthlyBudgetMicros != 7 || u2.Email != "a@x.com" {
		t.Fatalf("update user: %+v %v", u2, err)
	}
	if l, _ := s.ListAppUsers(ctx, app.ID); len(l) != 1 {
		t.Fatalf("ListAppUsers app: %d", len(l))
	}
	if l, _ := s.ListAppUsers(ctx, ""); len(l) != 2 {
		t.Fatalf("ListAppUsers all: %d", len(l))
	}
	for ref, want := range map[string]bool{"ann": true, u.ID: true, "nobody": false} {
		got, err := s.FindAppUser(ctx, app.ID, ref)
		if err != nil || (got != nil) != want {
			t.Errorf("FindAppUser(%q) = %+v, %v", ref, got, err)
		}
	}
	if got, _ := s.FindAppUser(ctx, other.ID, u.ID); got != nil {
		t.Error("FindAppUser crossed apps")
	}

	for name, tc := range map[string]struct {
		in     KeyInput
		status int
	}{
		"service":       {KeyInput{AppID: app.ID, Name: "svc"}, 0},
		"user":          {KeyInput{AppID: app.ID, UserID: &u.ID, Name: "u"}, 0},
		"empty user id": {KeyInput{AppID: app.ID, UserID: p(""), Name: "svc2"}, 0},
		"user other":    {KeyInput{AppID: other.ID, UserID: &u.ID, Name: "u"}, 400},
		"paused app":    {KeyInput{AppID: paused.ID, Name: "x"}, 400},
		"missing app":   {KeyInput{AppID: "app_x", Name: "x"}, 404},
		"no name":       {KeyInput{AppID: app.ID}, 400},
		"bad model":     {KeyInput{AppID: app.ID, Name: "x", AllowedModels: []string{"zzz"}}, 400},
		"limits":        {KeyInput{AppID: app.ID, Name: "x", MonthlyBudgetMicros: p(int64(1)), RPMLimit: p(10), AllowedModels: []string{"fast"}}, 0},
		"bad rpm":       {KeyInput{AppID: app.ID, Name: "x", RPMLimit: p(-3)}, 400},
	} {
		t.Run("key "+name, func(t *testing.T) {
			k, secret, err := s.CreateKey(ctx, tc.in)
			wantStatus(t, err, tc.status)
			if err != nil {
				return
			}
			if len(secret) != 46 || !strings.HasPrefix(secret, "gw_") || k.Prefix != secret[:10] || strings.ContainsAny(secret, "+/=") {
				t.Fatalf("secret %q prefix %q", secret, k.Prefix)
			}
			if n := count(t, s.db, "SELECT COUNT(*) FROM api_keys WHERE id = ? AND key_hash = ?", k.ID, hashHex(secret)); n != 1 {
				t.Fatal("hash not stored as hex sha256")
			}
			id, err := s.AuthenticateKey(ctx, secret)
			if err != nil || id == nil || id.Key.ID != k.ID || id.App.ID != tc.in.AppID {
				t.Fatalf("auth: %+v %v", id, err)
			}
			if (tc.in.UserID != nil && *tc.in.UserID != "") != (id.User != nil) {
				t.Fatalf("user binding: %+v", id.User)
			}
		})
	}

	k, secret, _ := s.CreateKey(ctx, KeyInput{AppID: app.ID, UserID: &u.ID, Name: "lim", AllowedModels: []string{"fast"}})
	k2, err := s.UpdateKey(ctx, k.ID, KeyLimitsInput{RPMLimit: set(30), AllowedModels: null[[]string]()})
	if err != nil || *k2.RPMLimit != 30 || k2.AllowedModels != nil || k2.Name != "lim" {
		t.Fatalf("update key: %+v %v", k2, err)
	}
	k3, _ := s.UpdateKey(ctx, k.ID, KeyLimitsInput{AllowedModels: set([]string{})})
	if k3.AllowedModels == nil || len(k3.AllowedModels) != 0 {
		t.Fatalf("empty list should differ from inherit: %#v", k3.AllowedModels)
	}
	if got, _ := s.getKey(ctx, k.ID); got.AllowedModels == nil {
		t.Fatal("empty allowed list read back as inherit")
	}
	_, err = s.UpdateKey(ctx, "key_x", KeyLimitsInput{})
	wantStatus(t, err, 404)

	// Auth negatives.
	for name, sec := range map[string]string{"unknown": NewKeySecret(), "no prefix": "sk-abc", "empty": ""} {
		if id, err := s.AuthenticateKey(ctx, sec); id != nil || err != nil {
			t.Errorf("%s: %+v %v", name, id, err)
		}
	}
	s.UpdateAppUser(ctx, u.ID, AppUserInput{Active: p(false)})
	if id, _ := s.AuthenticateKey(ctx, secret); id != nil {
		t.Error("inactive user authenticated")
	}
	s.UpdateAppUser(ctx, u.ID, AppUserInput{Active: p(true)})
	s.UpdateApp(ctx, app.ID, AppInput{Active: p(false)})
	if id, _ := s.AuthenticateKey(ctx, secret); id != nil {
		t.Error("inactive app authenticated")
	}
	s.UpdateApp(ctx, app.ID, AppInput{Active: p(true)})
	wantStatus(t, s.RevokeKey(ctx, k.ID), 0)
	wantStatus(t, s.RevokeKey(ctx, k.ID), 0)
	wantStatus(t, s.RevokeKey(ctx, "key_x"), 404)
	if id, _ := s.AuthenticateKey(ctx, secret); id != nil {
		t.Error("revoked key authenticated")
	}
	s.CreateKey(ctx, KeyInput{AppID: other.ID, Name: "other"})
	keys, _ := s.ListKeys(ctx, app.ID)
	all, _ := s.ListKeys(ctx, "")
	if len(keys) == 0 || len(all) <= len(keys) {
		t.Fatalf("ListKeys: %d / %d", len(keys), len(all))
	}
}

func TestAuthTouchThrottle(t *testing.T) {
	s := newStore(t)
	c := withClock(s, time.UnixMilli(1_000_000_000_000))
	app, _ := s.CreateApp(ctx, AppInput{Name: p("A")})
	k, secret, _ := s.CreateKey(ctx, KeyInput{AppID: app.ID, Name: "k"})
	last := func() int64 {
		got, _ := s.getKey(ctx, k.ID)
		if got.LastUsedAt == nil {
			return 0
		}
		return *got.LastUsedAt
	}
	s.AuthenticateKey(ctx, secret)
	first := last()
	c.add(30 * time.Second)
	s.AuthenticateKey(ctx, secret)
	if last() != first {
		t.Fatal("touched twice within a minute")
	}
	c.add(31 * time.Second)
	s.AuthenticateKey(ctx, secret)
	if last() != c.t.UnixMilli() {
		t.Fatal("not touched after a minute")
	}
}

func TestAccounts(t *testing.T) {
	s := newStore(t)
	for name, tc := range map[string]struct {
		in     AccountInput
		status int
	}{
		"ok":              {AccountInput{Provider: p("anthropic"), Name: p("main"), APIKey: p("sk-ant-1")}, 0},
		"custom base":     {AccountInput{Provider: p("openai"), Name: p("o"), APIKey: p("sk"), BaseURL: p("https://proxy.example.com/")}, 0},
		"local http":      {AccountInput{Provider: p("openai"), Name: p("o"), APIKey: p("sk"), BaseURL: p("http://127.0.0.1:9999")}, 0},
		"remote http":     {AccountInput{Provider: p("openai"), Name: p("o"), APIKey: p("sk"), BaseURL: p("http://example.com")}, 400},
		"creds in url":    {AccountInput{Provider: p("openai"), Name: p("o"), APIKey: p("sk"), BaseURL: p("https://u:p@example.com")}, 400},
		"query in url":    {AccountInput{Provider: p("openai"), Name: p("o"), APIKey: p("sk"), BaseURL: p("https://example.com?a=1")}, 400},
		"bad provider":    {AccountInput{Provider: p("google"), Name: p("o"), APIKey: p("sk")}, 400},
		"no key":          {AccountInput{Provider: p("openai"), Name: p("o")}, 400},
		"space key":       {AccountInput{Provider: p("openai"), Name: p("o"), APIKey: p("a b")}, 400},
		"no name":         {AccountInput{Provider: p("openai"), APIKey: p("sk")}, 400},
		"bad priority":    {AccountInput{Provider: p("openai"), Name: p("o"), APIKey: p("sk"), Priority: p(-1)}, 400},
		"negative budget": {AccountInput{Provider: p("openai"), Name: p("o"), APIKey: p("sk"), MonthlyBudgetMicros: set(int64(-5))}, 400},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.CreateAccount(ctx, tc.in)
			wantStatus(t, err, tc.status)
		})
	}

	a, _ := s.CreateAccount(ctx, AccountInput{Provider: p("anthropic"), Name: p("acct"), APIKey: p("sk-ant-secret"), Priority: p(5)})
	if a.BaseURL != "https://api.anthropic.com" || a.Status != StatusOK || !a.HasKey || a.Managed != "db" || a.Priority != 5 {
		t.Fatalf("created: %+v", a)
	}
	if n := count(t, s.db, "SELECT COUNT(*) FROM upstream_accounts WHERE api_key_encrypted LIKE '%sk-ant-secret%'"); n != 0 {
		t.Fatal("secret stored in plaintext")
	}
	sec, err := s.GetAccountSecret(ctx, a.ID)
	if err != nil || sec.APIKey != "sk-ant-secret" || sec.Provider != "anthropic" || sec.BaseURL != a.BaseURL {
		t.Fatalf("secret: %+v %v", sec, err)
	}
	_, err = s.GetAccountSecret(ctx, "acct_x")
	wantStatus(t, err, 404)

	until := int64(123)
	wantStatus(t, s.SetAccountStatus(ctx, a.ID, StatusExhausted, "credit", &until, "429 spend"), 0)
	wantStatus(t, s.SetAccountStatus(ctx, a.ID, "weird", "", nil, ""), 400)
	wantStatus(t, s.SetAccountStatus(ctx, "acct_x", StatusOK, "", nil, ""), 404)
	got, _ := s.GetAccount(ctx, a.ID)
	if got.Status != StatusExhausted || *got.StatusUntil != 123 || got.LastError != "429 spend" || got.LastErrorAt == nil {
		t.Fatalf("status: %+v", got)
	}
	// Blank key keeps key and status; new key resets status.
	got, err = s.UpdateAccount(ctx, a.ID, AccountInput{APIKey: p(""), Name: p("renamed")})
	if err != nil || got.Status != StatusExhausted || got.Name != "renamed" {
		t.Fatalf("update keep: %+v %v", got, err)
	}
	got, _ = s.UpdateAccount(ctx, a.ID, AccountInput{APIKey: p("sk-new"), MonthlyBudgetMicros: set(int64(9))})
	if got.Status != StatusOK || got.StatusUntil != nil || *got.MonthlyBudgetMicros != 9 {
		t.Fatalf("update key: %+v", got)
	}
	if sec, _ := s.GetAccountSecret(ctx, a.ID); sec.APIKey != "sk-new" {
		t.Fatal("key not replaced")
	}
	_, err = s.UpdateAccount(ctx, a.ID, AccountInput{Provider: p("openai")})
	wantStatus(t, err, 400)
	wantStatus(t, s.TouchAccount(ctx, a.ID), 0)
	if got, _ := s.GetAccount(ctx, a.ID); got.LastUsedAt == nil {
		t.Fatal("TouchAccount did not write")
	}
	wantStatus(t, s.DeleteAccount(ctx, a.ID), 0)
	wantStatus(t, s.DeleteAccount(ctx, a.ID), 404)
}

func TestSyncEnvAccounts(t *testing.T) {
	s := newStore(t)
	envRow := func(id string) Account {
		t.Helper()
		a, err := s.GetAccount(ctx, id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		return a
	}
	if err := s.SyncEnvAccounts(ctx, "openai", "", []string{"sk-a", " sk-b "}); err != nil {
		t.Fatal(err)
	}
	a1, a2 := envRow("env_openai_1"), envRow("env_openai_2")
	if a1.Managed != "env" || a1.Priority != 100 || !a1.Enabled || a1.BaseURL != "https://api.openai.com" || !a2.HasKey {
		t.Fatalf("env rows: %+v %+v", a1, a2)
	}
	if sec, _ := s.GetAccountSecret(ctx, "env_openai_2"); sec.APIKey != "sk-b" {
		t.Fatalf("trimmed key: %q", sec.APIKey)
	}
	// Env rows: key and base URL come from env; everything else is editable; never deletable.
	_, err := s.UpdateAccount(ctx, "env_openai_1", AccountInput{BaseURL: p("https://example.com")})
	wantStatus(t, err, 400)
	_, err = s.UpdateAccount(ctx, "env_openai_1", AccountInput{APIKey: p("sk-z")})
	wantStatus(t, err, 400)
	if a, err := s.UpdateAccount(ctx, "env_openai_1", AccountInput{Name: p("OpenAI main")}); err != nil || a.Name != "OpenAI main" {
		t.Fatalf("rename env account: %+v %v", a, err)
	}
	// A rename survives the next boot's sync.
	if err := s.SyncEnvAccounts(ctx, "openai", "", []string{"sk-a", "sk-b"}); err != nil {
		t.Fatal(err)
	}
	if a := envRow("env_openai_1"); a.Name != "OpenAI main" {
		t.Fatalf("rename lost on sync: %q", a.Name)
	}
	if _, err := s.UpdateAccount(ctx, "env_openai_1", AccountInput{Priority: p(7), MonthlyBudgetMicros: set(int64(1))}); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, s.DeleteAccount(ctx, "env_openai_1"), 400)
	s.SetAccountStatus(ctx, "env_openai_1", StatusDisabled, "401", nil, "bad key")

	// Same key: edits and status kept. Key 2 removed: disabled.
	s.SyncEnvAccounts(ctx, "openai", "http://localhost:1/", []string{"sk-a"})
	a1, a2 = envRow("env_openai_1"), envRow("env_openai_2")
	if a1.Priority != 7 || a1.Status != StatusDisabled || a1.BaseURL != "http://localhost:1" || *a1.MonthlyBudgetMicros != 1 {
		t.Fatalf("resync kept edits: %+v", a1)
	}
	if a2.Enabled || a2.StatusReason != envRemovedReason {
		t.Fatalf("removed key not disabled: %+v", a2)
	}
	// New key at index 1 resets status; key 2 re-added re-enables.
	s.SyncEnvAccounts(ctx, "openai", "", []string{"sk-a2", "sk-b"})
	a1, a2 = envRow("env_openai_1"), envRow("env_openai_2")
	if a1.Status != StatusOK || a1.LastError != "" || a1.Priority != 7 {
		t.Fatalf("new key did not reset: %+v", a1)
	}
	if !a2.Enabled || a2.StatusReason != "" {
		t.Fatalf("re-added key not enabled: %+v", a2)
	}
	// Admin-disabled stays disabled across syncs.
	s.UpdateAccount(ctx, "env_openai_2", AccountInput{Enabled: p(false)})
	s.SyncEnvAccounts(ctx, "openai", "", []string{"sk-a2", "sk-b"})
	if envRow("env_openai_2").Enabled {
		t.Fatal("admin disable overridden")
	}
	// Other provider untouched; bad provider rejected.
	s.SyncEnvAccounts(ctx, "anthropic", "", nil)
	if !envRow("env_openai_1").Enabled {
		t.Fatal("anthropic sync touched openai rows")
	}
	wantStatus(t, s.SyncEnvAccounts(ctx, "google", "", []string{"x"}), 400)
	list, _ := s.ListAccounts(ctx)
	if len(list) != 2 {
		t.Fatalf("ListAccounts: %d", len(list))
	}
}

func TestAliases(t *testing.T) {
	s := newStore(t)
	want := map[string][]AliasTarget{
		"best":        {{"anthropic", "claude-opus-5-5"}, {"openai", "gpt-6.2-sol"}},
		"balanced":    {{"anthropic", "claude-sonnet-5-5"}, {"openai", "gpt-6.1-terra"}},
		"fast":        {{"anthropic", "claude-haiku-5-5"}, {"openai", "gpt-6-luna"}},
		"embed":       {{"openai", "text-embedding-3-small"}},
		"embed-large": {{"openai", "text-embedding-3-large"}},
	}
	for name, targets := range want {
		a, ok := s.AliasFor(name)
		if !ok || !a.Builtin || len(a.Targets) != len(targets) {
			t.Fatalf("%s: %+v", name, a)
		}
		for i := range targets {
			if a.Targets[i] != targets[i] {
				t.Errorf("%s target %d = %+v", name, i, a.Targets[i])
			}
		}
		if wantKind := map[bool]string{true: "embedding", false: "chat"}[strings.HasPrefix(name, "embed")]; a.Kind != wantKind {
			t.Errorf("%s kind %s", name, a.Kind)
		}
	}
	if _, ok := s.AliasFor("Best"); ok {
		t.Fatal("AliasFor should be case-sensitive")
	}
	var seeded []string
	for _, a := range s.Aliases() {
		seeded = append(seeded, a.Alias)
	}
	slices.Sort(seeded)
	if want := []string{"balanced", "best", "embed", "embed-large", "fast"}; !slices.Equal(seeded, want) {
		t.Errorf("seeded aliases %v, want exactly %v", seeded, want)
	}
	if _, err := s.CreateApp(ctx, AppInput{Name: p("Uses balanced"), DefaultModel: p("balanced")}); err != nil {
		t.Fatal(err)
	}
	tg := []AliasTarget{{"openai", "gpt-6-luna"}}
	for name, tc := range map[string]struct {
		a      Alias
		status int
	}{
		"new":                              {Alias{Alias: "cheap", Kind: "chat", Targets: tg}, 0},
		"default":                          {Alias{Alias: "default", Kind: "chat", Targets: tg}, 400},
		"direct ref":                       {Alias{Alias: "openai/gpt-x", Kind: "chat", Targets: tg}, 400},
		"bad kind":                         {Alias{Alias: "x1", Kind: "image", Targets: tg}, 400},
		"no targets":                       {Alias{Alias: "x2", Kind: "chat"}, 400},
		"bad provider":                     {Alias{Alias: "x3", Kind: "chat", Targets: []AliasTarget{{"google", "g"}}}, 400},
		"bad model":                        {Alias{Alias: "x4", Kind: "chat", Targets: []AliasTarget{{"openai", "a b"}}}, 400},
		"embed claude":                     {Alias{Alias: "x5", Kind: "embedding", Targets: []AliasTarget{{"anthropic", "m"}}}, 400},
		"bad name":                         {Alias{Alias: "-x", Kind: "chat", Targets: tg}, 400},
		"openai before anthropic":          {Alias{Alias: "x6", Kind: "chat", Targets: []AliasTarget{{"openai", "gpt-6-luna"}, {"anthropic", "claude-haiku-5-5"}}}, 400},
		"anthropic then openai":            {Alias{Alias: "cheap", Kind: "chat", Targets: []AliasTarget{{"anthropic", "claude-haiku-5-5"}, {"anthropic", "claude-sonnet-5-5"}, {"openai", "gpt-6-luna"}}}, 0},
		"default app's alias to embedding": {Alias{Alias: "balanced", Kind: "embedding", Targets: []AliasTarget{{"openai", "text-embedding-3-small"}}}, 409},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.UpsertAlias(ctx, tc.a)
			wantStatus(t, err, tc.status)
		})
	}
	if a, ok := s.AliasFor("cheap"); !ok || a.Builtin {
		t.Fatalf("cache not refreshed: %+v", a)
	}
	wantStatus(t, s.DeleteAlias(ctx, "balanced"), 409) // an app defaults to it
	wantStatus(t, s.DeleteAlias(ctx, "cheap"), 0)
	wantStatus(t, s.DeleteAlias(ctx, "cheap"), 404)
	if _, ok := s.AliasFor("cheap"); ok {
		t.Fatal("deleted alias still cached")
	}
	list, _ := s.ListAliases(ctx)
	if len(list) != 5 || len(s.Aliases()) != 5 {
		t.Fatalf("aliases: %d", len(list))
	}
}

func TestPrices(t *testing.T) {
	s := newStore(t)
	if pr, ok := s.PriceFor("claude-haiku-5-5"); !ok || pr.InputMicros != 100_000 || *pr.LongThreshold != 100_000 || *pr.LongOutputMicros != 2_500_000 {
		t.Fatalf("seeded haiku: %+v", pr)
	}
	if _, ok := s.PriceFor("gpt-unknown"); ok {
		t.Fatal("unknown model priced")
	}
	th := 1000
	for name, tc := range map[string]struct {
		p      Price
		status int
	}{
		"new":          {Price{Model: "gpt-x", Provider: "openai", InputMicros: 5, LongThreshold: &th, LongInputMicros: p(int64(9))}, 0},
		"bad model":    {Price{Model: "a b", Provider: "openai"}, 400},
		"bad provider": {Price{Model: "m", Provider: "x"}, 400},
		"negative":     {Price{Model: "m", Provider: "openai", OutputMicros: -1}, 400},
		"bad long":     {Price{Model: "m", Provider: "openai", LongInputMicros: p(int64(-1))}, 400},
		"zero thresh":  {Price{Model: "m", Provider: "openai", LongThreshold: p(0)}, 400},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.UpsertPrice(ctx, tc.p)
			wantStatus(t, err, tc.status)
		})
	}
	if pr, ok := s.PriceFor("gpt-x"); !ok || *pr.LongInputMicros != 9 || pr.LongOutputMicros != nil {
		t.Fatalf("cache: %+v", pr)
	}
	wantStatus(t, s.DeletePrice(ctx, "gpt-x"), 0)
	wantStatus(t, s.DeletePrice(ctx, "gpt-x"), 404)
	if _, ok := s.PriceFor("gpt-x"); ok {
		t.Fatal("deleted price cached")
	}
	if l, _ := s.ListPrices(ctx); len(l) != 8 {
		t.Fatalf("prices: %d", len(l))
	}
}

func TestPortal(t *testing.T) {
	s := newStore(t)
	c := withClock(s, time.UnixMilli(2_000_000_000_000))
	const su = "root@example.com"
	if u, _ := s.GetPortalUser(ctx, su); u != nil {
		t.Fatal("superadmin exists before upsert")
	}
	wantStatus(t, s.UpsertSuperadmin(ctx, " Root@Example.com "), 0)
	wantStatus(t, s.UpsertSuperadmin(ctx, su), 0)
	if u, _ := s.GetPortalUser(ctx, "ROOT@example.com"); u == nil || u.Role != "superadmin" || !u.Active {
		t.Fatalf("superadmin: %+v", u)
	}
	_, err := s.AddPortalUser(ctx, "Admin@Example.com", "admin", "")
	wantStatus(t, err, 0)
	for email, status := range map[string]int{"admin@example.com": 409, su: 409, "not-an-email": 400, "": 400} {
		_, err := s.AddPortalUser(ctx, email, "admin", "")
		wantStatus(t, err, status)
	}
	_, err = s.SetPortalUserActive(ctx, "nobody@example.com", false)
	wantStatus(t, err, 404)

	// The identity binds on the first sign-in, must match afterwards, and is
	// replaced when the sign-in comes from another issuer.
	const iss, iss2 = "https://idp.example.com", "https://other-idp.example.com"
	wantStatus(t, s.BindOIDCIdentity(ctx, "admin@example.com", iss, "sub-1"), 0)
	wantStatus(t, s.BindOIDCIdentity(ctx, "Admin@Example.com", iss, "sub-1"), 0)
	wantStatus(t, s.BindOIDCIdentity(ctx, "admin@example.com", iss, "sub-2"), 403)
	wantStatus(t, s.BindOIDCIdentity(ctx, "ghost@example.com", iss, "sub-1"), 403)
	wantStatus(t, s.TouchLogin(ctx, "admin@example.com"), 0)
	u, _ := s.GetPortalUser(ctx, "admin@example.com")
	if u.OIDCIssuer != iss || u.OIDCSubject != "sub-1" || u.LastLoginAt == nil || u.Role != "admin" || u.HasPassword {
		t.Fatalf("admin: %+v", u)
	}
	wantStatus(t, s.BindOIDCIdentity(ctx, "admin@example.com", iss2, "sub-9"), 0)
	wantStatus(t, s.BindOIDCIdentity(ctx, "admin@example.com", iss2, "sub-1"), 403)
	if u, _ := s.GetPortalUser(ctx, "admin@example.com"); u.OIDCIssuer != iss2 || u.OIDCSubject != "sub-9" {
		t.Fatalf("issuer change did not rebind: %+v", u)
	}
	users, _ := s.ListPortalUsers(ctx)
	if len(users) != 2 || users[0].Role != "superadmin" {
		t.Fatalf("ListPortalUsers: %+v", users)
	}

	token, csrf, err := s.CreateSession(ctx, "admin@example.com")
	if err != nil || len(token) != 43 || len(csrf) != 32 {
		t.Fatalf("session: %q %q %v", token, csrf, err)
	}
	if n := count(t, s.db, "SELECT COUNT(*) FROM sessions WHERE token_hash = ?", hashHex(token)); n != 1 {
		t.Fatal("token not stored hashed")
	}
	sess, _ := s.GetSession(ctx, token)
	if sess == nil || sess.Email != "admin@example.com" || sess.Role != "admin" || sess.CSRF != csrf || sess.ExpiresAt != c.t.Add(SessionTTL).UnixMilli() {
		t.Fatalf("GetSession: %+v", sess)
	}
	// Disabling the user ends the session; re-enabling restores it.
	s.SetPortalUserActive(ctx, "admin@example.com", false)
	if sess, _ := s.GetSession(ctx, token); sess != nil {
		t.Fatal("session valid for disabled user")
	}
	s.SetPortalUserActive(ctx, "admin@example.com", true)
	c.add(SessionTTL + time.Second)
	if sess, _ := s.GetSession(ctx, token); sess != nil {
		t.Fatal("expired session valid")
	}
	t2, _, _ := s.CreateSession(ctx, su) // purges the expired one
	if n := count(t, s.db, "SELECT COUNT(*) FROM sessions"); n != 1 {
		t.Fatalf("expired sessions not purged: %d", n)
	}
	wantStatus(t, s.DeleteSession(ctx, t2), 0)
	if sess, _ := s.GetSession(ctx, t2); sess != nil {
		t.Fatal("deleted session valid")
	}

	exp := c.t.Add(5 * time.Minute).UnixMilli()
	wantStatus(t, s.PutOIDCTransaction(ctx, "sh", "n1", "v1", exp), 0)
	if err := s.PutOIDCTransaction(ctx, "sh", "n", "v", exp); err == nil {
		t.Fatal("duplicate state accepted")
	}
	n, v, ok, err := s.TakeOIDCTransaction(ctx, "sh")
	if !ok || err != nil || n != "n1" || v != "v1" {
		t.Fatalf("take: %q %q %v %v", n, v, ok, err)
	}
	if _, _, ok, _ := s.TakeOIDCTransaction(ctx, "sh"); ok {
		t.Fatal("transaction reused")
	}
	s.PutOIDCTransaction(ctx, "old", "n", "v", exp)
	c.add(6 * time.Minute)
	if _, _, ok, _ := s.TakeOIDCTransaction(ctx, "old"); ok {
		t.Fatal("expired transaction taken")
	}
	s.PutOIDCTransaction(ctx, "new", "n", "v", c.t.Add(time.Minute).UnixMilli())
	if n := count(t, s.db, "SELECT COUNT(*) FROM oidc_transactions"); n != 1 {
		t.Fatalf("expired transactions not purged: %d", n)
	}
}

func TestClip(t *testing.T) {
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{{"hello", 3, "hel"}, {"hé", 2, "hé"}, {"héllo", 2, "hé"}, {"", 5, ""}, {"ab", 0, ""}} {
		if got := clip(tc.in, tc.n); got != tc.want {
			t.Errorf("clip(%q,%d) = %q", tc.in, tc.n, got)
		}
	}
}

// The stored key only goes to the host it was entered for.
func TestAccountBaseURLChangeNeedsKey(t *testing.T) {
	s := newStore(t)
	a, err := s.CreateAccount(ctx, AccountInput{Provider: p("openai"), Name: p("o"), APIKey: p("sk-REAL-SECRET")})
	if err != nil {
		t.Fatal(err)
	}
	for name, in := range map[string]AccountInput{
		"new host":      {BaseURL: p("https://attacker.example")},
		"local service": {BaseURL: p("http://127.0.0.1:6379")},
		"blank key":     {BaseURL: p("https://attacker.example"), APIKey: p("  ")},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := s.UpdateAccount(ctx, a.ID, in)
			wantStatus(t, err, 400)
		})
	}
	if sec, _ := s.GetAccountSecret(ctx, a.ID); sec.BaseURL != "https://api.openai.com" || sec.APIKey != "sk-REAL-SECRET" {
		t.Fatalf("secret moved: %+v", sec)
	}
	// Same URL (with a trailing slash) and other fields need no key.
	if _, err := s.UpdateAccount(ctx, a.ID, AccountInput{BaseURL: p("https://api.openai.com/"), Name: p("renamed")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateAccount(ctx, a.ID, AccountInput{BaseURL: p("https://proxy.example.com"), APIKey: p("sk-proxy")}); err != nil {
		t.Fatal(err)
	}
	if sec, _ := s.GetAccountSecret(ctx, a.ID); sec.BaseURL != "https://proxy.example.com" || sec.APIKey != "sk-proxy" {
		t.Fatalf("after re-entry: %+v", sec)
	}
}

// There is exactly one superadmin, and it is a stored role.
func TestSingleSuperadmin(t *testing.T) {
	s := newStore(t)
	if e, err := s.SuperadminEmail(ctx); err != nil || e != "" {
		t.Fatalf("superadmin on a fresh store = %q, %v", e, err)
	}
	// The first-run setup creates the owner once.
	wantStatus(t, s.CreateOwner(ctx, "not-an-email", "h"), 400)
	wantStatus(t, s.CreateOwner(ctx, " Owner@Example.com ", "hash-1"), 0)
	wantStatus(t, s.CreateOwner(ctx, "owner@example.com", "hash-2"), 409)
	wantStatus(t, s.CreateOwner(ctx, "second@example.com", "hash-2"), 409)
	if e, _ := s.SuperadminEmail(ctx); e != "owner@example.com" {
		t.Fatalf("superadmin = %q", e)
	}
	if h, active, ok, err := s.PortalPassword(ctx, "OWNER@example.com"); err != nil || !ok || !active || h != "hash-1" {
		t.Fatalf("owner password = %q %v %v %v", h, active, ok, err)
	}
	if u, _ := s.GetPortalUser(ctx, "second@example.com"); u != nil {
		t.Fatalf("refused setup left a row: %+v", u)
	}
	if n := count(t, s.db, "SELECT COUNT(*) FROM portal_users WHERE role = 'superadmin'"); n != 1 {
		t.Fatalf("superadmins = %d", n)
	}

	// Promoting someone else demotes the former owner, who can then be
	// disabled like any admin, which ends their sessions.
	token, _, err := s.CreateSession(ctx, "owner@example.com")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.AddPortalUser(ctx, "next@example.com", "member", "hash-n")
	wantStatus(t, err, 0)
	wantStatus(t, s.UpsertSuperadmin(ctx, "next@example.com"), 0)
	if u, _ := s.GetPortalUser(ctx, "owner@example.com"); u.Role != "admin" || !u.Active {
		t.Fatalf("former owner not demoted: %+v", u)
	}
	if h, _, _, _ := s.PortalPassword(ctx, "next@example.com"); h != "hash-n" {
		t.Fatalf("UpsertSuperadmin changed the password: %q", h)
	}
	if _, err := s.SetPortalUserActive(ctx, "owner@example.com", false); err != nil {
		t.Fatal(err)
	}
	if sess, _ := s.GetSession(ctx, token); sess != nil {
		t.Fatal("disabled former owner keeps a session")
	}
	// A superadmin's role cannot be set through the regular path.
	_, err = s.SetPortalUserRole(ctx, "next@example.com", "member")
	wantStatus(t, err, 404)

	// Recovery makes a disabled user the owner again, with a new password,
	// and ends their sessions. It also creates a user that does not exist.
	wantStatus(t, s.RecoverSuperadmin(ctx, "owner@example.com", "hash-3"), 0)
	if u, _ := s.GetPortalUser(ctx, "owner@example.com"); u.Role != "superadmin" || !u.Active || !u.HasPassword {
		t.Fatalf("recovered owner: %+v", u)
	}
	if sess, _ := s.GetSession(ctx, token); sess != nil {
		t.Fatal("recovery kept an old session")
	}
	if u, _ := s.GetPortalUser(ctx, "next@example.com"); u.Role != "admin" {
		t.Fatalf("recovery left two superadmins: %+v", u)
	}
	wantStatus(t, s.RecoverSuperadmin(ctx, "fresh@example.com", "hash-4"), 0)
	wantStatus(t, s.RecoverSuperadmin(ctx, "bad", "hash-4"), 400)
	if e, _ := s.SuperadminEmail(ctx); e != "fresh@example.com" {
		t.Fatalf("superadmin after recovery = %q", e)
	}
	if n := count(t, s.db, "SELECT COUNT(*) FROM portal_users WHERE role = 'superadmin'"); n != 1 {
		t.Fatalf("superadmins = %d", n)
	}
}

// Two first-run setups at once: exactly one wins.
func TestCreateOwnerRace(t *testing.T) {
	s := newStore(t)
	const n = 8
	errs := make(chan error, n)
	for i := range n {
		go func() { errs <- s.CreateOwner(ctx, fmt.Sprintf("racer%d@example.com", i), "hash") }()
	}
	won := 0
	for range n {
		if err := <-errs; err == nil {
			won++
		} else {
			wantStatus(t, err, 409)
		}
	}
	if c := count(t, s.db, "SELECT COUNT(*) FROM portal_users"); won != 1 || c != 1 {
		t.Fatalf("%d setups won, %d rows", won, c)
	}
}

func TestPortalPasswords(t *testing.T) {
	s := newStore(t)
	if _, _, ok, err := s.PortalPassword(ctx, "nobody@example.com"); ok || err != nil {
		t.Fatalf("unknown user: ok=%v err=%v", ok, err)
	}
	wantStatus(t, s.SetPortalPassword(ctx, "nobody@example.com", "h", ""), 404)
	u, err := s.AddPortalUser(ctx, "Dev@Example.com", "member", "hash-1")
	if err != nil || !u.HasPassword {
		t.Fatalf("add with password: %+v %v", u, err)
	}
	sso, err := s.AddPortalUser(ctx, "sso@example.com", "member", "")
	if err != nil || sso.HasPassword {
		t.Fatalf("add without password: %+v %v", sso, err)
	}
	if h, active, ok, _ := s.PortalPassword(ctx, "sso@example.com"); h != "" || !active || !ok {
		t.Fatalf("passwordless user: %q %v %v", h, active, ok)
	}
	// The hash never leaves through the user struct.
	if b, _ := json.Marshal(u); strings.Contains(string(b), "hash-1") {
		t.Fatalf("user JSON carries the hash: %s", b)
	}
	// A new password ends the other sessions, keeping the caller's.
	mine, _, _ := s.CreateSession(ctx, "dev@example.com")
	other, _, _ := s.CreateSession(ctx, "dev@example.com")
	bystander, _, _ := s.CreateSession(ctx, "sso@example.com")
	wantStatus(t, s.SetPortalPassword(ctx, " DEV@example.com ", "hash-2", mine), 0)
	if h, _, _, _ := s.PortalPassword(ctx, "dev@example.com"); h != "hash-2" {
		t.Fatalf("hash = %q", h)
	}
	for name, tc := range map[string]struct {
		token string
		live  bool
	}{"caller": {mine, true}, "other device": {other, false}, "another user": {bystander, true}} {
		if sess, _ := s.GetSession(ctx, tc.token); (sess != nil) != tc.live {
			t.Errorf("%s session live = %v, want %v", name, sess != nil, tc.live)
		}
	}
	if sess, _ := s.GetSession(ctx, mine); !sess.HasPassword {
		t.Fatal("session does not report the password")
	}
	if sess, _ := s.GetSession(ctx, bystander); sess.HasPassword {
		t.Fatal("passwordless session reports a password")
	}
	// A reset by somebody else ends them all.
	wantStatus(t, s.SetPortalPassword(ctx, "dev@example.com", "hash-3", ""), 0)
	if sess, _ := s.GetSession(ctx, mine); sess != nil {
		t.Fatal("reset kept a session")
	}

	// First sign-in from an allowed domain makes a member once.
	for i, want := range []bool{true, false} {
		if created, err := s.EnsureMember(ctx, " New@Example.com "); err != nil || created != want {
			t.Fatalf("EnsureMember #%d = %v, %v", i+1, created, err)
		}
	}
	if u, _ := s.GetPortalUser(ctx, "new@example.com"); u == nil || u.Role != "member" || !u.Active || u.HasPassword {
		t.Fatalf("joined member: %+v", u)
	}
	s.SetPortalUserActive(ctx, "new@example.com", false)
	if created, _ := s.EnsureMember(ctx, "new@example.com"); created {
		t.Fatal("EnsureMember re-created a disabled user")
	}
	if u, _ := s.GetPortalUser(ctx, "new@example.com"); u.Active {
		t.Fatal("EnsureMember re-enabled a disabled user")
	}
}

func TestSignInSettings(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir)
	if si, err := s.GetSignIn(ctx); si != nil || err != nil {
		t.Fatalf("fresh settings = %+v, %v", si, err)
	}
	if removed, err := s.DeleteSignIn(ctx); removed || err != nil {
		t.Fatalf("delete on a fresh store = %v, %v", removed, err)
	}
	in := SignIn{Issuer: "https://idp.example.com", ClientID: "sluice", ClientSecret: "s3cret-value", Label: "Continue with Example",
		AllowedDomains: []string{"example.com"}}
	wantStatus(t, s.PutSignIn(ctx, in), 0)
	// The secret is encrypted at rest and bound to its row.
	raw := mustScalar(t, s, "SELECT value FROM platform_meta WHERE key = 'signin:oidc'")
	if strings.Contains(raw, "s3cret-value") || !strings.Contains(raw, "client_secret_encrypted") {
		t.Fatalf("stored settings = %s", raw)
	}
	var row struct {
		Enc string `json:"client_secret_encrypted"`
	}
	json.Unmarshal([]byte(raw), &row)
	if _, err := decrypt(s.aead, row.Enc); err == nil {
		t.Fatal("secret opens without its row binding")
	}
	s.Close()

	s = open(t, dir)
	got, err := s.GetSignIn(ctx)
	if err != nil || !reflect.DeepEqual(*got, in) {
		t.Fatalf("after reopen = %+v, %v", got, err)
	}
	if b, _ := json.Marshal(got); strings.Contains(string(b), "s3cret") {
		t.Fatalf("settings JSON carries the secret: %s", b)
	}
	// An empty secret keeps the stored one; a new one replaces it.
	wantStatus(t, s.PutSignIn(ctx, SignIn{Issuer: in.Issuer, ClientID: "renamed", Label: "SSO"}), 0)
	if got, _ := s.GetSignIn(ctx); got.ClientSecret != "s3cret-value" || got.ClientID != "renamed" || got.AllowedDomains == nil || len(got.AllowedDomains) != 0 {
		t.Fatalf("after edit = %+v", got)
	}
	wantStatus(t, s.PutSignIn(ctx, SignIn{Issuer: in.Issuer, ClientID: "renamed", ClientSecret: "rotated"}), 0)
	if got, _ := s.GetSignIn(ctx); got.ClientSecret != "rotated" {
		t.Fatalf("after rotation = %+v", got)
	}
	// Removing the settings also drops logins still in flight.
	wantStatus(t, s.PutOIDCTransaction(ctx, "state", "n", "v", s.ms()+60_000), 0)
	if removed, err := s.DeleteSignIn(ctx); !removed || err != nil {
		t.Fatalf("delete = %v, %v", removed, err)
	}
	if si, _ := s.GetSignIn(ctx); si != nil {
		t.Fatalf("settings survive delete: %+v", si)
	}
	if _, _, ok, _ := s.TakeOIDCTransaction(ctx, "state"); ok {
		t.Fatal("transaction survives delete")
	}
}

func TestKeyExpires(t *testing.T) {
	s := newStore(t)
	c := withClock(s, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
	ctx := context.Background()
	app, err := s.CreateApp(ctx, AppInput{Name: p("A")})
	if err != nil {
		t.Fatal(err)
	}
	exp := c.t.Add(24 * time.Hour).UnixMilli()
	k, secret, err := s.CreateKey(ctx, KeyInput{AppID: app.ID, Name: "temp", ExpiresAt: &exp})
	if err != nil {
		t.Fatal(err)
	}
	if id, err := s.AuthenticateKey(ctx, secret); id == nil || err != nil {
		t.Fatalf("before expiry: %v %v", id, err)
	}
	c.add(24 * time.Hour)
	if id, err := s.AuthenticateKey(ctx, secret); id != nil || !errors.Is(err, ErrKeyExpired) {
		t.Fatalf("at expiry: %v %v", id, err)
	}
	// Extending the expiry brings the key back; clearing it makes it permanent.
	later := c.t.Add(time.Hour).UnixMilli()
	if _, err := s.UpdateKey(ctx, k.ID, KeyLimitsInput{ExpiresAt: &sql.Null[int64]{V: later, Valid: true}}); err != nil {
		t.Fatal(err)
	}
	if id, _ := s.AuthenticateKey(ctx, secret); id == nil {
		t.Fatal("extended key rejected")
	}
	if _, err := s.UpdateKey(ctx, k.ID, KeyLimitsInput{ExpiresAt: &sql.Null[int64]{}}); err != nil {
		t.Fatal(err)
	}
	c.add(10 * 365 * 24 * time.Hour)
	if id, _ := s.AuthenticateKey(ctx, secret); id == nil {
		t.Fatal("key without expiry rejected")
	}
	// A revoked key stays unknown rather than expired.
	s.RevokeKey(ctx, k.ID)
	if id, err := s.AuthenticateKey(ctx, secret); id != nil || err != nil {
		t.Fatalf("revoked: %v %v", id, err)
	}
}
