package api

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	tu "github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

var lookupTool = map[string]any{"type": "function", "name": "lookup_project", "parameters": map[string]any{
	"type": "object", "properties": map[string]any{"project_id": map[string]any{"type": "integer"}},
	"required": []any{"project_id"}, "additionalProperties": false,
}}

func convert(t *testing.T, body map[string]any) (*chatInput, *respMeta) {
	t.Helper()
	raw, _ := json.Marshal(body)
	chat, meta, _, err := responsesToChat(raw)
	if err != nil {
		t.Fatal(err)
	}
	in, err := parseChat(chat)
	if err != nil {
		t.Fatal(err)
	}
	return in, meta
}

func roles(ms []core.Message) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Role)
	}
	return out
}

// Agent frameworks replay every field the SDK puts on output items; those are
// consumed and function calls survive.
func TestResponsesReplayFields(t *testing.T) {
	in, meta := convert(t, map[string]any{
		"model": "balanced", "store": false, "include": []any{"reasoning.encrypted_content"},
		"reasoning": map[string]any{"effort": "high"}, "max_output_tokens": 1200, "tools": []any{lookupTool},
		"input": []any{
			map[string]any{"role": "user", "content": "Look up project 1032."},
			map[string]any{"type": "reasoning", "id": "rs_1", "encrypted_content": "opaque", "caller": map[string]any{"type": "direct"}},
			map[string]any{"type": "message", "role": "assistant", "phase": "commentary", "content": []any{map[string]any{
				"type": "output_text", "text": "I will look that up.", "annotations": []any{}, "logprobs": nil}}, "caller": nil},
			map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "lookup_project", "arguments": `{"project_id":1032}`,
				"status": "completed", "caller": map[string]any{"type": "direct"}, "namespace": nil},
			map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "Project found.", "caller": map[string]any{"type": "program", "caller_id": "agent-1"}},
		},
	})
	m := in.Req.Messages
	if !slices.Equal(roles(m), []string{"user", "assistant", "tool"}) {
		t.Fatalf("roles = %v", roles(m))
	}
	if m[1].Parts[0].Text != "I will look that up." || m[1].ToolCalls[0].ID != "call_1" || m[1].ToolCalls[0].Arguments != `{"project_id":1032}` {
		t.Errorf("assistant = %+v", m[1])
	}
	if m[2].ToolCallID != "call_1" || m[2].Parts[0].Text != "Project found." {
		t.Errorf("tool = %+v", m[2])
	}
	if in.Req.MaxTokens != 1200 || in.Req.ReasoningEffort != "high" || len(in.Req.Tools) != 1 || in.Model != "balanced" {
		t.Errorf("req = %+v", in.Req)
	}
	if *meta.Effort != "high" || *meta.MaxOutputTokens != 1200 {
		t.Errorf("meta = %+v", meta)
	}
}

func TestResponsesConversion(t *testing.T) {
	cases := []struct {
		name  string
		body  map[string]any
		check func(*testing.T, *chatInput, *respMeta)
	}{
		{"string input with instructions", map[string]any{"model": "m", "input": "Hi", "instructions": "Be terse."},
			func(t *testing.T, in *chatInput, meta *respMeta) {
				m := in.Req.Messages
				if !slices.Equal(roles(m), []string{"developer", "user"}) || m[0].Parts[0].Text != "Be terse." || *meta.Instructions != "Be terse." {
					t.Errorf("%+v", m)
				}
			}},
		{"final_answer phase and logprobs", map[string]any{"model": "m", "input": []any{
			map[string]any{"role": "user", "content": "Say hello."},
			map[string]any{"type": "message", "role": "assistant", "phase": "final_answer", "content": []any{map[string]any{
				"type": "output_text", "text": "Hello.", "annotations": []any{},
				"logprobs": []any{map[string]any{"token": "Hello", "logprob": -0.1}}}}},
		}}, func(t *testing.T, in *chatInput, _ *respMeta) {
			if in.Req.Messages[1].Parts[0].Text != "Hello." {
				t.Errorf("%+v", in.Req.Messages)
			}
		}},
		{"parallel function calls merge into one assistant turn", map[string]any{"model": "m", "input": []any{
			map[string]any{"role": "user", "content": "q"},
			map[string]any{"type": "function_call", "call_id": "a", "name": "f", "arguments": "{}"},
			map[string]any{"type": "function_call", "id": "b", "name": "f", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": "a", "output": []any{map[string]any{"type": "input_text", "text": "ra"}}},
			map[string]any{"type": "function_call_output", "call_id": "b", "output": "rb"},
		}}, func(t *testing.T, in *chatInput, _ *respMeta) {
			m := in.Req.Messages
			if !slices.Equal(roles(m), []string{"user", "assistant", "tool", "tool"}) || len(m[1].ToolCalls) != 2 || m[1].ToolCalls[1].ID != "b" {
				t.Errorf("%+v", m)
			}
		}},
		{"input_image and system", map[string]any{"model": "m", "input": []any{
			map[string]any{"role": "system", "content": "sys"},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "see"},
				map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + pngB64, "detail": "high"}}},
		}}, func(t *testing.T, in *chatInput, _ *respMeta) {
			if len(in.images) != 1 || in.Req.Messages[0].Role != "system" {
				t.Errorf("%+v", in.Req.Messages)
			}
		}},
		{"text format, tool choice and user", map[string]any{"model": "m", "input": "x", "tools": []any{lookupTool},
			"tool_choice": map[string]any{"type": "function", "name": "lookup_project"}, "parallel_tool_calls": false,
			"safety_identifier": "u-7", "text": map[string]any{"format": map[string]any{"type": "json_schema", "name": "out",
				"schema": map[string]any{"type": "object"}, "strict": true}}},
			func(t *testing.T, in *chatInput, meta *respMeta) {
				rf := in.Req.ResponseFormat
				if in.Req.ToolChoice != "function:lookup_project" || *in.Req.ParallelToolCalls || in.User != "u-7" || rf.Name != "out" || !rf.Strict {
					t.Errorf("%+v %+v", in.Req, rf)
				}
				if meta.ParallelToolCalls || *meta.User != "u-7" || !strings.Contains(string(meta.TextFormat), `"json_schema"`) {
					t.Errorf("meta %+v", meta)
				}
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in, meta := convert(t, tc.body)
			tc.check(t, in, meta)
		})
	}
}

func TestResponsesRejects(t *testing.T) {
	cases := []struct {
		name, code, param string
		body              map[string]any
	}{
		{"previous_response_id", "unsupported_parameter", "previous_response_id", map[string]any{"model": "m", "input": "x", "previous_response_id": "resp_1"}},
		{"conversation", "unsupported_parameter", "conversation", map[string]any{"model": "m", "input": "x", "conversation": "conv_1"}},
		{"background", "unsupported_parameter", "background", map[string]any{"model": "m", "input": "x", "background": true}},
		{"store true", "unsupported_parameter", "store", map[string]any{"model": "m", "input": "x", "store": true}},
		{"namespace", "unsupported_parameter", "input[0].namespace", map[string]any{"model": "m", "input": []any{
			map[string]any{"type": "function_call", "call_id": "c", "name": "f", "arguments": "{}", "namespace": "crm"}}}},
		{"built-in tool", "unsupported_parameter", "tools[0].type", map[string]any{"model": "m", "input": "x", "tools": []any{map[string]any{"type": "file_search"}}}},
		{"two web searches", "invalid_value", "tools[1]", map[string]any{"model": "m", "input": "x", "tools": []any{map[string]any{"type": "web_search"}, map[string]any{"type": "web_search_preview"}}}},
		{"both domain lists", "invalid_value", "tools[0].filters", map[string]any{"model": "m", "input": "x", "tools": []any{map[string]any{"type": "web_search",
			"filters": map[string]any{"allowed_domains": []any{"a.com"}, "blocked_domains": []any{"b.com"}}}}}},
		{"bad context size", "invalid_value", "tools[0].search_context_size", map[string]any{"model": "m", "input": "x", "tools": []any{map[string]any{"type": "web_search", "search_context_size": "huge"}}}},
		{"bad location", "invalid_value", "tools[0].user_location.type", map[string]any{"model": "m", "input": "x", "tools": []any{map[string]any{"type": "web_search", "user_location": map[string]any{"type": "exact"}}}}},
		{"max_tool_calls zero", "invalid_value", "max_tool_calls", map[string]any{"model": "m", "input": "x", "max_tool_calls": 0, "tools": []any{map[string]any{"type": "web_search"}}}},
		{"web_search choice without tool", "invalid_value", "tool_choice", map[string]any{"model": "m", "input": "x", "tool_choice": map[string]any{"type": "web_search"}}},
		{"unknown item", "unsupported_parameter", "input[0].type", map[string]any{"model": "m", "input": []any{map[string]any{"type": "computer_call"}}}},
		{"bad role", "invalid_value", "input[0].role", map[string]any{"model": "m", "input": []any{map[string]any{"role": "tool", "content": "x"}}}},
		{"file id image", "unsupported_parameter", "input[0].content[0].file_id", map[string]any{"model": "m", "input": []any{map[string]any{"role": "user",
			"content": []any{map[string]any{"type": "input_image", "file_id": "file_1"}}}}}},
		{"bad format", "invalid_value", "text.format.type", map[string]any{"model": "m", "input": "x", "text": map[string]any{"format": map[string]any{"type": "xml"}}}},
		{"input number", "invalid_type", "input", map[string]any{"model": "m", "input": 3}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.body)
			_, _, _, err := responsesToChat(raw)
			ge, ok := err.(*core.GatewayError)
			if !ok || ge.Status != 400 || ge.Code != tc.code || ge.Param != tc.param {
				t.Fatalf("err = %#v", err)
			}
		})
	}
}

// Replayed SDK fields still produce a standard message.
func TestResponsesEndpointMessage(t *testing.T) {
	e := newEnv(t)
	e.up.Enqueue(tu.Anthropic, tu.Text("Hello from ", "the fixture.").WithUsage(tu.Usage{InputTokens: 4, OutputTokens: 5}))
	resp := e.post("/v1/responses", map[string]any{"model": "balanced", "input": "Say hello.", "store": false,
		"include": []any{"reasoning.encrypted_content"}, "reasoning": map[string]any{"effort": "high"}, "max_output_tokens": 512, "temperature": 0.3})
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %v", resp.StatusCode, jsonOf(t, resp))
	}
	if !strings.HasPrefix(resp.Header.Get("X-Request-Id"), "resp_") || resp.Header.Get("X-Gateway-Dropped-Params") != "temperature,include" {
		// include is reported so clients can see what was ignored.
		t.Errorf("headers %v", resp.Header)
	}
	m := jsonOf(t, resp)
	if m["object"] != "response" || m["status"] != "completed" || m["model"] != "balanced" || m["store"] != false || m["id"] != resp.Header.Get("X-Request-Id") {
		t.Errorf("head %v", m)
	}
	out := m["output"].([]any)
	if len(out) != 1 {
		t.Fatalf("output %v", out)
	}
	item := out[0].(map[string]any)
	if item["type"] != "message" || !strings.HasPrefix(item["id"].(string), "msg_") || item["role"] != "assistant" || item["status"] != "completed" {
		t.Errorf("item %v", item)
	}
	if txt := item["content"].([]any)[0].(map[string]any)["text"]; txt != "Hello from the fixture." {
		t.Errorf("text %v", txt)
	}
	u := m["usage"].(map[string]any)
	if u["input_tokens"] != 4.0 || u["output_tokens"] != 5.0 || u["total_tokens"] != 9.0 {
		t.Errorf("usage %v", u)
	}
	if r := m["reasoning"].(map[string]any); r["effort"] != "high" || m["max_output_tokens"] != 512.0 {
		t.Errorf("echo %v", m)
	}
}

// A function call survives item replay and the second round returns a final
// answer.
func TestResponsesToolRoundTrip(t *testing.T) {
	for _, provider := range []string{tu.Anthropic, tu.OpenAI} {
		t.Run(provider, func(t *testing.T) {
			e := newEnv(t)
			model := "balanced"
			if provider == tu.OpenAI {
				model = "openai/gpt-6.1-terra"
				_, _ = e.st.UpdateApp(t.Context(), e.app.ID, appModels("balanced", "openai/*"))
			}
			e.up.Enqueue(provider, tu.ToolCalls(tu.ToolCall{ID: "call_1032", Name: "lookup_project", Arguments: `{"project_id":1032}`}))
			e.up.Enqueue(provider, tu.Text("Project 1032 is available."))
			post := func(input any) map[string]any {
				resp := e.post("/v1/responses", map[string]any{"model": model, "input": input, "tools": []any{lookupTool}, "store": false,
					"include": []any{"reasoning.encrypted_content"}, "reasoning": map[string]any{"effort": "high"}, "max_output_tokens": 512})
				if resp.StatusCode != 200 {
					t.Fatalf("status %d: %v", resp.StatusCode, jsonOf(t, resp))
				}
				return jsonOf(t, resp)
			}
			first := post("Find project 1032.")
			var call map[string]any
			for _, it := range first["output"].([]any) {
				if it.(map[string]any)["type"] == "function_call" {
					call = it.(map[string]any)
				}
			}
			if call == nil || call["call_id"] == "" || call["arguments"] != `{"project_id":1032}` || !strings.HasPrefix(call["id"].(string), "fc_") {
				t.Fatalf("call %v", first["output"])
			}
			if provider == tu.Anthropic && call["call_id"] != "call_1032" {
				t.Errorf("call_id %v", call["call_id"])
			}
			second := post([]any{
				map[string]any{"role": "user", "content": "Find project 1032."},
				map[string]any{"type": "function_call", "id": call["id"], "call_id": call["call_id"], "name": call["name"], "arguments": call["arguments"],
					"status": "completed", "caller": nil, "namespace": nil},
				map[string]any{"type": "function_call_output", "call_id": call["call_id"], "output": "Project 1032 exists.",
					"caller": map[string]any{"type": "program", "caller_id": "agent-1"}},
			})
			txt := second["output"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"]
			if txt != "Project 1032 is available." {
				t.Errorf("second %v", second)
			}
			req := e.rt.lastReq(t)
			if !slices.Equal(roles(req.Messages), []string{"user", "assistant", "tool"}) || req.Messages[2].ToolCallID != call["call_id"] {
				t.Errorf("replayed %+v", req.Messages)
			}
		})
	}
}

// The streamed event sequence, with text followed by two tool calls: every
// item has its own output_index and sequence_number increases by one.
func TestResponsesStreamEvents(t *testing.T) {
	for _, provider := range []string{tu.Anthropic, tu.OpenAI} {
		t.Run(provider, func(t *testing.T) {
			e := newEnv(t)
			model := "balanced"
			if provider == tu.OpenAI {
				model = "openai/gpt-6.1-terra"
				_, _ = e.st.UpdateApp(t.Context(), e.app.ID, appModels("balanced", "openai/*"))
			}
			sc := tu.ToolCalls(
				tu.ToolCall{ID: "call_a", Name: "lookup_project", Arguments: `{"project_id":1}`, Chunks: []string{`{"project_id"`, `:1}`}},
				tu.ToolCall{ID: "call_b", Name: "lookup_project", Arguments: `{"project_id":2}`},
			)
			sc.Text = []string{"Checking ", "both."}
			e.up.Enqueue(provider, sc.WithUsage(tu.Usage{InputTokens: 7, OutputTokens: 3}))
			resp := e.post("/v1/responses", map[string]any{"model": model, "input": "Find 1 and 2", "tools": []any{lookupTool}, "stream": true})
			if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" {
				t.Fatalf("status %d %v", resp.StatusCode, resp.Header)
			}
			evs := readSSE(t, resp.Body)
			var types []string
			var done []map[string]any
			args := map[float64]string{}
			for i, ev := range evs {
				m := decode(t, ev.Data)
				if m["type"] != ev.Event {
					t.Errorf("event %q data type %v", ev.Event, m["type"])
				}
				if m["sequence_number"] != float64(i) {
					t.Errorf("event %d sequence_number %v", i, m["sequence_number"])
				}
				types = append(types, ev.Event)
				switch ev.Event {
				case "response.output_item.done":
					done = append(done, m)
				case "response.function_call_arguments.delta":
					args[m["output_index"].(float64)] += m["delta"].(string)
				}
			}
			want := []string{"response.created", "response.in_progress",
				"response.output_item.added", "response.content_part.added", "response.output_text.delta", "response.output_text.delta",
				"response.output_text.done", "response.content_part.done", "response.output_item.done",
				"response.output_item.added"}
			if !slices.Equal(types[:len(want)], want) {
				t.Fatalf("types = %v", types)
			}
			if types[len(types)-1] != "response.completed" {
				t.Fatalf("last = %v", types[len(types)-1])
			}
			if len(done) != 3 {
				t.Fatalf("items done = %d (%v)", len(done), types)
			}
			for i, d := range done {
				if d["output_index"] != float64(i) {
					t.Errorf("item %d output_index %v", i, d["output_index"])
				}
			}
			if args[1] != `{"project_id":1}` || args[2] != `{"project_id":2}` {
				t.Errorf("arg deltas %v", args)
			}
			final := decode(t, evs[len(evs)-1].Data)["response"].(map[string]any)
			out := final["output"].([]any)
			if final["status"] != "completed" || len(out) != 3 || final["usage"].(map[string]any)["total_tokens"] != 10.0 {
				t.Errorf("final %v", final)
			}
			for i, it := range out {
				if !reflect.DeepEqual(it, done[i]["item"]) {
					t.Errorf("output[%d] %v != done item %v", i, it, done[i]["item"])
				}
			}
			if out[2].(map[string]any)["arguments"] != `{"project_id":2}` {
				t.Errorf("call b %v", out[2])
			}
		})
	}
}

func TestResponsesIncomplete(t *testing.T) {
	e := newEnv(t)
	e.up.Enqueue(tu.Anthropic, tu.Text("partial").WithStop("max_tokens"))
	m := jsonOf(t, e.post("/v1/responses", map[string]any{"model": "balanced", "input": "go", "max_output_tokens": 16}))
	if m["status"] != "incomplete" || m["incomplete_details"].(map[string]any)["reason"] != "max_output_tokens" {
		t.Errorf("%v", m)
	}
}

func TestResponsesMidStreamError(t *testing.T) {
	e := newEnv(t)
	e.up.Enqueue(tu.Anthropic, tu.MidStreamError("partial ", "text"))
	resp := e.post("/v1/responses", map[string]any{"model": "balanced", "input": "go", "stream": true})
	evs := readSSE(t, resp.Body)
	n := len(evs)
	if n < 2 || evs[n-2].Event != "error" || evs[n-1].Event != "response.failed" {
		t.Fatalf("tail %v", evs[max(0, n-3):])
	}
	errEv := decode(t, evs[n-2].Data)
	failed := decode(t, evs[n-1].Data)["response"].(map[string]any)
	if errEv["code"] == "" || errEv["message"] == "" || failed["status"] != "failed" || failed["error"].(map[string]any)["code"] != errEv["code"] {
		t.Errorf("error %v failed %v", errEv, failed)
	}
	if rows := e.events(); len(rows) != 1 || rows[0].Status != 502 || rows[0].ErrorCode == "" {
		t.Errorf("usage rows %+v", rows)
	}
}
