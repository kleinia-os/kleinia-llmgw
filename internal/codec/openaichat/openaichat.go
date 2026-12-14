// Package openaichat implements the OpenAI Chat Completions wire format on
// both sides of the gateway: it serves clients that speak
// /v1/chat/completions and it drives OpenAI-compatible upstreams.
//
// The package is pure translation between the wire format and internal/ir:
// no logging, no DB, no alias resolution, no sockets. A request to a
// same-protocol upstream is not translated: BuildUpstreamRequestRaw forwards
// the client's body with only the model and stream settings rewritten. A
// cross-protocol request goes through the IR; features the IR cannot express
// are listed in ir.Request.Unsupported and refused by CheckCrossProtocol
// instead of being dropped. OpenAI-compatible upstream conventions handled
// here:
//
//   - Assistant messages carry a non-standard "reasoning_content" or
//     "reasoning" field (conventions of several reasoning-model providers)
//     both streaming and non-streaming; both map to ir.PartThinking /
//     EvThinkingDelta. "refusal" maps to ir.PartRefusal / EvRefusalDelta.
//   - Usage rides on the final finish_reason chunk, on a separate
//     empty-choices chunk, or cumulatively on every chunk: each chunk with a
//     non-null usage yields one EvUsage and the last one is authoritative.
//   - Every stream chunk carries content and reasoning_content, one of them
//     usually "" — empty deltas must be dropped, not forwarded.
//   - Error bodies use the {"error":{"code","message","type"}} envelope in
//     the OpenAI spelling (type "invalid_request_error") and the new-api
//     spelling (type "new_api_error"); HTTP 403 covers both unknown models
//     and unauthorized tokens.
package openaichat

import (
	"crypto/rand"
	"encoding/hex"

	"kleinia.io/llmgw/internal/ir"
)

// Compile-time guarantees that the encoder/parser satisfy the shapes
// internal/server wires up (server.StreamEncoder / server.StreamParser).
var _ interface {
	Emit(ev ir.StreamEvent) error
	Close(finish ir.Finish) error
} = (*ClientStreamEncoder)(nil)

var _ interface {
	Event(name, data string) ([]ir.StreamEvent, error)
	Finished() bool
} = (*UpstreamStreamParser)(nil)

// randHex returns n random bytes as lowercase hex. crypto/rand.Read never
// returns an error: it aborts the program when the system source of
// randomness fails.
func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// randID returns a fresh response id ("chatcmpl-<24 hex chars>").
func randID() string {
	return "chatcmpl-" + randHex(12)
}

// randToolID returns a fresh tool call id ("call_<16 hex chars>") for an
// upstream tool call fragment that arrived without one.
func randToolID() string {
	return "call_" + randHex(8)
}

// finishFromWire maps an upstream finish_reason to IR. Unknown values (and
// the empty string, meaning "not set") map to stop.
func finishFromWire(s string) ir.Finish {
	switch s {
	case "tool_calls", "function_call":
		return ir.FinishToolCalls
	case "length":
		return ir.FinishLength
	case "content_filter":
		return ir.FinishContentFilter
	default:
		return ir.FinishStop
	}
}

// finishToWire maps an IR finish reason back to the wire value.
func finishToWire(f ir.Finish) string {
	switch f {
	case ir.FinishToolCalls:
		return "tool_calls"
	case ir.FinishLength:
		return "length"
	case ir.FinishContentFilter:
		return "content_filter"
	default:
		return "stop"
	}
}
