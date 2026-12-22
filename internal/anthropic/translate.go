package anthropic

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

type wireRequest struct {
	Model     string `json:"model"`
	MaxTokens int    `json:"max_tokens"`
	// System is the whole system prompt as text; it goes out as SystemBlocks.
	System        string          `json:"-"`
	SystemBlocks  []systemBlock   `json:"system,omitempty"`
	Messages      []wireMessage   `json:"messages"`
	Tools         []wireTool      `json:"tools,omitempty"`
	ToolChoice    *wireToolChoice `json:"tool_choice,omitempty"`
	StopSequences []string        `json:"stop_sequences,omitempty"`
	OutputConfig  *outputConfig   `json:"output_config,omitempty"`
	Metadata      *wireMetadata   `json:"metadata,omitempty"`
	// CacheControl turns on automatic prompt caching: Anthropic puts the
	// breakpoint on the last cacheable block and moves it as the chat grows.
	CacheControl *cacheControl `json:"cache_control,omitempty"`
	Stream       bool          `json:"stream"`
}

type cacheControl struct {
	Type string `json:"type"`
}

// systemBlock is one text block of the system prompt. The client's own system
// prompt carries a cache breakpoint: automatic caching writes only at the last
// block of a request, so without it the tools and system prompt would be
// written again by every new conversation instead of read from the cache.
type systemBlock struct {
	Type         string        `json:"type"`
	Text         string        `json:"text"`
	CacheControl *cacheControl `json:"cache_control,omitempty"`
}

// autoCache is set on every request. Prompts under the model's minimum
// cacheable length are simply not cached.
var autoCache = &cacheControl{Type: "ephemeral"}

type wireMessage struct {
	Role    string      `json:"role"`
	Content []wireBlock `json:"content"`
}

type wireBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	Source    *imageSource    `json:"source,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   any             `json:"content,omitempty"` // tool_result: string or []wireBlock
}

type imageSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

// wireTool is a client function tool, or (Type set) a server tool.
type wireTool struct {
	Type        string          `json:"type,omitempty"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema,omitempty"`
	Strict      bool            `json:"strict,omitempty"`
	// web_search server tool
	MaxUses        int                `json:"max_uses,omitempty"`
	AllowedDomains []string           `json:"allowed_domains,omitempty"`
	BlockedDomains []string           `json:"blocked_domains,omitempty"`
	UserLocation   *webSearchLocation `json:"user_location,omitempty"`
}

type webSearchLocation struct {
	Type string `json:"type"`
	core.UserLocation
}

// Anthropic's server-side web search tool.
const (
	webSearchType = "web_search_20250305"
	webSearchName = "web_search"
)

type wireToolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse bool   `json:"disable_parallel_tool_use,omitempty"`
}

type outputConfig struct {
	Effort string        `json:"effort,omitempty"`
	Format *outputFormat `json:"format,omitempty"`
}

type outputFormat struct {
	Type   string          `json:"type"`
	Schema json.RawMessage `json:"schema"`
}

type wireMetadata struct {
	UserID string `json:"user_id"`
}

const (
	maxTokensCap     = 128000
	maxStrictTools   = 20
	maxStopSequences = 4
	jsonObjectPrompt = "Respond with a single valid JSON object and nothing else."
	anyToolPrompt    = "You must call one of the provided tools."
)

var defaultParams = json.RawMessage(`{"type":"object","properties":{}}`)

// Models that 400 on tool_choice "any"/"tool".
var noForcedChoice = []string{"claude-opus-5-5", "claude-sonnet-5-5", "claude-fable-", "claude-mythos-"}

// mapping restores client tool ids and names that were sanitized on the way up.
type mapping struct{ ids, names *nameMap }

type nameMap struct{ fwd, rev map[string]string }

func newNameMap() *nameMap { return &nameMap{fwd: map[string]string{}, rev: map[string]string{}} }

// get returns the upstream-safe form of orig, stable within one request. Two
// originals that sanitize to the same string are told apart by a hash suffix.
func (m *nameMap) get(orig string) string {
	if s, ok := m.fwd[orig]; ok {
		return s
	}
	s := sanitizeName(orig)
	if prev, taken := m.rev[s]; taken && prev != orig {
		h := sha256.Sum256([]byte(orig))
		s += "_" + hex.EncodeToString(h[:4])
	}
	m.fwd[orig], m.rev[s] = s, orig
	return s
}

func (m *nameMap) original(s string) string {
	if o, ok := m.rev[s]; ok {
		return o
	}
	return s
}

// sanitizeName maps s onto ^[a-zA-Z0-9_-]+$ by replacing other bytes with '_'.
func sanitizeName(s string) string {
	if s == "" {
		return "_"
	}
	b := []byte(s)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			b[i] = '_'
		}
	}
	return string(b)
}

func buildRequest(model string, req *core.Request, log *slog.Logger) (*wireRequest, *mapping, error) {
	m := &mapping{ids: newNameMap(), names: newNameMap()}
	if req.WebSearch != nil {
		// Reserve the server tool's name: a client function called
		// web_search gets a suffixed upstream name instead of colliding.
		m.names.rev[webSearchName] = "\x00server:" + webSearchName
	}
	w := &wireRequest{Model: model, MaxTokens: maxTokens(model, req.MaxTokens), CacheControl: autoCache, Stream: true}

	var system []string
	msgs := req.Messages
	for len(msgs) > 0 && isSystem(msgs[0].Role) {
		if t := joinText(msgs[0].Parts); t != "" {
			system = append(system, t)
		}
		msgs = msgs[1:]
	}
	clientSystem := len(system) // what follows is added per request by this adapter

	// Tools first so declared names claim their sanitized form before history does.
	strict, unstrict := 0, 0
	for _, t := range req.Tools {
		params := t.Parameters
		if len(bytes.TrimSpace(params)) == 0 || string(bytes.TrimSpace(params)) == "null" {
			params = defaultParams
		}
		wt := wireTool{Name: m.names.get(t.Name), Description: t.Description, InputSchema: params}
		if t.Strict {
			s, err := sanitizeSchema(params)
			switch {
			case err != nil: // recursive or unparsable: Anthropic can't constrain it, so send it as a plain tool
				if log != nil {
					log.Warn("anthropic: strict tool schema unsupported, sending non-strict", "tool", t.Name, "err", err)
				}
			case strict < maxStrictTools:
				strict++
				wt.Strict, wt.InputSchema = true, s
			default:
				unstrict++
			}
		}
		w.Tools = append(w.Tools, wt)
	}
	if unstrict > 0 && log != nil {
		log.Warn("anthropic: too many strict tools, sending extras non-strict", "model", model, "strict", strict, "dropped_strict", unstrict)
	}

	for _, msg := range msgs {
		switch msg.Role {
		case "system", "developer":
			if t := joinText(msg.Parts); t != "" {
				w.add("user", wireBlock{Type: "text", Text: "<system>\n" + t + "\n</system>"})
			}
		case "assistant":
			var blocks []wireBlock
			for _, p := range msg.Parts {
				if p.Type == "text" && p.Text != "" {
					blocks = append(blocks, wireBlock{Type: "text", Text: p.Text})
				}
			}
			for _, tc := range msg.ToolCalls {
				blocks = append(blocks, wireBlock{Type: "tool_use", ID: m.ids.get(tc.ID), Name: m.names.get(tc.Name), Input: toolInput(tc.Arguments)})
			}
			if len(blocks) > 0 {
				w.add("assistant", blocks...)
			}
		case "tool":
			tr := wireBlock{Type: "tool_result", ToolUseID: m.ids.get(msg.ToolCallID)}
			if blocks := contentBlocks(msg.Parts); slices.ContainsFunc(blocks, func(b wireBlock) bool { return b.Type == "image" }) {
				tr.Content = blocks
			} else if t := joinText(msg.Parts); t != "" {
				tr.Content = t
			}
			w.addToolResult(tr)
		default: // user
			blocks := contentBlocks(msg.Parts)
			if len(blocks) == 0 {
				blocks = []wireBlock{{Type: "text", Text: "."}}
			}
			w.add("user", blocks...)
		}
	}
	// The API rejects a trailing assistant turn (no prefill on 5.x models).
	if n := len(w.Messages); n == 0 {
		w.add("user", wireBlock{Type: "text", Text: "."})
	} else if last := w.Messages[n-1]; last.Role == "assistant" {
		var blocks []wireBlock
		prefill := false
		for _, b := range last.Content {
			switch b.Type {
			case "tool_use":
				blocks = append(blocks, wireBlock{Type: "tool_result", ToolUseID: b.ID, Content: "(no result)"})
			case "text":
				prefill = true
			}
		}
		w.add("user", append(blocks, wireBlock{Type: "text", Text: "Continue."})...)
		if prefill {
			addDropped(req, "assistant_prefill")
		}
	}

	// History with tool_use blocks needs tools declared, even when the client
	// dropped them for a final turn; declare stubs the model may not call.
	stubbed := false
	if len(w.Tools) == 0 {
		for _, msg := range w.Messages {
			for _, b := range msg.Content {
				if b.Type == "tool_use" && !slices.ContainsFunc(w.Tools, func(t wireTool) bool { return t.Name == b.Name }) {
					w.Tools = append(w.Tools, wireTool{Name: b.Name, InputSchema: defaultParams})
					stubbed = true
				}
			}
		}
	}

	if ws := req.WebSearch; ws != nil {
		wt := wireTool{Type: webSearchType, Name: webSearchName, MaxUses: ws.MaxUses,
			AllowedDomains: ws.AllowedDomains, BlockedDomains: ws.BlockedDomains}
		if ws.UserLocation != nil {
			wt.UserLocation = &webSearchLocation{Type: "approximate", UserLocation: *ws.UserLocation}
		}
		w.Tools = append(w.Tools, wt)
		if ws.ContextSize != "" {
			addDropped(req, "search_context_size")
		}
	}

	if stubbed && req.WebSearch == nil {
		w.ToolChoice = &wireToolChoice{Type: "none"}
	} else if len(w.Tools) > 0 {
		noPar := req.ParallelToolCalls != nil && !*req.ParallelToolCalls
		tc := &wireToolChoice{Type: "auto", DisableParallelToolUse: noPar}
		switch choice := req.ToolChoice; {
		case choice == "none":
			tc = &wireToolChoice{Type: "none"}
		case choice == "required" || strings.HasPrefix(choice, "function:"):
			name := ""
			if fn, ok := strings.CutPrefix(choice, "function:"); ok {
				name = m.names.get(fn)
			}
			switch {
			case !acceptsForcedChoice(model) && name != "":
				system = append(system, "You must call the `"+name+"` tool.")
			case !acceptsForcedChoice(model):
				system = append(system, anyToolPrompt)
			case name != "":
				tc = &wireToolChoice{Type: "tool", Name: name, DisableParallelToolUse: noPar}
			default:
				tc = &wireToolChoice{Type: "any", DisableParallelToolUse: noPar}
			}
		}
		w.ToolChoice = tc
	}

	if rf := req.ResponseFormat; rf != nil {
		switch {
		case rf.Type == "json_schema" && len(bytes.TrimSpace(rf.Schema)) > 0:
			s, err := sanitizeSchema(rf.Schema)
			switch {
			case errors.Is(err, errRecursiveSchema):
				// Constrained decoding can't take it; ask for the shape in words.
				system = append(system, jsonObjectPrompt+" It must match this JSON Schema:\n"+string(rf.Schema))
			case err != nil:
				return nil, nil, &core.UpstreamError{Kind: core.ErrClient, Status: 400, Type: "invalid_request_error",
					Code: "invalid_response_format", Param: "response_format", Message: "response_format.json_schema.schema is not valid JSON: " + err.Error()}
			default:
				w.config().Format = &outputFormat{Type: "json_schema", Schema: s}
			}
		case rf.Type == "json_schema" || rf.Type == "json_object":
			system = append(system, jsonObjectPrompt)
		}
	}

	switch e := req.ReasoningEffort; e {
	case "none", "minimal":
		w.config().Effort = "low"
	case "low", "medium", "high", "xhigh", "max":
		w.config().Effort = e
	}

	for _, s := range req.Stop {
		if strings.TrimSpace(s) != "" && len(w.StopSequences) < maxStopSequences {
			w.StopSequences = append(w.StopSequences, s)
		}
	}
	if req.User != "" {
		h := sha256.Sum256([]byte(req.User))
		w.Metadata = &wireMetadata{UserID: hex.EncodeToString(h[:])}
	}
	w.System = strings.Join(system, "\n\n")
	if clientSystem > 0 {
		w.SystemBlocks = append(w.SystemBlocks, systemBlock{Type: "text", Text: strings.Join(system[:clientSystem], "\n\n"), CacheControl: autoCache})
	}
	if extra := strings.Join(system[clientSystem:], "\n\n"); extra != "" {
		if clientSystem > 0 {
			extra = "\n\n" + extra
		}
		w.SystemBlocks = append(w.SystemBlocks, systemBlock{Type: "text", Text: extra})
	}
	return w, m, nil
}

func (w *wireRequest) config() *outputConfig {
	if w.OutputConfig == nil {
		w.OutputConfig = &outputConfig{}
	}
	return w.OutputConfig
}

// add appends blocks, merging into the previous message when the role repeats.
func (w *wireRequest) add(role string, blocks ...wireBlock) {
	if n := len(w.Messages); n > 0 && w.Messages[n-1].Role == role {
		w.Messages[n-1].Content = append(w.Messages[n-1].Content, blocks...)
		return
	}
	w.Messages = append(w.Messages, wireMessage{Role: role, Content: blocks})
}

// addToolResult puts the result after any earlier tool_results but before the
// other blocks of the user turn, since the API wants tool_results first.
func (w *wireRequest) addToolResult(b wireBlock) {
	n := len(w.Messages)
	if n == 0 || w.Messages[n-1].Role != "user" {
		w.add("user", b)
		return
	}
	c := w.Messages[n-1].Content
	i := 0
	for i < len(c) && c[i].Type == "tool_result" {
		i++
	}
	w.Messages[n-1].Content = slices.Insert(c, i, b)
}

func contentBlocks(parts []core.Part) []wireBlock {
	var out []wireBlock
	for _, p := range parts {
		switch {
		case p.Type == "image" && p.Image != nil:
			out = append(out, wireBlock{Type: "image", Source: &imageSource{Type: "base64", MediaType: p.Image.MediaType,
				Data: base64.StdEncoding.EncodeToString(p.Image.Data)}})
		case p.Type == "text" && p.Text != "":
			out = append(out, wireBlock{Type: "text", Text: p.Text})
		}
	}
	return out
}

func joinText(parts []core.Part) string {
	var texts []string
	for _, p := range parts {
		if p.Type == "text" && p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// toolInput turns client-sent arguments into a JSON object; anything else is {}.
func toolInput(args string) json.RawMessage {
	b := bytes.TrimSpace([]byte(args))
	if len(b) == 0 || b[0] != '{' || !json.Valid(b) {
		return json.RawMessage(`{}`)
	}
	var buf bytes.Buffer
	if json.Compact(&buf, b) != nil {
		return json.RawMessage(`{}`)
	}
	return buf.Bytes()
}

func isSystem(role string) bool { return role == "system" || role == "developer" }

func acceptsForcedChoice(model string) bool {
	return !slices.ContainsFunc(noForcedChoice, func(p string) bool { return strings.HasPrefix(model, p) })
}

func maxTokens(model string, n int) int {
	if n <= 0 {
		switch {
		case strings.Contains(model, "opus"), strings.Contains(model, "sonnet"):
			n = 32000
		case strings.Contains(model, "haiku"):
			n = 16000
		default:
			n = 8192
		}
	}
	return min(n, maxTokensCap)
}

// addDropped is idempotent because the router may Open the same request again on failover.
func addDropped(req *core.Request, name string) {
	if !slices.Contains(req.Dropped, name) {
		req.Dropped = append(req.Dropped, name)
	}
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
