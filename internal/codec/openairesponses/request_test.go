package openairesponses

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"kleinia.io/llmgw/internal/ir"
)

// The plain request form that passed verbatim against a live upstream.
func TestParseClientRequestPlain(t *testing.T) {
	body := `{"model":"test-model",
	          "input":[{"role":"user","content":[{"type":"input_text","text":"用一句话介绍你自己"}]}],
	          "max_output_tokens":128,"temperature":0}`
	req, err := ParseClientRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if req.Model != "test-model" {
		t.Fatalf("model = %q", req.Model)
	}
	if len(req.Messages) != 1 {
		t.Fatalf("messages = %+v", req.Messages)
	}
	m := req.Messages[0]
	if m.Role != ir.RoleUser || len(m.Content) != 1 || m.Content[0].Type != ir.PartText ||
		m.Content[0].Text != "用一句话介绍你自己" {
		t.Fatalf("message = %+v", m)
	}
	if req.Sampling.MaxTokens != 128 {
		t.Fatalf("max_output_tokens = %d", req.Sampling.MaxTokens)
	}
	if req.Sampling.Temperature == nil || *req.Sampling.Temperature != 0 {
		t.Fatalf("temperature = %v", req.Sampling.Temperature)
	}
	if req.Stream {
		t.Fatal("stream should be false")
	}
	if len(req.Tools) != 0 || req.ToolChoice != nil || len(req.Unsupported) != 0 {
		t.Fatalf("tools/tool_choice/unsupported should be empty: %+v", req)
	}
}

func TestParseClientRequestStringInput(t *testing.T) {
	req, err := ParseClientRequest([]byte(`{"model":"m","input":"你好"}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 1 || req.Messages[0].Role != ir.RoleUser ||
		req.Messages[0].Content[0].Text != "你好" {
		t.Fatalf("messages = %+v", req.Messages)
	}
}

// The tool round-trip form verified against a live upstream: easy-input user
// message, reasoning + function_call replay, function_call_output, flat
// function tools (testdata/resp_tools_roundtrip.json).
func TestParseClientRequestToolsRoundtrip(t *testing.T) {
	body := `{
	  "model": "test-model",
	  "instructions": "你是天气助手",
	  "input": [
	    {"role": "user", "content": [{"type": "input_text", "text": "北京天气怎么样？"}]},
	    {"type": "reasoning", "id": "rs_551013db078b43bba1567b477190a6c2",
	     "summary": [{"type": "summary_text", "text": "用户问北京天气。"},
	                 {"type": "summary_text", "text": "调用工具。"}]},
	    {"type": "function_call", "call_id": "call_00_f6cjso6e2ck984bd46iq7nlr",
	     "name": "get_weather", "arguments": "{\"city\": \"北京\"}"},
	    {"type": "function_call_output", "call_id": "call_00_f6cjso6e2ck984bd46iq7nlr",
	     "output": "{\"temp_c\":18,\"condition\":\"晴\"}"}
	  ],
	  "tools": [{"type": "function", "name": "get_weather",
	             "description": "查询指定城市的当前天气",
	             "parameters": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}],
	  "tool_choice": "auto",
	  "max_output_tokens": 128,
	  "temperature": 0,
	  "stream": false
	}`
	req, err := ParseClientRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	want := []ir.Message{
		{Role: ir.RoleSystem, Content: []ir.Part{{Type: ir.PartText, Text: "你是天气助手"}}},
		{Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartText, Text: "北京天气怎么样？"}}},
		{Role: ir.RoleAssistant, Content: []ir.Part{
			{Type: ir.PartThinking, Text: "用户问北京天气。调用工具。"},
			{Type: ir.PartToolUse, ToolCallID: "call_00_f6cjso6e2ck984bd46iq7nlr",
				ToolName: "get_weather", ToolArgsJSON: `{"city": "北京"}`},
		}},
		{Role: ir.RoleTool, Content: []ir.Part{
			{Type: ir.PartToolResult, ToolCallID: "call_00_f6cjso6e2ck984bd46iq7nlr",
				ToolOutput: `{"temp_c":18,"condition":"晴"}`},
		}},
	}
	if !reflect.DeepEqual(req.Messages, want) {
		t.Fatalf("messages mismatch:\n got %+v\nwant %+v", req.Messages, want)
	}
	if len(req.Tools) != 1 || req.Tools[0].Name != "get_weather" ||
		req.Tools[0].Description != "查询指定城市的当前天气" {
		t.Fatalf("tools = %+v", req.Tools)
	}
	if req.Tools[0].Strict != nil {
		t.Fatalf("strict not sent must stay unset: %+v", req.Tools[0].Strict)
	}
	var schema map[string]any
	if err := json.Unmarshal(req.Tools[0].ParametersJSON, &schema); err != nil {
		t.Fatalf("parameters not valid JSON: %v", err)
	}
	if req.ToolChoice == nil || req.ToolChoice.Type != ir.ToolChoiceAuto {
		t.Fatalf("tool_choice = %+v", req.ToolChoice)
	}
}

// Clients replay prior Responses output arrays as input; the goldens' own
// output items must parse back into IR (message items with output_text
// content, function_call items with dual ids).
func TestParseClientRequestReplaysGoldenOutput(t *testing.T) {
	for _, file := range []string{"resp_plain.json", "resp_tools.json"} {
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
		body, _ := json.Marshal(map[string]any{"model": "m", "input": g.Output})
		req, err := ParseClientRequest(body)
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		for _, m := range req.Messages {
			if m.Role != ir.RoleAssistant {
				t.Fatalf("%s: unexpected role %q", file, m.Role)
			}
		}
		switch file {
		case "resp_plain.json":
			if len(req.Messages) != 2 {
				t.Fatalf("resp_plain: messages = %+v", req.Messages)
			}
			if p := req.Messages[0].Content[0]; p.Type != ir.PartThinking || p.Text == "" {
				t.Fatalf("resp_plain: thinking part = %+v", p)
			}
			if p := req.Messages[1].Content[0]; p.Type != ir.PartText || p.Text == "" {
				t.Fatalf("resp_plain: text part = %+v", p)
			}
		case "resp_tools.json":
			// reasoning + function_call collapse into one assistant message.
			if len(req.Messages) != 1 || len(req.Messages[0].Content) != 2 {
				t.Fatalf("resp_tools: messages = %+v", req.Messages)
			}
			tu := req.Messages[0].Content[1]
			if tu.Type != ir.PartToolUse || tu.ToolCallID != "call_00_f6cjso6e2ck984bd46iq7nlr" ||
				tu.ToolName != "get_weather" || tu.ToolArgsJSON != `{"city": "北京"}` {
				t.Fatalf("resp_tools: tool part = %+v", tu)
			}
		}
	}
}

// Each tool call keeps its own step: a function_call_output ends the turn its
// call belongs to, so the next call opens a new assistant turn instead of
// joining the previous one.
func TestParseClientRequestMultiStepToolCalls(t *testing.T) {
	t.Run("sequential steps", func(t *testing.T) {
		body := `{"model":"m","input":[
		  {"role":"user","content":"two steps"},
		  {"type":"function_call","call_id":"c1","name":"first","arguments":"{\"n\":1}"},
		  {"type":"function_call_output","call_id":"c1","output":"r1"},
		  {"type":"function_call","call_id":"c2","name":"second","arguments":"{\"n\":2}"},
		  {"type":"function_call_output","call_id":"c2","output":"r2"}]}`
		req, err := ParseClientRequest([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		want := []ir.Message{
			{Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartText, Text: "two steps"}}},
			{Role: ir.RoleAssistant, Content: []ir.Part{
				{Type: ir.PartToolUse, ToolCallID: "c1", ToolName: "first", ToolArgsJSON: `{"n":1}`}}},
			{Role: ir.RoleTool, Content: []ir.Part{
				{Type: ir.PartToolResult, ToolCallID: "c1", ToolOutput: "r1"}}},
			{Role: ir.RoleAssistant, Content: []ir.Part{
				{Type: ir.PartToolUse, ToolCallID: "c2", ToolName: "second", ToolArgsJSON: `{"n":2}`}}},
			{Role: ir.RoleTool, Content: []ir.Part{
				{Type: ir.PartToolResult, ToolCallID: "c2", ToolOutput: "r2"}}},
		}
		if !reflect.DeepEqual(req.Messages, want) {
			t.Fatalf("messages mismatch:\n got %+v\nwant %+v", req.Messages, want)
		}
	})

	t.Run("parallel calls share a turn, reasoning attaches to the step it precedes", func(t *testing.T) {
		body := `{"model":"m","input":[
		  {"role":"user","content":"go"},
		  {"type":"reasoning","summary":[{"type":"summary_text","text":"plan a and b."}]},
		  {"type":"function_call","call_id":"a","name":"fa","arguments":"{}"},
		  {"type":"function_call","call_id":"b","name":"fb","arguments":"{}"},
		  {"type":"function_call_output","call_id":"a","output":"ra"},
		  {"type":"function_call_output","call_id":"b","output":"rb"},
		  {"type":"reasoning","summary":[{"type":"summary_text","text":"now conclude."}]},
		  {"type":"function_call","call_id":"c","name":"fc","arguments":"{}"},
		  {"type":"function_call_output","call_id":"c","output":"rc"},
		  {"role":"user","content":"thanks"}]}`
		req, err := ParseClientRequest([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		want := []ir.Message{
			{Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartText, Text: "go"}}},
			{Role: ir.RoleAssistant, Content: []ir.Part{
				{Type: ir.PartThinking, Text: "plan a and b."},
				{Type: ir.PartToolUse, ToolCallID: "a", ToolName: "fa", ToolArgsJSON: "{}"},
				{Type: ir.PartToolUse, ToolCallID: "b", ToolName: "fb", ToolArgsJSON: "{}"},
			}},
			{Role: ir.RoleTool, Content: []ir.Part{{Type: ir.PartToolResult, ToolCallID: "a", ToolOutput: "ra"}}},
			{Role: ir.RoleTool, Content: []ir.Part{{Type: ir.PartToolResult, ToolCallID: "b", ToolOutput: "rb"}}},
			{Role: ir.RoleAssistant, Content: []ir.Part{
				{Type: ir.PartThinking, Text: "now conclude."},
				{Type: ir.PartToolUse, ToolCallID: "c", ToolName: "fc", ToolArgsJSON: "{}"},
			}},
			{Role: ir.RoleTool, Content: []ir.Part{{Type: ir.PartToolResult, ToolCallID: "c", ToolOutput: "rc"}}},
			{Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartText, Text: "thanks"}}},
		}
		if !reflect.DeepEqual(req.Messages, want) {
			t.Fatalf("messages mismatch:\n got %+v\nwant %+v", req.Messages, want)
		}
	})

	t.Run("assistant text followed by its call stays one turn", func(t *testing.T) {
		body := `{"model":"m","input":[
		  {"type":"message","role":"assistant","content":[{"type":"output_text","text":"let me look"}]},
		  {"type":"function_call","call_id":"c1","name":"first","arguments":"{}"},
		  {"type":"function_call_output","call_id":"c1","output":"r1"},
		  {"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}]}`
		req, err := ParseClientRequest([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		want := []ir.Message{
			{Role: ir.RoleAssistant, Content: []ir.Part{
				{Type: ir.PartText, Text: "let me look"},
				{Type: ir.PartToolUse, ToolCallID: "c1", ToolName: "first", ToolArgsJSON: "{}"},
			}},
			{Role: ir.RoleTool, Content: []ir.Part{{Type: ir.PartToolResult, ToolCallID: "c1", ToolOutput: "r1"}}},
			{Role: ir.RoleAssistant, Content: []ir.Part{{Type: ir.PartText, Text: "done"}}},
		}
		if !reflect.DeepEqual(req.Messages, want) {
			t.Fatalf("messages mismatch:\n got %+v\nwant %+v", req.Messages, want)
		}
	})
}

// Unknown top-level hints are neither stored nor rejected; the ones the IR
// can express are translated, the ones it cannot are listed in Unsupported.
func TestParseClientRequestIgnoresUnknownHints(t *testing.T) {
	body := `{"model":"m","input":"hi","store":false,"metadata":{"a":"b"},
	          "truncation":"auto","service_tier":"priority","safety_identifier":"user-1",
	          "prompt_cache_key":"k","prompt_cache_retention":"24h","parallel_tool_calls":true,
	          "max_tool_calls":3,"include":["reasoning.encrypted_content"],
	          "reasoning":{"effort":"low","summary":"auto"},
	          "text":{"format":{"type":"json_object"},"verbosity":"low"},
	          "previous_response_id":"resp_x"}`
	req, err := ParseClientRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if req.Sampling.ReasoningEffort != "low" {
		t.Fatalf("reasoning effort = %q", req.Sampling.ReasoningEffort)
	}
	if rf := req.ResponseFormat; rf == nil || rf.Type != "json_object" || rf.Name != "" || rf.Strict != nil || rf.Schema != nil {
		t.Fatalf("response format = %+v, want a bare json_object", rf)
	}
	if want := []string{"previous_response_id"}; !reflect.DeepEqual(req.Unsupported, want) {
		t.Fatalf("unsupported = %v, want %v", req.Unsupported, want)
	}
	if len(req.Messages) != 1 {
		t.Fatalf("messages = %+v", req.Messages)
	}
}

func TestParseClientRequestTextFormat(t *testing.T) {
	schema := `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false}`
	req, err := ParseClientRequest([]byte(`{"model":"m","input":"hi","text":{"verbosity":"medium","format":{
	  "type":"json_schema","name":"weather","strict":true,"schema":` + schema + `}}}`))
	if err != nil {
		t.Fatal(err)
	}
	rf := req.ResponseFormat
	if rf == nil || rf.Type != "json_schema" || rf.Name != "weather" || rf.Strict == nil || !*rf.Strict {
		t.Fatalf("response format = %+v", rf)
	}
	if string(rf.Schema) != schema {
		t.Fatalf("schema = %s, want the client's object verbatim", rf.Schema)
	}

	req, err = ParseClientRequest([]byte(`{"model":"m","input":"hi","text":{"format":{"type":"json_schema","name":"n","schema":{}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if rf := req.ResponseFormat; rf == nil || rf.Strict != nil {
		t.Fatalf("absent strict must stay unset: %+v", rf)
	}

	req, err = ParseClientRequest([]byte(`{"model":"m","input":"hi","text":{"format":{"type":"text"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.ResponseFormat != nil {
		t.Fatalf("type text means no format, got %+v", req.ResponseFormat)
	}

	// A format type the IR cannot express is neither dropped nor rejected:
	// it is recorded so cross-protocol translation refuses the request.
	req, err = ParseClientRequest([]byte(`{"model":"m","input":"hi","text":{"format":{"type":"grammar","grammar":"root ::= ..."}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.ResponseFormat != nil || len(req.Unsupported) != 1 || req.Unsupported[0] != "text.format[type=grammar]" {
		t.Fatalf("format = %+v, unsupported = %v", req.ResponseFormat, req.Unsupported)
	}
}

func TestParseClientRequestReasoningEffortAndStrict(t *testing.T) {
	body := `{"model":"m","input":"hi","reasoning":{"effort":"high","max_output_tokens":2048},
	  "tools":[{"type":"function","name":"a","strict":true},
	           {"type":"function","name":"b","strict":false},
	           {"type":"function","name":"c"}]}`
	req, err := ParseClientRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if req.Sampling.ReasoningEffort != "high" {
		t.Fatalf("reasoning effort = %q", req.Sampling.ReasoningEffort)
	}
	if req.Sampling.MaxTokens != 0 {
		t.Fatalf("reasoning.max_output_tokens is a hint and must not set max_output_tokens: %d", req.Sampling.MaxTokens)
	}
	if len(req.Tools) != 3 {
		t.Fatalf("tools = %+v", req.Tools)
	}
	a, b, c := req.Tools[0].Strict, req.Tools[1].Strict, req.Tools[2].Strict
	if a == nil || !*a {
		t.Fatalf("tools[0].strict = %v, want true", a)
	}
	if b == nil || *b {
		t.Fatalf("tools[1].strict = %v, want false", b)
	}
	if c != nil {
		t.Fatalf("tools[2].strict = %v, want unset", c)
	}
}

func TestParseClientRequestRefusalAndReasoningContent(t *testing.T) {
	t.Run("refusal content part", func(t *testing.T) {
		req, err := ParseClientRequest([]byte(`{"model":"m","input":[
		  {"role":"assistant","content":[
		    {"type":"output_text","text":"I can't help with"},
		    {"type":"refusal","refusal":"bypassing safety measures."}]},
		  {"role":"user","content":"ok"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		want := []ir.Message{
			{Role: ir.RoleAssistant, Content: []ir.Part{
				{Type: ir.PartText, Text: "I can't help with"},
				{Type: ir.PartRefusal, Text: "bypassing safety measures."},
			}},
			{Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartText, Text: "ok"}}},
		}
		if !reflect.DeepEqual(req.Messages, want) {
			t.Fatalf("messages mismatch:\n got %+v\nwant %+v", req.Messages, want)
		}
	})
	t.Run("reasoning text under content", func(t *testing.T) {
		req, err := ParseClientRequest([]byte(`{"model":"m","input":[
		  {"type":"reasoning","id":"rs_1","summary":[],
		   "content":[{"type":"reasoning_text","text":"weighing the "},{"type":"reasoning_text","text":"options."}]},
		  {"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if len(req.Messages) != 2 || req.Messages[0].Role != ir.RoleAssistant ||
			len(req.Messages[0].Content) != 1 || req.Messages[0].Content[0].Type != ir.PartThinking ||
			req.Messages[0].Content[0].Text != "weighing the options." {
			t.Fatalf("messages = %+v", req.Messages)
		}
	})
	t.Run("summary and content are both read", func(t *testing.T) {
		req, err := ParseClientRequest([]byte(`{"model":"m","input":[
		  {"type":"reasoning","summary":[{"type":"summary_text","text":"summary."}],
		   "content":[{"type":"reasoning_text","text":" detail."},{"type":"encrypted_content","encrypted_content":"gAAAA"}]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if len(req.Messages) != 1 || len(req.Messages[0].Content) != 1 ||
			req.Messages[0].Content[0].Text != "summary. detail." {
			t.Fatalf("messages = %+v", req.Messages)
		}
	})
	t.Run("reasoning item without text opens no turn", func(t *testing.T) {
		req, err := ParseClientRequest([]byte(`{"model":"m","input":[
		  {"role":"user","content":"hi"},
		  {"type":"reasoning","summary":[],"content":[{"type":"encrypted_content","encrypted_content":"gAAAA"}]}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if len(req.Messages) != 1 || req.Messages[0].Role != ir.RoleUser {
			t.Fatalf("messages = %+v", req.Messages)
		}
	})
}

func TestParseClientRequestToolChoiceForms(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want ir.ToolChoice
	}{
		{`"auto"`, ir.ToolChoice{Type: ir.ToolChoiceAuto}},
		{`"none"`, ir.ToolChoice{Type: ir.ToolChoiceNone}},
		{`"required"`, ir.ToolChoice{Type: ir.ToolChoiceRequired}},
		{`{"type":"function","name":"get_weather"}`, ir.ToolChoice{Type: ir.ToolChoiceNamed, Name: "get_weather"}},
	} {
		body, _ := json.Marshal(map[string]any{"model": "m", "input": "hi", "tool_choice": json.RawMessage(tc.in)})
		req, err := ParseClientRequest(body)
		if err != nil {
			t.Fatalf("%s: %v", tc.in, err)
		}
		if req.ToolChoice == nil || *req.ToolChoice != tc.want {
			t.Fatalf("%s: tool_choice = %+v, want %+v", tc.in, req.ToolChoice, tc.want)
		}
	}
}

func TestParseClientRequestImageAndRoles(t *testing.T) {
	body := `{"model":"m","instructions":"sys","input":[
	  {"role":"developer","content":"dev rules"},
	  {"role":"user","content":[
	    {"type":"input_text","text":"看图"},
	    {"type":"input_image","image_url":"https://example.com/a.png","detail":"high"}]}]}`
	req, err := ParseClientRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Messages) != 3 {
		t.Fatalf("messages = %+v", req.Messages)
	}
	if req.Messages[0].Role != ir.RoleSystem || req.Messages[0].Content[0].Text != "sys" {
		t.Fatalf("instructions message = %+v", req.Messages[0])
	}
	if req.Messages[1].Role != ir.RoleSystem || req.Messages[1].Content[0].Text != "dev rules" {
		t.Fatalf("developer message = %+v", req.Messages[1])
	}
	u := req.Messages[2]
	if u.Role != ir.RoleUser || len(u.Content) != 2 {
		t.Fatalf("user message = %+v", u)
	}
	if img := u.Content[1]; img.Type != ir.PartImage || img.ImageURL != "https://example.com/a.png" {
		t.Fatalf("image part = %+v", img)
	}
}

// Official-API array form of function_call_output, and the chat-style
// image_url object — both accepted defensively.
func TestParseClientRequestLenientForms(t *testing.T) {
	body := `{"model":"m","input":[
	  {"type":"function_call_output","call_id":"c1",
	   "output":[{"type":"output_text","text":"部分一"},{"type":"output_text","text":"部分二"}]},
	  {"role":"user","content":[{"type":"input_image","image_url":{"url":"data:image/png;base64,AAA"}}]}]}`
	req, err := ParseClientRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	out := req.Messages[0].Content[0]
	if out.Type != ir.PartToolResult || out.ToolCallID != "c1" || out.ToolOutput != "部分一\n部分二" {
		t.Fatalf("tool output = %+v", out)
	}
	img := req.Messages[1].Content[0]
	if img.Type != ir.PartImage || img.ImageURL != "data:image/png;base64,AAA" {
		t.Fatalf("image part = %+v", img)
	}
}

// Features the IR cannot express are recorded as descriptors instead of
// being dropped or rejected; the descriptor order follows the request's
// structure and duplicates are listed once.
func TestParseClientRequestUnsupportedDescriptors(t *testing.T) {
	t.Run("all descriptors", func(t *testing.T) {
		body := `{"model":"m","previous_response_id":"resp_1","background":true,"top_logprobs":5,
		  "tools":[{"type":"function","name":"lookup"},
		           {"type":"web_search_preview"},
		           {"type":"mcp","server_label":"deepwiki"}],
		  "input":[
		    {"type":"item_reference","id":"rs_1"},
		    {"type":"item_reference","id":"msg_1"},
		    {"type":"web_search_call","id":"ws_1"},
		    {"type":"computer_call","id":"cu_1","call_id":"c9","action":{}},
		    {"role":"user","content":[
		      {"type":"input_text","text":"see attached"},
		      {"type":"input_file","file_data":"data:application/pdf;base64,AAA"},
		      {"type":"input_audio","input_audio":{"data":"AAA","format":"wav"}},
		      {"type":"input_image","image_url":"https://example.com/a.png"}]},
		    {"type":"mcp_approval_response","approval_request_id":"mcr_1"},
		    {"role":"user","content":"thanks"}]}`
		req, err := ParseClientRequest([]byte(body))
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"input[type=item_reference]",
			"input[type=web_search_call]",
			"input[type=computer_call]",
			"content[type=input_file]",
			"content[type=input_audio]",
			"input[type=mcp_approval_response]",
			"tools[type=web_search_preview]",
			"tools[type=mcp]",
			"logprobs",
			"background mode",
			"previous_response_id",
		}
		if !reflect.DeepEqual(req.Unsupported, want) {
			t.Fatalf("unsupported mismatch:\n got %v\nwant %v", req.Unsupported, want)
		}
		// Expressible siblings survive next to the skipped items.
		if len(req.Tools) != 1 || req.Tools[0].Name != "lookup" {
			t.Fatalf("tools = %+v", req.Tools)
		}
		if !req.Logprobs {
			t.Fatal("top_logprobs must set Logprobs")
		}
		if len(req.Messages) != 2 || req.Messages[0].Content[0].Text != "see attached" ||
			req.Messages[0].Content[1].Type != ir.PartImage {
			t.Fatalf("messages = %+v", req.Messages)
		}
	})

	t.Run("features that are off or absent record nothing", func(t *testing.T) {
		req, err := ParseClientRequest([]byte(`{"model":"m","input":"hi","background":false,
		  "top_logprobs":0,"previous_response_id":"","top_p":0.9}`))
		if err != nil {
			t.Fatal(err)
		}
		if len(req.Unsupported) != 0 || req.Logprobs {
			t.Fatalf("unsupported = %v, logprobs = %v", req.Unsupported, req.Logprobs)
		}
	})
}

func TestParseClientRequestErrors(t *testing.T) {
	cases := []struct {
		body string
		want string // a fragment the message must carry
	}{
		{`{`, "invalid JSON body"},
		{``, "invalid JSON body"},
		{`[]`, "must be a JSON object"},
		{`"hi"`, "must be a JSON object"},
		{`null`, "must be a JSON object"},
		{`{"model":"m"}`, "field input is required"},
		{`{"model":"m","input":null}`, "field input is required"},
		{`{"model":"m","input":123}`, "field input must be a string or an array of items"},
		{`{"model":5,"input":"hi"}`, "field model must be a string"},
		{`{"model":"m","input":"hi","temperature":"hot"}`, "field temperature must be a number"},
		{`{"model":"m","input":"hi","top_p":[1]}`, "field top_p must be a number"},
		{`{"model":"m","input":"hi","max_output_tokens":1.5}`, "field max_output_tokens must be an integer"},
		{`{"model":"m","input":"hi","stream":"yes"}`, "field stream must be a boolean"},
		{`{"model":"m","input":"hi","instructions":[]}`, "field instructions must be a string"},
		{`{"model":"m","input":"hi","tools":{"type":"function"}}`, "field tools must be an array"},
		{`{"model":"m","input":"hi","tools":[{"type":"function","name":7}]}`, "field tools[0].name must be a string"},
		{`{"model":"m","input":"hi","tools":[{"type":"function","name":"f","strict":"yes"}]}`, "field tools[0].strict must be a boolean"},
		{`{"model":"m","input":"hi","tools":[{"type":"function","description":"no name"}]}`, "field tools[0].name is required"},
		{`{"model":"m","input":"hi","tool_choice":"sometimes"}`, "field tool_choice must be"},
		{`{"model":"m","input":"hi","tool_choice":{"type":"web_search"}}`, "field tool_choice must be"},
		{`{"model":"m","input":"hi","tool_choice":5}`, "field tool_choice must be a string or an object"},
		{`{"model":"m","input":"hi","reasoning":{"effort":3}}`, "field reasoning.effort must be a string"},
		{`{"model":"m","input":"hi","reasoning":"high"}`, "field reasoning must be an object"},
		{`{"model":"m","input":"hi","text":{"format":{"name":"n"}}}`, `field text.format.type must be "text", "json_object" or "json_schema"`},
		{`{"model":"m","input":"hi","text":{"format":{"type":"json_schema","schema":{}}}}`, "field text.format.name is required"},
		{`{"model":"m","input":"hi","text":{"format":{"type":"json_schema","name":"n"}}}`, "field text.format.schema is required"},
		{`{"model":"m","input":"hi","text":"plain"}`, "field text must be an object"},
		{`{"model":"m","input":"hi","top_logprobs":"5"}`, "field top_logprobs must be an integer"},
		{`{"model":"m","input":"hi","top_logprobs":-1}`, "field top_logprobs must not be negative"},
		{`{"model":"m","input":"hi","background":"yes"}`, "field background must be a boolean"},
		{`{"model":"m","input":"hi","previous_response_id":42}`, "field previous_response_id must be a string"},
		{`{"model":"m","input":["plain string"]}`, "field input[0] must be an object"},
		{`{"model":"m","input":[{"role":"wizard","content":"x"}]}`, `field input[0].role must be "user", "assistant", "system" or "developer"`},
		{`{"model":"m","input":[{"type":"message","role":"user","content":42}]}`, "field input[0].content must be a string or an array of parts"},
		{`{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":1}]}]}`, "field input[0].content[0].text must be a string"},
		{`{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":5}]}]}`, "field input[0].content[0].image_url must be a string"},
		{`{"model":"m","input":[{"type":"function_call","name":"f"}]}`, "function_call item input[0] requires call_id and name"},
		{`{"model":"m","input":[{"role":"user","content":"x"},{"type":"function_call","name":"f","arguments":{"a":1}}]}`, "input[1].arguments must be a string"},
		{`{"model":"m","input":[{"type":"function_call_output","call_id":"c","output":5}]}`, "input[0].output must be a string or an array of parts"},
		{`{"model":"m","input":[{"type":"function_call_output","call_id":"c","output":[{"type":"output_text","text":5}]}]}`, "input[0].output[0].text must be a string"},
		{`{"model":"m","input":[{"type":"reasoning","summary":"x"}]}`, "input[0].summary must be an array"},
		{`{"model":"m","input":[{"type":"reasoning","summary":[{"type":"summary_text","text":true}]}]}`, "input[0].summary[0].text must be a string"},
		{`{"model":"m","input":[{"type":"reasoning","content":"thinking"}]}`, "input[0].content must be an array"},
	}
	// Fragments encoding/json or the Go type system would leak into messages.
	goLeakage := []string{"json:", "cannot unmarshal", "Go value", "Go struct", "float64", "int64", "interface", "*ir.", "[]", "map["}
	for _, tc := range cases {
		_, err := ParseClientRequest([]byte(tc.body))
		if err == nil {
			t.Fatalf("ParseClientRequest(%s) succeeded, want error", tc.body)
		}
		msg := err.Error()
		if !strings.HasPrefix(msg, "responses: ") {
			t.Fatalf("ParseClientRequest(%s) = %q, want the responses: prefix", tc.body, msg)
		}
		if !strings.Contains(msg, tc.want) {
			t.Fatalf("ParseClientRequest(%s) = %q, want it to contain %q", tc.body, msg, tc.want)
		}
		for _, leak := range goLeakage {
			if strings.Contains(msg, leak) {
				t.Fatalf("ParseClientRequest(%s) = %q leaks %q", tc.body, msg, leak)
			}
		}
	}
}
