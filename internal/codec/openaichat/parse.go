package openaichat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"

	"kleinia.io/llmgw/internal/ir"
)

// clientMessage is the wire shape of one incoming message. Content stays raw
// because it is either a string or an array of typed parts.
type clientMessage struct {
	Role             string            `json:"role"`
	Content          json.RawMessage   `json:"content"`
	ReasoningContent string            `json:"reasoning_content"`
	Reasoning        string            `json:"reasoning"`
	Refusal          string            `json:"refusal"`
	ToolCallID       string            `json:"tool_call_id"`
	ToolCalls        []json.RawMessage `json:"tool_calls"`
	FunctionCall     json.RawMessage   `json:"function_call"`
	Audio            json.RawMessage   `json:"audio"`
}

// clientToolRef is one entry of a message's tool_calls: a function call made
// earlier in the conversation.
type clientToolRef struct {
	ID       string                `json:"id"`
	Function clientToolRefFunction `json:"function"`
}

type clientToolRefFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// clientToolFunction is the "function" member of a tools[] entry.
type clientToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      *bool           `json:"strict"`
}

// requestParser holds the state of one ParseClientRequest run: the IR being
// built plus the members whose effect depends on a later member.
type requestParser struct {
	req              ir.Request
	maxCompletion    int64 // value of max_completion_tokens
	hasMaxCompletion bool
	hasMaxTokens     bool
}

// ParseClientRequest decodes an OpenAI Chat Completions request body into IR.
//
// JSON null means "unset" for every optional field. Top-level fields that
// carry nothing translatable (user, metadata, service_tier, store, logit_bias,
// presence_penalty, frequency_penalty, prediction, parallel_tool_calls, ...)
// are ignored. Request features the IR cannot express are recorded in
// req.Unsupported and skipped rather than rejected, so a same-protocol
// forward can still carry them in the original body while
// CheckCrossProtocol refuses to translate them. A malformed body or a field
// of the wrong type is an error whose message names the field. Members are
// read in document order, so the first mistake in the body is reported.
func ParseClientRequest(body []byte) (ir.Request, error) {
	members, err := parseObjectMembers(body)
	if err != nil {
		return ir.Request{}, err
	}
	var p requestParser
	for _, m := range members {
		if isNull(m.Value) {
			continue
		}
		if err := p.field(m.Key, m.Value); err != nil {
			return ir.Request{}, err
		}
	}
	p.finish()
	return p.req, nil
}

// field reads one known top-level member into the IR. Unknown keys are
// ignored.
func (p *requestParser) field(key string, raw json.RawMessage) error {
	req := &p.req
	switch key {
	case "model":
		return decodeJSON(key, raw, &req.Model)
	case "messages":
		return p.messages(raw)
	case "tools":
		return p.tools(raw)
	case "tool_choice":
		var err error
		req.ToolChoice, err = parseClientToolChoice(key, raw)
		return err
	case "response_format":
		var err error
		req.ResponseFormat, err = p.responseFormat(key, raw)
		return err
	case "stream":
		return decodeJSON(key, raw, &req.Stream)
	case "stream_options":
		var opts struct {
			IncludeUsage bool `json:"include_usage"`
		}
		if err := decodeJSON(key, raw, &opts); err != nil {
			return err
		}
		req.IncludeUsage = opts.IncludeUsage
		return nil
	case "temperature":
		var err error
		req.Sampling.Temperature, err = decodeFloat(key, raw)
		return err
	case "top_p":
		var err error
		req.Sampling.TopP, err = decodeFloat(key, raw)
		return err
	case "max_tokens":
		p.hasMaxTokens = true
		return decodeJSON(key, raw, &req.Sampling.MaxTokens)
	case "max_completion_tokens":
		// Applied by finish unless a max_tokens member exists.
		if err := decodeJSON(key, raw, &p.maxCompletion); err != nil {
			return err
		}
		p.hasMaxCompletion = true
		return nil
	case "stop":
		var err error
		req.Sampling.Stop, err = decodeStop(key, raw)
		return err
	case "seed":
		var err error
		req.Sampling.Seed, err = decodeInt(key, raw)
		return err
	case "top_k":
		// Non-standard for OpenAI but IR understands it; new-api upstreams
		// accept it, so keep it first-class.
		var err error
		req.Sampling.TopK, err = decodeInt(key, raw)
		return err
	case "reasoning_effort":
		return decodeJSON(key, raw, &req.Sampling.ReasoningEffort)
	case "n":
		var n int
		if err := decodeJSON(key, raw, &n); err != nil {
			return err
		}
		req.N = n
		if n > 1 {
			p.mark("n > 1")
		}
		return nil
	case "logprobs":
		if err := decodeJSON(key, raw, &req.Logprobs); err != nil {
			return err
		}
		if req.Logprobs {
			p.mark("logprobs")
		}
		return nil
	case "functions", "function_call":
		p.mark("functions")
	case "audio":
		p.mark("audio")
	case "modalities":
		return p.modalities(key, raw)
	case "web_search_options":
		p.mark(key)
	}
	return nil
}

// finish applies what depends on the whole document: the output budget is
// max_completion_tokens only when the client sent no non-null max_tokens.
func (p *requestParser) finish() {
	if !p.hasMaxTokens && p.hasMaxCompletion {
		p.req.Sampling.MaxTokens = p.maxCompletion
	}
}

// mark records a request feature the IR cannot express. The descriptor is
// listed once no matter how many items carry it.
func (p *requestParser) mark(feature string) {
	if slices.Contains(p.req.Unsupported, feature) {
		return
	}
	p.req.Unsupported = append(p.req.Unsupported, feature)
}

// modalities reads modalities: anything but plain text output (audio, ...)
// has no IR spelling.
func (p *requestParser) modalities(key string, raw json.RawMessage) error {
	elems, err := splitArray(key, raw)
	if err != nil {
		return err
	}
	for i, el := range elems {
		var m string
		if err := decodeJSON(elemField(key, i), el, &m); err != nil {
			return err
		}
		if m != "text" {
			p.mark("audio")
		}
	}
	return nil
}

// responseFormat reads response_format. "text" is the default output format
// and leaves nothing to request; "json_object" and "json_schema" are carried
// in full so Structured Outputs survive translation. Any other type names an
// output format the IR cannot express: it is recorded as unsupported and
// nothing is requested.
func (p *requestParser) responseFormat(key string, raw json.RawMessage) (*ir.ResponseFormat, error) {
	var rf struct {
		Type   string `json:"type"`
		Schema *struct {
			Name   string          `json:"name"`
			Strict *bool           `json:"strict"`
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if err := decodeJSON(key, raw, &rf); err != nil {
		return nil, err
	}
	switch rf.Type {
	case "text":
		return nil, nil
	case "json_object":
		return &ir.ResponseFormat{Type: "json_object"}, nil
	case "json_schema":
		if rf.Schema == nil {
			return nil, fmt.Errorf("%s.json_schema: must be an object", key)
		}
		return &ir.ResponseFormat{
			Type:   "json_schema",
			Name:   rf.Schema.Name,
			Strict: rf.Schema.Strict,
			Schema: rf.Schema.Schema,
		}, nil
	}
	if rf.Type == "" {
		return nil, fmt.Errorf("%s.type: is required", key)
	}
	p.mark("response_format[type=" + rf.Type + "]")
	return nil, nil
}

func decodeFloat(field string, raw json.RawMessage) (*float64, error) {
	var f float64
	if err := decodeJSON(field, raw, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

func decodeInt(field string, raw json.RawMessage) (*int64, error) {
	var n int64
	if err := decodeJSON(field, raw, &n); err != nil {
		return nil, err
	}
	return &n, nil
}

// decodeStop accepts the wire's "string or array of strings" union.
func decodeStop(field string, raw json.RawMessage) ([]string, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return []string{s}, nil
	}
	elems, err := splitArray(field, raw)
	if err != nil {
		return nil, fmt.Errorf("%s: must be a string or an array of strings", field)
	}
	out := make([]string, 0, len(elems))
	for i, el := range elems {
		var s string
		if err := decodeJSON(elemField(field, i), el, &s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func (p *requestParser) messages(raw json.RawMessage) error {
	elems, err := splitArray("messages", raw)
	if err != nil {
		return err
	}
	for i, el := range elems {
		field := elemField("messages", i)
		var m clientMessage
		if err := decodeJSON(field, el, &m); err != nil {
			return err
		}
		msg, err := p.message(field, m)
		if err != nil {
			return err
		}
		p.req.Messages = append(p.req.Messages, msg)
	}
	return nil
}

func (p *requestParser) message(field string, m clientMessage) (ir.Message, error) {
	role := roleFromWire(m.Role)
	msg := ir.Message{Role: role}
	if !isNull(m.FunctionCall) {
		p.mark("functions")
	}
	if !isNull(m.Audio) {
		p.mark("audio")
	}
	if role == ir.RoleTool {
		out, err := p.toolOutput(field+".content", m.Content)
		if err != nil {
			return msg, err
		}
		if m.ToolCallID != "" || out != "" {
			msg.Content = []ir.Part{{Type: ir.PartToolResult, ToolCallID: m.ToolCallID, ToolOutput: out}}
		}
		return msg, nil
	}
	// thinking and refusal first: both precede visible content in practice.
	// reasoning is another spelling of reasoning_content, found on
	// OpenAI-compatible reasoning models.
	if thinking := m.ReasoningContent + m.Reasoning; thinking != "" {
		msg.Content = append(msg.Content, ir.Part{Type: ir.PartThinking, Text: thinking})
	}
	if m.Refusal != "" {
		msg.Content = append(msg.Content, ir.Part{Type: ir.PartRefusal, Text: m.Refusal})
	}
	parts, err := p.contentParts(field+".content", m.Content)
	if err != nil {
		return msg, err
	}
	msg.Content = append(msg.Content, parts...)
	for j, el := range m.ToolCalls {
		var tc clientToolRef
		if err := decodeJSON(elemField(field+".tool_calls", j), el, &tc); err != nil {
			return msg, err
		}
		msg.Content = append(msg.Content, ir.Part{
			Type:         ir.PartToolUse,
			ToolCallID:   tc.ID,
			ToolName:     tc.Function.Name,
			ToolArgsJSON: tc.Function.Arguments, // raw JSON string, kept verbatim
		})
	}
	return msg, nil
}

func roleFromWire(s string) ir.Role {
	switch s {
	case "developer", "system":
		return ir.RoleSystem
	case "user":
		return ir.RoleUser
	case "assistant":
		return ir.RoleAssistant
	case "tool", "function":
		return ir.RoleTool
	default:
		return ir.Role(s)
	}
}

// contentParts converts string-or-array content into IR parts. Parts the IR
// cannot express (input_audio, file, ...) are recorded as unsupported and
// skipped.
func (p *requestParser) contentParts(field string, raw json.RawMessage) ([]ir.Part, error) {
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
	elems, err := splitArray(field, raw)
	if err != nil {
		return nil, fmt.Errorf("%s: must be a string or an array of content parts", field)
	}
	var out []ir.Part
	for i, el := range elems {
		partField := elemField(field, i)
		var part struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ImageURL *struct {
				URL string `json:"url"`
			} `json:"image_url"`
		}
		if err := decodeJSON(partField, el, &part); err != nil {
			return nil, err
		}
		switch part.Type {
		case "text", "input_text":
			if part.Text != "" {
				out = append(out, ir.Part{Type: ir.PartText, Text: part.Text})
			}
		case "image_url":
			if part.ImageURL == nil {
				return nil, fmt.Errorf("%s.image_url: must be an object", partField)
			}
			out = append(out, ir.Part{Type: ir.PartImage, ImageURL: part.ImageURL.URL})
		default:
			p.mark("content[type=" + part.Type + "]")
		}
	}
	return out, nil
}

// toolOutput flattens a tool message's string-or-array content to plain text
// for PartToolResult.ToolOutput.
func (p *requestParser) toolOutput(field string, raw json.RawMessage) (string, error) {
	parts, err := p.contentParts(field, raw)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	for _, part := range parts {
		if part.Type == ir.PartText {
			out.WriteString(part.Text)
		}
	}
	return out.String(), nil
}

func (p *requestParser) tools(raw json.RawMessage) error {
	elems, err := splitArray("tools", raw)
	if err != nil {
		return err
	}
	for i, el := range elems {
		field := elemField("tools", i)
		var t struct {
			Type     string              `json:"type"`
			Function *clientToolFunction `json:"function"`
		}
		if err := decodeJSON(field, el, &t); err != nil {
			return err
		}
		if t.Type != "" && t.Type != "function" {
			// Built-in and custom tool types (web_search, file_search, mcp,
			// ...) have no IR spelling.
			p.mark("tools[type=" + t.Type + "]")
			continue
		}
		if t.Function == nil {
			return fmt.Errorf("%s.function: must be an object", field)
		}
		p.req.Tools = append(p.req.Tools, ir.Tool{
			Name:           t.Function.Name,
			Description:    t.Function.Description,
			ParametersJSON: t.Function.Parameters,
			Strict:         t.Function.Strict,
		})
	}
	return nil
}

func parseClientToolChoice(field string, raw json.RawMessage) (*ir.ToolChoice, error) {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch ir.ToolChoiceType(s) {
		case ir.ToolChoiceAuto, ir.ToolChoiceNone, ir.ToolChoiceRequired:
			return &ir.ToolChoice{Type: ir.ToolChoiceType(s)}, nil
		}
		return nil, fmt.Errorf("%s: must be \"auto\", \"none\", \"required\" or an object naming a function", field)
	}
	var obj struct {
		Type     string `json:"type"`
		Function *struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if !isObject(raw) {
		return nil, fmt.Errorf("%s: must be a string or an object", field)
	}
	if err := decodeJSON(field, raw, &obj); err != nil {
		return nil, err
	}
	switch ir.ToolChoiceType(obj.Type) {
	case ir.ToolChoiceAuto, ir.ToolChoiceNone, ir.ToolChoiceRequired:
		return &ir.ToolChoice{Type: ir.ToolChoiceType(obj.Type)}, nil
	case ir.ToolChoiceNamed, "function":
		name := ""
		if obj.Function != nil {
			name = obj.Function.Name
		}
		return &ir.ToolChoice{Type: ir.ToolChoiceNamed, Name: name}, nil
	}
	return nil, fmt.Errorf("%s.type: unsupported value %q", field, obj.Type)
}

// ---- JSON decoding helpers ----

// jsonMember is one "key": value pair of a JSON object, in document order.
type jsonMember struct {
	Key   string
	Value json.RawMessage
}

// parseObjectMembers validates that body is a single JSON object and returns
// its members in document order. The error text is shown to the client
// as-is: it names the problem without exposing Go types.
func parseObjectMembers(body []byte) ([]jsonMember, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return nil, malformedBody(err)
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("request body: must be a JSON object")
	}
	var members []jsonMember
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, malformedBody(err)
		}
		key, ok := tok.(string) // inside an object a token after More is a key
		if !ok {
			return nil, malformedBody(fmt.Errorf("expected an object key, got %v", tok))
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, malformedBody(err)
		}
		members = append(members, jsonMember{Key: key, Value: value})
	}
	if _, err := dec.Token(); err != nil { // the closing brace
		return nil, malformedBody(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) { // anything after the object is garbage
		return nil, malformedBody(err)
	}
	return members, nil
}

// malformedBody wraps a JSON syntax error of a request body.
func malformedBody(err error) error {
	switch {
	case err == nil:
		return errors.New("request body: malformed JSON")
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return errors.New("request body: malformed JSON: unexpected end of body")
	}
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return fmt.Errorf("request body: malformed JSON at byte %d: %w", se.Offset, err)
	}
	return fmt.Errorf("request body: malformed JSON: %w", err)
}

// isNull reports whether a raw JSON value is absent or null.
func isNull(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null"
}

// isObject reports whether a raw JSON value is an object.
func isObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

// splitArray returns the undecoded elements of a JSON array so that each one
// can be decoded under an indexed field name ("messages[2]").
func splitArray(field string, raw json.RawMessage) ([]json.RawMessage, error) {
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil, fmt.Errorf("%s: must be an array", field)
	}
	return elems, nil
}

// elemField names the i-th element of a JSON array field.
func elemField(field string, i int) string {
	return fmt.Sprintf("%s[%d]", field, i)
}

// decodeJSON unmarshals raw into dst. A JSON type mismatch is reported as a
// message for the client: it names the value being decoded (field, plus the
// nested path when the mismatch is deeper) and the shape the value must have
// — "temperature: must be a number" — rather than the Go type that could not
// be filled.
func decodeJSON(field string, raw json.RawMessage, dst any) error {
	err := json.Unmarshal(raw, dst)
	var te *json.UnmarshalTypeError
	if !errors.As(err, &te) {
		return err
	}
	return fmt.Errorf("%s: must be %s", joinField(field, te.Field), expectedShape(te))
}

// joinField prefixes the path encoding/json reports for a nested mismatch
// (relative to the decoded value) with the field that value was read from.
func joinField(field, nested string) string {
	if nested == "" {
		return field
	}
	return field + "." + nested
}

// expectedShape names the JSON shape a mismatched value must have, derived
// from the destination encoding/json refused to fill.
func expectedShape(te *json.UnmarshalTypeError) string {
	t := te.Type
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "a boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return "an integer"
	case reflect.Float32, reflect.Float64:
		if strings.HasPrefix(te.Value, "number ") {
			return "a finite number" // the literal was a number but overflows
		}
		return "a number"
	case reflect.Slice, reflect.Array:
		return "an array"
	case reflect.Struct, reflect.Map:
		return "an object"
	}
	return "a value of a different type"
}
