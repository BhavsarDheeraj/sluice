package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

// sink turns adapter events into a client response. start is called once
// the upstream stream is open; event for every event; end at io.EOF; fail
// for an error after start (stream sinks write it in-band, others return
// false so the caller writes an HTTP error).
type sink interface {
	start() error
	event(core.Event) error
	end(finish string, usage *core.Usage) error
	fail(*core.GatewayError) bool
	ping() error
	streaming() bool
}

// sse writes server-sent events with a flush after each one.
type sse struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func newSSE(w http.ResponseWriter, extra http.Header) *sse {
	h := w.Header()
	for k, v := range extra {
		h[k] = v
	}
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	h.Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	return &sse{w: w, rc: http.NewResponseController(w)}
}

func (s *sse) write(event string, v any) error {
	var b strings.Builder
	if event != "" {
		b.WriteString("event: " + event + "\n")
	}
	switch d := v.(type) {
	case string:
		b.WriteString("data: " + d + "\n\n")
	default:
		j, err := json.Marshal(v)
		if err != nil {
			return err
		}
		b.WriteString("data: ")
		b.Write(j)
		b.WriteString("\n\n")
	}
	return s.raw(b.String())
}

func (s *sse) raw(text string) error {
	if _, err := s.w.Write([]byte(text)); err != nil {
		return err
	}
	return s.rc.Flush()
}

func (s *sse) ping() error { return s.raw(": ping\n\n") }

func errorBody(e *core.GatewayError) map[string]any {
	var param any
	if e.Param != "" {
		param = e.Param
	}
	var code any
	if e.Code != "" {
		code = e.Code
	}
	return map[string]any{"error": map[string]any{"message": e.Message, "type": e.Type, "param": param, "code": code}}
}

// ---------- Chat Completions ----------

type chatUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	TotalTokens         int `json:"total_tokens"`
	PromptTokensDetails struct {
		CachedTokens     int `json:"cached_tokens"`
		CacheWriteTokens int `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func toChatUsage(u *core.Usage) *chatUsage {
	if u == nil {
		u = &core.Usage{}
	}
	c := &chatUsage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens, TotalTokens: u.Total()}
	c.PromptTokensDetails.CachedTokens = u.CachedTokens
	c.PromptTokensDetails.CacheWriteTokens = u.CacheWriteTokens
	c.CompletionTokensDetails.ReasoningTokens = u.ReasoningTokens
	return c
}

type chatHead struct {
	ID                string `json:"id"`
	Object            string `json:"object"`
	Created           int64  `json:"created"`
	Model             string `json:"model"`
	SystemFingerprint string `json:"system_fingerprint"`
}

type chunkChoice struct {
	Index        int     `json:"index"`
	Delta        any     `json:"delta"`
	Logprobs     *int    `json:"logprobs"`
	FinishReason *string `json:"finish_reason"`
}

type chatChunk struct {
	chatHead
	Choices []chunkChoice   `json:"choices"`
	Usage   json.RawMessage `json:"usage,omitempty"`
}

type deltaRole struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type deltaContent struct {
	Content string `json:"content"`
}

type deltaRefusal struct {
	Refusal string `json:"refusal"`
}

type toolDeltaFn struct {
	Name      string  `json:"name,omitempty"`
	Arguments *string `json:"arguments,omitempty"`
}

type toolDelta struct {
	Index    int         `json:"index"`
	ID       string      `json:"id,omitempty"`
	Type     string      `json:"type,omitempty"`
	Function toolDeltaFn `json:"function"`
}

type deltaTools struct {
	ToolCalls []toolDelta `json:"tool_calls"`
}

// chatAcc collects a chat answer from events.
type chatAcc struct {
	text    strings.Builder
	refusal strings.Builder
	calls   []core.ToolCall
	index   map[int]int // adapter tool index -> calls position
}

func (a *chatAcc) add(ev core.Event) {
	switch ev.Type {
	case core.EvText:
		a.text.WriteString(ev.Text)
	case core.EvRefusal:
		a.refusal.WriteString(ev.Text)
	case core.EvToolStart:
		if a.index == nil {
			a.index = map[int]int{}
		}
		a.index[ev.ToolIndex] = len(a.calls)
		a.calls = append(a.calls, core.ToolCall{ID: ev.ToolID, Name: ev.ToolName})
	case core.EvToolArgs:
		if i, ok := a.index[ev.ToolIndex]; ok {
			a.calls[i].Arguments += ev.Text
		}
	}
}

type chatSink struct {
	head         chatHead
	stream       bool
	includeUsage bool
	headers      http.Header
	w            http.ResponseWriter
	out          *sse
	acc          chatAcc
}

func (c *chatSink) streaming() bool { return c.stream }

func (c *chatSink) chunk(delta any, finish *string) error {
	ch := chatChunk{chatHead: c.head, Choices: []chunkChoice{{Delta: delta, FinishReason: finish}}}
	if c.includeUsage {
		ch.Usage = json.RawMessage("null")
	}
	return c.out.write("", ch)
}

func (c *chatSink) start() error {
	if !c.stream {
		return nil
	}
	c.out = newSSE(c.w, c.headers)
	return c.chunk(deltaRole{Role: "assistant"}, nil)
}

func (c *chatSink) ping() error { return c.out.ping() }

func (c *chatSink) event(ev core.Event) error {
	c.acc.add(ev)
	if !c.stream {
		return nil
	}
	switch ev.Type {
	case core.EvText:
		if ev.Text == "" {
			return nil
		}
		return c.chunk(deltaContent{Content: ev.Text}, nil)
	case core.EvRefusal:
		if ev.Text == "" {
			return nil
		}
		return c.chunk(deltaRefusal{Refusal: ev.Text}, nil)
	case core.EvToolStart:
		empty := ""
		return c.chunk(deltaTools{[]toolDelta{{Index: c.acc.index[ev.ToolIndex], ID: ev.ToolID, Type: "function",
			Function: toolDeltaFn{Name: ev.ToolName, Arguments: &empty}}}}, nil)
	case core.EvToolArgs:
		i, ok := c.acc.index[ev.ToolIndex]
		if !ok || ev.Text == "" {
			return nil
		}
		frag := ev.Text
		return c.chunk(deltaTools{[]toolDelta{{Index: i, Function: toolDeltaFn{Arguments: &frag}}}}, nil)
	}
	return nil
}

type chatMessageOut struct {
	Role        string         `json:"role"`
	Content     *string        `json:"content"`
	Refusal     *string        `json:"refusal"`
	ToolCalls   []chatToolCall `json:"tool_calls,omitempty"`
	Annotations []any          `json:"annotations"`
}

type chatChoice struct {
	Index        int            `json:"index"`
	Message      chatMessageOut `json:"message"`
	Logprobs     *int           `json:"logprobs"`
	FinishReason string         `json:"finish_reason"`
}

type chatCompletion struct {
	chatHead
	Choices []chatChoice `json:"choices"`
	Usage   *chatUsage   `json:"usage"`
}

func (c *chatSink) end(finish string, usage *core.Usage) error {
	if c.stream {
		if err := c.chunk(struct{}{}, &finish); err != nil {
			return err
		}
		if c.includeUsage {
			u, _ := json.Marshal(toChatUsage(usage))
			if err := c.out.write("", chatChunk{chatHead: c.head, Choices: []chunkChoice{}, Usage: u}); err != nil {
				return err
			}
		}
		return c.out.raw("data: [DONE]\n\n")
	}
	msg := chatMessageOut{Role: "assistant", Annotations: []any{}}
	refusal := c.acc.refusal.String()
	if text := c.acc.text.String(); text != "" || (len(c.acc.calls) == 0 && refusal == "") {
		msg.Content = &text
	}
	if refusal != "" {
		msg.Refusal = &refusal
	}
	for _, tc := range c.acc.calls {
		msg.ToolCalls = append(msg.ToolCalls, chatToolCall{ID: tc.ID, Type: "function", Function: chatFunction{Name: tc.Name, Arguments: tc.Arguments}})
	}
	head := c.head
	head.Object = "chat.completion"
	writeJSON(c.w, http.StatusOK, c.headers, chatCompletion{chatHead: head,
		Choices: []chatChoice{{Message: msg, FinishReason: finish}}, Usage: toChatUsage(usage)})
	return nil
}

func (c *chatSink) fail(e *core.GatewayError) bool {
	if c.out == nil {
		return false
	}
	_ = c.out.write("", errorBody(e))
	return true
}

// ---------- Responses ----------

// respSink builds Response output items; when streaming it also emits the
// OpenAI event sequence. Each item gets its own output_index.
type respSink struct {
	id      string
	created int64
	model   string
	meta    *respMeta
	stream  bool
	headers http.Header
	w       http.ResponseWriter
	out     *sse
	seq     int
	nextID  func(prefix string) string

	items   []outItem
	texts   []strings.Builder // per item: message text (or refusal) or call arguments
	refusal []bool            // per item: a message whose content part is a refusal
	cur     int               // index of the open item, -1 when none
	toolPos map[int]int       // adapter tool index -> item index
}

func (r *respSink) streaming() bool { return r.stream }

func (r *respSink) send(typ string, fields map[string]any) error {
	if r.out == nil {
		return nil
	}
	fields["type"] = typ
	fields["sequence_number"] = r.seq
	r.seq++
	return r.out.write(typ, fields)
}

func (r *respSink) start() error {
	r.cur = -1
	if !r.stream {
		return nil
	}
	r.out = newSSE(r.w, r.headers)
	obj := r.meta.object(r.id, r.created, r.model, "in_progress", nil, nil)
	if err := r.send("response.created", map[string]any{"response": obj}); err != nil {
		return err
	}
	return r.send("response.in_progress", map[string]any{"response": obj})
}

func (r *respSink) ping() error { return r.out.ping() }

func (r *respSink) open(item outItem, refusal bool) error {
	if err := r.closeCur(); err != nil {
		return err
	}
	r.items = append(r.items, item)
	r.texts = append(r.texts, strings.Builder{})
	r.refusal = append(r.refusal, refusal)
	r.cur = len(r.items) - 1
	if err := r.send("response.output_item.added", map[string]any{"output_index": r.cur, "item": item}); err != nil {
		return err
	}
	if item.Type == "message" {
		var part any = outText{Type: "output_text", Text: "", Annotations: []any{}}
		if refusal {
			part = outRefusal{Type: "refusal", Refusal: ""}
		}
		return r.send("response.content_part.added", map[string]any{"item_id": item.ID, "output_index": r.cur, "content_index": 0, "part": part})
	}
	return nil
}

func (r *respSink) closeCur() error {
	if r.cur < 0 {
		return nil
	}
	i, it := r.cur, r.items[r.cur]
	r.cur = -1
	text := r.texts[i].String()
	if it.Type == "message" && r.refusal[i] {
		r.items[i] = refusalItem(it.ID, text)
		part := outRefusal{Type: "refusal", Refusal: text}
		if err := r.send("response.refusal.done", map[string]any{"item_id": it.ID, "output_index": i, "content_index": 0, "refusal": text}); err != nil {
			return err
		}
		if err := r.send("response.content_part.done", map[string]any{"item_id": it.ID, "output_index": i, "content_index": 0, "part": part}); err != nil {
			return err
		}
	} else if it.Type == "message" {
		r.items[i] = messageItem(it.ID, "completed", text, true)
		part := outText{Type: "output_text", Text: text, Annotations: []any{}}
		if err := r.send("response.output_text.done", map[string]any{"item_id": it.ID, "output_index": i, "content_index": 0, "text": text, "logprobs": []any{}}); err != nil {
			return err
		}
		if err := r.send("response.content_part.done", map[string]any{"item_id": it.ID, "output_index": i, "content_index": 0, "part": part}); err != nil {
			return err
		}
	} else {
		if text == "" {
			text = "{}"
		}
		r.items[i] = callItem(it.ID, "completed", it.CallID, it.Name, text)
		if err := r.send("response.function_call_arguments.done", map[string]any{"item_id": it.ID, "output_index": i, "name": it.Name, "arguments": text}); err != nil {
			return err
		}
	}
	return r.send("response.output_item.done", map[string]any{"output_index": i, "item": r.items[i]})
}

func (r *respSink) event(ev core.Event) error {
	switch ev.Type {
	case core.EvText:
		if ev.Text == "" {
			return nil
		}
		if r.cur < 0 || r.items[r.cur].Type != "message" || r.refusal[r.cur] {
			if err := r.open(messageItem(r.nextID("msg_"), "in_progress", "", false), false); err != nil {
				return err
			}
		}
		r.texts[r.cur].WriteString(ev.Text)
		return r.send("response.output_text.delta", map[string]any{"item_id": r.items[r.cur].ID, "output_index": r.cur,
			"content_index": 0, "delta": ev.Text, "logprobs": []any{}})
	case core.EvRefusal:
		if ev.Text == "" {
			return nil
		}
		if r.cur < 0 || !r.refusal[r.cur] {
			if err := r.open(messageItem(r.nextID("msg_"), "in_progress", "", false), true); err != nil {
				return err
			}
		}
		r.texts[r.cur].WriteString(ev.Text)
		return r.send("response.refusal.delta", map[string]any{"item_id": r.items[r.cur].ID, "output_index": r.cur,
			"content_index": 0, "delta": ev.Text})
	case core.EvToolStart:
		if r.toolPos == nil {
			r.toolPos = map[int]int{}
		}
		if err := r.open(callItem(r.nextID("fc_"), "in_progress", ev.ToolID, ev.ToolName, ""), false); err != nil {
			return err
		}
		r.toolPos[ev.ToolIndex] = r.cur
	case core.EvToolArgs:
		i, ok := r.toolPos[ev.ToolIndex]
		if !ok || ev.Text == "" {
			return nil
		}
		r.texts[i].WriteString(ev.Text)
		if i != r.cur {
			return nil // the item was already closed; its done event cannot be revised
		}
		return r.send("response.function_call_arguments.delta", map[string]any{"item_id": r.items[i].ID, "output_index": i, "delta": ev.Text})
	}
	return nil
}

func (r *respSink) end(finish string, usage *core.Usage) error {
	if err := r.closeCur(); err != nil {
		return err
	}
	// Late argument fragments for an already-closed call still belong in the
	// final object.
	for i, it := range r.items {
		if it.Type == "function_call" && r.texts[i].Len() > 0 && *it.Arguments != r.texts[i].String() {
			r.items[i] = callItem(it.ID, it.Status, it.CallID, it.Name, r.texts[i].String())
		}
	}
	status, details := finishStatus(finish)
	obj := r.meta.object(r.id, r.created, r.model, status, r.items, usage)
	obj.IncompleteDetails = details
	if r.stream {
		return r.send("response.completed", map[string]any{"response": obj})
	}
	writeJSON(r.w, http.StatusOK, r.headers, obj)
	return nil
}

func (r *respSink) fail(e *core.GatewayError) bool {
	if r.out == nil {
		return false
	}
	var param any
	if e.Param != "" {
		param = e.Param
	}
	_ = r.send("error", map[string]any{"code": e.Code, "message": e.Message, "param": param})
	obj := r.meta.object(r.id, r.created, r.model, "failed", r.items, nil)
	obj.Error = &respError{Code: e.Code, Message: e.Message}
	_ = r.send("response.failed", map[string]any{"response": obj})
	return true
}
