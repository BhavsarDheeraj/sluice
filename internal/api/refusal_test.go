package api

import (
	"strings"
	"testing"

	tu "github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

// An OpenAI refusal comes back the way OpenAI shapes it: message.refusal (or
// delta.refusal), content null, finish_reason stop; in Responses, a refusal
// content part. SDK parse() helpers rely on this.
func TestRefusalShape(t *testing.T) {
	const no = "I can't help with that."
	rf := map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "P", "strict": true,
		"schema": map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}, "required": []any{"a"}, "additionalProperties": false}}}
	setup := func(t *testing.T) *env {
		e := newEnv(t)
		if _, err := e.st.UpdateApp(t.Context(), e.app.ID, appModels("balanced", "openai/*")); err != nil {
			t.Fatal(err)
		}
		e.up.Enqueue(tu.OpenAI, tu.Script{Refusal: no})
		return e
	}
	req := func(extra map[string]any) map[string]any {
		extra["model"], extra["response_format"] = "openai/gpt-6.1-terra", rf
		return chatReq(extra)
	}

	t.Run("chat", func(t *testing.T) {
		e := setup(t)
		m := jsonOf(t, e.post("/v1/chat/completions", req(map[string]any{})))
		ch := m["choices"].([]any)[0].(map[string]any)
		msg := ch["message"].(map[string]any)
		if msg["content"] != nil || msg["refusal"] != no || ch["finish_reason"] != "stop" {
			t.Fatalf("choice %v", ch)
		}
	})
	t.Run("chat stream", func(t *testing.T) {
		e := setup(t)
		var refusal strings.Builder
		finish := ""
		for _, ev := range readSSE(t, e.post("/v1/chat/completions", req(map[string]any{"stream": true})).Body) {
			if ev.Event == ":" || ev.Data == "[DONE]" {
				continue
			}
			for _, c := range decode(t, ev.Data)["choices"].([]any) {
				c := c.(map[string]any)
				d := c["delta"].(map[string]any)
				if s, ok := d["refusal"].(string); ok {
					refusal.WriteString(s)
				}
				if s, ok := d["content"].(string); ok && s != "" {
					t.Errorf("refusal leaked into content: %q", s)
				}
				if f, ok := c["finish_reason"].(string); ok {
					finish = f
				}
			}
		}
		if refusal.String() != no || finish != "stop" {
			t.Fatalf("refusal %q finish %q", refusal.String(), finish)
		}
	})
	t.Run("responses", func(t *testing.T) {
		e := setup(t)
		body := map[string]any{"model": "openai/gpt-6.1-terra", "input": "hi",
			"text": map[string]any{"format": map[string]any{"type": "json_schema", "name": "P", "strict": true, "schema": rf["json_schema"].(map[string]any)["schema"]}}}
		m := jsonOf(t, e.post("/v1/responses", body))
		part := m["output"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
		if part["type"] != "refusal" || part["refusal"] != no || m["status"] != "completed" {
			t.Fatalf("response %v", m)
		}
	})
	t.Run("responses stream", func(t *testing.T) {
		e := setup(t)
		var names []string
		for _, ev := range readSSE(t, e.post("/v1/responses", map[string]any{"model": "openai/gpt-6.1-terra", "input": "hi", "stream": true}).Body) {
			if ev.Event != ":" {
				names = append(names, ev.Event)
			}
		}
		want := "response.created response.in_progress response.output_item.added response.content_part.added response.refusal.delta " +
			"response.refusal.done response.content_part.done response.output_item.done response.completed"
		if got := strings.Join(names, " "); got != want {
			t.Fatalf("events\n got %s\nwant %s", got, want)
		}
	})
}
