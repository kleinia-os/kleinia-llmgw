package openaichat

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"

	"kleinia.io/llmgw/internal/ir"
)

// wireErr is the "error" member of an upstream error body in the OpenAI
// spelling ({"message":...,"type":"invalid_request_error","code":...}) and
// the new-api spelling ({"message":...,"type":"new_api_error","code":""}).
// code is a string ("invalid_request", "context_length_exceeded") or, on some
// upstreams, the HTTP status as a number; status is another member upstreams
// use for the HTTP status.
type wireErr struct {
	Message string          `json:"message"`
	Type    string          `json:"type"`
	Code    json.RawMessage `json:"code"`
	Status  json.RawMessage `json:"status"`
}

const maxErrBodySnippet = 200 // bytes of raw body kept when no envelope parses

// errorFromEnvelope classifies a parsed error envelope into *ir.UpstreamError.
// The wire gives us no HTTP status, so classification is content-based; the
// server stamps the real status afterwards.
func errorFromEnvelope(env *wireErr, body []byte) error {
	msg := strings.TrimSpace(env.Message)
	if msg == "" {
		return unparseableUpstreamError(body, nil)
	}
	return &ir.UpstreamError{
		Kind:          classifyError(msg, env.Type, env.codeString()),
		Message:       msg,
		RetryAfterSec: retryAfterHint(msg),
	}
}

// errorFromFrame classifies the "error" member of an upstream JSON body into
// *ir.UpstreamError. body is the complete payload the member was taken from;
// it is shown as-is when the member is not a usable envelope.
func errorFromFrame(frame, body []byte) error {
	var env wireErr
	if !isObject(frame) || json.Unmarshal(frame, &env) != nil {
		return unparseableUpstreamError(body, nil)
	}
	return errorFromEnvelope(&env, body)
}

// frameMessage reads an in-band error frame of a stream: the message its
// "error" member carries and the HTTP status it states as a number (0 when it
// states none). data is the complete frame; its raw text becomes the message
// when the member carries none.
func frameMessage(frame, data []byte) (string, int) {
	var env wireErr
	if isObject(frame) && json.Unmarshal(frame, &env) == nil {
		msg := strings.TrimSpace(env.Message)
		if msg == "" {
			msg = bodySnippet(data)
		}
		return msg, env.statusHint()
	}
	return bodySnippet(data), 0
}

// codeString returns the envelope's code as text: a JSON string unquoted, a
// number verbatim, anything else empty.
func (e *wireErr) codeString() string {
	return scalarString(e.Code)
}

// statusHint returns the HTTP status the envelope states as a number, in
// code or in status. Vendor error codes outside the HTTP range are not
// statuses and yield 0.
func (e *wireErr) statusHint() int {
	for _, raw := range []json.RawMessage{e.Code, e.Status} {
		if n, err := strconv.Atoi(scalarString(raw)); err == nil && n >= 100 && n <= 599 {
			return n
		}
	}
	return 0
}

// scalarString renders a raw JSON string or number as plain text; any other
// value (absent, null, object, array, boolean) yields "".
func scalarString(raw json.RawMessage) string {
	var n json.Number
	if err := json.Unmarshal(raw, &n); err == nil {
		return n.String()
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

// unparseableUpstreamError is the fallback: ErrUpstream plus a truncated copy
// of the raw body (HTML error pages, proxies garbage, ...).
func unparseableUpstreamError(body []byte, cause error) error {
	msg := bodySnippet(body)
	if cause != nil {
		msg = "malformed JSON: " + msg
	}
	return &ir.UpstreamError{Kind: ir.ErrUpstream, Message: msg}
}

// bodySnippet is the human-readable stand-in for an upstream payload that
// carries no usable error message: its raw text, truncated.
func bodySnippet(body []byte) string {
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = "empty upstream body"
	}
	if len(msg) > maxErrBodySnippet {
		msg = msg[:maxErrBodySnippet]
	}
	return msg
}

// classifyError maps envelope text onto UpstreamError kinds. Order matters:
// each list is checked in the sequence below, most specific signal first.
// new-api specifics: 401 "无效的令牌" and 403 "该令牌无权访问模型 ..." are both
// key/permission failures → invalid_key (the upstream merges unknown-model and
// no-access into one 403, so they cannot be told apart on the wire anyway).
func classifyError(msg, typ, code string) string {
	m := strings.ToLower(msg)
	t := strings.ToLower(typ + " " + code)
	all := m + " " + t

	switch {
	case containsAny(all, invalidKeySignals):
		return ir.ErrInvalidKey
	case containsAny(all, rateLimitSignals):
		return ir.ErrRateLimited
	case containsAny(all, quotaSignals):
		return ir.ErrQuota
	case containsAny(all, contextSignals):
		return ir.ErrContextLength
	case containsAny(all, notFoundSignals):
		return ir.ErrNotFound
	default:
		return ir.ErrUpstream
	}
}

func containsAny(s string, needles []string) bool {
	for _, n := range needles {
		if strings.Contains(s, n) {
			return true
		}
	}
	return false
}

var invalidKeySignals = []string{
	"无效的令牌", "令牌无权", "无权访问", "鉴权", "身份认证",
	"invalid api key", "invalid_api_key", "incorrect api key", "api key",
	"authentication", "unauthorized", "permission denied", "forbidden",
	"access denied", "无权",
}

var rateLimitSignals = []string{
	"rate limit", "rate_limit", "ratelimit", "too many requests",
	"请求过于频繁", "频率过高", "负载已饱和", "requests per minute",
	"slow down",
}

var quotaSignals = []string{
	"insufficient_quota", "quota exceeded", "quota", "余额不足", "欠费", "额度",
}

var contextSignals = []string{
	"context_length", "context length", "context window", "maximum context",
	"max context", "too many tokens", "token limit", "tokens exceed",
	"exceeds the model", "exceeds the maximum", "reduce the length",
	"reduce your prompt", "上下文", "输入长度", "长度超", "输入过长",
}

var notFoundSignals = []string{
	"model not found", "model_not_found", "no such model", "unknown model",
	"unknown_model", "does not exist", "not found", "模型不存在", "未知模型",
}

// retryAfterPattern matches the wait an error message asks the caller for:
// "Please try again in 20s", "retry after 1 minutes", "try again in 120ms".
// The first capture is the amount, the second its unit (empty = seconds).
var retryAfterPattern = regexp.MustCompile(
	`(?i)\b(?:try again|retry)\s+(?:in|after)\s+(\d+(?:\.\d+)?)\s*(ms|seconds?|secs?|minutes?|mins?|m|hours?|h|days?|d|s)?\b`)

// retryAfterHint extracts the wait an error message asks for, rounded up to
// whole seconds; 0 when the message states none.
func retryAfterHint(msg string) int {
	m := retryAfterPattern.FindStringSubmatch(msg)
	if m == nil {
		return 0
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0
	}
	unit := strings.ToLower(m[2])
	switch {
	case unit == "ms":
		n /= 1000
	case strings.HasPrefix(unit, "mi"), unit == "m":
		n *= 60
	case strings.HasPrefix(unit, "h"):
		n *= 3600
	case strings.HasPrefix(unit, "d"):
		n *= 86400
	}
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(math.Ceil(n))
}
