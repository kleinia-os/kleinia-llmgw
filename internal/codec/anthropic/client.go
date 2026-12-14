package anthropic

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"kleinia.io/llmgw/internal/ir"
)

// ParseClientRequest decodes an anthropic /v1/messages request body into IR.
// Malformed JSON and a missing messages array are errors. A missing
// max_tokens is not: it defaults to 4096 when the upstream request is built.
// Top-level fields the IR has no spelling for (thinking, metadata, ...) are
// ignored here — they only exist for same-protocol forwarding, which does
// not go through the IR.
func ParseClientRequest(body []byte) (ir.Request, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		return ir.Request{}, errors.New("anthropic: request body must be a JSON object")
	}

	var req ir.Request
	if raw, ok := fields["model"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &req.Model); err != nil {
			return ir.Request{}, errors.New("anthropic: model must be a string")
		}
	}

	// Top-level system (string or text-block array) becomes one leading
	// RoleSystem message.
	if raw, ok := fields["system"]; ok {
		if text := systemText(raw); text != "" {
			req.Messages = append(req.Messages, ir.Message{
				Role:    ir.RoleSystem,
				Content: []ir.Part{{Type: ir.PartText, Text: text}},
			})
		}
	}

	rawMsgs, ok := fields["messages"]
	if !ok || string(rawMsgs) == "null" {
		return ir.Request{}, errors.New("anthropic: field messages is required")
	}
	var wireMsgs []wireMessage
	if err := json.Unmarshal(rawMsgs, &wireMsgs); err != nil {
		return ir.Request{}, errors.New("anthropic: field messages must be an array")
	}
	for i, wm := range wireMsgs {
		role := normalizeRole(wm.Role)
		var toolMsgs []ir.Message
		var parts []ir.Part
		if s, isStr := contentString(wm.Content); isStr {
			parts = []ir.Part{{Type: ir.PartText, Text: s}}
		} else {
			var blocks []wireBlock
			if wm.Content == nil || json.Unmarshal(wm.Content, &blocks) != nil {
				return ir.Request{}, fmt.Errorf("anthropic: messages[%d].content must be a string or an array of blocks", i)
			}
			for _, b := range blocks {
				switch b.Type {
				case "text":
					parts = append(parts, ir.Part{Type: ir.PartText, Text: b.Text})
				case "thinking":
					parts = append(parts, ir.Part{Type: ir.PartThinking, Text: b.Thinking})
				case "image", "image_url":
					if p, valid := imagePartFromBlock(b); valid {
						parts = append(parts, p)
					}
				case "tool_use":
					parts = append(parts, ir.Part{
						Type:         ir.PartToolUse,
						ToolCallID:   b.ID,
						ToolName:     b.Name,
						ToolArgsJSON: compactArgs(b.Input),
					})
				case "tool_result":
					for _, t := range toolResultBlockTypes(b.Content) {
						if t != "text" {
							addUnsupported(&req, "tool_result content[type="+t+"]")
						}
					}
					// Tool results leave the user turn as standalone
					// RoleTool messages (they must lead the next user
					// message on the wire, which the upstream builder
					// restores).
					toolMsgs = append(toolMsgs, ir.Message{
						Role: ir.RoleTool,
						Content: []ir.Part{{
							Type:       ir.PartToolResult,
							ToolCallID: b.ToolUseID,
							ToolOutput: toolResultOutput(b.Content),
							IsError:    b.IsError,
						}},
					})
				default:
					addUnsupported(&req, "content[type="+b.Type+"]")
				}
			}
		}
		req.Messages = append(req.Messages, toolMsgs...)
		if len(parts) > 0 {
			req.Messages = append(req.Messages, ir.Message{Role: role, Content: parts})
		}
	}

	if raw, ok := fields["tools"]; ok && string(raw) != "null" {
		var wire []wireTool
		if err := json.Unmarshal(raw, &wire); err != nil {
			return ir.Request{}, errors.New("anthropic: field tools must be an array")
		}
		for _, t := range wire {
			if t.Type != "" && t.Type != "custom" {
				addUnsupported(&req, "tools[type="+t.Type+"]")
				continue
			}
			if t.Name == "" {
				continue
			}
			req.Tools = append(req.Tools, ir.Tool{
				Name:           t.Name,
				Description:    t.Description,
				ParametersJSON: t.InputSchema,
			})
		}
	}
	if raw, ok := fields["tool_choice"]; ok {
		if tc, valid := parseToolChoice(raw); valid {
			req.ToolChoice = &tc
		}
	}

	req.Sampling.MaxTokens = defaultMaxTokens
	if err := decodeOpt(fields, "max_tokens", &req.Sampling.MaxTokens); err != nil {
		return ir.Request{}, err
	}
	if err := decodeOpt(fields, "temperature", &req.Sampling.Temperature); err != nil {
		return ir.Request{}, err
	}
	if err := decodeOpt(fields, "top_p", &req.Sampling.TopP); err != nil {
		return ir.Request{}, err
	}
	if err := decodeOpt(fields, "top_k", &req.Sampling.TopK); err != nil {
		return ir.Request{}, err
	}
	if raw, ok := fields["stop_sequences"]; ok && string(raw) != "null" {
		if err := json.Unmarshal(raw, &req.Sampling.Stop); err != nil {
			return ir.Request{}, errors.New("anthropic: stop_sequences must be an array of strings")
		}
	}
	if err := decodeOpt(fields, "stream", &req.Stream); err != nil {
		return ir.Request{}, err
	}
	if raw, ok := fields["mcp_servers"]; ok && string(raw) != "null" && string(raw) != "[]" {
		addUnsupported(&req, "mcp_servers")
	}
	if raw, ok := fields["context_management"]; ok && string(raw) != "null" {
		addUnsupported(&req, "context_management")
	}
	return req, nil
}

// addUnsupported records a feature the IR cannot express, once per name.
func addUnsupported(req *ir.Request, what string) {
	for _, u := range req.Unsupported {
		if u == what {
			return
		}
	}
	req.Unsupported = append(req.Unsupported, what)
}

// wireMessage is one messages[] entry with the content kept raw: content is
// either a plain string or an array of blocks.
type wireMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// decodeOpt unmarshals an optional top-level field into dst; absent and null
// leave dst untouched.
func decodeOpt[T any](fields map[string]json.RawMessage, key string, dst *T) error {
	raw, ok := fields[key]
	if !ok || string(raw) == "null" {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("anthropic: field %s has the wrong type", key)
	}
	return nil
}

// systemText accepts both anthropic system shapes — a plain string or an
// array of content blocks — and returns the text (multiple blocks joined
// with newlines).
func systemText(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var blocks []wireBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}
	var texts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			texts = append(texts, b.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// normalizeRole maps a wire role to an IR role; anything unrecognized is
// treated as user (anthropic only defines user/assistant here, and a stray
// "system" role still reads correctly).
func normalizeRole(role string) ir.Role {
	switch role {
	case "assistant":
		return ir.RoleAssistant
	case "system":
		return ir.RoleSystem
	default:
		return ir.RoleUser
	}
}

// contentString reports whether a message content field was a plain string.
func contentString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// imagePartFromBlock converts an anthropic image block (base64 or URL
// source; a non-standard image_url variant is tolerated too) into an IR
// image part. Base64 images become data: URLs.
func imagePartFromBlock(b wireBlock) (ir.Part, bool) {
	if b.Source != nil {
		switch b.Source.Type {
		case "base64":
			if b.Source.MediaType != "" && b.Source.Data != "" {
				return ir.Part{
					Type:     ir.PartImage,
					ImageURL: "data:" + b.Source.MediaType + ";base64," + b.Source.Data,
				}, true
			}
		case "url":
			if b.Source.URL != "" {
				return ir.Part{Type: ir.PartImage, ImageURL: b.Source.URL}, true
			}
		}
		return ir.Part{}, false
	}
	if b.ImageURL != nil && b.ImageURL.URL != "" {
		return ir.Part{Type: ir.PartImage, ImageURL: b.ImageURL.URL}, true
	}
	return ir.Part{}, false
}

// parseToolChoice maps anthropic tool_choice (auto | any | tool | none) to
// the IR ToolChoice; unrecognized shapes are dropped.
func parseToolChoice(raw json.RawMessage) (ir.ToolChoice, bool) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return toolChoiceFor(s, "")
	}
	var tc struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &tc); err != nil || tc.Type == "" {
		return ir.ToolChoice{}, false
	}
	return toolChoiceFor(tc.Type, tc.Name)
}

func toolChoiceFor(typ, name string) (ir.ToolChoice, bool) {
	switch typ {
	case "auto":
		return ir.ToolChoice{Type: ir.ToolChoiceAuto}, true
	case "any":
		return ir.ToolChoice{Type: ir.ToolChoiceRequired}, true
	case "tool":
		return ir.ToolChoice{Type: ir.ToolChoiceNamed, Name: name}, true
	case "none":
		return ir.ToolChoice{Type: ir.ToolChoiceNone}, true
	}
	return ir.ToolChoice{}, false
}

// clientMessage is the complete non-streaming response envelope.
type clientMessage struct {
	ID           string    `json:"id"`
	Type         string    `json:"type"` // "message"
	Role         string    `json:"role"` // "assistant"
	Model        string    `json:"model"`
	Content      []any     `json:"content"`
	StopReason   string    `json:"stop_reason"`
	StopSequence *string   `json:"stop_sequence"`
	Usage        wireUsage `json:"usage"`
}

// WriteClientResponse writes a complete non-streaming anthropic message.
// IR input tokens include the cache-read carve-out, anthropic's do not: the
// difference lands in cache_read_input_tokens. A refusal has no block type of
// its own and is delivered as a text block.
func WriteClientResponse(w http.ResponseWriter, res ir.Response) error {
	content := make([]any, 0, len(res.Content))
	for _, p := range res.Content {
		switch p.Type {
		case ir.PartText, ir.PartRefusal:
			content = append(content, textBlock{Type: "text", Text: p.Text})
		case ir.PartThinking:
			// the upstream carries no signature on thinking blocks; the field stays
			// absent.
			content = append(content, thinkingBlock{Type: "thinking", Thinking: p.Text})
		case ir.PartToolUse:
			content = append(content, toolUseBlock{
				Type:  "tool_use",
				ID:    p.ToolCallID,
				Name:  p.ToolName,
				Input: rawToolInput(p.ToolArgsJSON),
			})
		}
	}
	body, err := json.Marshal(clientMessage{
		ID:           newMessageID(),
		Type:         "message",
		Role:         "assistant",
		Model:        res.Model,
		Content:      content,
		StopReason:   finishFromIR(res.FinishReason),
		StopSequence: nil,
		Usage:        usageFromIR(res.Usage),
	})
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, err = w.Write(body)
	return err
}

type errorEnvelope struct {
	Type  string    `json:"type"` // "error"
	Error errorBody `json:"error"`
}

type errorBody struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// WriteClientError writes a non-streaming error in the anthropic envelope,
// with the error type derived from the HTTP status the client receives.
func WriteClientError(w http.ResponseWriter, status int, kind, msg string) error {
	if status == 0 {
		status = http.StatusInternalServerError
	}
	etype, message := clientErrorType(status, kind, msg)
	body, err := json.Marshal(errorEnvelope{
		Type:  "error",
		Error: errorBody{Type: etype, Message: message},
	})
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, err = w.Write(body)
	return err
}

// clientErrorType derives the anthropic error type from the HTTP status the
// client receives: the status is what the client acts on, so an upstream
// credential problem relayed as 502 is an api_error for the client, not an
// authentication_error. The kind only refines requests that were refused
// for a reason the client can act on.
func clientErrorType(status int, kind, msg string) (string, string) {
	switch kind {
	case ir.ErrContextLength:
		return "invalid_request_error", "prompt is too long for this model's context window: " + msg
	}
	switch status {
	case http.StatusBadRequest:
		return "invalid_request_error", msg
	case http.StatusUnauthorized:
		return "authentication_error", msg
	case http.StatusForbidden:
		return "permission_error", msg
	case http.StatusNotFound:
		return "not_found_error", msg
	case http.StatusRequestTimeout:
		return "timeout_error", msg
	case http.StatusRequestEntityTooLarge:
		return "request_too_large", msg
	case http.StatusTooManyRequests:
		return "rate_limit_error", msg
	case http.StatusServiceUnavailable, 529:
		return "overloaded_error", msg
	default:
		return "api_error", msg
	}
}

// ---- client-side SSE encoder ----

// ClientStreamEncoder writes anthropic SSE. The constructor only sets
// headers; message_start is written lazily on the first Emit so a request
// that fails before any output can still be answered with a plain error.
//
// message_delta is written by Close, not when the finish event arrives:
// OpenAI-protocol upstreams report usage in a chunk after their finish
// chunk, so writing the delta early would freeze usage at zero.
//
// Tool calls are buffered and each block is emitted once its arguments are
// complete. Anthropic content blocks are strictly sequential (start, deltas,
// stop), so interleaved argument fragments of parallel tool calls could not
// be streamed as they arrive.
type ClientStreamEncoder struct {
	w      http.ResponseWriter
	id     string
	model  string
	opened bool
	closed bool
	// sawError: an error event ended the message; nothing may follow it.
	sawError  bool
	blocks    int    // content blocks opened so far
	openKind  string // "", "text", "thinking"
	openIndex int

	usage     ir.Usage
	haveUsage bool
	finish    ir.Finish
	tools     toolQueue
}

// NewClientStreamEncoder prepares the SSE response headers. The stream opens
// (message_start) on the first Emit.
func NewClientStreamEncoder(w http.ResponseWriter) *ClientStreamEncoder {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	return &ClientStreamEncoder{w: w, id: newMessageID()}
}

// Emit writes one IR event in anthropic stream form. Text, thinking and
// refusal fragments are grouped into indexed content blocks; a change of
// kind closes the current block and opens the next one. Tool calls are
// buffered (see the type comment).
func (e *ClientStreamEncoder) Emit(ev ir.StreamEvent) error {
	if e.closed {
		return nil
	}
	if ev.Model != "" && !e.opened {
		e.model = ev.Model
	}
	if err := e.ensureStarted(); err != nil {
		return err
	}
	switch ev.Kind {
	case ir.EvStart:
		return nil
	case ir.EvTextDelta, ir.EvRefusalDelta:
		if e.openKind != "text" {
			if err := e.startBlock(textBlock{Type: "text"}, "text"); err != nil {
				return err
			}
		}
		return e.writeSSE("content_block_delta", contentBlockDeltaEvent{
			Type:  "content_block_delta",
			Index: e.openIndex,
			Delta: deltaPayload{Type: "text_delta", Text: ev.Text},
		})
	case ir.EvThinkingDelta:
		if e.openKind != "thinking" {
			if err := e.startBlock(thinkingBlock{Type: "thinking"}, "thinking"); err != nil {
				return err
			}
		}
		return e.writeSSE("content_block_delta", contentBlockDeltaEvent{
			Type:  "content_block_delta",
			Index: e.openIndex,
			Delta: deltaPayload{Type: "thinking_delta", Thinking: ev.Text},
		})
	case ir.EvToolStart:
		e.tools.start(ev.ToolID, ev.ToolName)
		return nil
	case ir.EvToolDelta:
		if t := e.tools.byTool(ev.ToolID); t != nil {
			t.args.WriteString(ev.Text)
		}
		return nil
	case ir.EvToolEnd:
		e.tools.end(ev.ToolID)
		return e.emitReadyTools()
	case ir.EvUsage:
		e.usage = ev.Usage
		e.haveUsage = true
		return nil
	case ir.EvFinish:
		e.finish = ev.Finish
		return nil
	case ir.EvError:
		e.sawError = true
		etype, msg := clientErrorType(errorStatus(ev.HTTPStatus), ev.ErrCode, ev.ErrMsg)
		if err := e.stopBlock(); err != nil {
			return err
		}
		return e.writeSSE("error", errorEnvelope{Type: "error", Error: errorBody{Type: etype, Message: msg}})
	}
	return nil
}

// errorStatus maps an upstream status carried by an error event to the
// status the client would have received for it.
func errorStatus(upstream int) int {
	switch {
	case upstream == 0:
		return http.StatusBadGateway
	case upstream == http.StatusUnauthorized, upstream == http.StatusForbidden, upstream == http.StatusNotFound:
		return http.StatusBadGateway
	}
	return upstream
}

// Close terminates the stream: any open block is closed, buffered tool
// calls are written, then message_delta (finish reason and the final usage)
// and message_stop. After an error event nothing is written: the error
// already ended the message for the client.
func (e *ClientStreamEncoder) Close(finish ir.Finish) error {
	if e.closed {
		return nil
	}
	if err := e.ensureStarted(); err != nil { // empty stream stays well-formed
		return err
	}
	e.closed = true
	if e.sawError {
		return nil
	}
	if err := e.stopBlock(); err != nil {
		return err
	}
	if err := e.emitReadyTools(); err != nil {
		return err
	}
	for _, t := range e.tools.remaining() {
		if err := e.emitTool(t); err != nil {
			return err
		}
	}
	e.finish = finish
	return e.writeFinal()
}

// writeFinal writes message_delta with the finish reason and the converted
// usage (zeros when the upstream never reported any — the server decides on
// fallback estimates for its ledger), then message_stop.
func (e *ClientStreamEncoder) writeFinal() error {
	u := wireUsage{}
	if e.haveUsage {
		u = usageFromIR(e.usage)
	}
	if err := e.writeSSE("message_delta", messageDeltaEvent{
		Type:  "message_delta",
		Usage: u,
		Delta: messageDeltaBody{StopReason: finishFromIR(e.finish), StopSequence: nil},
	}); err != nil {
		return err
	}
	return e.writeSSE("message_stop", messageStopEvent{Type: "message_stop"})
}

// emitReadyTools writes every buffered tool call whose arguments are
// complete, in call order.
func (e *ClientStreamEncoder) emitReadyTools() error {
	for _, t := range e.tools.ready() {
		if err := e.emitTool(t); err != nil {
			return err
		}
	}
	return nil
}

// emitTool writes one tool call as a complete content block: the block opens
// with an empty input, the full argument JSON arrives as one
// input_json_delta, and the block closes.
func (e *ClientStreamEncoder) emitTool(t *pendingTool) error {
	args := t.args.String()
	if args == "" {
		args = "{}"
	}
	if err := e.startBlock(toolUseBlock{Type: "tool_use", ID: t.id, Name: t.name, Input: json.RawMessage("{}")}, "tool_use"); err != nil {
		return err
	}
	if err := e.writeSSE("content_block_delta", contentBlockDeltaEvent{
		Type:  "content_block_delta",
		Index: e.openIndex,
		Delta: deltaPayload{Type: "input_json_delta", PartialJSON: args},
	}); err != nil {
		return err
	}
	t.done = true
	return e.stopBlock()
}

// writeSSE frames one named event, "event: <name>\ndata: <json>\n\n".
func (e *ClientStreamEncoder) writeSSE(name string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", name, data)
	return err
}

func (e *ClientStreamEncoder) ensureStarted() error {
	if e.opened {
		return nil
	}
	e.opened = true
	// The message id doubles as the request id the official API echoes back.
	e.w.Header().Set("request-id", e.id)
	return e.writeSSE("message_start", messageStartEvent{
		Type: "message_start",
		Message: startMessage{
			ID:      e.id,
			Type:    "message",
			Role:    "assistant",
			Model:   e.model,
			Content: []any{},
			// Input tokens are not known yet on a translated stream (the
			// upstream reports usage at its end); message_delta carries the
			// authoritative numbers.
			Usage: wireUsage{},
		},
	})
}

// startBlock closes any open block, then opens the next indexed one.
func (e *ClientStreamEncoder) startBlock(block any, kind string) error {
	if err := e.stopBlock(); err != nil {
		return err
	}
	e.openIndex = e.blocks
	e.blocks++
	e.openKind = kind
	return e.writeSSE("content_block_start", contentBlockStartEvent{
		Type:         "content_block_start",
		Index:        e.openIndex,
		ContentBlock: block,
	})
}

func (e *ClientStreamEncoder) stopBlock() error {
	if e.openKind == "" {
		return nil
	}
	index := e.openIndex
	e.openKind = ""
	return e.writeSSE("content_block_stop", contentBlockStopEvent{
		Type:  "content_block_stop",
		Index: index,
	})
}

// WriteClientStreamError ends an in-flight client stream with the protocol's
// own error event. It is used when the stream bytes come from the upstream
// verbatim and the gateway itself has something to report (a truncated
// stream, a lost connection); nothing may follow it.
func WriteClientStreamError(w http.ResponseWriter, status int, kind, msg string) error {
	etype, message := clientErrorType(status, kind, msg)
	body, err := json.Marshal(errorEnvelope{Type: "error", Error: errorBody{Type: etype, Message: message}})
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, err = fmt.Fprintf(w, "event: error\ndata: %s\n\n", body)
	return err
}

// ---- tool call buffering ----

// pendingTool is a tool call whose content block has not been written yet.
type pendingTool struct {
	id, name string
	args     strings.Builder
	closed   bool // arguments complete (tool end seen)
	done     bool // content block written
}

// toolQueue buffers tool calls in arrival order. Fragments are routed by
// tool id so interleaved parallel calls never mix their arguments.
type toolQueue struct {
	order []*pendingTool
}

func (q *toolQueue) start(id, name string) *pendingTool {
	if id == "" {
		id = newToolUseID()
	}
	t := &pendingTool{id: id, name: name}
	q.order = append(q.order, t)
	return t
}

// byTool finds the tool call an event belongs to: by id, and when the event
// carries none, the single call still collecting arguments.
func (q *toolQueue) byTool(id string) *pendingTool {
	if id != "" {
		for _, t := range q.order {
			if t.id == id && !t.done {
				return t
			}
		}
		return nil
	}
	var open *pendingTool
	for _, t := range q.order {
		if !t.closed && !t.done {
			if open != nil {
				return nil // ambiguous: several calls are collecting
			}
			open = t
		}
	}
	return open
}

func (q *toolQueue) end(id string) {
	if t := q.byTool(id); t != nil {
		t.closed = true
	}
}

// ready returns the tool calls at the head of the queue whose arguments are
// complete; blocks are written in call order, so a later complete call waits
// for an earlier unfinished one.
func (q *toolQueue) ready() []*pendingTool {
	var out []*pendingTool
	for _, t := range q.order {
		if t.done || !t.closed {
			break
		}
		out = append(out, t)
	}
	return out
}

// remaining returns every tool call whose block has not been written, in
// call order, finished or not.
func (q *toolQueue) remaining() []*pendingTool {
	var out []*pendingTool
	for _, t := range q.order {
		if !t.done {
			out = append(out, t)
		}
	}
	return out
}

// ---- stream wire event shapes ----

type messageStartEvent struct {
	Type    string       `json:"type"`
	Message startMessage `json:"message"`
}

type startMessage struct {
	ID      string    `json:"id"`
	Type    string    `json:"type"`
	Role    string    `json:"role"`
	Model   string    `json:"model"`
	Content []any     `json:"content"`
	Usage   wireUsage `json:"usage"`
}

type contentBlockStartEvent struct {
	Type         string `json:"type"`
	Index        int    `json:"index"`
	ContentBlock any    `json:"content_block"`
}

type contentBlockDeltaEvent struct {
	Type  string       `json:"type"`
	Index int          `json:"index"`
	Delta deltaPayload `json:"delta"`
}

type deltaPayload struct {
	Type        string `json:"type"` // "text_delta" | "thinking_delta" | "input_json_delta"
	Text        string `json:"text,omitempty"`
	Thinking    string `json:"thinking,omitempty"`
	PartialJSON string `json:"partial_json,omitempty"`
}

type contentBlockStopEvent struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
}

type messageDeltaEvent struct {
	Type  string           `json:"type"`
	Usage wireUsage        `json:"usage"`
	Delta messageDeltaBody `json:"delta"`
}

type messageDeltaBody struct {
	StopReason   string  `json:"stop_reason"`
	StopSequence *string `json:"stop_sequence"`
}

type messageStopEvent struct {
	Type string `json:"type"`
}
