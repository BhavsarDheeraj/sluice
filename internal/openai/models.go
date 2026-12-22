package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

var _ core.ModelLister = (*Provider)(nil)

// maxModelsBody bounds a /v1/models response held in memory.
const maxModelsBody = 8 << 20

// nonText marks model families the gateway cannot serve (it speaks the
// Responses and Embeddings APIs only).
var nonText = []string{"audio", "realtime", "tts", "transcribe", "image", "dall-e", "whisper", "moderation", "search", "computer-use", "sora", "-live"}

// ListModels returns the chat and embedding models the account's key can see.
func (p *Provider) ListModels(ctx context.Context, acct core.Account) ([]core.ModelInfo, error) {
	hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint(acct.BaseURL, "/v1/models"), nil)
	if err != nil {
		return nil, &core.UpstreamError{Kind: core.ErrUnavailable, Type: "api_error", Code: "upstream_bad_base_url", Message: "invalid openai base URL"}
	}
	hreq.Header.Set("Authorization", "Bearer "+acct.APIKey)
	hreq.Header.Set("User-Agent", userAgent)
	resp, err := p.hc.Do(hreq)
	if err != nil {
		return nil, transportError(ctx, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxModelsBody))
	if resp.StatusCode/100 != 2 {
		return nil, classifyHTTP(resp.StatusCode, resp.Header, b, p.now())
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(b, &body); err != nil {
		return nil, &core.UpstreamError{Kind: core.ErrUnavailable, Status: resp.StatusCode, Type: "api_error", Code: "upstream_invalid_response", Message: "openai returned an invalid models list"}
	}
	var out []core.ModelInfo
	for _, m := range body.Data {
		if kind := modelKind(m.ID); kind != "" {
			out = append(out, core.ModelInfo{ID: m.ID, Kind: kind})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// modelKind classifies an OpenAI model id, or returns "" for one the gateway
// cannot serve.
func modelKind(id string) string {
	if strings.HasPrefix(id, "text-embedding-") {
		return "embedding"
	}
	if !strings.HasPrefix(id, "gpt-") && !strings.HasPrefix(id, "chatgpt-") && !(len(id) > 1 && id[0] == 'o' && id[1] >= '0' && id[1] <= '9') {
		return ""
	}
	for _, w := range nonText {
		if strings.Contains(id, w) {
			return ""
		}
	}
	return "chat"
}
