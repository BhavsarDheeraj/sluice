package testupstream

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"
)

type oaiItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

type oaiRequest struct {
	Model  string          `json:"model"`
	Stream bool            `json:"stream"`
	Input  json.RawMessage `json:"input"`
	Tools  []struct {
		Type       string          `json:"type"`
		Name       string          `json:"name"`
		Parameters json.RawMessage `json:"parameters"`
	} `json:"tools"`
	ToolChoice json.RawMessage `json:"tool_choice"`
	Text       *struct {
		Format *struct {
			Type   string          `json:"type"`
			Schema json.RawMessage `json:"schema"`
		} `json:"format"`
	} `json:"text"`
	Reasoning *struct {
		Effort string `json:"effort"`
	} `json:"reasoning"`
}

func (r *oaiRequest) items() []oaiItem {
	var s string
	if json.Unmarshal(r.Input, &s) == nil {
		return []oaiItem{{Type: "message", Role: "user", Content: r.Input}}
	}
	var items []oaiItem
	_ = json.Unmarshal(r.Input, &items)
	for i := range items {
		if items[i].Type == "" && items[i].Role != "" {
			items[i].Type = "message"
		}
	}
	return items
}

// partsText joins the text of string-or-parts content.
func partsText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &parts)
	var out []string
	for _, p := range parts {
		if p.Text != "" {
			out = append(out, p.Text)
		}
	}
	return strings.Join(out, "\n")
}

var (
	oaiUnsupported = []string{"stop", "max_tokens", "max_completion_tokens", "messages", "n", "response_format", "reasoning_effort", "functions"}
	noEffortNone   = []string{"gpt-6.2-", "gpt-6-astra", "gpt-6.1-sol"}
)

type oaiErr struct {
	status                int
	typ, code, param, msg string
}

func validateOpenAI(req *oaiRequest, body map[string]any) *oaiErr {
	switch {
	case req.Model == "":
		return &oaiErr{400, "invalid_request_error", "missing_required_parameter", "model", "Missing required parameter: 'model'."}
	case len(req.Input) == 0 || string(req.Input) == "null":
		return &oaiErr{400, "invalid_request_error", "missing_required_parameter", "input", "Missing required parameter: 'input'."}
	}
	if k := hasAny(body, oaiUnsupported...); k != "" {
		return &oaiErr{400, "invalid_request_error", "unsupported_parameter", k, fmt.Sprintf("Unsupported parameter: '%s'.", k)}
	}
	if req.Reasoning != nil && req.Reasoning.Effort == "none" {
		for _, p := range noEffortNone {
			if strings.HasPrefix(req.Model, p) {
				return &oaiErr{400, "invalid_request_error", "unsupported_value", "reasoning.effort",
					"Unsupported value: 'reasoning.effort' does not support 'none' with this model. Supported values are: 'low', 'medium', 'high', 'xhigh', and 'max'."}
			}
		}
	}
	calls := map[string]bool{}
	for _, it := range req.items() {
		switch it.Type {
		case "function_call":
			calls[it.CallID] = true
		case "function_call_output":
			if !calls[it.CallID] {
				return &oaiErr{400, "invalid_request_error", "", "input",
					fmt.Sprintf("No tool call found for function call output with call_id %s.", it.CallID)}
			}
		}
	}
	return nil
}

func openaiTurn(req *oaiRequest, rawLen int) turn {
	t := turn{rawLen: rawLen}
	for _, tl := range req.Tools {
		switch tl.Type {
		case "function":
			t.tools = append(t.tools, toolDef{tl.Name, tl.Parameters})
		case "web_search":
			t.search = true
		}
	}
	var choice string
	var named struct{ Type, Name string }
	if json.Unmarshal(req.ToolChoice, &choice) == nil {
		t.choice = choice
	} else if json.Unmarshal(req.ToolChoice, &named) == nil && named.Type == "function" {
		t.choice = "tool:" + named.Name
	}
	if req.Text != nil && req.Text.Format != nil {
		switch req.Text.Format.Type {
		case "json_schema":
			t.schema = req.Text.Format.Schema
		case "json_object":
			t.jsonObject = true
		}
	}
	items := req.items()
	first := true
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if it.Type == "reasoning" || (it.Type == "message" && (it.Role == "developer" || it.Role == "system")) {
			continue
		}
		if first {
			t.lastIsUser = it.Type == "message" && it.Role == "user"
			first = false
		}
		if it.Type == "function_call_output" {
			t.lastText = partsText(it.Output)
			break
		}
		if it.Type == "message" && it.Role == "user" {
			t.lastText = partsText(it.Content)
			break
		}
	}
	return t
}

func (s *Server) openaiHeaders(extra map[string]string) map[string]string {
	h := map[string]string{
		"x-request-id":                   s.id("req_", 32, false),
		"openai-processing-ms":           "42",
		"openai-version":                 "2020-10-01",
		"x-ratelimit-limit-requests":     "5000",
		"x-ratelimit-remaining-requests": "4999",
		"x-ratelimit-reset-requests":     "12ms",
		"x-ratelimit-limit-tokens":       "1000000",
		"x-ratelimit-remaining-tokens":   "999000",
		"x-ratelimit-reset-tokens":       "6m0s",
	}
	for k, v := range extra {
		h[strings.ToLower(k)] = v
	}
	return h
}

// openaiPrelude records the request and checks auth and JSON; done=true
// means an error response was already written.
func (s *Server) openaiPrelude(w http.ResponseWriter, r *http.Request) (raw []byte, body map[string]any, validate bool, done bool) {
	raw, body, validate = s.record(OpenAI, r)
	fail := func(e oaiErr) {
		writeJSON(w, e.status, s.openaiHeaders(nil), oaiErrorBody(e))
		done = true
	}
	switch {
	case validate && !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer "):
		fail(oaiErr{401, "invalid_request_error", "", "", "You didn't provide an API key. You need to provide your API key in an Authorization header using Bearer auth (i.e. Authorization: Bearer YOUR_KEY)."})
	case body == nil:
		fail(oaiErr{400, "invalid_request_error", "", "", "We could not parse the JSON body of your request."})
	}
	return
}

func oaiErrorBody(e oaiErr) string {
	var code, param any
	if e.code != "" {
		code = e.code
	}
	if e.param != "" {
		param = e.param
	}
	return string(mustJSON(obj{"error", obj{"message", e.msg, "type", e.typ, "param", param, "code", code}}))
}

// scriptPrelude applies the delay and error parts of sc; false = handled.
func (s *Server) scriptPrelude(w http.ResponseWriter, r *http.Request, sc Script) bool {
	if !wait(r.Context(), sc.DelayFirstByte) {
		return false
	}
	if e := sc.Error; e != nil {
		b := e.Body
		if b == "" {
			b = defaultErrorBody(OpenAI, e.Status)
		}
		h := s.openaiHeaders(sc.Headers)
		for k, v := range e.Headers {
			h[strings.ToLower(k)] = v
		}
		writeJSON(w, e.Status, h, b)
		return false
	}
	return true
}

func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	raw, body, validate, done := s.openaiPrelude(w, r)
	if done {
		return
	}
	var req oaiRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeJSON(w, 400, s.openaiHeaders(nil), oaiErrorBody(oaiErr{400, "invalid_request_error", "", "", err.Error()}))
		return
	}
	if validate {
		if e := validateOpenAI(&req, body); e != nil {
			writeJSON(w, e.status, s.openaiHeaders(nil), oaiErrorBody(*e))
			return
		}
	}
	sc, _ := s.next(OpenAI)
	if !s.scriptPrelude(w, r, sc) {
		return
	}
	rp := s.buildReply(sc, openaiTurn(&req, len(raw)), "call_")
	rs := &respState{s: s, body: body, rp: rp, id: s.id("resp_", 48, false), created: time.Now().Unix(), model: req.Model}
	if !req.Stream {
		if rp.midStream != "" {
			writeJSON(w, 500, s.openaiHeaders(sc.Headers), defaultErrorBody(OpenAI, 500))
			return
		}
		rs.buildItems()
		f, _ := rs.final()
		writeJSON(w, 200, s.openaiHeaders(sc.Headers), string(mustJSON(f)))
		return
	}
	rs.stream(startSSE(w, r, s.openaiHeaders(sc.Headers)))
}

// respState renders one Responses API reply.
type respState struct {
	s       *Server
	body    map[string]any
	rp      reply
	id      string
	created int64
	model   string
	seq     int
	output  []any // finished items
	items   []respItem
}

type respItem struct {
	id   string
	kind string // web_search_call | reasoning | message | refusal | function_call
	tc   ToolCall
}

func (rs *respState) buildItems() {
	rp := rs.rp
	for i := 0; i < rp.searches; i++ {
		rs.items = append(rs.items, respItem{id: rs.s.id("ws_", 48, false), kind: "web_search_call"})
	}
	if rp.thinking != "" {
		rs.items = append(rs.items, respItem{id: rs.s.id("rs_", 48, false), kind: "reasoning"})
	}
	if len(rp.text) > 0 {
		rs.items = append(rs.items, respItem{id: rs.s.id("msg_", 48, false), kind: "message"})
	}
	if rp.refusal != "" {
		rs.items = append(rs.items, respItem{id: rs.s.id("msg_", 48, false), kind: "refusal"})
	}
	for _, tc := range rp.tools {
		rs.items = append(rs.items, respItem{id: rs.s.id("fc_", 48, false), kind: "function_call", tc: tc})
	}
	for _, it := range rs.items {
		rs.output = append(rs.output, rs.doneItem(it))
	}
}

func (rs *respState) doneItem(it respItem) obj {
	switch it.kind {
	case "web_search_call":
		return obj{"id", it.id, "type", "web_search_call", "status", "completed", "action", obj{"type", "search", "query", "search"}}
	case "reasoning":
		return obj{"id", it.id, "type", "reasoning", "summary", []any{obj{"type", "summary_text", "text", rs.rp.thinking}}}
	case "message":
		return msgItem(it.id, "completed", textPart(strings.Join(rs.rp.text, "")))
	case "refusal":
		return msgItem(it.id, "completed", obj{"type", "refusal", "refusal", rs.rp.refusal})
	}
	return fcItem(it, "completed", it.tc.Arguments)
}

func msgItem(id, status string, parts ...any) obj {
	if parts == nil {
		parts = []any{}
	}
	return obj{"id", id, "type", "message", "status", status, "content", parts, "role", "assistant"}
}

func textPart(text string) obj {
	return obj{"type", "output_text", "annotations", []any{}, "logprobs", []any{}, "text", text}
}

func fcItem(it respItem, status, args string) obj {
	return obj{"id", it.id, "type", "function_call", "status", status, "arguments", args, "call_id", it.tc.ID, "name", it.tc.Name}
}

func (rs *respState) echo(key string, def any) any {
	if v, ok := rs.body[key]; ok && v != nil {
		return v
	}
	return def
}

func (rs *respState) response(status string, output []any, usage, incomplete, errObj any) obj {
	if output == nil {
		output = []any{}
	}
	return obj{
		"id", rs.id, "object", "response", "created_at", rs.created, "status", status, "background", false,
		"error", errObj, "incomplete_details", incomplete,
		"instructions", rs.echo("instructions", nil), "max_output_tokens", rs.echo("max_output_tokens", nil),
		"max_tool_calls", nil, "model", rs.model, "output", output,
		"parallel_tool_calls", rs.echo("parallel_tool_calls", true), "previous_response_id", nil,
		"prompt_cache_key", nil, "reasoning", rs.echo("reasoning", obj{"effort", "medium", "summary", nil}),
		"safety_identifier", rs.echo("safety_identifier", nil), "service_tier", "default", "store", false,
		"temperature", 1.0, "text", rs.echo("text", obj{"format", obj{"type", "text"}, "verbosity", "medium"}),
		"tool_choice", rs.echo("tool_choice", "auto"), "tools", rs.echo("tools", []any{}),
		"top_logprobs", 0, "top_p", 1.0, "truncation", "disabled", "usage", usage, "user", nil, "metadata", obj{},
	}
}

func (rs *respState) usage() obj {
	u := rs.rp.usage
	det := obj{"cached_tokens", u.CacheReadTokens}
	if u.CacheWriteTokens > 0 {
		det = append(det, "cache_write_tokens", u.CacheWriteTokens)
	}
	return obj{"input_tokens", u.InputTokens, "input_tokens_details", det, "output_tokens", u.OutputTokens,
		"output_tokens_details", obj{"reasoning_tokens", u.ReasoningTokens}, "total_tokens", u.InputTokens + u.OutputTokens}
}

// final is the terminal Response: completed, or incomplete for length/content_filter.
func (rs *respState) final() (obj, string) {
	switch rs.rp.stop {
	case "length", "max_tokens", "max_output_tokens":
		return rs.response("incomplete", rs.output, rs.usage(), obj{"reason", "max_output_tokens"}, nil), "incomplete"
	case "content_filter", "refusal":
		return rs.response("incomplete", rs.output, rs.usage(), obj{"reason", "content_filter"}, nil), "incomplete"
	}
	return rs.response("completed", rs.output, rs.usage(), nil, nil), "completed"
}

func (rs *respState) stream(e *sse) {
	ev := func(typ string, fields ...any) {
		e.send(typ, append(obj{"type", typ, "sequence_number", rs.seq}, fields...))
		rs.seq++
	}
	ev("response.created", "response", rs.response("in_progress", nil, nil, nil, nil))
	ev("response.in_progress", "response", rs.response("in_progress", nil, nil, nil, nil))

	rs.buildItems()
	finished := rs.output
	rs.output = nil
	deltas := 0
	gap := func() bool {
		deltas++
		return deltas == 1 || wait(e.ctx, rs.rp.chunkGap)
	}
	obf := func(d string) string { return strings.Repeat("x", 1+(16-len(d)%16)%16) }

	for oi, it := range rs.items {
		loc := []any{"item_id", it.id, "output_index", oi}
		switch it.kind {
		case "web_search_call":
			ev("response.output_item.added", "output_index", oi, "item", obj{"id", it.id, "type", "web_search_call", "status", "in_progress"})
			ev("response.web_search_call.in_progress", loc...)
			ev("response.web_search_call.searching", loc...)
			ev("response.web_search_call.completed", loc...)
		case "reasoning":
			ev("response.output_item.added", "output_index", oi, "item", obj{"id", it.id, "type", "reasoning", "summary", []any{}})
			sl := cat(loc, "summary_index", 0)
			ev("response.reasoning_summary_part.added", cat(sl, "part", obj{"type", "summary_text", "text", ""})...)
			if !gap() {
				return
			}
			ev("response.reasoning_summary_text.delta", cat(sl, "delta", rs.rp.thinking, "obfuscation", obf(rs.rp.thinking))...)
			ev("response.reasoning_summary_text.done", cat(sl, "text", rs.rp.thinking)...)
			ev("response.reasoning_summary_part.done", cat(sl, "part", obj{"type", "summary_text", "text", rs.rp.thinking})...)
		case "message", "refusal":
			ev("response.output_item.added", "output_index", oi, "item", msgItem(it.id, "in_progress"))
			cl := cat(loc, "content_index", 0)
			if it.kind == "message" {
				ev("response.content_part.added", cat(cl, "part", textPart(""))...)
				for _, c := range rs.rp.text {
					if !gap() {
						return
					}
					ev("response.output_text.delta", cat(cl, "delta", c, "logprobs", []any{}, "obfuscation", obf(c))...)
				}
				full := strings.Join(rs.rp.text, "")
				ev("response.output_text.done", cat(cl, "text", full, "logprobs", []any{})...)
				ev("response.content_part.done", cat(cl, "part", textPart(full))...)
			} else {
				ev("response.content_part.added", cat(cl, "part", obj{"type", "refusal", "refusal", ""})...)
				if !gap() {
					return
				}
				ev("response.refusal.delta", cat(cl, "delta", rs.rp.refusal)...)
				ev("response.refusal.done", cat(cl, "refusal", rs.rp.refusal)...)
				ev("response.content_part.done", cat(cl, "part", obj{"type", "refusal", "refusal", rs.rp.refusal})...)
			}
		case "function_call":
			ev("response.output_item.added", "output_index", oi, "item", fcItem(it, "in_progress", ""))
			for _, c := range it.tc.Chunks {
				if !gap() {
					return
				}
				ev("response.function_call_arguments.delta", cat(loc, "delta", c, "obfuscation", obf(c))...)
			}
			ev("response.function_call_arguments.done", cat(loc, "name", it.tc.Name, "arguments", it.tc.Arguments)...)
		}
		ev("response.output_item.done", "output_index", oi, "item", finished[oi])
		rs.output = append(rs.output, finished[oi])
	}

	const msg = "The server had an error while processing your request. Sorry about that!"
	switch rs.rp.midStream {
	case MidStreamDrop:
		drop()
	case MidStreamErr:
		ev("error", "code", "server_error", "message", msg, "param", nil)
		return
	case MidStreamFailed:
		ev("response.failed", "response", rs.response("failed", rs.output, nil, nil, obj{"code", "server_error", "message", msg}))
		return
	}
	f, status := rs.final()
	ev("response."+status, "response", f)
}

// cat returns a fresh slice a+b, so shared prefixes never alias.
func cat(a []any, b ...any) []any { return append(append(make([]any, 0, len(a)+len(b)), a...), b...) }

// ---------- embeddings ----------

func (s *Server) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	raw, _, validate, done := s.openaiPrelude(w, r)
	if done {
		return
	}
	var req struct {
		Model          string          `json:"model"`
		Input          json.RawMessage `json:"input"`
		Dimensions     int             `json:"dimensions"`
		EncodingFormat string          `json:"encoding_format"`
	}
	_ = json.Unmarshal(raw, &req)
	inputs, ntok, ok := embedInputs(req.Input)
	if validate {
		var e *oaiErr
		switch {
		case req.Model == "":
			e = &oaiErr{400, "invalid_request_error", "missing_required_parameter", "model", "Missing required parameter: 'model'."}
		case !ok:
			e = &oaiErr{400, "invalid_request_error", "", "input", "'input' must be a string, an array of strings, or an array of token arrays."}
		case req.EncodingFormat != "" && req.EncodingFormat != "float" && req.EncodingFormat != "base64":
			e = &oaiErr{400, "invalid_request_error", "", "encoding_format", "Invalid value for 'encoding_format'."}
		}
		if e != nil {
			writeJSON(w, e.status, s.openaiHeaders(nil), oaiErrorBody(*e))
			return
		}
	}
	sc, _ := s.next(OpenAI)
	if !s.scriptPrelude(w, r, sc) {
		return
	}
	dims := req.Dimensions
	if dims <= 0 {
		dims = 1536
		if req.Model == "text-embedding-3-large" {
			dims = 3072
		}
	}
	if sc.Usage != nil {
		ntok = sc.Usage.InputTokens
	}
	data := make([]any, len(inputs))
	for i, in := range inputs {
		vec := embedVector(req.Model, in, dims)
		var emb any = vec
		if req.EncodingFormat == "base64" {
			b := make([]byte, 4*len(vec))
			for j, f := range vec {
				binary.LittleEndian.PutUint32(b[4*j:], math.Float32bits(f))
			}
			emb = base64.StdEncoding.EncodeToString(b)
		}
		data[i] = obj{"object", "embedding", "index", i, "embedding", emb}
	}
	out := obj{"object", "list", "data", data, "model", req.Model, "usage", obj{"prompt_tokens", ntok, "total_tokens", ntok}}
	writeJSON(w, 200, s.openaiHeaders(sc.Headers), string(mustJSON(out)))
}

// embedInputs normalizes string | []string | []int | [][]int.
func embedInputs(raw json.RawMessage) (keys []string, ntok int, ok bool) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []string{s}, max(1, tokens(s)), true
	}
	var ss []string
	if json.Unmarshal(raw, &ss) == nil && len(ss) > 0 {
		for _, x := range ss {
			ntok += max(1, tokens(x))
		}
		return ss, ntok, true
	}
	var toks []int
	if json.Unmarshal(raw, &toks) == nil && len(toks) > 0 {
		return []string{fmt.Sprint(toks)}, len(toks), true
	}
	var batches [][]int
	if json.Unmarshal(raw, &batches) == nil && len(batches) > 0 {
		for _, b := range batches {
			keys = append(keys, fmt.Sprint(b))
			ntok += len(b)
		}
		return keys, ntok, true
	}
	return nil, 0, false
}

// embedVector is a deterministic unit vector for (model, input).
func embedVector(model, input string, dims int) []float32 {
	h := fnv.New64a()
	h.Write([]byte(model + "\x00" + input))
	seed := h.Sum64()
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	v := make([]float64, dims)
	var norm float64
	for i := range v {
		v[i] = rng.Float64()*2 - 1
		norm += v[i] * v[i]
	}
	norm = math.Sqrt(norm)
	out := make([]float32, dims)
	for i := range v {
		out[i] = float32(v[i] / norm)
	}
	return out
}
