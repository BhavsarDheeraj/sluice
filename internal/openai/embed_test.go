package openai

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

func TestEmbedPassthrough(t *testing.T) {
	resp := `{"object":"list","data":[{"object":"embedding","index":0,"embedding":"AAAAPwAAgD8="},{"object":"embedding","index":1,"embedding":"AACAPw=="}],"model":"text-embedding-3-small","usage":{"prompt_tokens":11,"total_tokens":11}}`
	srv, c := serve(t, fake{headers: map[string]string{"Content-Type": "application/json"}, body: resp})
	reqBody := []byte(`{"model":"text-embedding-3-small","input":["a <b>","c"],"encoding_format":"base64","dimensions":512}`)
	var p core.Embedder = newTestProvider()
	out, u, err := p.Embed(context.Background(), acct(srv.URL), reqBody)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != resp {
		t.Errorf("body not passed through: %s", out)
	}
	if u != (core.Usage{InputTokens: 11}) {
		t.Errorf("usage = %+v", u)
	}
	if c.path != "/v1/embeddings" || string(c.body) != string(reqBody) {
		t.Errorf("path=%q body=%s", c.path, c.body)
	}
	if c.header.Get("Authorization") != "Bearer sk-test-secret" || c.header.Get("User-Agent") != "sluice/1" || c.header.Get("Accept") != "application/json" {
		t.Errorf("headers = %v", c.header)
	}
}

func TestEmbedErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		kind   core.ErrorKind
		code   string
	}{
		{name: "spend cap", status: 429, body: `{"error":{"message":"cap","type":"insufficient_quota","code":"project_spend_limit_exceeded"}}`, kind: core.ErrExhausted, code: "upstream_project_spend_limit_exceeded"},
		{name: "rate limit", status: 429, body: `{"error":{"message":"slow","type":"requests","code":"rate_limit_exceeded"}}`, kind: core.ErrRateLimit, code: "upstream_rate_limit_exceeded"},
		{name: "bad input", status: 400, body: `{"error":{"message":"'$.input' is invalid","type":"invalid_request_error","code":null}}`, kind: core.ErrClient, code: "upstream_invalid_request_error"},
		{name: "auth", status: 401, body: `{"error":{"message":"bad key","type":"invalid_request_error","code":"invalid_api_key"}}`, kind: core.ErrAuth, code: "upstream_invalid_api_key"},
		{name: "5xx", status: 500, body: `{"error":{"message":"oops","type":"server_error","code":null}}`, kind: core.ErrUnavailable, code: "upstream_server_error"},
		{name: "200 with garbage", status: 200, body: `not json`, kind: core.ErrUnavailable, code: "upstream_invalid_response"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _ := serve(t, fake{status: tt.status, body: tt.body})
			out, _, err := newTestProvider().Embed(context.Background(), acct(srv.URL), []byte(`{"model":"text-embedding-3-small","input":"x"}`))
			var ue *core.UpstreamError
			if !errors.As(err, &ue) || ue.Kind != tt.kind || ue.Code != tt.code || out != nil {
				t.Fatalf("err = %#v out=%s", err, out)
			}
			if tt.kind == core.ErrExhausted && !ue.Until.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
				t.Errorf("Until = %v", ue.Until)
			}
		})
	}
}

func TestEmbedResponseCapped(t *testing.T) {
	srv, _ := serve(t, fake{headers: map[string]string{"Content-Type": "application/json"}, body: `{"data":"` + strings.Repeat("a", maxEmbedBytes) + `"}`})
	_, _, err := newTestProvider().Embed(context.Background(), acct(srv.URL), []byte(`{"model":"m","input":"x"}`))
	var ue *core.UpstreamError
	if !errors.As(err, &ue) || ue.Code != "embeddings_response_too_large" {
		t.Fatalf("err = %v", err)
	}
}
