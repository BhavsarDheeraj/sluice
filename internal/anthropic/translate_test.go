package anthropic

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

var update = flag.Bool("update", false, "rewrite golden files")

func text(s string) core.Part { return core.Part{Type: "text", Text: s} }

func msg(role string, parts ...core.Part) core.Message { return core.Message{Role: role, Parts: parts} }

func toolMsg(id, content string) core.Message {
	return core.Message{Role: "tool", ToolCallID: id, Parts: []core.Part{text(content)}}
}

func ptr[T any](v T) *T { return &v }

var weatherTool = core.Tool{
	Name:        "get.weather",
	Description: "Current weather for a city",
	Parameters:  json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"},"unit":{"type":"string","enum":["c","f"]}},"required":["city"]}`),
}

var timeTool = core.Tool{Name: "get_time", Parameters: json.RawMessage(`{"type":"object","properties":{"tz":{"type":"string"}}}`)}

var pngBytes = []byte("\x89PNG\r\n\x1a\nfakepng")

func TestTranslateGolden(t *testing.T) {
	cases := []struct {
		name  string
		model string
		req   core.Request
	}{
		{
			name:  "multi_turn_tools",
			model: "claude-haiku-5-5",
			req: core.Request{
				Messages: []core.Message{
					msg("system", text("You are a travel assistant.")),
					msg("developer", text("Prefer metric units.")),
					msg("user", text("Weather and time in Paris and Tokyo?")),
					{Role: "assistant", Parts: []core.Part{text("Checking both cities.")}, ToolCalls: []core.ToolCall{
						{ID: "call.1|paris", Name: "get.weather", Arguments: `{"city": "Paris"}`},
						{ID: "call_2", Name: "get.weather", Arguments: `{"city":"Tokyo","unit":"c"}`},
						{ID: "call:3", Name: "get_time", Arguments: `not json`},
					}},
					toolMsg("call.1|paris", "18C, cloudy"),
					toolMsg("call_2", "24C, sunny"),
					toolMsg("call:3", ""),
					msg("user", text("And tomorrow?")),
					{Role: "assistant", ToolCalls: []core.ToolCall{{ID: "call.1:paris", Name: "get.weather", Arguments: ``}}},
					toolMsg("call.1:paris", "rain"),
					msg("assistant", text("Tomorrow: rain in Paris.")),
					msg("user", text("Thanks!")),
				},
				Tools:             []core.Tool{weatherTool, timeTool},
				ParallelToolCalls: ptr(false),
				MaxTokens:         500,
			},
		},
		{
			name:  "images",
			model: "claude-sonnet-5-5",
			req: core.Request{
				Messages: []core.Message{
					msg("user", text("What is in these images?"),
						core.Part{Type: "image", Image: &core.Image{MediaType: "image/png", Data: pngBytes}},
						core.Part{Type: "image", Image: &core.Image{MediaType: "image/jpeg", Data: []byte{0xff, 0xd8, 0xff, 0xe0}, URL: "https://example.com/a.jpg"}}),
					msg("assistant", text("A logo and a photo.")),
					msg("user", core.Part{Type: "image", Image: &core.Image{MediaType: "image/webp", Data: []byte("RIFF....WEBP")}}),
				},
			},
		},
		{
			name:  "mid_conversation_system",
			model: "claude-opus-5-5",
			req: core.Request{
				Messages: []core.Message{
					msg("system", text("Be brief."), text("Use <b>bold</b> & lists.")),
					msg("user", text("Hi")),
					msg("assistant", text("Hello!")),
					msg("system", text("The user is an admin.")),
					msg("user", text("List the servers.")),
					{Role: "assistant", ToolCalls: []core.ToolCall{{ID: "call_a", Name: "get_time", Arguments: `{}`}}},
					msg("developer", text("Tool results may be stale.")),
					toolMsg("call_a", "12:00"),
					msg("assistant"),
					msg("user"),
				},
				Tools:           []core.Tool{timeTool},
				ToolChoice:      "none",
				ReasoningEffort: "xhigh",
			},
		},
		{
			name:  "prefill",
			model: "claude-sonnet-5-5",
			req: core.Request{
				Messages: []core.Message{
					msg("user", text("Write a haiku about Go.")),
					msg("assistant", text("Goroutines")),
				},
				Stop:    []string{"\n\n", " ", "END", "STOP", "###", "---", "extra"},
				User:    "app_1:alice@example.com",
				Dropped: []string{"temperature"},
			},
		},
		{
			name:  "json_schema",
			model: "claude-haiku-5-5",
			req: core.Request{
				Messages: []core.Message{msg("user", text("Extract the order."))},
				ResponseFormat: &core.ResponseFormat{Type: "json_schema", Name: "order", Strict: true, Schema: json.RawMessage(`{
					"type": "object",
					"title": "Order",
					"properties": {
						"reasoning": {"type": "string", "maxLength": 2000},
						"id": {"type": "string", "pattern": "^(?!tmp)[A-Z]{3}-\\d+$", "format": "uuid"},
						"email": {"type": "string", "format": "email"},
						"site": {"type": "string", "format": "uri-reference", "description": "Shop URL"},
						"qty": {"type": "integer", "minimum": 1, "maximum": 99},
						"items": {"type": "array", "minItems": 2, "maxItems": 10, "items": {"$ref": "#/$defs/item"}},
						"tags": {"type": "array", "minItems": 1, "items": {"type": "string", "pattern": "^[a-z]+$"}},
						"payment": {"oneOf": [
							{"type": "object", "properties": {"card": {"type": "string", "minLength": 16}}},
							{"type": "object", "properties": {"iban": {"type": "string"}}, "additionalProperties": true}
						]},
						"note": {"not": {"type": "null"}},
						"meta": {"type": "object", "additionalProperties": {"type": "string"}}
					},
					"required": ["id"],
					"$defs": {
						"item": {"type": "object", "properties": {"sku": {"type": "string"}, "price": {"type": "number", "exclusiveMinimum": 0, "multipleOf": 0.01}}}
					}
				}`)},
				ReasoningEffort: "minimal",
			},
		},
		{
			name:  "forced_tool_opus",
			model: "claude-opus-5-5",
			req: core.Request{
				Messages:          []core.Message{msg("system", text("Sys.")), msg("user", text("Weather in Rome?"))},
				Tools:             []core.Tool{weatherTool},
				ToolChoice:        "function:get.weather",
				ParallelToolCalls: ptr(false),
				ResponseFormat:    &core.ResponseFormat{Type: "json_object"},
			},
		},
		{
			name:  "required_fable",
			model: "claude-fable-5-2",
			req: core.Request{
				Messages:   []core.Message{msg("user", text("Do something."))},
				Tools:      []core.Tool{weatherTool, timeTool},
				ToolChoice: "required",
			},
		},
		{
			name:  "forced_tool_haiku",
			model: "claude-haiku-5-5",
			req: core.Request{
				Messages:          []core.Message{msg("user", text("Weather in Rome?"))},
				Tools:             []core.Tool{weatherTool, {Name: "noop", Strict: true}},
				ToolChoice:        "function:get.weather",
				ParallelToolCalls: ptr(false),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req
			w, _, err := buildRequest(tc.model, &req, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := marshalNoEscape(w)
			if err != nil {
				t.Fatal(err)
			}
			var pretty bytes.Buffer
			if err := json.Indent(&pretty, got, "", "  "); err != nil {
				t.Fatal(err)
			}
			pretty.WriteByte('\n')
			path := filepath.Join("testdata", "translate", tc.name+".json")
			if *update {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, pretty.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update to create)", err)
			}
			if !bytes.Equal(pretty.Bytes(), want) {
				t.Errorf("translation mismatch for %s\n--- got\n%s\n--- want\n%s", path, pretty.Bytes(), want)
			}
		})
	}
}

func TestTranslatePrefillDropped(t *testing.T) {
	req := core.Request{Messages: []core.Message{msg("user", text("hi")), msg("assistant", text("Sure,"))}, Dropped: []string{"seed"}}
	for range 3 { // failover re-opens the same request
		if _, _, err := buildRequest("claude-sonnet-5-5", &req, nil); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(req.Dropped, []string{"seed", "assistant_prefill"}) {
		t.Fatalf("Dropped = %v", req.Dropped)
	}

	// A trailing assistant turn with only tool calls is not prefill; it gets synthetic results.
	req = core.Request{Messages: []core.Message{msg("user", text("hi")), {Role: "assistant", ToolCalls: []core.ToolCall{{ID: "c1", Name: "f"}}}}}
	w, _, _ := buildRequest("claude-haiku-5-5", &req, nil)
	if len(req.Dropped) != 0 {
		t.Fatalf("Dropped = %v", req.Dropped)
	}
	last := w.Messages[len(w.Messages)-1]
	if last.Role != "user" || len(last.Content) != 2 || last.Content[0].Type != "tool_result" || last.Content[0].ToolUseID != "c1" || last.Content[1].Text != "Continue." {
		t.Fatalf("last message = %+v", last)
	}
}

func TestTranslateEdgeCases(t *testing.T) {
	cases := []struct {
		name  string
		model string
		req   core.Request
		check func(t *testing.T, w *wireRequest)
	}{
		{"no messages", "claude-haiku-5-5", core.Request{Messages: []core.Message{msg("system", text("only system"))}}, func(t *testing.T, w *wireRequest) {
			if w.System != "only system" || len(w.Messages) != 1 || w.Messages[0].Content[0].Text != "." {
				t.Fatalf("%+v", w)
			}
		}},
		{"no tools means no tool_choice", "claude-haiku-5-5", core.Request{Messages: []core.Message{msg("user", text("x"))}, ToolChoice: "required"}, func(t *testing.T, w *wireRequest) {
			if w.ToolChoice != nil || w.System != "" {
				t.Fatalf("%+v", w)
			}
		}},
		{"auto parallel default", "claude-haiku-5-5", core.Request{Messages: []core.Message{msg("user", text("x"))}, Tools: []core.Tool{timeTool}, ParallelToolCalls: ptr(true)}, func(t *testing.T, w *wireRequest) {
			if *w.ToolChoice != (wireToolChoice{Type: "auto"}) {
				t.Fatalf("%+v", w.ToolChoice)
			}
		}},
		{"required on haiku is any", "claude-haiku-5-5", core.Request{Messages: []core.Message{msg("user", text("x"))}, Tools: []core.Tool{timeTool}, ToolChoice: "required"}, func(t *testing.T, w *wireRequest) {
			if *w.ToolChoice != (wireToolChoice{Type: "any"}) || w.System != "" {
				t.Fatalf("%+v", w.ToolChoice)
			}
		}},
		{"required on sonnet 5.5 is instructed", "claude-sonnet-5-5", core.Request{Messages: []core.Message{msg("user", text("x"))}, Tools: []core.Tool{timeTool}, ToolChoice: "required"}, func(t *testing.T, w *wireRequest) {
			if *w.ToolChoice != (wireToolChoice{Type: "auto"}) || w.System != anyToolPrompt {
				t.Fatalf("%+v %q", w.ToolChoice, w.System)
			}
		}},
		{"mythos named", "claude-mythos-5", core.Request{Messages: []core.Message{msg("user", text("x"))}, Tools: []core.Tool{timeTool}, ToolChoice: "function:get_time"}, func(t *testing.T, w *wireRequest) {
			if w.ToolChoice.Type != "auto" || w.System != "You must call the `get_time` tool." {
				t.Fatalf("%+v %q", w.ToolChoice, w.System)
			}
		}},
		{"opus 5 accepts forcing", "claude-opus-5", core.Request{Messages: []core.Message{msg("user", text("x"))}, Tools: []core.Tool{timeTool}, ToolChoice: "function:get_time"}, func(t *testing.T, w *wireRequest) {
			if *w.ToolChoice != (wireToolChoice{Type: "tool", Name: "get_time"}) {
				t.Fatalf("%+v", w.ToolChoice)
			}
		}},
		{"json_schema without schema falls back to instruction", "claude-haiku-5-5", core.Request{Messages: []core.Message{msg("user", text("x"))}, ResponseFormat: &core.ResponseFormat{Type: "json_schema"}}, func(t *testing.T, w *wireRequest) {
			if w.OutputConfig != nil || w.System != jsonObjectPrompt {
				t.Fatalf("%+v %q", w.OutputConfig, w.System)
			}
		}},
		{"text format is a no-op", "claude-haiku-5-5", core.Request{Messages: []core.Message{msg("user", text("x"))}, ResponseFormat: &core.ResponseFormat{Type: "text"}}, func(t *testing.T, w *wireRequest) {
			if w.OutputConfig != nil || w.System != "" {
				t.Fatalf("%+v", w)
			}
		}},
		{"tool parameters default", "claude-haiku-5-5", core.Request{Messages: []core.Message{msg("user", text("x"))}, Tools: []core.Tool{{Name: "a"}, {Name: "b", Parameters: json.RawMessage("null")}}}, func(t *testing.T, w *wireRequest) {
			for _, tl := range w.Tools {
				if string(tl.InputSchema) != string(defaultParams) {
					t.Fatalf("%s", tl.InputSchema)
				}
			}
		}},
		{"tool image result", "claude-haiku-5-5", core.Request{Messages: []core.Message{
			msg("user", text("x")),
			{Role: "assistant", ToolCalls: []core.ToolCall{{ID: "c", Name: "shot", Arguments: "{}"}}},
			{Role: "tool", ToolCallID: "c", Parts: []core.Part{text("screenshot"), {Type: "image", Image: &core.Image{MediaType: "image/png", Data: pngBytes}}}},
		}}, func(t *testing.T, w *wireRequest) {
			blocks, ok := w.Messages[2].Content[0].Content.([]wireBlock)
			if !ok || len(blocks) != 2 || blocks[1].Type != "image" {
				t.Fatalf("%+v", w.Messages[2])
			}
		}},
		{"tool history without tools declares uncallable stubs", "claude-sonnet-5-5", core.Request{Messages: []core.Message{
			msg("user", text("x")),
			{Role: "assistant", ToolCalls: []core.ToolCall{{ID: "c1", Name: "get.weather", Arguments: "{}"}, {ID: "c2", Name: "get.weather", Arguments: "{}"}}},
			toolMsg("c1", "sunny"), toolMsg("c2", "rain"),
			{Role: "assistant", ToolCalls: []core.ToolCall{{ID: "c3", Name: "get_time", Arguments: "{}"}}},
			toolMsg("c3", "noon"),
			msg("user", text("summarize")),
		}}, func(t *testing.T, w *wireRequest) {
			names := []string{}
			for _, tl := range w.Tools {
				names = append(names, tl.Name)
				if string(tl.InputSchema) != string(defaultParams) || tl.Strict {
					t.Errorf("stub %+v", tl)
				}
			}
			if !slices.Equal(names, []string{"get_weather", "get_time"}) || *w.ToolChoice != (wireToolChoice{Type: "none"}) {
				t.Fatalf("tools %v choice %+v", names, w.ToolChoice)
			}
		}},
		{"no tool history, no stubs", "claude-haiku-5-5", core.Request{Messages: []core.Message{msg("user", text("x"))}}, func(t *testing.T, w *wireRequest) {
			if w.Tools != nil || w.ToolChoice != nil {
				t.Fatalf("%+v", w)
			}
		}},
		{"recursive json_schema falls back to instruction", "claude-haiku-5-5", core.Request{Messages: []core.Message{msg("user", text("x"))},
			ResponseFormat: &core.ResponseFormat{Type: "json_schema", Schema: json.RawMessage(`{"type":"object","properties":{"children":{"type":"array","items":{"$ref":"#"}}}}`)}},
			func(t *testing.T, w *wireRequest) {
				if w.OutputConfig != nil || !strings.HasPrefix(w.System, jsonObjectPrompt) || !strings.Contains(w.System, `"$ref":"#"`) {
					t.Fatalf("%+v %q", w.OutputConfig, w.System)
				}
			}},
		{"recursive strict tool is sent non-strict", "claude-haiku-5-5", core.Request{Messages: []core.Message{msg("user", text("x"))},
			Tools: []core.Tool{{Name: "tree", Strict: true, Parameters: json.RawMessage(`{"$defs":{"N":{"type":"object","properties":{"k":{"$ref":"#/$defs/N"}}}},"$ref":"#/$defs/N"}`)}}},
			func(t *testing.T, w *wireRequest) {
				if w.Tools[0].Strict || !strings.Contains(string(w.Tools[0].InputSchema), `"$ref":"#/$defs/N"`) {
					t.Fatalf("%+v", w.Tools[0])
				}
			}},
		{"id collisions stay distinct", "claude-haiku-5-5", core.Request{Messages: []core.Message{
			msg("user", text("x")),
			{Role: "assistant", ToolCalls: []core.ToolCall{{ID: "a.b", Name: "f"}, {ID: "a:b", Name: "f"}, {ID: "a_b", Name: "f"}}},
			toolMsg("a:b", "2"), toolMsg("a.b", "1"), toolMsg("a_b", "3"),
		}}, func(t *testing.T, w *wireRequest) {
			uses, results := w.Messages[1].Content, w.Messages[2].Content
			seen := map[string]bool{}
			for _, u := range uses {
				seen[u.ID] = true
			}
			if len(seen) != 3 || results[0].ToolUseID != uses[1].ID || results[1].ToolUseID != uses[0].ID || results[2].ToolUseID != uses[2].ID {
				t.Fatalf("uses %+v results %+v", uses, results)
			}
			if uses[0].ID != "a_b" {
				t.Fatalf("first id should be plain replacement, got %q", uses[0].ID)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _, err := buildRequest(tc.model, &tc.req, nil)
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, w)
		})
	}
}

func TestStrictToolLimit(t *testing.T) {
	var req core.Request
	req.Messages = []core.Message{msg("user", text("x"))}
	for i := range 25 {
		req.Tools = append(req.Tools, core.Tool{Name: "t" + strings.Repeat("x", i), Strict: true,
			Parameters: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer","minimum":0}}}`)})
	}
	w, _, err := buildRequest("claude-haiku-5-5", &req, nil)
	if err != nil {
		t.Fatal(err)
	}
	strict := 0
	for i, tl := range w.Tools {
		if tl.Strict {
			strict++
			if !strings.Contains(string(tl.InputSchema), `"additionalProperties":false`) || strings.Contains(string(tl.InputSchema), "minimum\":") {
				t.Errorf("strict tool %d schema not sanitized: %s", i, tl.InputSchema)
			}
		} else if i < maxStrictTools {
			t.Errorf("tool %d lost strict", i)
		}
	}
	if strict != maxStrictTools {
		t.Fatalf("strict = %d", strict)
	}
}

func TestMaxTokens(t *testing.T) {
	cases := []struct {
		model string
		in    int
		want  int
	}{
		{"claude-opus-5-5", 0, 32000},
		{"claude-sonnet-5-5", 0, 32000},
		{"claude-haiku-5-5", 0, 16000},
		{"claude-fable-5-2", 0, 8192},
		{"claude-haiku-5-5", 100, 100},
		{"claude-opus-5-5", 500000, 128000},
	}
	for _, c := range cases {
		if got := maxTokens(c.model, c.in); got != c.want {
			t.Errorf("maxTokens(%q, %d) = %d, want %d", c.model, c.in, got, c.want)
		}
	}
}

func TestEffort(t *testing.T) {
	for in, want := range map[string]string{"": "", "none": "low", "minimal": "low", "low": "low", "medium": "medium", "high": "high", "xhigh": "xhigh", "max": "max", "bogus": ""} {
		req := core.Request{Messages: []core.Message{msg("user", text("x"))}, ReasoningEffort: in}
		w, _, _ := buildRequest("claude-opus-5-5", &req, nil)
		got := ""
		if w.OutputConfig != nil {
			got = w.OutputConfig.Effort
		}
		if got != want {
			t.Errorf("effort %q -> %q, want %q", in, got, want)
		}
	}
}

func TestSanitizeName(t *testing.T) {
	for in, want := range map[string]string{"call_abc-1": "call_abc-1", "a.b:c|d e": "a_b_c_d_e", "": "_", "émoji": "__moji", "toolu_01X": "toolu_01X"} {
		if got := sanitizeName(in); got != want {
			t.Errorf("sanitizeName(%q) = %q, want %q", in, got, want)
		}
	}
	m := newNameMap()
	a, b := m.get("x.y"), m.get("x.y")
	if a != b || m.original(a) != "x.y" || m.original("unknown") != "unknown" {
		t.Fatalf("map not stable: %q %q", a, b)
	}
}

func TestInvalidResponseSchema(t *testing.T) {
	req := core.Request{Messages: []core.Message{msg("user", text("x"))}, ResponseFormat: &core.ResponseFormat{Type: "json_schema", Schema: json.RawMessage(`{"type":`)}}
	_, _, err := buildRequest("claude-haiku-5-5", &req, nil)
	ue, ok := err.(*core.UpstreamError)
	if !ok || ue.Kind != core.ErrClient || ue.Param != "response_format" {
		t.Fatalf("err = %#v", err)
	}
}
