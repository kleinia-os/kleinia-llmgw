package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"kleinia.io/llmgw/internal/ir"
)

// CheckCrossProtocol reports why req cannot be translated to the Anthropic
// Messages protocol; nil when it can. Structured output is the one IR
// feature with no Anthropic spelling besides what req.Unsupported already
// lists.
func CheckCrossProtocol(req ir.Request) error {
	if err := req.UnsupportedErr("Anthropic Messages"); err != nil {
		return err
	}
	if req.ResponseFormat != nil {
		return errors.New("response_format has no Anthropic Messages equivalent: structured output needs an OpenAI-protocol upstream")
	}
	return nil
}

// BuildUpstreamRequest builds the outbound POST {baseURL}/messages request
// with anthropic auth headers set. model is the concrete upstream model name
// (the client alias is already resolved by the router).
func BuildUpstreamRequest(ctx context.Context, baseURL, apiKey, model string, req ir.Request, stream bool) (*http.Request, error) {
	body, err := marshalUpstreamBody(model, req, stream)
	if err != nil {
		return nil, fmt.Errorf("anthropic: build upstream body: %w", err)
	}
	return newUpstreamRequest(ctx, baseURL, apiKey, body, stream)
}

// BuildUpstreamRequestRaw builds the request for a client that already
// speaks Anthropic Messages: body is the client's JSON with only three
// fields rewritten — model, stream, and max_tokens when the client omitted
// it (the spec requires it; 4096 is the gateway's default). Everything else
// (cache_control, thinking signatures, server tools, metadata) is forwarded
// as the client wrote it.
func BuildUpstreamRequestRaw(ctx context.Context, baseURL, apiKey, model string, body []byte, stream bool) (*http.Request, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return nil, errors.New("anthropic: request body must be a JSON object")
	}
	set := func(key string, v any) {
		b, _ := json.Marshal(v)
		obj[key] = b
	}
	set("model", model)
	set("stream", stream)
	if raw, ok := obj["max_tokens"]; !ok || string(raw) == "null" {
		set("max_tokens", defaultMaxTokens)
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil, err
	}
	return newUpstreamRequest(ctx, baseURL, apiKey, out, stream)
}

func newUpstreamRequest(ctx context.Context, baseURL, apiKey string, body []byte, stream bool) (*http.Request, error) {
	url := strings.TrimRight(baseURL, "/") + "/messages"
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	h := hreq.Header
	h.Set("Content-Type", "application/json")
	h.Set("Accept", "application/json")
	if stream {
		h.Set("Accept", "text/event-stream")
	}
	h.Set("x-api-key", apiKey)
	// new-api upstreams do not enforce the version header, but real Anthropic does.
	h.Set("anthropic-version", anthropicVersion)
	return hreq, nil
}

// upstreamBody is the outbound request body of a translated call.
type upstreamBody struct {
	Model         string              `json:"model"`
	System        string              `json:"system,omitempty"`
	Messages      []upstreamMessage   `json:"messages"`
	MaxTokens     int64               `json:"max_tokens"`
	StopSequences []string            `json:"stop_sequences,omitempty"`
	Temperature   *float64            `json:"temperature,omitempty"`
	TopP          *float64            `json:"top_p,omitempty"`
	TopK          *int64              `json:"top_k,omitempty"`
	Tools         []wireTool          `json:"tools,omitempty"`
	ToolChoice    *upstreamToolChoice `json:"tool_choice,omitempty"`
	Stream        bool                `json:"stream,omitempty"`
}

type upstreamMessage struct {
	Role    string `json:"role"` // "user" | "assistant"
	Content []any  `json:"content"`
}

type upstreamToolChoice struct {
	Type string `json:"type"`           // "auto" | "any" | "tool"
	Name string `json:"name,omitempty"` // only for "tool"
}

func marshalUpstreamBody(model string, req ir.Request, stream bool) ([]byte, error) {
	if req.ResponseFormat != nil {
		// The server refuses such requests before routing (CheckCrossProtocol);
		// a build that still sees one must not drop it silently.
		return nil, errors.New("response_format cannot be translated to the Anthropic Messages protocol")
	}
	msgs, system := upstreamMessages(req.Messages)
	if len(msgs) == 0 {
		return nil, errors.New("no user/assistant messages to send")
	}
	body := upstreamBody{
		Model:         model,
		Messages:      msgs,
		MaxTokens:     req.Sampling.MaxTokens,
		StopSequences: req.Sampling.Stop,
		Temperature:   req.Sampling.Temperature,
		TopP:          req.Sampling.TopP,
		TopK:          req.Sampling.TopK,
		Stream:        stream,
	}
	// max_tokens is required by the anthropic spec; the parser defaults
	// missing values to 4096, this catches hand-built IR too.
	if body.MaxTokens <= 0 {
		body.MaxTokens = defaultMaxTokens
	}
	if len(system) > 0 {
		body.System = strings.Join(system, "\n")
	}
	// tool_choice "none" has no anthropic spelling: honoring it means the
	// model gets no tools at all, so it cannot call one.
	//
	// A client tool is sent without a "type": the optional "custom" stamp
	// makes some OpenAI-compatible gateways drop every tool that carries it,
	// leaving the model without any.
	none := req.ToolChoice != nil && req.ToolChoice.Type == ir.ToolChoiceNone
	if !none {
		for _, t := range req.Tools {
			if t.Name == "" {
				continue
			}
			body.Tools = append(body.Tools, wireTool{
				Name:        t.Name,
				Description: t.Description,
				InputSchema: t.ParametersJSON,
			})
		}
		if tc := req.ToolChoice; tc != nil {
			switch tc.Type {
			case ir.ToolChoiceAuto:
				body.ToolChoice = &upstreamToolChoice{Type: "auto"}
			case ir.ToolChoiceRequired: // anthropic spells "required" as "any"
				body.ToolChoice = &upstreamToolChoice{Type: "any"}
			case ir.ToolChoiceNamed:
				body.ToolChoice = &upstreamToolChoice{Type: "tool", Name: tc.Name}
			}
		}
	}
	return json.Marshal(body)
}

// upstreamMessages reassembles IR messages into anthropic messages:
// RoleSystem texts are collected for the top-level system field, RoleTool
// messages are merged back into the next user message as leading tool_result
// blocks (a trailing RoleTool with no following user turn gets its own user
// message), refusal parts become text blocks, and assistant thinking parts
// are dropped — they cannot be replayed without a cryptographic signature,
// which the issuing upstream attaches only to its own output.
func upstreamMessages(msgs []ir.Message) ([]upstreamMessage, []string) {
	var out []upstreamMessage
	var system []string
	var pendingTools []any
	for _, m := range msgs {
		switch m.Role {
		case ir.RoleSystem:
			for _, p := range m.Content {
				if p.Type == ir.PartText && p.Text != "" {
					system = append(system, p.Text)
				}
			}
		case ir.RoleTool:
			for _, p := range m.Content {
				if p.Type == ir.PartToolResult {
					pendingTools = append(pendingTools, toolResultBlock{
						Type:      "tool_result",
						ToolUseID: p.ToolCallID,
						Content:   p.ToolOutput,
						IsError:   p.IsError,
					})
				}
			}
		default:
			role := "user"
			if m.Role == ir.RoleAssistant {
				role = "assistant"
			}
			var blocks []any
			if role == "user" && len(pendingTools) > 0 {
				blocks = append(blocks, pendingTools...)
				pendingTools = nil
			}
			for _, p := range m.Content {
				switch p.Type {
				case ir.PartText, ir.PartRefusal:
					blocks = append(blocks, textBlock{Type: "text", Text: p.Text})
				case ir.PartImage:
					if blk, ok := imageBlockFromURL(p.ImageURL); ok {
						blocks = append(blocks, blk)
					}
				case ir.PartToolUse:
					blocks = append(blocks, toolUseBlock{
						Type:  "tool_use",
						ID:    p.ToolCallID,
						Name:  p.ToolName,
						Input: rawToolInput(p.ToolArgsJSON),
					})
				case ir.PartToolResult:
					blocks = append(blocks, toolResultBlock{
						Type:      "tool_result",
						ToolUseID: p.ToolCallID,
						Content:   p.ToolOutput,
						IsError:   p.IsError,
					})
				case ir.PartThinking:
					// dropped: not replayable without a signature
				}
			}
			if len(blocks) == 0 {
				continue
			}
			out = append(out, upstreamMessage{Role: role, Content: blocks})
		}
	}
	if len(pendingTools) > 0 {
		out = append(out, upstreamMessage{Role: "user", Content: pendingTools})
	}
	return out, system
}

// imageBlockFromURL converts an IR image part back into an anthropic image
// block: data: URLs become base64 sources, http(s) URLs become url sources.
func imageBlockFromURL(url string) (imageBlock, bool) {
	if rest, ok := strings.CutPrefix(url, "data:"); ok {
		const marker = ";base64,"
		if m := strings.Index(rest, marker); m >= 0 {
			media, b64 := rest[:m], rest[m+len(marker):]
			if media != "" && b64 != "" {
				return imageBlock{
					Type:   "image",
					Source: imageSource{Type: "base64", MediaType: media, Data: b64},
				}, true
			}
		}
		return imageBlock{}, false
	}
	if strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") {
		return imageBlock{Type: "image", Source: imageSource{Type: "url", URL: url}}, true
	}
	return imageBlock{}, false
}

// ParseUpstreamBody parses a complete non-streaming upstream response body.
// Error bodies (both envelopes the upstream emits — the OpenAI-style
// {"error":{...}} and the official {"type":"error",...}) and 2xx bodies that
// are not a message return *ir.UpstreamError; an upstream answering 200 with
// something else is broken, not empty.
func ParseUpstreamBody(body []byte) (ir.Response, error) {
	var envelope struct {
		Type       string          `json:"type"`
		Error      json.RawMessage `json:"error"`
		Model      string          `json:"model"`
		Content    json.RawMessage `json:"content"`
		StopReason string          `json:"stop_reason"`
		Usage      *upstreamUsage  `json:"usage"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return ir.Response{}, &ir.UpstreamError{Kind: ir.ErrUpstream, Status: http.StatusBadGateway,
			Message: "anthropic: upstream body is not JSON"}
	}
	if (len(envelope.Error) > 0 && string(envelope.Error) != "null") || envelope.Type == "error" {
		return ir.Response{}, upstreamErrorFromBody(envelope.Error)
	}
	if envelope.Type != "message" || envelope.Content == nil {
		return ir.Response{}, &ir.UpstreamError{Kind: ir.ErrUpstream, Status: http.StatusBadGateway,
			Message: fmt.Sprintf("anthropic: upstream body is not a message (type %q)", envelope.Type)}
	}
	res := ir.Response{
		Model:        envelope.Model,
		Content:      partsFromBlocks(envelope.Content),
		FinishReason: finishToIR(envelope.StopReason),
	}
	if envelope.Usage != nil {
		res.Usage = envelope.Usage.toIR()
	}
	return res, nil
}

// partsFromBlocks converts anthropic content blocks (or a bare string) into
// IR parts. Block types with no IR spelling (server tool blocks, images in
// assistant output) are left out: a translated request cannot have asked for
// them.
func partsFromBlocks(raw json.RawMessage) []ir.Part {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if s, ok := contentString(raw); ok {
		return []ir.Part{{Type: ir.PartText, Text: s}}
	}
	var blocks []wireBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil
	}
	parts := make([]ir.Part, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case "text":
			parts = append(parts, ir.Part{Type: ir.PartText, Text: b.Text})
		case "thinking":
			parts = append(parts, ir.Part{Type: ir.PartThinking, Text: b.Thinking})
		case "tool_use":
			parts = append(parts, ir.Part{
				Type:         ir.PartToolUse,
				ToolCallID:   b.ID,
				ToolName:     b.Name,
				ToolArgsJSON: compactArgs(b.Input),
			})
		}
	}
	return parts
}

// upstreamErrorFromBody classifies an error envelope into *ir.UpstreamError.
// the upstream's anthropic endpoint answers with the OpenAI-style envelope whose
// type is always "new_api_error", so the real class is recovered from the
// message text; the official anthropic error types are mapped directly.
func upstreamErrorFromBody(raw json.RawMessage) *ir.UpstreamError {
	var inner struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Code    any    `json:"code"`
	}
	_ = json.Unmarshal(raw, &inner)
	code, _ := inner.Code.(string)
	msg := inner.Message
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
	}
	return classifyUpstreamError(inner.Type, code, msg)
}

func classifyUpstreamError(etype, code, message string) *ir.UpstreamError {
	switch {
	case strings.Contains(message, "无效的令牌"):
		return &ir.UpstreamError{Status: http.StatusUnauthorized, Kind: ir.ErrInvalidKey, Message: message}
	case strings.Contains(message, "无权访问模型"):
		// the upstream merges "model unknown" and "token lacks access" into one 403;
		// both are key problems from the gateway's point of view.
		return &ir.UpstreamError{Status: http.StatusForbidden, Kind: ir.ErrInvalidKey, Message: message}
	case strings.Contains(message, "is required"),
		strings.Contains(message, "invalid JSON"),
		strings.Contains(message, "无效的请求"):
		return &ir.UpstreamError{Status: http.StatusBadRequest, Kind: ir.ErrUpstream, Message: message}
	}
	if code == "context_length_exceeded" || contextLengthMessage(message) {
		return &ir.UpstreamError{Status: http.StatusBadRequest, Kind: ir.ErrContextLength, Message: message}
	}
	switch etype {
	case "authentication_error":
		return &ir.UpstreamError{Status: http.StatusUnauthorized, Kind: ir.ErrInvalidKey, Message: message}
	case "permission_error":
		return &ir.UpstreamError{Status: http.StatusForbidden, Kind: ir.ErrInvalidKey, Message: message}
	case "rate_limit_error":
		return &ir.UpstreamError{Status: http.StatusTooManyRequests, Kind: ir.ErrRateLimited, Message: message}
	case "not_found_error":
		return &ir.UpstreamError{Status: http.StatusNotFound, Kind: ir.ErrNotFound, Message: message}
	case "invalid_request_error":
		return &ir.UpstreamError{Status: http.StatusBadRequest, Kind: ir.ErrUpstream, Message: message}
	case "overloaded_error":
		return &ir.UpstreamError{Status: 529, Kind: ir.ErrUpstream, Message: message}
	case "api_error":
		return &ir.UpstreamError{Status: http.StatusInternalServerError, Kind: ir.ErrUpstream, Message: message}
	case "timeout_error":
		return &ir.UpstreamError{Status: http.StatusGatewayTimeout, Kind: ir.ErrUpstream, Message: message}
	}
	// Unknown envelope: assume a transient gateway problem; the server
	// overrides the status from the real HTTP response anyway.
	return &ir.UpstreamError{Status: http.StatusBadGateway, Kind: ir.ErrUpstream, Message: message}
}

// contextLengthMessage recognizes token-length complaints in either
// language; the upstream relays its provider's text verbatim.
func contextLengthMessage(msg string) bool {
	m := strings.ToLower(msg)
	for _, hint := range []string{
		"context length", "context window", "maximum context",
		"too long", "too many tokens", "token limit",
	} {
		if strings.Contains(m, hint) {
			return true
		}
	}
	return false
}

// ---- upstream SSE parser ----

// streamUsage is a usage object as it appears on the wire, field presence
// preserved: message_start reports input-side counts, message_delta carries
// the cumulative output count, and either may carry cache and reasoning
// details.
type streamUsage struct {
	InputTokens              *int64 `json:"input_tokens"`
	OutputTokens             *int64 `json:"output_tokens"`
	CacheCreationInputTokens *int64 `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     *int64 `json:"cache_read_input_tokens"`
	BillingUsage             *struct {
		OpenAIUsage *struct {
			CompletionTokensDetails *struct {
				ReasoningTokens int64 `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"openai_usage"`
	} `json:"billing_usage"`
}

// merge folds the reported fields into u; fields the object does not carry
// keep their previous value.
func (s *streamUsage) merge(u *ir.Usage) {
	if s.InputTokens != nil {
		// anthropic input_tokens excludes cache reads; IR includes them.
		u.InputTokens = *s.InputTokens
		if s.CacheReadInputTokens != nil {
			u.InputTokens += *s.CacheReadInputTokens
		}
	}
	if s.OutputTokens != nil {
		u.OutputTokens = *s.OutputTokens
	}
	if s.CacheCreationInputTokens != nil {
		u.CacheWriteTokens = *s.CacheCreationInputTokens
	}
	if s.CacheReadInputTokens != nil && s.InputTokens != nil {
		u.CacheReadTokens = *s.CacheReadInputTokens
	}
	if s.BillingUsage != nil && s.BillingUsage.OpenAIUsage != nil && s.BillingUsage.OpenAIUsage.CompletionTokensDetails != nil {
		u.ReasoningTokens = s.BillingUsage.OpenAIUsage.CompletionTokensDetails.ReasoningTokens
	}
}

// UpstreamStreamParser converts an anthropic SSE stream into IR events.
// The canonical chain is message_start → (content_block_start → deltas →
// content_block_stop)×N → message_delta (cumulative usage + stop_reason) →
// message_stop. Usage is merged across message_start and message_delta and
// reported after each of them, so a message_delta that carries only
// output_tokens still leaves the input counts from message_start intact.
type UpstreamStreamParser struct {
	usage     ir.Usage
	haveUsage bool
	blocks    map[int]*streamBlock
	finished  bool
}

type streamBlock struct {
	kind     string // "text" | "thinking" | "tool_use" | other
	toolID   string
	toolName string
	// input is the complete argument object a tool_use block may arrive
	// with instead of input_json_delta fragments.
	input  string
	deltas int
}

func NewUpstreamStreamParser() *UpstreamStreamParser {
	return &UpstreamStreamParser{blocks: make(map[int]*streamBlock)}
}

// Finished reports whether message_stop or an error event ended the stream.
func (p *UpstreamStreamParser) Finished() bool { return p.finished }

// Event consumes one complete upstream SSE event. name is the event: field
// ("" when the upstream omits it and puts the type in the data); data is the
// event's JSON payload. Malformed payloads are an error: a stream that stops
// making sense must not be forwarded or re-encoded as if it were fine. Once
// the message ended (message_stop or an error event) everything after it is
// ignored, so a stray keep-alive or byte cannot spoil a complete message.
func (p *UpstreamStreamParser) Event(name, data string) ([]ir.StreamEvent, error) {
	if p.finished {
		return nil, nil // the message ended; whatever follows is not part of it
	}
	data = strings.TrimSpace(data)
	if data == "" {
		return nil, nil
	}
	if data == "[DONE]" {
		p.finished = true
		return nil, nil
	}
	var frame struct {
		Type    string `json:"type"`
		Message *struct {
			Model string       `json:"model"`
			Usage *streamUsage `json:"usage"`
		} `json:"message"`
		Index        int             `json:"index"` // content_block_*
		ContentBlock json.RawMessage `json:"content_block"`
		Delta        *struct {
			Type        string  `json:"type"`
			Text        string  `json:"text"`
			Thinking    string  `json:"thinking"`
			PartialJSON string  `json:"partial_json"`
			StopReason  *string `json:"stop_reason"`
		} `json:"delta"`
		Usage *streamUsage `json:"usage"` // message_delta (cumulative)
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(data), &frame); err != nil {
		return nil, fmt.Errorf("anthropic: malformed stream event: %w", err)
	}
	etype := frame.Type
	if etype == "" {
		etype = name
	}
	switch etype {
	case "message_start":
		if frame.Message == nil {
			return nil, nil
		}
		var out []ir.StreamEvent
		if frame.Message.Model != "" {
			out = append(out, ir.StreamEvent{Kind: ir.EvStart, Model: frame.Message.Model})
		}
		if frame.Message.Usage != nil {
			p.usage = ir.Usage{}
			frame.Message.Usage.merge(&p.usage)
			p.haveUsage = true
			out = append(out, ir.StreamEvent{Kind: ir.EvUsage, Usage: p.usage})
		}
		return out, nil
	case "content_block_start":
		var blk struct {
			Type  string          `json:"type"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		}
		if err := json.Unmarshal(frame.ContentBlock, &blk); err != nil {
			return nil, fmt.Errorf("anthropic: malformed content_block_start: %w", err)
		}
		sb := &streamBlock{kind: blk.Type, toolID: blk.ID, toolName: blk.Name}
		if blk.Type == "tool_use" {
			sb.input = compactArgs(blk.Input)
		}
		p.blocks[frame.Index] = sb
		if blk.Type == "tool_use" {
			id := blk.ID
			if id == "" {
				id = newToolUseID()
				sb.toolID = id
			}
			return []ir.StreamEvent{{Kind: ir.EvToolStart, ToolID: id, ToolName: blk.Name}}, nil
		}
		return nil, nil
	case "content_block_delta":
		if frame.Delta == nil {
			return nil, nil
		}
		switch frame.Delta.Type {
		case "text_delta":
			return []ir.StreamEvent{{Kind: ir.EvTextDelta, Text: frame.Delta.Text}}, nil
		case "thinking_delta":
			return []ir.StreamEvent{{Kind: ir.EvThinkingDelta, Text: frame.Delta.Thinking}}, nil
		case "input_json_delta":
			if blk := p.blocks[frame.Index]; blk != nil && blk.kind == "tool_use" {
				blk.deltas++
				return []ir.StreamEvent{{Kind: ir.EvToolDelta, ToolID: blk.toolID, Text: frame.Delta.PartialJSON}}, nil
			}
			return nil, nil
		default: // signature_delta and future kinds
			return nil, nil
		}
	case "content_block_stop":
		blk := p.blocks[frame.Index]
		delete(p.blocks, frame.Index)
		if blk == nil || blk.kind != "tool_use" {
			return nil, nil
		}
		var out []ir.StreamEvent
		// A tool call whose arguments came whole in content_block_start and
		// never as fragments: deliver them now, before the call closes.
		if blk.deltas == 0 && blk.input != "" && blk.input != "{}" {
			out = append(out, ir.StreamEvent{Kind: ir.EvToolDelta, ToolID: blk.toolID, Text: blk.input})
		}
		return append(out, ir.StreamEvent{Kind: ir.EvToolEnd, ToolID: blk.toolID}), nil
	case "message_delta":
		var out []ir.StreamEvent
		if frame.Usage != nil {
			frame.Usage.merge(&p.usage)
			p.haveUsage = true
			out = append(out, ir.StreamEvent{Kind: ir.EvUsage, Usage: p.usage})
		}
		if frame.Delta != nil && frame.Delta.StopReason != nil {
			out = append(out, ir.StreamEvent{Kind: ir.EvFinish, Finish: finishToIR(*frame.Delta.StopReason)})
		}
		return out, nil
	case "message_stop":
		p.finished = true
		return nil, nil
	case "error":
		p.finished = true
		if frame.Error == nil {
			return nil, errors.New("anthropic: error event without an error object")
		}
		ue := classifyUpstreamError(frame.Error.Type, "", frame.Error.Message)
		return []ir.StreamEvent{{
			Kind:       ir.EvError,
			ErrCode:    ue.Kind,
			ErrMsg:     ue.Message,
			HTTPStatus: ue.Status,
		}}, nil
	default: // ping and future event kinds
		return nil, nil
	}
}
