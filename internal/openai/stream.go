package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

// sseEvent is the union of the Responses stream event fields we read.
type sseEvent struct {
	Type        string          `json:"type"`
	Delta       string          `json:"delta"`
	ItemID      string          `json:"item_id"`
	OutputIndex *int            `json:"output_index"`
	Arguments   string          `json:"arguments"`
	Item        *outputItem     `json:"item"`
	Response    *response       `json:"response"`
	Error       *apiError       `json:"error"` // some `error` events nest the error
	Code        json.RawMessage `json:"code"`  // `error` events carry it top-level
	Message     string          `json:"message"`
	Param       json.RawMessage `json:"param"`
}

type outputItem struct {
	Type      string `json:"type"`
	ID        string `json:"id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type response struct {
	Status            string       `json:"status"`
	Output            []outputItem `json:"output"`
	Error             *apiError    `json:"error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Usage *struct {
		InputTokens        int `json:"input_tokens"`
		OutputTokens       int `json:"output_tokens"`
		InputTokensDetails struct {
			CachedTokens     int `json:"cached_tokens"`
			CacheWriteTokens int `json:"cache_write_tokens"`
		} `json:"input_tokens_details"`
		OutputTokensDetails struct {
			ReasoningTokens int `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	} `json:"usage"`
}

type toolState struct {
	index    int
	argsSent bool
}

type stream struct {
	ctx  context.Context
	body io.ReadCloser
	r    *bufio.Reader
	rl   core.RateLimit
	now  func() time.Time

	queue   []core.Event
	err     error // sticky error returned by Next
	done    bool  // terminal event seen
	content bool  // a content-bearing event has been produced

	byOutput map[int]*toolState
	byItem   map[string]*toolState
	nTools   int
	searches map[string]bool // web_search_call item ids seen
}

func newStream(ctx context.Context, body io.ReadCloser, rl core.RateLimit, now func() time.Time) *stream {
	return &stream{ctx: ctx, body: body, r: bufio.NewReaderSize(body, 64<<10), rl: rl, now: now,
		byOutput: map[int]*toolState{}, byItem: map[string]*toolState{}, searches: map[string]bool{}}
}

func (s *stream) RateLimit() core.RateLimit { return s.rl }
func (s *stream) Close() error              { return s.body.Close() }

// prime reads until the first content-bearing event, buffering what it maps.
func (s *stream) prime() error {
	for !s.content && !s.done {
		if err := s.advance(); err != nil {
			return err
		}
	}
	return nil
}

func (s *stream) Next() (core.Event, error) {
	for len(s.queue) == 0 {
		if s.err != nil {
			return core.Event{}, s.err
		}
		if s.done {
			return core.Event{}, io.EOF
		}
		if err := s.advance(); err != nil {
			s.err = err
			if ce := s.ctx.Err(); ce != nil && s.content {
				s.err = ce // client went away mid-stream
			}
		}
	}
	ev := s.queue[0]
	s.queue = s.queue[1:]
	return ev, nil
}

// advance reads one SSE event and maps it. Errors are *core.UpstreamError.
func (s *stream) advance() error {
	data, err := s.readEvent()
	if err == nil {
		core.Progress(s.ctx)
	}
	if err != nil {
		if errors.Is(err, errEventTooLarge) {
			return &core.UpstreamError{Kind: core.ErrUnavailable, Status: 502, Type: "api_error", Code: "upstream_invalid_response", Message: "openai sent an oversized stream event"}
		}
		if errors.Is(err, io.EOF) {
			return &core.UpstreamError{Kind: core.ErrUnavailable, Status: 502, Type: "api_error", Code: "upstream_incomplete", Message: "openai stream ended before the response completed"}
		}
		return transportError(s.ctx, err)
	}
	if data == nil || bytes.Equal(data, []byte("[DONE]")) {
		return nil
	}
	var ev sseEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return &core.UpstreamError{Kind: core.ErrUnavailable, Status: 502, Type: "api_error", Code: "upstream_invalid_response", Message: "openai sent an invalid stream event"}
	}
	return s.handle(&ev)
}

// maxEventBytes caps one SSE event (response.completed repeats the whole
// output, so it can be large, but never this large).
const maxEventBytes = 16 << 20

var errEventTooLarge = errors.New("openai: SSE event too large")

// readEvent returns the joined data lines of the next SSE event, or nil for
// events without data. Lines are read with ReadSlice (Scanner caps at 64 KB)
// and the event is capped at maxEventBytes.
func (s *stream) readEvent() ([]byte, error) {
	var data []byte
	seen := false
	for {
		line, err := s.readLine(maxEventBytes - len(data))
		if err != nil && (len(line) == 0 || !errors.Is(err, io.EOF)) {
			return nil, err
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 0 {
			if seen {
				return data, nil
			}
			if err != nil {
				return nil, err
			}
			continue
		}
		if v, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if seen {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(v, []byte(" "))...)
			seen = true
		}
		if err != nil { // final line without trailing newline
			if seen {
				return data, nil
			}
			return nil, err
		}
	}
}

// readLine reads one line of at most limit bytes, including its newline.
func (s *stream) readLine(limit int) ([]byte, error) {
	var line []byte
	for {
		frag, err := s.r.ReadSlice('\n')
		if len(line)+len(frag) > limit {
			return nil, errEventTooLarge
		}
		line = append(line, frag...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		return line, err
	}
}

func (s *stream) emit(evs ...core.Event) {
	for _, e := range evs {
		if e.Type == core.EvText || e.Type == core.EvRefusal || e.Type == core.EvToolStart || e.Type == core.EvFinish {
			s.content = true
		}
	}
	s.queue = append(s.queue, evs...)
}

func (s *stream) handle(ev *sseEvent) error {
	switch ev.Type {
	case "response.output_text.delta":
		if ev.Delta != "" {
			s.emit(core.Event{Type: core.EvText, Text: ev.Delta})
		}
	case "response.refusal.delta":
		if ev.Delta != "" {
			s.emit(core.Event{Type: core.EvRefusal, Text: ev.Delta})
		}
	case "response.reasoning_summary_text.delta":
		if ev.Delta != "" {
			s.emit(core.Event{Type: core.EvReasoning, Text: ev.Delta})
		}
	case "response.output_item.added":
		if ev.Item != nil && ev.Item.Type == "function_call" {
			s.startTool(ev.OutputIndex, ev.Item)
		}
	case "response.function_call_arguments.delta":
		if t := s.tool(ev.ItemID, ev.OutputIndex); t != nil && ev.Delta != "" {
			t.argsSent = true
			s.emit(core.Event{Type: core.EvToolArgs, ToolIndex: t.index, Text: ev.Delta})
		}
	case "response.function_call_arguments.done":
		if t := s.tool(ev.ItemID, ev.OutputIndex); t != nil {
			s.finishArgs(t, ev.Arguments)
		}
	case "response.output_item.done":
		if ev.Item != nil && ev.Item.Type == "web_search_call" {
			s.countSearch(ev.Item, ev.OutputIndex)
		}
		if ev.Item != nil && ev.Item.Type == "function_call" {
			t := s.tool(ev.Item.ID, ev.OutputIndex)
			if t == nil { // never announced; emit it whole
				t = s.startTool(ev.OutputIndex, ev.Item)
			}
			s.finishArgs(t, ev.Item.Arguments)
		}
	case "response.completed", "response.incomplete":
		s.done = true
		s.finish(ev.Response)
	case "response.failed":
		s.done = true
		ae := apiError{Type: "server_error", Code: "server_error", Message: "openai response failed"}
		if ev.Response != nil && ev.Response.Error != nil {
			ae = *ev.Response.Error
		}
		if s.content && ev.Response != nil {
			s.emitUsage(ev.Response) // billed even though it failed; Next returns it before the error
		}
		return classifyEvent(ae, s.now())
	case "error":
		s.done = true
		ae := apiError{Message: ev.Message, Code: rawString(ev.Code), Param: rawString(ev.Param)}
		if ev.Error != nil {
			ae = *ev.Error
		}
		return classifyEvent(ae, s.now())
	}
	return nil
}

func (s *stream) startTool(outIdx *int, it *outputItem) *toolState {
	t := &toolState{index: s.nTools}
	s.nTools++
	if outIdx != nil {
		s.byOutput[*outIdx] = t
	}
	if it.ID != "" {
		s.byItem[it.ID] = t
	}
	id := it.CallID
	if id == "" {
		id = it.ID
	}
	s.emit(core.Event{Type: core.EvToolStart, ToolIndex: t.index, ToolID: id, ToolName: it.Name})
	if it.Arguments != "" {
		t.argsSent = true
		s.emit(core.Event{Type: core.EvToolArgs, ToolIndex: t.index, Text: it.Arguments})
	}
	return t
}

func (s *stream) tool(itemID string, outIdx *int) *toolState {
	if t, ok := s.byItem[itemID]; ok && itemID != "" {
		return t
	}
	if outIdx != nil {
		return s.byOutput[*outIdx]
	}
	return nil
}

// finishArgs emits the full arguments when no delta was streamed, so every
// tool call carries valid JSON ("{}" at minimum).
func (s *stream) finishArgs(t *toolState, args string) {
	if t.argsSent {
		return
	}
	if args == "" {
		args = "{}"
	}
	t.argsSent = true
	s.emit(core.Event{Type: core.EvToolArgs, ToolIndex: t.index, Text: args})
}

func (s *stream) finish(r *response) {
	reason := "stop"
	hasCall := s.nTools > 0
	if r != nil {
		for _, it := range r.Output {
			hasCall = hasCall || it.Type == "function_call"
		}
	}
	switch {
	case r != nil && r.IncompleteDetails != nil && r.IncompleteDetails.Reason == "max_output_tokens":
		reason = "length"
	case r != nil && r.IncompleteDetails != nil && r.IncompleteDetails.Reason == "content_filter":
		reason = "content_filter"
	case hasCall:
		reason = "tool_calls"
	}
	s.emitUsage(r)
	s.emit(core.Event{Type: core.EvFinish, FinishReason: reason})
}

// countSearch records one web_search_call (billed per call).
func (s *stream) countSearch(it *outputItem, outIdx *int) {
	key := it.ID
	if key == "" && outIdx != nil {
		key = fmt.Sprintf("#%d", *outIdx)
	}
	if key != "" {
		s.searches[key] = true
	}
}

func (s *stream) emitUsage(r *response) {
	if r == nil || r.Usage == nil {
		return
	}
	for i := range r.Output {
		if r.Output[i].Type == "web_search_call" {
			idx := i
			s.countSearch(&r.Output[i], &idx)
		}
	}
	u := r.Usage
	s.emit(core.Event{Type: core.EvUsage, Usage: &core.Usage{
		InputTokens:      u.InputTokens,
		OutputTokens:     u.OutputTokens,
		CachedTokens:     u.InputTokensDetails.CachedTokens,
		CacheWriteTokens: u.InputTokensDetails.CacheWriteTokens,
		ReasoningTokens:  u.OutputTokensDetails.ReasoningTokens,
		WebSearches:      len(s.searches),
	}})
}
