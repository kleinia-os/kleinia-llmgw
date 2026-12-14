package openairesponses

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

// ---- outbound request building ----

// CheckCrossProtocol reports whether req translates into the Responses
// protocol: it fails only on the features listed in req.Unsupported.
// Sampling.Stop, Seed and TopK have no Responses spelling and are simply not
// sent, so they never block translation.
func CheckCrossProtocol(req ir.Request) error {
	return req.UnsupportedErr("OpenAI Responses")
}

// upstreamBody is the outbound /responses request body this codec serializes
// from the IR.
type upstreamBody struct {
	Model           string       `json:"model"`
	Instructions    string       `json:"instructions,omitempty"`
	Input           []any        `json:"input"`
	MaxOutputTokens int64        `json:"max_output_tokens,omitempty"` // 0 = unset: official spec makes it optional, the upstream accepts omission
	Temperature     *float64     `json:"temperature,omitempty"`
	TopP            *float64     `json:"top_p,omitempty"`
	Reasoning       *upReasoning `json:"reasoning,omitempty"`
	Text            *upText      `json:"text,omitempty"`
	Tools           []upFnDef    `json:"tools,omitempty"`
	ToolChoice      any          `json:"tool_choice,omitempty"` // "auto" | "none" | "required" or {"type":"function","name":...}
	Stream          bool         `json:"stream,omitempty"`
}

type upReasoning struct {
	Effort string `json:"effort"`
}

type upText struct {
	Format *upResponseFormat `json:"format"`
}

// upResponseFormat is the flat Responses spelling of a response format.
type upResponseFormat struct {
	Type   string          `json:"type"` // "json_object" | "json_schema"
	Name   string          `json:"name,omitempty"`
	Strict *bool           `json:"strict,omitempty"`
	Schema json.RawMessage `json:"schema,omitempty"`
}

// newUpResponseFormat renders an IR response format in the flat Responses
// shape. The result is nil when there is no format to send (none requested,
// or plain text). A format the Responses protocol cannot spell — an unknown
// type, or json_schema without name or schema — is an error.
func newUpResponseFormat(rf *ir.ResponseFormat) (*upResponseFormat, error) {
	if rf == nil || rf.Type == "" || rf.Type == "text" {
		return nil, nil
	}
	switch rf.Type {
	case "json_object":
		return &upResponseFormat{Type: rf.Type}, nil
	case "json_schema":
		if rf.Name == "" || isNull(rf.Schema) {
			return nil, errors.New("responses: json_schema response format requires name and schema")
		}
		return &upResponseFormat{Type: rf.Type, Name: rf.Name, Strict: rf.Strict, Schema: rf.Schema}, nil
	default:
		return nil, fmt.Errorf("responses: response format type %q has no OpenAI Responses spelling", rf.Type)
	}
}

type upFnDef struct {
	Type        string          `json:"type"` // "function" (flat Responses format)
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

type upNamedToolChoice struct {
	Type string `json:"type"` // "function"
	Name string `json:"name"`
}

type upInputPart struct {
	Type     string `json:"type"` // input_text | output_text | refusal | input_image
	Text     string `json:"text,omitempty"`
	Refusal  string `json:"refusal,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

type upMessageItem struct {
	Type    string        `json:"type"` // "message"
	Role    string        `json:"role"`
	Content []upInputPart `json:"content"`
}

type upFunctionCallItem struct {
	Type      string `json:"type"` // "function_call"
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type upFunctionCallOutputItem struct {
	Type   string `json:"type"` // "function_call_output"
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

// BuildUpstreamRequest builds the outbound POST {baseURL}/responses request
// with Bearer auth for a request translated from another protocol. model is
// the concrete upstream model name (the client alias is already resolved by
// the router).
func BuildUpstreamRequest(ctx context.Context, baseURL, apiKey, model string, req ir.Request, stream bool) (*http.Request, error) {
	items, instructions := upstreamInput(req.Messages)
	if len(items) == 0 {
		return nil, errors.New("responses: no input items to send")
	}
	format, err := newUpResponseFormat(req.ResponseFormat)
	if err != nil {
		return nil, err
	}
	body := upstreamBody{
		Model:           model,
		Instructions:    strings.Join(instructions, "\n"),
		Input:           items,
		MaxOutputTokens: req.Sampling.MaxTokens,
		Temperature:     req.Sampling.Temperature,
		TopP:            req.Sampling.TopP,
		Stream:          stream,
	}
	if req.Sampling.ReasoningEffort != "" {
		body.Reasoning = &upReasoning{Effort: req.Sampling.ReasoningEffort}
	}
	if format != nil {
		body.Text = &upText{Format: format}
	}
	for _, t := range req.Tools {
		if t.Name == "" {
			continue
		}
		body.Tools = append(body.Tools, upFnDef{
			Type: "function", Name: t.Name, Description: t.Description,
			Parameters: t.ParametersJSON, Strict: t.Strict,
		})
	}
	switch {
	case req.ToolChoice == nil:
	case req.ToolChoice.Type == ir.ToolChoiceNamed:
		body.ToolChoice = upNamedToolChoice{Type: "function", Name: req.ToolChoice.Name}
	default: // auto / none / required share the Responses spellings
		body.ToolChoice = string(req.ToolChoice.Type)
	}

	b, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("responses: build upstream body: %w", err)
	}
	return newUpstreamRequest(ctx, baseURL, apiKey, stream, b)
}

// BuildUpstreamRequestRaw builds the outbound POST {baseURL}/responses request
// with Bearer auth for a client that speaks the Responses protocol itself.
// body is the client's original request object with only two members
// rewritten: model becomes the concrete upstream model name and stream the
// given flag (both are always present in the result). Every other member is
// carried to the upstream as sent — the object is re-encoded with sorted keys
// and compact whitespace, but no member is dropped or altered.
func BuildUpstreamRequestRaw(ctx context.Context, baseURL, apiKey, model string, body []byte, stream bool) (*http.Request, error) {
	obj, err := decodeObject(body)
	if err != nil {
		return nil, err
	}
	modelJSON, err := json.Marshal(model)
	if err != nil {
		return nil, fmt.Errorf("responses: encode model: %w", err)
	}
	streamJSON, err := json.Marshal(stream)
	if err != nil {
		return nil, fmt.Errorf("responses: encode stream: %w", err)
	}
	obj["model"] = modelJSON
	obj["stream"] = streamJSON

	var buf bytes.Buffer
	// No HTML escaping: the client's strings must reach the upstream byte for byte.
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return nil, fmt.Errorf("responses: build upstream body: %w", err)
	}
	return newUpstreamRequest(ctx, baseURL, apiKey, stream, bytes.TrimRight(buf.Bytes(), "\n"))
}

// newUpstreamRequest assembles the outbound POST {baseURL}/responses with
// Bearer auth; stream selects the Accept header.
func newUpstreamRequest(ctx context.Context, baseURL, apiKey string, stream bool, body []byte) (*http.Request, error) {
	url := strings.TrimRight(baseURL, "/") + "/responses"
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	h := hreq.Header
	h.Set("Content-Type", "application/json")
	if stream {
		h.Set("Accept", "text/event-stream")
	} else {
		h.Set("Accept", "application/json")
	}
	h.Set("Authorization", "Bearer "+apiKey)
	return hreq, nil
}

// upstreamInput flattens IR messages into Responses input items and collects
// system texts for the top-level instructions field. IR message order is
// preserved, so a PartToolUse item always lands directly before the
// function_call_output item carrying its result. Assistant PartThinking is
// dropped: the upstream produces no reasoning signatures, so replaying the raw text
// would be rejected or poison the next turn. A PartRefusal becomes a refusal
// content part of the message.
func upstreamInput(msgs []ir.Message) ([]any, []string) {
	var items []any
	var system []string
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
				if p.Type != ir.PartToolResult {
					continue
				}
				items = append(items, upFunctionCallOutputItem{
					Type: "function_call_output", CallID: p.ToolCallID, Output: p.ToolOutput,
				})
			}
		case ir.RoleAssistant:
			var parts []upInputPart
			var calls []any
			for _, p := range m.Content {
				switch p.Type {
				case ir.PartThinking:
					// dropped: not replayable without a signature
				case ir.PartText:
					if p.Text != "" {
						parts = append(parts, upInputPart{Type: "output_text", Text: p.Text})
					}
				case ir.PartRefusal:
					parts = append(parts, upInputPart{Type: "refusal", Refusal: p.Text})
				case ir.PartImage:
					parts = append(parts, upInputPart{Type: "input_image", ImageURL: p.ImageURL})
				case ir.PartToolUse:
					calls = append(calls, upFunctionCallItem{
						Type: "function_call", CallID: p.ToolCallID,
						Name: p.ToolName, Arguments: p.ToolArgsJSON,
					})
				}
			}
			if len(parts) > 0 {
				items = append(items, upMessageItem{Type: "message", Role: "assistant", Content: parts})
			}
			items = append(items, calls...)
		default: // user and pass-through roles
			role := m.Role
			if role == "" {
				role = ir.RoleUser
			}
			var parts []upInputPart
			for _, p := range m.Content {
				switch p.Type {
				case ir.PartText:
					if p.Text != "" {
						parts = append(parts, upInputPart{Type: "input_text", Text: p.Text})
					}
				case ir.PartRefusal:
					parts = append(parts, upInputPart{Type: "refusal", Refusal: p.Text})
				case ir.PartImage:
					parts = append(parts, upInputPart{Type: "input_image", ImageURL: p.ImageURL})
				}
			}
			if len(parts) > 0 {
				items = append(items, upMessageItem{Type: "message", Role: string(role), Content: parts})
			}
		}
	}
	return items, system
}

// ---- inbound response body parsing ----

type upUsage struct {
	InputTokens        int64 `json:"input_tokens"`
	OutputTokens       int64 `json:"output_tokens"`
	InputTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

// toIR normalizes wire usage: input_tokens (cache-inclusive) → InputTokens,
// cached_tokens → CacheReadTokens, output_tokens (reasoning-inclusive) →
// OutputTokens, reasoning_tokens → ReasoningTokens. total_tokens is ignored
// (it is always input+output).
func (u *upUsage) toIR() ir.Usage {
	if u == nil {
		return ir.Usage{}
	}
	out := ir.Usage{InputTokens: u.InputTokens, OutputTokens: u.OutputTokens}
	if u.InputTokensDetails != nil {
		out.CacheReadTokens = u.InputTokensDetails.CachedTokens
	}
	if u.OutputTokensDetails != nil {
		out.ReasoningTokens = u.OutputTokensDetails.ReasoningTokens
	}
	return out
}

// upOutputItem is one item of a response's output array; the members that
// apply depend on Type.
type upOutputItem struct {
	Type string `json:"type"`
	// reasoning: the summary texts
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
	// reasoning: reasoning_text parts (some upstreams put the reasoning here
	// instead of a summary; encrypted parts carry no text); message:
	// output_text and refusal parts
	Content []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
	// function_call
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type upResponse struct {
	ID                string          `json:"id"`
	Object            string          `json:"object"`
	Type              string          `json:"type"` // used instead of object as the discriminator by some upstreams
	Model             string          `json:"model"`
	Status            string          `json:"status"`
	Error             json.RawMessage `json:"error"`
	NewAPIError       json.RawMessage `json:"new_api_error"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Output []upOutputItem `json:"output"`
	Usage  *upUsage       `json:"usage"`
}

// ParseUpstreamBody parses a complete non-streaming upstream body.
//
// Error bodies (the new-api envelope {"error":{...}} / {"new_api_error":{...}} the upstream
// emits, or status:"failed" responses) return *ir.UpstreamError with the best
// Kind/status guess from the envelope text; the server stamps the real HTTP
// status over it. A body that is not a response object — valid JSON of
// another shape, no output array, or an object/type discriminator other than
// "response" — returns an *ir.UpstreamError with Status 0.
func ParseUpstreamBody(body []byte) (ir.Response, error) {
	var r upResponse
	if err := json.Unmarshal(body, &r); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) {
			return ir.Response{}, notAResponseError(body)
		}
		return ir.Response{}, unparseableUpstreamError(body, err)
	}
	if !isNull(r.Error) || !isNull(r.NewAPIError) || r.Status == "failed" {
		ue := classifyEnvelope(firstRaw(r.Error, r.NewAPIError))
		if ue == nil {
			ue = unparseableUpstreamError(body, nil)
		}
		return ir.Response{}, ue
	}
	discriminator := r.Object
	if discriminator == "" {
		discriminator = r.Type
	}
	if r.Output == nil || (discriminator != "" && discriminator != "response") {
		return ir.Response{}, notAResponseError(body)
	}

	res := ir.Response{Model: r.Model, Usage: r.Usage.toIR()}
	sawTool := false
	for _, it := range r.Output {
		switch it.Type {
		case "reasoning":
			var sb strings.Builder
			for _, s := range it.Summary {
				sb.WriteString(s.Text)
			}
			for _, c := range it.Content {
				sb.WriteString(c.Text)
			}
			if sb.Len() > 0 {
				res.Content = append(res.Content, ir.Part{Type: ir.PartThinking, Text: sb.String()})
			}
		case "message":
			// The message's output_text parts read as one text part; a
			// refusal reads as its own part where it occurs.
			var text strings.Builder
			flushText := func() {
				if text.Len() > 0 {
					res.Content = append(res.Content, ir.Part{Type: ir.PartText, Text: text.String()})
					text.Reset()
				}
			}
			for _, c := range it.Content {
				switch c.Type {
				case "output_text":
					text.WriteString(c.Text)
				case "refusal":
					flushText()
					res.Content = append(res.Content, ir.Part{Type: ir.PartRefusal, Text: c.Refusal})
				}
			}
			flushText()
		case "function_call":
			sawTool = true
			res.Content = append(res.Content, ir.Part{
				Type: ir.PartToolUse, ToolCallID: it.CallID,
				ToolName: it.Name, ToolArgsJSON: it.Arguments,
			})
		default:
			// unknown item types (web_search_call, ...) have no IR spelling
		}
	}

	res.FinishReason = ir.FinishStop
	switch {
	case r.Status == "incomplete" && r.IncompleteDetails != nil && r.IncompleteDetails.Reason == "content_filter":
		res.FinishReason = ir.FinishContentFilter
	case r.Status == "incomplete":
		res.FinishReason = ir.FinishLength
	case sawTool:
		res.FinishReason = ir.FinishToolCalls
	}
	return res, nil
}

func firstRaw(a, b json.RawMessage) json.RawMessage {
	if !isNull(a) {
		return a
	}
	return b
}
