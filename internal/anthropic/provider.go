// Package anthropic implements core.Provider for the Anthropic Messages API
// (POST {base}/v1/messages), always streaming upstream.
package anthropic

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

const (
	defaultBaseURL = "https://api.anthropic.com"
	apiVersion     = "2023-06-01"
	userAgent      = "sluice/1"
	maxErrorBody   = 1 << 20
)

// Provider talks to api.anthropic.com (or an account's base URL override).
type Provider struct {
	client *http.Client
	log    *slog.Logger
	now    func() time.Time
}

// New returns a Provider. A nil client gets a default with dial, TLS and
// response-header timeouts but no overall timeout, since streams run long and
// the caller's context bounds them.
func New(httpClient *http.Client) *Provider {
	if httpClient == nil {
		httpClient = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 2 * time.Minute,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   64,
			ForceAttemptHTTP2:     true,
		}}
	}
	return &Provider{client: httpClient, log: slog.Default(), now: time.Now}
}

func (p *Provider) Name() string { return "anthropic" }

// Open sends the request and reads the stream until the first content-bearing
// event, so every error it returns happened before anything reached the client.
func (p *Provider) Open(ctx context.Context, acct core.Account, model string, req *core.Request) (core.Stream, error) {
	w, m, err := buildRequest(model, req, p.log)
	if err != nil {
		return nil, err
	}
	body, err := marshalNoEscape(w)
	if err != nil {
		return nil, &core.UpstreamError{Kind: core.ErrClient, Status: 400, Type: "invalid_request_error", Code: "invalid_request", Message: err.Error()}
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint(acct.BaseURL), bytes.NewReader(body))
	if err != nil {
		return nil, &core.UpstreamError{Kind: core.ErrUnavailable, Type: "api_error", Code: "upstream_bad_base_url", Message: "anthropic: invalid base URL"}
	}
	hreq.Header.Set("x-api-key", acct.APIKey)
	hreq.Header.Set("anthropic-version", apiVersion)
	hreq.Header.Set("content-type", "application/json")
	hreq.Header.Set("accept", "text/event-stream")
	hreq.Header.Set("user-agent", userAgent)

	resp, err := p.client.Do(hreq)
	if err != nil {
		return nil, networkError(ctx, err)
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		resp.Body.Close()
		return nil, classify(resp.StatusCode, b, resp.Header, p.now())
	}
	s := newStream(ctx, resp.Body, parseRateLimit(resp.Header), m, p.now)
	if err := s.prime(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func endpoint(base string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = defaultBaseURL
	}
	return strings.TrimSuffix(base, "/v1") + "/v1/messages"
}

func networkError(ctx context.Context, err error) *core.UpstreamError {
	e := &core.UpstreamError{Kind: core.ErrUnavailable, Type: "api_error", Code: "upstream_network_error", Message: "anthropic: " + err.Error()}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		e.Code, e.Message = "upstream_timeout", "anthropic: timed out waiting for the upstream"
	} else if ctx.Err() != nil {
		e.Code, e.Message = "upstream_canceled", "anthropic: request canceled"
	}
	return e
}
