package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"kleinia.io/llmgw/internal/codec/anthropic"
	"kleinia.io/llmgw/internal/codec/openaichat"
	"kleinia.io/llmgw/internal/codec/openairesponses"
	"kleinia.io/llmgw/internal/ir"
)

// These tests run the real codecs end to end against in-process upstreams
// that speak each protocol's wire format. Every upstream answers with the
// same content, so one expectation covers all nine client-format ×
// upstream-type pairings:
//
//	text variant   reasoning "Let me think", text "Hello from the model",
//	               12 input / 4 output tokens
//	tool variant   one get_time({"location":"Paris"}) call, 12 / 6 tokens
//
// Client output is decoded with the package that encodes it (each codec
// parses the format it serves), so every client encoder is checked against
// its own upstream parser.

var clientFormats = []string{"chat", "responses", "anthropic"}
var upstreamTypes = []string{"openai", "openai-responses", "anthropic"}

const (
	thinkText = "Let me think"
	answer    = "Hello from the model"
	toolArgs  = `{"location":"Paris"}`
	upModel   = "m1-up"
	upKey     = "up-secret"
)

const toolSchema = `{"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}`

// toolArgsJSON is toolArgs spelled the way it appears inside a JSON string
// (the "arguments" member of a chat tool call and of a function_call item).
const toolArgsJSON = `{\"location\":\"Paris\"}`

var clientPath = map[string]string{
	"chat": "/v1/chat/completions", "responses": "/v1/responses", "anthropic": "/v1/messages",
}

// formatToType is the upstream type that speaks a client format natively.
var formatToType = map[string]string{
	"chat": "openai", "responses": "openai-responses", "anthropic": "anthropic",
}

// ---- canned upstream replies ---------------------------------------------

// cannedVariant is one upstream reply in both modes: the non-streaming body
// and the SSE blocks of the stream, in order. usageChunk is a trailing
// data-only payload the stub appends when the request asked for usage
// (stream_options.include_usage).
type cannedVariant struct {
	body       string
	stream     []string
	usageChunk string
}

type cannedReplies struct{ text, tool cannedVariant }

func event(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }

func dataOnly(payloads ...string) []string {
	out := make([]string, len(payloads))
	for i, p := range payloads {
		out[i] = "data: " + p + "\n\n"
	}
	return out
}

const chunkHead = `{"id":"chatcmpl-1","object":"chat.completion.chunk","created":1700000000,"model":"` + upModel + `"`

// chunk is a chat-completion stream chunk with the given delta and
// finish_reason ("" = null).
func chunk(delta, finish string) string {
	if finish == "" {
		finish = "null"
	} else {
		finish = `"` + finish + `"`
	}
	return chunkHead + `,"choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finish + `}]}`
}

func chatUsageChunk(in, out int) string {
	return fmt.Sprintf(`%s,"choices":[],"usage":{"prompt_tokens":%d,"completion_tokens":%d,"total_tokens":%d}}`,
		chunkHead, in, out, in+out)
}

var chatReplies = cannedReplies{
	text: cannedVariant{
		body: `{"id":"chatcmpl-1","object":"chat.completion","created":1700000000,"model":"` + upModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"` + answer + `","reasoning_content":"` + thinkText + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16}}`,
		stream: dataOnly(
			chunk(`{"role":"assistant","reasoning_content":"`+thinkText+`"}`, ""),
			chunk(`{"content":"`+answer+`"}`, ""),
			chunk(`{}`, "stop"),
		),
		usageChunk: chatUsageChunk(12, 4),
	},
	tool: cannedVariant{
		body: `{"id":"chatcmpl-1","object":"chat.completion","created":1700000000,"model":"` + upModel + `","choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_time","arguments":"` + toolArgsJSON + `"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":12,"completion_tokens":6,"total_tokens":18}}`,
		stream: dataOnly(
			chunk(`{"role":"assistant"}`, ""),
			chunk(`{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_time","arguments":""}}]}`, ""),
			chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"{\"location\":"}}]}`, ""),
			chunk(`{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]}`, ""),
			chunk(`{}`, "tool_calls"),
		),
		usageChunk: chatUsageChunk(12, 6),
	},
}

const respCompletedHead = `{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"` + upModel + `"`

var respReplies = cannedReplies{
	text: cannedVariant{
		body: `{"id":"resp_1","object":"response","created_at":1700000000,"status":"completed","model":"` + upModel + `","output":[{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"` + thinkText + `"}]},{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"` + answer + `","annotations":[]}]}],"usage":{"input_tokens":12,"output_tokens":4,"total_tokens":16}}`,
		stream: []string{
			event("response.created", `{"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"`+upModel+`"}}`),
			event("response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[]}}`),
			event("response.reasoning_summary_part.added", `{"type":"response.reasoning_summary_part.added","item_id":"rs_1","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":""}}`),
			event("response.reasoning_summary_text.delta", `{"type":"response.reasoning_summary_text.delta","item_id":"rs_1","output_index":0,"summary_index":0,"delta":"`+thinkText+`"}`),
			event("response.reasoning_summary_text.done", `{"type":"response.reasoning_summary_text.done","item_id":"rs_1","output_index":0,"summary_index":0,"text":"`+thinkText+`"}`),
			event("response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"`+thinkText+`"}]}}`),
			event("response.output_item.added", `{"type":"response.output_item.added","output_index":1,"item":{"type":"message","id":"msg_1","status":"in_progress","role":"assistant","content":[]}}`),
			event("response.content_part.added", `{"type":"response.content_part.added","item_id":"msg_1","output_index":1,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}`),
			event("response.output_text.delta", `{"type":"response.output_text.delta","item_id":"msg_1","output_index":1,"content_index":0,"delta":"`+answer+`"}`),
			event("response.output_text.done", `{"type":"response.output_text.done","item_id":"msg_1","output_index":1,"content_index":0,"text":"`+answer+`"}`),
			event("response.content_part.done", `{"type":"response.content_part.done","item_id":"msg_1","output_index":1,"content_index":0,"part":{"type":"output_text","text":"`+answer+`","annotations":[]}}`),
			event("response.output_item.done", `{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"`+answer+`","annotations":[]}]}}`),
			event("response.completed", respCompletedHead+`,"output":[{"type":"message","id":"msg_1","status":"completed","role":"assistant","content":[{"type":"output_text","text":"`+answer+`","annotations":[]}]}],"usage":{"input_tokens":12,"output_tokens":4,"total_tokens":16}}}`),
		},
	},
	tool: cannedVariant{
		body: `{"id":"resp_1","object":"response","created_at":1700000000,"status":"completed","model":"` + upModel + `","output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_time","arguments":"` + toolArgsJSON + `","status":"completed"}],"usage":{"input_tokens":12,"output_tokens":6,"total_tokens":18}}`,
		stream: []string{
			event("response.created", `{"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"`+upModel+`"}}`),
			event("response.output_item.added", `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_time","arguments":"","status":"in_progress"}}`),
			event("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"{\"location\":"}`),
			event("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","item_id":"fc_1","output_index":0,"delta":"\"Paris\"}"}`),
			event("response.function_call_arguments.done", `{"type":"response.function_call_arguments.done","item_id":"fc_1","output_index":0,"arguments":"`+toolArgsJSON+`"}`),
			event("response.output_item.done", `{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_time","arguments":"`+toolArgsJSON+`","status":"completed"}}`),
			event("response.completed", respCompletedHead+`,"output":[{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_time","arguments":"`+toolArgsJSON+`","status":"completed"}],"usage":{"input_tokens":12,"output_tokens":6,"total_tokens":18}}}`),
		},
	},
}

const messageHead = `"id":"msg_1","type":"message","role":"assistant","model":"` + upModel + `"`

func messageStart() string {
	return event("message_start", `{"type":"message_start","message":{`+messageHead+`,"content":[],"usage":{"input_tokens":12,"output_tokens":1}}}`)
}

var anthReplies = cannedReplies{
	text: cannedVariant{
		body: `{"id":"msg_1","type":"message","role":"assistant","model":"` + upModel + `","content":[{"type":"thinking","thinking":"` + thinkText + `","signature":"sig-1"},{"type":"text","text":"` + answer + `"}],"stop_reason":"end_turn","usage":{"input_tokens":12,"output_tokens":4}}`,
		stream: []string{
			messageStart(),
			event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`),
			event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"`+thinkText+`"}}`),
			event("content_block_stop", `{"type":"content_block_stop","index":0}`),
			event("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`),
			event("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"`+answer+`"}}`),
			event("content_block_stop", `{"type":"content_block_stop","index":1}`),
			event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`),
			event("message_stop", `{"type":"message_stop"}`),
		},
	},
	tool: cannedVariant{
		body: `{"id":"msg_1","type":"message","role":"assistant","model":"` + upModel + `","content":[{"type":"tool_use","id":"toolu_1","name":"get_time","input":` + toolArgs + `}],"stop_reason":"tool_use","usage":{"input_tokens":12,"output_tokens":6}}`,
		stream: []string{
			messageStart(),
			event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_time","input":{}}}`),
			event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"location\":"}}`),
			event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"\"Paris\"}"}}`),
			event("content_block_stop", `{"type":"content_block_stop","index":0}`),
			event("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":6}}`),
			event("message_stop", `{"type":"message_stop"}`),
		},
	},
}

// repliesByPath keys the canned replies by the request path of the protocol
// (without the optional /v1 of the base URL).
var repliesByPath = map[string]cannedReplies{
	"/chat/completions": chatReplies, "/responses": respReplies, "/messages": anthReplies,
}

// ---- the stub upstream ----------------------------------------------------

// recordingWriter keeps a copy of everything the stub writes, so a forwarded
// (same-protocol) reply can be compared byte for byte with what the client
// received.
type recordingWriter struct {
	http.ResponseWriter
	buf bytes.Buffer
}

func (rw *recordingWriter) Write(b []byte) (int, error) {
	rw.buf.Write(b)
	return rw.ResponseWriter.Write(b)
}

func (rw *recordingWriter) Flush() {
	if f, ok := rw.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// upstreamCall is what the stub saw in the last request.
type upstreamCall struct {
	Model         string            `json:"model"`
	Stream        bool              `json:"stream"`
	Tools         []json.RawMessage `json:"tools"`
	StreamOptions json.RawMessage   `json:"stream_options"`
	auth          string            // Authorization header
	key           string            // x-api-key header
	version       string            // anthropic-version header
	sent          string            // bytes of the reply
	raw           string            // bytes of the request body
}

// script replaces the reply of every call; returning false falls back to the
// canned reply.
type script func(w http.ResponseWriter, r *http.Request) bool

// cannedUpstream answers in the wire format of the path it is called on and
// remembers the last request and reply.
type cannedUpstream struct {
	mu      sync.Mutex
	last    upstreamCall
	handler http.Handler
}

func newCannedUpstream(s script) *cannedUpstream {
	c := &cannedUpstream{}
	mux := http.NewServeMux()
	serve := func(w http.ResponseWriter, r *http.Request) {
		rw := &recordingWriter{ResponseWriter: w}
		c.mu.Lock()
		c.last.auth = r.Header.Get("Authorization")
		c.last.key = r.Header.Get("x-api-key")
		c.last.version = r.Header.Get("anthropic-version")
		c.mu.Unlock()
		if s == nil || !s(rw, r) {
			c.canned(rw, r)
		}
		c.mu.Lock()
		c.last.sent = rw.buf.String()
		c.mu.Unlock()
	}
	for _, prefix := range []string{"/v1", ""} {
		mux.HandleFunc("POST "+prefix+"/chat/completions", serve)
		mux.HandleFunc("POST "+prefix+"/responses", serve)
		mux.HandleFunc("POST "+prefix+"/messages", serve)
	}
	c.handler = mux
	return c
}

func (c *cannedUpstream) canned(w *recordingWriter, r *http.Request) {
	c.mu.Lock()
	call := c.last
	c.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	call.raw = string(body)
	if err := json.Unmarshal(body, &call); err != nil {
		http.Error(w, "stub: request is not JSON", http.StatusBadRequest)
	}
	c.mu.Lock()
	c.last = call
	c.mu.Unlock()

	replies := repliesByPath[stripVersion(r.URL.Path)]
	variant := replies.text
	if len(call.Tools) > 0 {
		variant = replies.tool
	}
	if !call.Stream {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, variant.body)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	for _, block := range variant.stream {
		io.WriteString(w, block)
	}
	// The gateway asks an OpenAI-compatible upstream for usage itself; the
	// chunk arrives only when the request carries the switch.
	if variant.usageChunk != "" && strings.Contains(string(call.StreamOptions), `"include_usage":true`) {
		io.WriteString(w, "data: "+variant.usageChunk+"\n\n")
	}
	if stripVersion(r.URL.Path) == "/chat/completions" {
		io.WriteString(w, "data: [DONE]\n\n")
	}
}

// stripVersion removes an optional /v1 prefix, so the stub serves both a
// base URL with and one without it.
func stripVersion(path string) string {
	if strings.HasPrefix(path, "/v1/") {
		return path[3:]
	}
	return path
}

func (c *cannedUpstream) call() upstreamCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// ---- rig and decoding -----------------------------------------------------

// wireRig wires one source of typ in front of the stub and installs the real
// codecs for every client format.
func wireRig(t *testing.T, typ string, s script) (*testRig, *cannedUpstream) {
	t.Helper()
	up := newCannedUpstream(s)
	clients, upstreams := WireDefault()
	rig := newRigOpt(t, rigOpt{clients: clients}, upstreams,
		[]rigSource{{Name: "up", Type: typ, Enabled: true, APIKey: upKey}}, up.handler.ServeHTTP)
	return rig, up
}

// clientRequest is a valid request in the client format: a user turn, with a
// get_time tool definition when tools is set.
func clientRequest(format string, stream, tools bool) string {
	var b strings.Builder
	switch format {
	case "chat":
		b.WriteString(`{"model":"m1","messages":[{"role":"user","content":"What time is it in Paris?"}]`)
		if tools {
			fmt.Fprintf(&b, `,"tools":[{"type":"function","function":{"name":"get_time","description":"Current local time","parameters":%s}}]`, toolSchema)
		}
	case "responses":
		b.WriteString(`{"model":"m1","input":"What time is it in Paris?"`)
		if tools {
			fmt.Fprintf(&b, `,"tools":[{"type":"function","name":"get_time","description":"Current local time","parameters":%s}]`, toolSchema)
		}
	case "anthropic":
		b.WriteString(`{"model":"m1","max_tokens":1024,"messages":[{"role":"user","content":"What time is it in Paris?"}]`)
		if tools {
			fmt.Fprintf(&b, `,"tools":[{"name":"get_time","description":"Current local time","input_schema":%s}]`, toolSchema)
		}
	}
	if stream {
		b.WriteString(`,"stream":true`)
	}
	b.WriteString("}")
	return b.String()
}

type wireTool struct{ id, name, args string }

// seen is the content of a client reply, read back through the codec of the
// client's format.
type seen struct {
	text     string
	thinking string
	tools    []wireTool
	finish   ir.Finish
	usage    ir.Usage
	errMsg   string
	// ended reports whether the stream carried its terminal marker.
	ended bool
}

func nonStreamParser(format string) func([]byte) (ir.Response, error) {
	switch format {
	case "chat":
		return openaichat.ParseUpstreamBody
	case "responses":
		return openairesponses.ParseUpstreamBody
	default:
		return anthropic.ParseUpstreamBody
	}
}

func streamParser(format string) StreamParser {
	switch format {
	case "chat":
		return openaichat.NewUpstreamStreamParser()
	case "responses":
		return openairesponses.NewUpstreamStreamParser()
	default:
		return anthropic.NewUpstreamStreamParser()
	}
}

func readNonStream(t *testing.T, format string, body []byte) seen {
	t.Helper()
	res, err := nonStreamParser(format)(body)
	if err != nil {
		t.Fatalf("%s client received a body its own codec cannot parse: %v\n%s", format, err, body)
	}
	s := seen{finish: res.FinishReason, usage: res.Usage}
	for _, p := range res.Content {
		switch p.Type {
		case ir.PartText:
			s.text += p.Text
		case ir.PartThinking:
			s.thinking += p.Text
		case ir.PartToolUse:
			s.tools = append(s.tools, wireTool{id: p.ToolCallID, name: p.ToolName, args: p.ToolArgsJSON})
		}
	}
	return s
}

func readStream(t *testing.T, format string, body []byte) seen {
	t.Helper()
	p := streamParser(format)
	fr := newSSEFramer(strings.NewReader(string(body)))
	var s seen
	for {
		name, data, raw, err := fr.next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("%s client stream is not an event stream: %v\n%s", format, err, body)
		}
		if len(raw) == 0 {
			break
		}
		evs, err := p.Event(name, data)
		if err != nil {
			t.Fatalf("%s client stream carries a malformed event: %v\n%s", format, err, body)
		}
		for _, ev := range evs {
			switch ev.Kind {
			case ir.EvTextDelta:
				s.text += ev.Text
			case ir.EvThinkingDelta:
				s.thinking += ev.Text
			case ir.EvToolStart:
				s.tools = append(s.tools, wireTool{id: ev.ToolID, name: ev.ToolName})
			case ir.EvToolDelta:
				for i := range s.tools {
					if s.tools[i].id == ev.ToolID {
						s.tools[i].args += ev.Text
					}
				}
			case ir.EvFinish:
				s.finish = ev.Finish
			case ir.EvUsage:
				s.usage = ev.Usage
			case ir.EvError:
				s.errMsg = ev.ErrMsg
			}
		}
	}
	s.ended = p.Finished()
	return s
}

func sameJSON(t *testing.T, got, want string) bool {
	t.Helper()
	var g, w any
	if json.Unmarshal([]byte(got), &g) != nil || json.Unmarshal([]byte(want), &w) != nil {
		return false
	}
	return fmt.Sprint(g) == fmt.Sprint(w)
}

// expect checks a reply against the canned content of its variant.
// usageOptional is for a forwarded OpenAI-compatible stream whose client did
// not ask for usage: the chunk is withheld from it and only metered.
func expect(t *testing.T, format string, s seen, tools, usageOptional bool) {
	t.Helper()
	if s.errMsg != "" {
		t.Fatalf("%s reply ended with an error: %q", format, s.errMsg)
	}
	if tools {
		if len(s.tools) != 1 || s.tools[0].name != "get_time" || !sameJSON(t, s.tools[0].args, toolArgs) {
			t.Fatalf("%s tool call corrupted: %+v", format, s.tools)
		}
		if s.finish != ir.FinishToolCalls || (!usageOptional && s.usage != (ir.Usage{InputTokens: 12, OutputTokens: 6})) {
			t.Fatalf("%s tool reply finish/usage = %q %+v, want tool_calls 12/6", format, s.finish, s.usage)
		}
		return
	}
	if s.text != answer || s.thinking != thinkText || len(s.tools) != 0 {
		t.Fatalf("%s text corrupted: text %q thinking %q tools %+v", format, s.text, s.thinking, s.tools)
	}
	if s.finish != ir.FinishStop || (!usageOptional && s.usage != (ir.Usage{InputTokens: 12, OutputTokens: 4})) {
		t.Fatalf("%s reply finish/usage = %q %+v, want stop 12/4", format, s.finish, s.usage)
	}
}

// checkUpstreamCall verifies what the gateway sent upstream: the alias is
// resolved to the upstream model, the stream flag and the tool definitions
// survived, and the source's key travels in the protocol's own header.
func checkUpstreamCall(t *testing.T, typ string, call upstreamCall, stream, tools bool) {
	t.Helper()
	if call.Model != upModel {
		t.Fatalf("upstream saw model %q, want %q", call.Model, upModel)
	}
	if call.Stream != stream {
		t.Fatalf("upstream saw stream=%v, want %v", call.Stream, stream)
	}
	if got := len(call.Tools) > 0; got != tools {
		t.Fatalf("upstream saw tools=%v, want %v", got, tools)
	}
	if tools && !strings.Contains(string(call.Tools[0]), "get_time") {
		t.Fatalf("tool definition corrupted: %s", call.Tools[0])
	}
	if typ == "anthropic" {
		if call.key != upKey || call.version == "" {
			t.Fatalf("anthropic upstream must get x-api-key and anthropic-version, got key %q version %q", call.key, call.version)
		}
		return
	}
	if call.auth != "Bearer "+upKey {
		t.Fatalf("%s upstream saw Authorization %q", typ, call.auth)
	}
}

func checkLedger(t *testing.T, rig *testRig, in, out int64) {
	t.Helper()
	if rows := lastRows(t, rig.st, 1); len(rows) != 1 || rows[0].In != in || rows[0].Out != out || rows[0].Status != 200 {
		t.Fatalf("ledger %+v, want one 200 row with %d/%d tokens", rows, in, out)
	}
}

func checkLedgerStatus(t *testing.T, rig *testRig, status int) {
	t.Helper()
	if rows := lastRows(t, rig.st, 1); len(rows) != 1 || rows[0].Status != status {
		t.Fatalf("ledger %+v, want one row with status %d", rows, status)
	}
}

func postWire(t *testing.T, rig *testRig, format, body string) (int, string) {
	t.Helper()
	resp := rig.post(clientPath[format], body, rig.key, nil)
	return resp.StatusCode, bodyOf(t, resp)
}

// ---- tests ----------------------------------------------------------------

func TestWireMatrixTranslatesEveryPairing(t *testing.T) {
	for _, format := range clientFormats {
		for _, typ := range upstreamTypes {
			t.Run(format+" to "+typ, func(t *testing.T) {
				for _, tc := range []struct {
					name  string
					tools bool
					in    int64
					out   int64
				}{{"text", false, 12, 4}, {"tool call", true, 12, 6}} {
					t.Run(tc.name, func(t *testing.T) {
						rig, up := wireRig(t, typ, nil)
						forward := sameProtocol(format, typ)

						status, body := postWire(t, rig, format, clientRequest(format, false, tc.tools))
						if status != 200 {
							t.Fatalf("non-stream: got %d: %s", status, body)
						}
						expect(t, format+" non-stream", readNonStream(t, format, []byte(body)), tc.tools, false)
						checkUpstreamCall(t, typ, up.call(), false, tc.tools)
						checkLedger(t, rig, tc.in, tc.out)
						// Same protocol: the client gets the upstream's body
						// as it was written.
						if forward && body != up.call().sent {
							t.Fatalf("forwarded body altered:\n got %s\nwant %s", body, up.call().sent)
						}

						rig, up = wireRig(t, typ, nil)
						status, body = postWire(t, rig, format, clientRequest(format, true, tc.tools))
						if status != 200 {
							t.Fatalf("stream: got %d: %s", status, body)
						}
						s := readStream(t, format, []byte(body))
						if !s.ended {
							t.Fatalf("stream has no terminal marker: %s", body)
						}
						expect(t, format+" stream", s, tc.tools, forward && typ == "openai")
						checkUpstreamCall(t, typ, up.call(), true, tc.tools)
						checkLedger(t, rig, tc.in, tc.out)
						if forward && body != withheld(up.call().sent, typ, tc.tools) {
							t.Fatalf("forwarded stream altered:\n got %q\nwant %q", body, withheld(up.call().sent, typ, tc.tools))
						}
					})
				}
			})
		}
	}
}

// TestWireForwardedStreamDropsOnlyTheUnrequestedUsageChunk pins the one
// place a forwarded OpenAI-compatible stream differs from the upstream: the
// usage chunk the gateway asked for is removed unless the client asked too.
// withheld is what a client that did not ask for usage receives of a
// forwarded stream: the upstream's bytes minus the usage chunk the gateway
// requested for its own metering (only the OpenAI-compatible stream has
// one; the other protocols report usage inside their terminal event).
func withheld(sent, typ string, tools bool) string {
	if typ != "openai" {
		return sent
	}
	variant := repliesByPath["/chat/completions"].text
	if tools {
		variant = repliesByPath["/chat/completions"].tool
	}
	return strings.Replace(sent, "data: "+variant.usageChunk+"\n\n", "", 1)
}

func TestWireForwardedStreamDropsOnlyTheUnrequestedUsageChunk(t *testing.T) {
	rig, up := wireRig(t, "openai", nil)
	_, body := postWire(t, rig, "chat", `{"model":"m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	sent := up.call().sent
	if !strings.Contains(sent, chatReplies.text.usageChunk) {
		t.Fatalf("the gateway must ask the upstream for usage: %s", sent)
	}
	if want := withheld(sent, "openai", false); body != want {
		t.Fatalf("forwarded stream must equal the upstream's minus the usage chunk:\n got %q\nwant %q", body, want)
	}
}

// untranslatable holds, per client format, a request member only that
// protocol knows: several choices in Chat Completions, a stored-turn id in
// Responses, a server-side search tool in Messages. None of them has a
// spelling in the other two protocols.
var untranslatable = map[string]string{
	"chat":      `,"n":2`,
	"responses": `,"previous_response_id":"resp_prev"`,
	"anthropic": `,"tools":[{"type":"web_search_20250309","name":"web_search","max_uses":3}]`,
}

func featureRequest(format string) string {
	switch format {
	case "chat":
		return `{"model":"m1","messages":[{"role":"user","content":"hi"}]` + untranslatable[format] + `}`
	case "responses":
		return `{"model":"m1","input":"hi"` + untranslatable[format] + `}`
	default:
		return `{"model":"m1","max_tokens":64,"messages":[{"role":"user","content":"hi"}]` + untranslatable[format] + `}`
	}
}

func TestWireUntranslatableFeatureIsRefusedOnlyWhenTranslated(t *testing.T) {
	for _, format := range clientFormats {
		// Same protocol: the request travels as it is and is answered.
		rig, up := wireRig(t, formatToType[format], nil)
		status, body := postWire(t, rig, format, featureRequest(format))
		if status != 200 || !strings.Contains(up.call().raw, untranslatable[format]) {
			t.Fatalf("%s forwarded: got %d, upstream saw %s", format, status, up.call().raw)
		}
		if strings.Contains(body, "cannot translate") {
			t.Fatalf("%s forwarded reply %s", format, body)
		}

		// Across protocols the feature cannot be expressed: the client is
		// told before any upstream is contacted.
		for _, typ := range upstreamTypes {
			if sameProtocol(format, typ) {
				continue
			}
			rig, up := wireRig(t, typ, nil)
			status, body := postWire(t, rig, format, featureRequest(format))
			if status != 400 || !strings.Contains(body, "cannot translate") {
				t.Fatalf("%s to %s: got %d %s, want 400 naming the unsupported feature", format, typ, status, body)
			}
			if up.call().raw != "" {
				t.Fatalf("%s to %s contacted the upstream with an untranslatable request: %s", format, typ, up.call().raw)
			}
			if rows := lastRows(t, rig.st, 10); len(rows) != 0 {
				t.Fatalf("a refused request must not be metered: %+v", rows)
			}
		}
	}
}

func TestWireUpstreamErrorReachesEveryClientFormatInItsOwnEnvelope(t *testing.T) {
	const message = "Rate limit reached for model"
	rateLimited := func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"`+message+`","type":"rate_limit_error","code":429}}`)
		return true
	}
	for _, format := range clientFormats {
		for _, typ := range upstreamTypes {
			t.Run(format+" from "+typ, func(t *testing.T) {
				rig, _ := wireRig(t, typ, rateLimited)
				for _, stream := range []bool{false, true} {
					resp := rig.post(clientPath[format], clientRequest(format, stream, false), rig.key, nil)
					body := bodyOf(t, resp)
					if resp.StatusCode != http.StatusTooManyRequests {
						t.Fatalf("stream=%v: got %d %s, want 429", stream, resp.StatusCode, body)
					}
					if got := resp.Header.Get("Retry-After"); got != "7" {
						t.Fatalf("Retry-After %q, want the upstream's 7", got)
					}
					var env struct {
						Type  string `json:"type"`
						Error struct {
							Type    string `json:"type"`
							Code    string `json:"code"`
							Message string `json:"message"`
						} `json:"error"`
					}
					if err := json.Unmarshal([]byte(body), &env); err != nil {
						t.Fatalf("error is not JSON: %s", body)
					}
					if !strings.Contains(env.Error.Message, message) || env.Error.Message == "" {
						t.Fatalf("upstream explanation lost: %s", body)
					}
					switch format {
					case "chat":
						if env.Error.Type != "rate_limit_error" {
							t.Fatalf("chat error type %q, want rate_limit_error", env.Error.Type)
						}
					case "responses":
						if env.Error.Code != "rate_limited" {
							t.Fatalf("responses error code %q, want rate_limited", env.Error.Code)
						}
					case "anthropic":
						if env.Type != "error" || env.Error.Type != "rate_limit_error" {
							t.Fatalf("anthropic error envelope %s", body)
						}
					}
				}
			})
		}
	}
}

// partialStreams are a few opening events per upstream type, cut off before
// any terminal marker (what a broken proxy or a crashed model leaves behind).
var partialStreams = map[string][]string{
	"openai":           chatReplies.text.stream[:2],
	"openai-responses": respReplies.text.stream[:8],
	"anthropic":        anthReplies.text.stream[:2],
}

func TestWireTruncatedStreamEndsInAnErrorInEveryClientFormat(t *testing.T) {
	for _, format := range clientFormats {
		for _, typ := range upstreamTypes {
			t.Run(format+" from "+typ, func(t *testing.T) {
				cut := func(w http.ResponseWriter, _ *http.Request) bool {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					for _, block := range partialStreams[typ] {
						io.WriteString(w, block)
					}
					return true
				}
				rig, _ := wireRig(t, typ, cut)
				resp := rig.post(clientPath[format], clientRequest(format, true, false), rig.key, nil)
				body := bodyOf(t, resp)
				if resp.StatusCode == http.StatusBadGateway {
					// Nothing had reached the client yet: the failure is an
					// ordinary HTTP error.
					checkLedgerStatus(t, rig, http.StatusBadGateway)
					return
				}
				s := readStream(t, format, []byte(body))
				if s.errMsg == "" || !s.ended {
					t.Fatalf("a cut-off stream must end with the client protocol's error event:\n%s\ndecoded %+v", body, s)
				}
				checkLedgerStatus(t, rig, http.StatusBadGateway)
			})
		}
	}
}

// TestWireStreamCutMidLineEndsInAReadableEvent covers every client format
// against the OpenAI-compatible upstream dying in the middle of a line: the
// bytes of the unfinished event never reach the client, which receives a
// complete error event in its own protocol instead.
func TestWireStreamCutMidLineEndsInAReadableEvent(t *testing.T) {
	cut := func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, chatReplies.text.stream[0])
		io.WriteString(w, `data: {"id":"chatcmpl-1","choices":[{"index":0,"del`) // connection lost here
		return true
	}
	for _, format := range clientFormats {
		t.Run(format, func(t *testing.T) {
			rig, _ := wireRig(t, "openai", cut)
			resp := rig.post(clientPath[format], clientRequest(format, true, false), rig.key, nil)
			body := bodyOf(t, resp)
			s := readStream(t, format, []byte(body))
			if !s.ended || s.errMsg == "" {
				t.Fatalf("the client must get a complete terminal error event:\n%s\ndecoded %+v", body, s)
			}
			if strings.Contains(body, `chatcmpl-1","choices":[{"index":0,"del`) || !strings.HasSuffix(body, "\n\n") {
				t.Fatalf("bytes of the unfinished event leaked to the client, or the error event is not closed: %q", body)
			}
			checkLedgerStatus(t, rig, http.StatusBadGateway)
		})
	}
}

func TestWireInBandUpstreamErrorIsReEncodedForTranslatedClients(t *testing.T) {
	inBand := map[string]func(w http.ResponseWriter, _ *http.Request) bool{
		"openai": func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, chatReplies.text.stream[0])
			io.WriteString(w, `data: {"error":{"message":"The server is overloaded","type":"server_error","code":503}}`+"\n\n")
			return true
		},
		"openai-responses": func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, respReplies.text.stream[0])
			io.WriteString(w, event("response.failed", `{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":{"code":"server_error","message":"The server is overloaded"}}}`))
			return true
		},
		"anthropic": func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, anthReplies.text.stream[0])
			io.WriteString(w, event("error", `{"type":"error","error":{"type":"overloaded_error","message":"The server is overloaded"}}`))
			return true
		},
	}
	for _, format := range clientFormats {
		for _, typ := range upstreamTypes {
			t.Run(format+" from "+typ, func(t *testing.T) {
				rig, up := wireRig(t, typ, inBand[typ])
				resp := rig.post(clientPath[format], clientRequest(format, true, false), rig.key, nil)
				body := bodyOf(t, resp)
				s := readStream(t, format, []byte(body))
				if !s.ended || !strings.Contains(strings.ToLower(s.errMsg), "overloaded") {
					t.Fatalf("the upstream's error must reach the client in its own protocol:\n%s\ndecoded %+v", body, s)
				}
				if strings.Contains(body, "[DONE]") {
					t.Fatalf("an error-ended stream must not claim completion: %s", body)
				}
				if rows := lastRows(t, rig.st, 1); rows[0].Status < 500 {
					t.Fatalf("in-band error recorded as %+v, want a server-side status", rows[0])
				}
				if sameProtocol(format, typ) && !strings.Contains(body, up.call().sent) {
					t.Fatalf("forwarded stream must carry the upstream's error frame verbatim:\n got %q\nwant it to contain %q", body, up.call().sent)
				}
			})
		}
	}
}

// TestWireSourceCredentialFailureIsNotTheClientsFault pins the status for a
// source whose own key or model list is broken: 502, never 401/403/404.
func TestWireSourceCredentialFailureIsNotTheClientsFault(t *testing.T) {
	broken := func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"无效的令牌","type":"new_api_error","code":"invalid_api_key"}}`)
		return true
	}
	for _, format := range clientFormats {
		rig, _ := wireRig(t, "openai", broken)
		for _, stream := range []bool{false, true} {
			resp := rig.post(clientPath[format], clientRequest(format, stream, false), rig.key, nil)
			body := bodyOf(t, resp)
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("%s stream=%v: got %d %s, want 502", format, stream, resp.StatusCode, body)
			}
			if !strings.Contains(body, "upstream rejected the gateway's credentials") {
				t.Fatalf("explanation %s", body)
			}
		}
	}
}
