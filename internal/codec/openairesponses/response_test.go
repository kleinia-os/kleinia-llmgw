package openairesponses

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"kleinia.io/llmgw/internal/ir"
)

func keySet(m map[string]any) map[string]bool {
	s := make(map[string]bool, len(m))
	for k := range m {
		s[k] = true
	}
	return s
}

// is reports deep equality of decoded JSON values.
func is(got, want any) bool {
	return reflect.DeepEqual(got, want)
}

func sameKeys(t *testing.T, what string, got, want map[string]any) {
	t.Helper()
	g, w := keySet(got), keySet(want)
	for k := range g {
		if !w[k] {
			t.Errorf("%s: unexpected key %q (golden keys: %v)", what, k, w)
		}
	}
	for k := range w {
		if !g[k] {
			t.Errorf("%s: missing key %q", what, k)
		}
	}
}

// goldenOutputItem loads a golden response file and returns the first output
// item of the given type, for structural (key-set) comparison.
func goldenOutputItem(t *testing.T, file, itemType string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Output []json.RawMessage `json:"output"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	for _, it := range g.Output {
		var probe struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(it, &probe); err != nil {
			t.Fatal(err)
		}
		if probe.Type == itemType {
			var m map[string]any
			if err := json.Unmarshal(it, &m); err != nil {
				t.Fatal(err)
			}
			return m
		}
	}
	t.Fatalf("%s: no output item of type %s", file, itemType)
	return nil
}

func writeResponse(t *testing.T, res ir.Response) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	if err := WriteClientResponse(rec, res); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content-type = %q", ct)
	}
	var env map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("bad body: %v", err)
	}
	return rec, env
}

func TestWriteClientResponsePlain(t *testing.T) {
	_, env := writeResponse(t, ir.Response{
		Model: "test-model",
		Content: []ir.Part{
			{Type: ir.PartThinking, Text: "推理原文"},
			{Type: ir.PartText, Text: "最终回答"},
		},
		FinishReason: ir.FinishStop,
		Usage:        ir.Usage{InputTokens: 34, OutputTokens: 114},
	})

	if id, _ := env["id"].(string); !strings.HasPrefix(id, "resp_") {
		t.Fatalf("id = %v", env["id"])
	}
	if env["object"] != "response" || env["status"] != "completed" || env["model"] != "test-model" {
		t.Fatalf("envelope = %v", env)
	}
	if env["error"] != nil || env["incomplete_details"] != nil {
		t.Fatalf("error/incomplete_details should be null: %v / %v", env["error"], env["incomplete_details"])
	}
	if env["usage"] == nil {
		t.Fatal("usage missing")
	}

	out := env["output"].([]any)
	if len(out) != 2 {
		t.Fatalf("output len = %d", len(out))
	}
	rs := out[0].(map[string]any)
	msg := out[1].(map[string]any)

	// Structure must match golden resp_plain.json exactly (key sets).
	sameKeys(t, "reasoning item", rs, goldenOutputItem(t, "resp_plain.json", "reasoning"))
	sameKeys(t, "message item", msg, goldenOutputItem(t, "resp_plain.json", "message"))
	if rs["type"] != "reasoning" || !strings.HasPrefix(rs["id"].(string), "rs_") {
		t.Fatalf("reasoning item = %v", rs)
	}
	sum := rs["summary"].([]any)[0].(map[string]any)
	sameKeys(t, "summary part", sum, goldenOutputItem(t, "resp_plain.json", "reasoning")["summary"].([]any)[0].(map[string]any))
	if sum["type"] != "summary_text" || sum["text"] != "推理原文" {
		t.Fatalf("summary = %v", sum)
	}

	if msg["role"] != "assistant" || msg["status"] != "completed" {
		t.Fatalf("message item = %v", msg)
	}
	cp := msg["content"].([]any)[0].(map[string]any)
	sameKeys(t, "content part", cp, goldenOutputItem(t, "resp_plain.json", "message")["content"].([]any)[0].(map[string]any))
	if cp["type"] != "output_text" || cp["text"] != "最终回答" {
		t.Fatalf("content part = %v", cp)
	}
	if len(cp["annotations"].([]any)) != 0 || len(cp["logprobs"].([]any)) != 0 {
		t.Fatalf("annotations/logprobs should be empty arrays: %v", cp)
	}

	u := env["usage"].(map[string]any)
	if u["input_tokens"] != float64(34) || u["output_tokens"] != float64(114) || u["total_tokens"] != float64(148) {
		t.Fatalf("usage = %v", u)
	}
	sameKeys(t, "usage", u, map[string]any{
		"input_tokens": 0, "input_tokens_details": 0, "output_tokens": 0,
		"output_tokens_details": 0, "total_tokens": 0,
	})
}

func TestWriteClientResponseToolCallBeforeMessage(t *testing.T) {
	// IR order text-first; wire order must be reasoning, function_calls,
	// then the message (Codex depends on tools preceding the message).
	_, env := writeResponse(t, ir.Response{
		Model: "test-model",
		Content: []ir.Part{
			{Type: ir.PartText, Text: "看天气"},
			{Type: ir.PartToolUse, ToolCallID: "call_00_f6cjso6e2ck984bd46iq7nlr",
				ToolName: "get_weather", ToolArgsJSON: `{"city": "北京"}`},
		},
		FinishReason: ir.FinishToolCalls,
		Usage:        ir.Usage{InputTokens: 302, OutputTokens: 47, CacheReadTokens: 256},
	})
	out := env["output"].([]any)
	if len(out) != 2 {
		t.Fatalf("output len = %d", len(out))
	}
	if out[0].(map[string]any)["type"] != "function_call" || out[1].(map[string]any)["type"] != "message" {
		t.Fatalf("output order = %v", out)
	}
	fc := out[0].(map[string]any)
	sameKeys(t, "function_call item", fc, goldenOutputItem(t, "resp_tools.json", "function_call"))
	if fc["call_id"] != "call_00_f6cjso6e2ck984bd46iq7nlr" || fc["name"] != "get_weather" ||
		fc["arguments"] != `{"city": "北京"}` || fc["status"] != "completed" {
		t.Fatalf("function_call item = %v", fc)
	}
	if !strings.HasPrefix(fc["id"].(string), "fc_") {
		t.Fatalf("function_call id = %v", fc["id"])
	}
	if env["status"] != "completed" {
		t.Fatalf("tool_calls finish must map to completed, got %v", env["status"])
	}
}

func TestWriteClientResponseIncomplete(t *testing.T) {
	_, env := writeResponse(t, ir.Response{
		Model:        "m",
		Content:      []ir.Part{{Type: ir.PartText, Text: "截断"}},
		FinishReason: ir.FinishLength,
	})
	if env["status"] != "incomplete" {
		t.Fatalf("status = %v", env["status"])
	}
	det := env["incomplete_details"].(map[string]any)
	if det["reason"] != "max_output_tokens" {
		t.Fatalf("incomplete_details = %v", det)
	}

	_, env = writeResponse(t, ir.Response{
		Model: "m", FinishReason: ir.FinishContentFilter,
	})
	if env["status"] != "incomplete" || env["incomplete_details"].(map[string]any)["reason"] != "content_filter" {
		t.Fatalf("content_filter mapping: %v", env["incomplete_details"])
	}
}

// Usage carries the token breakdowns next to the three totals, in the key
// set the sampled upstream emits.
func TestWriteClientResponseUsageDetails(t *testing.T) {
	_, env := writeResponse(t, ir.Response{
		Model:        "test-model",
		Content:      []ir.Part{{Type: ir.PartText, Text: "ok"}},
		FinishReason: ir.FinishStop,
		Usage:        ir.Usage{InputTokens: 302, OutputTokens: 47, CacheReadTokens: 256, ReasoningTokens: 8},
	})
	u := env["usage"].(map[string]any)
	sameKeys(t, "usage", u, map[string]any{
		"input_tokens": 0, "input_tokens_details": 0, "output_tokens": 0,
		"output_tokens_details": 0, "total_tokens": 0,
	})
	in := u["input_tokens_details"].(map[string]any)
	if len(in) != 1 || in["cached_tokens"] != float64(256) {
		t.Fatalf("input_tokens_details = %v, want cached_tokens 256", in)
	}
	out := u["output_tokens_details"].(map[string]any)
	if len(out) != 1 || out["reasoning_tokens"] != float64(8) {
		t.Fatalf("output_tokens_details = %v, want reasoning_tokens 8", out)
	}
	if u["input_tokens"] != float64(302) || u["output_tokens"] != float64(47) || u["total_tokens"] != float64(349) {
		t.Fatalf("usage totals = %v", u)
	}

	// A response without usage still carries both breakdowns, at zero.
	_, env = writeResponse(t, ir.Response{Model: "m", FinishReason: ir.FinishStop})
	u = env["usage"].(map[string]any)
	if in := u["input_tokens_details"].(map[string]any); in["cached_tokens"] != float64(0) {
		t.Fatalf("input_tokens_details = %v, want cached_tokens 0", in)
	}
	if out := u["output_tokens_details"].(map[string]any); out["reasoning_tokens"] != float64(0) {
		t.Fatalf("output_tokens_details = %v, want reasoning_tokens 0", out)
	}
}

// Refusals are content parts of the assistant message: the refusal text
// travels in the "refusal" member, in the order the parts were produced.
func TestWriteClientResponseRefusal(t *testing.T) {
	_, env := writeResponse(t, ir.Response{
		Model: "m",
		Content: []ir.Part{
			{Type: ir.PartThinking, Text: "hmm"},
			{Type: ir.PartText, Text: "I can't help with"},
			{Type: ir.PartRefusal, Text: "bypassing safety measures."},
		},
		FinishReason: ir.FinishStop,
	})
	out := env["output"].([]any)
	if len(out) != 2 || out[0].(map[string]any)["type"] != "reasoning" || out[1].(map[string]any)["type"] != "message" {
		t.Fatalf("output = %v", out)
	}
	content := out[1].(map[string]any)["content"].([]any)
	if len(content) != 2 {
		t.Fatalf("message content = %v", content)
	}
	sameKeys(t, "refusal part", content[1].(map[string]any), map[string]any{"type": 0, "refusal": 0})
	if !is(content[1], map[string]any{"type": "refusal", "refusal": "bypassing safety measures."}) {
		t.Fatalf("refusal part = %v", content[1])
	}
	if text := content[0].(map[string]any); text["type"] != "output_text" || text["text"] != "I can't help with" {
		t.Fatalf("text part = %v", text)
	}

	_, env = writeResponse(t, ir.Response{
		Model:        "m",
		Content:      []ir.Part{{Type: ir.PartRefusal, Text: "no"}},
		FinishReason: ir.FinishStop,
	})
	out = env["output"].([]any)
	if len(out) != 1 || out[0].(map[string]any)["role"] != "assistant" {
		t.Fatalf("output = %v", out)
	}
	content = out[0].(map[string]any)["content"].([]any)
	if len(content) != 1 || !is(content[0], map[string]any{"type": "refusal", "refusal": "no"}) {
		t.Fatalf("message content = %v", content)
	}
}

// The error type follows the HTTP status; code is the IR kind, except for a
// 404, which reports model_not_found.
func TestWriteClientError(t *testing.T) {
	tests := []struct {
		status   int
		kind     string
		wantType string
		wantCode any
	}{
		{http.StatusBadRequest, "invalid_request", "invalid_request_error", "invalid_request"},
		{http.StatusBadRequest, "", "invalid_request_error", nil},
		{http.StatusUnauthorized, ir.ErrInvalidKey, "authentication_error", ir.ErrInvalidKey},
		{http.StatusForbidden, ir.ErrInvalidKey, "permission_error", ir.ErrInvalidKey},
		{http.StatusNotFound, ir.ErrNotFound, "invalid_request_error", "model_not_found"},
		{http.StatusNotFound, "model_not_found", "invalid_request_error", "model_not_found"},
		{http.StatusNotFound, "", "invalid_request_error", "model_not_found"},
		{http.StatusRequestTimeout, ir.ErrUpstream, "request_timeout", ir.ErrUpstream},
		{http.StatusRequestEntityTooLarge, "", "request_too_large", nil},
		{http.StatusTooManyRequests, ir.ErrRateLimited, "rate_limit_error", ir.ErrRateLimited},
		{http.StatusTooManyRequests, ir.ErrQuota, "rate_limit_error", ir.ErrQuota},
		{http.StatusInternalServerError, ir.ErrUpstream, "server_error", ir.ErrUpstream},
		{http.StatusBadGateway, "upstream_error", "server_error", "upstream_error"},
		{http.StatusNotAcceptable, "", "invalid_request_error", nil},
	}
	for _, tt := range tests {
		rec := httptest.NewRecorder()
		if err := WriteClientError(rec, tt.status, tt.kind, "slow down"); err != nil {
			t.Fatal(err)
		}
		if rec.Code != tt.status {
			t.Fatalf("status %d: wrote %d", tt.status, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("status %d: content-type = %q", tt.status, ct)
		}
		var body struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Param   any    `json:"param"`
				Code    any    `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("status %d: %v", tt.status, err)
		}
		if body.Error.Message != "slow down" || body.Error.Type != tt.wantType || body.Error.Code != tt.wantCode {
			t.Fatalf("status %d kind %q: error envelope = %+v, want type %q code %v",
				tt.status, tt.kind, body.Error, tt.wantType, tt.wantCode)
		}
		if body.Error.Param != nil {
			t.Fatalf("status %d: param should be null: %+v", tt.status, body.Error)
		}
	}
}
