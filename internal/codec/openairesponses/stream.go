package openairesponses

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"kleinia.io/llmgw/internal/ir"
)

// ---- SSE event payload shapes ----

type evResponse struct {
	Response       *responseEnvelope `json:"response"`
	Type           string            `json:"type"`
	SequenceNumber int               `json:"sequence_number"`
}

type evOutputItem struct {
	OutputIndex    int    `json:"output_index"`
	Item           any    `json:"item"`
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
}

type evSummaryPart struct {
	ItemID         string      `json:"item_id"`
	OutputIndex    int         `json:"output_index"`
	SummaryIndex   int         `json:"summary_index"`
	Part           summaryText `json:"part"`
	Type           string      `json:"type"`
	SequenceNumber int         `json:"sequence_number"`
}

type evSummaryDelta struct {
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	SummaryIndex   int    `json:"summary_index"`
	Delta          string `json:"delta"`
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
}

type evSummaryDone struct {
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	SummaryIndex   int    `json:"summary_index"`
	Text           string `json:"text"`
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
}

type evContentPart struct {
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	ContentIndex   int    `json:"content_index"`
	Part           any    `json:"part"` // outputTextPart or refusalPart
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
}

type evTextDelta struct {
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	ContentIndex   int    `json:"content_index"`
	Delta          string `json:"delta"`
	Logprobs       []any  `json:"logprobs"`
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
}

type evTextDone struct {
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	ContentIndex   int    `json:"content_index"`
	Text           string `json:"text"`
	Logprobs       []any  `json:"logprobs"`
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
}

type evRefusalDelta struct {
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	ContentIndex   int    `json:"content_index"`
	Delta          string `json:"delta"`
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
}

type evRefusalDone struct {
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	ContentIndex   int    `json:"content_index"`
	Refusal        string `json:"refusal"`
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
}

type evArgsDelta struct {
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	Delta          string `json:"delta"`
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
}

type evArgsDone struct {
	ItemID         string `json:"item_id"`
	OutputIndex    int    `json:"output_index"`
	Arguments      string `json:"arguments"`
	Type           string `json:"type"`
	SequenceNumber int    `json:"sequence_number"`
}

// encItem is one output item accumulated across the stream.
type encItem struct {
	kind   string          // "reasoning" | "message" | "function_call"
	idx    int             // output_index within the stream
	id     string          // rs_ / msg_ / fc_ id
	callID string          // function_call call_id
	name   string          // function_call name
	text   strings.Builder // reasoning summary text
	parts  []*encPart      // message content parts, in output order
	args   strings.Builder // function_call arguments
	closed bool
}

// encPart is one content part of a message item: an output_text part
// (response.output_text.delta) or a refusal part (response.refusal.delta).
type encPart struct {
	kind   string // "output_text" | "refusal"
	idx    int    // content_index within the item
	text   strings.Builder
	closed bool
}

// currentPart returns the part still receiving deltas, nil once every part
// of the item is closed.
func (it *encItem) currentPart() *encPart {
	if n := len(it.parts); n > 0 && !it.parts[n-1].closed {
		return it.parts[n-1]
	}
	return nil
}

// content renders the item's parts the way completed message items carry them.
func (it *encItem) content() []any {
	out := make([]any, 0, len(it.parts))
	for _, p := range it.parts {
		if p.kind == "refusal" {
			out = append(out, refusalContent(p.text.String()))
		} else {
			out = append(out, textPart(p.text.String()))
		}
	}
	return out
}

// ClientStreamEncoder writes Responses SSE. The stream opens lazily: the
// response.created / response.in_progress pair is written on the first Emit
// (or Close), so a failed-before-output upstream costs nothing.
//
// The encoder normalizes IR events into the canonical event order: a
// reasoning block is fully closed (text.done + part.done + output_item.done)
// before the next item opens. An upstream may send those closing events only
// after the next item has already opened; that interleaving is never
// forwarded to the client.
//
// An EvError ends the stream with a single response.failed event; neither
// Emit nor Close writes anything after it.
type ClientStreamEncoder struct {
	w     http.ResponseWriter
	flush http.Flusher

	opened   bool
	failed   bool
	closed   bool
	seq      int
	model    string
	finish   ir.Finish
	usage    ir.Usage
	env      *responseEnvelope
	items    []*encItem
	curThink *encItem
	curMsg   *encItem
}

// NewClientStreamEncoder sets the SSE headers and returns a lazy encoder.
func NewClientStreamEncoder(w http.ResponseWriter) *ClientStreamEncoder {
	setSSEHeaders(w.Header())
	e := &ClientStreamEncoder{w: w}
	if f, ok := w.(http.Flusher); ok {
		e.flush = f
	}
	return e
}

// setSSEHeaders announces a text/event-stream body on w's headers.
func setSSEHeaders(h http.Header) {
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
}

// WriteClientStreamError terminates a streaming request with a single
// response.failed event whose response carries the error object, and writes
// nothing after it. The HTTP response is the SSE stream itself (200), so the
// failure travels in-band; status only selects the vocabulary, exactly as for
// WriteClientError: code carries kind (model_not_found for a 404) and is null
// when neither applies. The event is numbered 0, the sequence_number of a
// stream's first event: the function has no view of events a caller may have
// written before, so it cannot continue another numbering.
func WriteClientStreamError(w http.ResponseWriter, status int, kind, msg string) error {
	setSSEHeaders(w.Header())
	env := newResponseEnvelope(randID("resp"), "", "failed")
	env.Error = &responseError{Message: msg}
	if code := errorCodeForStatus(status, kind); code != "" {
		env.Error.Code = code
	}
	return writeSSEEvent(w, "response.failed", evResponse{
		Response: env, Type: "response.failed", SequenceNumber: 0,
	})
}

// Emit forwards one IR event. EvStart records the serving model; EvUsage /
// EvFinish are recorded and surface in the terminal event written by Close;
// EvError terminates the stream with response.failed.
func (e *ClientStreamEncoder) Emit(ev ir.StreamEvent) error {
	if e.failed || e.closed {
		return nil
	}
	if ev.Kind == ir.EvStart && ev.Model != "" {
		e.model = ev.Model
	}
	if err := e.ensureOpen(); err != nil {
		return err
	}
	switch ev.Kind {
	case ir.EvStart:
		// model captured above; nothing else to write.
	case ir.EvThinkingDelta:
		return e.thinkingDelta(ev.Text)
	case ir.EvTextDelta:
		return e.contentDelta("output_text", ev.Text)
	case ir.EvRefusalDelta:
		return e.contentDelta("refusal", ev.Text)
	case ir.EvToolStart:
		return e.toolStart(ev.ToolID, ev.ToolName)
	case ir.EvToolDelta:
		return e.toolDelta(ev.ToolID, ev.Text)
	case ir.EvToolEnd:
		return e.toolEnd(ev.ToolID)
	case ir.EvUsage:
		e.usage = ev.Usage // last one wins, matching the server accountant
	case ir.EvFinish:
		e.finish = ev.Finish
	case ir.EvError:
		return e.streamFailed(ev)
	}
	return nil
}

// Close closes any open items, then writes response.completed (or
// response.incomplete for length / content_filter). A stream terminated by
// EvError is already finished; Close is a no-op then.
func (e *ClientStreamEncoder) Close(finish ir.Finish) error {
	if e.failed || e.closed {
		return nil
	}
	e.closed = true
	if err := e.ensureOpen(); err != nil {
		return err
	}
	for _, it := range e.items {
		if !it.closed {
			if err := e.closeItem(it); err != nil {
				return err
			}
		}
	}

	f := e.finish // EvFinish is the wire truth; Close's arg is the fallback.
	if f == "" {
		f = finish
	}
	var env *responseEnvelope
	var name string
	switch f {
	case ir.FinishLength:
		env, name = e.finalEnv("incomplete"), "response.incomplete"
		env.IncompleteDetails = &incompleteDetails{Reason: "max_output_tokens"}
	case ir.FinishContentFilter:
		env, name = e.finalEnv("incomplete"), "response.incomplete"
		env.IncompleteDetails = &incompleteDetails{Reason: "content_filter"}
	default:
		env, name = e.finalEnv("completed"), "response.completed"
	}
	env.Usage = usageOf(e.usage)
	return e.writeEvent(name, evResponse{Response: env, Type: name, SequenceNumber: e.seq})
}

func (e *ClientStreamEncoder) ensureOpen() error {
	if e.opened {
		return nil
	}
	e.opened = true
	e.env = newResponseEnvelope(randID("resp"), e.model, "in_progress")
	if err := e.writeEvent("response.created", evResponse{Response: e.env, Type: "response.created", SequenceNumber: e.seq}); err != nil {
		return err
	}
	return e.writeEvent("response.in_progress", evResponse{Response: e.env, Type: "response.in_progress", SequenceNumber: e.seq})
}

func (e *ClientStreamEncoder) writeEvent(name string, payload any) error {
	if err := writeSSEEvent(e.w, name, payload); err != nil {
		return err
	}
	e.seq++
	if e.flush != nil {
		e.flush.Flush()
	}
	return nil
}

// writeSSEEvent writes one named SSE event — the event: line, the data: line
// and the terminating blank line — and flushes it.
func writeSSEEvent(w http.ResponseWriter, name string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("responses: marshal %s: %w", name, err)
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data); err != nil {
		return fmt.Errorf("responses: write %s: %w", name, err)
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// ---- block transitions ----

func (e *ClientStreamEncoder) newItem(kind string) *encItem {
	it := &encItem{kind: kind, idx: len(e.items), id: itemID(kind)}
	e.items = append(e.items, it)
	return it
}

func itemID(kind string) string {
	switch kind {
	case "reasoning":
		return randID("rs")
	case "message":
		return randID("msg")
	default:
		return randID("fc")
	}
}

func (e *ClientStreamEncoder) thinkingDelta(text string) error {
	if e.curThink == nil {
		if err := e.closeMessage(); err != nil {
			return err
		}
		it := e.newItem("reasoning")
		e.curThink = it
		if err := e.writeEvent("response.output_item.added", evOutputItem{
			OutputIndex: it.idx, Type: "response.output_item.added", SequenceNumber: e.seq,
			Item: &reasoningItem{ID: it.id, Type: "reasoning", Summary: []summaryText{}},
		}); err != nil {
			return err
		}
		if err := e.writeEvent("response.reasoning_summary_part.added", evSummaryPart{
			ItemID: it.id, OutputIndex: it.idx, SummaryIndex: 0, Type: "response.reasoning_summary_part.added",
			SequenceNumber: e.seq, Part: summaryText{Type: "summary_text"},
		}); err != nil {
			return err
		}
	}
	e.curThink.text.WriteString(text)
	return e.writeEvent("response.reasoning_summary_text.delta", evSummaryDelta{
		ItemID: e.curThink.id, OutputIndex: e.curThink.idx, SummaryIndex: 0,
		Delta: text, Type: "response.reasoning_summary_text.delta", SequenceNumber: e.seq,
	})
}

// contentDelta appends text to the open message item's current part, opening
// the message item (after closing any reasoning item) and a part of the
// requested kind — "output_text" or "refusal" — first when there is none. A
// switch of kind closes the current part and starts another one inside the
// same message item.
func (e *ClientStreamEncoder) contentDelta(kind, text string) error {
	if e.curMsg == nil {
		if err := e.closeThinking(); err != nil {
			return err
		}
		it := e.newItem("message")
		e.curMsg = it
		if err := e.writeEvent("response.output_item.added", evOutputItem{
			OutputIndex: it.idx, Type: "response.output_item.added", SequenceNumber: e.seq,
			Item: &messageItem{ID: it.id, Type: "message", Role: "assistant", Status: "in_progress", Content: []any{}},
		}); err != nil {
			return err
		}
	}
	if cur := e.curMsg.currentPart(); cur != nil && cur.kind != kind {
		if err := e.closePart(e.curMsg, cur); err != nil {
			return err
		}
	}
	cur := e.curMsg.currentPart()
	if cur == nil {
		if err := e.openPart(e.curMsg, kind); err != nil {
			return err
		}
		cur = e.curMsg.currentPart()
	}
	cur.text.WriteString(text)
	switch kind {
	case "refusal":
		return e.writeEvent("response.refusal.delta", evRefusalDelta{
			ItemID: e.curMsg.id, OutputIndex: e.curMsg.idx, ContentIndex: cur.idx,
			Delta: text, Type: "response.refusal.delta", SequenceNumber: e.seq,
		})
	default:
		return e.writeEvent("response.output_text.delta", evTextDelta{
			ItemID: e.curMsg.id, OutputIndex: e.curMsg.idx, ContentIndex: cur.idx,
			Delta: text, Logprobs: []any{}, Type: "response.output_text.delta", SequenceNumber: e.seq,
		})
	}
}

// openPart appends a new part of the given kind to a message item.
func (e *ClientStreamEncoder) openPart(it *encItem, kind string) error {
	p := &encPart{kind: kind, idx: len(it.parts)}
	it.parts = append(it.parts, p)
	var part any = textPart("")
	if kind == "refusal" {
		part = refusalContent("")
	}
	return e.writeEvent("response.content_part.added", evContentPart{
		ItemID: it.id, OutputIndex: it.idx, ContentIndex: p.idx, Type: "response.content_part.added",
		SequenceNumber: e.seq, Part: part,
	})
}

// closePart writes a part's done events in canonical order: the part-specific
// done event, then response.content_part.done.
func (e *ClientStreamEncoder) closePart(it *encItem, p *encPart) error {
	p.closed = true
	full := p.text.String()
	done := evContentPart{
		ItemID: it.id, OutputIndex: it.idx, ContentIndex: p.idx, Type: "response.content_part.done",
	}
	if p.kind == "refusal" {
		if err := e.writeEvent("response.refusal.done", evRefusalDone{
			ItemID: it.id, OutputIndex: it.idx, ContentIndex: p.idx,
			Refusal: full, Type: "response.refusal.done", SequenceNumber: e.seq,
		}); err != nil {
			return err
		}
		done.Part = refusalContent(full)
	} else {
		if err := e.writeEvent("response.output_text.done", evTextDone{
			ItemID: it.id, OutputIndex: it.idx, ContentIndex: p.idx, Text: full,
			Logprobs: []any{}, Type: "response.output_text.done", SequenceNumber: e.seq,
		}); err != nil {
			return err
		}
		done.Part = textPart(full)
	}
	done.SequenceNumber = e.seq // numbered after the part-specific done event
	return e.writeEvent("response.content_part.done", done)
}

func (e *ClientStreamEncoder) toolStart(id, name string) error {
	if err := e.closeThinking(); err != nil {
		return err
	}
	if err := e.closeMessage(); err != nil {
		return err
	}
	it := e.newItem("function_call")
	it.callID = id
	it.name = name
	return e.writeEvent("response.output_item.added", evOutputItem{
		OutputIndex: it.idx, Type: "response.output_item.added", SequenceNumber: e.seq,
		Item: &functionCallItem{
			ID: it.id, Type: "function_call", CallID: id, Name: name,
			Arguments: "", Status: "in_progress",
		},
	})
}

func (e *ClientStreamEncoder) toolDelta(id, fragment string) error {
	it := e.findOpenTool(id)
	if it == nil {
		return nil // orphan fragment (no EvToolStart): tolerate silently
	}
	it.args.WriteString(fragment)
	return e.writeEvent("response.function_call_arguments.delta", evArgsDelta{
		ItemID: it.id, OutputIndex: it.idx, Delta: fragment,
		Type: "response.function_call_arguments.delta", SequenceNumber: e.seq,
	})
}

func (e *ClientStreamEncoder) toolEnd(id string) error {
	it := e.findOpenTool(id)
	if it == nil {
		return nil
	}
	return e.closeItem(it)
}

// findOpenTool matches by call id; an empty id matches when exactly one tool
// call is open (single-tool upstreams that omit the id in delta events).
func (e *ClientStreamEncoder) findOpenTool(id string) *encItem {
	var sole *encItem
	n := 0
	for _, it := range e.items {
		if it.kind != "function_call" || it.closed {
			continue
		}
		if it.callID == id {
			return it
		}
		n++
		sole = it
	}
	if id == "" && n == 1 {
		return sole
	}
	return nil
}

// closeItem closes one item, writing its done events in canonical order.
func (e *ClientStreamEncoder) closeItem(it *encItem) error {
	it.closed = true
	switch it.kind {
	case "reasoning":
		e.curThink = nil
		full := it.text.String()
		if err := e.writeEvent("response.reasoning_summary_text.done", evSummaryDone{
			ItemID: it.id, OutputIndex: it.idx, SummaryIndex: 0, Text: full,
			Type: "response.reasoning_summary_text.done", SequenceNumber: e.seq,
		}); err != nil {
			return err
		}
		if err := e.writeEvent("response.reasoning_summary_part.done", evSummaryPart{
			ItemID: it.id, OutputIndex: it.idx, SummaryIndex: 0, Type: "response.reasoning_summary_part.done",
			SequenceNumber: e.seq, Part: summaryText{Type: "summary_text", Text: full},
		}); err != nil {
			return err
		}
		return e.writeEvent("response.output_item.done", evOutputItem{
			OutputIndex: it.idx, Type: "response.output_item.done", SequenceNumber: e.seq,
			Item: &reasoningItem{ID: it.id, Type: "reasoning",
				Summary: []summaryText{{Type: "summary_text", Text: full}}},
		})
	case "message":
		e.curMsg = nil
		if cur := it.currentPart(); cur != nil {
			if err := e.closePart(it, cur); err != nil {
				return err
			}
		}
		return e.writeEvent("response.output_item.done", evOutputItem{
			OutputIndex: it.idx, Type: "response.output_item.done", SequenceNumber: e.seq,
			Item: &messageItem{ID: it.id, Type: "message", Role: "assistant", Status: "completed",
				Content: it.content()},
		})
	default: // "function_call"
		full := it.args.String()
		if err := e.writeEvent("response.function_call_arguments.done", evArgsDone{
			ItemID: it.id, OutputIndex: it.idx, Arguments: full,
			Type: "response.function_call_arguments.done", SequenceNumber: e.seq,
		}); err != nil {
			return err
		}
		return e.writeEvent("response.output_item.done", evOutputItem{
			OutputIndex: it.idx, Type: "response.output_item.done", SequenceNumber: e.seq,
			Item: &functionCallItem{ID: it.id, Type: "function_call", CallID: it.callID,
				Name: it.name, Arguments: full, Status: "completed"},
		})
	}
}

func (e *ClientStreamEncoder) closeThinking() error {
	if e.curThink == nil || e.curThink.closed {
		e.curThink = nil
		return nil
	}
	return e.closeItem(e.curThink)
}

func (e *ClientStreamEncoder) closeMessage() error {
	if e.curMsg == nil || e.curMsg.closed {
		e.curMsg = nil
		return nil
	}
	return e.closeItem(e.curMsg)
}

// finalEnv clones the opening skeleton with the accumulated output items.
func (e *ClientStreamEncoder) finalEnv(status string) *responseEnvelope {
	env := *e.env
	env.Status = status
	env.Output = make([]any, 0, len(e.items))
	for _, it := range e.items {
		switch it.kind {
		case "reasoning":
			env.Output = append(env.Output, &reasoningItem{ID: it.id, Type: "reasoning",
				Summary: []summaryText{{Type: "summary_text", Text: it.text.String()}}})
		case "message":
			env.Output = append(env.Output, &messageItem{ID: it.id, Type: "message",
				Role: "assistant", Status: "completed", Content: it.content()})
		default:
			env.Output = append(env.Output, &functionCallItem{ID: it.id, Type: "function_call",
				CallID: it.callID, Name: it.name, Arguments: it.args.String(), Status: "completed"})
		}
	}
	return &env
}

// streamFailed terminates the stream with response.failed. The error code is
// the event's IR kind, null when it carries none.
func (e *ClientStreamEncoder) streamFailed(ev ir.StreamEvent) error {
	e.failed = true
	env := e.finalEnv("failed")
	env.Error = &responseError{Message: ev.ErrMsg}
	if ev.ErrCode != "" {
		env.Error.Code = ev.ErrCode
	}
	return e.writeEvent("response.failed", evResponse{Response: env, Type: "response.failed", SequenceNumber: e.seq})
}
