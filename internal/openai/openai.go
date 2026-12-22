// Package openai is the core.Provider and core.Embedder for api.openai.com.
// Chat requests are always sent to POST /v1/responses (store:false, stream:true)
// and the Responses SSE stream is mapped back to core.Events.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

const (
	defaultBaseURL = "https://api.openai.com"
	userAgent      = "sluice/1"
	maxErrorBody   = 1 << 20
)

type Provider struct {
	hc  *http.Client
	now func() time.Time
}

var (
	_ core.Provider = (*Provider)(nil)
	_ core.Embedder = (*Provider)(nil)
)

// New returns a Provider using httpClient. A nil client gets dial, TLS and
// idle timeouts but no response-header or overall timeout: a non-streaming
// reasoning call sends its headers only when the answer is done, and the
// caller's context (first-byte and request deadlines) bounds every call.
func New(httpClient *http.Client) *Provider {
	if httpClient == nil {
		httpClient = &http.Client{Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout: 10 * time.Second,
			IdleConnTimeout:     90 * time.Second,
			MaxIdleConnsPerHost: 64,
			ForceAttemptHTTP2:   true,
		}}
	}
	return &Provider{hc: httpClient, now: time.Now}
}

func (p *Provider) Name() string { return "openai" }

// maxEmbedBytes bounds an embeddings response held in memory.
const maxEmbedBytes = 64 << 20

// Open sends the request and returns once the first content-bearing event
// (text, tool start or finish) has arrived. Every error it returns is a
// *core.UpstreamError.
func (p *Provider) Open(ctx context.Context, acct core.Account, model string, req *core.Request) (core.Stream, error) {
	body, err := buildRequest(model, req)
	if err != nil {
		return nil, &core.UpstreamError{Kind: core.ErrClient, Status: 400, Type: "invalid_request_error", Code: "upstream_invalid_request", Message: "cannot encode request: " + err.Error()}
	}
	resp, uerr := p.post(ctx, acct, "/v1/responses", body, "text/event-stream")
	if uerr != nil {
		return nil, uerr
	}
	s := newStream(ctx, resp.Body, parseRateLimit(resp.Header, p.now()), p.now)
	if err := s.prime(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Embed forwards body to POST /v1/embeddings and passes the response through.
func (p *Provider) Embed(ctx context.Context, acct core.Account, body []byte) ([]byte, core.Usage, error) {
	resp, uerr := p.post(ctx, acct, "/v1/embeddings", body, "application/json")
	if uerr != nil {
		return nil, core.Usage{}, uerr
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxEmbedBytes+1))
	if err != nil {
		return nil, core.Usage{}, networkError(err)
	}
	if len(out) > maxEmbedBytes {
		return nil, core.Usage{}, &core.UpstreamError{Kind: core.ErrClient, Status: 400, Type: "invalid_request_error", Code: "embeddings_response_too_large",
			Message: "The embeddings response exceeds 64 MiB. Send fewer inputs per request or use encoding_format \"base64\"."}
	}
	var u struct {
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(out, &u); err != nil {
		return nil, core.Usage{}, &core.UpstreamError{Kind: core.ErrUnavailable, Status: resp.StatusCode, Type: "api_error", Code: "upstream_invalid_response", Message: "openai returned an invalid embeddings body"}
	}
	return out, core.Usage{InputTokens: u.Usage.PromptTokens}, nil
}

// post performs the request. A non-2xx response is read, closed and classified.
func (p *Provider) post(ctx context.Context, acct core.Account, path string, body []byte, accept string) (*http.Response, *core.UpstreamError) {
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint(acct.BaseURL, path), bytes.NewReader(body))
	if err != nil {
		return nil, &core.UpstreamError{Kind: core.ErrUnavailable, Type: "api_error", Code: "upstream_bad_base_url", Message: "invalid openai base URL"}
	}
	hreq.Header.Set("Authorization", "Bearer "+acct.APIKey)
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Accept", accept)
	hreq.Header.Set("User-Agent", userAgent)
	resp, err := p.hc.Do(hreq)
	if err != nil {
		return nil, transportError(ctx, err)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return nil, classifyHTTP(resp.StatusCode, resp.Header, b, p.now())
	}
	return resp, nil
}

func transportError(ctx context.Context, err error) *core.UpstreamError {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return &core.UpstreamError{Kind: core.ErrUnavailable, Type: "api_error", Code: "upstream_timeout", Message: "openai upstream timed out"}
	}
	return networkError(err)
}

// endpoint joins the account base URL and path, tolerating a trailing "/" or "/v1".
func endpoint(base, path string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = defaultBaseURL
	}
	return strings.TrimSuffix(base, "/v1") + path
}
