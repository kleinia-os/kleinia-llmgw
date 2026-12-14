// Package ir defines llmgw's canonical intermediate representation (IR) for
// chat-family LLM requests and responses.
//
// A request crosses the IR only when the client protocol differs from the
// upstream protocol (OpenAI Chat Completions, OpenAI Responses, Anthropic
// Messages in any pairing). A request whose client protocol matches the
// upstream protocol is forwarded as-is, so the IR has to carry exactly what
// cross-protocol translation can express. Content the IR cannot express is
// rejected before routing for cross-protocol requests rather than being
// dropped silently.
//
// Design rules:
//   - Tool-call arguments stay raw JSON strings (ToolArgsJSON) so user JSON is
//     never re-serialized.
//   - Every optional field has an "unset" spelling (nil pointer, empty
//     string, 0) so codecs can distinguish "client said 0.7" from "client
//     said nothing".
package ir

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Role is a normalized message role.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	// RoleTool carries tool results. OpenAI renders this as role "tool";
	// Anthropic renders it as a user message whose content blocks are
	// tool_result parts; Responses renders it as function_call_output items.
	RoleTool Role = "tool"
)

// PartType discriminates content parts.
type PartType string

const (
	PartText     PartType = "text"
	PartThinking PartType = "thinking" // reasoning content (reasoning_content / reasoning on openai-compatible upstreams, anthropic thinking, responses reasoning summary)
	PartRefusal  PartType = "refusal"  // a model refusal; Text carries the refusal text
	PartImage    PartType = "image"
	PartToolUse  PartType = "tool_use" // assistant-side tool call
	// PartToolResult is a tool-side result, carried by RoleTool messages.
	PartToolResult PartType = "tool_result"
)

// Part is one content block of a message.
type Part struct {
	Type PartType `json:"type"`

	// Text carries PartText, PartThinking and PartRefusal content, the
	// partial JSON argument fragment for EvToolDelta streaming, and
	// plain-text tool output.
	Text string `json:"text,omitempty"`

	// ImageURL is an http(s) URL or a data: URL (base64 inline image).
	ImageURL string `json:"image_url,omitempty"`

	// ToolCallID identifies the call for both PartToolUse and PartToolResult.
	ToolCallID string `json:"tool_call_id,omitempty"`
	// ToolName is the function name for PartToolUse.
	ToolName string `json:"tool_name,omitempty"`
	// ToolArgsJSON is the raw JSON object string for PartToolUse. May be ""
	// while streaming (arguments arrive incrementally).
	ToolArgsJSON string `json:"tool_args,omitempty"`
	// ToolOutput is the tool result payload for PartToolResult (text; JSON
	// results are stringified by the codec that parsed them).
	ToolOutput string `json:"tool_output,omitempty"`
	// IsError marks a failed tool result (Anthropic is_error).
	IsError bool `json:"is_error,omitempty"`
}

// Message is one conversation turn.
type Message struct {
	Role    Role   `json:"role"`
	Content []Part `json:"content"`
}

// Tool is a function tool definition.
type Tool struct {
	Name        string
	Description string
	// ParametersJSON is a JSON Schema object ({"type":"object",...}).
	ParametersJSON json.RawMessage
	// Strict requests schema-constrained arguments (OpenAI Structured Outputs
	// tool calling); nil = the client did not specify it.
	Strict *bool
}

// ToolChoiceType enumerates tool selection modes.
type ToolChoiceType string

const (
	ToolChoiceAuto     ToolChoiceType = "auto"
	ToolChoiceNone     ToolChoiceType = "none"
	ToolChoiceRequired ToolChoiceType = "required"
	ToolChoiceNamed    ToolChoiceType = "tool"
)

// ToolChoice selects tool behavior for a request.
type ToolChoice struct {
	Type ToolChoiceType
	Name string // only for ToolChoiceNamed
}

// ResponseFormat requests structured output. Type is "json_object" or
// "json_schema"; Name, Strict and Schema only apply to "json_schema".
type ResponseFormat struct {
	Type   string
	Name   string
	Strict *bool
	Schema json.RawMessage
}

// Sampling holds generation parameters. Nil pointers mean "unset" so codecs
// can distinguish "client said 0.7" from "client said nothing".
type Sampling struct {
	MaxTokens   int64 // 0 = unset
	Temperature *float64
	TopP        *float64
	TopK        *int64
	Stop        []string
	Seed        *int64
	// ReasoningEffort is the vendor-neutral spelling of OpenAI's
	// reasoning_effort / Responses reasoning.effort hint ("" = unset).
	ReasoningEffort string
}

// Request is a normalized LLM call.
type Request struct {
	// Model is the client-supplied alias, exactly as received. The router —
	// never a codec — resolves it to a concrete upstream model.
	Model    string
	Messages []Message

	Tools      []Tool
	ToolChoice *ToolChoice

	ResponseFormat *ResponseFormat
	Sampling       Sampling
	Stream         bool

	// N is the number of choices requested (0 and 1 both mean one).
	N int
	// Logprobs is true when the client asked for token log probabilities.
	Logprobs bool
	// IncludeUsage is true when a streaming client asked for a usage chunk
	// (OpenAI stream_options.include_usage).
	IncludeUsage bool

	// Unsupported lists request features the IR cannot express (non-function
	// tools, audio or file content, n > 1, logprobs, ...). Same-protocol
	// forwarding carries them untouched; cross-protocol translation refuses
	// them through UnsupportedErr instead of dropping them silently.
	Unsupported []string
}

// UnsupportedErr reports the features listed in Unsupported as the reason a
// request cannot be translated to the named protocol; nil when the request
// translates cleanly.
func (r *Request) UnsupportedErr(proto string) error {
	if len(r.Unsupported) == 0 {
		return nil
	}
	return fmt.Errorf("cannot translate to the %s protocol: unsupported %s", proto, strings.Join(r.Unsupported, ", "))
}

// Text concatenates every natural-language string of the request: text,
// thinking, refusal and tool-output parts plus tool names, descriptions and
// schemas. Image payloads are base64 and are left out. It is the basis for
// the token estimate a quota check makes before the upstream reports real
// numbers.
func (r *Request) Text() string {
	var b strings.Builder
	for _, m := range r.Messages {
		for _, p := range m.Content {
			b.WriteString(p.Text)
			b.WriteByte('\n')
		}
	}
	for _, t := range r.Tools {
		b.WriteString(t.Name)
		b.WriteByte('\n')
		b.WriteString(t.Description)
		b.WriteByte('\n')
		b.Write(t.ParametersJSON)
		b.WriteByte('\n')
	}
	return b.String()
}

// FirstUserText returns the first user text part (best-effort logging helper).
func (r *Request) FirstUserText() string {
	for _, m := range r.Messages {
		if m.Role != RoleUser {
			continue
		}
		for _, p := range m.Content {
			if p.Type == PartText && p.Text != "" {
				return p.Text
			}
		}
	}
	return ""
}

// Finish is a normalized stop reason.
type Finish string

const (
	FinishStop          Finish = "stop"
	FinishToolCalls     Finish = "tool_calls"
	FinishLength        Finish = "length"
	FinishContentFilter Finish = "content_filter"
)

// Usage is the normalized metering record. Upstream-reported numbers are
// authoritative; Estimated=true marks locally-derived fallback numbers.
type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	ReasoningTokens  int64 `json:"reasoning_tokens"`
	Estimated        bool  `json:"estimated,omitempty"`
}

// Total returns input+output tokens (cache and reasoning tokens are already
// contained in the provider's input/output counts; they are informational
// carve-outs, not additive).
func (u Usage) Total() int64 { return u.InputTokens + u.OutputTokens }

// Response is a complete (non-streaming) normalized result.
type Response struct {
	// Model is the upstream model that actually served the call.
	Model        string
	Content      []Part
	FinishReason Finish
	Usage        Usage
}

// StreamKind discriminates IR stream events.
type StreamKind string

const (
	// EvStart opens the logical message. Model carries the serving model.
	EvStart StreamKind = "start"
	// EvTextDelta appends visible text (Text).
	EvTextDelta StreamKind = "text_delta"
	// EvThinkingDelta appends reasoning text (Text).
	EvThinkingDelta StreamKind = "thinking_delta"
	// EvRefusalDelta appends refusal text (Text).
	EvRefusalDelta StreamKind = "refusal_delta"
	// EvToolStart opens a tool call (ToolID, ToolName).
	EvToolStart StreamKind = "tool_start"
	// EvToolDelta appends a partial JSON argument fragment (ToolID, Text).
	EvToolDelta StreamKind = "tool_delta"
	// EvToolEnd closes a tool call (ToolID). Arguments are final at this point.
	EvToolEnd StreamKind = "tool_end"
	// EvFinish reports the stop reason (Finish). Exactly one per complete stream.
	EvFinish StreamKind = "finish"
	// EvUsage carries usage as reported so far. Upstreams that report
	// cumulative usage on every chunk produce one EvUsage per chunk; the
	// last one before the stream ends is authoritative.
	EvUsage StreamKind = "usage"
	// EvError aborts the stream. Nothing valid follows.
	EvError StreamKind = "error"
)

// StreamEvent is a single normalized streaming event. The single-struct shape
// keeps codec plumbing trivial; unused fields are zero for the kind.
type StreamEvent struct {
	Kind     StreamKind `json:"kind"`
	Model    string     `json:"model,omitempty"`
	Text     string     `json:"text,omitempty"`
	ToolID   string     `json:"tool_id,omitempty"`
	ToolName string     `json:"tool_name,omitempty"`
	Finish   Finish     `json:"finish,omitempty"`
	Usage    Usage      `json:"usage,omitempty"`

	// Error fields (EvError).
	ErrCode    string `json:"err_code,omitempty"`
	ErrMsg     string `json:"err_msg,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

// UpstreamError is the normalized cross-provider error. Every upstream codec
// converts provider-specific error bodies into this shape; the server converts
// it back into the client's native error envelope.
type UpstreamError struct {
	// Status is the upstream HTTP status; 0 for transport-level failures.
	Status int
	// Kind is one of: invalid_key, rate_limited, quota, context_length,
	// not_found, upstream_error, network.
	Kind    string
	Message string
	// RetryAfterSec is the upstream's Retry-After hint for rate limiting
	// (0 = none given).
	RetryAfterSec int
}

func (e *UpstreamError) Error() string {
	return "upstream " + e.Kind + ": " + e.Message
}

// Common UpstreamError kinds.
const (
	ErrInvalidKey    = "invalid_key"
	ErrRateLimited   = "rate_limited"
	ErrQuota         = "quota"
	ErrContextLength = "context_length"
	ErrNotFound      = "not_found"
	ErrUpstream      = "upstream_error"
	ErrNetwork       = "network"
)
