package openaichat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"kleinia.io/llmgw/internal/ir"
)

// ---- ParseUpstreamBody against golden response bodies ----

func TestParseUpstreamBodyGolden(t *testing.T) {
	res, err := ParseUpstreamBody(load(t, "chat_plain.json"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Model != "test-model" {
		t.Errorf("model: %q", res.Model)
	}
	if res.FinishReason != ir.FinishLength {
		t.Errorf("finish: %q", res.FinishReason)
	}
	wantUsage := ir.Usage{InputTokens: 34, OutputTokens: 128, CacheReadTokens: 0, ReasoningTokens: 121}
	if res.Usage != wantUsage {
		t.Errorf("usage: %+v want %+v", res.Usage, wantUsage)
	}
	if len(res.Content) != 2 || res.Content[0].Type != ir.PartThinking || res.Content[1].Type != ir.PartText ||
		res.Content[1].Text != "我是 TestBot，一个由 TestLabs" {
		t.Errorf("content: %+v", res.Content)
	}

	res, err = ParseUpstreamBody(load(t, "chat_reasoning.json"))
	if err != nil {
		t.Fatal(err)
	}
	if res.FinishReason != ir.FinishStop || res.Content[1].Text != "25" {
		t.Errorf("finish=%q content=%+v", res.FinishReason, res.Content)
	}
	wantUsage = ir.Usage{InputTokens: 40, OutputTokens: 25, ReasoningTokens: 23}
	if res.Usage != wantUsage {
		t.Errorf("usage: %+v want %+v", res.Usage, wantUsage)
	}

	res, err = ParseUpstreamBody(load(t, "chat_tools.json"))
	if err != nil {
		t.Fatal(err)
	}
	if res.FinishReason != ir.FinishToolCalls {
		t.Errorf("finish: %q", res.FinishReason)
	}
	wantUsage = ir.Usage{InputTokens: 302, OutputTokens: 49, ReasoningTokens: 10}
	if res.Usage != wantUsage {
		t.Errorf("usage: %+v want %+v", res.Usage, wantUsage)
	}
	var use *ir.Part
	for i := range res.Content {
		if res.Content[i].Type == ir.PartToolUse {
			use = &res.Content[i]
		}
	}
	if use == nil || use.ToolCallID != "call_00_94091ex7gxe95toioqwsoltl" || use.ToolName != "get_weather" ||
		use.ToolArgsJSON != `{"city": "北京"}` {
		t.Errorf("tool_use part: %+v", use)
	}
}

// message.reasoning is thinking like message.reasoning_content (whichever is
// non-empty; both in that order), message.refusal is a refusal part.
func TestParseUpstreamBodyReasoningAndRefusal(t *testing.T) {
	res, err := ParseUpstreamBody([]byte(`{"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{
		"role":"assistant","content":null,"refusal":"I cannot help with that","reasoning":"thinking via reasoning"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []ir.Part{
		{Type: ir.PartThinking, Text: "thinking via reasoning"},
		{Type: ir.PartRefusal, Text: "I cannot help with that"},
	}
	if !reflect.DeepEqual(res.Content, want) {
		t.Errorf("content:\n got %+v\nwant %+v", res.Content, want)
	}

	res, err = ParseUpstreamBody([]byte(`{"choices":[{"index":0,"finish_reason":"stop","message":{
		"role":"assistant","content":"42","reasoning_content":"a","reasoning":"b","refusal":null}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want = []ir.Part{
		{Type: ir.PartThinking, Text: "ab"},
		{Type: ir.PartText, Text: "42"},
	}
	if !reflect.DeepEqual(res.Content, want) {
		t.Errorf("content:\n got %+v\nwant %+v", res.Content, want)
	}
}

// A body without choices is not a completion: no error envelope means a
// broken upstream reply, never an empty successful response.
func TestParseUpstreamBodyNoChoices(t *testing.T) {
	for name, body := range map[string][]byte{
		"model and usage only": []byte(`{"id":"chatcmpl-x","object":"chat.completion","model":"m","usage":{"prompt_tokens":3,"completion_tokens":0}}`),
		"empty choices":        []byte(`{"id":"chatcmpl-x","choices":[],"usage":null}`),
		"empty object":         []byte(`{}`),
	} {
		res, err := ParseUpstreamBody(body)
		var ue *ir.UpstreamError
		if !errors.As(err, &ue) {
			t.Errorf("%s: got %+v, %v; want *ir.UpstreamError", name, res, err)
			continue
		}
		if ue.Kind != ir.ErrUpstream || ue.Status != 0 {
			t.Errorf("%s: %+v", name, ue)
		}
		if ue.Message == "" || len(ue.Message) > 220 {
			t.Errorf("%s: message %q", name, ue.Message)
		}
	}
}

// ---- BuildUpstreamRequest ----

func buildForTest(t *testing.T, req ir.Request, stream bool) (*upBody, map[string]json.RawMessage) {
	t.Helper()
	hreq, err := BuildUpstreamRequest(context.Background(), "https://up.test/v1/", "sk-test", "test-model", req, stream)
	if err != nil {
		t.Fatal(err)
	}
	body := checkUpstreamRequest(t, hreq, "sk-test", stream)
	return decodeUpBody(t, body)
}

// checkUpstreamRequest verifies the parts of an upstream request that both
// builders must produce identically and returns the body.
func checkUpstreamRequest(t *testing.T, hreq *http.Request, apiKey string, stream bool) []byte {
	t.Helper()
	if hreq.Method != "POST" {
		t.Errorf("method: %s", hreq.Method)
	}
	if got := hreq.URL.String(); got != "https://up.test/v1/chat/completions" {
		t.Errorf("url: %s", got)
	}
	if got := hreq.Header.Get("Authorization"); got != "Bearer "+apiKey {
		t.Errorf("authorization: %q", got)
	}
	if got := hreq.Header.Get("Content-Type"); got != "application/json" {
		t.Errorf("content-type: %q", got)
	}
	wantAccept := "application/json"
	if stream {
		wantAccept = "text/event-stream"
	}
	if got := hreq.Header.Get("Accept"); got != wantAccept {
		t.Errorf("accept: %q, want %q", got, wantAccept)
	}
	body, err := io.ReadAll(hreq.Body)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func decodeUpBody(t *testing.T, body []byte) (*upBody, map[string]json.RawMessage) {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("upstream body not JSON: %v\n%s", err, body)
	}
	var b upBody
	if err := json.Unmarshal(body, &b); err != nil {
		t.Fatal(err)
	}
	return &b, raw
}

func TestBuildUpstreamRequestNonStream(t *testing.T) {
	req, err := ParseClientRequest(load(t, "request_tools.json"))
	if err != nil {
		t.Fatal(err)
	}
	b, raw := buildForTest(t, req, false)
	if b.Model != "test-model" {
		t.Errorf("model: %q", b.Model)
	}
	if b.Stream || raw["stream"] != nil {
		t.Errorf("stream should be omitted when false: raw=%v", raw["stream"])
	}
	if raw["stream_options"] != nil {
		t.Error("stream_options must be omitted for non-streaming")
	}
	if b.MaxTokens != 512 {
		t.Errorf("max_tokens: %d", b.MaxTokens)
	}
	if b.Temperature == nil || *b.Temperature != 0.2 || b.TopP == nil || *b.TopP != 0.9 ||
		b.TopK == nil || *b.TopK != 50 {
		t.Errorf("sampling: %+v", b)
	}
	if len(b.Messages) != 4 {
		t.Fatalf("messages: %d", len(b.Messages))
	}
	if b.Messages[0].Role != "system" || b.Messages[0].Content != "你是天气助手" {
		t.Errorf("system msg: %+v", b.Messages[0])
	}
	as := b.Messages[2]
	if as.Role != "assistant" || as.ReasoningContent != "We need to call the weather tool for Beijing." ||
		len(as.ToolCalls) != 1 || as.ToolCalls[0].ID != "call_00_94091ex7gxe95toioqwsoltl" ||
		as.ToolCalls[0].Function.Name != "get_weather" ||
		as.ToolCalls[0].Function.Arguments != `{"city": "北京"}` {
		t.Errorf("assistant msg: %+v", as)
	}
	tm := b.Messages[3]
	if tm.Role != "tool" || tm.ToolCallID != "call_00_94091ex7gxe95toioqwsoltl" || tm.Content != `{"temp_c": 18}` {
		t.Errorf("tool msg: %+v", tm)
	}
	if len(b.Tools) != 1 || b.Tools[0].Function.Name != "get_weather" || b.Tools[0].Type != "function" {
		t.Errorf("tools: %+v", b.Tools)
	}
	var schema any
	if err := json.Unmarshal(b.Tools[0].Function.Parameters, &schema); err != nil {
		t.Errorf("tool parameters: %v", err)
	}
	if string(raw["tools"]) == "" || bytes.Contains(raw["tools"], []byte(`"strict"`)) {
		t.Errorf("strict must be omitted when the client sent none: %s", raw["tools"])
	}
	var tc upToolChoice
	if err := json.Unmarshal(raw["tool_choice"], &tc); err != nil || tc.Type != "function" ||
		tc.Function == nil || tc.Function.Name != "get_weather" {
		// OpenAI wire: {"type":"function","function":{"name":...}} — "tool"
		// is the Anthropic spelling and upstreams reject it (400).
		t.Errorf("tool_choice: %s err=%v", raw["tool_choice"], err)
	}
	if b.ResponseFormat == nil || b.ResponseFormat.Type != "json_object" {
		t.Errorf("response_format: %+v", b.ResponseFormat)
	}
	if string(raw["response_format"]) != `{"type":"json_object"}` {
		t.Errorf("response_format: %s", raw["response_format"])
	}
	// Hints the client sent but the IR does not carry are not forwarded by a
	// translation: they only exist in a same-protocol forward.
	if raw["frequency_penalty"] != nil || raw["user"] != nil {
		t.Errorf("untranslatable hints leaked into a translated body: %v", raw)
	}
}

func TestBuildUpstreamRequestStream(t *testing.T) {
	req, err := ParseClientRequest(load(t, "request_plain.json"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := buildForTest(t, req, true)
	if !b.Stream {
		t.Error("stream must be true")
	}
	if b.StreamOptions == nil || !b.StreamOptions.IncludeUsage {
		t.Errorf("stream_options: %+v", b.StreamOptions)
	}
}

func TestBuildUpstreamRequestOmitsUnsetMaxTokens(t *testing.T) {
	req := ir.Request{Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartText, Text: "hi"}}}}}
	_, raw := buildForTest(t, req, false)
	if raw["max_tokens"] != nil {
		t.Errorf("max_tokens must be omitted when unset: %s", raw["max_tokens"])
	}
	for _, key := range []string{"tools", "tool_choice", "temperature", "response_format", "reasoning_effort", "n", "logprobs"} {
		if raw[key] != nil {
			t.Errorf("unset optional field %q leaked: %v", key, raw)
		}
	}
}

// response_format is rebuilt from the structured IR on both paths: a
// json_schema request parsed from a client comes out as the nested wire
// object, with strict present only when it was set.
func TestBuildUpstreamRequestResponseFormat(t *testing.T) {
	const schema = `{"type":"object","properties":{"date":{"type":"string"}},"required":["date"],"additionalProperties":false}`
	cases := []struct {
		name, client, want string
	}{
		{"json_schema strict", `{"type":"json_schema","json_schema":{"name":"calendar","strict":true,"schema":` + schema + `}}`,
			`{"type":"json_schema","json_schema":{"name":"calendar","strict":true,"schema":` + schema + `}}`},
		{"json_schema strict false", `{"type":"json_schema","json_schema":{"name":"calendar","strict":false,"schema":{}}}`,
			`{"type":"json_schema","json_schema":{"name":"calendar","strict":false,"schema":{}}}`},
		{"json_schema no strict", `{"type":"json_schema","json_schema":{"name":"calendar","schema":{"type":"object"}}}`,
			`{"type":"json_schema","json_schema":{"name":"calendar","schema":{"type":"object"}}}`},
		{"json_object", `{"type":"json_object"}`, `{"type":"json_object"}`},
	}
	for _, c := range cases {
		req, err := ParseClientRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"response_format":` + c.client + `}`))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		_, raw := buildForTest(t, req, false)
		if got := string(raw["response_format"]); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}

	// The same IR built directly, as a cross-protocol client produces it.
	req := ir.Request{Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartText, Text: "hi"}}}},
		ResponseFormat: &ir.ResponseFormat{Type: "json_schema", Name: "calendar", Strict: boolPtr(true), Schema: json.RawMessage(schema)}}
	_, raw := buildForTest(t, req, false)
	if got := string(raw["response_format"]); got != cases[0].want {
		t.Errorf("built from IR:\n got %s\nwant %s", got, cases[0].want)
	}

	// A response format the wire cannot spell is an error, not a dropped request.
	req.ResponseFormat = &ir.ResponseFormat{Type: "yaml"}
	if _, err := BuildUpstreamRequest(context.Background(), "https://up.test/v1", "k", "m", req, false); err == nil {
		t.Error("untranslatable response_format type must error")
	}
}

func TestBuildUpstreamRequestToolStrict(t *testing.T) {
	req, err := ParseClientRequest([]byte(`{"messages":[],"tools":[
		{"type":"function","function":{"name":"a","strict":true,"parameters":{"type":"object"}}},
		{"type":"function","function":{"name":"b","strict":false}},
		{"type":"function","function":{"name":"c"}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	_, raw := buildForTest(t, req, false)
	want := `[{"type":"function","function":{"name":"a","parameters":{"type":"object"},"strict":true}},` +
		`{"type":"function","function":{"name":"b","strict":false}},{"type":"function","function":{"name":"c"}}]`
	if got := string(raw["tools"]); got != want {
		t.Errorf("tools:\n got %s\nwant %s", got, want)
	}
}

func TestBuildUpstreamRequestReasoningEffortAndChoices(t *testing.T) {
	req := ir.Request{
		Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartText, Text: "hi"}}}},
		Sampling: ir.Sampling{ReasoningEffort: "low"},
	}
	_, raw := buildForTest(t, req, false)
	if got := string(raw["reasoning_effort"]); got != `"low"` {
		t.Errorf("reasoning_effort: %s", got)
	}
	req.Sampling.ReasoningEffort = ""
	req.ToolChoice = &ir.ToolChoice{Type: ir.ToolChoiceNone}
	_, raw = buildForTest(t, req, false)
	if raw["reasoning_effort"] != nil {
		t.Errorf("unset reasoning_effort leaked: %s", raw["reasoning_effort"])
	}
	if got := string(raw["tool_choice"]); got != `"none"` {
		t.Errorf("tool_choice none: %s", got)
	}
	// A single choice and no logprobs are the defaults: nothing is sent.
	req.N = 1
	_, raw = buildForTest(t, req, false)
	if raw["n"] != nil || raw["logprobs"] != nil {
		t.Errorf("default n/logprobs leaked: %s %s", raw["n"], raw["logprobs"])
	}
	// Several choices and logprobs are carried when the IR holds them.
	req.N, req.Logprobs = 3, true
	_, raw = buildForTest(t, req, false)
	if string(raw["n"]) != "3" || string(raw["logprobs"]) != "true" {
		t.Errorf("n/logprobs: %s %s", raw["n"], raw["logprobs"])
	}
}

// A refusal in the assistant history is sent as the assistant message's
// refusal member, next to reasoning_content and the visible content.
func TestBuildUpstreamRequestRefusalInHistory(t *testing.T) {
	req, err := ParseClientRequest([]byte(`{"messages":[
		{"role":"user","content":"do something"},
		{"role":"assistant","content":null,"refusal":"I cannot help with that","reasoning_content":"thinking"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := buildForTest(t, req, false)
	if len(b.Messages) != 2 {
		t.Fatalf("messages: %d", len(b.Messages))
	}
	as := b.Messages[1]
	if as.Role != "assistant" || as.Refusal != "I cannot help with that" || as.ReasoningContent != "thinking" || as.Content != "" {
		t.Errorf("assistant msg: %+v", as)
	}
}

// A RoleTool message holding several results must fan out into several
// role:"tool" wire messages (one tool_call_id each).
func TestBuildUpstreamRequestToolArrayization(t *testing.T) {
	req := ir.Request{Messages: []ir.Message{
		{Role: ir.RoleAssistant, Content: []ir.Part{
			{Type: ir.PartToolUse, ToolCallID: "a", ToolName: "f", ToolArgsJSON: "{}"},
			{Type: ir.PartToolUse, ToolCallID: "b", ToolName: "g", ToolArgsJSON: "{}"},
		}},
		{Role: ir.RoleTool, Content: []ir.Part{
			{Type: ir.PartToolResult, ToolCallID: "a", ToolOutput: "1"},
			{Type: ir.PartToolResult, ToolCallID: "b", ToolOutput: "2"},
		}},
	}}
	b, _ := buildForTest(t, req, false)
	if len(b.Messages) != 3 {
		t.Fatalf("messages: %d (%+v)", len(b.Messages), b.Messages)
	}
	if b.Messages[1].Role != "tool" || b.Messages[1].ToolCallID != "a" || b.Messages[1].Content != "1" {
		t.Errorf("tool msg 1: %+v", b.Messages[1])
	}
	if b.Messages[2].Role != "tool" || b.Messages[2].ToolCallID != "b" || b.Messages[2].Content != "2" {
		t.Errorf("tool msg 2: %+v", b.Messages[2])
	}
}

func TestBuildUpstreamRequestMultimodal(t *testing.T) {
	req, err := ParseClientRequest(load(t, "request_multimodal.json"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := buildForTest(t, req, true)
	// Content is decoded as generic any; re-check the shape via JSON.
	jb, err := json.Marshal(b.Messages[0].Content)
	if err != nil {
		t.Fatal(err)
	}
	var parts []upContentPart
	if err := json.Unmarshal(jb, &parts); err != nil {
		t.Fatalf("content should be a parts array: %v (%s)", err, jb)
	}
	if len(parts) != 2 || parts[0].Type != "text" || parts[0].Text != "这张图里是什么？" ||
		parts[1].Type != "image_url" || parts[1].ImageURL == nil || parts[1].ImageURL.URL != "https://example.com/cat.png" {
		t.Errorf("parts: %+v", parts)
	}
}

// Text and image parts are sent in the order the IR holds them: text is not
// hoisted in front of images. A message without images stays a plain string.
func TestBuildUpstreamRequestPartOrder(t *testing.T) {
	img := func(url string) ir.Part { return ir.Part{Type: ir.PartImage, ImageURL: url} }
	txt := func(s string) ir.Part { return ir.Part{Type: ir.PartText, Text: s} }
	req := ir.Request{Messages: []ir.Message{
		{Role: ir.RoleUser, Content: []ir.Part{txt("first"), img("https://x/a.png"), txt("second"), img("https://x/b.png"), txt("third")}},
		{Role: ir.RoleSystem, Content: []ir.Part{txt("a"), txt("b")}},
		{Role: ir.RoleUser, Content: []ir.Part{txt("only text")}},
	}}
	_, raw := buildForTest(t, req, false)
	var msgs []struct {
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(raw["messages"], &msgs); err != nil {
		t.Fatal(err)
	}
	want := `[{"type":"text","text":"first"},{"type":"image_url","image_url":{"url":"https://x/a.png"}},` +
		`{"type":"text","text":"second"},{"type":"image_url","image_url":{"url":"https://x/b.png"}},{"type":"text","text":"third"}]`
	if got := string(msgs[0].Content); got != want {
		t.Errorf("mixed content:\n got %s\nwant %s", got, want)
	}
	if got := string(msgs[1].Content); got != `"ab"` {
		t.Errorf("text-only content: %s", got)
	}
	if got := string(msgs[2].Content); got != `"only text"` {
		t.Errorf("text-only content: %s", got)
	}
}

// ---- CheckCrossProtocol ----

func TestCheckCrossProtocol(t *testing.T) {
	clean := ir.Request{Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartText, Text: "hi"}}}}}
	if err := CheckCrossProtocol(clean); err != nil {
		t.Errorf("translatable request: %v", err)
	}
	req, err := ParseClientRequest([]byte(`{"n":2,"logprobs":true,"tools":[{"type":"web_search"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	err = CheckCrossProtocol(req)
	if err == nil || err.Error() != "cannot translate to the OpenAI Chat Completions protocol: unsupported n > 1, logprobs, tools[type=web_search]" {
		t.Errorf("got %v", err)
	}
}

// ---- BuildUpstreamRequestRaw (same-protocol forward) ----

// Only model, stream and stream_options.include_usage are rewritten; every
// other member keeps its value, including hints the IR cannot express.
func TestBuildUpstreamRequestRawOverlays(t *testing.T) {
	const clientBody = `{
		"model": "alias-name",
		"messages": [
			{"role": "system", "content": "sys"},
			{"role": "user", "content": [
				{"type": "text", "text": "describe"},
				{"type": "input_audio", "input_audio": {"data": "AAAA", "format": "wav"}}
			]}
		],
		"temperature": 0.2,
		"top_p": 0.9,
		"max_completion_tokens": 1.00e2,
		"seed": 42,
		"stop": ["\n", "END"],
		"n": 2,
		"logprobs": true,
		"top_logprobs": 5,
		"presence_penalty": 0.5,
		"frequency_penalty": 0,
		"logit_bias": {"50256": -100},
		"user": "klein",
		"metadata": {"k": "v"},
		"store": false,
		"prediction": {"type": "content", "content": "x"},
		"tools": [
			{"type": "function", "function": {"name": "f", "strict": true, "parameters": {"type": "object"}}},
			{"type": "web_search"}
		],
		"tool_choice": null,
		"response_format": null,
		"reasoning_effort": "low",
		"functions": [{"name": "g"}],
		"function_call": "auto",
		"web_search_options": {"search_context_size": "medium"}
	}`

	t.Run("non-streaming leaves stream_options alone", func(t *testing.T) {
		hreq, err := BuildUpstreamRequestRaw(context.Background(), "https://up.test/v1/", "sk-test", "concrete-model", []byte(clientBody), false)
		if err != nil {
			t.Fatal(err)
		}
		body := checkUpstreamRequest(t, hreq, "sk-test", false)
		assertOverlay(t, []byte(clientBody), body, map[string]string{
			"model":  `"concrete-model"`,
			"stream": `false`,
		})
		_, out := decodeUpBody(t, body)
		if _, has := out["stream_options"]; has {
			t.Errorf("stream_options must not be created for a non-streaming forward: %s", out["stream_options"])
		}
	})

	t.Run("streaming forces include_usage and keeps the other stream options", func(t *testing.T) {
		original := strings.Replace(clientBody, `"reasoning_effort": "low",`, `"reasoning_effort": "low",
			"stream_options": {"include_usage": false, "include_obfuscation": true},`, 1)
		hreq, err := BuildUpstreamRequestRaw(context.Background(), "https://up.test/v1/", "sk-test", "concrete-model", []byte(original), true)
		if err != nil {
			t.Fatal(err)
		}
		body := checkUpstreamRequest(t, hreq, "sk-test", true)
		assertOverlay(t, []byte(original), body, map[string]string{
			"model":          `"concrete-model"`,
			"stream":         `true`,
			"stream_options": `{"include_usage":true,"include_obfuscation":true}`,
		})
	})

	t.Run("streaming creates stream_options when missing", func(t *testing.T) {
		hreq, err := BuildUpstreamRequestRaw(context.Background(), "https://up.test/v1", "k", "m", []byte(clientBody), true)
		if err != nil {
			t.Fatal(err)
		}
		body := checkUpstreamRequest(t, hreq, "k", true)
		_, raw := decodeUpBody(t, body)
		if got := string(raw["stream_options"]); got != `{"include_usage":true}` {
			t.Errorf("stream_options: %s", got)
		}
	})

	t.Run("null stream_options counts as missing", func(t *testing.T) {
		body := `{"model":"a","stream":null,"stream_options":null}`
		hreq, err := BuildUpstreamRequestRaw(context.Background(), "https://up.test/v1", "k", "m", []byte(body), true)
		if err != nil {
			t.Fatal(err)
		}
		_, raw := decodeUpBody(t, checkUpstreamRequest(t, hreq, "k", true))
		if got := string(raw["stream_options"]); got != `{"include_usage":true}` {
			t.Errorf("stream_options: %s", got)
		}
	})

	t.Run("invalid bodies are refused", func(t *testing.T) {
		for name, body := range map[string]string{
			"not json":       `not json`,
			"not an object":  `[1,2]`,
			"stream_options": `{"stream_options": true}`,
			"nested junk":    `{"messages": [}`,
		} {
			if _, err := BuildUpstreamRequestRaw(context.Background(), "https://up.test/v1", "k", "m", []byte(body), true); err == nil {
				t.Errorf("%s: want an error", name)
			}
		}
	})
}

// readBody returns the body of a built request.
func readBody(t *testing.T, hreq *http.Request) []byte {
	t.Helper()
	body, err := io.ReadAll(hreq.Body)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// assertOverlay decodes both bodies and checks that rewritten holds exactly
// the given members and that every other member equals the original.
func assertOverlay(t *testing.T, original, rewritten []byte, rewrittenMembers map[string]string) {
	t.Helper()
	var want, got map[string]any
	if err := json.Unmarshal(original, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(rewritten, &got); err != nil {
		t.Fatal(err)
	}
	for key, value := range rewrittenMembers {
		var v any
		if err := json.Unmarshal([]byte(value), &v); err != nil {
			t.Fatal(err)
		}
		want[key] = v
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("forwarded body differs from the client body beyond the overlays:\n got %s\nwant %v", rewritten, want)
	}
}

// ---- error classification (golden envelopes captured from an upstream) ----

func TestParseUpstreamBodyErrors(t *testing.T) {
	cases := []struct {
		file string
		kind string
	}{
		{"err_403_model.json", ir.ErrInvalidKey},         // upstream 403: model unknown AND unauthorized share this shape
		{"err_401_key.json", ir.ErrInvalidKey},           // upstream 401
		{"err_400_invalid_request.json", ir.ErrUpstream}, // code:"invalid_request" — our request is bad
		{"err_400_badjson_body.json", ir.ErrUpstream},    // generic envelope, server stamps status
		{"err_400_context.json", ir.ErrContextLength},    // OpenAI-style context overflow
		{"err_429_rate.json", ir.ErrRateLimited},
		{"err_500_generic.json", ir.ErrUpstream},
	}
	for _, c := range cases {
		_, err := ParseUpstreamBody(load(t, c.file))
		var ue *ir.UpstreamError
		if !errors.As(err, &ue) {
			t.Errorf("%s: got %v, want *ir.UpstreamError", c.file, err)
			continue
		}
		if ue.Kind != c.kind {
			t.Errorf("%s: kind = %q, want %q (msg %q)", c.file, ue.Kind, c.kind, ue.Message)
		}
		if ue.Message == "" {
			t.Errorf("%s: empty message", c.file)
		}
	}
}

func TestParseUpstreamBodyAlternateEnvelope(t *testing.T) {
	body := []byte(`{"new_api_error":{"message":"无效的令牌 (request id: x)","type":"new_api_error"}}`)
	_, err := ParseUpstreamBody(body)
	var ue *ir.UpstreamError
	if !errors.As(err, &ue) || ue.Kind != ir.ErrInvalidKey {
		t.Errorf("new_api_error envelope: %v", err)
	}
}

// Some upstreams send a numeric code (the HTTP status) instead of a string;
// that must neither break the envelope nor its classification.
func TestParseUpstreamBodyNumericCode(t *testing.T) {
	for name, body := range map[string]string{
		"number": `{"error":{"code":429,"message":"Requests rate limit exceeded, please try again later.","status":"RESOURCE_EXHAUSTED"}}`,
		"digits": `{"error":{"code":"429","message":"Requests rate limit exceeded, please try again later."}}`,
	} {
		_, err := ParseUpstreamBody([]byte(body))
		var ue *ir.UpstreamError
		if !errors.As(err, &ue) {
			t.Errorf("%s: got %v, want *ir.UpstreamError", name, err)
			continue
		}
		if ue.Kind != ir.ErrRateLimited {
			t.Errorf("%s: %+v", name, ue)
		}
	}
}

// code is read as text whether it arrives as a JSON string or a number, and
// an HTTP status is recognized only in the HTTP range, in code or in status.
func TestWireErrCodeAndStatusHint(t *testing.T) {
	cases := []struct {
		env        string
		wantCode   string
		wantStatus int
	}{
		{`{"code":"context_length_exceeded"}`, "context_length_exceeded", 0},
		{`{"code":""}`, "", 0},
		{`{"code":null}`, "", 0},
		{`{"code":429}`, "429", 429},
		{`{"code":"429"}`, "429", 429},
		{`{"code":1301,"status":503}`, "1301", 503},
		{`{"code":1301}`, "1301", 0},
		{`{"code":"invalid_request","status":"RESOURCE_EXHAUSTED"}`, "invalid_request", 0},
		{`{"code":{"nested":1}}`, "", 0},
	}
	for _, c := range cases {
		var env wireErr
		if err := json.Unmarshal([]byte(c.env), &env); err != nil {
			t.Fatalf("%s: %v", c.env, err)
		}
		if got := env.codeString(); got != c.wantCode {
			t.Errorf("%s: codeString = %q, want %q", c.env, got, c.wantCode)
		}
		if got := env.statusHint(); got != c.wantStatus {
			t.Errorf("%s: statusHint = %d, want %d", c.env, got, c.wantStatus)
		}
	}
}

// The wait a rate-limit message asks for becomes RetryAfterSec.
func TestParseUpstreamBodyRetryAfter(t *testing.T) {
	cases := []struct {
		msg  string
		want int
	}{
		{"Rate limit reached. Please try again in 20s.", 20},
		{"Please try again in 120ms. Visit https://example.com for details.", 1},
		{"Rate limit exceeded, retry after 1 minutes.", 60},
		{"Too many requests. Try Again In 2.5 seconds", 3},
		{"please retry after 2 hours", 7200},
		{"Requests rate limit exceeded, please try again later.", 0},
		{"Rate limit reached: too many requests per minute, please retry later", 0},
		{"try again in 99999999999999999999 days", 2147483647},
	}
	for _, c := range cases {
		if got := retryAfterHint(c.msg); got != c.want {
			t.Errorf("retryAfterHint(%q) = %d, want %d", c.msg, got, c.want)
		}
	}
	res, err := ParseUpstreamBody([]byte(`{"error":{"message":"Rate limit reached. Please try again in 20s.","type":"rate_limit_error"}}`))
	var ue *ir.UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("got %v %v, want *ir.UpstreamError", res, err)
	}
	if ue.Kind != ir.ErrRateLimited || ue.RetryAfterSec != 20 {
		t.Errorf("envelope: %+v", ue)
	}
}

func TestParseUpstreamBodyBadBody(t *testing.T) {
	for name, body := range map[string][]byte{
		"html":  load(t, "err_badbody.txt"),
		"json":  []byte(`{"foo": 1}`),
		"empty": nil,
	} {
		_, err := ParseUpstreamBody(body)
		var ue *ir.UpstreamError
		if !errors.As(err, &ue) {
			t.Errorf("%s: got %v, want *ir.UpstreamError", name, err)
			continue
		}
		if ue.Kind != ir.ErrUpstream {
			t.Errorf("%s: %+v", name, ue)
		}
		if len(ue.Message) > 220 { // 200-byte snippet plus error prefix slack
			t.Errorf("%s: snippet too long (%d)", name, len(ue.Message))
		}
	}
	// long garbage must be truncated
	long := bytes.Repeat([]byte("x"), 5000)
	_, err := ParseUpstreamBody(long)
	var ue *ir.UpstreamError
	if !errors.As(err, &ue) || len(ue.Message) > 220 {
		t.Errorf("truncation: %v", err)
	}
}

// ---- request round trip: client wire -> IR -> upstream wire -> IR ----

func TestRequestRoundTrip(t *testing.T) {
	req1, err := ParseClientRequest(load(t, "request_tools.json"))
	if err != nil {
		t.Fatal(err)
	}
	hreq, err := BuildUpstreamRequest(context.Background(), "https://up.test/v1", "sk", "ds-flash", req1, false)
	if err != nil {
		t.Fatal(err)
	}
	body := readBody(t, hreq)
	req2, err := ParseClientRequest(body)
	if err != nil {
		t.Fatalf("re-parse upstream body: %v\n%s", err, body)
	}
	if req2.Model != req1.Model || len(req2.Messages) != len(req1.Messages) {
		t.Fatalf("shape: %+v vs %+v", req1, req2)
	}
	for i := range req1.Messages {
		if req1.Messages[i].Role != req2.Messages[i].Role {
			t.Errorf("msg %d role: %q vs %q", i, req1.Messages[i].Role, req2.Messages[i].Role)
		}
		for j := range req1.Messages[i].Content {
			a, b := req1.Messages[i].Content[j], req2.Messages[i].Content[j]
			if a.Type != b.Type || a.Text != b.Text || a.ToolCallID != b.ToolCallID ||
				a.ToolName != b.ToolName || a.ToolArgsJSON != b.ToolArgsJSON || a.ToolOutput != b.ToolOutput ||
				a.ImageURL != b.ImageURL {
				t.Errorf("msg %d part %d:\n got %+v\nwant %+v", i, j, b, a)
			}
		}
	}
	if len(req2.Tools) != 1 || req2.Tools[0].Name != "get_weather" {
		t.Fatalf("tools: %+v", req2.Tools)
	}
	var s1, s2 any
	json.Unmarshal(req1.Tools[0].ParametersJSON, &s1)
	json.Unmarshal(req2.Tools[0].ParametersJSON, &s2)
	if !reflect.DeepEqual(s1, s2) {
		t.Errorf("parameters: %v vs %v", s2, s1)
	}
	if req2.ToolChoice == nil || *req2.ToolChoice != *req1.ToolChoice {
		t.Errorf("tool_choice: %+v vs %+v", req2.ToolChoice, req1.ToolChoice)
	}
	if !reflect.DeepEqual(req2.Sampling.Stop, req1.Sampling.Stop) ||
		req2.Sampling.MaxTokens != req1.Sampling.MaxTokens ||
		*req2.Sampling.Temperature != *req1.Sampling.Temperature ||
		*req2.Sampling.TopK != *req1.Sampling.TopK {
		t.Errorf("sampling: %+v vs %+v", req2.Sampling, req1.Sampling)
	}
	// json.RawMessage is not comparable: compare the response format field by field.
	if rf1, rf2 := req1.ResponseFormat, req2.ResponseFormat; rf1 == nil || rf2 == nil ||
		rf2.Type != rf1.Type || rf2.Name != rf1.Name || !reflect.DeepEqual(rf2.Strict, rf1.Strict) ||
		string(rf2.Schema) != string(rf1.Schema) {
		t.Errorf("response_format: %+v vs %+v", req2.ResponseFormat, req1.ResponseFormat)
	}
	// frequency_penalty and user exist only in the original body: a translated
	// request does not carry them.
	if len(req2.Unsupported) != 0 {
		t.Errorf("unexpected unsupported features after the round trip: %v", req2.Unsupported)
	}
}
