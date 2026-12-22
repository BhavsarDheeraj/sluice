package openai

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

func TestBuildRequestWebSearch(t *testing.T) {
	req := userReq("Latest Go release?")
	req.WebSearch = &core.WebSearch{MaxUses: 1, BlockedDomains: []string{"example.com"},
		UserLocation: &core.UserLocation{Country: "IN", City: "Ahmedabad"}, ContextSize: "low"}
	got, err := buildRequest("gpt-6.1-terra", req)
	if err != nil {
		t.Fatal(err)
	}
	jsonEqual(t, got, `{"model":"gpt-6.1-terra","store":false,"stream":true,"max_tool_calls":1,
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Latest Go release?"}]}],
		"tools":[{"type":"web_search","filters":{"blocked_domains":["example.com"]},
			"user_location":{"type":"approximate","city":"Ahmedabad","country":"IN"},"search_context_size":"low"}]}`)

	// Without a cap or options the tool is bare.
	req.WebSearch = &core.WebSearch{}
	got, _ = buildRequest("gpt-6.1-terra", req)
	jsonEqual(t, got, `{"model":"gpt-6.1-terra","store":false,"stream":true,
		"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"Latest Go release?"}]}],
		"tools":[{"type":"web_search"}]}`)
}

func TestStreamCountsWebSearches(t *testing.T) {
	body := sse(evCreated,
		`{"type":"response.output_item.added","output_index":0,"item":{"id":"ws_1","type":"web_search_call","status":"in_progress"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"ws_1","type":"web_search_call","status":"completed","action":{"type":"search","query":"go"}}}`,
		`{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"Go 1.30"}`,
		`{"type":"response.completed","response":{"status":"completed","output":[{"id":"ws_1","type":"web_search_call"},{"id":"msg_1","type":"message"}],
			"usage":{"input_tokens":900,"output_tokens":20}}}`)
	s := newStream(context.Background(), io.NopCloser(strings.NewReader(body)), core.RateLimit{}, time.Now)
	evs, err := drain(t, s)
	if err != nil {
		t.Fatal(err)
	}
	var u *core.Usage
	var text string
	for _, e := range evs {
		switch e.Type {
		case core.EvUsage:
			u = e.Usage
		case core.EvText:
			text += e.Text
		case core.EvToolStart:
			t.Fatalf("web search surfaced as a tool call: %+v", e)
		}
	}
	if text != "Go 1.30" || u == nil || u.WebSearches != 1 || u.InputTokens != 900 {
		t.Fatalf("text %q usage %+v", text, u)
	}
	if last := evs[len(evs)-1]; last.FinishReason != "stop" {
		t.Fatalf("finish = %q, want stop", last.FinishReason)
	}
}
