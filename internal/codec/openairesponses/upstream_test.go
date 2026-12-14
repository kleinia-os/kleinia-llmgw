package openairesponses

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"kleinia.io/llmgw/internal/ir"
)

func readTestdata(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read testdata %s: %v", name, err)
	}
	return string(data)
}

// ---- BuildUpstreamRequest ----

// A Responses client request parses into IR and rebuilds as an upstream
// /responses request. Only what the IR carries is sent: reasoning.effort is
// translated, the store hint is dropped on this path (same-protocol
// forwarding carries the original body instead).
const upstreamRoundtripClientBody = `{
  "model": "alias-ds",
  "instructions": "你是天气助手",
  "input": [
    {"role": "user", "content": [{"type": "input_text", "text": "北京天气怎么样？"}]},
    {"type": "reasoning", "id": "rs_1",
     "summary": [{"type": "summary_text", "text": "用户问北京天气。"}]},
    {"type": "function_call", "call_id": "call_00_f6cjso6e2ck984bd46iq7nlr",
     "name": "get_weather", "arguments": "{\"city\": \"北京\"}"},
    {"type": "function_call_output", "call_id": "call_00_f6cjso6e2ck984bd46iq7nlr",
     "output": "{\"temp_c\":18,\"condition\":\"晴\"}"}
  ],
  "tools": [{"type": "function", "name": "get_weather", "description": "查询指定城市的当前天气",
             "parameters": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}],
  "tool_choice": "auto",
  "max_output_tokens": 128,
  "temperature": 0,
  "store": false,
  "reasoning": {"effort": "low"}
}`

func TestBuildUpstreamRequestRoundtrip(t *testing.T) {
	req, err := ParseClientRequest([]byte(upstreamRoundtripClientBody))
	if err != nil {
		t.Fatal(err)
	}
	hreq, err := BuildUpstreamRequest(context.Background(), "https://upstream.example.test/v1/", "sk-test", "ds-flash-upstream", req, false)
	if err != nil {
		t.Fatal(err)
	}
	if hreq.Method != http.MethodPost {
		t.Fatalf("method = %s", hreq.Method)
	}
	if got := hreq.URL.String(); got != "https://upstream.example.test/v1/responses" {
		t.Fatalf("url = %s", got)
	}
	h := hreq.Header
	if h.Get("Authorization") != "Bearer sk-test" {
		t.Fatalf("authorization = %q", h.Get("Authorization"))
	}
	if h.Get("Content-Type") != "application/json" || h.Get("Accept") != "application/json" {
		t.Fatalf("headers = %v", h)
	}

	body, err := io.ReadAll(hreq.Body)
	if err != nil {
		t.Fatal(err)
	}
	var b struct {
		Model           string            `json:"model"`
		Instructions    string            `json:"instructions"`
		Input           []json.RawMessage `json:"input"`
		MaxOutputTokens int64             `json:"max_output_tokens"`
		Temperature     *float64          `json:"temperature"`
		ToolChoice      string            `json:"tool_choice"`
		Stream          bool              `json:"stream"`
		Reasoning       json.RawMessage   `json:"reasoning"`
		Tools           []struct {
			Type        string          `json:"type"`
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &b); err != nil {
		t.Fatalf("body: %v\n%s", err, body)
	}
	if b.Model != "ds-flash-upstream" {
		t.Fatalf("model = %q, want resolved upstream name", b.Model)
	}
	if b.Instructions != "你是天气助手" {
		t.Fatalf("instructions = %q", b.Instructions)
	}
	if b.MaxOutputTokens != 128 || b.Temperature == nil || *b.Temperature != 0 {
		t.Fatalf("sampling = %d / %v", b.MaxOutputTokens, b.Temperature)
	}
	if b.ToolChoice != "auto" {
		t.Fatalf("tool_choice = %q", b.ToolChoice)
	}
	if b.Stream || strings.Contains(string(body), `"stream"`) {
		t.Fatalf("stream must be omitted for non-streaming: %s", body)
	}
	if len(b.Input) != 3 {
		t.Fatalf("input items = %s", body)
	}
	// item 0: user message with input_text
	var msg struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(b.Input[0], &msg); err != nil ||
		msg.Type != "message" || msg.Role != "user" ||
		len(msg.Content) != 1 || msg.Content[0].Type != "input_text" ||
		msg.Content[0].Text != "北京天气怎么样？" {
		t.Fatalf("input[0] = %s", b.Input[0])
	}
	// item 1: function_call (assistant thinking dropped — no signature to
	// replay), item 2: its function_call_output, immediately after.
	var call struct {
		Type      string `json:"type"`
		CallID    string `json:"call_id"`
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	if err := json.Unmarshal(b.Input[1], &call); err != nil ||
		call.Type != "function_call" || call.CallID != "call_00_f6cjso6e2ck984bd46iq7nlr" ||
		call.Name != "get_weather" || call.Arguments != `{"city": "北京"}` {
		t.Fatalf("input[1] = %s", b.Input[1])
	}
	var out struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
		Output string `json:"output"`
	}
	if err := json.Unmarshal(b.Input[2], &out); err != nil ||
		out.Type != "function_call_output" || out.CallID != "call_00_f6cjso6e2ck984bd46iq7nlr" ||
		out.Output != `{"temp_c":18,"condition":"晴"}` {
		t.Fatalf("input[2] = %s", b.Input[2])
	}
	// tools keep the flat Responses format, parameters verbatim
	if len(b.Tools) != 1 || b.Tools[0].Type != "function" || b.Tools[0].Name != "get_weather" ||
		b.Tools[0].Description != "查询指定城市的当前天气" {
		t.Fatalf("tools = %+v", b.Tools)
	}
	var schema struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(b.Tools[0].Parameters, &schema); err != nil || schema.Type != "object" {
		t.Fatalf("parameters = %s", b.Tools[0].Parameters)
	}
	// reasoning.effort is translated from the IR
	if string(b.Reasoning) != `{"effort":"low"}` {
		t.Fatalf("reasoning = %s", b.Reasoning)
	}
	if strings.Contains(string(body), `"store"`) {
		t.Fatalf("the store hint has no IR spelling and must not be sent: %s", body)
	}
}

func TestBuildUpstreamRequestDirectIR(t *testing.T) {
	temp, strict := 0.7, true
	req := ir.Request{
		Messages: []ir.Message{
			{Role: ir.RoleSystem, Content: []ir.Part{{Type: ir.PartText, Text: "第一条系统"}}},
			{Role: ir.RoleSystem, Content: []ir.Part{{Type: ir.PartText, Text: "第二条系统"}}},
			{Role: ir.RoleUser, Content: []ir.Part{
				{Type: ir.PartImage, ImageURL: "https://x/a.png"},
				{Type: ir.PartText, Text: "看图说话"},
			}},
			{Role: ir.RoleAssistant, Content: []ir.Part{
				{Type: ir.PartThinking, Text: "思考不回传"},
				{Type: ir.PartText, Text: "我不能"},
				{Type: ir.PartRefusal, Text: "帮助绕过安全措施。"},
				{Type: ir.PartToolUse, ToolCallID: "c1", ToolName: "fa", ToolArgsJSON: `{"q":1}`},
			}},
			{Role: ir.RoleTool, Content: []ir.Part{
				{Type: ir.PartToolResult, ToolCallID: "c1", ToolOutput: `{"r":2}`},
			}},
			{Role: ir.RoleAssistant, Content: []ir.Part{{Type: ir.PartText, Text: "结论"}}},
		},
		Tools: []ir.Tool{
			{Name: "fa", Description: "d", ParametersJSON: json.RawMessage(`{"type":"object"}`), Strict: &strict},
			{Name: "fb"},
		},
		ToolChoice: &ir.ToolChoice{Type: ir.ToolChoiceNone},
		ResponseFormat: &ir.ResponseFormat{
			Type: "json_schema", Name: "out", Strict: &strict, Schema: json.RawMessage(`{"type":"object"}`),
		},
		Sampling: ir.Sampling{Temperature: &temp, ReasoningEffort: "medium"},
	}
	hreq, err := BuildUpstreamRequest(context.Background(), "https://x/v1", "k", "m", req, true)
	if err != nil {
		t.Fatal(err)
	}
	if acc := hreq.Header.Get("Accept"); acc != "text/event-stream" {
		t.Fatalf("accept = %q", acc)
	}
	body, _ := io.ReadAll(hreq.Body)
	var generic map[string]any
	if err := json.Unmarshal(body, &generic); err != nil {
		t.Fatal(err)
	}
	if generic["instructions"] != "第一条系统\n第二条系统" {
		t.Fatalf("instructions = %v", generic["instructions"])
	}
	if _, ok := generic["max_output_tokens"]; ok {
		t.Fatal("unset max_output_tokens must be omitted (official spec: optional)")
	}
	if _, ok := generic["text"]; !ok {
		t.Fatalf("response format missing: %s", body)
	}
	wantText := map[string]any{"format": map[string]any{
		"type": "json_schema", "name": "out", "strict": true, "schema": map[string]any{"type": "object"},
	}}
	if got := generic["text"]; !reflect.DeepEqual(got, wantText) {
		t.Fatalf("text = %v, want %v", got, wantText)
	}
	wantReasoning := map[string]any{"effort": "medium"}
	if got := generic["reasoning"]; !reflect.DeepEqual(got, wantReasoning) {
		t.Fatalf("reasoning = %v, want %v", got, wantReasoning)
	}
	if generic["tool_choice"] != "none" {
		t.Fatalf("tool_choice = %v, want the string none", generic["tool_choice"])
	}
	tools := generic["tools"].([]any)
	if len(tools) != 2 {
		t.Fatalf("tools = %v", tools)
	}
	if fa := tools[0].(map[string]any); fa["type"] != "function" || fa["name"] != "fa" || fa["strict"] != true {
		t.Fatalf("tools[0] = %v, want strict true", fa)
	}
	fb := tools[1].(map[string]any)
	if _, ok := fb["strict"]; ok {
		t.Fatalf("tools[1] = %v, unset strict must be omitted", fb)
	}
	if generic["model"] != "m" {
		t.Fatalf("model = %v", generic["model"])
	}
	if v, ok := generic["stream"].(bool); !ok || !v {
		t.Fatalf("stream flag missing: %s", body)
	}
	// input item order: user(img+text), assistant message, function_call,
	// function_call_output, assistant message.
	items := generic["input"].([]any)
	if len(items) != 5 {
		t.Fatalf("input = %s", body)
	}
	wantTypes := []string{"message", "message", "function_call", "function_call_output", "message"}
	for i, want := range wantTypes {
		if items[i].(map[string]any)["type"] != want {
			t.Fatalf("input[%d].type = %v, want %s (%s)", i, items[i], want, body)
		}
	}
	userContent := items[0].(map[string]any)["content"].([]any)
	if userContent[0].(map[string]any)["type"] != "input_image" ||
		userContent[0].(map[string]any)["image_url"] != "https://x/a.png" ||
		userContent[1].(map[string]any)["type"] != "input_text" {
		t.Fatalf("user content = %v", userContent)
	}
	asst := items[1].(map[string]any)
	if asst["role"] != "assistant" {
		t.Fatalf("assistant message = %v", asst)
	}
	// the refusal is a content part of the assistant message, after its text
	wantContent := []any{
		map[string]any{"type": "output_text", "text": "我不能"},
		map[string]any{"type": "refusal", "refusal": "帮助绕过安全措施。"},
	}
	if !reflect.DeepEqual(asst["content"], wantContent) {
		t.Fatalf("assistant content = %v, want %v", asst["content"], wantContent)
	}
	if items[3].(map[string]any)["call_id"] != "c1" || items[2].(map[string]any)["call_id"] != "c1" {
		t.Fatalf("function_call / output not adjacent and paired: %s", body)
	}
}

// Structured knobs parsed from a client request come out in the flat
// Responses spellings on the cross-protocol build.
func TestBuildUpstreamRequestFromParsedClient(t *testing.T) {
	clientBody := `{"model":"alias","input":"hi","stream":false,
	  "reasoning":{"effort":"low"},
	  "text":{"format":{"type":"json_schema","name":"weather","strict":false,
	                   "schema":{"type":"object","properties":{"city":{"type":"string"}}}}},
	  "tools":[{"type":"function","name":"get_weather","strict":true,
	            "parameters":{"type":"object"}}]}`
	req, err := ParseClientRequest([]byte(clientBody))
	if err != nil {
		t.Fatal(err)
	}
	hreq, err := BuildUpstreamRequest(context.Background(), "https://x", "k", "m", req, false)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(hreq.Body)
	var b struct {
		Reasoning struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
		Text struct {
			Format struct {
				Type   string         `json:"type"`
				Name   string         `json:"name"`
				Strict *bool          `json:"strict"`
				Schema map[string]any `json:"schema"`
			} `json:"format"`
		} `json:"text"`
		Tools []struct {
			Type   string `json:"type"`
			Name   string `json:"name"`
			Strict *bool  `json:"strict"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &b); err != nil {
		t.Fatalf("%v\n%s", err, body)
	}
	if b.Reasoning.Effort != "low" {
		t.Fatalf("reasoning = %+v", b.Reasoning)
	}
	f := b.Text.Format
	if f.Type != "json_schema" || f.Name != "weather" || f.Strict == nil || *f.Strict ||
		len(f.Schema) != 2 {
		t.Fatalf("text.format = %+v", f)
	}
	if len(b.Tools) != 1 || b.Tools[0].Type != "function" || b.Tools[0].Name != "get_weather" ||
		b.Tools[0].Strict == nil || !*b.Tools[0].Strict {
		t.Fatalf("tools = %+v", b.Tools)
	}
}

func TestBuildUpstreamRequestResponseFormats(t *testing.T) {
	for _, tt := range []struct {
		name string
		rf   *ir.ResponseFormat
		want any    // the decoded "text" member; nil = absent
		err  string // non-empty: the build must fail with this fragment
	}{
		{name: "none", rf: nil, want: nil},
		{name: "json_object", rf: &ir.ResponseFormat{Type: "json_object"},
			want: map[string]any{"format": map[string]any{"type": "json_object"}}},
		{name: "unknown type", rf: &ir.ResponseFormat{Type: "grammar"}, err: `response format type "grammar"`},
		{name: "json_schema without schema", rf: &ir.ResponseFormat{Type: "json_schema", Name: "n"}, err: "requires name and schema"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := ir.Request{
				Messages:       []ir.Message{{Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartText, Text: "hi"}}}},
				ResponseFormat: tt.rf,
			}
			hreq, err := BuildUpstreamRequest(context.Background(), "https://x", "k", "m", req, false)
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(hreq.Body)
			var generic map[string]any
			if err := json.Unmarshal(body, &generic); err != nil {
				t.Fatal(err)
			}
			if got, ok := generic["text"]; (tt.want == nil && ok) || (tt.want != nil && !reflect.DeepEqual(got, tt.want)) {
				t.Fatalf("text = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildUpstreamRequestRaw(t *testing.T) {
	clientBody := []byte(`{
	  "model": "alias-ds",
	  "stream": false,
	  "input": [{"role": "user", "content": [{"type": "input_text", "text": "北京天气 <&> 怎么样？"}]}],
	  "tools": [{"type": "web_search_preview"}, {"type": "function", "name": "f", "strict": true}],
	  "text": {"format": {"type": "json_schema", "name": "w", "strict": true, "schema": {"type": "object"}}, "verbosity": "low"},
	  "reasoning": {"effort": "low", "summary": "detailed"},
	  "store": false, "background": true, "previous_response_id": "resp_1",
	  "top_logprobs": 3, "include": ["reasoning.encrypted_content"], "parallel_tool_calls": false,
	  "numbers": [1.50, 123456789012345678901234567890, -0.0, 1e3],
	  "nested": {"deep": [{"k": "v"}, null, true], "unicode": " café 🌦"}
	}`)
	hreq, err := BuildUpstreamRequestRaw(context.Background(), "https://upstream.example.test/v1/", "sk-test", "ds-flash-upstream", clientBody, false)
	if err != nil {
		t.Fatal(err)
	}
	if hreq.Method != http.MethodPost {
		t.Fatalf("method = %s", hreq.Method)
	}
	if got := hreq.URL.String(); got != "https://upstream.example.test/v1/responses" {
		t.Fatalf("url = %s", got)
	}
	h := hreq.Header
	if h.Get("Authorization") != "Bearer sk-test" {
		t.Fatalf("authorization = %q", h.Get("Authorization"))
	}
	if h.Get("Content-Type") != "application/json" || h.Get("Accept") != "application/json" {
		t.Fatalf("headers = %v", h)
	}

	sent, err := io.ReadAll(hreq.Body)
	if err != nil {
		t.Fatal(err)
	}
	var orig, got map[string]json.RawMessage
	if err := json.Unmarshal(clientBody, &orig); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(sent, &got); err != nil {
		t.Fatalf("sent body: %v\n%s", err, sent)
	}
	if len(got) != len(orig) {
		t.Fatalf("member count changed: %d sent, %d in the client body\n%s", len(got), len(orig), sent)
	}
	for k, v := range orig {
		switch k {
		case "model":
			if string(got["model"]) != `"ds-flash-upstream"` {
				t.Fatalf("model = %s, want the resolved upstream name", got["model"])
			}
		case "stream":
			if string(got["stream"]) != "false" {
				t.Fatalf("stream = %s, want false", got["stream"])
			}
		default:
			var wantJSON, gotJSON any
			if err := json.Unmarshal(v, &wantJSON); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(got[k], &gotJSON); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotJSON, wantJSON) {
				t.Fatalf("member %s altered:\n sent %s\n want %s", k, got[k], v)
			}
		}
	}
	// Values keep their bytes: number spellings and non-ASCII text are not
	// rewritten, markup characters are not escaped.
	sentStr := string(sent)
	for _, literal := range []string{"1.50", "123456789012345678901234567890", "-0.0", "1e3", "<&>", "café 🌦"} {
		if !strings.Contains(sentStr, literal) {
			t.Fatalf("literal %q rewritten:\n%s", literal, sentStr)
		}
	}
	if strings.Contains(sentStr, "\\u003c") {
		t.Fatalf("markup characters must not be escaped:\n%s", sentStr)
	}

	// stream is always written, also when the client omitted it.
	hreq, err = BuildUpstreamRequestRaw(context.Background(), "https://x/v1", "k", "m", []byte(`{"model":"a","input":"hi"}`), true)
	if err != nil {
		t.Fatal(err)
	}
	if acc := hreq.Header.Get("Accept"); acc != "text/event-stream" {
		t.Fatalf("accept = %q", acc)
	}
	sent, _ = io.ReadAll(hreq.Body)
	if string(sent) != `{"input":"hi","model":"m","stream":true}` {
		t.Fatalf("sent body = %s", sent)
	}

	// A body that is not a JSON object cannot be forwarded.
	for _, bad := range []string{``, `[]`, `null`, `{bad`, `"hi"`} {
		if _, err := BuildUpstreamRequestRaw(context.Background(), "https://x", "k", "m", []byte(bad), false); err == nil {
			t.Fatalf("BuildUpstreamRequestRaw(%s) succeeded, want error", bad)
		}
	}
}

func TestCheckCrossProtocol(t *testing.T) {
	seed, topK := int64(7), int64(40)
	req := ir.Request{
		Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartText, Text: "hi"}}}},
		Sampling: ir.Sampling{Stop: []string{"\n"}, Seed: &seed, TopK: &topK, ReasoningEffort: "low"},
	}
	if err := CheckCrossProtocol(req); err != nil {
		t.Fatalf("expressible request refused: %v", err)
	}
	req.Unsupported = []string{"tools[type=web_search_preview]", "logprobs"}
	err := CheckCrossProtocol(req)
	if err == nil || err.Error() != "cannot translate to the OpenAI Responses protocol: unsupported tools[type=web_search_preview], logprobs" {
		t.Fatalf("CheckCrossProtocol = %v", err)
	}

	// End to end: a client request carrying an inexpressible feature is
	// refused before routing instead of being translated with the feature dropped.
	req, err = ParseClientRequest([]byte(`{"model":"m","input":"hi","background":true}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckCrossProtocol(req); err == nil || !strings.Contains(err.Error(), "background mode") {
		t.Fatalf("CheckCrossProtocol = %v, want the background mode refusal", err)
	}
}

func TestBuildUpstreamRequestToolChoiceAndErrors(t *testing.T) {
	for _, tc := range []struct {
		choice ir.ToolChoice
		want   string
	}{
		{ir.ToolChoice{Type: ir.ToolChoiceAuto}, `"tool_choice":"auto"`},
		{ir.ToolChoice{Type: ir.ToolChoiceNone}, `"tool_choice":"none"`},
		{ir.ToolChoice{Type: ir.ToolChoiceRequired}, `"tool_choice":"required"`},
		{ir.ToolChoice{Type: ir.ToolChoiceNamed, Name: "get_weather"}, `"tool_choice":{"type":"function","name":"get_weather"}`},
	} {
		req := ir.Request{
			Messages:   []ir.Message{{Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartText, Text: "hi"}}}},
			ToolChoice: &tc.choice,
		}
		hreq, err := BuildUpstreamRequest(context.Background(), "https://x", "k", "m", req, false)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(hreq.Body)
		if !strings.Contains(string(body), tc.want) {
			t.Fatalf("tool_choice %v: body = %s", tc.choice, body)
		}
	}
	// system-only conversation has no input items to send
	req := ir.Request{Messages: []ir.Message{{Role: ir.RoleSystem, Content: []ir.Part{{Type: ir.PartText, Text: "sys"}}}}}
	if _, err := BuildUpstreamRequest(context.Background(), "https://x", "k", "m", req, false); err == nil {
		t.Fatal("expected error for empty input")
	}
}

// ---- ParseUpstreamBody ----

func TestParseUpstreamBodyGolden(t *testing.T) {
	t.Run("resp_plain", func(t *testing.T) {
		res, err := ParseUpstreamBody([]byte(readTestdata(t, "resp_plain.json")))
		if err != nil {
			t.Fatal(err)
		}
		if res.Model != "test-model" || res.FinishReason != ir.FinishStop {
			t.Fatalf("model=%q finish=%q", res.Model, res.FinishReason)
		}
		if len(res.Content) != 2 || res.Content[0].Type != ir.PartThinking || res.Content[1].Type != ir.PartText {
			t.Fatalf("content = %+v", res.Content)
		}
		if !strings.HasPrefix(res.Content[0].Text, "我们需要回答中文一句话自我介绍") {
			t.Fatalf("thinking = %q", res.Content[0].Text)
		}
		want := ir.Usage{InputTokens: 34, OutputTokens: 114, ReasoningTokens: 93}
		if res.Usage != want {
			t.Fatalf("usage = %+v, want %+v", res.Usage, want)
		}
	})
	t.Run("resp_tools", func(t *testing.T) {
		res, err := ParseUpstreamBody([]byte(readTestdata(t, "resp_tools.json")))
		if err != nil {
			t.Fatal(err)
		}
		if res.FinishReason != ir.FinishToolCalls {
			t.Fatalf("finish = %q", res.FinishReason)
		}
		if len(res.Content) != 2 || res.Content[0].Type != ir.PartThinking || res.Content[1].Type != ir.PartToolUse {
			t.Fatalf("content = %+v", res.Content)
		}
		tu := res.Content[1]
		if tu.ToolCallID != "call_00_f6cjso6e2ck984bd46iq7nlr" || tu.ToolName != "get_weather" ||
			tu.ToolArgsJSON != `{"city": "北京"}` {
			t.Fatalf("tool part = %+v", tu)
		}
		want := ir.Usage{InputTokens: 302, OutputTokens: 47, CacheReadTokens: 256, ReasoningTokens: 8}
		if res.Usage != want {
			t.Fatalf("usage = %+v, want %+v", res.Usage, want)
		}
	})
	t.Run("resp_tools_roundtrip", func(t *testing.T) {
		res, err := ParseUpstreamBody([]byte(readTestdata(t, "resp_tools_roundtrip.json")))
		if err != nil {
			t.Fatal(err)
		}
		if res.FinishReason != ir.FinishStop {
			t.Fatalf("finish = %q", res.FinishReason)
		}
		want := ir.Usage{InputTokens: 371, OutputTokens: 49, CacheReadTokens: 256, ReasoningTokens: 18}
		if res.Usage != want {
			t.Fatalf("usage = %+v, want %+v", res.Usage, want)
		}
		if len(res.Content) != 2 || res.Content[1].Text == "" {
			t.Fatalf("content = %+v", res.Content)
		}
	})
}

func TestParseUpstreamBodyIncomplete(t *testing.T) {
	res, err := ParseUpstreamBody([]byte(`{"id":"resp_x","object":"response","status":"incomplete",
	  "incomplete_details":{"reason":"max_output_tokens"},"model":"m",
	  "output":[{"id":"msg_1","type":"message","role":"assistant","status":"incomplete",
	             "content":[{"type":"output_text","text":"截断","annotations":[],"logprobs":[]}]}],
	  "usage":{"input_tokens":10,"output_tokens":128,"total_tokens":138}}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.FinishReason != ir.FinishLength || len(res.Content) != 1 ||
		res.Content[0].Text != "截断" ||
		res.Usage.InputTokens != 10 || res.Usage.OutputTokens != 128 {
		t.Fatalf("incomplete parse = %+v", res)
	}
	res, err = ParseUpstreamBody([]byte(`{"id":"resp_x","status":"incomplete",
	  "incomplete_details":{"reason":"content_filter"},"model":"m","output":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.FinishReason != ir.FinishContentFilter {
		t.Fatalf("content_filter finish = %q", res.FinishReason)
	}
}

func TestParseUpstreamBodyErrors(t *testing.T) {
	// Bodies copied verbatim from captured upstream responses plus the
	// failed-response shape.
	tests := []struct {
		name       string
		body       string
		wantKind   string
		wantStatus int
	}{
		{
			name:       "upstream invalid key 401",
			body:       `{"error": {"code": "", "message": "无效的令牌 (request id: 202610280744446814284898268d9d6d8IB5Jhx)", "type": "new_api_error"}}`,
			wantKind:   ir.ErrInvalidKey,
			wantStatus: 401,
		},
		{
			name:       "upstream model forbidden 403",
			body:       `{"error": {"code": "", "message": "该令牌无权访问模型 nonexistent-model-xyz (request id: 2026102807444460800504682694d6t83qwcu4)", "type": "new_api_error"}}`,
			wantKind:   ir.ErrInvalidKey,
			wantStatus: 403,
		},
		{
			name:       "upstream missing field 400",
			body:       `{"error": {"message": "field messages is required (request id: 202610280745215914284898268d9d6dJbo0KEpz)", "type": "new_api_error", "param": "", "code": "invalid_request"}}`,
			wantKind:   ir.ErrUpstream,
			wantStatus: 400,
		},
		{
			name:       "upstream invalid json 400 (no code)",
			body:       `{"error": {"code": "", "message": "无效的请求，invalid JSON request body (request id: 202610280745216322209218268d9d6G7oXo0s8)", "type": "new_api_error"}}`,
			wantKind:   ir.ErrUpstream,
			wantStatus: 400,
		},
		{
			name:       "upstream context length",
			body:       `{"error": {"code": "", "message": "This model's maximum context length is 8192 tokens, however you requested 20000 tokens", "type": "new_api_error"}}`,
			wantKind:   ir.ErrContextLength,
			wantStatus: 400,
		},
		{
			name:       "new_api_error top-level variant",
			body:       `{"new_api_error": {"message": "无效的令牌", "type": "new_api_error"}}`,
			wantKind:   ir.ErrInvalidKey,
			wantStatus: 401,
		},
		{
			name:       "status failed response object",
			body:       `{"id":"resp_x","object":"response","status":"failed","error":{"code":"server_error","message":"The model is overloaded"},"model":"m","output":[]}`,
			wantKind:   ir.ErrUpstream,
			wantStatus: 502,
		},
		{
			name:       "unknown envelope falls back to upstream error",
			body:       `{"error":{"message":"something odd","type":"weird"}}`,
			wantKind:   ir.ErrUpstream,
			wantStatus: 502,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseUpstreamBody([]byte(tt.body))
			if err == nil {
				t.Fatal("expected error")
			}
			var ue *ir.UpstreamError
			if !errors.As(err, &ue) {
				t.Fatalf("error %v is not *ir.UpstreamError", err)
			}
			if ue.Kind != tt.wantKind || ue.Status != tt.wantStatus {
				t.Fatalf("got kind=%q status=%d, want kind=%q status=%d",
					ue.Kind, ue.Status, tt.wantKind, tt.wantStatus)
			}
			if ue.Message == "" {
				t.Fatal("empty message")
			}
		})
	}

	// Bodies that are valid JSON but not a response object: no output
	// array, or a discriminator (object / type) that is not "response".
	// These carry no upstream failure status, so Status stays 0.
	for _, body := range []string{
		`{"ok":true}`,
		`[]`,
		`{"object":"list","data":[]}`,
		`{"type":"error","message":"boom"}`,
		`{"id":"resp_x","object":"response","status":"completed","model":"m"}`,
		`{"id":"resp_x","object":"response","status":"completed","model":"m","output":null}`,
	} {
		_, err := ParseUpstreamBody([]byte(body))
		if err == nil {
			t.Fatalf("ParseUpstreamBody(%s) succeeded, want error", body)
		}
		var ue *ir.UpstreamError
		if !errors.As(err, &ue) {
			t.Fatalf("%s: error %v is not *ir.UpstreamError", body, err)
		}
		if ue.Kind != ir.ErrUpstream || ue.Message == "" {
			t.Fatalf("%s: kind=%q message=%q", body, ue.Kind, ue.Message)
		}
		if ue.Status != 0 {
			t.Fatalf("%s: status = %d, want 0", body, ue.Status)
		}
	}

	// No envelope at all: the raw body is the message, with the generic 502.
	for _, body := range []string{`<html>gateway timeout</html>`, `{"id":"resp_x","status":"failed"}`} {
		_, err := ParseUpstreamBody([]byte(body))
		if err == nil {
			t.Fatalf("ParseUpstreamBody(%s) succeeded, want error", body)
		}
		var ue *ir.UpstreamError
		if !errors.As(err, &ue) || ue.Kind != ir.ErrUpstream || ue.Status != 502 || ue.Message == "" {
			t.Fatalf("%s: error = %v", body, err)
		}
	}

	// A response object is recognized by its output array; the object
	// discriminator is optional, and type is accepted in its place.
	res, err := ParseUpstreamBody([]byte(`{"id":"resp_x","type":"response","status":"completed","model":"m",
	  "output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}]}`))
	if err != nil || res.Content[0].Text != "hi" {
		t.Fatalf("type-discriminated response: res=%+v err=%v", res, err)
	}
}

func TestParseUpstreamBodyRefusalAndReasoningContent(t *testing.T) {
	t.Run("refusal part", func(t *testing.T) {
		res, err := ParseUpstreamBody([]byte(`{"id":"resp_x","object":"response","status":"completed","model":"m",
		  "output":[{"id":"msg_1","type":"message","role":"assistant","status":"completed","content":[
		    {"type":"output_text","text":"I can't help with","annotations":[]},
		    {"type":"refusal","refusal":"bypassing safety measures."}]}],
		  "usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}`))
		if err != nil {
			t.Fatal(err)
		}
		want := []ir.Part{
			{Type: ir.PartText, Text: "I can't help with"},
			{Type: ir.PartRefusal, Text: "bypassing safety measures."},
		}
		if !reflect.DeepEqual(res.Content, want) {
			t.Fatalf("content mismatch:\n got %+v\nwant %+v", res.Content, want)
		}
		if res.FinishReason != ir.FinishStop {
			t.Fatalf("finish = %q", res.FinishReason)
		}
	})
	t.Run("reasoning text under content", func(t *testing.T) {
		res, err := ParseUpstreamBody([]byte(`{"id":"resp_x","object":"response","status":"completed","model":"m",
		  "output":[
		    {"id":"rs_1","type":"reasoning","summary":[],
		     "content":[{"type":"reasoning_text","text":"weighing the "},{"type":"reasoning_text","text":"options."}]},
		    {"id":"rs_2","type":"reasoning","summary":[{"type":"summary_text","text":"s."}],
		     "content":[{"type":"reasoning_text","text":" c."},{"type":"encrypted_content","encrypted_content":"gAAAA"}]},
		    {"id":"rs_3","type":"reasoning","summary":[],"content":[{"type":"encrypted_content","encrypted_content":"gAAAA"}]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		// summary and content are both read; an item without text yields nothing
		want := []ir.Part{
			{Type: ir.PartThinking, Text: "weighing the options."},
			{Type: ir.PartThinking, Text: "s. c."},
		}
		if !reflect.DeepEqual(res.Content, want) {
			t.Fatalf("content mismatch:\n got %+v\nwant %+v", res.Content, want)
		}
	})
}

// ---- UpstreamStreamParser ----

// feedSSE performs the SSE framing the server does on raw upstream text and
// feeds every complete event to p: blocks separated by blank lines, an
// "event:" line naming the block, "data:" lines joined with newlines, ":"
// comment lines dropped.
func feedSSE(t *testing.T, p *UpstreamStreamParser, raw string) []ir.StreamEvent {
	t.Helper()
	var evs []ir.StreamEvent
	var name string
	var data []string
	dispatch := func() {
		if len(data) > 0 {
			got, err := p.Event(name, strings.Join(data, "\n"))
			if err != nil {
				t.Fatalf("event %q: %v", name, err)
			}
			evs = append(evs, got...)
		}
		name, data = "", nil
	}
	for _, line := range strings.Split(raw, "\n") {
		switch {
		case line == "":
			dispatch()
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	dispatch()
	return evs
}

func countKinds(evs []ir.StreamEvent) map[ir.StreamKind]int {
	c := map[ir.StreamKind]int{}
	for _, ev := range evs {
		c[ev.Kind]++
	}
	return c
}

// The real upstream stream (46 SSE events, testdata resp_stream.txt): created →
// 27 thinking deltas → 6 text deltas → completed with usage.
func TestUpstreamStreamParserGolden(t *testing.T) {
	p := NewUpstreamStreamParser()
	if p.Finished() {
		t.Fatal("a fresh parser is not finished")
	}
	evs := feedSSE(t, p, readTestdata(t, "resp_stream.txt"))

	want := map[ir.StreamKind]int{
		ir.EvStart:         1,
		ir.EvThinkingDelta: 27,
		ir.EvTextDelta:     6,
		ir.EvUsage:         1,
		ir.EvFinish:        1,
	}
	if got := countKinds(evs); !reflect.DeepEqual(got, want) {
		t.Fatalf("event census = %v, want %v", got, want)
	}
	if evs[0].Kind != ir.EvStart || evs[0].Model != "test-model" {
		t.Fatalf("first event = %+v", evs[0])
	}
	// all thinking deltas precede all text deltas
	lastThink, firstText := -1, -1
	for i, ev := range evs {
		if ev.Kind == ir.EvThinkingDelta {
			lastThink = i
		}
		if ev.Kind == ir.EvTextDelta && firstText < 0 {
			firstText = i
		}
	}
	if !(lastThink < firstText) {
		t.Fatalf("thinking/text interleave: lastThink=%d firstText=%d", lastThink, firstText)
	}
	// joined thinking text equals the golden's own done text
	names, datas := parseSSE(t, readTestdata(t, "resp_stream.txt"))
	wantThink, _ := lastData(t, names, datas, "response.reasoning_summary_text.done")["text"].(string)
	var gotThink strings.Builder
	for _, ev := range evs {
		if ev.Kind == ir.EvThinkingDelta {
			gotThink.WriteString(ev.Text)
		}
	}
	if gotThink.String() != wantThink {
		t.Fatalf("joined thinking = %q, want %q", gotThink.String(), wantThink)
	}
	// terminal pair: usage then finish(stop)
	if evs[len(evs)-2].Kind != ir.EvUsage || evs[len(evs)-1].Kind != ir.EvFinish ||
		evs[len(evs)-1].Finish != ir.FinishStop {
		t.Fatalf("terminal events = %+v %+v", evs[len(evs)-2], evs[len(evs)-1])
	}
	wantUsage := ir.Usage{InputTokens: 34, OutputTokens: 90, ReasoningTokens: 71}
	if evs[len(evs)-2].Usage != wantUsage {
		t.Fatalf("usage = %+v, want %+v", evs[len(evs)-2].Usage, wantUsage)
	}
	if !p.Finished() {
		t.Fatal("response.completed must finish the parser")
	}
}

// No golden sample exists for streamed tool calls, so testdata carries a
// stream built from the official event shapes (item ids fc_…, call ids
// call_00_…, arguments.done followed by output_item.done — the parser must
// close the tool exactly once).
func TestUpstreamStreamParserToolCall(t *testing.T) {
	evs := feedSSE(t, NewUpstreamStreamParser(), readTestdata(t, "resp_tools_stream.txt"))
	want := []ir.StreamEvent{
		{Kind: ir.EvStart, Model: "test-model"},
		{Kind: ir.EvThinkingDelta, Text: "用户问北京天气。调用工具。"},
		{Kind: ir.EvToolStart, ToolID: "call_00_testtool00000000000001", ToolName: "get_weather"},
		{Kind: ir.EvToolDelta, ToolID: "call_00_testtool00000000000001", Text: `{"city"`},
		{Kind: ir.EvToolDelta, ToolID: "call_00_testtool00000000000001", Text: `: "北京"}`},
		{Kind: ir.EvToolEnd, ToolID: "call_00_testtool00000000000001"},
		{Kind: ir.EvUsage, Usage: ir.Usage{InputTokens: 302, OutputTokens: 47, CacheReadTokens: 256, ReasoningTokens: 8}},
		{Kind: ir.EvFinish, Finish: ir.FinishToolCalls},
	}
	if !reflect.DeepEqual(evs, want) {
		t.Fatalf("events mismatch:\n got %+v\nwant %+v", evs, want)
	}
}

func TestUpstreamStreamParserVariants(t *testing.T) {
	t.Run("data-only frames and lazy start", func(t *testing.T) {
		evs := feedSSE(t, NewUpstreamStreamParser(),
			`data: {"type":"response.output_text.delta","delta":"你好","sequence_number":0}`)
		want := []ir.StreamEvent{{Kind: ir.EvStart}, {Kind: ir.EvTextDelta, Text: "你好"}}
		if !reflect.DeepEqual(evs, want) {
			t.Fatalf("events = %+v", evs)
		}
	})
	t.Run("multi-line data is joined with newlines", func(t *testing.T) {
		evs := feedSSE(t, NewUpstreamStreamParser(), strings.Join([]string{
			`event: response.output_text.delta`,
			`data: {"type":"response.output_text.delta",`,
			`data:  "delta":"你好"}`,
			``,
		}, "\n"))
		want := []ir.StreamEvent{{Kind: ir.EvStart}, {Kind: ir.EvTextDelta, Text: "你好"}}
		if !reflect.DeepEqual(evs, want) {
			t.Fatalf("events = %+v", evs)
		}
	})
	t.Run("refusal delta", func(t *testing.T) {
		evs := feedSSE(t, NewUpstreamStreamParser(), strings.Join([]string{
			`event: response.created`,
			`data: {"response":{"model":"m"},"type":"response.created","sequence_number":0}`,
			``,
			`event: response.refusal.delta`,
			`data: {"item_id":"msg_1","output_index":0,"content_index":0,"delta":"I can't","type":"response.refusal.delta","sequence_number":1}`,
			``,
			`event: response.output_text.delta`,
			`data: {"item_id":"msg_2","output_index":1,"content_index":0,"delta":"instead","type":"response.output_text.delta","sequence_number":2}`,
			``,
			`event: response.completed`,
			`data: {"response":{"status":"completed","model":"m","usage":{"input_tokens":5,"output_tokens":2}},"type":"response.completed","sequence_number":3}`,
			``,
		}, "\n"))
		want := []ir.StreamEvent{
			{Kind: ir.EvStart, Model: "m"},
			{Kind: ir.EvRefusalDelta, Text: "I can't"},
			{Kind: ir.EvTextDelta, Text: "instead"},
			{Kind: ir.EvUsage, Usage: ir.Usage{InputTokens: 5, OutputTokens: 2}},
			{Kind: ir.EvFinish, Finish: ir.FinishStop},
		}
		if !reflect.DeepEqual(evs, want) {
			t.Fatalf("events mismatch:\n got %+v\nwant %+v", evs, want)
		}
	})
	t.Run("incomplete finishes length", func(t *testing.T) {
		evs := feedSSE(t, NewUpstreamStreamParser(), strings.Join([]string{
			`event: response.created`,
			`data: {"response":{"model":"m"},"type":"response.created","sequence_number":0}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"截","sequence_number":1}`,
			``,
			`event: response.incomplete`,
			`data: {"response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":5,"output_tokens":1,"total_tokens":6}},"type":"response.incomplete","sequence_number":2}`,
			``,
		}, "\n"))
		if len(evs) != 4 || evs[3].Kind != ir.EvFinish || evs[3].Finish != ir.FinishLength ||
			evs[2].Kind != ir.EvUsage || evs[2].Usage.InputTokens != 5 {
			t.Fatalf("events = %+v", evs)
		}
	})
	t.Run("incomplete finishes content_filter", func(t *testing.T) {
		evs := feedSSE(t, NewUpstreamStreamParser(),
			`event: response.incomplete`+"\n"+
				`data: {"response":{"status":"incomplete","incomplete_details":{"reason":"content_filter"}},"type":"response.incomplete"}`+"\n")
		if len(evs) != 1 || evs[0].Kind != ir.EvFinish || evs[0].Finish != ir.FinishContentFilter {
			t.Fatalf("events = %+v", evs)
		}
	})
	t.Run("failed classifies from error payload", func(t *testing.T) {
		p := NewUpstreamStreamParser()
		evs := feedSSE(t, p, strings.Join([]string{
			`event: response.created`,
			`data: {"response":{"model":"m"},"type":"response.created"}`,
			``,
			`event: response.failed`,
			`data: {"response":{"status":"failed","error":{"code":"server_error","message":"upstream exploded"}},"type":"response.failed"}`,
			``,
			`data: {"type":"response.output_text.delta","delta":"late"}`,
			``,
			`event: response.completed`,
			`data: {"response":{"status":"completed"},"type":"response.completed"}`,
			``,
		}, "\n"))
		if len(evs) != 2 || evs[1].Kind != ir.EvError {
			t.Fatalf("events = %+v", evs)
		}
		ev := evs[1]
		if ev.ErrCode != ir.ErrUpstream || ev.ErrMsg != "upstream exploded" || ev.HTTPStatus != 502 {
			t.Fatalf("error event = %+v", ev)
		}
		if !p.Finished() {
			t.Fatal("response.failed must finish the parser")
		}
	})
	t.Run("failed without an error object still fails", func(t *testing.T) {
		evs := feedSSE(t, NewUpstreamStreamParser(),
			`event: response.failed`+"\n"+`data: {"response":{"status":"failed"},"type":"response.failed"}`+"\n")
		if len(evs) != 1 || evs[0].Kind != ir.EvError || evs[0].ErrCode != ir.ErrUpstream ||
			!strings.Contains(evs[0].ErrMsg, "response.failed") {
			t.Fatalf("events = %+v", evs)
		}
	})
	t.Run("bare error frame classifies rate limit", func(t *testing.T) {
		evs := feedSSE(t, NewUpstreamStreamParser(),
			`data: {"type":"response.error","code":"rate_limited","message":"slow down"}`)
		if len(evs) != 1 || evs[0].Kind != ir.EvError || evs[0].ErrCode != ir.ErrRateLimited ||
			evs[0].HTTPStatus != 429 {
			t.Fatalf("events = %+v", evs)
		}
	})
	t.Run("error event carrying an error object", func(t *testing.T) {
		p := NewUpstreamStreamParser()
		evs := feedSSE(t, p, strings.Join([]string{
			`event: error`,
			`data: {"error":{"message":"无效的令牌","type":"new_api_error","code":""}}`,
			``,
			`event: error`,
			`data: {"error":{"message":"again"}}`,
			``,
		}, "\n"))
		if len(evs) != 1 || evs[0].Kind != ir.EvError || evs[0].ErrCode != ir.ErrInvalidKey ||
			evs[0].ErrMsg != "无效的令牌" || evs[0].HTTPStatus != 401 {
			t.Fatalf("events = %+v", evs)
		}
		if !p.Finished() {
			t.Fatal("an error event must finish the parser")
		}
	})
	t.Run("frame of any type carrying an error object", func(t *testing.T) {
		evs := feedSSE(t, NewUpstreamStreamParser(), strings.Join([]string{
			`event: response.output_text.delta`,
			`data: {"type":"response.output_text.delta","delta":"partial"}`,
			``,
			`event: response.output_text.delta`,
			`data: {"type":"response.output_text.delta","error":{"message":"Rate limit reached, please retry later","code":"rate_limit_exceeded"}}`,
			``,
			`event: response.completed`,
			`data: {"response":{"status":"completed"},"type":"response.completed"}`,
			``,
		}, "\n"))
		// the delta lazily opened the stream: start, text, error
		if len(evs) != 3 || evs[1].Kind != ir.EvTextDelta || evs[2].Kind != ir.EvError ||
			evs[2].ErrCode != ir.ErrRateLimited || evs[2].HTTPStatus != 429 {
			t.Fatalf("events = %+v", evs)
		}
	})
	t.Run("type error frame", func(t *testing.T) {
		evs := feedSSE(t, NewUpstreamStreamParser(),
			`data: {"type":"error","message":"something odd","code":"weird"}`)
		if len(evs) != 1 || evs[0].Kind != ir.EvError || evs[0].ErrCode != ir.ErrUpstream ||
			evs[0].ErrMsg != "something odd" || evs[0].HTTPStatus != 502 {
			t.Fatalf("events = %+v", evs)
		}
	})
	t.Run("tool left open is closed at completed", func(t *testing.T) {
		evs := feedSSE(t, NewUpstreamStreamParser(), strings.Join([]string{
			`event: response.output_item.added`,
			`data: {"output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"c1","name":"fa","arguments":""},"type":"response.output_item.added"}`,
			``,
			`data: {"item_id":"fc_1","delta":"{}","type":"response.function_call_arguments.delta"}`,
			``,
			`event: response.completed`,
			`data: {"response":{"status":"completed","model":"m","usage":{"input_tokens":1,"output_tokens":1}},"type":"response.completed"}`,
			``,
		}, "\n"))
		kinds := countKinds(evs)
		if kinds[ir.EvToolEnd] != 1 {
			t.Fatalf("tool end count = %d, events = %+v", kinds[ir.EvToolEnd], evs)
		}
		// order: start, tool_start, tool_delta, tool_end, usage, finish(tool_calls)
		if len(evs) != 6 || evs[0].Kind != ir.EvStart || evs[3].Kind != ir.EvToolEnd ||
			evs[4].Kind != ir.EvUsage || evs[5].Kind != ir.EvFinish || evs[5].Finish != ir.FinishToolCalls {
			t.Fatalf("events = %+v", evs)
		}
	})
	t.Run("DONE sentinel closes open tools and ends the stream", func(t *testing.T) {
		p := NewUpstreamStreamParser()
		evs := feedSSE(t, p, strings.Join([]string{
			`event: response.output_item.added`,
			`data: {"output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"c1","name":"fa"},"type":"response.output_item.added"}`,
			``,
			`data: [DONE]`,
		}, "\n"))
		// lazy EvStart is synthesized on the tool start (no response.created)
		if len(evs) != 3 || evs[2].Kind != ir.EvToolEnd || evs[2].ToolID != "c1" {
			t.Fatalf("events = %+v", evs)
		}
		if !p.Finished() {
			t.Fatal("[DONE] must finish the parser")
		}
		if more, _ := p.Event("", `{"type":"response.output_text.delta","delta":"x"}`); len(more) != 0 {
			t.Fatalf("events after DONE = %+v", more)
		}
	})
	t.Run("malformed data fails the stream", func(t *testing.T) {
		p := NewUpstreamStreamParser()
		evs := feedSSE(t, p, strings.Join([]string{
			`event: response.created`,
			`data: {"response":{"model":"m"},"type":"response.created"}`,
			``,
			`: ping`,
			``,
			`event: response.output_text.delta`,
			`data: {"delta":"ok"}`, // type from the event: line
			``,
		}, "\n"))
		if len(evs) != 2 || evs[0].Kind != ir.EvStart || evs[1].Kind != ir.EvTextDelta {
			t.Fatalf("events = %+v", evs)
		}
		// Bytes that are not an event are the error result: they are never
		// delivered as an event the caller might forward.
		got, err := p.Event("", `{not json}`)
		if err == nil || got != nil {
			t.Fatalf("malformed data: evs=%+v err=%v, want an error and no events", got, err)
		}
		if !p.Finished() {
			t.Fatal("a malformed payload must finish the parser")
		}
		if more, _ := p.Event("response.output_text.delta", `{"delta":"after"}`); len(more) != 0 {
			t.Fatalf("events after the failure = %+v", more)
		}
	})
	t.Run("data that is not a JSON object fails the stream", func(t *testing.T) {
		for _, data := range []string{`"ok"`, `[1,2]`, `42`} {
			evs, err := NewUpstreamStreamParser().Event("", data)
			if err == nil || evs != nil {
				t.Fatalf("data %s: evs=%+v err=%v, want an error and no events", data, evs, err)
			}
		}
	})
	t.Run("events without data are ignored", func(t *testing.T) {
		p := NewUpstreamStreamParser()
		evs, _ := p.Event("response.output_text.delta", "")
		if evs != nil || p.Finished() {
			t.Fatalf("events = %+v, finished = %v", evs, p.Finished())
		}
	})
	t.Run("call_id used as item_id is accepted", func(t *testing.T) {
		evs := feedSSE(t, NewUpstreamStreamParser(), strings.Join([]string{
			`event: response.output_item.added`,
			`data: {"output_index":0,"item":{"id":"fc_1","type":"function_call","call_id":"c1","name":"fa"},"type":"response.output_item.added"}`,
			``,
			`data: {"item_id":"c1","delta":"{}","type":"response.function_call_arguments.delta"}`,
			``,
			`data: {"item_id":"c1","arguments":"{}","type":"response.function_call_arguments.done"}`,
			``,
		}, "\n"))
		// lazy EvStart synthesized; delta and end both resolve c1 by call_id
		if len(evs) != 4 || evs[2].Kind != ir.EvToolDelta || evs[2].ToolID != "c1" ||
			evs[3].Kind != ir.EvToolEnd || evs[3].ToolID != "c1" {
			t.Fatalf("events = %+v", evs)
		}
	})
}

// End-to-end within the package: parse a golden upstream body, stream it back
// through the client encoder, and confirm the SSE shape the gateway would
// serve a Responses client.
func TestUpstreamBodyToClientStream(t *testing.T) {
	res, err := ParseUpstreamBody([]byte(readTestdata(t, "resp_tools.json")))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	enc := NewClientStreamEncoder(rec)
	for _, ev := range []ir.StreamEvent{
		{Kind: ir.EvStart, Model: res.Model},
		{Kind: ir.EvThinkingDelta, Text: res.Content[0].Text},
		{Kind: ir.EvToolStart, ToolID: res.Content[1].ToolCallID, ToolName: res.Content[1].ToolName},
		{Kind: ir.EvToolDelta, ToolID: res.Content[1].ToolCallID, Text: res.Content[1].ToolArgsJSON},
		{Kind: ir.EvToolEnd, ToolID: res.Content[1].ToolCallID},
		{Kind: ir.EvUsage, Usage: res.Usage},
	} {
		if err := enc.Emit(ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := enc.Close(res.FinishReason); err != nil {
		t.Fatal(err)
	}
	names, datas := parseSSE(t, rec.Body.String())
	if names[0] != "response.created" || names[len(names)-1] != "response.completed" {
		t.Fatalf("names = %v", names)
	}
	resp := datas[len(datas)-1]["response"].(map[string]any)
	out := resp["output"].([]any)
	if len(out) != 2 || out[0].(map[string]any)["type"] != "reasoning" ||
		out[1].(map[string]any)["type"] != "function_call" {
		t.Fatalf("completed output = %v", out)
	}
	if resp["usage"].(map[string]any)["input_tokens"] != float64(302) {
		t.Fatalf("usage = %v", resp["usage"])
	}
}
