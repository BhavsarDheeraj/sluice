package openai

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

func ptr[T any](v T) *T { return &v }

func sha(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func text(s string) core.Part { return core.Part{Type: "text", Text: s} }

func jsonEqual(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("got invalid JSON: %v\n%s", err, got)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatalf("want invalid JSON: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		var wb bytes.Buffer
		json.Indent(&wb, []byte(want), "", "  ")
		var gb bytes.Buffer
		json.Indent(&gb, got, "", "  ")
		t.Errorf("JSON mismatch\n got: %s\nwant: %s", gb.String(), wb.String())
	}
}

func TestBuildRequestConversation(t *testing.T) {
	req := &core.Request{
		Messages: []core.Message{
			{Role: "system", Parts: []core.Part{text("Be terse."), text("Use <b>tags</b> & JSON.")}},
			{Role: "user", Parts: []core.Part{
				text("What is in these?"),
				{Type: "image", Image: &core.Image{MediaType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}, URL: "https://example.com/a.png"}},
				{Type: "image", Image: &core.Image{MediaType: "image/jpeg", Data: []byte{0xff, 0xd8, 0xff}}},
			}},
			{Role: "assistant", Parts: []core.Part{text("Checking.")}, ToolCalls: []core.ToolCall{
				{ID: "call_1", Name: "lookup", Arguments: `{"q":"a"}`},
				{ID: "toolu_01X", Name: "noargs", Arguments: ""},
			}},
			{Role: "tool", ToolCallID: "call_1", Parts: []core.Part{text("res"), text("ult")}},
			{Role: "tool", ToolCallID: "toolu_01X", Parts: []core.Part{text("see"), {Type: "image", Image: &core.Image{MediaType: "image/gif", Data: []byte("GIF8")}}}},
			{Role: "developer", Parts: []core.Part{text("Now summarize.")}},
			{Role: "assistant", Parts: []core.Part{text("")}}, // empty: dropped
			{Role: "user", Parts: []core.Part{text("Go")}, Name: "dheeraj"},
		},
		Tools: []core.Tool{
			{Name: "lookup", Description: "Find things", Parameters: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}`), Strict: true},
			{Name: "noargs"},
		},
		ToolChoice:        "auto",
		ParallelToolCalls: ptr(false),
		MaxTokens:         1000,
		ReasoningEffort:   "high",
		User:              "app_1:u1",
		Stop:              []string{"END"},
		Dropped:           []string{"temperature"},
	}
	got, err := buildRequest("gpt-6.1-terra", req)
	if err != nil {
		t.Fatal(err)
	}
	jsonEqual(t, got, `{
	  "model": "gpt-6.1-terra",
	  "input": [
	    {"type":"message","role":"developer","content":[{"type":"input_text","text":"Be terse."},{"type":"input_text","text":"Use <b>tags</b> & JSON."}]},
	    {"type":"message","role":"user","content":[
	      {"type":"input_text","text":"What is in these?"},
	      {"type":"input_image","image_url":"https://example.com/a.png"},
	      {"type":"input_image","image_url":"data:image/jpeg;base64,/9j/"}]},
	    {"type":"message","role":"assistant","content":[{"type":"output_text","text":"Checking."}]},
	    {"type":"function_call","call_id":"call_1","name":"lookup","arguments":"{\"q\":\"a\"}"},
	    {"type":"function_call","call_id":"toolu_01X","name":"noargs","arguments":"{}"},
	    {"type":"function_call_output","call_id":"call_1","output":"result"},
	    {"type":"function_call_output","call_id":"toolu_01X","output":[{"type":"input_text","text":"see"},{"type":"input_image","image_url":"data:image/gif;base64,R0lGOA=="}]},
	    {"type":"message","role":"developer","content":[{"type":"input_text","text":"Now summarize."}]},
	    {"type":"message","role":"user","content":[{"type":"input_text","text":"Go"}]}
	  ],
	  "tools": [
	    {"type":"function","name":"lookup","description":"Find things","parameters":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]},"strict":true},
	    {"type":"function","name":"noargs","parameters":{"type":"object","properties":{}},"strict":false}
	  ],
	  "tool_choice": "auto",
	  "parallel_tool_calls": false,
	  "max_output_tokens": 1000,
	  "reasoning": {"effort":"high"},
	  "safety_identifier": "`+sha("app_1:u1")+`",
	  "store": false,
	  "stream": true
	}`)
	if !slices.Equal(req.Dropped, []string{"temperature", "stop"}) {
		t.Errorf("Dropped = %v", req.Dropped)
	}
	if bytes.Contains(got, []byte("\\u003c")) {
		t.Errorf("HTML was escaped: %s", got)
	}
	// A second Open (failover) must not duplicate "stop".
	if _, err := buildRequest("gpt-6.1-terra", req); err != nil || len(req.Dropped) != 2 {
		t.Errorf("Dropped after retry = %v", req.Dropped)
	}
}

func TestBuildRequestOptions(t *testing.T) {
	user := []core.Message{{Role: "user", Parts: []core.Part{text("hi")}}}
	base := `"model":%q,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],"store":false,"stream":true`
	tests := []struct {
		name  string
		model string
		req   core.Request
		extra string // JSON members added to the base body
	}{
		{name: "minimal", model: "gpt-6-luna"},
		{name: "tool_choice none", model: "gpt-6-luna", req: core.Request{ToolChoice: "none"}, extra: `"tool_choice":"none"`},
		{name: "tool_choice required", model: "gpt-6-luna", req: core.Request{ToolChoice: "required"}, extra: `"tool_choice":"required"`},
		{name: "tool_choice named", model: "gpt-6-luna", req: core.Request{ToolChoice: "function:get_weather"}, extra: `"tool_choice":{"type":"function","name":"get_weather"}`},
		{name: "parallel true", model: "gpt-6-luna", req: core.Request{ParallelToolCalls: ptr(true)}, extra: `"parallel_tool_calls":true`},
		{name: "json_schema default name", model: "gpt-6-luna",
			req:   core.Request{ResponseFormat: &core.ResponseFormat{Type: "json_schema", Schema: json.RawMessage(`{"type":"object"}`), Strict: true}},
			extra: `"text":{"format":{"type":"json_schema","name":"response","schema":{"type":"object"},"strict":true}}`},
		{name: "json_schema named non-strict", model: "gpt-6-luna",
			req:   core.Request{ResponseFormat: &core.ResponseFormat{Type: "json_schema", Name: "Person", Description: "a person", Schema: json.RawMessage(`{"type":"object","properties":{"n":{"type":"string"}}}`)}},
			extra: `"text":{"format":{"type":"json_schema","name":"Person","description":"a person","schema":{"type":"object","properties":{"n":{"type":"string"}}},"strict":false}}`},
		{name: "json_object", model: "gpt-6-luna", req: core.Request{ResponseFormat: &core.ResponseFormat{Type: "json_object"}}, extra: `"text":{"format":{"type":"json_object"}}`},
		{name: "text format omitted", model: "gpt-6-luna", req: core.Request{ResponseFormat: &core.ResponseFormat{Type: "text"}}},
		{name: "max tokens clamped to 16", model: "gpt-6-luna", req: core.Request{MaxTokens: 1}, extra: `"max_output_tokens":16`},
		{name: "effort none passes on terra", model: "gpt-6.1-terra", req: core.Request{ReasoningEffort: "none"}, extra: `"reasoning":{"effort":"none"}`},
		{name: "effort none on 6.2 sol", model: "gpt-6.2-sol", req: core.Request{ReasoningEffort: "none"}, extra: `"reasoning":{"effort":"low"}`},
		{name: "effort none on 6.2 astra", model: "gpt-6.2-astra", req: core.Request{ReasoningEffort: "none"}, extra: `"reasoning":{"effort":"low"}`},
		{name: "effort none on 6 astra", model: "gpt-6-astra", req: core.Request{ReasoningEffort: "none"}, extra: `"reasoning":{"effort":"low"}`},
		{name: "effort none on 6.1 sol", model: "gpt-6.1-sol", req: core.Request{ReasoningEffort: "none"}, extra: `"reasoning":{"effort":"low"}`},
		{name: "effort none on 6 sol", model: "gpt-6-sol", req: core.Request{ReasoningEffort: "none"}, extra: `"reasoning":{"effort":"none"}`},
		{name: "effort minimal on luna", model: "gpt-6-luna", req: core.Request{ReasoningEffort: "minimal"}, extra: `"reasoning":{"effort":"none"}`},
		{name: "effort minimal on 6.2 sol", model: "gpt-6.2-sol", req: core.Request{ReasoningEffort: "minimal"}, extra: `"reasoning":{"effort":"low"}`},
		{name: "effort minimal on gpt-5", model: "gpt-5-mini", req: core.Request{ReasoningEffort: "minimal"}, extra: `"reasoning":{"effort":"minimal"}`},
		{name: "effort max", model: "gpt-6.2-sol", req: core.Request{ReasoningEffort: "max"}, extra: `"reasoning":{"effort":"max"}`},
		{name: "prompt cache key", model: "gpt-6-luna", req: core.Request{PromptCacheKey: "gw-abc"}, extra: `"prompt_cache_key":"gw-abc"`},
		{name: "user hashed", model: "gpt-6-luna", req: core.Request{User: "alice@example.com"}, extra: `"safety_identifier":"` + sha("alice@example.com") + `"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tt.req
			r.Messages = user
			got, err := buildRequest(tt.model, &r)
			if err != nil {
				t.Fatal(err)
			}
			want := "{" + fmt.Sprintf(base, tt.model)
			if tt.extra != "" {
				want += "," + tt.extra
			}
			jsonEqual(t, got, want+"}")
			if bytes.Contains(got, []byte("alice@")) {
				t.Error("raw user leaked")
			}
			if len(r.Dropped) != 0 {
				t.Errorf("Dropped = %v", r.Dropped)
			}
		})
	}
}

func TestBuildRequestEmptyMessages(t *testing.T) {
	req := &core.Request{Messages: []core.Message{
		{Role: "system"},
		{Role: "user"},
		{Role: "user", Parts: []core.Part{{Type: "image"}}}, // nil image is skipped
	}}
	got, err := buildRequest("m", req)
	if err != nil {
		t.Fatal(err)
	}
	jsonEqual(t, got, `{"model":"m","input":[
	  {"type":"message","role":"developer","content":[{"type":"input_text","text":""}]},
	  {"type":"message","role":"user","content":[{"type":"input_text","text":""}]},
	  {"type":"message","role":"user","content":[{"type":"input_text","text":""}]}
	],"store":false,"stream":true}`)
}
