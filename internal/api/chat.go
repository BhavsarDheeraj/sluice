package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

const (
	maxMessages = 2048
	maxTools    = 128
	maxStops    = 16
)

// droppedParams are accepted for SDK compatibility and ignored, in the order
// they are reported in x-gateway-dropped-params.
var droppedParams = []string{
	"temperature", "top_p", "top_k", "seed", "presence_penalty", "frequency_penalty", "logit_bias",
	"logprobs", "top_logprobs", "metadata", "service_tier", "store", "verbosity",
	"prediction", "modalities",
}

var efforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// chatInput is a validated chat request before images are loaded.
type chatInput struct {
	Model        string
	Stream       bool
	IncludeUsage bool
	User         string // client `user` (or safety_identifier)
	CacheKey     string // client `prompt_cache_key`
	Req          *core.Request
	images       []*core.Part // parts whose Image only carries the URL so far
}

type chatBody struct {
	Model         *string           `json:"model"`
	Messages      []json.RawMessage `json:"messages"`
	Stream        *bool             `json:"stream"`
	StreamOptions *struct {
		IncludeUsage *bool `json:"include_usage"`
	} `json:"stream_options"`
	MaxTokens           *int64            `json:"max_tokens"`
	MaxCompletionTokens *int64            `json:"max_completion_tokens"`
	N                   *int64            `json:"n"`
	Tools               []json.RawMessage `json:"tools"`
	ToolChoice          json.RawMessage   `json:"tool_choice"`
	Functions           []json.RawMessage `json:"functions"`
	FunctionCall        json.RawMessage   `json:"function_call"`
	ParallelToolCalls   *bool             `json:"parallel_tool_calls"`
	ResponseFormat      json.RawMessage   `json:"response_format"`
	ReasoningEffort     *string           `json:"reasoning_effort"`
	Stop                json.RawMessage   `json:"stop"`
	User                *string           `json:"user"`
	SafetyIdentifier    *string           `json:"safety_identifier"`
	PromptCacheKey      *string           `json:"prompt_cache_key"`
	Modalities          []string          `json:"modalities"`
}

type chatMessage struct {
	Role         string          `json:"role"`
	Content      json.RawMessage `json:"content"`
	Name         string          `json:"name"`
	ToolCalls    []chatToolCall  `json:"tool_calls"`
	ToolCallID   string          `json:"tool_call_id"`
	FunctionCall *chatFunction   `json:"function_call"`
	Refusal      *string         `json:"refusal"`
}

type chatToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function chatFunction `json:"function"`
}

type chatFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type chatPart struct {
	Type     string          `json:"type"`
	Text     *string         `json:"text"`
	Refusal  *string         `json:"refusal"`
	ImageURL json.RawMessage `json:"image_url"`
}

type chatTool struct {
	Type     string `json:"type"`
	Function *struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		Strict      *bool           `json:"strict"`
	} `json:"function"`
}

func badRequest(code, param, format string, a ...any) *core.GatewayError {
	e := core.Errf(400, code, format, a...)
	e.Param = param
	return e
}

func unsupported(param, format string, a ...any) *core.GatewayError {
	return badRequest("unsupported_parameter", param, format, a...)
}

// decodeErr turns a json decoding error into a 400 naming the field.
func decodeErr(err error, prefix string) *core.GatewayError {
	var te *json.UnmarshalTypeError
	if errors.As(err, &te) {
		param := te.Field
		if prefix != "" && param != "" {
			param = prefix + "." + param
		} else if param == "" {
			param = prefix
		}
		return badRequest("invalid_type", param, "Invalid type for `%s`: expected %s.", param, te.Type)
	}
	return badRequest("invalid_json", prefix, "We could not parse the JSON body of your request.")
}

func isNull(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || bytes.Equal(raw, []byte("null"))
}

// parseChat validates a Chat Completions body. Unknown fields are ignored.
func parseChat(raw []byte) (*chatInput, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, badRequest("invalid_json", "", "The request body must be a JSON object.")
	}
	var b chatBody
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, decodeErr(err, "")
	}
	if b.Model == nil || strings.TrimSpace(*b.Model) == "" {
		return nil, badRequest("missing_required_parameter", "model", "You must provide a model parameter.")
	}
	in := &chatInput{Model: strings.TrimSpace(*b.Model), Req: &core.Request{}}
	req := in.Req
	if b.Stream != nil {
		in.Stream = *b.Stream
	}
	req.Stream = in.Stream
	if b.StreamOptions != nil && b.StreamOptions.IncludeUsage != nil {
		in.IncludeUsage = *b.StreamOptions.IncludeUsage
	}
	if b.N != nil && *b.N != 1 {
		return nil, unsupported("n", "Only n=1 is supported.")
	}
	for _, p := range []*int64{b.MaxTokens, b.MaxCompletionTokens} {
		if p == nil {
			continue
		}
		if *p < 1 || *p > 1<<30 {
			return nil, badRequest("invalid_value", "max_tokens", "max_tokens must be a positive integer.")
		}
		req.MaxTokens = max(req.MaxTokens, int(*p))
	}
	if b.Modalities != nil && !(len(b.Modalities) == 1 && b.Modalities[0] == "text") {
		return nil, unsupported("modalities", "Only text output is supported (modalities: [\"text\"]).")
	}
	for _, k := range droppedParams {
		if v, ok := fields[k]; ok && !isNull(v) {
			req.Dropped = append(req.Dropped, k)
		}
	}
	if b.ReasoningEffort != nil && *b.ReasoningEffort != "" {
		if !slices.Contains(efforts, *b.ReasoningEffort) {
			return nil, badRequest("invalid_value", "reasoning_effort", "reasoning_effort must be one of %s.", strings.Join(efforts, ", "))
		}
		req.ReasoningEffort = *b.ReasoningEffort
	}
	if b.User != nil {
		in.User = *b.User
	} else if b.SafetyIdentifier != nil {
		in.User = *b.SafetyIdentifier
	}
	if b.PromptCacheKey != nil {
		in.CacheKey = *b.PromptCacheKey
	}
	req.ParallelToolCalls = b.ParallelToolCalls

	var err error
	if req.Stop, err = parseStop(b.Stop); err != nil {
		return nil, err
	}
	if req.Tools, err = parseTools(b.Tools, b.Functions); err != nil {
		return nil, err
	}
	if req.ToolChoice, err = parseToolChoice(b.ToolChoice, b.FunctionCall, req.Tools); err != nil {
		return nil, err
	}
	if req.ResponseFormat, err = parseResponseFormat(b.ResponseFormat); err != nil {
		return nil, err
	}
	if len(b.Messages) == 0 || len(b.Messages) > maxMessages {
		return nil, badRequest("invalid_value", "messages", "messages must contain between 1 and %d entries.", maxMessages)
	}
	if req.Messages, err = parseMessages(b.Messages); err != nil {
		return nil, err
	}
	for i := range req.Messages {
		for j := range req.Messages[i].Parts {
			if p := &req.Messages[i].Parts[j]; p.Type == "image" {
				in.images = append(in.images, p)
			}
		}
	}
	if len(in.images) > maxImagesPerRequest {
		return nil, invalidImage(fmt.Sprintf("At most %d images are allowed per request.", maxImagesPerRequest))
	}
	return in, nil
}

func parseStop(raw json.RawMessage) ([]string, error) {
	if isNull(raw) {
		return nil, nil
	}
	var list []string
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		list = []string{one}
	} else if err := json.Unmarshal(raw, &list); err != nil {
		return nil, badRequest("invalid_type", "stop", "stop must be a string or an array of strings.")
	}
	list = slices.DeleteFunc(list, func(s string) bool { return s == "" })
	if len(list) > maxStops {
		return nil, badRequest("invalid_value", "stop", "At most %d stop sequences are allowed.", maxStops)
	}
	return list, nil
}

var emptyParams = json.RawMessage(`{"type":"object","properties":{}}`)

func parseTools(tools, functions []json.RawMessage) ([]core.Tool, error) {
	var out []core.Tool
	add := func(param, name, desc string, params json.RawMessage, strict bool) error {
		if name == "" {
			return badRequest("missing_required_parameter", param+".name", "Tool functions need a name.")
		}
		if slices.ContainsFunc(out, func(t core.Tool) bool { return t.Name == name }) {
			return unsupported(param+".name", "Tool names must be unique; `%s` appears twice.", name)
		}
		if isNull(params) {
			params = emptyParams
		} else if p := bytes.TrimSpace(params); p[0] != '{' || !json.Valid(p) {
			return badRequest("invalid_type", param+".parameters", "Tool parameters must be a JSON Schema object.")
		}
		out = append(out, core.Tool{Name: name, Description: desc, Parameters: bytes.TrimSpace(params), Strict: strict})
		return nil
	}
	for i, raw := range tools {
		param := fmt.Sprintf("tools[%d]", i)
		var t chatTool
		if err := json.Unmarshal(raw, &t); err != nil {
			return nil, decodeErr(err, param)
		}
		if t.Type != "function" && t.Type != "" {
			return nil, unsupported(param+".type", "Only function tools are supported (got `%s`).", t.Type)
		}
		if t.Function == nil {
			return nil, badRequest("missing_required_parameter", param+".function", "Function tools need a function object.")
		}
		f := t.Function
		if err := add(param+".function", f.Name, f.Description, f.Parameters, f.Strict != nil && *f.Strict); err != nil {
			return nil, err
		}
	}
	for i, raw := range functions {
		param := fmt.Sprintf("functions[%d]", i)
		var f struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		}
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, decodeErr(err, param)
		}
		if err := add(param, f.Name, f.Description, f.Parameters, false); err != nil {
			return nil, err
		}
	}
	if len(out) > maxTools {
		return nil, unsupported("tools", "At most %d tools are supported.", maxTools)
	}
	return out, nil
}

func parseToolChoice(raw, functionCall json.RawMessage, tools []core.Tool) (string, error) {
	param := "tool_choice"
	if isNull(raw) {
		raw, param = functionCall, "function_call"
	}
	if isNull(raw) {
		return "", nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		switch s {
		case "auto", "none":
		case "required":
			if param == "function_call" {
				return "", badRequest("invalid_value", param, "function_call must be none, auto or {\"name\": ...}.")
			}
		default:
			return "", badRequest("invalid_value", param, "%s must be none, auto, required or a function.", param)
		}
		if len(tools) == 0 {
			return "", nil
		}
		return s, nil
	}
	var obj struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", decodeErr(err, param)
	}
	if obj.Type != "" && obj.Type != "function" {
		return "", unsupported(param+".type", "Only function tool choices are supported (got `%s`).", obj.Type)
	}
	name := obj.Name
	if obj.Function != nil {
		name = obj.Function.Name
	}
	if !slices.ContainsFunc(tools, func(t core.Tool) bool { return t.Name == name }) {
		return "", badRequest("invalid_value", param, "%s names `%s`, which is not one of the tools.", param, name)
	}
	return "function:" + name, nil
}

func parseResponseFormat(raw json.RawMessage) (*core.ResponseFormat, error) {
	if isNull(raw) {
		return nil, nil
	}
	var f struct {
		Type       string `json:"type"`
		JSONSchema *struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Schema      json.RawMessage `json:"schema"`
			Strict      *bool           `json:"strict"`
		} `json:"json_schema"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, decodeErr(err, "response_format")
	}
	switch f.Type {
	case "text", "json_object":
		return &core.ResponseFormat{Type: f.Type}, nil
	case "json_schema":
		if f.JSONSchema == nil {
			return nil, badRequest("missing_required_parameter", "response_format.json_schema", "json_schema response formats need a json_schema object.")
		}
		js := f.JSONSchema
		rf := &core.ResponseFormat{Type: "json_schema", Name: js.Name, Description: js.Description, Strict: js.Strict != nil && *js.Strict}
		if rf.Name == "" {
			rf.Name = "response"
		}
		if !isNull(js.Schema) {
			if s := bytes.TrimSpace(js.Schema); s[0] != '{' {
				return nil, badRequest("invalid_type", "response_format.json_schema.schema", "The schema must be a JSON Schema object.")
			}
			rf.Schema = bytes.TrimSpace(js.Schema)
		}
		return rf, nil
	}
	return nil, badRequest("invalid_value", "response_format.type", "response_format.type must be text, json_object or json_schema.")
}

// parseMessages decodes messages and repairs tool pairing the way LiteLLM
// does: unknown tool results become user text, and unanswered tool calls get
// a "(no result)" before the next non-tool message.
//
// Call ids are scoped to their assistant turn: a client may reuse an id in a
// later turn (call_0 every round, or call_<name> from OpenAI's deprecated functions API), so a repeated id
// is renamed to a fresh one and the following tool results follow the rename.
// Upstreams reject duplicate tool ids.
func parseMessages(raws []json.RawMessage) ([]core.Message, error) {
	out := make([]core.Message, 0, len(raws))
	type call struct{ orig, id string }
	var pending []call // unanswered calls of the latest assistant turn
	used := map[string]bool{}
	fresh := func(id string) string {
		for n := 2; used[id]; n++ {
			if c := fmt.Sprintf("%s_%d", id, n); !used[c] {
				id = c
			}
		}
		used[id] = true
		return id
	}
	flush := func() {
		for _, c := range pending {
			out = append(out, core.Message{Role: "tool", ToolCallID: c.id, Parts: []core.Part{{Type: "text", Text: "(no result)"}}})
		}
		pending = nil
	}
	for i, raw := range raws {
		param := fmt.Sprintf("messages[%d]", i)
		var m chatMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, decodeErr(err, param)
		}
		msg := core.Message{Role: m.Role, Name: m.Name}
		switch m.Role {
		case "function":
			if m.Name == "" {
				return nil, badRequest("missing_required_parameter", param+".name", "function messages need a name.")
			}
			msg.Role, msg.ToolCallID, msg.Name = "tool", "call_"+m.Name, ""
			fallthrough
		case "tool":
			if m.Role == "tool" {
				msg.ToolCallID = m.ToolCallID
			}
			parts, err := parseContent(m.Content, param+".content", true)
			if err != nil {
				return nil, err
			}
			msg.Parts = parts
			if k := slices.IndexFunc(pending, func(c call) bool { return c.orig == msg.ToolCallID }); k >= 0 {
				msg.ToolCallID = pending[k].id
				pending = slices.Delete(pending, k, k+1)
				out = append(out, msg)
				continue
			}
			flush()
			label := msg.ToolCallID
			if label == "" {
				label = "unknown"
			}
			out = append(out, core.Message{Role: "user", Parts: append([]core.Part{{Type: "text", Text: "Tool result (" + label + "):"}}, parts...)})
			continue
		case "system", "developer", "user":
			flush()
			parts, err := parseContent(m.Content, param+".content", m.Role == "user")
			if err != nil {
				return nil, err
			}
			msg.Parts = parts
		case "assistant":
			flush()
			parts, err := parseAssistantContent(m, param)
			if err != nil {
				return nil, err
			}
			msg.Parts = parts
			calls := m.ToolCalls
			if m.FunctionCall != nil && len(calls) == 0 {
				calls = []chatToolCall{{ID: "call_" + m.FunctionCall.Name, Function: *m.FunctionCall}}
			}
			for j, c := range calls {
				cp := fmt.Sprintf("%s.tool_calls[%d]", param, j)
				if c.Type != "" && c.Type != "function" {
					return nil, unsupported(cp+".type", "Only function tool calls are supported.")
				}
				if c.ID == "" || c.Function.Name == "" {
					return nil, badRequest("missing_required_parameter", cp, "Tool calls need an id and a function name.")
				}
				args := c.Function.Arguments
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				id := fresh(c.ID)
				msg.ToolCalls = append(msg.ToolCalls, core.ToolCall{ID: id, Name: c.Function.Name, Arguments: args})
				pending = append(pending, call{c.ID, id})
			}
			if len(msg.Parts) == 0 && len(msg.ToolCalls) == 0 {
				continue // an empty assistant turn carries nothing
			}
		case "":
			return nil, badRequest("missing_required_parameter", param+".role", "Messages need a role.")
		default:
			return nil, badRequest("invalid_value", param+".role", "Unsupported role `%s`.", m.Role)
		}
		out = append(out, msg)
	}
	if len(out) == 0 {
		return nil, badRequest("invalid_value", "messages", "messages must contain at least one non-empty message.")
	}
	return out, nil
}

func parseAssistantContent(m chatMessage, param string) ([]core.Part, error) {
	parts, err := parseContent(m.Content, param+".content", false)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 && m.Refusal != nil && *m.Refusal != "" {
		parts = []core.Part{{Type: "text", Text: *m.Refusal}}
	}
	return parts, nil
}

// parseContent accepts a string, null or an array of content parts. Images
// are only allowed where allowImages is set; they are returned with only
// Image.URL filled in, to be loaded later.
func parseContent(raw json.RawMessage, param string, allowImages bool) ([]core.Part, error) {
	if isNull(raw) {
		return nil, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "" {
			return nil, nil
		}
		return []core.Part{{Type: "text", Text: s}}, nil
	}
	var list []chatPart
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, badRequest("invalid_type", param, "Content must be a string or an array of content parts.")
	}
	var out []core.Part
	for i, p := range list {
		pp := fmt.Sprintf("%s[%d]", param, i)
		switch p.Type {
		case "text", "input_text", "output_text", "refusal":
			t := p.Text
			if p.Type == "refusal" {
				t = p.Refusal
			}
			if t == nil {
				return nil, badRequest("missing_required_parameter", pp+".text", "Text parts need text.")
			}
			if *t != "" {
				out = append(out, core.Part{Type: "text", Text: *t})
			}
		case "image_url", "input_image":
			if !allowImages {
				return nil, unsupported(pp+".type", "Images are only supported in user and tool messages.")
			}
			url, err := imageURL(p.ImageURL)
			if err != nil {
				return nil, badRequest("invalid_type", pp+".image_url", "%s", err.Error())
			}
			out = append(out, core.Part{Type: "image", Image: &core.Image{URL: url}})
		default:
			return nil, unsupported(pp+".type", "Unsupported content part type `%s`; use text or image_url.", p.Type)
		}
	}
	return out, nil
}

func imageURL(raw json.RawMessage) (string, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		return s, nil
	}
	var o struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(raw, &o) == nil && o.URL != "" {
		return o.URL, nil
	}
	return "", errors.New("image_url must be a URL string or {\"url\": ...}.")
}

// loadImages fetches every pending image, enforcing the per-request total.
// loadImages fetches remote images and decodes inline ones. Each remote
// image reserves maxImageBytes of the shared byte budget before it is
// downloaded (inline ones are already counted with the body); the returned
// release frees the reservations and must be called when the request ends.
func (in *chatInput) loadImages(ctx context.Context, l *ImageLoader, budget *byteBudget) (func(), error) {
	var held []func()
	release := func() {
		for _, f := range held {
			f()
		}
	}
	total := 0
	for _, p := range in.images {
		if !strings.HasPrefix(p.Image.URL, "data:") {
			rel, err := budget.acquire(ctx, maxImageBytes)
			if err != nil {
				return release, err
			}
			held = append(held, rel)
		}
		img, err := l.Load(ctx, p.Image.URL)
		if err != nil {
			return release, err
		}
		if total += len(img.Data); total > maxImageBytesPerReq {
			return release, invalidImage("Images may total at most 40 MiB per request.")
		}
		p.Image = img
	}
	in.images = nil
	return release, nil
}
