package api

import (
	"slices"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/pricing"
	tu "github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

func TestResponsesWebSearchConversion(t *testing.T) {
	in, meta := convert(t, map[string]any{"model": "fast", "input": "News?", "max_tool_calls": 1,
		"tools": []any{lookupTool, map[string]any{"type": "web_search", "search_context_size": "low",
			"filters":       map[string]any{"allowed_domains": []any{"https://reuters.com/", " bbc.co.uk "}},
			"user_location": map[string]any{"type": "approximate", "country": "IN", "city": "Ahmedabad"}}}})
	ws := meta.WebSearch
	if ws == nil || ws.MaxUses != 1 || !slices.Equal(ws.AllowedDomains, []string{"reuters.com", "bbc.co.uk"}) ||
		ws.ContextSize != "low" || ws.UserLocation == nil || *ws.UserLocation != (core.UserLocation{Country: "IN", City: "Ahmedabad"}) {
		t.Fatalf("web search = %+v", ws)
	}
	if len(in.Req.Tools) != 1 || in.Req.Tools[0].Name != "lookup_project" {
		t.Fatalf("function tools = %+v", in.Req.Tools)
	}

	// Only web search: no function tools; "required" forces the search.
	in, meta = convert(t, map[string]any{"model": "fast", "input": "News?", "tool_choice": "required", "tools": []any{map[string]any{"type": "web_search"}}})
	if len(in.Req.Tools) != 0 || meta.WebSearch == nil || !meta.RequireTool {
		t.Fatalf("tools %+v meta %+v", in.Req.Tools, meta)
	}
	// tool_choice none turns the search off too.
	_, meta = convert(t, map[string]any{"model": "fast", "input": "News?", "tool_choice": "none", "tools": []any{map[string]any{"type": "web_search"}}})
	if meta.WebSearch != nil {
		t.Fatalf("web search kept under tool_choice none: %+v", meta.WebSearch)
	}
	// max_tool_calls without a built-in tool is reported as dropped.
	raw := []byte(`{"model":"fast","input":"x","max_tool_calls":2}`)
	if _, _, dropped, err := responsesToChat(raw); err != nil || !slices.Contains(dropped, "max_tool_calls") {
		t.Fatalf("dropped %v err %v", dropped, err)
	}
}

// End to end on both providers: the search runs upstream, the text comes back
// as a normal message, and the search is counted and priced.
func TestResponsesWebSearchEndpoint(t *testing.T) {
	for _, provider := range []string{tu.Anthropic, tu.OpenAI} {
		t.Run(provider, func(t *testing.T) {
			e := newEnv(t)
			model := "fast"
			if provider == tu.OpenAI {
				model = "openai/gpt-6.1-terra"
				_, _ = e.st.UpdateApp(t.Context(), e.app.ID, appModels("balanced", "fast", "openai/*"))
			}
			e.up.Enqueue(provider, tu.Text("Searched ", "answer.").WithUsage(tu.Usage{InputTokens: 1000, OutputTokens: 10}))
			resp := e.post("/v1/responses", map[string]any{"model": model, "input": "What happened today?", "store": false,
				"max_tool_calls": 1, "tools": []any{map[string]any{"type": "web_search", "filters": map[string]any{"blocked_domains": []any{"example.org"}}}}})
			if resp.StatusCode != 200 {
				t.Fatalf("status %d: %v", resp.StatusCode, jsonOf(t, resp))
			}
			m := jsonOf(t, resp)
			out := m["output"].([]any)
			if len(out) != 1 {
				t.Fatalf("output %v", out)
			}
			item := out[0].(map[string]any)
			if txt := item["content"].([]any)[0].(map[string]any)["text"]; item["type"] != "message" || txt != "Searched answer." {
				t.Fatalf("item %v", item)
			}
			if tools := m["tools"].([]any); len(tools) != 1 || tools[0].(map[string]any)["type"] != "web_search" {
				t.Errorf("tools echo %v", m["tools"])
			}

			req := e.up.Requests(provider)
			if len(req) == 0 {
				t.Fatal("no upstream request")
			}
			body := req[len(req)-1].Body
			tools := body["tools"].([]any)
			ws := tools[len(tools)-1].(map[string]any)
			switch provider {
			case tu.Anthropic:
				if ws["type"] != "web_search_20250305" || ws["max_uses"] != 1.0 || ws["blocked_domains"].([]any)[0] != "example.org" {
					t.Errorf("anthropic tool %v", ws)
				}
			case tu.OpenAI:
				if ws["type"] != "web_search" || body["max_tool_calls"] != 1.0 || ws["filters"].(map[string]any)["blocked_domains"].([]any)[0] != "example.org" {
					t.Errorf("openai tool %v / %v", ws, body["max_tool_calls"])
				}
			}

			ev := e.events()
			if len(ev) != 1 || ev[0].WebSearches == nil || *ev[0].WebSearches != 1 {
				t.Fatalf("events %+v", ev)
			}
			p, _ := e.st.PriceFor(ev[0].UpstreamModel)
			want := pricing.Cost(p, core.Usage{InputTokens: 1000, OutputTokens: 10}) + pricing.WebSearchMicros
			if ev[0].CostMicros == nil || *ev[0].CostMicros != want {
				t.Fatalf("cost %v, want %d", ev[0].CostMicros, want)
			}
		})
	}
}
