package anthropic

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

const maxLineBytes = 64 << 20

type sseEvent struct {
	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		Usage *wireUsage `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
		Text string `json:"text"`
	} `json:"content_block"`
	Delta *struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Usage *wireUsage `json:"usage"`
}

type wireUsage struct {
	InputTokens              *int `json:"input_tokens"`
	CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
	OutputTokens             *int `json:"output_tokens"`
	ServerToolUse            *struct {
		WebSearchRequests *int `json:"web_search_requests"`
	} `json:"server_tool_use"`
}

type blockState struct {
	toolIndex int
	tool      bool
	hasArgs   bool
}

// stream converts Anthropic Messages SSE into core.Events.
type stream struct {
	ctx    context.Context
	body   io.ReadCloser
	r      *bufio.Reader
	rl     core.RateLimit
	m      *mapping
	now    func() time.Time
	once   sync.Once
	queue  []core.Event
	err    error // terminal: io.EOF or *core.UpstreamError, returned once queue drains
	primed bool

	blocks     map[int]*blockState
	tools      int
	stopReason string

	mu              sync.Mutex // guards the usage below; PartialUsage reads it from another goroutine
	sawUsage        bool
	in, cw, cr, out int
	searches        int
}

// PartialUsage implements core.PartialUsager: the cumulative usage seen so far
// (message_start carries the full input count), or nil before any.
func (s *stream) PartialUsage() *core.Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.sawUsage {
		return nil
	}
	return s.usageLocked()
}

func newStream(ctx context.Context, body io.ReadCloser, rl core.RateLimit, m *mapping, now func() time.Time) *stream {
	return &stream{ctx: ctx, body: body, r: bufio.NewReaderSize(body, 32<<10), rl: rl, m: m, now: now, blocks: map[int]*blockState{}}
}

func (s *stream) RateLimit() core.RateLimit { return s.rl }

func (s *stream) Close() error {
	var err error
	s.once.Do(func() { err = s.body.Close() })
	return err
}

func (s *stream) Next() (core.Event, error) {
	for len(s.queue) == 0 && s.err == nil {
		s.step()
	}
	if len(s.queue) > 0 {
		ev := s.queue[0]
		s.queue = s.queue[1:]
		return ev, nil
	}
	return core.Event{}, s.err
}

// prime reads until a content-bearing event is queued; errors before that are returned.
func (s *stream) prime() error {
	for !s.hasContent() && s.err == nil {
		s.step()
	}
	s.primed = true
	if s.hasContent() {
		return nil
	}
	return s.err // never io.EOF: message_stop always queues a finish
}

func (s *stream) hasContent() bool {
	for _, ev := range s.queue {
		if ev.Type == core.EvText || ev.Type == core.EvToolStart || ev.Type == core.EvFinish {
			return true
		}
	}
	return false
}

func (s *stream) emit(ev core.Event) { s.queue = append(s.queue, ev) }

// fail records a terminal error. After content has gone out, the usage seen so
// far is queued first so the caller can still record it.
func (s *stream) fail(err *core.UpstreamError) error {
	if s.err == nil {
		if u := s.PartialUsage(); s.primed && u != nil {
			s.emit(core.Event{Type: core.EvUsage, Usage: u})
		}
		s.err = err
	}
	s.Close()
	return err
}

func (s *stream) step() {
	data, err := s.readEvent()
	if err == nil {
		core.Progress(s.ctx) // any event, ping included, shows the upstream is alive
	}
	if err != nil {
		if errors.Is(err, io.EOF) {
			s.fail(unavailable("upstream_bad_stream", "anthropic: stream ended before message_stop"))
		} else {
			s.fail(networkError(s.ctx, err))
		}
		return
	}
	var ev sseEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		s.fail(unavailable("upstream_bad_stream", "anthropic: malformed stream event"))
		return
	}
	switch ev.Type {
	case "message_start":
		if ev.Message != nil {
			s.mergeUsage(ev.Message.Usage)
		}
	case "content_block_start":
		cb := ev.ContentBlock
		if cb == nil {
			return
		}
		switch cb.Type {
		case "text":
			s.blocks[ev.Index] = &blockState{}
			if cb.Text != "" {
				s.emit(core.Event{Type: core.EvText, Text: cb.Text})
			}
		case "tool_use":
			s.blocks[ev.Index] = &blockState{tool: true, toolIndex: s.tools}
			s.emit(core.Event{Type: core.EvToolStart, ToolIndex: s.tools, ToolID: s.m.ids.original(cb.ID), ToolName: s.m.names.original(cb.Name)})
			s.tools++
		}
		// thinking, redacted_thinking and server-tool blocks are never surfaced.
	case "content_block_delta":
		b, d := s.blocks[ev.Index], ev.Delta
		if b == nil || d == nil {
			return
		}
		switch {
		case d.Type == "text_delta" && !b.tool && d.Text != "":
			s.emit(core.Event{Type: core.EvText, Text: d.Text})
		case d.Type == "input_json_delta" && b.tool && d.PartialJSON != "":
			b.hasArgs = true
			s.emit(core.Event{Type: core.EvToolArgs, ToolIndex: b.toolIndex, Text: d.PartialJSON})
		}
	case "content_block_stop":
		if b := s.blocks[ev.Index]; b != nil && b.tool && !b.hasArgs {
			s.emit(core.Event{Type: core.EvToolArgs, ToolIndex: b.toolIndex, Text: "{}"})
		}
		delete(s.blocks, ev.Index)
	case "message_delta":
		if ev.Delta != nil && ev.Delta.StopReason != "" {
			s.stopReason = ev.Delta.StopReason
		}
		s.mergeUsage(ev.Usage)
	case "message_stop":
		s.mu.Lock()
		u := s.usageLocked()
		s.mu.Unlock()
		s.emit(core.Event{Type: core.EvUsage, Usage: u})
		s.emit(core.Event{Type: core.EvFinish, FinishReason: finishReason(s.stopReason)})
		s.err = io.EOF
		s.Close()
	case "error":
		s.fail(streamError(data, s.now()))
	}
	// ping and unknown event types are ignored.
}

// mergeUsage applies a cumulative usage snapshot; zero input/cache fields in a
// later message_delta don't erase what message_start reported.
func (s *stream) mergeUsage(u *wireUsage) {
	if u == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sawUsage = true
	set := func(dst *int, src *int) {
		if src != nil && *src > 0 {
			*dst = *src
		}
	}
	set(&s.in, u.InputTokens)
	set(&s.cw, u.CacheCreationInputTokens)
	set(&s.cr, u.CacheReadInputTokens)
	set(&s.out, u.OutputTokens)
	if u.ServerToolUse != nil {
		set(&s.searches, u.ServerToolUse.WebSearchRequests)
	}
}

func (s *stream) usageLocked() *core.Usage {
	return &core.Usage{InputTokens: s.in + s.cw + s.cr, CachedTokens: s.cr, CacheWriteTokens: s.cw, OutputTokens: s.out, WebSearches: s.searches}
}

func finishReason(r string) string {
	switch r {
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	}
	return "stop" // end_turn, stop_sequence, pause_turn, unknown
}

func unavailable(code, msg string) *core.UpstreamError {
	return &core.UpstreamError{Kind: core.ErrUnavailable, Type: "api_error", Code: code, Message: msg}
}

// readEvent returns the data payload of the next SSE event. The JSON "type"
// field carries the event name, so "event:" lines are not needed.
func (s *stream) readEvent() ([]byte, error) {
	var data []byte
	have := false
	for {
		line, err := s.readLine()
		if err != nil {
			if errors.Is(err, io.EOF) && have {
				return data, nil
			}
			return nil, err
		}
		if len(line) == 0 {
			if have {
				return data, nil
			}
			continue
		}
		if line[0] == ':' {
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		if string(field) != "data" {
			continue
		}
		value = bytes.TrimPrefix(value, []byte(" "))
		if have {
			data = append(data, '\n')
		}
		data = append(data, value...)
		have = true
	}
}

func (s *stream) readLine() ([]byte, error) {
	var line []byte
	for {
		frag, err := s.r.ReadSlice('\n')
		line = append(line, frag...)
		if len(line) > maxLineBytes {
			return nil, errors.New("anthropic: SSE line too long")
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil && (!errors.Is(err, io.EOF) || len(line) == 0) {
			return nil, err
		}
		line = bytes.TrimSuffix(line, []byte("\n"))
		return bytes.TrimSuffix(line, []byte("\r")), nil
	}
}
