package main

import (
	"strings"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/config"
	"github.com/BhavsarDheeraj/sluice/internal/mail"
)

// The environment picks the mail transport: SMTP, ACS, or none.
func TestMailSender(t *testing.T) {
	parse := func(env map[string]string) config.Config {
		t.Helper()
		cfg, err := config.Parse(func(k string) string { return env[k] })
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	if s, err := mailSender(parse(nil)); s != nil || err != nil {
		t.Fatalf("email off: %v, %v", s, err)
	}
	s, err := mailSender(parse(map[string]string{"SLUICE_SMTP_URL": "smtps://mailer:pw@smtp.example.com", "SLUICE_EMAIL_FROM": "Sluice@example.com"}))
	if _, ok := s.(*mail.SMTPClient); err != nil || !ok || s.Transport() != "smtp" || s.From() != "sluice@example.com" {
		t.Fatalf("smtp: %T %v", s, err)
	}
	s, err = mailSender(parse(map[string]string{"SLUICE_ACS_CONNECTION_STRING": "endpoint=https://x.communication.azure.com/;accesskey=YWJjZA==",
		"SLUICE_EMAIL_FROM": "sluice@example.com"}))
	if _, ok := s.(*mail.Client); err != nil || !ok || s.Transport() != "acs" || s.From() != "sluice@example.com" {
		t.Fatalf("acs: %T %v", s, err)
	}
	// What the config check lets through but the ACS client refuses names the
	// variable, not the key.
	_, err = mailSender(parse(map[string]string{"SLUICE_ACS_CONNECTION_STRING": "endpoint=http://x.communication.azure.com/;accesskey=YWJjZA==",
		"SLUICE_EMAIL_FROM": "sluice@example.com"}))
	if err == nil || !strings.Contains(err.Error(), "SLUICE_ACS_CONNECTION_STRING") || strings.Contains(err.Error(), "YWJjZA") {
		t.Fatalf("plain http endpoint: %v", err)
	}
}
