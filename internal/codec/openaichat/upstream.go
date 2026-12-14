package openaichat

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

type upBody struct {
	Model           string            `json:"model"`
	Messages        []upMessage       `json:"messages"`
	MaxTokens       int64             `json:"max_tokens,omitempty"` // 0 = unset, omitted
	Temperature     *float64          `json:"temperature,omitempty"`
	TopP            *float64          `json:"top_p,omitempty"`
	TopK            *int64            `json:"top_k,omitempty"`
	Stop            []string          `json:"stop,omitempty"`
	Seed            *int64            `json:"seed,omitempty"`
	ReasoningEffort string            `json:"reasoning_effort,omitempty"`
	ResponseFormat  *upResponseFormat `json:"response_format,omitempty"`
	Stream          bool              `json:"stream,omitempty"`
	StreamOptions   *upStreamOptions  `json:"stream_options,omitempty"`
	Tools           []upTool          `json:"tools,omitempty"`
	ToolChoice      any               `json:"tool_choice,omitempty"` // string or object
	N               int               `json:"n,omitempty"`
	Logprobs        bool              `json:"logprobs,omitempty"`
}

type upStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

// upResponseFormat is response_format on the wire. JSONSchema is the nested
// json_schema object, present only for the "json_schema" type.
type upResponseFormat struct {
	Type       string        `json:"type"`
	JSONSchema *upJSONSchema `json:"json_schema,omitempty"`
}

type upJSONSchema struct {
	Name   string          `json:"name"`
	Strict *bool           `json:"strict,omitempty"`
	Schema json.RawMessage `json:"schema,omitempty"`
}

type upMessage struct {
	Role             string       `json:"role"`
	Content          any          `json:"content"` // string or []upContentPart
	Refusal          string       `json:"refusal,omitempty"`
	ReasoningContent string       `json:"reasoning_content,omitempty"`
	ToolCallID       string       `json:"tool_call_id,omitempty"`
	ToolCalls        []upToolCall `json:"tool_calls,omitempty"`
}

type upToolCall struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"` // "function"
	Function upToolFn `json:"function"`
}

type upToolFn struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type upContentPart struct {
	Type     string      `json:"type"` // "text" | "image_url"
	Text     string      `json:"text,omitempty"`
	ImageURL *upImageURL `json:"image_url,omitempty"`
}

type upImageURL struct {
	URL string `json:"url"`
}

type upTool struct {
	Type     string      `json:"type"` // "function"
	Function upToolDefFn `json:"function"`
}

type upToolDefFn struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"` // JSON Schema, verbatim
	Strict      *bool           `json:"strict,omitempty"`
}

type upToolChoice struct {
	Type     string          `json:"type"` // "function"
	Function *upToolChoiceFn `json:"function,omitempty"`
}

type upToolChoiceFn struct {
	Name string `json:"name"`
}

// CheckCrossProtocol reports the features of req that cannot be translated
// into the OpenAI Chat Completions wire format; nil when the request
// translates cleanly.
func CheckCrossProtocol(req ir.Request) error {
	return req.UnsupportedErr("OpenAI Chat Completions")
}

// BuildUpstreamRequest builds a POST {baseURL}/chat/completions request with
// Bearer auth for a cross-protocol request. model is the concrete upstream
// model (alias already resolved); everything else is serialized from the IR.
// A streaming request always asks for a usage chunk
// (stream_options.include_usage) so the call can be metered.
func BuildUpstreamRequest(ctx context.Context, baseURL, apiKey, model string, req ir.Request, stream bool) (*http.Request, error) {
	body := upBody{
		Model:           model,
		Messages:        upstreamMessages(req.Messages),
		MaxTokens:       req.Sampling.MaxTokens,
		Temperature:     req.Sampling.Temperature,
		TopP:            req.Sampling.TopP,
		TopK:            req.Sampling.TopK,
		Stop:            req.Sampling.Stop,
		Seed:            req.Sampling.Seed,
		ReasoningEffort: req.Sampling.ReasoningEffort,
		Logprobs:        req.Logprobs,
		Stream:          stream,
	}
	if req.N > 1 { // 0 and 1 both mean a single choice: nothing to request
		body.N = req.N
	}
	if req.ResponseFormat != nil {
		rf, err := responseFormatToWire(req.ResponseFormat)
		if err != nil {
			return nil, err
		}
		body.ResponseFormat = rf
	}
	if stream {
		body.StreamOptions = &upStreamOptions{IncludeUsage: true}
	}
	for _, t := range req.Tools {
		body.Tools = append(body.Tools, upTool{
			Type: "function",
			Function: upToolDefFn{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.ParametersJSON,
				Strict:      t.Strict,
			},
		})
	}
	switch {
	case req.ToolChoice == nil:
	case req.ToolChoice.Type == ir.ToolChoiceNamed:
		// OpenAI chat-completions wire format is {"type":"function",
		// "function":{"name":...}}; "tool" is the Anthropic spelling and the
		// upstream rejects it with "only function tool_choice is supported".
		body.ToolChoice = upToolChoice{Type: "function", Function: &upToolChoiceFn{Name: req.ToolChoice.Name}}
	default:
		body.ToolChoice = string(req.ToolChoice.Type) // auto / none / required
	}

	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return newUpstreamRequest(ctx, baseURL, apiKey, b, stream)
}

// BuildUpstreamRequestRaw builds the same request for a same-protocol forward:
// the client's body is sent as received, only model is replaced by the
// concrete upstream model and stream is forced to stream. When streaming,
// stream_options.include_usage is set to true so the upstream reports usage
// (the other stream_options members are kept). Every other member of body
// survives unchanged.
func BuildUpstreamRequestRaw(ctx context.Context, baseURL, apiKey, model string, body []byte, stream bool) (*http.Request, error) {
	members, err := parseObjectMembers(body)
	if err != nil {
		return nil, err
	}
	top := make(map[string]json.RawMessage, len(members))
	for _, m := range members {
		top[m.Key] = m.Value // a repeated key takes its last value, as JSON decoders do
	}
	top["model"] = rawOf(model)
	top["stream"] = rawOf(stream)
	if stream {
		var opts map[string]json.RawMessage
		if raw, ok := top["stream_options"]; ok && !isNull(raw) {
			if !isObject(raw) {
				return nil, errors.New("stream_options: must be an object")
			}
			if err := json.Unmarshal(raw, &opts); err != nil {
				return nil, err
			}
		}
		if opts == nil {
			opts = make(map[string]json.RawMessage)
		}
		opts["include_usage"] = rawOf(true)
		encoded, err := json.Marshal(opts)
		if err != nil {
			return nil, err
		}
		top["stream_options"] = encoded
	}
	b, err := json.Marshal(top)
	if err != nil {
		return nil, err
	}
	return newUpstreamRequest(ctx, baseURL, apiKey, b, stream)
}

// rawOf marshals a value whose encoding cannot fail (a string, a boolean).
func rawOf(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// newUpstreamRequest assembles the POST {baseURL}/chat/completions request
// with Bearer auth. Accept follows the response mode (SSE or JSON).
func newUpstreamRequest(ctx context.Context, baseURL, apiKey string, body []byte, stream bool) (*http.Request, error) {
	url := strings.TrimRight(baseURL, "/") + "/chat/completions"
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("Authorization", "Bearer "+apiKey)
	if stream {
		hreq.Header.Set("Accept", "text/event-stream")
	} else {
		hreq.Header.Set("Accept", "application/json")
	}
	return hreq, nil
}

// responseFormatToWire maps the IR response format to the wire: json_object
// (and text) are the bare type, json_schema nests name, strictness and
// schema under "json_schema". A type the wire has no spelling for is an
// error, never a silently dropped request.
func responseFormatToWire(rf *ir.ResponseFormat) (*upResponseFormat, error) {
	switch rf.Type {
	case "json_object", "text":
		return &upResponseFormat{Type: rf.Type}, nil
	case "json_schema":
		return &upResponseFormat{Type: "json_schema", JSONSchema: &upJSONSchema{
			Name:   rf.Name,
			Strict: rf.Strict,
			Schema: rf.Schema,
		}}, nil
	}
	return nil, fmt.Errorf("openaichat: response_format type %q has no Chat Completions spelling", rf.Type)
}

// upstreamMessages maps IR messages to wire messages. A RoleTool message with
// several PartToolResult parts becomes several role:"tool" wire messages (the
// wire format allows exactly one tool_call_id per message). Text and image
// parts of a message keep their order.
func upstreamMessages(msgs []ir.Message) []upMessage {
	out := make([]upMessage, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case ir.RoleTool:
			for _, p := range m.Content {
				if p.Type != ir.PartToolResult {
					continue
				}
				out = append(out, upMessage{Role: "tool", Content: p.ToolOutput, ToolCallID: p.ToolCallID})
			}
		case ir.RoleAssistant:
			um := upMessage{Role: "assistant"}
			var think, text, refusal []string
			for _, p := range m.Content {
				switch p.Type {
				case ir.PartThinking:
					think = append(think, p.Text)
				case ir.PartRefusal:
					refusal = append(refusal, p.Text)
				case ir.PartText:
					text = append(text, p.Text)
				case ir.PartToolUse:
					um.ToolCalls = append(um.ToolCalls, upToolCall{
						ID: p.ToolCallID, Type: "function",
						Function: upToolFn{Name: p.ToolName, Arguments: p.ToolArgsJSON},
					})
				}
			}
			um.ReasoningContent = strings.Join(think, "")
			um.Refusal = strings.Join(refusal, "")
			um.Content = strings.Join(text, "")
			out = append(out, um)
		default: // system, user, pass-through roles
			out = append(out, upMessage{Role: string(m.Role), Content: contentFromParts(m.Content)})
		}
	}
	return out
}

// contentFromParts maps a message's text and image parts to wire content: a
// plain string when it holds text only, otherwise an array of parts in the
// order the parts appear.
func contentFromParts(parts []ir.Part) any {
	images := 0
	for _, p := range parts {
		if p.Type == ir.PartImage {
			images++
		}
	}
	if images == 0 {
		var text strings.Builder
		for _, p := range parts {
			if p.Type == ir.PartText {
				text.WriteString(p.Text)
			}
		}
		return text.String()
	}
	out := make([]upContentPart, 0, len(parts))
	for _, p := range parts {
		switch p.Type {
		case ir.PartText:
			if p.Text != "" {
				out = append(out, upContentPart{Type: "text", Text: p.Text})
			}
		case ir.PartImage:
			out = append(out, upContentPart{Type: "image_url", ImageURL: &upImageURL{URL: p.ImageURL}})
		}
	}
	return out
}

// ---- inbound response body parsing ----

type wireUsage struct {
	PromptTokens        int64 `json:"prompt_tokens"`
	CompletionTokens    int64 `json:"completion_tokens"`
	TotalTokens         int64 `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

type upResponse struct {
	ID          string          `json:"id"`
	Model       string          `json:"model"`
	Choices     []upChoice      `json:"choices"`
	Usage       *wireUsage      `json:"usage"`
	Error       json.RawMessage `json:"error"`
	NewAPIError json.RawMessage `json:"new_api_error"`
}

type upChoice struct {
	Index        int          `json:"index"`
	Message      upMsgContent `json:"message"`
	FinishReason string       `json:"finish_reason"`
}

// upMsgContent is the message of a choice. reasoning_content is the
// convention of several reasoning-model providers, reasoning another one;
// both carry thinking.
type upMsgContent struct {
	Role             string       `json:"role"`
	Content          string       `json:"content"`
	ReasoningContent string       `json:"reasoning_content"`
	Reasoning        string       `json:"reasoning"`
	Refusal          string       `json:"refusal"`
	ToolCalls        []upToolCall `json:"tool_calls"`
}

// usageFromWire normalizes wire usage into IR:
// prompt_tokens (cache-inclusive) → InputTokens, cached_tokens →
// CacheReadTokens, completion_tokens (reasoning-inclusive) → OutputTokens,
// reasoning_tokens → ReasoningTokens.
func usageFromWire(u *wireUsage) ir.Usage {
	if u == nil {
		return ir.Usage{}
	}
	out := ir.Usage{InputTokens: u.PromptTokens, OutputTokens: u.CompletionTokens}
	if u.PromptTokensDetails != nil {
		out.CacheReadTokens = u.PromptTokensDetails.CachedTokens
	}
	if u.CompletionTokensDetails != nil {
		out.ReasoningTokens = u.CompletionTokensDetails.ReasoningTokens
	}
	return out
}

// ParseUpstreamBody parses a complete non-streaming upstream body.
//
// A body that carries an error envelope ({"error":{...}} in the OpenAI or
// the new-api spelling, or {"new_api_error":{...}}) becomes *ir.UpstreamError
// with the best Kind guess from the envelope text. A body without choices and
// without an error envelope is not a completion (an empty object, a relay
// status page, a truncated body) and is reported as *ir.UpstreamError with
// Status 0. The HTTP status itself is patched in by the server, which alone
// sees it.
func ParseUpstreamBody(body []byte) (ir.Response, error) {
	var r upResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return ir.Response{}, unparseableUpstreamError(body, err)
	}
	if len(r.Choices) > 0 {
		c := r.Choices[0]
		res := ir.Response{
			Model:        r.Model,
			FinishReason: finishFromWire(c.FinishReason),
			Usage:        usageFromWire(r.Usage),
		}
		// thinking and refusal first: both precede visible content in practice.
		if thinking := c.Message.ReasoningContent + c.Message.Reasoning; thinking != "" {
			res.Content = append(res.Content, ir.Part{Type: ir.PartThinking, Text: thinking})
		}
		if c.Message.Refusal != "" {
			res.Content = append(res.Content, ir.Part{Type: ir.PartRefusal, Text: c.Message.Refusal})
		}
		if c.Message.Content != "" {
			res.Content = append(res.Content, ir.Part{Type: ir.PartText, Text: c.Message.Content})
		}
		for _, tc := range c.Message.ToolCalls {
			res.Content = append(res.Content, ir.Part{
				Type: ir.PartToolUse, ToolCallID: tc.ID,
				ToolName: tc.Function.Name, ToolArgsJSON: tc.Function.Arguments,
			})
		}
		return res, nil
	}
	if !isNull(r.Error) {
		return ir.Response{}, errorFromFrame(r.Error, body)
	}
	if !isNull(r.NewAPIError) {
		return ir.Response{}, errorFromFrame(r.NewAPIError, body)
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return ir.Response{}, unparseableUpstreamError(body, nil)
	}
	return ir.Response{}, &ir.UpstreamError{
		Kind:    ir.ErrUpstream,
		Message: "upstream returned no choices: " + bodySnippet(body),
	}
}
