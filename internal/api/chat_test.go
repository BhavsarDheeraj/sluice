package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	tu "github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

func TestChatNonStreamShape(t *testing.T) {
	for _, tc := range []struct {
		name, model, provider, alias string
	}{
		{"anthropic alias", "balanced", "anthropic", "balanced"},
		{"default resolves to app default", "default", "anthropic", "balanced"},
		{"other alias kept as sent", "fast", "anthropic", "fast"},
		{"openai direct ref", "openai/gpt-6.1-terra", "openai", "openai/gpt-6.1-terra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			if tc.provider == "openai" {
				if _, err := e.st.UpdateApp(t.Context(), e.app.ID, appModels("balanced", "openai/*")); err != nil {
					t.Fatal(err)
				}
			}
			e.up.Enqueue(tc.provider, tu.Text("Hello ", "world").WithUsage(tu.Usage{InputTokens: 10, OutputTokens: 2}))
			resp := e.post("/v1/chat/completions", chatReq(map[string]any{"model": tc.model}))
			if resp.StatusCode != 200 {
				t.Fatalf("status %d: %v", resp.StatusCode, jsonOf(t, resp))
			}
			if got := resp.Header.Get("X-Gateway-Upstream"); got != tc.provider {
				t.Errorf("x-gateway-upstream = %q", got)
			}
			if id := resp.Header.Get("X-Request-Id"); !strings.HasPrefix(id, "chatcmpl-") || len(id) != len("chatcmpl-")+24 {
				t.Errorf("request id %q", id)
			}
			m := jsonOf(t, resp)
			if m["object"] != "chat.completion" || m["model"] != tc.alias || m["system_fingerprint"] != "sluice" {
				t.Errorf("head: %v", m)
			}
			ch := m["choices"].([]any)[0].(map[string]any)
			msg := ch["message"].(map[string]any)
			want := map[string]any{"role": "assistant", "content": "Hello world", "refusal": nil, "annotations": []any{}}
			if !reflect.DeepEqual(msg, want) {
				t.Errorf("message = %v", msg)
			}
			if ch["finish_reason"] != "stop" || ch["logprobs"] != nil || ch["index"] != 0.0 {
				t.Errorf("choice = %v", ch)
			}
			u := m["usage"].(map[string]any)
			if u["prompt_tokens"] != 10.0 || u["completion_tokens"] != 2.0 || u["total_tokens"] != 12.0 {
				t.Errorf("usage = %v", u)
			}
			if _, ok := u["prompt_tokens_details"].(map[string]any)["cache_write_tokens"]; !ok {
				t.Errorf("usage details = %v", u)
			}
		})
	}
}

func appModels(models ...string) storeAppInput {
	return storeAppInput{AllowedModels: &models}
}

func TestChatStreamChunks(t *testing.T) {
	for _, includeUsage := range []bool{false, true} {
		t.Run(map[bool]string{false: "no usage", true: "include_usage"}[includeUsage], func(t *testing.T) {
			e := newEnv(t)
			e.up.Enqueue(tu.Anthropic, tu.Text("Hello ", "world").WithUsage(tu.Usage{InputTokens: 10, OutputTokens: 2}))
			body := chatReq(map[string]any{"stream": true})
			if includeUsage {
				body["stream_options"] = map[string]any{"include_usage": true}
			}
			resp := e.post("/v1/chat/completions", body)
			if resp.StatusCode != 200 {
				t.Fatalf("status %d", resp.StatusCode)
			}
			for k, v := range map[string]string{"Content-Type": "text/event-stream; charset=utf-8", "Cache-Control": "no-cache, no-transform", "X-Accel-Buffering": "no", "X-Gateway-Upstream": "anthropic"} {
				if got := resp.Header.Get(k); got != v {
					t.Errorf("%s = %q, want %q", k, got, v)
				}
			}
			evs := readSSE(t, resp.Body)
			if last := evs[len(evs)-1]; last.Data != "[DONE]" {
				t.Fatalf("last = %v", last)
			}
			evs = evs[:len(evs)-1]
			ids := map[any]bool{}
			var text strings.Builder
			var raw []map[string]any
			for _, ev := range evs {
				m := decode(t, ev.Data)
				raw = append(raw, m)
				ids[m["id"]] = true
				if m["object"] != "chat.completion.chunk" || m["system_fingerprint"] != "sluice" || m["model"] != "balanced" {
					t.Errorf("chunk head %v", m)
				}
				u, has := m["usage"]
				choices := m["choices"].([]any)
				if len(choices) == 0 {
					continue
				}
				if includeUsage != has || (has && u != nil) {
					t.Errorf("chunk usage key present=%v value=%v", has, u)
				}
				if c, ok := choices[0].(map[string]any)["delta"].(map[string]any)["content"].(string); ok {
					text.WriteString(c)
				}
			}
			if len(ids) != 1 {
				t.Errorf("ids = %v", ids)
			}
			first := raw[0]["choices"].([]any)[0].(map[string]any)
			if !reflect.DeepEqual(first["delta"], map[string]any{"role": "assistant", "content": ""}) || first["finish_reason"] != nil {
				t.Errorf("first chunk = %v", first)
			}
			if text.String() != "Hello world" {
				t.Errorf("text = %q", text.String())
			}
			n := len(raw) - 1
			if includeUsage {
				uc := raw[n]
				if !reflect.DeepEqual(uc["choices"], []any{}) || uc["usage"].(map[string]any)["total_tokens"] != 12.0 {
					t.Errorf("usage chunk = %v", uc)
				}
				n--
			}
			fin := raw[n]["choices"].([]any)[0].(map[string]any)
			if !reflect.DeepEqual(fin["delta"], map[string]any{}) || fin["finish_reason"] != "stop" {
				t.Errorf("final chunk = %v", fin)
			}
		})
	}
}

func TestChatToolCalls(t *testing.T) {
	tool := map[string]any{"type": "function", "function": map[string]any{"name": "get_weather",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}}}
	calls := []tu.ToolCall{
		{ID: "call_a", Name: "get_weather", Arguments: `{"city":"Pune"}`, Chunks: []string{`{"city":`, `"Pune"}`}},
		{ID: "call_b", Name: "get_weather", Arguments: `{"city":"Goa"}`},
	}
	for _, provider := range []string{tu.Anthropic, tu.OpenAI} {
		model := "balanced"
		if provider == tu.OpenAI {
			model = "openai/gpt-6.1-terra"
		}
		t.Run(provider+" stream", func(t *testing.T) {
			e := newEnv(t)
			_, _ = e.st.UpdateApp(t.Context(), e.app.ID, appModels("balanced", "openai/*"))
			e.up.Enqueue(provider, tu.ToolCalls(calls...))
			resp := e.post("/v1/chat/completions", chatReq(map[string]any{"model": model, "stream": true, "tools": []any{tool}}))
			evs := readSSE(t, resp.Body)
			type acc struct{ id, name, args string }
			got := map[int]*acc{}
			finish := ""
			for _, ev := range evs[:len(evs)-1] {
				ch := decode(t, ev.Data)["choices"].([]any)[0].(map[string]any)
				if f, ok := ch["finish_reason"].(string); ok {
					finish = f
				}
				d := ch["delta"].(map[string]any)
				tcs, ok := d["tool_calls"].([]any)
				if !ok {
					continue
				}
				if len(tcs) != 1 {
					t.Fatalf("tool_calls per chunk = %d", len(tcs))
				}
				tc := tcs[0].(map[string]any)
				i := int(tc["index"].(float64))
				fn := tc["function"].(map[string]any)
				if id, ok := tc["id"].(string); ok {
					if tc["type"] != "function" || fn["arguments"] != "" || got[i] != nil {
						t.Errorf("start chunk = %v", tc)
					}
					got[i] = &acc{id: id, name: fn["name"].(string)}
					continue
				}
				if _, hasName := fn["name"]; hasName || tc["type"] != nil {
					t.Errorf("args chunk carries more than arguments: %v", tc)
				}
				got[i].args += fn["arguments"].(string)
			}
			if finish != "tool_calls" || len(got) != 2 {
				t.Fatalf("finish %q, calls %v", finish, got)
			}
			for i, c := range calls {
				g := got[i]
				var a, b any
				_ = json.Unmarshal([]byte(g.args), &a)
				_ = json.Unmarshal([]byte(c.Arguments), &b)
				if g.name != c.Name || g.id == "" || !reflect.DeepEqual(a, b) {
					t.Errorf("call %d = %+v", i, g)
				}
			}
		})
		t.Run(provider+" non-stream", func(t *testing.T) {
			e := newEnv(t)
			_, _ = e.st.UpdateApp(t.Context(), e.app.ID, appModels("balanced", "openai/*"))
			e.up.Enqueue(provider, tu.ToolCalls(calls[0]))
			m := jsonOf(t, e.post("/v1/chat/completions", chatReq(map[string]any{"model": model, "tools": []any{tool}})))
			ch := m["choices"].([]any)[0].(map[string]any)
			msg := ch["message"].(map[string]any)
			if msg["content"] != nil || ch["finish_reason"] != "tool_calls" {
				t.Errorf("choice = %v", ch)
			}
			tc := msg["tool_calls"].([]any)[0].(map[string]any)
			if tc["type"] != "function" || tc["function"].(map[string]any)["name"] != "get_weather" {
				t.Errorf("tool call = %v", tc)
			}
		})
	}
}

func TestChatDroppedParams(t *testing.T) {
	e := newEnv(t)
	e.up.Enqueue(tu.Anthropic, tu.Text("ok"))
	resp := e.post("/v1/chat/completions", chatReq(map[string]any{
		"temperature": 0.2, "top_p": 0.9, "seed": 7, "metadata": map[string]any{"a": "b"}, "logit_bias": map[string]any{},
		"modalities": []string{"text"}, "store": false, "future_field": true,
	}))
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %v", resp.StatusCode, jsonOf(t, resp))
	}
	if got := resp.Header.Get("X-Gateway-Dropped-Params"); got != "temperature,top_p,seed,logit_bias,metadata,store,modalities" {
		t.Errorf("dropped = %q", got)
	}
	body := e.up.Requests(tu.Anthropic)[0].Body
	for _, k := range []string{"temperature", "top_p", "seed", "metadata"} {
		if k == "metadata" {
			if md, _ := body[k].(map[string]any); md["a"] != nil {
				t.Errorf("client metadata forwarded: %v", md)
			}
			continue
		}
		if _, ok := body[k]; ok {
			t.Errorf("%s forwarded upstream", k)
		}
	}
	resp.Body.Close()
	resp = e.post("/v1/chat/completions", chatReq(nil))
	if resp.Header.Get("X-Gateway-Dropped-Params") != "" {
		t.Error("dropped header set with nothing dropped")
	}
	resp.Body.Close()
}

func TestChatMaxTokensUserAndEffort(t *testing.T) {
	e := newEnv(t)
	e.up.Enqueue(tu.Anthropic, tu.Text("ok"))
	resp := e.post("/v1/chat/completions", chatReq(map[string]any{"max_tokens": 100, "max_completion_tokens": 300,
		"user": "someone@example.com", "reasoning_effort": "high", "stop": "END"}))
	resp.Body.Close()
	req := e.rt.lastReq(t)
	if req.MaxTokens != 300 || req.ReasoningEffort != "high" || !slices.Equal(req.Stop, []string{"END"}) {
		t.Errorf("req = %+v", req)
	}
	if req.User != e.app.ID+":someone@example.com" {
		t.Errorf("user = %q", req.User)
	}
	md, _ := e.up.Requests(tu.Anthropic)[0].Body["metadata"].(map[string]any)
	if uid, _ := md["user_id"].(string); uid == "" || strings.Contains(uid, "example.com") {
		t.Errorf("metadata.user_id = %v", md)
	}
}

func TestParseChat(t *testing.T) {
	text := func(s string) []core.Part { return []core.Part{{Type: "text", Text: s}} }
	call := func(id string) map[string]any {
		return map[string]any{"id": id, "type": "function", "function": map[string]any{"name": "f", "arguments": "{}"}}
	}
	fnTool := map[string]any{"type": "function", "function": map[string]any{"name": "f"}}
	cases := []struct {
		name  string
		body  map[string]any
		check func(*testing.T, *chatInput)
	}{
		{"string content", chatReq(nil), func(t *testing.T, in *chatInput) {
			if !reflect.DeepEqual(in.Req.Messages, []core.Message{{Role: "user", Parts: text("Hello there")}}) {
				t.Errorf("%+v", in.Req.Messages)
			}
		}},
		{"parts, refusal and developer", chatReq(map[string]any{"messages": []any{
			map[string]any{"role": "developer", "content": []any{map[string]any{"type": "text", "text": "be brief"}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "a"}, map[string]any{"type": "text", "text": "b"}}},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "refusal", "refusal": "no"}}},
			map[string]any{"role": "assistant", "content": nil, "refusal": "nope"},
			map[string]any{"role": "user", "content": "c"},
		}}), func(t *testing.T, in *chatInput) {
			m := in.Req.Messages
			if len(m) != 5 || m[0].Role != "developer" || len(m[1].Parts) != 2 || m[2].Parts[0].Text != "no" || m[3].Parts[0].Text != "nope" {
				t.Errorf("%+v", m)
			}
		}},
		{"image parts pending", chatReq(map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "image_url", "image_url": "https://example.com/a.png"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA", "detail": "high"}},
		}}}}), func(t *testing.T, in *chatInput) {
			if len(in.images) != 2 || in.images[0].Image.URL != "https://example.com/a.png" {
				t.Errorf("%+v", in.images)
			}
		}},
		{"tool pairing repaired", chatReq(map[string]any{"tools": []any{fnTool}, "messages": []any{
			map[string]any{"role": "user", "content": "q"},
			map[string]any{"role": "assistant", "tool_calls": []any{call("c1"), call("c2")}},
			map[string]any{"role": "tool", "tool_call_id": "c2", "content": "r2"},
			map[string]any{"role": "tool", "tool_call_id": "zz", "content": "stray"},
			map[string]any{"role": "user", "content": "next"},
		}}), func(t *testing.T, in *chatInput) {
			m := in.Req.Messages
			roles := []string{}
			for _, x := range m {
				roles = append(roles, x.Role+":"+x.ToolCallID)
			}
			want := []string{"user:", "assistant:", "tool:c2", "tool:c1", "user:", "user:"}
			if !slices.Equal(roles, want) {
				t.Fatalf("roles = %v", roles)
			}
			if m[3].Parts[0].Text != "(no result)" || m[4].Parts[0].Text != "Tool result (zz):" || m[4].Parts[1].Text != "stray" {
				t.Errorf("%+v", m)
			}
		}},
		{"trailing unanswered call", chatReq(map[string]any{"messages": []any{
			map[string]any{"role": "user", "content": "q"},
			map[string]any{"role": "assistant", "content": "", "tool_calls": []any{call("c1")}},
		}}), func(t *testing.T, in *chatInput) {
			if m := in.Req.Messages; len(m) != 2 || len(m[1].ToolCalls) != 1 || m[1].ToolCalls[0].Arguments != "{}" {
				t.Errorf("%+v", m)
			}
		}},
		{"deprecated functions", chatReq(map[string]any{
			"functions":     []any{map[string]any{"name": "lookup", "parameters": map[string]any{"type": "object"}}},
			"function_call": map[string]any{"name": "lookup"},
			"messages": []any{
				map[string]any{"role": "user", "content": "q"},
				map[string]any{"role": "assistant", "content": nil, "function_call": map[string]any{"name": "lookup", "arguments": `{"a":1}`}},
				map[string]any{"role": "function", "name": "lookup", "content": "found"},
			},
		}), func(t *testing.T, in *chatInput) {
			m := in.Req.Messages
			if in.Req.ToolChoice != "function:lookup" || len(in.Req.Tools) != 1 || string(in.Req.Tools[0].Parameters) != `{"type":"object"}` {
				t.Errorf("tools %+v choice %q", in.Req.Tools, in.Req.ToolChoice)
			}
			if len(m) != 3 || m[1].ToolCalls[0].ID != "call_lookup" || m[2].Role != "tool" || m[2].ToolCallID != "call_lookup" {
				t.Errorf("%+v", m)
			}
		}},
		{"call id reused across turns", chatReq(map[string]any{"tools": []any{fnTool}, "messages": []any{
			map[string]any{"role": "user", "content": "q"},
			map[string]any{"role": "assistant", "tool_calls": []any{call("call_0")}},
			map[string]any{"role": "tool", "tool_call_id": "call_0", "content": "1"},
			map[string]any{"role": "assistant", "tool_calls": []any{call("call_0")}},
			map[string]any{"role": "tool", "tool_call_id": "call_0", "content": "2"},
		}}), func(t *testing.T, in *chatInput) {
			if got, want := pairing(in.Req.Messages), []string{"user", "assistant[call_0]", "tool:call_0=1", "assistant[call_0_2]", "tool:call_0_2=2"}; !slices.Equal(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
		}},
		{"deprecated functions API called twice", chatReq(map[string]any{
			"functions": []any{map[string]any{"name": "get_weather"}},
			"messages": []any{
				map[string]any{"role": "user", "content": "q"},
				map[string]any{"role": "assistant", "function_call": map[string]any{"name": "get_weather", "arguments": "{}"}},
				map[string]any{"role": "function", "name": "get_weather", "content": "sunny"},
				map[string]any{"role": "assistant", "content": "It is sunny."},
				map[string]any{"role": "user", "content": "and now?"},
				map[string]any{"role": "assistant", "function_call": map[string]any{"name": "get_weather", "arguments": "{}"}},
				map[string]any{"role": "function", "name": "get_weather", "content": "rain"},
			},
		}), func(t *testing.T, in *chatInput) {
			want := []string{"user", "assistant[call_get_weather]", "tool:call_get_weather=sunny", "assistant", "user",
				"assistant[call_get_weather_2]", "tool:call_get_weather_2=rain"}
			if got := pairing(in.Req.Messages); !slices.Equal(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
		}},
		{"duplicate id within one turn", chatReq(map[string]any{"tools": []any{fnTool}, "messages": []any{
			map[string]any{"role": "user", "content": "q"},
			map[string]any{"role": "assistant", "tool_calls": []any{call("x"), call("x")}},
			map[string]any{"role": "tool", "tool_call_id": "x", "content": "a"},
			map[string]any{"role": "tool", "tool_call_id": "x", "content": "b"},
		}}), func(t *testing.T, in *chatInput) {
			if got, want := pairing(in.Req.Messages), []string{"user", "assistant[x x_2]", "tool:x=a", "tool:x_2=b"}; !slices.Equal(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
		}},
		{"tool defaults and choice", chatReq(map[string]any{"tools": []any{fnTool}, "tool_choice": "required", "parallel_tool_calls": false}), func(t *testing.T, in *chatInput) {
			if string(in.Req.Tools[0].Parameters) != `{"type":"object","properties":{}}` || in.Req.ToolChoice != "required" || *in.Req.ParallelToolCalls {
				t.Errorf("%+v", in.Req)
			}
		}},
		{"tool_choice without tools is dropped", chatReq(map[string]any{"tool_choice": "auto"}), func(t *testing.T, in *chatInput) {
			if in.Req.ToolChoice != "" {
				t.Errorf("%q", in.Req.ToolChoice)
			}
		}},
		{"json_schema", chatReq(map[string]any{"response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{
			"name": "city", "strict": true, "schema": map[string]any{"type": "object"}}}}), func(t *testing.T, in *chatInput) {
			rf := in.Req.ResponseFormat
			if rf.Type != "json_schema" || rf.Name != "city" || !rf.Strict || string(rf.Schema) != `{"type":"object"}` {
				t.Errorf("%+v", rf)
			}
		}},
		{"prompt_cache_key accepted", chatReq(map[string]any{"prompt_cache_key": "tenant-7"}), func(t *testing.T, in *chatInput) {
			if in.CacheKey != "tenant-7" || slices.Contains(in.Req.Dropped, "prompt_cache_key") {
				t.Errorf("%+v", in)
			}
		}},
		{"stream options and safety_identifier", chatReq(map[string]any{"stream": true, "stream_options": map[string]any{"include_usage": true}, "safety_identifier": "u9"}), func(t *testing.T, in *chatInput) {
			if !in.Stream || !in.IncludeUsage || !in.Req.Stream || in.User != "u9" {
				t.Errorf("%+v", in)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.body)
			in, err := parseChat(raw)
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, in)
		})
	}
}

func TestParseChatRejects(t *testing.T) {
	fn := func(name string) map[string]any {
		return map[string]any{"type": "function", "function": map[string]any{"name": name}}
	}
	cases := []struct {
		name, code, param string
		body              any
	}{
		{"not an object", "invalid_json", "", []int{1}},
		{"missing model", "missing_required_parameter", "model", map[string]any{"messages": msgs}},
		{"no messages", "invalid_value", "messages", chatReq(map[string]any{"messages": []any{}})},
		{"n=2", "unsupported_parameter", "n", chatReq(map[string]any{"n": 2})},
		{"audio modality", "unsupported_parameter", "modalities", chatReq(map[string]any{"modalities": []string{"text", "audio"}})},
		{"bad role", "invalid_value", "messages[0].role", chatReq(map[string]any{"messages": []any{map[string]any{"role": "robot", "content": "x"}}})},
		{"bad part", "unsupported_parameter", "messages[0].content[0].type", chatReq(map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_audio"}}}}})},
		{"assistant image", "unsupported_parameter", "messages[0].content[0].type", chatReq(map[string]any{"messages": []any{map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "image_url", "image_url": "https://x/y.png"}}}}})},
		{"custom tool", "unsupported_parameter", "tools[0].type", chatReq(map[string]any{"tools": []any{map[string]any{"type": "web_search"}}})},
		{"duplicate tools", "unsupported_parameter", "tools[1].function.name", chatReq(map[string]any{"tools": []any{fn("a"), fn("a")}})},
		{"unknown forced tool", "invalid_value", "tool_choice", chatReq(map[string]any{"tools": []any{fn("a")}, "tool_choice": map[string]any{"type": "function", "function": map[string]any{"name": "b"}}})},
		{"bad response format", "invalid_value", "response_format.type", chatReq(map[string]any{"response_format": map[string]any{"type": "yaml"}})},
		{"bad effort", "invalid_value", "reasoning_effort", chatReq(map[string]any{"reasoning_effort": "extreme"})},
		{"negative max_tokens", "invalid_value", "max_tokens", chatReq(map[string]any{"max_tokens": -1})},
		{"stream as string", "invalid_type", "stream", chatReq(map[string]any{"stream": "true"})},
		{"too many images", "invalid_image", "messages", chatReq(map[string]any{"messages": []any{map[string]any{"role": "user", "content": manyImages(101)}}})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.body)
			_, err := parseChat(raw)
			ge, ok := err.(*core.GatewayError)
			if !ok {
				t.Fatalf("err = %v", err)
			}
			if ge.Status != 400 || ge.Code != tc.code || ge.Param != tc.param {
				t.Errorf("got %d %s %q: %s", ge.Status, ge.Code, ge.Param, ge.Message)
			}
		})
	}
}

func manyImages(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = map[string]any{"type": "image_url", "image_url": "data:image/png;base64,AAAA"}
	}
	return out
}

func TestChatInlineImage(t *testing.T) {
	e := newEnv(t)
	e.up.Enqueue(tu.Anthropic, tu.Text("a dot"))
	resp := e.post("/v1/chat/completions", chatReq(map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "text", "text": "Describe this"},
		map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + pngB64}},
	}}}}))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %v", resp.StatusCode, jsonOf(t, resp))
	}
	resp.Body.Close()
	p := e.rt.lastReq(t).Messages[0].Parts[1]
	if p.Image == nil || p.Image.MediaType != "image/png" || len(p.Image.Data) == 0 || p.Image.URL != "" {
		t.Errorf("image part = %+v", p.Image)
	}
	resp = e.post("/v1/chat/completions", chatReq(map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "image_url", "image_url": "data:image/jpeg;base64," + pngB64}}}}}))
	if resp.StatusCode != 400 || errCode(t, resp) != "invalid_image" {
		t.Errorf("mismatched image accepted: %d", resp.StatusCode)
	}
}

// pairing renders messages as role[call ids] or tool:id=text for tool-pairing checks.
func pairing(ms []core.Message) []string {
	var out []string
	for _, m := range ms {
		s := m.Role
		switch {
		case m.Role == "tool":
			s += ":" + m.ToolCallID + "=" + m.Parts[0].Text
		case len(m.ToolCalls) > 0:
			ids := []string{}
			for _, c := range m.ToolCalls {
				ids = append(ids, c.ID)
			}
			s += "[" + strings.Join(ids, " ") + "]"
		}
		out = append(out, s)
	}
	return out
}
