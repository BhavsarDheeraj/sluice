package api

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

// respMeta is what the Response object echoes back from the request.
type respMeta struct {
	TextFormat        json.RawMessage
	Tools             json.RawMessage
	ToolChoice        json.RawMessage
	ParallelToolCalls bool
	Instructions      *string
	MaxOutputTokens   *int64
	Effort            *string
	Summary           *string
	User              *string
	// WebSearch is the built-in web search tool, when the client declared one.
	WebSearch *core.WebSearch
	// RequireTool: tool_choice forced a tool but only web search was declared.
	RequireTool bool
}

type respBody struct {
	Model             json.RawMessage `json:"model"`
	Input             json.RawMessage `json:"input"`
	Instructions      *string         `json:"instructions"`
	Stream            *bool           `json:"stream"`
	Tools             json.RawMessage `json:"tools"`
	ToolChoice        json.RawMessage `json:"tool_choice"`
	ParallelToolCalls *bool           `json:"parallel_tool_calls"`
	Text              *struct {
		Format json.RawMessage `json:"format"`
	} `json:"text"`
	User               *string         `json:"user"`
	SafetyIdentifier   *string         `json:"safety_identifier"`
	PromptCacheKey     *string         `json:"prompt_cache_key"`
	Store              *bool           `json:"store"`
	Background         *bool           `json:"background"`
	PreviousResponseID *string         `json:"previous_response_id"`
	Conversation       json.RawMessage `json:"conversation"`
	Reasoning          *struct {
		Effort  *string `json:"effort"`
		Summary *string `json:"summary"`
	} `json:"reasoning"`
	MaxOutputTokens *int64 `json:"max_output_tokens"`
	MaxToolCalls    *int64 `json:"max_tool_calls"`
}

// respDropped are Responses fields accepted and ignored.
var respDropped = []string{"temperature", "top_p", "top_logprobs", "truncation", "metadata", "include", "service_tier"}

type respItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ID        string          `json:"id"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments *string         `json:"arguments"`
	Output    json.RawMessage `json:"output"`
	Namespace *string         `json:"namespace"`
}

type respPart struct {
	Type     string          `json:"type"`
	Text     *string         `json:"text"`
	Refusal  *string         `json:"refusal"`
	ImageURL json.RawMessage `json:"image_url"`
	FileID   *string         `json:"file_id"`
}

type chatMsgOut struct {
	Role       string         `json:"role"`
	Content    any            `json:"content"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

// responsesToChat converts a stateless Responses request into a Chat
// Completions body (parsed by parseChat) and the fields to echo back.
func responsesToChat(raw []byte) ([]byte, *respMeta, []string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, nil, nil, badRequest("invalid_json", "", "The request body must be a JSON object.")
	}
	var b respBody
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, nil, nil, decodeErr(err, "")
	}
	switch {
	case b.PreviousResponseID != nil && *b.PreviousResponseID != "":
		return nil, nil, nil, unsupported("previous_response_id", "This gateway is stateless: send the full conversation in `input` instead of previous_response_id.")
	case !isNull(b.Conversation):
		return nil, nil, nil, unsupported("conversation", "This gateway is stateless: conversations are not supported; send the full conversation in `input`.")
	case b.Background != nil && *b.Background:
		return nil, nil, nil, unsupported("background", "Background responses are not supported.")
	case b.Store != nil && *b.Store:
		return nil, nil, nil, unsupported("store", "This gateway is stateless; use store=false or omit store.")
	}
	var dropped []string
	for _, k := range respDropped {
		if v, ok := fields[k]; ok && !isNull(v) {
			dropped = append(dropped, k)
		}
	}
	meta := &respMeta{ParallelToolCalls: b.ParallelToolCalls == nil || *b.ParallelToolCalls,
		Instructions: b.Instructions, MaxOutputTokens: b.MaxOutputTokens, User: b.User}
	if meta.User == nil {
		meta.User = b.SafetyIdentifier
	}
	chat := map[string]any{"model": b.Model}
	if b.Stream != nil {
		chat["stream"] = *b.Stream
	}
	if b.ParallelToolCalls != nil {
		chat["parallel_tool_calls"] = *b.ParallelToolCalls
	}
	if b.MaxOutputTokens != nil {
		chat["max_tokens"] = *b.MaxOutputTokens
	}
	if meta.User != nil {
		chat["user"] = *meta.User
	}
	if b.PromptCacheKey != nil {
		chat["prompt_cache_key"] = *b.PromptCacheKey
	}
	if r := b.Reasoning; r != nil {
		meta.Effort, meta.Summary = r.Effort, r.Summary
		if r.Effort != nil {
			chat["reasoning_effort"] = *r.Effort
		}
	}

	var msgs []*chatMsgOut
	if b.Instructions != nil && *b.Instructions != "" {
		msgs = append(msgs, &chatMsgOut{Role: "developer", Content: *b.Instructions})
	}
	var s string
	switch {
	case json.Unmarshal(b.Input, &s) == nil:
		msgs = append(msgs, &chatMsgOut{Role: "user", Content: s})
	case len(b.Input) > 0 && strings.HasPrefix(strings.TrimSpace(string(b.Input)), "["):
		var items []json.RawMessage
		if err := json.Unmarshal(b.Input, &items); err != nil {
			return nil, nil, nil, badRequest("invalid_type", "input", "input must be a string or an array of input items.")
		}
		for i, rawItem := range items {
			var err error
			if msgs, err = appendItem(msgs, rawItem, fmt.Sprintf("input[%d]", i)); err != nil {
				return nil, nil, nil, err
			}
		}
	default:
		return nil, nil, nil, badRequest("invalid_type", "input", "input must be a string or an array of input items.")
	}
	chat["messages"] = msgs

	nFunctions := 0
	if !isNull(b.Tools) {
		var tools []map[string]json.RawMessage
		if err := json.Unmarshal(b.Tools, &tools); err != nil {
			return nil, nil, nil, badRequest("invalid_type", "tools", "tools must be an array of tools.")
		}
		out := make([]any, 0, len(tools))
		for i, t := range tools {
			var typ string
			_ = json.Unmarshal(t["type"], &typ)
			param := fmt.Sprintf("tools[%d]", i)
			switch {
			case typ == "function":
			case isWebSearchType(typ):
				if meta.WebSearch != nil {
					return nil, nil, nil, badRequest("invalid_value", param, "Declare the web_search tool only once.")
				}
				ws, err := parseWebSearch(t, param)
				if err != nil {
					return nil, nil, nil, err
				}
				meta.WebSearch = ws
				continue
			default:
				return nil, nil, nil, unsupported(param+".type", "Only function and web_search tools are supported (got `%s`).", typ)
			}
			fn := map[string]json.RawMessage{}
			for _, k := range []string{"name", "description", "parameters", "strict"} {
				if v, ok := t[k]; ok {
					fn[k] = v
				}
			}
			out = append(out, map[string]any{"type": "function", "function": fn})
		}
		nFunctions = len(out)
		if nFunctions > 0 {
			chat["tools"] = out
		}
		meta.Tools = b.Tools
	}
	if b.MaxToolCalls != nil {
		switch {
		case *b.MaxToolCalls < 1 || *b.MaxToolCalls > maxWebSearches:
			return nil, nil, nil, badRequest("invalid_value", "max_tool_calls", "max_tool_calls must be between 1 and %d.", maxWebSearches)
		case meta.WebSearch != nil:
			meta.WebSearch.MaxUses = int(*b.MaxToolCalls)
		default:
			dropped = append(dropped, "max_tool_calls") // only built-in tools count toward it
		}
	}
	if !isNull(b.ToolChoice) {
		meta.ToolChoice = b.ToolChoice
		var tc struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		var str string
		isStr := json.Unmarshal(b.ToolChoice, &str) == nil
		switch {
		case json.Unmarshal(b.ToolChoice, &tc) == nil && tc.Type == "function" && tc.Name != "":
			chat["tool_choice"] = map[string]any{"type": "function", "function": map[string]string{"name": tc.Name}}
		case !isStr && isWebSearchType(tc.Type):
			if meta.WebSearch == nil {
				return nil, nil, nil, badRequest("invalid_value", "tool_choice", "tool_choice names web_search, but no web_search tool was declared.")
			}
			// Force a tool: with only web search declared that is the search.
			if nFunctions > 0 {
				chat["tool_choice"] = "required"
			} else {
				meta.RequireTool = true
			}
		case isStr && str == "required" && nFunctions == 0 && meta.WebSearch != nil:
			meta.RequireTool = true
		case isStr && str == "none" && meta.WebSearch != nil:
			meta.WebSearch = nil // no tools at all, the search included
			chat["tool_choice"] = b.ToolChoice
		default:
			chat["tool_choice"] = b.ToolChoice
		}
	}
	meta.TextFormat = json.RawMessage(`{"type":"text"}`)
	if b.Text != nil && !isNull(b.Text.Format) {
		var f map[string]json.RawMessage
		if err := json.Unmarshal(b.Text.Format, &f); err != nil {
			return nil, nil, nil, badRequest("invalid_type", "text.format", "text.format must be an object.")
		}
		var typ string
		_ = json.Unmarshal(f["type"], &typ)
		switch typ {
		case "text", "json_object":
			chat["response_format"] = map[string]string{"type": typ}
		case "json_schema":
			js := map[string]json.RawMessage{}
			for _, k := range []string{"name", "description", "schema", "strict"} {
				if v, ok := f[k]; ok {
					js[k] = v
				}
			}
			chat["response_format"] = map[string]any{"type": "json_schema", "json_schema": js}
		default:
			return nil, nil, nil, badRequest("invalid_value", "text.format.type", "text.format.type must be text, json_object or json_schema.")
		}
		meta.TextFormat = b.Text.Format
	}
	out, err := json.Marshal(chat)
	return out, meta, dropped, err
}

// maxWebSearches bounds max_tool_calls.
const maxWebSearches = 50

// isWebSearchType accepts the Responses web search tool types, dated
// variants included (web_search_2025_08_26, web_search_preview).
func isWebSearchType(t string) bool {
	return t == "web_search" || strings.HasPrefix(t, "web_search_")
}

// parseWebSearch validates one web_search tool declaration.
func parseWebSearch(t map[string]json.RawMessage, param string) (*core.WebSearch, error) {
	ws := &core.WebSearch{}
	if raw, ok := t["filters"]; ok && !isNull(raw) {
		var f struct {
			AllowedDomains []string `json:"allowed_domains"`
			BlockedDomains []string `json:"blocked_domains"`
		}
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, decodeErr(err, param+".filters")
		}
		var err error
		if ws.AllowedDomains, err = cleanDomains(f.AllowedDomains, param+".filters.allowed_domains"); err != nil {
			return nil, err
		}
		if ws.BlockedDomains, err = cleanDomains(f.BlockedDomains, param+".filters.blocked_domains"); err != nil {
			return nil, err
		}
		if len(ws.AllowedDomains) > 0 && len(ws.BlockedDomains) > 0 {
			return nil, badRequest("invalid_value", param+".filters", "Use allowed_domains or blocked_domains, not both.")
		}
	}
	if raw, ok := t["user_location"]; ok && !isNull(raw) {
		var loc struct {
			Type string `json:"type"`
			core.UserLocation
		}
		if err := json.Unmarshal(raw, &loc); err != nil {
			return nil, decodeErr(err, param+".user_location")
		}
		if loc.Type != "" && loc.Type != "approximate" {
			return nil, badRequest("invalid_value", param+".user_location.type", "user_location.type must be approximate.")
		}
		if loc.UserLocation != (core.UserLocation{}) {
			ws.UserLocation = &loc.UserLocation
		}
	}
	if raw, ok := t["search_context_size"]; ok && !isNull(raw) {
		if err := json.Unmarshal(raw, &ws.ContextSize); err != nil || !slices.Contains([]string{"low", "medium", "high"}, ws.ContextSize) {
			return nil, badRequest("invalid_value", param+".search_context_size", "search_context_size must be low, medium or high.")
		}
	}
	return ws, nil
}

const maxDomains = 100

func cleanDomains(in []string, param string) ([]string, error) {
	if len(in) > maxDomains {
		return nil, badRequest("invalid_value", param, "At most %d domains are allowed.", maxDomains)
	}
	var out []string
	for _, d := range in {
		d = strings.TrimSpace(d)
		d = strings.TrimPrefix(strings.TrimPrefix(d, "https://"), "http://")
		d = strings.TrimSuffix(d, "/")
		if d == "" {
			continue
		}
		if strings.ContainsAny(d, " \t\n") {
			return nil, badRequest("invalid_value", param, "Invalid domain `%s`.", d)
		}
		out = append(out, d)
	}
	return out, nil
}

func appendItem(msgs []*chatMsgOut, raw json.RawMessage, param string) ([]*chatMsgOut, error) {
	var it respItem
	if err := json.Unmarshal(raw, &it); err != nil {
		return nil, decodeErr(err, param)
	}
	switch it.Type {
	case "reasoning":
		// Opaque reasoning belongs to the model that produced it; drop it.
		return msgs, nil
	case "function_call_output":
		if it.CallID == "" {
			return nil, badRequest("missing_required_parameter", param+".call_id", "function_call_output items need a call_id.")
		}
		content, err := respContent(it.Output, param+".output", true)
		if err != nil {
			return nil, err
		}
		return append(msgs, &chatMsgOut{Role: "tool", ToolCallID: it.CallID, Content: content}), nil
	case "function_call":
		if it.Namespace != nil && *it.Namespace != "" {
			return nil, unsupported(param+".namespace", "Namespaced function calls are not supported; use flat function tools.")
		}
		id := it.CallID
		if id == "" {
			id = it.ID
		}
		if id == "" || it.Name == "" || it.Arguments == nil {
			return nil, badRequest("missing_required_parameter", param, "function_call items need call_id, name and arguments.")
		}
		call := chatToolCall{ID: id, Type: "function", Function: chatFunction{Name: it.Name, Arguments: *it.Arguments}}
		if n := len(msgs); n > 0 && msgs[n-1].Role == "assistant" {
			msgs[n-1].ToolCalls = append(msgs[n-1].ToolCalls, call)
			return msgs, nil
		}
		return append(msgs, &chatMsgOut{Role: "assistant", ToolCalls: []chatToolCall{call}}), nil
	case "message", "":
		switch it.Role {
		case "system", "developer", "user", "assistant":
		case "":
			return nil, badRequest("missing_required_parameter", param+".role", "Message items need a role.")
		default:
			return nil, badRequest("invalid_value", param+".role", "Unsupported message role `%s`.", it.Role)
		}
		content, err := respContent(it.Content, param+".content", it.Role == "user")
		if err != nil {
			return nil, err
		}
		return append(msgs, &chatMsgOut{Role: it.Role, Content: content}), nil
	}
	return nil, unsupported(param+".type", "Only message, function_call, function_call_output and reasoning input items are supported (got `%s`).", it.Type)
}

// respContent converts Responses content (or tool output) into Chat content.
func respContent(raw json.RawMessage, param string, images bool) (any, error) {
	if isNull(raw) {
		return nil, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var parts []respPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, badRequest("invalid_type", param, "Expected text or an array of content parts.")
	}
	out := make([]map[string]any, 0, len(parts))
	for i, p := range parts {
		pp := fmt.Sprintf("%s[%d]", param, i)
		switch p.Type {
		case "input_text", "output_text", "text", "refusal":
			t := p.Text
			if p.Type == "refusal" {
				t = p.Refusal
			}
			if t == nil {
				return nil, badRequest("missing_required_parameter", pp+".text", "Text parts need text.")
			}
			out = append(out, map[string]any{"type": "text", "text": *t})
		case "input_image":
			if !images {
				return nil, unsupported(pp+".type", "Images are only supported in user messages and tool output.")
			}
			if p.FileID != nil && *p.FileID != "" {
				return nil, unsupported(pp+".file_id", "File ID image inputs are not supported; use image_url or a data URL.")
			}
			url, err := imageURL(p.ImageURL)
			if err != nil {
				return nil, badRequest("invalid_type", pp+".image_url", "%s", err.Error())
			}
			out = append(out, map[string]any{"type": "image_url", "image_url": map[string]string{"url": url}})
		default:
			return nil, unsupported(pp+".type", "Unsupported content part type `%s`.", p.Type)
		}
	}
	return out, nil
}

// ---------- Response object ----------

type respUsage struct {
	InputTokens        int `json:"input_tokens"`
	InputTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens        int `json:"output_tokens"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
	TotalTokens int `json:"total_tokens"`
}

func toRespUsage(u *core.Usage) *respUsage {
	if u == nil {
		return nil
	}
	r := &respUsage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, TotalTokens: u.Total()}
	r.InputTokensDetails.CachedTokens = u.CachedTokens
	r.OutputTokensDetails.ReasoningTokens = u.ReasoningTokens
	return r
}

type outText struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Annotations []any  `json:"annotations"`
	Logprobs    []any  `json:"logprobs"`
}

// outItem is a message or function_call output item.
type outItem struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Status  string `json:"status"`
	Role    string `json:"role,omitempty"`
	Content *[]any `json:"content,omitempty"` // outText or outRefusal
	// function_call
	Arguments *string `json:"arguments,omitempty"`
	CallID    string  `json:"call_id,omitempty"`
	Name      string  `json:"name,omitempty"`
}

type outRefusal struct {
	Type    string `json:"type"`
	Refusal string `json:"refusal"`
}

func messageItem(id, status, text string, done bool) outItem {
	content := []any{}
	if done {
		content = append(content, outText{Type: "output_text", Text: text, Annotations: []any{}, Logprobs: []any{}})
	}
	return outItem{ID: id, Type: "message", Status: status, Role: "assistant", Content: &content}
}

func refusalItem(id, text string) outItem {
	content := []any{outRefusal{Type: "refusal", Refusal: text}}
	return outItem{ID: id, Type: "message", Status: "completed", Role: "assistant", Content: &content}
}

func callItem(id, status, callID, name, args string) outItem {
	return outItem{ID: id, Type: "function_call", Status: status, Arguments: &args, CallID: callID, Name: name}
}

type respError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type respObject struct {
	ID                 string          `json:"id"`
	Object             string          `json:"object"`
	CreatedAt          int64           `json:"created_at"`
	Status             string          `json:"status"`
	Error              *respError      `json:"error"`
	IncompleteDetails  any             `json:"incomplete_details"`
	Instructions       *string         `json:"instructions"`
	MaxOutputTokens    *int64          `json:"max_output_tokens"`
	Model              string          `json:"model"`
	Output             []outItem       `json:"output"`
	ParallelToolCalls  bool            `json:"parallel_tool_calls"`
	PreviousResponseID *string         `json:"previous_response_id"`
	Reasoning          any             `json:"reasoning"`
	Store              bool            `json:"store"`
	Temperature        *float64        `json:"temperature"`
	Text               any             `json:"text"`
	ToolChoice         json.RawMessage `json:"tool_choice"`
	Tools              json.RawMessage `json:"tools"`
	TopP               *float64        `json:"top_p"`
	Truncation         string          `json:"truncation"`
	Usage              *respUsage      `json:"usage"`
	User               *string         `json:"user"`
	Metadata           struct{}        `json:"metadata"`
}

func (m *respMeta) object(id string, created int64, model, status string, output []outItem, usage *core.Usage) respObject {
	tools, choice := m.Tools, m.ToolChoice
	if tools == nil {
		tools = json.RawMessage("[]")
	}
	if choice == nil {
		choice = json.RawMessage(`"auto"`)
	}
	if output == nil {
		output = []outItem{}
	}
	return respObject{
		ID: id, Object: "response", CreatedAt: created, Status: status, Instructions: m.Instructions,
		MaxOutputTokens: m.MaxOutputTokens, Model: model, Output: output, ParallelToolCalls: m.ParallelToolCalls,
		Reasoning: map[string]*string{"effort": m.Effort, "summary": m.Summary},
		Text:      map[string]json.RawMessage{"format": m.TextFormat}, ToolChoice: choice, Tools: tools,
		Truncation: "disabled", Usage: toRespUsage(usage), User: m.User,
	}
}

// finishStatus maps a chat finish reason to a Response status and details.
func finishStatus(finish string) (string, any) {
	switch finish {
	case "length":
		return "incomplete", map[string]string{"reason": "max_output_tokens"}
	case "content_filter":
		return "incomplete", map[string]string{"reason": "content_filter"}
	}
	return "completed", nil
}
