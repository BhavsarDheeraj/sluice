package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

func TestTranslateWebSearch(t *testing.T) {
	req := &core.Request{
		Messages: []core.Message{msg("user", text("News today?"))},
		// A client function named like the server tool must not collide with it.
		Tools:     []core.Tool{{Name: "web_search", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)}},
		WebSearch: &core.WebSearch{MaxUses: 1, AllowedDomains: []string{"reuters.com"}, UserLocation: &core.UserLocation{Country: "IN"}, ContextSize: "high"},
	}
	w, m, err := buildRequest("claude-sonnet-5-5", req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Tools) != 2 {
		t.Fatalf("tools = %+v", w.Tools)
	}
	fn, srv := w.Tools[0], w.Tools[1]
	if fn.Name == webSearchName || m.names.original(fn.Name) != "web_search" {
		t.Fatalf("client tool name %q collides with the server tool", fn.Name)
	}
	got, _ := json.Marshal(srv)
	want := `{"type":"web_search_20250305","name":"web_search","max_uses":1,"allowed_domains":["reuters.com"],"user_location":{"type":"approximate","country":"IN"}}`
	if string(got) != want {
		t.Fatalf("server tool = %s\nwant %s", got, want)
	}
	if w.ToolChoice == nil || w.ToolChoice.Type != "auto" {
		t.Fatalf("tool_choice = %+v", w.ToolChoice)
	}
	if !strings.Contains(strings.Join(req.Dropped, ","), "search_context_size") {
		t.Fatalf("dropped = %v", req.Dropped)
	}

	// Only web search: no function tools, choice auto.
	req = &core.Request{Messages: []core.Message{msg("user", text("hi"))}, WebSearch: &core.WebSearch{}}
	w, _, _ = buildRequest("claude-haiku-5-5", req, nil)
	got, _ = json.Marshal(w.Tools)
	if string(got) != `[{"type":"web_search_20250305","name":"web_search"}]` || w.ToolChoice.Type != "auto" {
		t.Fatalf("tools = %s choice %+v", got, w.ToolChoice)
	}
}

func TestStreamWebSearch(t *testing.T) {
	events := []string{
		`{"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"query\":\"news\"}"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[]}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"text","text":"","citations":[]}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"citations_delta","citation":{"type":"web_search_result_location","url":"https://x"}}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Here is the news."}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":2400,"output_tokens":50,"server_tool_use":{"web_search_requests":1}}}`,
		`{"type":"message_stop"}`,
	}
	var b strings.Builder
	for _, e := range events {
		b.WriteString("data: " + e + "\n\n")
	}
	s := newStream(context.Background(), io.NopCloser(strings.NewReader(b.String())), core.RateLimit{}, &mapping{ids: newNameMap(), names: newNameMap()}, time.Now)
	var text string
	var u *core.Usage
	var finish string
	for {
		ev, err := s.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch ev.Type {
		case core.EvText:
			text += ev.Text
		case core.EvUsage:
			u = ev.Usage
		case core.EvFinish:
			finish = ev.FinishReason
		case core.EvToolStart, core.EvToolArgs:
			t.Fatalf("server tool surfaced: %+v", ev)
		}
	}
	if text != "Here is the news." || finish != "stop" || u == nil || u.WebSearches != 1 || u.InputTokens != 2400 {
		t.Fatalf("text %q finish %q usage %+v", text, finish, u)
	}
}
