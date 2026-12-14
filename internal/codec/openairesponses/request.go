package openairesponses

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"kleinia.io/llmgw/internal/ir"
)

// isNull reports whether a raw JSON value is null (or absent).
func isNull(raw json.RawMessage) bool {
	return len(raw) == 0 || strings.TrimSpace(string(raw)) == "null"
}

// decodeObject parses a JSON request body into its top-level members. A body
// that is not valid JSON, or not a JSON object, is a client error.
func decodeObject(body []byte) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	err := json.Unmarshal(body, &obj)
	var te *json.UnmarshalTypeError
	switch {
	case errors.As(err, &te), err == nil && obj == nil:
		return nil, errors.New("responses: request body must be a JSON object")
	case err != nil:
		return nil, fmt.Errorf("responses: invalid JSON body: %w", err)
	}
	return obj, nil
}

// decode unmarshals raw into dst, a pointer. A member of the wrong JSON type
// is reported as a client-facing error naming path — the member's location in
// the request body, such as "temperature" or "input[1]" — plus the offending
// sub-member when the mismatch is nested ("input[1].summary[0].text"). The
// message names JSON types only, never Go types.
func decode(raw json.RawMessage, dst any, path string) error {
	err := json.Unmarshal(raw, dst)
	var te *json.UnmarshalTypeError
	if !errors.As(err, &te) {
		if err != nil {
			return fmt.Errorf("responses: field %s is not valid JSON: %w", path, err)
		}
		return nil
	}
	where := path
	if te.Field != "" {
		where += bracketPath(te.Field)
	}
	return fmt.Errorf("responses: field %s must be %s (got %s)", where, jsonTypeName(te.Type), te.Value)
}

// bracketPath renders the dot-separated member path encoding/json attaches
// to a type error ("summary.0.text") as a path suffix in the bracketed
// spelling used by this codec's messages (".summary[0].text").
func bracketPath(dotted string) string {
	var sb strings.Builder
	for _, seg := range strings.Split(dotted, ".") {
		if seg != "" && strings.IndexFunc(seg, func(r rune) bool { return r < '0' || r > '9' }) < 0 {
			sb.WriteString("[" + seg + "]")
		} else {
			sb.WriteString("." + seg)
		}
	}
	return sb.String()
}

// jsonTypeName names, in JSON terms, the type a decode destination accepts.
func jsonTypeName(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Bool:
		return "a boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return "an integer"
	case reflect.Float32, reflect.Float64:
		return "a number"
	case reflect.String:
		return "a string"
	case reflect.Slice, reflect.Array:
		return "an array"
	case reflect.Struct, reflect.Map:
		return "an object"
	default:
		return "a value of the expected type"
	}
}

// unsupported collects the descriptors of request features the IR cannot
// express, in first-seen order and without duplicates.
type unsupported []string

// add records a descriptor unless it is already listed.
func (u *unsupported) add(desc string) {
	for _, d := range *u {
		if d == desc {
			return
		}
	}
	*u = append(*u, desc)
}

// ParseClientRequest decodes a /v1/responses request body into IR.
//
// Translated into IR: model, input (a string or an array of items),
// instructions, tools (flat function tools), tool_choice, max_output_tokens,
// temperature, top_p, reasoning.effort, text.format and stream. A feature
// the IR cannot express is neither dropped nor rejected: it is recorded in
// req.Unsupported as a short descriptor — tools[type=<type>] for non-function
// tools, content[type=<type>] for content parts other than text kinds and
// images, input[type=<type>] for other item kinds, text.format[type=<type>]
// for unknown response format types, logprobs for top_logprobs, background
// mode, previous_response_id — so cross-protocol translation
// refuses the request while same-protocol forwarding still carries the
// original body. Every other top-level member (store, metadata, truncation,
// service_tier, ...) is an upstream hint and is ignored.
//
// A malformed body, a missing input or a member of the wrong type is an
// error naming the offending member.
func ParseClientRequest(body []byte) (ir.Request, error) {
	top, err := decodeObject(body)
	if err != nil {
		return ir.Request{}, err
	}
	input, hasInput := top["input"]
	if !hasInput || isNull(input) {
		return ir.Request{}, fmt.Errorf("responses: field input is required")
	}

	var req ir.Request
	var uns unsupported
	var instructions string
	// Members are read in a fixed order so that req.Unsupported and the
	// error reported for a body with several bad members stay deterministic.
	for _, f := range []struct {
		name string
		dst  any
	}{
		{"model", &req.Model},
		{"instructions", &instructions},
		{"max_output_tokens", &req.Sampling.MaxTokens},
		{"temperature", &req.Sampling.Temperature},
		{"top_p", &req.Sampling.TopP},
		{"stream", &req.Stream},
	} {
		if v, ok := top[f.name]; ok {
			if err := decode(v, f.dst, f.name); err != nil {
				return ir.Request{}, err
			}
		}
	}
	if req.Messages, err = parseInput(input, &uns); err != nil {
		return ir.Request{}, err
	}
	if v, ok := top["tools"]; ok {
		if req.Tools, err = parseTools(v, &uns); err != nil {
			return ir.Request{}, err
		}
	}
	if v, ok := top["tool_choice"]; ok {
		if req.ToolChoice, err = parseToolChoice(v); err != nil {
			return ir.Request{}, err
		}
	}
	if v, ok := top["text"]; ok {
		if req.ResponseFormat, err = parseTextFormat(v, &uns); err != nil {
			return ir.Request{}, err
		}
	}
	if v, ok := top["reasoning"]; ok {
		var r struct {
			Effort string `json:"effort"`
		}
		if err := decode(v, &r, "reasoning"); err != nil {
			return ir.Request{}, err
		}
		req.Sampling.ReasoningEffort = r.Effort
	}
	if v, ok := top["top_logprobs"]; ok {
		var n int64
		if err := decode(v, &n, "top_logprobs"); err != nil {
			return ir.Request{}, err
		}
		if n < 0 {
			return ir.Request{}, fmt.Errorf("responses: field top_logprobs must not be negative")
		}
		if n > 0 {
			req.Logprobs = true
			uns.add("logprobs")
		}
	}
	if v, ok := top["background"]; ok {
		var background bool
		if err := decode(v, &background, "background"); err != nil {
			return ir.Request{}, err
		}
		if background {
			uns.add("background mode")
		}
	}
	if v, ok := top["previous_response_id"]; ok {
		var id string
		if err := decode(v, &id, "previous_response_id"); err != nil {
			return ir.Request{}, err
		}
		if id != "" {
			uns.add("previous_response_id")
		}
	}

	// instructions become a leading system message.
	if instructions != "" {
		sys := ir.Message{Role: ir.RoleSystem, Content: []ir.Part{{Type: ir.PartText, Text: instructions}}}
		req.Messages = append([]ir.Message{sys}, req.Messages...)
	}
	req.Unsupported = uns
	return req, nil
}

// inputItem is one member of the input array. Members are shared by item
// type: Content carries a message's content (a string or an array of parts)
// or a reasoning item's reasoning_text parts; Summary belongs to reasoning
// items.
type inputItem struct {
	Type    string          `json:"type"`
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
	CallID    string          `json:"call_id"`
	Name      string          `json:"name"`
	Arguments string          `json:"arguments"`
	Output    json.RawMessage `json:"output"`
}

// parseInput accepts the two input forms: a plain string (one user text
// message) or an array of items folded into turns:
//
//   - a message with role assistant opens an assistant turn; a message with
//     any other role closes the open turn;
//   - a reasoning item adds its thinking to the open assistant turn, opening
//     one when none is open;
//   - a function_call joins the open assistant turn the same way, so parallel
//     calls share a turn;
//   - a function_call_output closes the open assistant turn and becomes a
//     tool message.
//
// Each call therefore keeps its own step: [user, function_call(c1),
// function_call_output(c1), function_call(c2), function_call_output(c2)]
// becomes [user, assistant(c1), tool(c1), assistant(c2), tool(c2)]. Item
// types the IR cannot express are recorded in uns as input[type=<type>] and
// skipped.
func parseInput(raw json.RawMessage, uns *unsupported) ([]ir.Message, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return []ir.Message{{Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartText, Text: s}}}}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, errors.New("responses: field input must be a string or an array of items")
	}

	var msgs []ir.Message
	open := -1 // index in msgs of the open assistant turn, -1 when none is open
	openTurn := func() int {
		if open < 0 {
			msgs = append(msgs, ir.Message{Role: ir.RoleAssistant})
			open = len(msgs) - 1
		}
		return open
	}
	for i, rawItem := range items {
		path := fmt.Sprintf("input[%d]", i)
		var it inputItem
		if err := decode(rawItem, &it, path); err != nil {
			return nil, err
		}
		switch it.Type {
		case "", "message": // easy-input items omit "type"
			role, err := parseRole(it.Role, path)
			if err != nil {
				return nil, err
			}
			parts, err := parseContent(it.Content, path+".content", uns)
			if err != nil {
				return nil, err
			}
			msgs = append(msgs, ir.Message{Role: role, Content: parts})
			open = -1
			if role == ir.RoleAssistant {
				open = len(msgs) - 1
			}
		case "function_call":
			if it.CallID == "" || it.Name == "" {
				return nil, fmt.Errorf("responses: function_call item %s requires call_id and name", path)
			}
			idx := openTurn()
			msgs[idx].Content = append(msgs[idx].Content, ir.Part{
				Type: ir.PartToolUse, ToolCallID: it.CallID,
				ToolName: it.Name, ToolArgsJSON: it.Arguments,
			})
		case "function_call_output":
			if it.CallID == "" {
				return nil, fmt.Errorf("responses: function_call_output item %s requires call_id", path)
			}
			out, err := parseToolOutput(it.Output, path+".output")
			if err != nil {
				return nil, err
			}
			open = -1
			msgs = append(msgs, ir.Message{Role: ir.RoleTool, Content: []ir.Part{{
				Type: ir.PartToolResult, ToolCallID: it.CallID, ToolOutput: out,
			}}})
		case "reasoning":
			text, err := reasoningText(it, path)
			if err != nil {
				return nil, err
			}
			if text == "" {
				continue
			}
			idx := openTurn()
			msgs[idx].Content = append(msgs[idx].Content, ir.Part{Type: ir.PartThinking, Text: text})
		default:
			uns.add("input[type=" + it.Type + "]")
		}
	}
	return msgs, nil
}

// reasoningText concatenates a reasoning item's text: the summary texts, then
// the reasoning_text parts carried under content (the member some upstreams
// use instead of a summary).
func reasoningText(it inputItem, path string) (string, error) {
	var sb strings.Builder
	for _, sum := range it.Summary {
		sb.WriteString(sum.Text)
	}
	if isNull(it.Content) {
		return sb.String(), nil
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if err := decode(it.Content, &parts, path+".content"); err != nil {
		return "", err
	}
	for _, p := range parts {
		sb.WriteString(p.Text)
	}
	return sb.String(), nil
}

func parseRole(role, path string) (ir.Role, error) {
	switch role {
	case "", "user":
		return ir.RoleUser, nil
	case "assistant":
		return ir.RoleAssistant, nil
	case "system", "developer":
		return ir.RoleSystem, nil
	default:
		return "", fmt.Errorf("responses: field %s.role must be %q, %q, %q or %q (got %q)",
			path, "user", "assistant", "system", "developer", role)
	}
}

// parseContent accepts content as a string or an array of parts. Text parts
// (input_text / output_text / text) and refusals become ir.PartText and
// ir.PartRefusal; input_image becomes an image part. Other part kinds
// (input_file, input_audio, ...) cannot be expressed and are recorded in uns
// as content[type=<type>].
func parseContent(raw json.RawMessage, path string, uns *unsupported) ([]ir.Part, error) {
	if isNull(raw) {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "" {
			return nil, nil
		}
		return []ir.Part{{Type: ir.PartText, Text: s}}, nil
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, fmt.Errorf("responses: field %s must be a string or an array of parts", path)
	}
	out := make([]ir.Part, 0, len(parts))
	for i, rawPart := range parts {
		partPath := fmt.Sprintf("%s[%d]", path, i)
		var p struct {
			Type     string          `json:"type"`
			Text     string          `json:"text"`
			Refusal  string          `json:"refusal"`
			ImageURL json.RawMessage `json:"image_url"`
		}
		if err := decode(rawPart, &p, partPath); err != nil {
			return nil, err
		}
		switch p.Type {
		case "input_text", "output_text", "text":
			out = append(out, ir.Part{Type: ir.PartText, Text: p.Text})
		case "refusal":
			out = append(out, ir.Part{Type: ir.PartRefusal, Text: p.Refusal})
		case "input_image":
			u, err := parseImageURL(p.ImageURL, partPath)
			if err != nil {
				return nil, err
			}
			out = append(out, ir.Part{Type: ir.PartImage, ImageURL: u})
		default:
			uns.add("content[type=" + p.Type + "]")
		}
	}
	return out, nil
}

// parseImageURL accepts the Responses string form ("https://..." or a data:
// URL) and, defensively, the chat-style {"url": ...} object form.
func parseImageURL(raw json.RawMessage, path string) (string, error) {
	if isNull(raw) {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var obj struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", fmt.Errorf("responses: field %s.image_url must be a string", path)
	}
	return obj.URL, nil
}

// parseToolOutput accepts the string form used by every golden sample and the
// array-of-parts form the official API allows (the parts' texts are joined
// with newlines).
func parseToolOutput(raw json.RawMessage, path string) (string, error) {
	if isNull(raw) {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return "", fmt.Errorf("responses: field %s must be a string or an array of parts", path)
	}
	var texts []string
	for i, rawPart := range parts {
		var p struct {
			Text string `json:"text"`
		}
		if err := decode(rawPart, &p, fmt.Sprintf("%s[%d]", path, i)); err != nil {
			return "", err
		}
		if p.Text != "" {
			texts = append(texts, p.Text)
		}
	}
	return strings.Join(texts, "\n"), nil
}

// parseTools accepts the flat Responses function-tool format. A tool whose
// type is not "function" (web_search, mcp, ...) cannot be expressed: it is
// recorded in uns as tools[type=<type>] and skipped.
func parseTools(raw json.RawMessage, uns *unsupported) ([]ir.Tool, error) {
	var tools []json.RawMessage
	if err := decode(raw, &tools, "tools"); err != nil {
		return nil, err
	}
	out := make([]ir.Tool, 0, len(tools))
	for i, rawTool := range tools {
		path := fmt.Sprintf("tools[%d]", i)
		var t struct {
			Type        string          `json:"type"`
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
			Strict      *bool           `json:"strict"`
		}
		if err := decode(rawTool, &t, path); err != nil {
			return nil, err
		}
		if t.Type != "" && t.Type != "function" {
			uns.add("tools[type=" + t.Type + "]")
			continue
		}
		if t.Name == "" {
			return nil, fmt.Errorf("responses: field %s.name is required", path)
		}
		out = append(out, ir.Tool{
			Name: t.Name, Description: t.Description, ParametersJSON: t.Parameters, Strict: t.Strict,
		})
	}
	return out, nil
}

// parseToolChoice accepts "auto" | "none" | "required" or the named object
// form {"type":"function","name":...}.
func parseToolChoice(raw json.RawMessage) (*ir.ToolChoice, error) {
	if isNull(raw) {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch s {
		case "auto", "none", "required":
			return &ir.ToolChoice{Type: ir.ToolChoiceType(s)}, nil
		}
		return nil, errors.New(`responses: field tool_choice must be "auto", "none", "required" or {"type":"function","name":...}`)
	}
	var obj struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, errors.New("responses: field tool_choice must be a string or an object")
	}
	if obj.Type != "function" || obj.Name == "" {
		return nil, errors.New(`responses: field tool_choice must be "auto", "none", "required" or {"type":"function","name":...}`)
	}
	return &ir.ToolChoice{Type: ir.ToolChoiceNamed, Name: obj.Name}, nil
}

// parseTextFormat reads the flat Responses response format:
// {"format":{"type":"json_schema","name":...,"strict":...,"schema":...}} or
// {"format":{"type":"json_object"}}. The result is nil when the request asks
// for no format (no format member, or type "text") and also for a format
// type the IR cannot express, which is recorded in uns as
// text.format[type=<type>].
func parseTextFormat(raw json.RawMessage, uns *unsupported) (*ir.ResponseFormat, error) {
	var text struct {
		Format *struct {
			Type   string          `json:"type"`
			Name   string          `json:"name"`
			Strict *bool           `json:"strict"`
			Schema json.RawMessage `json:"schema"`
		} `json:"format"`
	}
	if err := decode(raw, &text, "text"); err != nil {
		return nil, err
	}
	f := text.Format
	if f == nil {
		return nil, nil
	}
	switch f.Type {
	case "text":
		return nil, nil
	case "json_object":
		return &ir.ResponseFormat{Type: f.Type}, nil
	case "json_schema":
		if f.Name == "" {
			return nil, errors.New("responses: field text.format.name is required for type json_schema")
		}
		if isNull(f.Schema) {
			return nil, errors.New("responses: field text.format.schema is required for type json_schema")
		}
		return &ir.ResponseFormat{Type: f.Type, Name: f.Name, Strict: f.Strict, Schema: f.Schema}, nil
	case "":
		return nil, fmt.Errorf("responses: field text.format.type must be %q, %q or %q",
			"text", "json_object", "json_schema")
	default:
		uns.add("text.format[type=" + f.Type + "]")
		return nil, nil
	}
}
