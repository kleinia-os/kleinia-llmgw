package openaichat

import (
	"encoding/json"
	"fmt"
	"strings"

	"kleinia.io/llmgw/internal/ir"
)

// UpstreamStreamParser converts an OpenAI chat.completion.chunk SSE stream
// into IR stream events. The server does the SSE framing and hands every
// complete event to Event; chunks are data-only events whose data is one
// JSON object, and the stream ends with the "data: [DONE]" sentinel.
//
// Upstream conventions handled here:
//   - Every chunk carries content and reasoning_content (or reasoning), one
//     of them usually "" — empty deltas are dropped.
//   - Every chunk with a non-null usage yields one EvUsage, whether the
//     upstream reports usage once or cumulatively; the last one before the
//     stream ends is authoritative.
//   - Tool call fragments are addressed by wire index: the first fragment of
//     an index carries {id, function.name}, later ones only
//     {index, function.arguments}. Indices interleave freely and each
//     fragment goes to the call of its own index. A first fragment without
//     an id gets a synthesized one. Calls still open are closed (EvToolEnd)
//     when finish_reason arrives or at [DONE].
//   - An error frame ({"error":{...}} without choices) or a malformed chunk
//     yields a single EvError and ends the stream.
type UpstreamStreamParser struct {
	started  bool
	done     bool           // terminal marker or error seen: later events are ignored
	finished bool           // the stream's own terminal marker has been seen
	byIndex  map[int]string // wire tool index -> ToolID
	open     []string       // ToolIDs of the calls still open, in start order
}

// NewUpstreamStreamParser returns a parser in its initial state.
func NewUpstreamStreamParser() *UpstreamStreamParser {
	return &UpstreamStreamParser{byIndex: make(map[int]string)}
}

type streamChunk struct {
	ID      string          `json:"id"`
	Model   string          `json:"model"`
	Choices []streamChoice  `json:"choices"`
	Usage   *wireUsage      `json:"usage"`
	Error   json.RawMessage `json:"error"`
}

type streamChoice struct {
	Index        int         `json:"index"`
	Delta        streamDelta `json:"delta"`
	FinishReason *string     `json:"finish_reason"` // absent and null both mean "not yet"
}

// streamDelta is a chunk's delta. reasoning_content and reasoning are two
// spellings of the same thinking stream; both map to EvThinkingDelta.
type streamDelta struct {
	Role             string           `json:"role"`
	Content          string           `json:"content"`
	ReasoningContent string           `json:"reasoning_content"`
	Reasoning        string           `json:"reasoning"`
	Refusal          string           `json:"refusal"`
	ToolCalls        []streamToolCall `json:"tool_calls"`
}

type streamToolCall struct {
	Index    *int     `json:"index"` // pointer: some impls omit it for single calls
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function streamFn `json:"function"`
}

type streamFn struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Event consumes one complete upstream SSE event and returns the IR events it
// yields. name is the SSE event name; it is unused because chat-completion
// chunks are data-only events. Events without data (keep-alives) yield
// nothing. After [DONE], or after an error, every further event yields
// nothing. After finish_reason the message is complete: only the usage chunk
// some upstreams send after it still yields an EvUsage, deltas are dropped.
//
// A payload that is not a chunk of this protocol is returned as the error
// result (the parser is finished afterwards): such bytes are not something a
// client could read, so the server ends the stream with an error event of
// its own instead of forwarding them. Failures the upstream reports through
// well-formed frames are delivered as EvError.
func (p *UpstreamStreamParser) Event(name, data string) ([]ir.StreamEvent, error) {
	if p.done {
		return nil, nil
	}
	payload := strings.TrimSpace(data)
	if payload == "" {
		return nil, nil
	}
	if payload == "[DONE]" {
		p.done = true
		p.finished = true
		return p.closeOpenTools(), nil
	}
	var chunk streamChunk
	if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
		p.done = true
		p.finished = true
		return nil, fmt.Errorf("malformed stream chunk: %w", err)
	}
	if !isNull(chunk.Error) && len(chunk.Choices) == 0 {
		msg, status := frameMessage(chunk.Error, []byte(payload))
		return p.abort(msg, status), nil
	}
	if p.finished {
		if chunk.Usage != nil {
			return []ir.StreamEvent{{Kind: ir.EvUsage, Usage: usageFromWire(chunk.Usage)}}, nil
		}
		return nil, nil
	}

	var evs []ir.StreamEvent
	if !p.started {
		// EvStart once, with the model the first chunk names.
		p.started = true
		evs = append(evs, ir.StreamEvent{Kind: ir.EvStart, Model: chunk.Model})
	}
	for _, ch := range chunk.Choices {
		evs = append(evs, p.choiceEvents(ch)...)
	}
	// IR contract: EvUsage comes before or at EvFinish; tool calls still open
	// are closed first (their arguments are final once finish_reason arrives).
	if finish, ok := finishReason(chunk); ok {
		p.finished = true
		evs = append(evs, p.closeOpenTools()...)
		if chunk.Usage != nil {
			evs = append(evs, ir.StreamEvent{Kind: ir.EvUsage, Usage: usageFromWire(chunk.Usage)})
		}
		evs = append(evs, ir.StreamEvent{Kind: ir.EvFinish, Finish: finish})
		return evs, nil
	}
	if chunk.Usage != nil {
		evs = append(evs, ir.StreamEvent{Kind: ir.EvUsage, Usage: usageFromWire(chunk.Usage)})
	}
	return evs, nil
}

// Finished reports whether the stream's own terminal marker has been seen: a
// finish_reason, the [DONE] sentinel, or an error.
func (p *UpstreamStreamParser) Finished() bool {
	return p.finished
}

func (p *UpstreamStreamParser) choiceEvents(ch streamChoice) []ir.StreamEvent {
	var evs []ir.StreamEvent
	if ch.Delta.Content != "" {
		evs = append(evs, ir.StreamEvent{Kind: ir.EvTextDelta, Text: ch.Delta.Content})
	}
	if thinking := ch.Delta.ReasoningContent + ch.Delta.Reasoning; thinking != "" {
		evs = append(evs, ir.StreamEvent{Kind: ir.EvThinkingDelta, Text: thinking})
	}
	if ch.Delta.Refusal != "" {
		evs = append(evs, ir.StreamEvent{Kind: ir.EvRefusalDelta, Text: ch.Delta.Refusal})
	}
	for _, tc := range ch.Delta.ToolCalls {
		evs = append(evs, p.toolCallEvents(tc)...)
	}
	return evs
}

// toolCallEvents routes one tool call fragment to the call addressed by its
// wire index. The first fragment of an index opens the call; the id it
// carries, or a synthesized one when it carries none, stays the call's
// identity for the rest of the stream.
func (p *UpstreamStreamParser) toolCallEvents(tc streamToolCall) []ir.StreamEvent {
	idx := 0
	if tc.Index != nil {
		idx = *tc.Index
	}
	id, known := p.byIndex[idx]
	if !known {
		id = tc.ID
		if id == "" {
			id = randToolID()
		}
		p.byIndex[idx] = id
		p.open = append(p.open, id)
		evs := []ir.StreamEvent{{Kind: ir.EvToolStart, ToolID: id, ToolName: tc.Function.Name}}
		if tc.Function.Arguments != "" {
			evs = append(evs, ir.StreamEvent{Kind: ir.EvToolDelta, ToolID: id, Text: tc.Function.Arguments})
		}
		return evs
	}
	if tc.Function.Arguments != "" {
		return []ir.StreamEvent{{Kind: ir.EvToolDelta, ToolID: id, Text: tc.Function.Arguments}}
	}
	return nil
}

// finishReason reports the finish reason of the first choice of the chunk
// that carries one.
func finishReason(chunk streamChunk) (ir.Finish, bool) {
	for _, ch := range chunk.Choices {
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			return finishFromWire(*ch.FinishReason), true
		}
	}
	return "", false
}

// abort ends the stream with an EvError; later events yield nothing.
func (p *UpstreamStreamParser) abort(msg string, status int) []ir.StreamEvent {
	p.done = true
	p.finished = true
	return []ir.StreamEvent{{
		Kind:       ir.EvError,
		ErrCode:    ir.ErrUpstream,
		ErrMsg:     msg,
		HTTPStatus: status,
	}}
}

func (p *UpstreamStreamParser) closeOpenTools() []ir.StreamEvent {
	if len(p.open) == 0 {
		return nil
	}
	evs := make([]ir.StreamEvent, 0, len(p.open))
	for _, id := range p.open {
		evs = append(evs, ir.StreamEvent{Kind: ir.EvToolEnd, ToolID: id})
	}
	p.open = nil
	return evs
}
