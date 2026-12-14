package openaichat

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"kleinia.io/llmgw/internal/ir"
)

// sseFrame is one complete upstream SSE event as the server hands it to the
// parser: the event name ("" when absent) and the joined data lines.
type sseFrame struct {
	name string
	data string
}

// splitSSE frames raw SSE text the way the server does before Event: blank
// lines separate events, "event:" names an event, ":" comment lines are
// dropped and "data:" lines are joined with "\n" (one leading space stripped).
func splitSSE(raw string) []sseFrame {
	var frames []sseFrame
	var name string
	var data []string
	flush := func() {
		if name != "" || len(data) > 0 {
			frames = append(frames, sseFrame{name: name, data: strings.Join(data, "\n")})
		}
		name, data = "", nil
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSuffix(line, "\r")
		switch {
		case line == "":
			flush()
		case strings.HasPrefix(line, ":"):
		case strings.HasPrefix(line, "event:"):
			name = strings.TrimSpace(line[len("event:"):])
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(line[len("data:"):], " "))
		}
	}
	flush()
	return frames
}

// feedStream feeds a golden SSE file to a fresh parser, event by event.
func feedStream(t *testing.T, name string) []ir.StreamEvent {
	t.Helper()
	p := NewUpstreamStreamParser()
	var evs []ir.StreamEvent
	for _, f := range splitSSE(string(load(t, name))) {
		got, err := p.Event(f.name, f.data)
		if err != nil {
			t.Fatalf("%s: Event(%q) error: %v", name, f.data, err)
		}
		evs = append(evs, got...)
	}
	return evs
}

// feedData feeds data payloads (nameless events) to a fresh parser.
func feedData(t *testing.T, datas ...string) []ir.StreamEvent {
	t.Helper()
	p := NewUpstreamStreamParser()
	var evs []ir.StreamEvent
	for _, data := range datas {
		got, err := p.Event("", data)
		if err != nil {
			t.Fatalf("Event(%q) error: %v", data, err)
		}
		evs = append(evs, got...)
	}
	return evs
}

func countKind(evs []ir.StreamEvent, k ir.StreamKind) int {
	n := 0
	for _, e := range evs {
		if e.Kind == k {
			n++
		}
	}
	return n
}

func concatKind(evs []ir.StreamEvent, k ir.StreamKind) string {
	var b strings.Builder
	for _, e := range evs {
		if e.Kind == k {
			b.WriteString(e.Text)
		}
	}
	return b.String()
}

// kinds lists the event kinds, for compact comparisons.
func kinds(evs []ir.StreamEvent) []ir.StreamKind {
	out := make([]ir.StreamKind, len(evs))
	for i, e := range evs {
		out[i] = e.Kind
	}
	return out
}

// ---- upstream stream parser vs golden chat_stream.txt ----

func TestUpstreamStreamParserChatStream(t *testing.T) {
	evs := feedStream(t, "chat_stream.txt")

	if len(evs) == 0 || evs[0].Kind != ir.EvStart || evs[0].Model != "test-model" {
		t.Fatalf("first event should be EvStart with model, got %+v", evs[0])
	}
	if got, want := countKind(evs, ir.EvStart), 1; got != want {
		t.Errorf("EvStart count = %d, want %d", got, want)
	}
	// the upstream sends content:"" and reasoning_content:"" in every chunk; the
	// empty halves must be dropped, only real deltas survive.
	wantThink := "我们需要回答中文，一句话介绍自己。作为AI助手。简洁。需要符合“一句话”。可以：我是由TestBot公司开发的AI助手，乐于为你提供信息与帮助。注意不要 reveal? 可以。用一句话。最终只给一句话。"
	if got := concatKind(evs, ir.EvThinkingDelta); got != wantThink {
		t.Errorf("thinking concat mismatch:\n got %q\nwant %q", got, wantThink)
	}
	wantText := "我是由TestLabs开发的AI助手，乐于为你提供信息与帮助。"
	if got := concatKind(evs, ir.EvTextDelta); got != wantText {
		t.Errorf("text concat mismatch:\n got %q\nwant %q", got, wantText)
	}
	// only the final chunk carries a non-null usage: exactly one EvUsage
	if got := countKind(evs, ir.EvUsage); got != 1 {
		t.Fatalf("EvUsage count = %d, want 1", got)
	}
	for _, e := range evs {
		if e.Kind == ir.EvUsage {
			want := ir.Usage{InputTokens: 34, OutputTokens: 71, CacheReadTokens: 0, ReasoningTokens: 53}
			if e.Usage != want {
				t.Errorf("usage: %+v want %+v", e.Usage, want)
			}
		}
	}
	// exactly one EvFinish(stop), as the very last event, preceded by usage
	if n := countKind(evs, ir.EvFinish); n != 1 {
		t.Fatalf("EvFinish count = %d, want 1", n)
	}
	last := evs[len(evs)-1]
	if last.Kind != ir.EvFinish || last.Finish != ir.FinishStop {
		t.Errorf("last event: %+v", last)
	}
	if prev := evs[len(evs)-2]; prev.Kind != ir.EvUsage {
		t.Errorf("second to last event should be EvUsage: %+v", prev)
	}
	if n := countKind(evs, ir.EvToolStart); n != 0 {
		t.Errorf("unexpected tool events: %d", n)
	}
}

// ---- upstream stream parser vs golden chat_tools_stream.txt ----

func TestUpstreamStreamParserToolsStream(t *testing.T) {
	evs := feedStream(t, "chat_tools_stream.txt")
	const id = "call_00_4zvmdx414q1czyd93kbev19p"

	if got, want := concatKind(evs, ir.EvThinkingDelta),
		"The user asks about Beijing weather. I should call the weather tool."; got != want {
		t.Errorf("thinking: %q", got)
	}
	if n := countKind(evs, ir.EvToolStart); n != 1 {
		t.Fatalf("EvToolStart count = %d, want 1", n)
	}
	var start = evs[indexOf(evs, ir.EvToolStart)]
	if start.ToolID != id || start.ToolName != "get_weather" {
		t.Errorf("EvToolStart: %+v", start)
	}

	var args strings.Builder
	deltaIdx := -1
	for i, e := range evs {
		if e.Kind != ir.EvToolDelta {
			continue
		}
		if e.ToolID != id {
			t.Errorf("EvToolDelta id: %q", e.ToolID)
		}
		args.WriteString(e.Text)
		deltaIdx = i
	}
	if got, want := args.String(), `{"city": "北京"}`; got != want {
		t.Errorf("tool args concat: %q want %q", got, want)
	}
	if got, want := countKind(evs, ir.EvToolDelta), 9; got != want {
		t.Errorf("EvToolDelta count = %d, want %d", got, want)
	}

	endIdx := indexOf(evs, ir.EvToolEnd)
	if endIdx < 0 {
		t.Fatal("missing EvToolEnd")
	}
	if endIdx != deltaIdx+1 {
		t.Errorf("EvToolEnd should directly follow the last EvToolDelta: end=%d last-delta=%d", endIdx, deltaIdx)
	}
	if e := evs[endIdx]; e.ToolID != id {
		t.Errorf("EvToolEnd id: %q", e.ToolID)
	}
	// usage (302 in / 53 out / 256 cached / 14 reasoning) then finish tool_calls
	if u := evs[endIdx+1]; u.Kind != ir.EvUsage || u.Usage != (ir.Usage{InputTokens: 302, OutputTokens: 53, CacheReadTokens: 256, ReasoningTokens: 14}) {
		t.Errorf("usage event: %+v", evs[endIdx+1])
	}
	if f := evs[endIdx+2]; f.Kind != ir.EvFinish || f.Finish != ir.FinishToolCalls {
		t.Errorf("finish event: %+v", evs[endIdx+2])
	}
	if len(evs) != endIdx+3 {
		t.Errorf("events after finish: %+v", evs[endIdx+3:])
	}
}

func indexOf(evs []ir.StreamEvent, k ir.StreamKind) int {
	for i, e := range evs {
		if e.Kind == k {
			return i
		}
	}
	return -1
}

// ---- parser robustness: keep-alives, named events, multi-line data, post-DONE ----

func TestUpstreamStreamParserRobustness(t *testing.T) {
	// The server's framing of a raw wire text: CRLF, comments, a named event
	// and a "data:" line without a space.
	frames := splitSSE(": keep-alive\r\nevent: ping\r\ndata:{\"a\":1}\r\n\r\ndata: x\r\n")
	if len(frames) != 2 || frames[0].name != "ping" || frames[0].data != `{"a":1}` || frames[1].data != "x" {
		t.Fatalf("sse framing: %+v", frames)
	}

	p := NewUpstreamStreamParser()
	frames = []sseFrame{
		{name: "", data: ""}, // keep-alive event without data
		{name: "ping", data: `{"choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}],"model":"m1"}`},
		{name: "", data: "{\n" + `  "choices": [ { "index": 0, "delta": { "content": "!" } } ]` + "\n}"},
		{name: "", data: `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`},
		{name: "", data: "[DONE]"},
		{name: "", data: `{"choices":[{"index":0,"delta":{"content":"ignored"}}]}`},
	}
	var evs []ir.StreamEvent
	for _, f := range frames {
		got, err := p.Event(f.name, f.data)
		if err != nil {
			t.Fatalf("Event(%q): %v", f.data, err)
		}
		evs = append(evs, got...)
	}
	want := []ir.StreamKind{ir.EvStart, ir.EvTextDelta, ir.EvTextDelta, ir.EvUsage, ir.EvFinish}
	if got := kinds(evs); !reflect.DeepEqual(got, want) {
		t.Errorf("event kinds:\n got %s\nwant %s", got, want)
	}
	if evs[0].Model != "m1" {
		t.Errorf("EvStart model: %q", evs[0].Model)
	}
	if u := evs[3]; u.Usage.InputTokens != 3 || u.Usage.OutputTokens != 2 {
		t.Errorf("usage: %+v", u.Usage)
	}
	if !p.Finished() {
		t.Error("Finished() must be true after [DONE]")
	}
}

func TestUpstreamStreamParserBadChunk(t *testing.T) {
	for name, data := range map[string]string{
		"malformed":     "{not json",
		"wrong shape":   `{"choices":[{"delta":{"content":3}}]}`,
		"not an object": `3`,
	} {
		p := NewUpstreamStreamParser()
		// Bytes that are not a chunk are the error result: they are never
		// delivered as an event the caller might forward.
		evs, err := p.Event("", data)
		if err == nil || evs != nil {
			t.Fatalf("%s: evs=%+v err=%v, want an error and no events", name, evs, err)
		}
		if !p.Finished() {
			t.Errorf("%s: Finished() must be true after an error", name)
		}
		// parser is sealed after the error
		more, err := p.Event("", `{"choices":[{"delta":{"content":"x"}}]}`)
		if err != nil || len(more) != 0 {
			t.Errorf("%s: after error: evs=%v err=%v", name, more, err)
		}
	}
}

// Argument fragments of two tools interleave freely: every fragment goes to
// the call of its own index, neither call is closed by the other starting,
// and both are closed when finish_reason arrives (in start order).
func TestUpstreamStreamParserInterleavedTools(t *testing.T) {
	evs := feedData(t,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"t0","type":"function","function":{"name":"f0","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"t1","type":"function","function":{"name":"f1","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"a\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"b\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"2}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	)
	wantKinds := []ir.StreamKind{
		ir.EvStart, ir.EvToolStart, ir.EvToolStart,
		ir.EvToolDelta, ir.EvToolDelta, ir.EvToolDelta, ir.EvToolDelta,
		ir.EvToolEnd, ir.EvToolEnd, ir.EvFinish,
	}
	if got := kinds(evs); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("event kinds:\n got %s\nwant %s", got, wantKinds)
	}
	var args = map[string]string{}
	for _, e := range evs {
		switch e.Kind {
		case ir.EvToolStart:
			if e.ToolName != "f"+e.ToolID[1:] {
				t.Errorf("EvToolStart: %+v", e)
			}
		case ir.EvToolDelta:
			args[e.ToolID] += e.Text
		case ir.EvToolEnd:
			if e.ToolID != "t0" && e.ToolID != "t1" {
				t.Errorf("EvToolEnd: %+v", e)
			}
		}
	}
	if want := map[string]string{"t0": `{"a":1}`, "t1": `{"b":2}`}; !reflect.DeepEqual(args, want) {
		t.Errorf("arguments per call: %v, want %v", args, want)
	}
	if evs[7].ToolID != "t0" || evs[8].ToolID != "t1" {
		t.Errorf("tool end order: %+v %+v", evs[7], evs[8])
	}
	if evs[9].Finish != ir.FinishToolCalls {
		t.Errorf("finish: %+v", evs[9])
	}
}

// Several fragments can also ride in one chunk; each is routed by its index.
func TestUpstreamStreamParserToolFragmentsInOneChunk(t *testing.T) {
	evs := feedData(t,
		`{"choices":[{"delta":{"tool_calls":[
			{"index":0,"id":"t0","type":"function","function":{"name":"f0","arguments":""}},
			{"index":1,"id":"t1","type":"function","function":{"name":"f1","arguments":""}}
		]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[
			{"index":0,"function":{"arguments":"{\"a\":1}"}},
			{"index":1,"function":{"arguments":"{\"b\":2}"}}
		]},"finish_reason":"tool_calls"}]}`,
	)
	wantKinds := []ir.StreamKind{ir.EvStart, ir.EvToolStart, ir.EvToolStart, ir.EvToolDelta, ir.EvToolDelta, ir.EvToolEnd, ir.EvToolEnd, ir.EvFinish}
	if got := kinds(evs); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("event kinds:\n got %s\nwant %s", got, wantKinds)
	}
	if evs[3].ToolID != "t0" || evs[3].Text != `{"a":1}` || evs[4].ToolID != "t1" || evs[4].Text != `{"b":2}` {
		t.Errorf("deltas: %+v %+v", evs[3], evs[4])
	}
}

// A tool call whose first fragment carries no id is opened under a
// synthesized id instead of being dropped.
func TestUpstreamStreamParserToolWithoutID(t *testing.T) {
	evs := feedData(t,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"get_time","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"tz\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Asia/Shanghai\"}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	)
	start := evs[indexOf(evs, ir.EvToolStart)]
	if start.ToolName != "get_time" || !strings.HasPrefix(start.ToolID, "call_") || len(start.ToolID) != len("call_")+16 {
		t.Fatalf("EvToolStart: %+v (id must be call_ plus 16 hex chars)", start)
	}
	if raw, err := hex.DecodeString(strings.TrimPrefix(start.ToolID, "call_")); err != nil || len(raw) != 8 {
		t.Errorf("id %q is not call_ plus 16 hex chars: %v", start.ToolID, err)
	}
	var args string
	for _, e := range evs {
		if e.Kind == ir.EvToolDelta {
			if e.ToolID != start.ToolID {
				t.Errorf("delta routed to %q, want %q", e.ToolID, start.ToolID)
			}
			args += e.Text
		}
	}
	if args != `{"tz":"Asia/Shanghai"}` {
		t.Errorf("arguments: %q", args)
	}
	if end := evs[indexOf(evs, ir.EvToolEnd)]; end.ToolID != start.ToolID {
		t.Errorf("EvToolEnd: %+v", end)
	}
	// An omitted index is a single call addressed as index 0.
	evs = feedData(t,
		`{"choices":[{"delta":{"tool_calls":[{"id":"solo","type":"function","function":{"name":"solo"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{}"}}]}}]}`,
	)
	if evs[1].ToolID != "solo" || evs[2].Kind != ir.EvToolDelta || evs[2].ToolID != "solo" {
		t.Errorf("single call without index: %+v", evs)
	}
}

// Calls still open when the sentinel arrives are closed at the sentinel; a
// finish_reason alone also marks the stream finished; neither marks a stream
// that was cut short.
func TestUpstreamStreamParserFinished(t *testing.T) {
	p := NewUpstreamStreamParser()
	evs, _ := p.Event("", `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"t0","type":"function","function":{"name":"f","arguments":"{}"}}]}}]}`)
	if p.Finished() || countKind(evs, ir.EvToolEnd) != 0 {
		t.Fatalf("an open call must stay open: %+v finished=%v", evs, p.Finished())
	}
	evs, _ = p.Event("", "[DONE]")
	if want := []ir.StreamEvent{{Kind: ir.EvToolEnd, ToolID: "t0"}}; !reflect.DeepEqual(evs, want) {
		t.Errorf("events at [DONE]: %+v, want %+v", evs, want)
	}
	if !p.Finished() {
		t.Error("Finished() must be true after [DONE]")
	}

	p = NewUpstreamStreamParser()
	evs, _ = p.Event("", `{"choices":[{"delta":{},"finish_reason":"length"}]}`)
	if evs[len(evs)-1].Kind != ir.EvFinish || !p.Finished() {
		t.Errorf("finish_reason must finish the stream: %+v %v", evs, p.Finished())
	}
	// the usage chunk OpenAI sends after finish_reason is still delivered
	evs, _ = p.Event("", `{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2}}`)
	if len(evs) != 1 || evs[0].Kind != ir.EvUsage || evs[0].Usage.OutputTokens != 2 {
		t.Errorf("trailing usage chunk: %+v", evs)
	}

	p = NewUpstreamStreamParser()
	evs, _ = p.Event("", `{"choices":[{"delta":{"content":"cut"}}]}`)
	if p.Finished() {
		t.Error("a stream without finish_reason or [DONE] is not finished")
	}
}

// Every chunk with a non-null usage yields one EvUsage, so an upstream that
// reports cumulative usage on every chunk is not under-counted: the last
// event carries the final numbers.
func TestUpstreamStreamParserCumulativeUsage(t *testing.T) {
	evs := feedData(t,
		`{"model":"qwen","choices":[{"delta":{"reasoning_content":"thinking"}}],"usage":null}`,
		`{"choices":[{"delta":{"reasoning_content":"..."}}],"usage":{"prompt_tokens":10,"completion_tokens":3}}`,
		`{"choices":[{"delta":{"content":"Hel"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`,
		`{"choices":[{"delta":{"content":"lo"}}],"usage":{"prompt_tokens":10,"completion_tokens":7}}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":4},"completion_tokens_details":{"reasoning_tokens":6}}}`,
		"[DONE]",
	)
	if got, want := countKind(evs, ir.EvUsage), 4; got != want {
		t.Fatalf("EvUsage count = %d, want %d: %+v", got, want, evs)
	}
	wantUsage := []ir.Usage{
		{InputTokens: 10, OutputTokens: 3},
		{InputTokens: 10, OutputTokens: 5},
		{InputTokens: 10, OutputTokens: 7},
		{InputTokens: 10, OutputTokens: 9, CacheReadTokens: 4, ReasoningTokens: 6},
	}
	var got []ir.Usage
	for _, e := range evs {
		if e.Kind == ir.EvUsage {
			got = append(got, e.Usage)
		}
	}
	if !reflect.DeepEqual(got, wantUsage) {
		t.Errorf("usage events:\n got %+v\nwant %+v", got, wantUsage)
	}
	if last := evs[len(evs)-1]; last.Kind != ir.EvFinish {
		t.Errorf("usage on the finish chunk precedes EvFinish: %+v", last)
	}
	if prev := evs[len(evs)-2]; prev.Kind != ir.EvUsage || prev.Usage.OutputTokens != 9 {
		t.Errorf("last EvUsage before finish must be the final one: %+v", prev)
	}
}

// An in-band error frame ends the stream with one EvError: kind
// upstream_error, the envelope's message, and the HTTP status the envelope
// states as a number (0 when it states none).
func TestUpstreamStreamParserInBandError(t *testing.T) {
	cases := []struct {
		name     string
		data     string
		wantMsg  string
		wantCode int
	}{
		{"numeric code", `{"error":{"message":"Rate limit reached","type":"rate_limit_error","param":null,"code":429}}`,
			"Rate limit reached", 429},
		{"digits code", `{"error":{"message":"Throttled","code":"429"}}`, "Throttled", 429},
		{"string code", `{"error":{"message":"Rate limit reached","type":"requests","param":null,"code":"rate_limit_exceeded"}}`,
			"Rate limit reached", 0},
		{"status member", `{"error":{"message":"Busy","code":1301,"status":503}}`, "Busy", 503},
		{"vendor code", `{"error":{"message":"Moderated","code":1301}}`, "Moderated", 0},
		{"new-api", `{"error":{"code":"","message":"该令牌无权访问模型 nonexistent-model-xyz","type":"new_api_error"}}`,
			"该令牌无权访问模型 nonexistent-model-xyz", 0},
		{"no message", `{"error":{"code":500}}`, `{"error":{"code":500}}`, 500},
		{"string error", `{"error":"boom"}`, `{"error":"boom"}`, 0},
	}
	for _, c := range cases {
		p := NewUpstreamStreamParser()
		evs, err := p.Event("", c.data)
		if err != nil {
			t.Fatalf("%s: Event error: %v", c.name, err)
		}
		want := []ir.StreamEvent{{Kind: ir.EvError, ErrCode: ir.ErrUpstream, ErrMsg: c.wantMsg, HTTPStatus: c.wantCode}}
		if !reflect.DeepEqual(evs, want) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.name, evs, want)
		}
		if !p.Finished() {
			t.Errorf("%s: Finished() must be true after an in-band error", c.name)
		}
		more, _ := p.Event("", `{"choices":[{"delta":{"content":"late"}}]}`)
		if len(more) != 0 {
			t.Errorf("%s: events after the error: %+v", c.name, more)
		}
	}

	// An error member next to choices is not an error frame.
	evs := feedData(t, `{"error":null,"choices":[{"delta":{"content":"ok"}}]}`)
	if got := kinds(evs); !reflect.DeepEqual(got, []ir.StreamKind{ir.EvStart, ir.EvTextDelta}) {
		t.Errorf("null error member: %s", got)
	}
}

// delta.reasoning is thinking like delta.reasoning_content; delta.refusal is
// a refusal delta.
func TestUpstreamStreamParserReasoningAndRefusal(t *testing.T) {
	evs := feedData(t,
		`{"model":"m","choices":[{"delta":{"reasoning":"think-1"}}]}`,
		`{"choices":[{"delta":{"reasoning_content":"think-2"}}]}`,
		`{"choices":[{"delta":{"reasoning_content":"a","reasoning":"b","refusal":"no"}}]}`,
		`{"choices":[{"delta":{"content":"text","refusal":""}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
	)
	want := []ir.StreamKind{
		ir.EvStart, ir.EvThinkingDelta, ir.EvThinkingDelta, ir.EvThinkingDelta, ir.EvRefusalDelta,
		ir.EvTextDelta, ir.EvFinish,
	}
	if got := kinds(evs); !reflect.DeepEqual(got, want) {
		t.Fatalf("event kinds:\n got %s\nwant %s", got, want)
	}
	if got := concatKind(evs, ir.EvThinkingDelta); got != "think-1think-2ab" {
		t.Errorf("thinking: %q", got)
	}
	if got := concatKind(evs, ir.EvRefusalDelta); got != "no" {
		t.Errorf("refusal: %q", got)
	}
}

// ---- client stream encoder ----

type encChunk struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	Model   string `json:"model"`
	Choices []struct {
		Index int `json:"index"`
		Delta struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			Refusal          string `json:"refusal"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens     int64 `json:"prompt_tokens"`
		CompletionTokens int64 `json:"completion_tokens"`
		TotalTokens      int64 `json:"total_tokens"`
		PromptDetails    *struct {
			CachedTokens int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		CompletionDetails *struct {
			ReasoningTokens int64 `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	} `json:"usage"`
}

// errFrame decodes an SSE error frame.
type errFrame struct {
	Error struct {
		Message string          `json:"message"`
		Type    string          `json:"type"`
		Param   json.RawMessage `json:"param"`
		Code    json.RawMessage `json:"code"`
	} `json:"error"`
}

// sseLines splits recorded output into decoded JSON chunks (skipping [DONE])
// and reports whether the sentinel was seen.
func sseLines(t *testing.T, body string) (chunks []encChunk, errs []errFrame, done bool) {
	t.Helper()
	for _, ln := range strings.Split(body, "\n\n") {
		ln = strings.TrimSuffix(ln, "\n")
		if ln == "" {
			continue
		}
		if !strings.HasPrefix(ln, "data: ") {
			t.Fatalf("line is not a data line: %q", ln)
		}
		payload := ln[len("data: "):]
		if payload == "[DONE]" {
			done = true
			continue
		}
		if strings.HasPrefix(payload, `{"error":`) {
			var e errFrame
			if err := json.Unmarshal([]byte(payload), &e); err != nil {
				t.Fatalf("bad error frame %q: %v", payload, err)
			}
			errs = append(errs, e)
			continue
		}
		var c encChunk
		if err := json.Unmarshal([]byte(payload), &c); err != nil {
			t.Fatalf("bad chunk %q: %v", payload, err)
		}
		chunks = append(chunks, c)
	}
	return chunks, errs, done
}

func TestClientStreamEncoder(t *testing.T) {
	rec := httptest.NewRecorder()
	enc := NewClientStreamEncoder(rec)
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type: %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("Cache-Control: %q", cc)
	}
	if ab := rec.Header().Get("X-Accel-Buffering"); ab != "no" {
		t.Errorf("X-Accel-Buffering: %q", ab)
	}

	events := []ir.StreamEvent{
		{Kind: ir.EvStart, Model: "test-model"},
		{Kind: ir.EvThinkingDelta, Text: "思考中"},
		{Kind: ir.EvRefusalDelta, Text: "I cannot"},
		{Kind: ir.EvTextDelta, Text: "你好"},
		{Kind: ir.EvToolStart, ToolID: "call_a", ToolName: "get_weather"},
		{Kind: ir.EvToolDelta, ToolID: "call_a", Text: `{"city"`},
		{Kind: ir.EvToolDelta, ToolID: "call_a", Text: `:"北京"}`},
		{Kind: ir.EvToolEnd, ToolID: "call_a"},
		{Kind: ir.EvToolStart, ToolID: "call_b", ToolName: "get_time"},
		{Kind: ir.EvToolDelta, ToolID: "call_b", Text: "{}"},
		{Kind: ir.EvUsage, Usage: ir.Usage{InputTokens: 302, OutputTokens: 53, CacheReadTokens: 256, ReasoningTokens: 14}},
		{Kind: ir.EvFinish, Finish: ir.FinishToolCalls},
	}
	for _, ev := range events {
		if err := enc.Emit(ev); err != nil {
			t.Fatalf("Emit(%s): %v", ev.Kind, err)
		}
	}
	if err := enc.Close(ir.FinishToolCalls); err != nil {
		t.Fatal(err)
	}

	chunks, errs, done := sseLines(t, rec.Body.String())
	if !done || len(errs) != 0 {
		t.Fatalf("done=%v errs=%v\n%s", done, errs, rec.Body.String())
	}
	if len(chunks) != 11 { // open + think + refusal + text + 2 starts + 3 deltas + usage + finish
		t.Fatalf("chunks: %d\n%s", len(chunks), rec.Body.String())
	}
	for i, c := range chunks {
		if c.Object != "chat.completion.chunk" || !strings.HasPrefix(c.ID, "chatcmpl-") ||
			c.Created == 0 || c.Model != "test-model" {
			t.Errorf("chunk %d header: %+v", i, c)
		}
	}
	open := chunks[0]
	if len(open.Choices) != 1 || open.Choices[0].Delta.Role != "assistant" ||
		open.Choices[0].FinishReason != nil || open.Choices[0].Index != 0 {
		t.Errorf("opening chunk: %+v", open)
	}
	if c := chunks[1]; c.Choices[0].Delta.ReasoningContent != "思考中" || c.Choices[0].Delta.Content != "" || c.Choices[0].Delta.Refusal != "" {
		t.Errorf("thinking chunk: %+v", c.Choices[0].Delta)
	}
	if c := chunks[2]; c.Choices[0].Delta.Refusal != "I cannot" || c.Choices[0].Delta.Content != "" || c.Choices[0].Delta.ReasoningContent != "" {
		t.Errorf("refusal chunk: %+v", c.Choices[0].Delta)
	}
	if c := chunks[3]; c.Choices[0].Delta.Content != "你好" || c.Choices[0].Delta.ReasoningContent != "" {
		t.Errorf("text chunk: %+v", c.Choices[0].Delta)
	}
	ts := chunks[4].Choices[0].Delta.ToolCalls
	if len(ts) != 1 || ts[0].Index != 0 || ts[0].ID != "call_a" || ts[0].Type != "function" ||
		ts[0].Function.Name != "get_weather" || ts[0].Function.Arguments != "" {
		t.Errorf("tool start chunk: %+v", ts)
	}
	d1 := chunks[5].Choices[0].Delta.ToolCalls[0]
	if d1.Index != 0 || d1.ID != "" || d1.Type != "" || d1.Function.Name != "" || d1.Function.Arguments != `{"city"` {
		t.Errorf("tool delta chunk: %+v", d1)
	}
	d2 := chunks[6].Choices[0].Delta.ToolCalls[0]
	if d2.Function.Arguments != `:"北京"}` {
		t.Errorf("tool delta chunk 2: %+v", d2)
	}
	// EvToolEnd writes nothing on the wire: chunk 7 is the second tool start,
	// chunk 8 its argument delta.
	ts2 := chunks[7].Choices[0].Delta.ToolCalls[0]
	if ts2.Index != 1 || ts2.ID != "call_b" || ts2.Function.Name != "get_time" {
		t.Errorf("second tool start: %+v", ts2)
	}
	if db := chunks[8].Choices[0].Delta.ToolCalls[0]; db.Index != 1 || db.Function.Arguments != "{}" {
		t.Errorf("second tool delta: %+v", db)
	}
	u := chunks[9]
	if len(u.Choices) != 0 || u.Usage == nil || u.Usage.PromptTokens != 302 || u.Usage.CompletionTokens != 53 ||
		u.Usage.TotalTokens != 355 || u.Usage.PromptDetails == nil || u.Usage.PromptDetails.CachedTokens != 256 ||
		u.Usage.CompletionDetails == nil || u.Usage.CompletionDetails.ReasoningTokens != 14 {
		t.Errorf("usage chunk: %+v", u)
	}
	f := chunks[10]
	if f.Choices[0].FinishReason == nil || *f.Choices[0].FinishReason != "tool_calls" || f.Choices[0].Delta.Content != "" {
		t.Errorf("finish chunk: %+v", f.Choices[0])
	}
}

// Close without a prior EvFinish still terminates the stream properly.
func TestClientStreamEncoderCloseFallback(t *testing.T) {
	rec := httptest.NewRecorder()
	enc := NewClientStreamEncoder(rec)
	_ = enc.Emit(ir.StreamEvent{Kind: ir.EvStart, Model: "m"})
	_ = enc.Emit(ir.StreamEvent{Kind: ir.EvTextDelta, Text: "部分"})
	if err := enc.Close(ir.FinishLength); err != nil {
		t.Fatal(err)
	}
	chunks, errs, done := sseLines(t, rec.Body.String())
	if !done || len(errs) != 0 || len(chunks) != 3 {
		t.Fatalf("chunks=%d done=%v\n%s", len(chunks), done, rec.Body.String())
	}
	last := chunks[len(chunks)-1]
	if last.Choices[0].FinishReason == nil || *last.Choices[0].FinishReason != "length" {
		t.Errorf("fallback finish chunk: %+v", last.Choices[0])
	}
}

// After an EvError the encoder writes one error frame and nothing else may
// follow: no later event, no finish chunk from Close, no [DONE].
func TestClientStreamEncoderErrorEndsStream(t *testing.T) {
	rec := httptest.NewRecorder()
	enc := NewClientStreamEncoder(rec)
	_ = enc.Emit(ir.StreamEvent{Kind: ir.EvStart, Model: "m"})
	_ = enc.Emit(ir.StreamEvent{Kind: ir.EvTextDelta, Text: "部分"})
	if err := enc.Emit(ir.StreamEvent{Kind: ir.EvError, ErrCode: ir.ErrRateLimited, ErrMsg: "slow down", HTTPStatus: 429}); err != nil {
		t.Fatal(err)
	}
	emitted := rec.Body.String()

	_ = enc.Emit(ir.StreamEvent{Kind: ir.EvTextDelta, Text: "late"})
	_ = enc.Emit(ir.StreamEvent{Kind: ir.EvFinish, Finish: ir.FinishStop})
	if err := enc.Close(ir.FinishStop); err != nil {
		t.Fatalf("Close after an error: %v", err)
	}
	if got := rec.Body.String(); got != emitted {
		t.Errorf("bytes were written after the error frame:\n%s\n---\n%s", emitted, got)
	}
	chunks, errs, done := sseLines(t, emitted)
	if done {
		t.Error("[DONE] must not follow an error")
	}
	if len(errs) != 1 || errs[0].Error.Message != "slow down" || errs[0].Error.Type != "rate_limit_error" {
		t.Errorf("error frames: %+v", errs)
	}
	if len(chunks) != 2 { // the opening chunk and the text; no finish chunk
		t.Errorf("chunks after the error: %d\n%s", len(chunks), emitted)
	}
	if !strings.HasSuffix(emitted, `data: {"error":{"message":"slow down","type":"rate_limit_error","param":null,"code":"rate_limited"}}`+"\n\n") {
		t.Errorf("error frame must be the last bytes:\n%s", emitted)
	}
}

// An error as the very first event writes the error frame alone: no opening
// chunk in front of it. Without an HTTP status the error type follows the
// IR kind.
func TestClientStreamEncoderErrorFirstEvent(t *testing.T) {
	rec := httptest.NewRecorder()
	enc := NewClientStreamEncoder(rec)
	if err := enc.Emit(ir.StreamEvent{Kind: ir.EvError, ErrCode: ir.ErrNetwork, ErrMsg: "connection reset"}); err != nil {
		t.Fatal(err)
	}
	if err := enc.Close(ir.FinishStop); err != nil {
		t.Fatal(err)
	}
	want := `data: {"error":{"message":"connection reset","type":"api_error","param":null,"code":"network"}}` + "\n\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body:\n got %q\nwant %q", got, want)
	}
}

// ---- non-streaming client response / error writers ----

func TestWriteClientResponse(t *testing.T) {
	res, err := ParseUpstreamBody(load(t, "chat_tools.json"))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if err := WriteClientResponse(rec, res); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status: %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("content-type: %q", ct)
	}
	var out struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Logprobs     *any   `json:"logprobs"`
			Message      struct {
				Role             string  `json:"role"`
				Content          *string `json:"content"`
				Refusal          *string `json:"refusal"`
				ReasoningContent string  `json:"reasoning_content"`
				ToolCalls        []struct {
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
			PromptDetails    *struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			CompletionDetails *struct {
				ReasoningTokens int64 `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.ID, "chatcmpl-") || out.Object != "chat.completion" ||
		out.Model != "test-model" {
		t.Errorf("header fields: %+v", out)
	}
	c := out.Choices[0]
	if c.FinishReason != "tool_calls" || c.Logprobs != nil {
		t.Errorf("choice: %+v", c)
	}
	if c.Message.Role != "assistant" || c.Message.Content != nil {
		t.Errorf("message: %+v", c.Message)
	}
	if c.Message.Refusal != nil {
		t.Errorf("refusal must be absent when there is none: %+v", c.Message)
	}
	if c.Message.ReasoningContent != "We need to call the weather tool for Beijing." {
		t.Errorf("reasoning_content: %q", c.Message.ReasoningContent)
	}
	tc := c.Message.ToolCalls[0]
	if tc.ID != "call_00_94091ex7gxe95toioqwsoltl" || tc.Type != "function" ||
		tc.Function.Name != "get_weather" || tc.Function.Arguments != `{"city": "北京"}` {
		t.Errorf("tool_calls: %+v (arguments must be the raw string)", tc)
	}
	if out.Usage.PromptTokens != 302 || out.Usage.CompletionTokens != 49 || out.Usage.TotalTokens != 351 {
		t.Errorf("usage: %+v", out.Usage)
	}
	if out.Usage.PromptDetails != nil {
		t.Errorf("prompt_tokens_details should be omitted when cached=0: %+v", out.Usage)
	}
	if out.Usage.CompletionDetails == nil || out.Usage.CompletionDetails.ReasoningTokens != 10 {
		t.Errorf("completion_tokens_details: %+v", out.Usage.CompletionDetails)
	}
}

func TestWriteClientResponseTextOnly(t *testing.T) {
	res, err := ParseUpstreamBody(load(t, "chat_reasoning.json"))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if err := WriteClientResponse(rec, res); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content          *string `json:"content"`
				ReasoningContent string  `json:"reasoning_content"`
				ToolCalls        []any   `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			CompletionDetails *struct {
				ReasoningTokens int64 `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	c := out.Choices[0]
	if c.FinishReason != "stop" || c.Message.Content == nil || *c.Message.Content != "25" {
		t.Errorf("message: %+v", c.Message)
	}
	if c.Message.ReasoningContent == "" {
		t.Error("reasoning_content should be present")
	}
	if out.Usage.CompletionDetails == nil || out.Usage.CompletionDetails.ReasoningTokens != 23 {
		t.Errorf("usage: %+v", out.Usage)
	}
}

// A refusal part is written as message.refusal; content stays null when
// there is no text part.
func TestWriteClientResponseRefusal(t *testing.T) {
	for name, res := range map[string]ir.Response{
		"refusal only": {Model: "m", FinishReason: ir.FinishStop,
			Content: []ir.Part{{Type: ir.PartRefusal, Text: "I cannot help with that."}}},
		"refusal with text": {Model: "m", FinishReason: ir.FinishStop, Content: []ir.Part{
			{Type: ir.PartThinking, Text: "thinking"},
			{Type: ir.PartRefusal, Text: "no"},
			{Type: ir.PartText, Text: "but here is a safe answer"},
		}},
		"no content at all": {Model: "m", FinishReason: ir.FinishStop, Content: []ir.Part{
			{Type: ir.PartToolUse, ToolCallID: "c1", ToolName: "f", ToolArgsJSON: "{}"},
		}},
	} {
		rec := httptest.NewRecorder()
		if err := WriteClientResponse(rec, res); err != nil {
			t.Fatal(err)
		}
		var out struct {
			Choices []struct {
				Message struct {
					Content          *string `json:"content"`
					Refusal          *string `json:"refusal"`
					ReasoningContent string  `json:"reasoning_content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		m := out.Choices[0].Message
		switch name {
		case "refusal only":
			if m.Content != nil || m.Refusal == nil || *m.Refusal != "I cannot help with that." {
				t.Errorf("%s: %+v", name, m)
			}
		case "refusal with text":
			if m.Content == nil || *m.Content != "but here is a safe answer" || m.Refusal == nil || *m.Refusal != "no" ||
				m.ReasoningContent != "thinking" {
				t.Errorf("%s: %+v", name, m)
			}
		case "no content at all":
			if m.Content != nil || m.Refusal != nil {
				t.Errorf("%s: %+v", name, m)
			}
		}
	}
}

// The error type follows the HTTP status; param is null; code carries the
// kind and is null without one.
func TestWriteClientError(t *testing.T) {
	cases := []struct {
		status int
		kind   string
		want   string
	}{
		{http.StatusBadRequest, "invalid_request", "invalid_request_error"},
		{http.StatusUnauthorized, ir.ErrInvalidKey, "authentication_error"},
		{http.StatusForbidden, "model_not_allowed", "permission_error"},
		{http.StatusNotFound, ir.ErrNotFound, "invalid_request_error"},
		{http.StatusRequestTimeout, "timeout", "request_timeout"},
		{http.StatusRequestEntityTooLarge, "too_large", "request_too_large"},
		{http.StatusTooManyRequests, ir.ErrRateLimited, "rate_limit_error"},
		{http.StatusUnprocessableEntity, "invalid_request", "invalid_request_error"},
		{http.StatusInternalServerError, "internal_error", "server_error"},
		{http.StatusBadGateway, ir.ErrUpstream, "server_error"},
		{http.StatusServiceUnavailable, "overloaded", "server_error"},
		{http.StatusGatewayTimeout, "timeout", "server_error"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		if err := WriteClientError(rec, c.status, c.kind, "boom <&>"); err != nil {
			t.Fatal(err)
		}
		if rec.Code != c.status {
			t.Errorf("status: %d, want %d", rec.Code, c.status)
		}
		var out errFrame
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Error.Message != "boom <&>" || out.Error.Type != c.want {
			t.Errorf("%d: %+v, want type %q", c.status, out.Error, c.want)
		}
		if string(out.Error.Param) != "null" || string(out.Error.Code) != `"`+c.kind+`"` {
			t.Errorf("%d: param=%s code=%s", c.status, out.Error.Param, out.Error.Code)
		}
	}
	// Without a kind, code is null.
	rec := httptest.NewRecorder()
	if err := WriteClientError(rec, http.StatusBadRequest, "", "model is required"); err != nil {
		t.Fatal(err)
	}
	var out errFrame
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Error.Type != "invalid_request_error" || string(out.Error.Code) != "null" || out.Error.Message != "model is required" {
		t.Errorf("kindless error: %+v", out.Error)
	}
}

// The stream error is exactly one frame and nothing after it; the headers of
// the running stream are left alone.
func TestWriteClientStreamError(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "text/event-stream")
	if err := WriteClientStreamError(rec, http.StatusTooManyRequests, ir.ErrRateLimited, "slow down"); err != nil {
		t.Fatal(err)
	}
	want := `data: {"error":{"message":"slow down","type":"rate_limit_error","param":null,"code":"rate_limited"}}` + "\n\n"
	if got := rec.Body.String(); got != want {
		t.Errorf("body:\n got %q\nwant %q", got, want)
	}
	// The head of the running stream is left alone: no status line, no headers.
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "text/event-stream" || len(rec.Header()) != 1 {
		t.Errorf("a stream error must not touch the response head: code=%d headers=%v", rec.Code, rec.Header())
	}

	for _, c := range []struct {
		status int
		kind   string
		want   string
	}{
		{http.StatusUnauthorized, "invalid_key", `{"error":{"message":"m","type":"authentication_error","param":null,"code":"invalid_key"}}`},
		{http.StatusForbidden, "", `{"error":{"message":"m","type":"permission_error","param":null,"code":null}}`},
		{http.StatusInternalServerError, ir.ErrUpstream, `{"error":{"message":"m","type":"server_error","param":null,"code":"upstream_error"}}`},
		{0, ir.ErrRateLimited, `{"error":{"message":"m","type":"rate_limit_error","param":null,"code":"rate_limited"}}`},
		{0, ir.ErrQuota, `{"error":{"message":"m","type":"rate_limit_error","param":null,"code":"quota"}}`},
		{0, ir.ErrInvalidKey, `{"error":{"message":"m","type":"authentication_error","param":null,"code":"invalid_key"}}`},
		{0, "invalid_request", `{"error":{"message":"m","type":"invalid_request_error","param":null,"code":"invalid_request"}}`},
		{0, ir.ErrUpstream, `{"error":{"message":"m","type":"api_error","param":null,"code":"upstream_error"}}`},
	} {
		rec := httptest.NewRecorder()
		if err := WriteClientStreamError(rec, c.status, c.kind, "m"); err != nil {
			t.Fatal(err)
		}
		if got, want := rec.Body.String(), "data: "+c.want+"\n\n"; got != want {
			t.Errorf("status %d:\n got %q\nwant %q", c.status, got, want)
		}
	}
}

// golden stream files are pure data: lines — no "event:" prefixes anywhere.
func TestGoldenStreamShape(t *testing.T) {
	for _, name := range []string{"chat_stream.txt", "chat_tools_stream.txt"} {
		for _, ln := range strings.Split(string(load(t, name)), "\n") {
			if ln == "" || ln == "data: [DONE]" {
				continue
			}
			if !strings.HasPrefix(ln, "data: {") {
				t.Errorf("%s: unexpected line %q", name, ln)
			}
			var probe map[string]any
			if err := json.Unmarshal([]byte(ln[len("data: "):]), &probe); err != nil {
				t.Errorf("%s: bad JSON line: %v", name, err)
			}
		}
	}
}
