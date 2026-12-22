package testupstream

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type antBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
}

type antRequest struct {
	Model         string          `json:"model"`
	MaxTokens     int             `json:"max_tokens"`
	Stream        bool            `json:"stream"`
	System        json.RawMessage `json:"system"`
	StopSequences []string        `json:"stop_sequences"`
	Messages      []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Type           string          `json:"type"`
		Name           string          `json:"name"`
		InputSchema    json.RawMessage `json:"input_schema"`
		MaxUses        *int            `json:"max_uses"`
		AllowedDomains []string        `json:"allowed_domains"`
		BlockedDomains []string        `json:"blocked_domains"`
	} `json:"tools"`
	ToolChoice *struct {
		Type string `json:"type"`
		Name string `json:"name"`
	} `json:"tool_choice"`
	OutputConfig *struct {
		Format *struct {
			Type   string          `json:"type"`
			Schema json.RawMessage `json:"schema"`
		} `json:"format"`
	} `json:"output_config"`
}

// blocks decodes string-or-array content into blocks.
func blocks(raw json.RawMessage) []antBlock {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []antBlock{{Type: "text", Text: s}}
	}
	var bs []antBlock
	_ = json.Unmarshal(raw, &bs)
	return bs
}

func blockText(bs []antBlock) string {
	var parts []string
	for _, b := range bs {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

var (
	idPattern       = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	namePattern     = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	mustCallPattern = regexp.MustCompile("You must call the `([^`]+)` tool")
	noForcedChoice  = []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-fable-", "claude-mythos-"}
)

func validateAnthropic(req *antRequest, body map[string]any) string {
	switch {
	case req.Model == "":
		return "model: Field required"
	case req.MaxTokens <= 0:
		return "max_tokens: Field required"
	case len(req.Messages) == 0:
		return "messages: at least one message is required"
	}
	if k := hasAny(body, "temperature", "top_p", "top_k"); k != "" {
		return fmt.Sprintf("%s: sampling parameters are not supported for this model; remove `%s`.", k, k)
	}
	for _, s := range req.StopSequences {
		if strings.TrimSpace(s) == "" {
			return "stop_sequences: each stop sequence must contain non-whitespace characters"
		}
	}
	names := map[string]bool{}
	for i, t := range req.Tools {
		if names[t.Name] {
			return fmt.Sprintf("tools: Tool names must be unique (%s).", t.Name)
		}
		names[t.Name] = true
		if t.Type != "" && t.Type != "custom" {
			switch {
			case t.Type != "web_search_20250305" || t.Name != "web_search":
				return fmt.Sprintf("tools.%d: unknown server tool %s", i, t.Type)
			case t.MaxUses != nil && *t.MaxUses < 1:
				return fmt.Sprintf("tools.%d.web_search_20250305.max_uses: Input should be greater than 0", i)
			case len(t.AllowedDomains) > 0 && len(t.BlockedDomains) > 0:
				return fmt.Sprintf("tools.%d.web_search_20250305: Cannot specify both allowed_domains and blocked_domains", i)
			case len(t.InputSchema) > 0:
				return fmt.Sprintf("tools.%d.web_search_20250305.input_schema: Extra inputs are not permitted", i)
			}
			continue
		}
		if !namePattern.MatchString(t.Name) {
			return fmt.Sprintf("tools.%d.custom.name: String should match pattern '^[a-zA-Z0-9_-]{1,128}$'", i)
		}
	}
	if tc := req.ToolChoice; tc != nil && (tc.Type == "any" || tc.Type == "tool") {
		for _, p := range noForcedChoice {
			if strings.HasPrefix(req.Model, p) {
				return `tool_choice: type "tool" and "any" are not supported for this model.`
			}
		}
	}
	if req.Messages[len(req.Messages)-1].Role == "assistant" {
		return "This model does not support assistant message prefill. The conversation must end with a user message."
	}
	var pending []string // tool_use ids awaiting results in the next message
	for i, m := range req.Messages {
		bs := blocks(m.Content)
		if m.Role == "user" {
			seen := map[string]bool{}
			for j, b := range bs {
				if b.Type != "tool_result" {
					continue
				}
				if !idPattern.MatchString(b.ToolUseID) {
					return fmt.Sprintf("messages.%d.content.%d.tool_result.tool_use_id: String should match pattern '^[a-zA-Z0-9_-]+$'", i, j)
				}
				if !contains(pending, b.ToolUseID) {
					return fmt.Sprintf("messages.%d.content.%d: unexpected `tool_use_id` found in `tool_result` blocks: %s. Each `tool_result` block must have a corresponding `tool_use` block in the previous message.", i, j, b.ToolUseID)
				}
				seen[b.ToolUseID] = true
			}
			var missing []string
			for _, id := range pending {
				if !seen[id] {
					missing = append(missing, id)
				}
			}
			if len(missing) > 0 {
				return fmt.Sprintf("messages.%d: `tool_use` ids were found without `tool_result` blocks immediately after: %s. Each `tool_use` block must have a corresponding `tool_result` block in the next message.", i-1, strings.Join(missing, ", "))
			}
			pending = nil
			continue
		}
		if len(pending) > 0 {
			return fmt.Sprintf("messages.%d: `tool_use` ids were found without `tool_result` blocks immediately after: %s. Each `tool_use` block must have a corresponding `tool_result` block in the next message.", i-1, strings.Join(pending, ", "))
		}
		for j, b := range bs {
			if b.Type == "tool_use" {
				if !idPattern.MatchString(b.ID) {
					return fmt.Sprintf("messages.%d.content.%d.tool_use.id: String should match pattern '^[a-zA-Z0-9_-]+$'", i, j)
				}
				pending = append(pending, b.ID)
			}
		}
	}
	return ""
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func anthropicTurn(req *antRequest, rawLen int) turn {
	t := turn{rawLen: rawLen}
	system := blockText(blocks(req.System))
	if m := mustCallPattern.FindStringSubmatch(system); m != nil {
		t.choice = "tool:" + m[1]
	}
	t.jsonObject = strings.Contains(system, "Respond with a single valid JSON object")
	if tc := req.ToolChoice; tc != nil {
		switch tc.Type {
		case "tool":
			t.choice = "tool:" + tc.Name
		case "none", "any":
			t.choice = tc.Type
		}
	}
	for _, tl := range req.Tools {
		if tl.Type != "" && tl.Type != "custom" {
			t.search = true // the only server tool validate accepts
			continue
		}
		t.tools = append(t.tools, toolDef{tl.Name, tl.InputSchema})
	}
	if oc := req.OutputConfig; oc != nil && oc.Format != nil && oc.Format.Type == "json_schema" {
		t.schema = oc.Format.Schema
	}
	if n := len(req.Messages); n > 0 {
		last := req.Messages[n-1]
		bs := blocks(last.Content)
		hasResult := false
		var resultText string
		for _, b := range bs {
			if b.Type == "tool_result" {
				hasResult = true
				resultText = blockText(blocks(b.Content))
			}
		}
		t.lastIsUser = last.Role == "user" && !hasResult
		if txt := userText(bs); txt != "" {
			t.lastText = txt
		} else if hasResult {
			t.lastText = resultText
		}
	}
	return t
}

// userText is the last text block that isn't an inlined <system> note.
func userText(bs []antBlock) string {
	for i := len(bs) - 1; i >= 0; i-- {
		if bs[i].Type == "text" && !strings.HasPrefix(bs[i].Text, "<system>") {
			return bs[i].Text
		}
	}
	return ""
}

func (s *Server) anthropicHeaders(extra map[string]string) map[string]string {
	reset := time.Now().Add(time.Second).UTC().Format(time.RFC3339)
	h := map[string]string{
		"request-id":                                  s.id("req_011C", 20, true),
		"anthropic-organization-id":                   "00000000-0000-4000-8000-000000000001",
		"anthropic-ratelimit-requests-limit":          "4000",
		"anthropic-ratelimit-requests-remaining":      "3999",
		"anthropic-ratelimit-requests-reset":          reset,
		"anthropic-ratelimit-tokens-limit":            "2400000",
		"anthropic-ratelimit-tokens-remaining":        "2399000",
		"anthropic-ratelimit-tokens-reset":            reset,
		"anthropic-ratelimit-input-tokens-limit":      "2000000",
		"anthropic-ratelimit-input-tokens-remaining":  "1999000",
		"anthropic-ratelimit-input-tokens-reset":      reset,
		"anthropic-ratelimit-output-tokens-limit":     "400000",
		"anthropic-ratelimit-output-tokens-remaining": "400000",
		"anthropic-ratelimit-output-tokens-reset":     reset,
	}
	for k, v := range extra {
		h[strings.ToLower(k)] = v
	}
	return h
}

func (s *Server) handleAnthropic(w http.ResponseWriter, r *http.Request) {
	raw, body, validate := s.record(Anthropic, r)
	fail := func(status int, typ, msg string) {
		writeJSON(w, status, s.anthropicHeaders(nil), AnthropicErrorBody(typ, msg, ""))
	}
	if validate {
		if r.Header.Get("x-api-key") == "" && !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			fail(401, "authentication_error", "x-api-key header is required")
			return
		}
		if r.Header.Get("anthropic-version") == "" {
			fail(400, "invalid_request_error", "anthropic-version: header is required")
			return
		}
	}
	var req antRequest
	if body == nil || json.Unmarshal(raw, &req) != nil {
		fail(400, "invalid_request_error", "There was an issue with the request body: invalid JSON")
		return
	}
	if validate {
		if msg := validateAnthropic(&req, body); msg != "" {
			fail(400, "invalid_request_error", msg)
			return
		}
	}
	sc, _ := s.next(Anthropic)
	if !wait(r.Context(), sc.DelayFirstByte) {
		return
	}
	if e := sc.Error; e != nil {
		b := e.Body
		if b == "" {
			b = defaultErrorBody(Anthropic, e.Status)
		}
		h := s.anthropicHeaders(sc.Headers)
		for k, v := range e.Headers {
			h[strings.ToLower(k)] = v
		}
		if e.Status == 429 || e.Status >= 500 {
			h["x-should-retry"] = "true"
		}
		writeJSON(w, e.Status, h, b)
		return
	}
	rp := s.buildReply(sc, anthropicTurn(&req, len(raw)), "toolu_01")
	msgID := s.id("msg_01", 22, true)
	if !req.Stream {
		s.anthropicJSON(w, rp, req.Model, msgID, sc.Headers)
		return
	}
	s.anthropicSSE(w, r, rp, req.Model, msgID, sc.Headers)
}

func antStop(rp reply) string {
	switch rp.stop {
	case "":
		switch {
		case len(rp.tools) > 0:
			return "tool_use"
		case rp.refusal != "":
			return "refusal"
		}
		return "end_turn"
	case "stop":
		return "end_turn"
	case "length":
		return "max_tokens"
	case "content_filter":
		return "refusal"
	case "tool_calls":
		return "tool_use"
	}
	return rp.stop
}

func antUsage(u Usage, output int) obj {
	return obj{"input_tokens", u.InputTokens, "cache_creation_input_tokens", u.CacheWriteTokens,
		"cache_read_input_tokens", u.CacheReadTokens, "output_tokens", output}
}

func antFinalUsage(rp reply) obj {
	u := antUsage(rp.usage, rp.usage.OutputTokens)
	if rp.searches > 0 {
		u = append(u, "server_tool_use", obj{"web_search_requests", rp.searches})
	}
	return u
}

func (s *Server) anthropicJSON(w http.ResponseWriter, rp reply, model, id string, extra map[string]string) {
	if rp.midStream != "" {
		writeJSON(w, 500, s.anthropicHeaders(extra), defaultErrorBody(Anthropic, 500))
		return
	}
	content := []any{}
	if rp.thinking != "" {
		content = append(content, obj{"type", "thinking", "thinking", rp.thinking, "signature", "EqQBCgIYAhIM"})
	}
	if txt := strings.Join(rp.text, "") + rp.refusal; txt != "" {
		content = append(content, obj{"type", "text", "text", txt})
	}
	for _, tc := range rp.tools {
		content = append(content, obj{"type", "tool_use", "id", tc.ID, "name", tc.Name, "input", argsValue(tc.Arguments)})
	}
	msg := obj{"id", id, "type", "message", "role", "assistant", "model", model, "content", content,
		"stop_reason", antStop(rp), "stop_sequence", nil, "usage", antFinalUsage(rp)}
	writeJSON(w, 200, s.anthropicHeaders(extra), string(mustJSON(msg)))
}

// argsValue parses tool arguments, falling back to {} like the API would.
func argsValue(args string) json.RawMessage {
	if json.Valid([]byte(args)) && strings.HasPrefix(strings.TrimSpace(args), "{") {
		return json.RawMessage(args)
	}
	return json.RawMessage("{}")
}

func (s *Server) anthropicSSE(w http.ResponseWriter, r *http.Request, rp reply, model, id string, extra map[string]string) {
	e := startSSE(w, r, s.anthropicHeaders(extra))
	u := rp.usage
	e.send("message_start", obj{"type", "message_start", "message", obj{"id", id, "type", "message",
		"role", "assistant", "model", model, "content", []any{}, "stop_reason", nil, "stop_sequence", nil,
		"usage", append(antUsage(u, min(1, u.OutputTokens)), "service_tier", "standard")}})

	idx, pinged, deltas := 0, false, 0
	gap := func() bool {
		deltas++
		return deltas == 1 || wait(e.ctx, rp.chunkGap)
	}
	block := func(start obj, deltaType, field string, chunks []string, extra ...obj) bool {
		e.send("content_block_start", obj{"type", "content_block_start", "index", idx, "content_block", start})
		if !pinged {
			e.raw("ping", `{"type": "ping"}`)
			pinged = true
		}
		for _, c := range chunks {
			if !gap() {
				return false
			}
			e.send("content_block_delta", obj{"type", "content_block_delta", "index", idx, "delta", obj{"type", deltaType, field, c}})
		}
		for _, x := range extra {
			e.send("content_block_delta", obj{"type", "content_block_delta", "index", idx, "delta", x})
		}
		e.send("content_block_stop", obj{"type", "content_block_stop", "index", idx})
		idx++
		return true
	}
	ok := true
	for i := 0; ok && i < rp.searches; i++ {
		sid := "srvtoolu_01" + strconv.Itoa(i)
		ok = block(obj{"type", "server_tool_use", "id", sid, "name", "web_search", "input", obj{}}, "input_json_delta",
			"partial_json", []string{`{"query":"search"}`})
		if ok {
			ok = block(obj{"type", "web_search_tool_result", "tool_use_id", sid, "content", []any{obj{"type", "web_search_result",
				"url", "https://example.com/result", "title", "Result", "encrypted_content", "EqQB", "page_age", nil}}}, "", "", nil)
		}
	}
	if ok && rp.thinking != "" {
		ok = block(obj{"type", "thinking", "thinking", "", "signature", ""}, "thinking_delta", "thinking",
			[]string{rp.thinking}, obj{"type", "signature_delta", "signature", "EqQBCgIYAhIM" + strconv.Itoa(len(rp.thinking))})
	}
	if text := append(append([]string{}, rp.text...), nonEmpty(rp.refusal)...); ok && len(text) > 0 {
		ok = block(obj{"type", "text", "text", ""}, "text_delta", "text", text)
	}
	for _, tc := range rp.tools {
		if !ok {
			break
		}
		ok = block(obj{"type", "tool_use", "id", tc.ID, "name", tc.Name, "input", obj{}}, "input_json_delta",
			"partial_json", append([]string{""}, tc.Chunks...))
	}
	if !ok {
		return
	}
	switch rp.midStream {
	case MidStreamDrop:
		drop()
	case MidStreamErr, MidStreamFailed:
		e.send("error", obj{"type", "error", "error", obj{"type", "overloaded_error", "message", "Overloaded"}})
		return
	}
	e.send("message_delta", obj{"type", "message_delta", "delta", obj{"stop_reason", antStop(rp), "stop_sequence", nil},
		"usage", antFinalUsage(rp)})
	e.send("message_stop", obj{"type", "message_stop"})
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}
