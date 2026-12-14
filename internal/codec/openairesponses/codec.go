// Package openairesponses implements the OpenAI Responses API (/v1/responses)
// on both sides: parsing client request bodies into ir.Request and writing
// complete responses, SSE streams, and errors back in the Responses wire
// format; and building/parsing requests for Responses-transport upstreams.
//
// Wire shapes follow the real samples captured from a live upstream
// (copied to testdata/): flat function tools, item-based input
// (message / function_call / function_call_output / reasoning), output items
// ordered reasoning → function_call → message, and a named-event SSE stream
// with a monotonically increasing sequence_number on every event.
package openairesponses

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"

	"kleinia.io/llmgw/internal/ir"
)

// randID returns "<prefix>_<32 hex chars>", matching the id shapes observed
// in the goldens (resp_, rs_, msg_, fc_ + 32 hex).
func randID(prefix string) string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails
	return prefix + "_" + hex.EncodeToString(b[:])
}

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

// errorTypeForStatus maps the HTTP status of an error response onto the
// OpenAI error types: 400 invalid_request_error, 401 authentication_error,
// 403 permission_error, 408 request_timeout, 413 request_too_large, 429
// rate_limit_error, every 5xx server_error; any other status (404 included)
// is invalid_request_error.
func errorTypeForStatus(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusRequestTimeout:
		return "request_timeout"
	case status == http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "server_error"
	default:
		return "invalid_request_error"
	}
}

// errorCodeForStatus returns the code of an error response: kind (the IR
// error kind) when non-empty, except that a 404 always reports
// model_not_found, the OpenAI code clients key on for unknown models.
func errorCodeForStatus(status int, kind string) string {
	if status == http.StatusNotFound {
		return "model_not_found"
	}
	return kind
}

// responseError is the error object of a failed response: response.error in
// a response.failed event and in a non-streaming failed response object.
type responseError struct {
	Code    any    `json:"code"` // the IR error kind, or null when none was given
	Message string `json:"message"`
}

// errorEnvelope is the body of a non-streaming error response.
type errorEnvelope struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Param   any    `json:"param"` // always null
		Code    any    `json:"code"`  // the IR error kind, or null when none was given
	} `json:"error"`
}

// WriteClientError writes a non-streaming error in the Responses error
// envelope {"error":{"message","type","param":null,"code"}} with status as
// the HTTP status. type follows the status (see errorTypeForStatus); code
// carries kind when non-empty (see errorCodeForStatus) and is null otherwise.
func WriteClientError(w http.ResponseWriter, status int, kind, msg string) error {
	body := errorEnvelope{}
	body.Error.Message = msg
	body.Error.Type = errorTypeForStatus(status)
	if code := errorCodeForStatus(status, kind); code != "" {
		body.Error.Code = code
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	return json.NewEncoder(w).Encode(body)
}
