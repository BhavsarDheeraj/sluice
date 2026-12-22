package testupstream

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

var (
	antH = map[string]string{"x-api-key": "sk-ant-test", "anthropic-version": "2023-06-01"}
	oaiH = map[string]string{"Authorization": "Bearer sk-test"}
)

type event struct {
	Name string
	Data map[string]any
}

func post(t *testing.T, s *Server, path string, h map[string]string, body any) *http.Response {
	t.Helper()
	b, ok := body.([]byte)
	if !ok {
		b, _ = json.Marshal(body)
	}
	req, _ := http.NewRequest("POST", s.URL()+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func readEvents(r io.Reader) ([]event, error) {
	br := bufio.NewReader(r)
	var evs []event
	var cur event
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			if err == io.EOF && line == "" {
				return evs, nil
			}
			return evs, err
		}
		line = strings.TrimRight(line, "\n")
		switch {
		case line == "":
			if cur.Name != "" {
				evs = append(evs, cur)
			}
			cur = event{}
		case strings.HasPrefix(line, "event: "):
			cur.Name = line[7:]
		case strings.HasPrefix(line, "data: "):
			if err := json.Unmarshal([]byte(line[6:]), &cur.Data); err != nil {
				return evs, err
			}
		}
	}
}

func mustEvents(t *testing.T, resp *http.Response) []event {
	t.Helper()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	evs, err := readEvents(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func readJSON(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatal(err)
	}
	return m
}

func get(m any, path ...any) any {
	for _, p := range path {
		switch k := p.(type) {
		case string:
			mm, _ := m.(map[string]any)
			m = mm[k]
		case int:
			a, _ := m.([]any)
			if k >= len(a) {
				return nil
			}
			m = a[k]
		}
	}
	return m
}

func antReq(extra map[string]any) map[string]any {
	b := map[string]any{"model": "claude-sonnet-5-5", "max_tokens": 1024, "stream": true,
		"messages": []any{map[string]any{"role": "user", "content": "hello world"}}}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

func oaiReq(extra map[string]any) map[string]any {
	b := map[string]any{"model": "gpt-6.1-terra", "stream": true, "store": false, "input": "hello world"}
	for k, v := range extra {
		b[k] = v
	}
	return b
}

type result struct {
	names []string
	text  string
	tools []ToolCall
	stop  string
	usage map[string]any
	final map[string]any
}

func collectAnt(evs []event) result {
	var r result
	toolAt := map[float64]int{}
	for _, e := range evs {
		r.names = append(r.names, e.Name)
		d := e.Data
		switch e.Name {
		case "content_block_start":
			if get(d, "content_block", "type") == "tool_use" {
				toolAt[d["index"].(float64)] = len(r.tools)
				r.tools = append(r.tools, ToolCall{ID: get(d, "content_block", "id").(string), Name: get(d, "content_block", "name").(string)})
			}
		case "content_block_delta":
			switch get(d, "delta", "type") {
			case "text_delta":
				r.text += get(d, "delta", "text").(string)
			case "input_json_delta":
				i := toolAt[d["index"].(float64)]
				r.tools[i].Arguments += get(d, "delta", "partial_json").(string)
			}
		case "message_delta":
			r.stop, _ = get(d, "delta", "stop_reason").(string)
			r.usage, _ = d["usage"].(map[string]any)
		}
	}
	return r
}

func collectOAI(t *testing.T, evs []event) result {
	t.Helper()
	var r result
	for i, e := range evs {
		r.names = append(r.names, e.Name)
		d := e.Data
		if d["type"] != e.Name {
			t.Errorf("event %q has type %v", e.Name, d["type"])
		}
		if int(d["sequence_number"].(float64)) != i {
			t.Errorf("event %d %s has sequence_number %v", i, e.Name, d["sequence_number"])
		}
		switch e.Name {
		case "response.output_text.delta", "response.refusal.delta":
			r.text += d["delta"].(string)
		case "response.output_item.added":
			if get(d, "item", "type") == "function_call" {
				r.tools = append(r.tools, ToolCall{ID: get(d, "item", "call_id").(string), Name: get(d, "item", "name").(string)})
			}
		case "response.function_call_arguments.delta":
			r.tools[len(r.tools)-1].Arguments += d["delta"].(string)
		case "response.completed", "response.incomplete", "response.failed":
			r.final = d["response"].(map[string]any)
			r.stop, _ = r.final["status"].(string)
			r.usage, _ = r.final["usage"].(map[string]any)
		}
	}
	return r
}

// ---------- Anthropic ----------

func TestAnthropicStreamGolden(t *testing.T) {
	s := New()
	defer s.Close()
	s.Enqueue(Anthropic, Text("Hi", " <there>").WithUsage(Usage{InputTokens: 10, OutputTokens: 3, CacheReadTokens: 5, CacheWriteTokens: 2}))
	resp := post(t, s, "/v1/messages", antH, antReq(nil))
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream; charset=utf-8" {
		t.Errorf("content-type %q", ct)
	}
	if resp.Header.Get("request-id") == "" || resp.Header.Get("anthropic-ratelimit-tokens-remaining") != "2399000" {
		t.Errorf("missing headers: %v", resp.Header)
	}
	b, _ := io.ReadAll(resp.Body)
	got := regexp.MustCompile(`msg_01[0-9A-Za-z]{22}`).ReplaceAllString(string(b), "msg_X")
	want := `event: message_start
data: {"type":"message_start","message":{"id":"msg_X","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"cache_creation_input_tokens":2,"cache_read_input_tokens":5,"output_tokens":1,"service_tier":"standard"}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: ping
data: {"type": "ping"}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" <there>"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":10,"cache_creation_input_tokens":2,"cache_read_input_tokens":5,"output_tokens":3}}

event: message_stop
data: {"type":"message_stop"}

`
	if got != want {
		t.Errorf("stream mismatch\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestAnthropicScripted(t *testing.T) {
	s := New()
	defer s.Close()

	s.Enqueue(Anthropic, ToolCalls(
		ToolCall{Name: "get_weather", Arguments: `{"city":"Paris"}`},
		ToolCall{ID: "toolu_fixed", Name: "lookup", Arguments: `{"q":"é"}`, Chunks: []string{`{"q":`, `"é"}`}},
	))
	r := collectAnt(mustEvents(t, post(t, s, "/v1/messages", antH, antReq(nil))))
	if r.stop != "tool_use" || len(r.tools) != 2 {
		t.Fatalf("got %+v", r)
	}
	if !strings.HasPrefix(r.tools[0].ID, "toolu_01") || r.tools[0].Arguments != `{"city":"Paris"}` || r.tools[0].Name != "get_weather" {
		t.Errorf("tool 0 = %+v", r.tools[0])
	}
	if r.tools[1].ID != "toolu_fixed" || r.tools[1].Arguments != `{"q":"é"}` {
		t.Errorf("tool 1 = %+v", r.tools[1])
	}

	s.Enqueue(Anthropic, Script{Thinking: "hmm", Text: []string{"a"}, Stop: "length"})
	evs := mustEvents(t, post(t, s, "/v1/messages", antH, antReq(nil)))
	r = collectAnt(evs)
	if r.text != "a" || r.stop != "max_tokens" || get(evs[1].Data, "content_block", "type") != "thinking" {
		t.Errorf("thinking script: %+v", r)
	}
	if get(evs[4].Data, "delta", "type") != "signature_delta" {
		t.Errorf("want signature_delta, got %v", evs[4].Data)
	}

	s.Enqueue(Anthropic, Script{Refusal: "I can't help with that."})
	r = collectAnt(mustEvents(t, post(t, s, "/v1/messages", antH, antReq(nil))))
	if r.text != "I can't help with that." || r.stop != "refusal" {
		t.Errorf("refusal: %+v", r)
	}
}

func TestAnthropicDefaults(t *testing.T) {
	weather := map[string]any{"name": "get_weather", "input_schema": map[string]any{"type": "object",
		"properties": map[string]any{"city": map[string]any{"type": "string"}, "days": map[string]any{"type": "integer", "minimum": 1}},
		"required":   []any{"city", "days"}}}
	other := map[string]any{"name": "other", "input_schema": map[string]any{"type": "object", "properties": map[string]any{}}}
	toolTurn := []any{
		map[string]any{"role": "user", "content": "weather?"},
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": map[string]any{}}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "sunny 20C"}}},
	}
	schema := map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"},
		"ok": map[string]any{"type": "boolean"}}, "required": []any{"name", "ok"}, "additionalProperties": false}

	tests := []struct {
		name     string
		extra    map[string]any
		text     string
		tool     string
		args     string
		stop     string
		wantJSON bool
	}{
		{name: "echo", text: "hello world", stop: "end_turn"},
		{name: "echo skips inlined system note", extra: map[string]any{"messages": []any{map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "real question"}, map[string]any{"type": "text", "text": "<system>\nbe brief\n</system>"}}}}},
			text: "real question", stop: "end_turn"},
		{name: "first tool", extra: map[string]any{"tools": []any{weather, other}}, tool: "get_weather", args: `{"city":"","days":1}`, stop: "tool_use"},
		{name: "tool_choice named", extra: map[string]any{"tools": []any{weather, other}, "tool_choice": map[string]any{"type": "tool", "name": "other"}, "model": "claude-haiku-5-5"},
			tool: "other", args: `{}`, stop: "tool_use"},
		{name: "system must-call", extra: map[string]any{"tools": []any{weather, other}, "system": "Be nice.\n\nYou must call the `other` tool."}, tool: "other", args: `{}`, stop: "tool_use"},
		{name: "tool_choice none echoes", extra: map[string]any{"tools": []any{weather}, "tool_choice": map[string]any{"type": "none"}}, text: "hello world", stop: "end_turn"},
		{name: "after tool result echoes result", extra: map[string]any{"tools": []any{weather}, "messages": toolTurn}, text: "sunny 20C", stop: "end_turn"},
		{name: "json_schema", extra: map[string]any{"output_config": map[string]any{"format": map[string]any{"type": "json_schema", "schema": schema}}},
			text: `{"name":"","ok":false}`, stop: "end_turn", wantJSON: true},
		{name: "json_object instruction", extra: map[string]any{"system": []any{map[string]any{"type": "text", "text": "Respond with a single valid JSON object and nothing else."}}},
			text: `{"echo":"hello world"}`, stop: "end_turn", wantJSON: true},
	}
	s := New()
	defer s.Close()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := collectAnt(mustEvents(t, post(t, s, "/v1/messages", antH, antReq(tt.extra))))
			if r.text != tt.text || r.stop != tt.stop {
				t.Errorf("text=%q stop=%q, want %q %q", r.text, r.stop, tt.text, tt.stop)
			}
			if tt.wantJSON && !json.Valid([]byte(r.text)) {
				t.Errorf("not JSON: %q", r.text)
			}
			if tt.tool != "" && (len(r.tools) != 1 || r.tools[0].Name != tt.tool || r.tools[0].Arguments != tt.args) {
				t.Errorf("tools = %+v, want %s %s", r.tools, tt.tool, tt.args)
			}
			if r.usage["input_tokens"].(float64) < 1 || r.usage["output_tokens"].(float64) < 1 {
				t.Errorf("usage %v", r.usage)
			}
		})
	}
}

func TestAnthropicValidation(t *testing.T) {
	asstTool := func(id string) map[string]any {
		return map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": "f", "input": map[string]any{}}}}
	}
	result := func(id string) map[string]any {
		return map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": "x"}}}
	}
	user := map[string]any{"role": "user", "content": "hi"}
	tests := []struct {
		name    string
		headers map[string]string
		extra   map[string]any
		status  int
		msg     string
	}{
		{"ok", antH, nil, 200, ""},
		{"bearer auth ok", map[string]string{"Authorization": "Bearer k", "anthropic-version": "2023-06-01"}, nil, 200, ""},
		{"no key", map[string]string{"anthropic-version": "2023-06-01"}, nil, 401, "x-api-key header is required"},
		{"no version", map[string]string{"x-api-key": "k"}, nil, 400, "anthropic-version"},
		{"no max_tokens", antH, map[string]any{"max_tokens": 0}, 400, "max_tokens: Field required"},
		{"no model", antH, map[string]any{"model": ""}, 400, "model: Field required"},
		{"no messages", antH, map[string]any{"messages": []any{}}, 400, "at least one message"},
		{"temperature", antH, map[string]any{"temperature": 0.2}, 400, "temperature"},
		{"prefill", antH, map[string]any{"messages": []any{user, map[string]any{"role": "assistant", "content": "Sure"}}}, 400, "prefill"},
		{"forced choice opus 5.5", antH, map[string]any{"model": "claude-opus-5-5", "tools": []any{map[string]any{"name": "f", "input_schema": map[string]any{"type": "object"}}},
			"tool_choice": map[string]any{"type": "any"}}, 400, `tool_choice: type "tool" and "any" are not supported for this model.`},
		{"forced choice haiku ok", antH, map[string]any{"model": "claude-haiku-5-5", "tools": []any{map[string]any{"name": "f", "input_schema": map[string]any{"type": "object"}}},
			"tool_choice": map[string]any{"type": "any"}}, 200, ""},
		{"bad tool name", antH, map[string]any{"tools": []any{map[string]any{"name": "a.b", "input_schema": map[string]any{"type": "object"}}}}, 400, "tools.0.custom.name"},
		{"bad tool_use id", antH, map[string]any{"messages": []any{user, asstTool("call:1"), result("call:1")}}, 400, "messages.1.content.0.tool_use.id"},
		{"missing tool_result", antH, map[string]any{"messages": []any{user, asstTool("t1"), user}}, 400, "without `tool_result` blocks immediately after: t1"},
		{"unexpected tool_result", antH, map[string]any{"messages": []any{user, asstTool("t1"), result("t2")}}, 400, "unexpected `tool_use_id`"},
		{"paired ok", antH, map[string]any{"messages": []any{user, asstTool("t1"), result("t1")}}, 200, ""},
		{"whitespace stop", antH, map[string]any{"stop_sequences": []any{" \n"}}, 400, "stop_sequences"},
		{"bad json", antH, nil, 400, "invalid JSON"},
	}
	s := New()
	defer s.Close()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body any = antReq(tt.extra)
			if tt.name == "bad json" {
				body = []byte("{nope")
			}
			resp := post(t, s, "/v1/messages", tt.headers, body)
			if resp.StatusCode != tt.status {
				t.Fatalf("status %d, want %d", resp.StatusCode, tt.status)
			}
			if tt.status == 200 {
				return
			}
			m := readJSON(t, resp)
			if m["type"] != "error" || !strings.Contains(get(m, "error", "message").(string), tt.msg) {
				t.Errorf("body %v, want message containing %q", m, tt.msg)
			}
		})
	}
	if n := s.Pending(Anthropic); n != 0 {
		t.Errorf("pending %d", n)
	}

	s.SetLenient(true)
	if resp := post(t, s, "/v1/messages", nil, antReq(map[string]any{"temperature": 1})); resp.StatusCode != 200 {
		t.Errorf("lenient: status %d", resp.StatusCode)
	}
}

func TestErrors(t *testing.T) {
	tests := []struct {
		name     string
		provider string
		script   Script
		status   int
		header   [2]string
		path     []any
		want     string
	}{
		{"anthropic 429 retry-after", Anthropic, RateLimited(1500 * time.Millisecond), 429, [2]string{"retry-after", "2"}, []any{"error", "type"}, "rate_limit_error"},
		{"anthropic 529", Anthropic, Overloaded(), 529, [2]string{"x-should-retry", "true"}, []any{"error", "type"}, "overloaded_error"},
		{"anthropic credit", Anthropic, AnthropicCreditTooLow(), 400, [2]string{}, []any{"error", "message"}, "Your credit balance is too low to access the Anthropic API. Please go to Plans & Billing to upgrade or purchase credits."},
		{"anthropic spend cap", Anthropic, AnthropicSpendLimit(), 429, [2]string{"retry-after", ""}, []any{"error", "details", "error_code"}, "enforced_spend_limit_reached"},
		{"anthropic 401 default", Anthropic, Error(401, "", nil), 401, [2]string{}, []any{"error", "type"}, "authentication_error"},
		{"anthropic custom body+header", Anthropic, Error(402, `{"type":"error","error":{"type":"billing_error","message":"pay"}}`, map[string]string{"X-Test": "1"}), 402, [2]string{"x-test", "1"}, []any{"error", "message"}, "pay"},
		{"openai 429", OpenAI, RateLimited(3 * time.Second), 429, [2]string{"retry-after", "3"}, []any{"error", "code"}, "rate_limit_exceeded"},
		{"openai quota", OpenAI, OpenAIQuota("insufficient_quota"), 429, [2]string{}, []any{"error", "type"}, "insufficient_quota"},
		{"openai spend", OpenAI, OpenAIQuota("project_spend_limit_exceeded"), 429, [2]string{}, []any{"error", "code"}, "project_spend_limit_exceeded"},
		{"openai 503", OpenAI, Error(503, "", nil), 503, [2]string{}, []any{"error", "code"}, "server_is_overloaded"},
		{"openai 404", OpenAI, Error(404, "", nil), 404, [2]string{}, []any{"error", "code"}, "model_not_found"},
		{"openai 500", OpenAI, Error(500, "", nil), 500, [2]string{}, []any{"error", "type"}, "server_error"},
	}
	s := New()
	defer s.Close()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s.Enqueue(tt.provider, tt.script)
			path, h, body := "/v1/messages", antH, antReq(nil)
			if tt.provider == OpenAI {
				path, h, body = "/v1/responses", oaiH, oaiReq(nil)
			}
			resp := post(t, s, path, h, body)
			if resp.StatusCode != tt.status {
				t.Fatalf("status %d, want %d", resp.StatusCode, tt.status)
			}
			if tt.header[0] != "" && resp.Header.Get(tt.header[0]) != tt.header[1] {
				t.Errorf("header %s = %q, want %q", tt.header[0], resp.Header.Get(tt.header[0]), tt.header[1])
			}
			if got := get(readJSON(t, resp), tt.path...); got != tt.want {
				t.Errorf("%v = %v, want %q", tt.path, got, tt.want)
			}
		})
	}
}

func TestQueueOrderAndDefault(t *testing.T) {
	s := New()
	defer s.Close()
	s.Enqueue(Anthropic, Error(429, "", nil), Text("second"))
	codes := []int{}
	for range 3 {
		codes = append(codes, post(t, s, "/v1/messages", antH, antReq(nil)).StatusCode)
	}
	if codes[0] != 429 || codes[1] != 200 || codes[2] != 200 {
		t.Errorf("codes %v", codes)
	}
	// queues are per provider
	s.Enqueue(OpenAI, Error(500, "", nil))
	if c := post(t, s, "/v1/messages", antH, antReq(nil)).StatusCode; c != 200 {
		t.Errorf("anthropic got openai's script: %d", c)
	}
	sticky := Error(529, "", nil)
	s.SetDefault(Anthropic, &sticky)
	s.Enqueue(Anthropic, Text("once"))
	r := collectAnt(mustEvents(t, post(t, s, "/v1/messages", antH, antReq(nil))))
	if r.text != "once" {
		t.Errorf("queue should win over default, got %q", r.text)
	}
	for range 2 {
		if c := post(t, s, "/v1/messages", antH, antReq(nil)).StatusCode; c != 529 {
			t.Errorf("default: %d", c)
		}
	}
	s.SetDefault(Anthropic, nil)
	if c := post(t, s, "/v1/messages", antH, antReq(nil)).StatusCode; c != 200 {
		t.Errorf("after clearing default: %d", c)
	}
}

func TestMidStream(t *testing.T) {
	s := New()
	defer s.Close()

	s.Enqueue(Anthropic, MidStreamError("par", "tial"))
	evs := mustEvents(t, post(t, s, "/v1/messages", antH, antReq(nil)))
	r := collectAnt(evs)
	last := evs[len(evs)-1]
	if r.text != "partial" || last.Name != "error" || get(last.Data, "error", "type") != "overloaded_error" || r.stop != "" {
		t.Errorf("anthropic mid-stream: %+v last=%+v", r, last)
	}

	for _, mode := range []string{MidStreamErr, MidStreamFailed} {
		s.Enqueue(OpenAI, Script{Text: []string{"x"}, MidStream: mode})
		evs := mustEvents(t, post(t, s, "/v1/responses", oaiH, oaiReq(nil)))
		r := collectOAI(t, evs)
		last := evs[len(evs)-1]
		switch mode {
		case MidStreamErr:
			if last.Name != "error" || last.Data["code"] != "server_error" {
				t.Errorf("error mode last = %+v", last)
			}
		case MidStreamFailed:
			if last.Name != "response.failed" || r.stop != "failed" || get(r.final, "error", "code") != "server_error" {
				t.Errorf("failed mode last = %+v", last)
			}
		}
		if r.text != "x" {
			t.Errorf("%s: text %q", mode, r.text)
		}
	}

	for _, p := range []struct{ provider, path string }{{Anthropic, "/v1/messages"}, {OpenAI, "/v1/responses"}} {
		s.Enqueue(p.provider, Script{Text: []string{"cut"}, MidStream: MidStreamDrop})
		h, body := antH, antReq(nil)
		if p.provider == OpenAI {
			h, body = oaiH, oaiReq(nil)
		}
		resp := post(t, s, p.path, h, body)
		evs, err := readEvents(resp.Body)
		if err == nil || !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("%s drop: err = %v (events %d)", p.provider, err, len(evs))
		}
	}
}

func TestDelays(t *testing.T) {
	s := New()
	defer s.Close()
	s.Enqueue(Anthropic, DelayFirstByte(300*time.Millisecond))
	start := time.Now()
	resp := post(t, s, "/v1/messages", antH, antReq(nil))
	if el := time.Since(start); el < 300*time.Millisecond {
		t.Errorf("headers after %v", el)
	}
	if r := collectAnt(mustEvents(t, resp)); r.text != "hello world" {
		t.Errorf("delayed default reply: %q", r.text)
	}

	// The client gives up first; the fake must not block.
	s.Enqueue(OpenAI, DelayFirstByte(5*time.Second))
	c := &http.Client{Timeout: 100 * time.Millisecond}
	b, _ := json.Marshal(oaiReq(nil))
	req, _ := http.NewRequest("POST", s.URL()+"/v1/responses", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer k")
	if _, err := c.Do(req); err == nil {
		t.Error("expected client timeout")
	}

	s.Enqueue(Anthropic, Script{Text: []string{"a", "b", "c"}, ChunkDelay: 50 * time.Millisecond})
	start = time.Now()
	mustEvents(t, post(t, s, "/v1/messages", antH, antReq(nil)))
	if el := time.Since(start); el < 100*time.Millisecond {
		t.Errorf("chunk delay not applied: %v", el)
	}
}

// ---------- OpenAI ----------

func TestOpenAIStreamSequence(t *testing.T) {
	s := New()
	defer s.Close()
	s.Enqueue(OpenAI, Script{Thinking: "think", Text: []string{"Hel", "lo"},
		ToolCalls: []ToolCall{{Name: "f", Arguments: `{"a":1}`}},
		Usage:     &Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 40, ReasoningTokens: 5}})
	resp := post(t, s, "/v1/responses", oaiH, oaiReq(map[string]any{"instructions": "be terse"}))
	if resp.Header.Get("x-ratelimit-reset-tokens") != "6m0s" || resp.Header.Get("x-request-id") == "" {
		t.Errorf("headers %v", resp.Header)
	}
	evs := mustEvents(t, resp)
	r := collectOAI(t, evs)
	want := []string{
		"response.created", "response.in_progress",
		"response.output_item.added", "response.reasoning_summary_part.added", "response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done", "response.reasoning_summary_part.done", "response.output_item.done",
		"response.output_item.added", "response.content_part.added", "response.output_text.delta", "response.output_text.delta",
		"response.output_text.done", "response.content_part.done", "response.output_item.done",
		"response.output_item.added", "response.function_call_arguments.delta", "response.function_call_arguments.delta",
		"response.function_call_arguments.done", "response.output_item.done",
		"response.completed",
	}
	if strings.Join(r.names, ",") != strings.Join(want, ",") {
		t.Fatalf("events:\n%v\nwant\n%v", r.names, want)
	}
	if r.text != "Hello" || len(r.tools) != 1 || r.tools[0].Arguments != `{"a":1}` || !strings.HasPrefix(r.tools[0].ID, "call_") {
		t.Errorf("result %+v", r)
	}
	if r.stop != "completed" || r.final["instructions"] != "be terse" || r.final["store"] != false {
		t.Errorf("final %v", r.final)
	}
	if get(r.usage, "input_tokens_details", "cached_tokens") != 40.0 || get(r.usage, "output_tokens_details", "reasoning_tokens") != 5.0 || r.usage["total_tokens"] != 120.0 {
		t.Errorf("usage %v", r.usage)
	}
	out := r.final["output"].([]any)
	if len(out) != 3 || get(out, 0, "type") != "reasoning" || get(out, 1, "content", 0, "text") != "Hello" || get(out, 2, "status") != "completed" {
		t.Errorf("output %v", out)
	}
	// output_index is per item and delta events carry item_id matching the item.
	for _, e := range evs {
		if e.Name == "response.output_text.delta" && (e.Data["output_index"] != 1.0 || e.Data["item_id"] != get(out, 1, "id")) {
			t.Errorf("text delta location %v", e.Data)
		}
		if e.Name == "response.function_call_arguments.delta" && e.Data["output_index"] != 2.0 {
			t.Errorf("fc delta location %v", e.Data)
		}
	}
	if created := evs[0].Data["response"].(map[string]any); created["status"] != "in_progress" || created["usage"] != nil {
		t.Errorf("created %v", created)
	}
}

func TestOpenAIScriptedFinishes(t *testing.T) {
	tests := []struct {
		name   string
		script Script
		event  string
		reason string
		text   string
	}{
		{"length", Text("abc").WithStop("length"), "response.incomplete", "max_output_tokens", "abc"},
		{"content filter", Text("x").WithStop("content_filter"), "response.incomplete", "content_filter", "x"},
		{"refusal", Script{Refusal: "no"}, "response.completed", "", "no"},
	}
	s := New()
	defer s.Close()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s.Enqueue(OpenAI, tt.script)
			evs := mustEvents(t, post(t, s, "/v1/responses", oaiH, oaiReq(nil)))
			r := collectOAI(t, evs)
			if last := evs[len(evs)-1].Name; last != tt.event {
				t.Errorf("last event %s", last)
			}
			if got, _ := get(r.final, "incomplete_details", "reason").(string); got != tt.reason {
				t.Errorf("reason %q", got)
			}
			if r.text != tt.text {
				t.Errorf("text %q", r.text)
			}
		})
	}
}

func TestOpenAIDefaults(t *testing.T) {
	fn := map[string]any{"type": "function", "name": "search", "parameters": map[string]any{"type": "object",
		"properties": map[string]any{"q": map[string]any{"type": "string", "minLength": 2}, "n": map[string]any{"type": "number"}}, "required": []any{"q"}}}
	fn2 := map[string]any{"type": "function", "name": "second", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}}
	toolTurn := []any{
		map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "find it"}}},
		map[string]any{"type": "function_call", "call_id": "call_1", "name": "search", "arguments": `{"q":"aa"}`},
		map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "found 3"},
	}
	tests := []struct {
		name  string
		extra map[string]any
		text  string
		tool  string
		args  string
	}{
		{name: "string input echo", text: "hello world"},
		{name: "items echo skips developer", extra: map[string]any{"input": []any{
			map[string]any{"role": "user", "content": "q1"},
			map[string]any{"type": "message", "role": "developer", "content": []any{map[string]any{"type": "input_text", "text": "dev"}}}}}, text: "q1"},
		{name: "tools call first", extra: map[string]any{"tools": []any{fn, fn2}}, tool: "search", args: `{"q":"aa"}`},
		{name: "tool_choice function", extra: map[string]any{"tools": []any{fn, fn2}, "tool_choice": map[string]any{"type": "function", "name": "second"}}, tool: "second", args: `{}`},
		{name: "tool_choice none", extra: map[string]any{"tools": []any{fn}, "tool_choice": "none"}, text: "hello world"},
		{name: "after function output", extra: map[string]any{"tools": []any{fn}, "input": toolTurn}, text: "found 3"},
		{name: "json_schema", extra: map[string]any{"text": map[string]any{"format": map[string]any{"type": "json_schema", "name": "r", "strict": true,
			"schema": map[string]any{"type": "object", "properties": map[string]any{"tags": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}, "required": []any{"tags"}}}}},
			text: `{"tags":[]}`},
		{name: "json_object", extra: map[string]any{"text": map[string]any{"format": map[string]any{"type": "json_object"}}}, text: `{"echo":"hello world"}`},
	}
	s := New()
	defer s.Close()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := collectOAI(t, mustEvents(t, post(t, s, "/v1/responses", oaiH, oaiReq(tt.extra))))
			if r.text != tt.text {
				t.Errorf("text %q, want %q", r.text, tt.text)
			}
			if tt.tool != "" && (len(r.tools) != 1 || r.tools[0].Name != tt.tool || r.tools[0].Arguments != tt.args) {
				t.Errorf("tools %+v", r.tools)
			}
			if r.stop != "completed" {
				t.Errorf("status %q", r.stop)
			}
		})
	}
}

func TestOpenAIValidation(t *testing.T) {
	tests := []struct {
		name    string
		headers map[string]string
		extra   map[string]any
		status  int
		code    string
	}{
		{"ok", oaiH, nil, 200, ""},
		{"no auth", nil, nil, 401, ""},
		{"no model", oaiH, map[string]any{"model": ""}, 400, "missing_required_parameter"},
		{"no input", oaiH, map[string]any{"input": nil}, 400, "missing_required_parameter"},
		{"stop", oaiH, map[string]any{"stop": []any{"x"}}, 400, "unsupported_parameter"},
		{"max_tokens", oaiH, map[string]any{"max_tokens": 5}, 400, "unsupported_parameter"},
		{"effort none on 6.2", oaiH, map[string]any{"model": "gpt-6.2-sol", "reasoning": map[string]any{"effort": "none"}}, 400, "unsupported_value"},
		{"effort none on terra", oaiH, map[string]any{"reasoning": map[string]any{"effort": "none"}}, 200, ""},
		{"orphan function output", oaiH, map[string]any{"input": []any{map[string]any{"type": "function_call_output", "call_id": "call_x", "output": "1"}}}, 400, ""},
	}
	s := New()
	defer s.Close()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := post(t, s, "/v1/responses", tt.headers, oaiReq(tt.extra))
			if resp.StatusCode != tt.status {
				t.Fatalf("status %d want %d", resp.StatusCode, tt.status)
			}
			if tt.status != 200 {
				m := readJSON(t, resp)
				if c, _ := get(m, "error", "code").(string); c != tt.code {
					t.Errorf("code %q want %q (%v)", c, tt.code, m)
				}
			}
		})
	}
}

func TestNonStream(t *testing.T) {
	s := New()
	defer s.Close()
	s.Enqueue(Anthropic, Script{Text: []string{"a", "b"}, ToolCalls: []ToolCall{{ID: "toolu_x", Name: "f", Arguments: `{"k":1}`}}})
	m := readJSON(t, post(t, s, "/v1/messages", antH, antReq(map[string]any{"stream": false})))
	if m["type"] != "message" || get(m, "content", 0, "text") != "ab" || get(m, "content", 1, "input", "k") != 1.0 || m["stop_reason"] != "tool_use" {
		t.Errorf("anthropic %v", m)
	}
	m = readJSON(t, post(t, s, "/v1/responses", oaiH, oaiReq(map[string]any{"stream": false})))
	if m["object"] != "response" || m["status"] != "completed" || get(m, "output", 0, "content", 0, "text") != "hello world" {
		t.Errorf("openai %v", m)
	}
}

func TestEmbeddings(t *testing.T) {
	s := New()
	defer s.Close()
	emb := func(body map[string]any) map[string]any {
		resp := post(t, s, "/v1/embeddings", oaiH, body)
		if resp.StatusCode != 200 {
			t.Fatalf("status %d", resp.StatusCode)
		}
		return readJSON(t, resp)
	}
	m := emb(map[string]any{"model": "text-embedding-3-small", "input": "hello"})
	vec := get(m, "data", 0, "embedding").([]any)
	if len(vec) != 1536 || m["model"] != "text-embedding-3-small" || get(m, "usage", "prompt_tokens") != 2.0 || m["object"] != "list" {
		t.Fatalf("len %d, %v %v", len(vec), m["model"], m["usage"])
	}
	var norm float64
	for _, v := range vec {
		norm += v.(float64) * v.(float64)
	}
	if math.Abs(norm-1) > 1e-4 {
		t.Errorf("norm %v", norm)
	}

	a := emb(map[string]any{"model": "m", "input": []any{"x", "y"}, "dimensions": 8})
	b := emb(map[string]any{"model": "m", "input": []any{"x", "y"}, "dimensions": 8, "encoding_format": "base64"})
	raw, err := base64.StdEncoding.DecodeString(get(b, "data", 0, "embedding").(string))
	if err != nil || len(raw) != 32 {
		t.Fatalf("base64: %v %d", err, len(raw))
	}
	for i := range 8 {
		f := math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:]))
		if f != float32(get(a, "data", 0, "embedding", i).(float64)) {
			t.Errorf("dim %d: %v vs %v", i, f, get(a, "data", 0, "embedding", i))
		}
	}
	if get(a, "data", 1, "index") != 1.0 || get(a, "data", 0, "embedding", 0) == get(a, "data", 1, "embedding", 0) {
		t.Errorf("batch: %v", a["data"])
	}
	if m := emb(map[string]any{"model": "text-embedding-3-large", "input": [][]int{{1, 2, 3}}}); len(get(m, "data", 0, "embedding").([]any)) != 3072 || get(m, "usage", "total_tokens") != 3.0 {
		t.Errorf("token input: %v", m["usage"])
	}

	s.Enqueue(OpenAI, RateLimited(time.Second))
	if c := post(t, s, "/v1/embeddings", oaiH, map[string]any{"model": "m", "input": "x"}).StatusCode; c != 429 {
		t.Errorf("scripted error: %d", c)
	}
	if c := post(t, s, "/v1/embeddings", oaiH, map[string]any{"model": "m", "input": 5}).StatusCode; c != 400 {
		t.Errorf("bad input: %d", c)
	}
}

// ---------- control plane, recording, schema ----------

func TestRecordedAndControl(t *testing.T) {
	s := New()
	defer s.Close()
	post(t, s, "/v1/messages", antH, antReq(nil))

	ctl := func(method, path string, body any) *http.Response {
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, s.URL()+path, bytes.NewReader(b))
		resp, err := s.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	if c := ctl("POST", "/_script", map[string]any{"provider": OpenAI, "script": map[string]any{
		"error": map[string]any{"status": 429, "body": map[string]any{"error": map[string]any{"code": "x"}}, "headers": map[string]string{"retry-after": "7"}},
	}}).StatusCode; c != 204 {
		t.Fatalf("/_script %d", c)
	}
	resp := post(t, s, "/v1/responses", oaiH, oaiReq(nil))
	if resp.StatusCode != 429 || resp.Header.Get("retry-after") != "7" || get(readJSON(t, resp), "error", "code") != "x" {
		t.Errorf("control script not applied: %d", resp.StatusCode)
	}
	ctl("POST", "/_script", map[string]any{"provider": Anthropic, "script": map[string]any{"text": []string{"via", " http"}, "delay_first_byte_ms": 1}})
	if r := collectAnt(mustEvents(t, post(t, s, "/v1/messages", antH, antReq(nil)))); r.text != "via http" {
		t.Errorf("text %q", r.text)
	}
	if c := ctl("POST", "/_script", map[string]any{"provider": "gemini", "script": map[string]any{}}).StatusCode; c != 400 {
		t.Errorf("bad provider %d", c)
	}

	var recs []Recorded
	if err := json.NewDecoder(ctl("GET", "/_requests?provider=anthropic", nil).Body).Decode(&recs); err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || recs[0].Path != "/v1/messages" || recs[0].Header.Get("x-api-key") != "sk-ant-test" || recs[0].Body["model"] != "claude-sonnet-5-5" {
		t.Errorf("recs %+v", recs)
	}
	if got := s.Requests(OpenAI); len(got) != 1 || got[0].Body["store"] != false || len(got[0].Raw) == 0 {
		t.Errorf("openai recs %+v", got)
	}
	if len(s.Requests("")) != 3 {
		t.Errorf("all recs %d", len(s.Requests("")))
	}
	ctl("POST", "/_reset", nil)
	if len(s.Requests("")) != 0 {
		t.Error("reset")
	}
	if resp := ctl("POST", "/v1/chat/completions", map[string]any{}); resp.StatusCode != 404 {
		t.Errorf("chat completions should 404, got %d", resp.StatusCode)
	}
}

func TestListen(t *testing.T) {
	s, err := Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !strings.HasPrefix(s.URL(), "http://127.0.0.1:") {
		t.Fatalf("url %s", s.URL())
	}
	if r := collectAnt(mustEvents(t, post(t, s, "/v1/messages", antH, antReq(nil)))); r.text != "hello world" {
		t.Errorf("text %q", r.text)
	}
}

func TestScriptJSONRoundTrip(t *testing.T) {
	in := Script{Text: []string{"a"}, ToolCalls: []ToolCall{{Name: "f", Arguments: "{}"}}, DelayFirstByte: 1500 * time.Millisecond,
		ChunkDelay: 20 * time.Millisecond, MidStream: MidStreamDrop, Stop: "length", Usage: &Usage{InputTokens: 1, OutputTokens: 2},
		Error: &ErrorReply{Status: 500, Body: `{"x":1}`}}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"delay_first_byte_ms":1500`) {
		t.Errorf("json %s", b)
	}
	var out Script
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	if out.DelayFirstByte != in.DelayFirstByte || out.ChunkDelay != in.ChunkDelay || out.Error.Body != in.Error.Body || out.Usage.OutputTokens != 2 || out.MidStream != MidStreamDrop {
		t.Errorf("round trip %+v", out)
	}
	if err := json.Unmarshal([]byte(`{"mid_stream":"bogus"}`), &out); err == nil {
		t.Error("want error for bad mid_stream")
	}
}

func TestMinimalJSON(t *testing.T) {
	tests := []struct {
		name, schema, want string
	}{
		{"empty", ``, `{}`},
		{"any", `{}`, `null`},
		{"object required only", `{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"integer"}},"required":["b"]}`, `{"b":0}`},
		{"order follows required", `{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"boolean"}},"required":["b","a"]}`, `{"b":false,"a":""}`},
		{"enum", `{"enum":["x","y"]}`, `"x"`},
		{"const", `{"const":42}`, `42`},
		{"nullable type array", `{"type":["null","string"]}`, `""`},
		{"anyOf first", `{"anyOf":[{"type":"integer"},{"type":"string"}]}`, `0`},
		{"oneOf", `{"oneOf":[{"type":"string","format":"email"}]}`, `"a@example.com"`},
		{"minLength", `{"type":"string","minLength":3}`, `"aaa"`},
		{"date-time", `{"type":"string","format":"date-time"}`, `"2026-01-01T00:00:00Z"`},
		{"integer minimum", `{"type":"integer","minimum":5}`, `5`},
		{"integer exclusiveMinimum", `{"type":"integer","exclusiveMinimum":5}`, `6`},
		{"number exclusiveMinimum", `{"type":"number","exclusiveMinimum":0.5}`, `1.5`},
		{"negative maximum", `{"type":"integer","maximum":-3}`, `-3`},
		{"multipleOf", `{"type":"integer","minimum":1,"multipleOf":5}`, `5`},
		{"array minItems", `{"type":"array","items":{"type":"boolean"},"minItems":2}`, `[false,false]`},
		{"prefixItems", `{"type":"array","prefixItems":[{"type":"string"},{"type":"integer"}],"minItems":2}`, `["",0]`},
		{"ref defs", `{"type":"object","properties":{"p":{"$ref":"#/$defs/P"}},"required":["p"],"$defs":{"P":{"type":"object","properties":{"n":{"type":"number"}},"required":["n"]}}}`, `{"p":{"n":0}}`},
		{"ref definitions", `{"$ref":"#/definitions/X","definitions":{"X":{"type":"string","enum":["k"]}}}`, `"k"`},
		{"allOf merge", `{"allOf":[{"type":"object","properties":{"a":{"type":"string"}},"required":["a"]},{"properties":{"b":{"type":"integer"}},"required":["b"]}]}`, `{"a":"","b":0}`},
		{"recursive ref terminates", `{"$ref":"#/$defs/N","$defs":{"N":{"type":"object","properties":{"next":{"$ref":"#/$defs/N"}},"required":["next"]}}}`, ``},
		{"inferred object", `{"properties":{"x":{"type":"null"}},"required":["x"]}`, `{"x":null}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MinimalJSON(json.RawMessage(tt.schema))
			if !json.Valid([]byte(got)) {
				t.Fatalf("invalid JSON %q", got)
			}
			if tt.want != "" && got != tt.want {
				t.Errorf("got %s, want %s", got, tt.want)
			}
		})
	}
	if got := minimalArgs(json.RawMessage(`{"type":"string"}`)); got != "{}" {
		t.Errorf("tool args must be an object, got %s", got)
	}
}

func TestHelpers(t *testing.T) {
	if got := words("a  b c"); strings.Join(got, "|") != "a|  b| c" {
		t.Errorf("words %q", got)
	}
	if got := splitHalf("aé"); len(got) != 1 && got[0]+got[1] != "aé" {
		t.Errorf("splitHalf %q", got)
	}
	for _, s := range []string{"", "x", "héllo", "日本語"} {
		if strings.Join(splitHalf(s), "") != s {
			t.Errorf("splitHalf(%q) loses bytes", s)
		}
	}
	if b := AnthropicErrorBody("api_error", "a<b", ""); b != `{"type":"error","error":{"type":"api_error","message":"a<b"}}` {
		t.Errorf("no HTML escaping expected: %s", b)
	}
}
