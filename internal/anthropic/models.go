package anthropic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

var _ core.ModelLister = (*Provider)(nil)

// maxModelsBody bounds one /v1/models page held in memory.
const maxModelsBody = 4 << 20

// maxModelPages caps pagination in case an upstream keeps saying has_more.
const maxModelPages = 20

// ListModels returns every model the account's key can call, newest first
// (the API's order).
func (p *Provider) ListModels(ctx context.Context, acct core.Account) ([]core.ModelInfo, error) {
	base := strings.TrimSuffix(endpoint(acct.BaseURL), "/messages") + "/models"
	var out []core.ModelInfo
	after := ""
	for page := 0; page < maxModelPages; page++ {
		q := url.Values{"limit": {"1000"}}
		if after != "" {
			q.Set("after_id", after)
		}
		hreq, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"?"+q.Encode(), nil)
		if err != nil {
			return nil, &core.UpstreamError{Kind: core.ErrUnavailable, Type: "api_error", Code: "upstream_bad_base_url", Message: "anthropic: invalid base URL"}
		}
		hreq.Header.Set("x-api-key", acct.APIKey)
		hreq.Header.Set("anthropic-version", apiVersion)
		hreq.Header.Set("user-agent", userAgent)
		resp, err := p.client.Do(hreq)
		if err != nil {
			return nil, networkError(ctx, err)
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxModelsBody))
		resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return nil, classify(resp.StatusCode, b, resp.Header, p.now())
		}
		var body struct {
			Data []struct {
				ID          string `json:"id"`
				DisplayName string `json:"display_name"`
			} `json:"data"`
			HasMore bool   `json:"has_more"`
			LastID  string `json:"last_id"`
		}
		if err := json.Unmarshal(b, &body); err != nil {
			return nil, &core.UpstreamError{Kind: core.ErrUnavailable, Status: resp.StatusCode, Type: "api_error", Code: "upstream_invalid_response", Message: "anthropic returned an invalid models list"}
		}
		for _, m := range body.Data {
			out = append(out, core.ModelInfo{ID: m.ID, DisplayName: m.DisplayName, Kind: "chat"})
		}
		if !body.HasMore || body.LastID == "" {
			break
		}
		after = body.LastID
	}
	return out, nil
}
