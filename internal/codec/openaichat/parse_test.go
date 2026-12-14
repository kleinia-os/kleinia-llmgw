package openaichat

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"kleinia.io/llmgw/internal/ir"
)

func boolPtr(b bool) *bool { return &b }

func load(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read testdata/%s: %v", name, err)
	}
	return b
}

func TestParseClientRequestPlain(t *testing.T) {
	req, err := ParseClientRequest(load(t, "request_plain.json"))
	if err != nil {
		t.Fatal(err)
	}
	if req.Model != "ds-flash" {
		t.Errorf("model = %q", req.Model)
	}
	if len(req.Messages) != 2 {
		t.Fatalf("messages: %d", len(req.Messages))
	}
	if req.Messages[0].Role != ir.RoleSystem || req.Messages[0].Content[0].Type != ir.PartText ||
		req.Messages[0].Content[0].Text != "你是测试助手" {
		t.Errorf("system message: %+v", req.Messages[0])
	}
	if req.Messages[1].Role != ir.RoleUser || req.Messages[1].Content[0].Text != "3的平方加4的平方等于几？" {
		t.Errorf("user message: %+v", req.Messages[1])
	}
	if req.Stream {
		t.Error("stream should be false")
	}
	if req.Sampling.Temperature == nil || *req.Sampling.Temperature != 0 {
		t.Errorf("temperature: %v (0 must be preserved, not treated as unset)", req.Sampling.Temperature)
	}
	if req.Sampling.MaxTokens != 128 {
		t.Errorf("max_tokens: %d", req.Sampling.MaxTokens)
	}
	if req.Sampling.Seed == nil || *req.Sampling.Seed != 42 {
		t.Errorf("seed: %v", req.Sampling.Seed)
	}
	if !reflect.DeepEqual(req.Sampling.Stop, []string{"\n"}) {
		t.Errorf("stop: %q", req.Sampling.Stop)
	}
	// "user" carries nothing translatable: ignored, not collected anywhere.
	if len(req.Unsupported) != 0 {
		t.Errorf("unexpected unsupported features: %v", req.Unsupported)
	}
}

func TestParseClientRequestTools(t *testing.T) {
	req, err := ParseClientRequest(load(t, "request_tools.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 4 {
		t.Fatalf("messages: %d", len(req.Messages))
	}
	as := req.Messages[2]
	if as.Role != ir.RoleAssistant {
		t.Fatalf("assistant role: %q", as.Role)
	}
	want := []ir.Part{
		{Type: ir.PartThinking, Text: "We need to call the weather tool for Beijing."},
		{Type: ir.PartToolUse, ToolCallID: "call_00_94091ex7gxe95toioqwsoltl",
			ToolName: "get_weather", ToolArgsJSON: `{"city": "北京"}`},
	}
	if !reflect.DeepEqual(as.Content, want) {
		t.Errorf("assistant parts:\n got %+v\nwant %+v", as.Content, want)
	}
	tool := req.Messages[3]
	if tool.Role != ir.RoleTool || len(tool.Content) != 1 {
		t.Fatalf("tool message: %+v", tool)
	}
	tr := tool.Content[0]
	if tr.Type != ir.PartToolResult || tr.ToolCallID != "call_00_94091ex7gxe95toioqwsoltl" || tr.ToolOutput != `{"temp_c": 18}` {
		t.Errorf("tool result part: %+v", tr)
	}

	if len(req.Tools) != 1 || req.Tools[0].Name != "get_weather" || req.Tools[0].Description != "query current weather" {
		t.Fatalf("tools: %+v", req.Tools)
	}
	var schema map[string]any
	if err := json.Unmarshal(req.Tools[0].ParametersJSON, &schema); err != nil {
		t.Fatalf("parameters not valid JSON: %v", err)
	}
	if schema["type"] != "object" {
		t.Errorf("parameters schema: %v", schema)
	}
	if req.Tools[0].Strict != nil {
		t.Errorf("strict must stay unset when the client sent none: %v", req.Tools[0].Strict)
	}
	if req.ToolChoice == nil || req.ToolChoice.Type != ir.ToolChoiceNamed || req.ToolChoice.Name != "get_weather" {
		t.Errorf("tool_choice: %+v", req.ToolChoice)
	}
	if req.Sampling.TopK == nil || *req.Sampling.TopK != 50 {
		t.Errorf("top_k: %v", req.Sampling.TopK)
	}
	if req.Sampling.Temperature == nil || *req.Sampling.Temperature != 0.2 {
		t.Errorf("temperature: %v", req.Sampling.Temperature)
	}
	if req.ResponseFormat == nil || req.ResponseFormat.Type != "json_object" {
		t.Errorf("response_format: %+v", req.ResponseFormat)
	}
	// frequency_penalty and user carry nothing translatable: ignored.
	if len(req.Unsupported) != 0 {
		t.Errorf("unexpected unsupported features: %v", req.Unsupported)
	}
}

func TestParseClientRequestMultimodal(t *testing.T) {
	req, err := ParseClientRequest(load(t, "request_multimodal.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !req.Stream {
		t.Error("stream should be true")
	}
	parts := req.Messages[0].Content
	want := []ir.Part{
		{Type: ir.PartText, Text: "这张图里是什么？"},
		{Type: ir.PartImage, ImageURL: "https://example.com/cat.png"},
	}
	if !reflect.DeepEqual(parts, want) {
		t.Errorf("parts:\n got %+v\nwant %+v", parts, want)
	}
}

// Text and image parts keep their document order, including text after an
// image and several images in a row.
func TestParseClientRequestPartOrder(t *testing.T) {
	req, err := ParseClientRequest([]byte(`{"messages":[{"role":"user","content":[
		{"type":"text","text":"first"},
		{"type":"image_url","image_url":{"url":"https://example.com/a.png"}},
		{"type":"text","text":"second"},
		{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}
	]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []ir.Part{
		{Type: ir.PartText, Text: "first"},
		{Type: ir.PartImage, ImageURL: "https://example.com/a.png"},
		{Type: ir.PartText, Text: "second"},
		{Type: ir.PartImage, ImageURL: "data:image/png;base64,AAAA"},
	}
	if !reflect.DeepEqual(req.Messages[0].Content, want) {
		t.Errorf("parts:\n got %+v\nwant %+v", req.Messages[0].Content, want)
	}
}

func TestParseClientRequestStopString(t *testing.T) {
	req, err := ParseClientRequest([]byte(`{"model":"m","messages":[],"stop":"END"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(req.Sampling.Stop, []string{"END"}) {
		t.Errorf("stop: %q", req.Sampling.Stop)
	}
}

func TestParseClientRequestToolChoiceString(t *testing.T) {
	for _, s := range []string{"auto", "none", "required"} {
		req, err := ParseClientRequest([]byte(`{"tool_choice":"` + s + `"}`))
		if err != nil {
			t.Fatal(err)
		}
		if req.ToolChoice.Type != ir.ToolChoiceType(s) {
			t.Errorf("tool_choice %q: %+v", s, req.ToolChoice)
		}
	}
	if _, err := ParseClientRequest([]byte(`{"tool_choice":"bogus"}`)); err == nil {
		t.Error("bogus tool_choice should error")
	}
}

func TestParseClientRequestMalformed(t *testing.T) {
	for _, body := range []string{`not json`, `[1,2]`, `null`, `{"model": 3}`, ``, `{"model":"m"} trailing`, `{"model":"m",}`} {
		if _, err := ParseClientRequest([]byte(body)); err == nil {
			t.Errorf("body %q should fail", body)
		}
	}
}

// JSON null is "unset" for every optional field: nothing is zero-filled,
// nothing errors and nothing is recorded as unsupported.
func TestParseClientRequestNullMeansUnset(t *testing.T) {
	req, err := ParseClientRequest([]byte(`{
		"model":"m","messages":[{"role":"user","content":"hi"}],
		"temperature":null,"top_p":null,"max_tokens":null,"max_completion_tokens":null,
		"stop":null,"seed":null,"top_k":null,"response_format":null,"tool_choice":null,
		"logprobs":null,"n":null,"reasoning_effort":null,"stream_options":null,
		"tools":null,"stream":null
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.Sampling.Temperature != nil || req.Sampling.TopP != nil || req.Sampling.Seed != nil || req.Sampling.TopK != nil {
		t.Errorf("null sampling fields must stay unset: %+v", req.Sampling)
	}
	if req.Sampling.MaxTokens != 0 || req.Sampling.Stop != nil || req.Sampling.ReasoningEffort != "" {
		t.Errorf("null sampling fields must stay unset: %+v", req.Sampling)
	}
	if req.ResponseFormat != nil || req.ToolChoice != nil || len(req.Tools) != 0 {
		t.Errorf("null response_format/tool_choice/tools must stay unset: %+v %+v %v", req.ResponseFormat, req.ToolChoice, req.Tools)
	}
	if req.Logprobs || req.N != 0 || req.IncludeUsage || req.Stream {
		t.Errorf("null flags must stay unset: logprobs=%v n=%d include_usage=%v stream=%v",
			req.Logprobs, req.N, req.IncludeUsage, req.Stream)
	}
	if len(req.Unsupported) != 0 {
		t.Errorf("unexpected unsupported features: %v", req.Unsupported)
	}
}

func TestParseClientRequestNewFields(t *testing.T) {
	req, err := ParseClientRequest([]byte(`{
		"model":"m","messages":[],
		"n":1,"logprobs":false,"stream":true,
		"stream_options":{"include_usage":true,"include_obfuscation":false},
		"reasoning_effort":"low",
		"tools":[{"type":"function","function":{"name":"f","strict":true,"parameters":{"type":"object"}}},
		         {"type":"function","function":{"name":"g","strict":false}}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.N != 1 || req.Logprobs || !req.IncludeUsage || !req.Stream {
		t.Errorf("flags: n=%d logprobs=%v include_usage=%v stream=%v", req.N, req.Logprobs, req.IncludeUsage, req.Stream)
	}
	if req.Sampling.ReasoningEffort != "low" {
		t.Errorf("reasoning_effort: %q", req.Sampling.ReasoningEffort)
	}
	if len(req.Tools) != 2 {
		t.Fatalf("tools: %+v", req.Tools)
	}
	if req.Tools[0].Strict == nil || !*req.Tools[0].Strict {
		t.Errorf("tools[0].strict: %v", req.Tools[0].Strict)
	}
	if req.Tools[1].Strict == nil || *req.Tools[1].Strict {
		t.Errorf("tools[1].strict: %v", req.Tools[1].Strict)
	}
	// n = 1 and logprobs = false are single-choice, no-logprobs requests.
	if len(req.Unsupported) != 0 {
		t.Errorf("unexpected unsupported features: %v", req.Unsupported)
	}
}

// max_tokens wins over max_completion_tokens; the latter counts only when no
// non-null max_tokens exists. Both values are validated regardless.
func TestParseClientRequestMaxTokensPrecedence(t *testing.T) {
	cases := []struct {
		body string
		want int64
	}{
		{`{"max_tokens":128}`, 128},
		{`{"max_completion_tokens":256}`, 256},
		{`{"max_tokens":128,"max_completion_tokens":256}`, 128},
		{`{"max_completion_tokens":256,"max_tokens":128}`, 128},
		{`{"max_tokens":null,"max_completion_tokens":256}`, 256},
		{`{"max_tokens":128,"max_completion_tokens":null}`, 128},
		{`{"max_tokens":null,"max_completion_tokens":null}`, 0},
	}
	for _, c := range cases {
		req, err := ParseClientRequest([]byte(c.body))
		if err != nil {
			t.Fatalf("%s: %v", c.body, err)
		}
		if req.Sampling.MaxTokens != c.want {
			t.Errorf("%s: max_tokens = %d, want %d", c.body, req.Sampling.MaxTokens, c.want)
		}
	}
	if _, err := ParseClientRequest([]byte(`{"max_tokens":128,"max_completion_tokens":"x"}`)); err == nil ||
		err.Error() != "max_completion_tokens: must be an integer" {
		t.Errorf("shadowed max_completion_tokens must still be validated: %v", err)
	}
}

func TestParseClientRequestResponseFormat(t *testing.T) {
	const schema = `{"type":"object","properties":{"date":{"type":"string"}},"required":["date"],"additionalProperties":false}`
	req, err := ParseClientRequest([]byte(`{"response_format":{"type":"json_schema","json_schema":{
		"name":"calendar","description":"ignored","strict":true,"schema":` + schema + `}}}`))
	if err != nil {
		t.Fatal(err)
	}
	want := &ir.ResponseFormat{
		Type:   "json_schema",
		Name:   "calendar",
		Strict: boolPtr(true),
		Schema: json.RawMessage(schema),
	}
	if !reflect.DeepEqual(req.ResponseFormat, want) {
		t.Errorf("json_schema:\n got %+v\nwant %+v", req.ResponseFormat, want)
	}

	req, err = ParseClientRequest([]byte(`{"response_format":{"type":"json_schema","json_schema":{"name":"n","schema":{}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if rf := req.ResponseFormat; rf.Type != "json_schema" || rf.Name != "n" || rf.Strict != nil || string(rf.Schema) != "{}" {
		t.Errorf("json_schema without strict: %+v (strict must be nil, not false)", rf)
	}

	req, err = ParseClientRequest([]byte(`{"response_format":{"type":"json_object"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(req.ResponseFormat, &ir.ResponseFormat{Type: "json_object"}) {
		t.Errorf("json_object: %+v", req.ResponseFormat)
	}

	// "text" is the default output format: nothing to request.
	req, err = ParseClientRequest([]byte(`{"response_format":{"type":"text"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.ResponseFormat != nil || len(req.Unsupported) != 0 {
		t.Errorf("text: %+v, want nil; unsupported %v", req.ResponseFormat, req.Unsupported)
	}

	// Another output format is not translatable, but it is not an error: a
	// same-protocol forward can still carry it.
	req, err = ParseClientRequest([]byte(`{"response_format":{"type":"yaml"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.ResponseFormat != nil || !reflect.DeepEqual(req.Unsupported, []string{"response_format[type=yaml]"}) {
		t.Errorf("unknown type: %+v unsupported %v", req.ResponseFormat, req.Unsupported)
	}
}

// message.reasoning is thinking like message.reasoning_content; message.refusal
// is a refusal part. When both reasoning spellings are present they are read
// in the order reasoning_content, reasoning.
func TestParseClientRequestHistoryReasoningAndRefusal(t *testing.T) {
	req, err := ParseClientRequest([]byte(`{"messages":[
		{"role":"assistant","content":"answer","reasoning_content":"think-a","refusal":null},
		{"role":"assistant","content":null,"refusal":"I cannot help with that","reasoning":"think-b"},
		{"role":"assistant","content":null,"reasoning_content":"think-c","reasoning":"think-d","refusal":"no"}
	]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := [][]ir.Part{
		{{Type: ir.PartThinking, Text: "think-a"}, {Type: ir.PartText, Text: "answer"}},
		{{Type: ir.PartThinking, Text: "think-b"}, {Type: ir.PartRefusal, Text: "I cannot help with that"}},
		{{Type: ir.PartThinking, Text: "think-cthink-d"}, {Type: ir.PartRefusal, Text: "no"}},
	}
	if len(req.Messages) != len(want) {
		t.Fatalf("messages: %d", len(req.Messages))
	}
	for i := range want {
		if !reflect.DeepEqual(req.Messages[i].Content, want[i]) {
			t.Errorf("message %d:\n got %+v\nwant %+v", i, req.Messages[i].Content, want[i])
		}
	}
}

// Features the IR cannot express are skipped and listed in req.Unsupported,
// once per distinct descriptor, in document order; nothing fails.
func TestParseClientRequestUnsupported(t *testing.T) {
	req, err := ParseClientRequest([]byte(`{
		"model":"m",
		"n":3,
		"logprobs":true,
		"web_search_options":{"user_location":{"type":"approximate"}},
		"tools":[{"type":"function","function":{"name":"f"}},
		         {"type":"web_search"},
		         {"type":"mcp","server_label":"s","server_url":"https://example.com/mcp"}],
		"functions":[{"name":"g"}],
		"function_call":"auto",
		"audio":{"voice":"alloy","format":"wav"},
		"modalities":["text","audio"],
		"messages":[
			{"role":"user","content":[
				{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}},
				{"type":"text","text":"hi"},
				{"type":"file","file":{"file_id":"f1"}},
				{"type":"input_audio","input_audio":{"data":"BBBB","format":"wav"}}
			]},
			{"role":"assistant","content":"","function_call":{"name":"g","arguments":"{}"},"audio":{"id":"audio-1"}},
			{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/cat.png"}}]}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"n > 1", "logprobs", "web_search_options",
		"tools[type=web_search]", "tools[type=mcp]",
		"functions", "audio",
		"content[type=input_audio]", "content[type=file]",
	}
	if !reflect.DeepEqual(req.Unsupported, want) {
		t.Errorf("unsupported:\n got %v\nwant %v", req.Unsupported, want)
	}
	if req.N != 3 || !req.Logprobs {
		t.Errorf("n=%d logprobs=%v: the flags are still read", req.N, req.Logprobs)
	}
	// The expressible items survive next to the unsupported ones.
	if len(req.Tools) != 1 || req.Tools[0].Name != "f" {
		t.Errorf("tools: %+v", req.Tools)
	}
	if !reflect.DeepEqual(req.Messages[0].Content, []ir.Part{{Type: ir.PartText, Text: "hi"}}) {
		t.Errorf("message 0: %+v", req.Messages[0].Content)
	}
	if !reflect.DeepEqual(req.Messages[2].Content, []ir.Part{{Type: ir.PartImage, ImageURL: "https://example.com/cat.png"}}) {
		t.Errorf("message 2: %+v", req.Messages[2].Content)
	}
	if len(req.Unsupported) != 9 {
		t.Errorf("duplicate descriptors must be listed once: %v", req.Unsupported)
	}
}

// modalities of plain text only is not an audio request.
func TestParseClientRequestModalitiesTextOnly(t *testing.T) {
	req, err := ParseClientRequest([]byte(`{"modalities":["text"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Unsupported) != 0 {
		t.Errorf("unexpected unsupported features: %v", req.Unsupported)
	}
}

// Unknown top-level hints are ignored silently, whatever their type.
func TestParseClientRequestIgnoresUnknownHints(t *testing.T) {
	req, err := ParseClientRequest([]byte(`{"model":"m","messages":[],"user":"klein","metadata":{"a":1},
		"service_tier":"auto","store":true,"logit_bias":{"1":2},"presence_penalty":0.5,
		"frequency_penalty":0,"prediction":{"type":"content","content":"x"},"parallel_tool_calls":true,
		"top_logprobs":5,"some_future_parameter":{"nested":[1,2,3]},"safety_identifier":42}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.Model != "m" || len(req.Unsupported) != 0 || req.ResponseFormat != nil {
		t.Errorf("request: %+v", req)
	}
}

// A type mismatch is reported with the JSON path and the expected shape, the
// first one in document order, and never with a Go type.
func TestParseClientRequestValidationMessages(t *testing.T) {
	cases := []struct{ body, want string }{
		{`{"temperature":"hot"}`, "temperature: must be a number"},
		{`{"temperature":1e999}`, "temperature: must be a finite number"},
		{`{"top_p":"x"}`, "top_p: must be a number"},
		{`{"max_tokens":"x"}`, "max_tokens: must be an integer"},
		{`{"max_tokens":12.5}`, "max_tokens: must be an integer"},
		{`{"max_completion_tokens":"x"}`, "max_completion_tokens: must be an integer"},
		{`{"seed":"x"}`, "seed: must be an integer"},
		{`{"top_k":0.5}`, "top_k: must be an integer"},
		{`{"model":3}`, "model: must be a string"},
		{`{"stream":"yes"}`, "stream: must be a boolean"},
		{`{"messages":"hi"}`, "messages: must be an array"},
		{`{"messages":[3]}`, "messages[0]: must be an object"},
		{`{"messages":[{"role":3}]}`, "messages[0].role: must be a string"},
		{`{"messages":[{"content":{"a":1}}]}`, "messages[0].content: must be a string or an array of content parts"},
		{`{"messages":[{"content":[{"type":"text","text":3}]}]}`, "messages[0].content[0].text: must be a string"},
		{`{"messages":[{"content":[{"type":"image_url"}]}]}`, "messages[0].content[0].image_url: must be an object"},
		{`{"messages":[{"content":[{"type":"image_url","image_url":"https://x"}]}]}`, "messages[0].content[0].image_url: must be an object"},
		{`{"messages":[{"tool_calls":[{"function":"f"}]}]}`, "messages[0].tool_calls[0].function: must be an object"},
		{`{"messages":[{"tool_calls":"call"}]}`, "messages[0].tool_calls: must be an array"},
		{`{"messages":[{"reasoning":1}]}`, "messages[0].reasoning: must be a string"},
		{`{"messages":[{"refusal":[]}]}`, "messages[0].refusal: must be a string"},
		{`{"stop":3}`, "stop: must be a string or an array of strings"},
		{`{"stop":[1,2]}`, "stop[0]: must be a string"},
		{`{"tools":{"a":1}}`, "tools: must be an array"},
		{`{"tools":[{"type":"function"}]}`, "tools[0].function: must be an object"},
		{`{"tools":[{"type":"function","function":"f"}]}`, "tools[0].function: must be an object"},
		{`{"tools":[{"type":"function","function":{"name":1}}]}`, "tools[0].function.name: must be a string"},
		{`{"tools":[{"type":"function","function":{"strict":"yes"}}]}`, "tools[0].function.strict: must be a boolean"},
		{`{"tool_choice":3}`, "tool_choice: must be a string or an object"},
		{`{"tool_choice":"bogus"}`, `tool_choice: must be "auto", "none", "required" or an object naming a function`},
		{`{"tool_choice":{"type":3}}`, "tool_choice.type: must be a string"},
		{`{"tool_choice":{"type":"bogus"}}`, `tool_choice.type: unsupported value "bogus"`},
		{`{"stream_options":true}`, "stream_options: must be an object"},
		{`{"stream_options":{"include_usage":"yes"}}`, "stream_options.include_usage: must be a boolean"},
		{`{"response_format":"x"}`, "response_format: must be an object"},
		{`{"response_format":{}}`, "response_format.type: is required"},
		{`{"response_format":{"type":"json_schema"}}`, "response_format.json_schema: must be an object"},
		{`{"response_format":{"type":"json_schema","json_schema":{"strict":1}}}`, "response_format.json_schema.strict: must be a boolean"},
		{`{"reasoning_effort":5}`, "reasoning_effort: must be a string"},
		{`{"n":"two"}`, "n: must be an integer"},
		{`{"logprobs":"yes"}`, "logprobs: must be a boolean"},
		{`{"modalities":"audio"}`, "modalities: must be an array"},
		{`{"modalities":[1]}`, "modalities[0]: must be a string"},
	}
	for _, c := range cases {
		_, err := ParseClientRequest([]byte(c.body))
		if err == nil {
			t.Errorf("%s: want error %q", c.body, c.want)
			continue
		}
		if err.Error() != c.want {
			t.Errorf("%s:\n got  %q\nwant %q", c.body, err.Error(), c.want)
		}
	}

	// The first mistake in document order is the one reported.
	_, err := ParseClientRequest([]byte(`{"temperature":"hot","model":3,"seed":"x"}`))
	if err == nil || err.Error() != "temperature: must be a number" {
		t.Errorf("document order: %v", err)
	}

	for _, body := range []string{`not json`, ``, `{"model":"m"} trailing`, `{"model":"m",}`, `{"model":"m" "stream":true}`} {
		_, err := ParseClientRequest([]byte(body))
		if err == nil || !strings.HasPrefix(err.Error(), "request body: malformed JSON") {
			t.Errorf("%q: want a malformed-JSON error, got %v", body, err)
		}
	}
	for _, body := range []string{`[1,2]`, `null`, `"x"`, `3`} {
		_, err := ParseClientRequest([]byte(body))
		if err == nil || err.Error() != "request body: must be a JSON object" {
			t.Errorf("%q: want a JSON-object error, got %v", body, err)
		}
	}
	// Never a Go type in a message the client gets to read.
	for _, body := range []string{`{"temperature":"hot"}`, `not json`, ``, `{"messages":[{"tool_calls":[{"function":"f"}]}]}`} {
		_, err := ParseClientRequest([]byte(body))
		for _, detail := range []string{"json:", "Go value", "struct field", "float64", "int64", "RawMessage"} {
			if err != nil && strings.Contains(err.Error(), detail) {
				t.Errorf("%s: error %q leaks a Go detail", body, err.Error())
			}
		}
	}
}
