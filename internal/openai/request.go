package openai

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

// Wire shapes for POST /v1/responses. Only the fields the gateway sends.

type responsesRequest struct {
	Model             string     `json:"model"`
	Input             []any      `json:"input"`
	Tools             []any      `json:"tools,omitempty"` // tool or webSearchTool
	MaxToolCalls      int        `json:"max_tool_calls,omitempty"`
	ToolChoice        any        `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool      `json:"parallel_tool_calls,omitempty"`
	Text              *textOpts  `json:"text,omitempty"`
	MaxOutputTokens   int        `json:"max_output_tokens,omitempty"`
	Reasoning         *reasoning `json:"reasoning,omitempty"`
	SafetyIdentifier  string     `json:"safety_identifier,omitempty"`
	PromptCacheKey    string     `json:"prompt_cache_key,omitempty"`
	Store             bool       `json:"store"`
	Stream            bool       `json:"stream"`
}

type messageItem struct {
	Type    string        `json:"type"`
	Role    string        `json:"role"`
	Content []contentPart `json:"content"`
}

type contentPart struct {
	Type     string  `json:"type"`
	Text     *string `json:"text,omitempty"`
	ImageURL string  `json:"image_url,omitempty"`
}

type functionCallItem struct {
	Type      string `json:"type"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type functionCallOutputItem struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output any    `json:"output"` // string, or []contentPart when images are present
}

type tool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	// Always explicit: Responses otherwise normalizes schemas toward strict.
	Strict bool `json:"strict"`
}

type webSearchTool struct {
	Type              string             `json:"type"`
	Filters           *webSearchFilters  `json:"filters,omitempty"`
	UserLocation      *webSearchLocation `json:"user_location,omitempty"`
	SearchContextSize string             `json:"search_context_size,omitempty"`
}

type webSearchFilters struct {
	AllowedDomains []string `json:"allowed_domains,omitempty"`
	BlockedDomains []string `json:"blocked_domains,omitempty"`
}

type webSearchLocation struct {
	Type string `json:"type"`
	core.UserLocation
}

type namedToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type textOpts struct {
	Format textFormat `json:"format"`
}

type textFormat struct {
	Type        string          `json:"type"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Schema      json.RawMessage `json:"schema,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

type reasoning struct {
	Effort string `json:"effort"`
}

// minOutputTokens is the smallest max_output_tokens the Responses API accepts.
const minOutputTokens = 16

var defaultSchema = json.RawMessage(`{"type":"object","properties":{}}`)

// buildRequest translates the canonical Chat request into a Responses body.
// It may append to req.Dropped.
func buildRequest(model string, req *core.Request) ([]byte, error) {
	out := responsesRequest{
		Model:             model,
		Input:             buildInput(req.Messages),
		ParallelToolCalls: req.ParallelToolCalls,
		Store:             false,
		Stream:            true,
	}
	for _, t := range req.Tools {
		params := t.Parameters
		if len(params) == 0 {
			params = defaultSchema
		}
		out.Tools = append(out.Tools, tool{Type: "function", Name: t.Name, Description: t.Description, Parameters: params, Strict: t.Strict})
	}
	if ws := req.WebSearch; ws != nil {
		wt := webSearchTool{Type: "web_search", SearchContextSize: ws.ContextSize}
		if len(ws.AllowedDomains) > 0 || len(ws.BlockedDomains) > 0 {
			wt.Filters = &webSearchFilters{AllowedDomains: ws.AllowedDomains, BlockedDomains: ws.BlockedDomains}
		}
		if ws.UserLocation != nil {
			wt.UserLocation = &webSearchLocation{Type: "approximate", UserLocation: *ws.UserLocation}
		}
		out.Tools = append(out.Tools, wt)
		out.MaxToolCalls = ws.MaxUses
	}
	switch tc := req.ToolChoice; {
	case tc == "auto" || tc == "none" || tc == "required":
		out.ToolChoice = tc
	case strings.HasPrefix(tc, "function:"):
		out.ToolChoice = namedToolChoice{Type: "function", Name: strings.TrimPrefix(tc, "function:")}
	}
	if rf := req.ResponseFormat; rf != nil {
		switch rf.Type {
		case "json_schema":
			name, schema, strict := rf.Name, rf.Schema, rf.Strict
			if name == "" {
				name = "response"
			}
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object"}`)
			}
			out.Text = &textOpts{Format: textFormat{Type: "json_schema", Name: name, Description: rf.Description, Schema: schema, Strict: &strict}}
		case "json_object":
			out.Text = &textOpts{Format: textFormat{Type: "json_object"}}
		}
	}
	if req.MaxTokens > 0 {
		out.MaxOutputTokens = max(req.MaxTokens, minOutputTokens)
	}
	if e := mapEffort(model, req.ReasoningEffort); e != "" {
		out.Reasoning = &reasoning{Effort: e}
	}
	out.PromptCacheKey = req.PromptCacheKey
	if req.User != "" {
		sum := sha256.Sum256([]byte(req.User))
		out.SafetyIdentifier = hex.EncodeToString(sum[:])
	}
	if len(req.Stop) > 0 && !slices.Contains(req.Dropped, "stop") {
		req.Dropped = append(req.Dropped, "stop")
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func buildInput(msgs []core.Message) []any {
	items := make([]any, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case "system", "developer":
			var parts []contentPart
			for _, p := range m.Parts {
				if p.Type == "text" {
					parts = append(parts, textPart("input_text", p.Text))
				}
			}
			if len(parts) == 0 {
				parts = []contentPart{textPart("input_text", "")}
			}
			items = append(items, messageItem{Type: "message", Role: "developer", Content: parts})
		case "user":
			parts := inputParts(m.Parts)
			if len(parts) == 0 {
				parts = []contentPart{textPart("input_text", "")}
			}
			items = append(items, messageItem{Type: "message", Role: "user", Content: parts})
		case "assistant":
			var parts []contentPart
			for _, p := range m.Parts {
				if p.Type == "text" && p.Text != "" {
					parts = append(parts, textPart("output_text", p.Text))
				}
			}
			if len(parts) > 0 {
				items = append(items, messageItem{Type: "message", Role: "assistant", Content: parts})
			}
			for _, tc := range m.ToolCalls {
				args := tc.Arguments
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				items = append(items, functionCallItem{Type: "function_call", CallID: tc.ID, Name: tc.Name, Arguments: args})
			}
		case "tool":
			items = append(items, functionCallOutputItem{Type: "function_call_output", CallID: m.ToolCallID, Output: toolOutput(m.Parts)})
		}
	}
	return items
}

func inputParts(ps []core.Part) []contentPart {
	var parts []contentPart
	for _, p := range ps {
		switch {
		case p.Type == "text":
			parts = append(parts, textPart("input_text", p.Text))
		case p.Type == "image" && p.Image != nil:
			parts = append(parts, contentPart{Type: "input_image", ImageURL: imageURL(p.Image)})
		}
	}
	return parts
}

// toolOutput is a plain string unless the tool result carries images.
func toolOutput(ps []core.Part) any {
	var sb strings.Builder
	for _, p := range ps {
		if p.Type == "image" && p.Image != nil {
			return inputParts(ps)
		}
		sb.WriteString(p.Text)
	}
	return sb.String()
}

func textPart(typ, s string) contentPart { return contentPart{Type: typ, Text: &s} }

func imageURL(img *core.Image) string {
	if strings.HasPrefix(img.URL, "https://") {
		return img.URL
	}
	return "data:" + img.MediaType + ";base64," + base64.StdEncoding.EncodeToString(img.Data)
}

// rejectsNone lists model prefixes whose reasoning.effort cannot be "none".
var rejectsNone = []string{"gpt-6.2-", "gpt-6-astra", "gpt-6.1-sol"}

func mapEffort(model, e string) string {
	noNone := slices.ContainsFunc(rejectsNone, func(p string) bool { return strings.HasPrefix(model, p) })
	switch e {
	case "none":
		if noNone {
			return "low"
		}
	case "minimal":
		// The GPT-6 family has no "minimal" level; "none" (or "low") is the closest.
		if noNone {
			return "low"
		}
		if strings.HasPrefix(model, "gpt-6") {
			return "none"
		}
	}
	return e
}
