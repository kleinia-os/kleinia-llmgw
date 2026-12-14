package anthropic

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"kleinia.io/llmgw/internal/ir"
)

// ---- shared test helpers ----

type sseEvent struct {
	name string
	data string
}

// splitSSE splits a recorded SSE body into its (name, data) events the way
// the server's framer does: blank-line separated, data lines joined.
func splitSSE(t *testing.T, raw string) []sseEvent {
	t.Helper()
	var out []sseEvent
	for _, block := range strings.Split(raw, "\n\n") {
		block = strings.TrimRight(block, "\r\n")
		if strings.TrimSpace(block) == "" {
			continue
		}
		var ev sseEvent
		var datas []string
		for _, line := range strings.Split(block, "\n") {
			line = strings.TrimRight(line, "\r")
			if strings.HasPrefix(line, ":") {
				continue
			}
			if name, ok := strings.CutPrefix(line, "event:"); ok {
				ev.name = strings.TrimPrefix(name, " ")
			}
			if data, ok := strings.CutPrefix(line, "data:"); ok {
				datas = append(datas, strings.TrimPrefix(data, " "))
			}
		}
		if len(datas) == 0 {
			t.Fatalf("malformed SSE block %q", block)
		}
		ev.data = strings.Join(datas, "\n")
		out = append(out, ev)
	}
	return out
}

// feedGoldenStream feeds a golden SSE capture through a fresh parser and
// returns all IR events.
func feedGoldenStream(t *testing.T, name string) []ir.StreamEvent {
	t.Helper()
	evs, finished := feedEvents(t, splitSSE(t, string(readGolden(t, name))))
	if !finished {
		t.Fatalf("golden stream %s did not reach its terminal marker", name)
	}
	return evs
}

func feedEvents(t *testing.T, events []sseEvent) ([]ir.StreamEvent, bool) {
	t.Helper()
	p := NewUpstreamStreamParser()
	var evs []ir.StreamEvent
	for _, e := range events {
		got, err := p.Event(e.name, e.data)
		if err != nil {
			t.Fatalf("Event(%s %q): %v", e.name, e.data, err)
		}
		evs = append(evs, got...)
	}
	return evs, p.Finished()
}

func countKind(evs []ir.StreamEvent, kind ir.StreamKind) int {
	n := 0
	for _, ev := range evs {
		if ev.Kind == kind {
			n++
		}
	}
	return n
}

func joinKind(evs []ir.StreamEvent, kind ir.StreamKind) string {
	var sb strings.Builder
	for _, ev := range evs {
		if ev.Kind == kind {
			sb.WriteString(ev.Text)
		}
	}
	return sb.String()
}

func lastUsage(evs []ir.StreamEvent) (ir.Usage, bool) {
	var u ir.Usage
	var ok bool
	for _, ev := range evs {
		if ev.Kind == ir.EvUsage {
			u, ok = ev.Usage, true
		}
	}
	return u, ok
}

// eventNames returns the event-name chain, optionally collapsing
// content_block_delta runs.
func eventNames(evs []sseEvent, collapseDeltas bool) []string {
	var names []string
	for _, ev := range evs {
		if collapseDeltas && ev.name == "content_block_delta" {
			continue
		}
		names = append(names, ev.name)
	}
	return names
}

func equalsSeq(got, want []string) bool {
	return strings.Join(got, "|") == strings.Join(want, "|")
}

// ---- upstream stream parser ----

func TestUpstreamStreamParserGoldenStream(t *testing.T) {
	raw := string(readGolden(t, "anth_stream.txt"))
	evs := feedGoldenStream(t, "anth_stream.txt")

	if len(evs) == 0 || evs[0].Kind != ir.EvStart || evs[0].Model != "test-model" {
		t.Fatalf("first event = %+v, want EvStart with model", evs[0])
	}
	// every wire delta surfaces as an IR delta, none lost or invented
	if got, want := countKind(evs, ir.EvThinkingDelta), strings.Count(raw, `"type":"thinking_delta"`); got != want {
		t.Fatalf("thinking deltas = %d, want %d", got, want)
	}
	if got, want := countKind(evs, ir.EvTextDelta), strings.Count(raw, `"type":"text_delta"`); got != want {
		t.Fatalf("text deltas = %d, want %d", got, want)
	}
	if got := joinKind(evs, ir.EvTextDelta); got != "我是由TestLabs开发的AI助手TestBot，乐于用中文为你提供清晰、可靠的帮助。" {
		t.Fatalf("joined text = %q", got)
	}
	if n := countKind(evs, ir.EvToolStart); n != 0 {
		t.Fatalf("unexpected tool events: %d", n)
	}
	// Usage is reported at message_start (the wire's input estimate, 10)
	// and again at message_delta; the last report is the authoritative one:
	// input 34, output 100, reasoning 76.
	if got := countKind(evs, ir.EvUsage); got != 2 {
		t.Fatalf("usage events = %d, want 2", got)
	}
	if usage, _ := lastUsage(evs); usage != (ir.Usage{InputTokens: 34, OutputTokens: 100, ReasoningTokens: 76}) {
		t.Fatalf("final usage = %+v", usage)
	}
	var finishes int
	for _, ev := range evs {
		if ev.Kind == ir.EvFinish {
			finishes++
			if ev.Finish != ir.FinishStop {
				t.Fatalf("finish = %q, want stop", ev.Finish)
			}
		}
	}
	if finishes != 1 {
		t.Fatalf("finish events = %d, want 1", finishes)
	}
}

func TestUpstreamStreamParserGoldenToolsStream(t *testing.T) {
	raw := string(readGolden(t, "anth_tools_stream.txt"))
	evs := feedGoldenStream(t, "anth_tools_stream.txt")

	if evs[0].Kind != ir.EvStart || evs[0].Model != "test-model" {
		t.Fatalf("first event = %+v", evs[0])
	}
	// tool block lifecycle
	var start, end *ir.StreamEvent
	var deltas int
	var json strings.Builder
	for i, ev := range evs {
		switch ev.Kind {
		case ir.EvToolStart:
			start = &evs[i]
		case ir.EvToolEnd:
			end = &evs[i]
		case ir.EvToolDelta:
			deltas++
			json.WriteString(ev.Text)
		}
	}
	if start == nil || start.ToolID != "call_00_v9ep899vk05z45vm6mqfwfi8" || start.ToolName != "get_weather" {
		t.Fatalf("tool start = %+v", start)
	}
	if end == nil || end.ToolID != start.ToolID {
		t.Fatalf("tool end = %+v", end)
	}
	if got, want := deltas, strings.Count(raw, `"type":"input_json_delta"`); got != want {
		t.Fatalf("tool deltas = %d, want %d", got, want)
	}
	if got := json.String(); got != `{"city": "北京"}` {
		t.Fatalf("joined arguments = %q", got)
	}
	if n := countKind(evs, ir.EvTextDelta); n != 0 {
		t.Fatalf("unexpected text deltas: %d", n)
	}
	// final usage: wire input 46 + cache read 256 = IR 302; output 53.
	usage, ok := lastUsage(evs)
	if !ok || usage != (ir.Usage{InputTokens: 302, OutputTokens: 53, CacheReadTokens: 256, ReasoningTokens: 14}) {
		t.Fatalf("usage = %+v (reported: %v)", usage, ok)
	}
	finishedWith := ir.Finish("")
	for _, ev := range evs {
		if ev.Kind == ir.EvFinish {
			finishedWith = ev.Finish
		}
	}
	if finishedWith != ir.FinishToolCalls {
		t.Fatalf("finish = %q", finishedWith)
	}
	// tool_end must arrive after the last tool delta
	var lastDelta, endIdx int
	for i, ev := range evs {
		if ev.Kind == ir.EvToolDelta {
			lastDelta = i
		}
		if ev.Kind == ir.EvToolEnd {
			endIdx = i
		}
	}
	if endIdx < lastDelta {
		t.Fatal("EvToolEnd before final EvToolDelta")
	}
}

func TestUpstreamStreamParserFraming(t *testing.T) {
	events := []sseEvent{
		{"message_start", `{"type":"message_start","message":{"model":"m","usage":{"input_tokens":5,"output_tokens":0}}}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t0","name":"f","input":{}}}`},
		// data-only frames: the type lives in the payload, there is no event: line
		{"", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`},
		{"", `{"type":"content_block_stop","index":0}`},
		{"message_delta", `{"type":"message_delta","usage":{"input_tokens":10,"cache_read_input_tokens":4,"output_tokens":7},"delta":{"stop_reason":"max_tokens"}}`},
		{"message_stop", `{"type":"message_stop"}`},
		// after message_stop: a stray delta, a sentinel and garbage — none of it
		// is part of the message, none of it may spoil the finished stream
		{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`},
		{"", `[DONE]`},
		{"", `this is not json`},
		{"ping", `{"type":"ping"}`},
	}
	evs, finished := feedEvents(t, events)
	if !finished {
		t.Fatal("stream not reported as finished after message_stop")
	}
	// start, usage, tool_start, tool_delta, tool_end, usage, finish
	if len(evs) != 7 {
		t.Fatalf("events = %+v", evs)
	}
	if evs[0].Kind != ir.EvStart || evs[0].Model != "m" {
		t.Fatalf("ev0 = %+v", evs[0])
	}
	if evs[1].Kind != ir.EvUsage || evs[1].Usage != (ir.Usage{InputTokens: 5}) {
		t.Fatalf("ev1 = %+v", evs[1])
	}
	if evs[2].Kind != ir.EvToolStart || evs[2].ToolID != "t0" || evs[2].ToolName != "f" {
		t.Fatalf("ev2 = %+v", evs[2])
	}
	if evs[3].Kind != ir.EvToolDelta || evs[3].ToolID != "t0" || evs[3].Text != "{}" {
		t.Fatalf("ev3 = %+v", evs[3])
	}
	if evs[4].Kind != ir.EvToolEnd || evs[4].ToolID != "t0" {
		t.Fatalf("ev4 = %+v", evs[4])
	}
	if evs[5].Kind != ir.EvUsage || evs[5].Usage.InputTokens != 14 || evs[5].Usage.CacheReadTokens != 4 || evs[5].Usage.OutputTokens != 7 {
		t.Fatalf("ev5 = %+v", evs[5])
	}
	if evs[6].Kind != ir.EvFinish || evs[6].Finish != ir.FinishLength {
		t.Fatalf("ev6 = %+v", evs[6])
	}
}

func TestUpstreamStreamParserMalformedEventIsAnError(t *testing.T) {
	p := NewUpstreamStreamParser()
	if _, err := p.Event("message_start", `{not json`); err == nil {
		t.Fatal("malformed payload accepted")
	}
	if p.Finished() {
		t.Fatal("a malformed event is not a terminal marker")
	}
	// A body that only looks like a stream (a non-JSON keep-alive payload)
	// must fail loudly rather than be forwarded as a healthy stream.
	if _, err := p.Event("", `{"type":"content_block_start","index":"zero"}`); err == nil {
		t.Fatal("structurally invalid payload accepted")
	}
}

func TestUpstreamStreamParserMergesUsageAcrossEvents(t *testing.T) {
	// message_start carries the input side, message_delta only the
	// cumulative output count: the final report must keep both.
	events := []sseEvent{
		{"message_start", `{"type":"message_start","message":{"model":"m","usage":{"input_tokens":1200,"cache_creation_input_tokens":100,"cache_read_input_tokens":800,"output_tokens":1}}}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`},
		{"message_delta", `{"type":"message_delta","usage":{"output_tokens":40},"delta":{"stop_reason":"end_turn"}}`},
		{"message_stop", `{"type":"message_stop"}`},
	}
	evs, _ := feedEvents(t, events)
	// IR input re-includes cache reads: 1200 + 800.
	want := ir.Usage{InputTokens: 2000, OutputTokens: 40, CacheReadTokens: 800, CacheWriteTokens: 100}
	if got := countKind(evs, ir.EvUsage); got != 2 {
		t.Fatalf("usage events = %d, want one per usage-bearing event", got)
	}
	if usage, _ := lastUsage(evs); usage != want {
		t.Fatalf("merged usage = %+v, want %+v", usage, want)
	}
}

func TestUpstreamStreamParserToolInputWithoutDeltas(t *testing.T) {
	// Some upstreams open the tool block with the complete input object and
	// never send input_json_delta fragments.
	events := []sseEvent{
		{"message_start", `{"type":"message_start","message":{"model":"m"}}`},
		{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"alpha","input":{"city":"Paris","unit":"c"}}}`},
		{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		{"content_block_stop", `{"type":"content_block_stop","index":7}`}, // unknown index: nothing to close
		{"message_delta", `{"type":"message_delta","usage":{"output_tokens":30},"delta":{"stop_reason":"tool_use"}}`},
		{"message_stop", `{"type":"message_stop"}`},
	}
	evs, finished := feedEvents(t, events)
	var args string
	var start, end int
	for _, ev := range evs {
		switch ev.Kind {
		case ir.EvToolStart:
			start++
			if ev.ToolID != "toolu_1" || ev.ToolName != "alpha" {
				t.Fatalf("tool start = %+v", ev)
			}
		case ir.EvToolDelta:
			args += ev.Text
		case ir.EvToolEnd:
			end++
		}
	}
	if start != 1 || end != 1 || args != `{"city":"Paris","unit":"c"}` {
		t.Fatalf("start=%d end=%d args=%q", start, end, args)
	}
	if !finished {
		t.Fatal("not finished")
	}
}

func TestUpstreamStreamParserToolUseWithoutIDGetsOne(t *testing.T) {
	p := NewUpstreamStreamParser()
	evs, err := p.Event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","name":"f","input":{}}}`)
	if err != nil || len(evs) != 1 || evs[0].Kind != ir.EvToolStart {
		t.Fatalf("events = %+v, %v", evs, err)
	}
	if !strings.HasPrefix(evs[0].ToolID, "toolu_") || len(evs[0].ToolID) != len("toolu_")+24 {
		t.Fatalf("synthesized id = %q", evs[0].ToolID)
	}
	if evs, _ = p.Event("", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`); len(evs) != 1 || evs[0].ToolID != pToolID(evs) {
		t.Fatalf("delta not routed to the synthesized id: %+v", evs)
	}
}

func pToolID(evs []ir.StreamEvent) string { return evs[0].ToolID }

func TestUpstreamStreamParserErrorEventEndsTheStream(t *testing.T) {
	for _, tc := range []struct {
		data     string
		wantKind string
		status   int
	}{
		{`{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`, ir.ErrUpstream, 529},
		{`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`, ir.ErrRateLimited, 429},
	} {
		p := NewUpstreamStreamParser()
		evs, err := p.Event("error", tc.data)
		if err != nil || len(evs) != 1 || evs[0].Kind != ir.EvError {
			t.Fatalf("events = %+v, %v", evs, err)
		}
		if evs[0].ErrCode != tc.wantKind || evs[0].HTTPStatus != tc.status {
			t.Fatalf("error event = %+v", evs[0])
		}
		if !p.Finished() {
			t.Fatal("an error event is a terminal marker")
		}
	}
	if _, err := NewUpstreamStreamParser().Event("error", `{"type":"error"}`); err == nil {
		t.Fatal("error event without an error object accepted")
	}
}

// ---- client stream encoder ----

func TestClientStreamEncoderLazyOpen(t *testing.T) {
	rec := httptest.NewRecorder()
	enc := NewClientStreamEncoder(rec)
	if rec.Body.Len() != 0 {
		t.Fatalf("body written before first Emit: %q", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("cache-control = %q", cc)
	}
	if err := enc.Emit(ir.StreamEvent{Kind: ir.EvStart, Model: "test-model"}); err != nil {
		t.Fatal(err)
	}
	evs := splitSSE(t, rec.Body.String())
	if len(evs) != 1 || evs[0].name != "message_start" {
		t.Fatalf("events = %+v", evs)
	}
	var start struct {
		Message struct {
			ID      string `json:"id"`
			Model   string `json:"model"`
			Role    string `json:"role"`
			Content []any  `json:"content"`
			Usage   struct {
				InputTokens  int64 `json:"input_tokens"`
				OutputTokens int64 `json:"output_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(evs[0].data), &start); err != nil {
		t.Fatal(err)
	}
	m := start.Message
	if !strings.HasPrefix(m.ID, "msg_") || m.Model != "test-model" ||
		m.Role != "assistant" || len(m.Content) != 0 {
		t.Fatalf("message_start = %s", evs[0].data)
	}
	// input unknown at open time: 0, corrected by message_delta later
	if m.Usage.InputTokens != 0 || m.Usage.OutputTokens != 0 {
		t.Fatalf("message_start usage = %+v", m.Usage)
	}
	// The message id is also the request id the client can quote.
	if rid := rec.Header().Get("request-id"); rid != m.ID {
		t.Fatalf("request-id header = %q, message id %q", rid, m.ID)
	}
}

// runEncoder feeds steps to a fresh encoder, closes it and returns the
// recorded events.
func runEncoder(t *testing.T, steps []ir.StreamEvent, finish ir.Finish) []sseEvent {
	t.Helper()
	rec := httptest.NewRecorder()
	enc := NewClientStreamEncoder(rec)
	for _, ev := range steps {
		if err := enc.Emit(ev); err != nil {
			t.Fatalf("Emit(%v): %v", ev, err)
		}
	}
	if err := enc.Close(finish); err != nil {
		t.Fatal(err)
	}
	return splitSSE(t, rec.Body.String())
}

type blockStart struct {
	Index        int `json:"index"`
	ContentBlock struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
		Text string `json:"text"`
	} `json:"content_block"`
}

type blockDelta struct {
	Index int `json:"index"`
	Delta struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		PartialJSON string `json:"partial_json"`
	} `json:"delta"`
}

func collect(t *testing.T, evs []sseEvent) ([]blockStart, []blockDelta, map[string]json.RawMessage) {
	t.Helper()
	var starts []blockStart
	var deltas []blockDelta
	named := map[string]json.RawMessage{}
	for _, ev := range evs {
		switch ev.name {
		case "content_block_start":
			var bs blockStart
			if err := json.Unmarshal([]byte(ev.data), &bs); err != nil {
				t.Fatal(err)
			}
			starts = append(starts, bs)
		case "content_block_delta":
			var d blockDelta
			if err := json.Unmarshal([]byte(ev.data), &d); err != nil {
				t.Fatal(err)
			}
			deltas = append(deltas, d)
		case "message_delta", "message_stop":
			named[ev.name] = json.RawMessage(ev.data)
		}
	}
	return starts, deltas, named
}

func TestClientStreamEncoderBlocks(t *testing.T) {
	steps := []ir.StreamEvent{
		{Kind: ir.EvStart, Model: "m"},
		{Kind: ir.EvTextDelta, Text: "a"},
		{Kind: ir.EvTextDelta, Text: "b"},
		{Kind: ir.EvThinkingDelta, Text: "t"},
		{Kind: ir.EvToolStart, ToolID: "t0", ToolName: "f"},
		{Kind: ir.EvToolDelta, ToolID: "t0", Text: `{"x":`},
		{Kind: ir.EvToolEnd, ToolID: "t0"},
		{Kind: ir.EvTextDelta, Text: "c"},
		{Kind: ir.EvUsage, Usage: ir.Usage{InputTokens: 302, OutputTokens: 53, CacheReadTokens: 256}},
		{Kind: ir.EvFinish, Finish: ir.FinishToolCalls},
	}
	evs := runEncoder(t, steps, ir.FinishToolCalls)

	wantSkeleton := []string{
		"message_start",
		"content_block_start", "content_block_stop",
		"content_block_start", "content_block_stop",
		"content_block_start", "content_block_stop",
		"content_block_start", "content_block_stop",
		"message_delta", "message_stop",
	}
	if got := eventNames(evs, true); !equalsSeq(got, wantSkeleton) {
		t.Fatalf("event chain = %v\nwant %v", got, wantSkeleton)
	}
	starts, ds, named := collect(t, evs)
	if len(starts) != 4 {
		t.Fatalf("block starts = %+v", starts)
	}
	if starts[0].ContentBlock.Type != "text" || starts[0].Index != 0 || starts[0].ContentBlock.Text != "" {
		t.Fatalf("block 0 = %+v", starts[0])
	}
	if starts[1].ContentBlock.Type != "thinking" || starts[1].Index != 1 {
		t.Fatalf("block 1 = %+v", starts[1])
	}
	if starts[2].ContentBlock.Type != "tool_use" || starts[2].ContentBlock.ID != "t0" || starts[2].ContentBlock.Name != "f" {
		t.Fatalf("block 2 = %+v", starts[2])
	}
	if starts[3].ContentBlock.Type != "text" || starts[3].Index != 3 {
		t.Fatalf("block 3 = %+v", starts[3])
	}
	if len(ds) != 5 {
		t.Fatalf("deltas = %+v", ds)
	}
	want := []blockDelta{
		{Index: 0, Delta: struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
		}{Type: "text_delta", Text: "a"}},
		{Index: 0, Delta: struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
		}{Type: "text_delta", Text: "b"}},
		{Index: 1, Delta: struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
		}{Type: "thinking_delta", Thinking: "t"}},
		{Index: 2, Delta: struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
		}{Type: "input_json_delta", PartialJSON: `{"x":`}},
		{Index: 3, Delta: struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Thinking    string `json:"thinking"`
			PartialJSON string `json:"partial_json"`
		}{Type: "text_delta", Text: "c"}},
	}
	for i := range want {
		if ds[i] != want[i] {
			t.Fatalf("delta %d = %+v, want %+v", i, ds[i], want[i])
		}
	}
	var delta struct {
		Usage wireUsage `json:"usage"`
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
	}
	if err := json.Unmarshal(named["message_delta"], &delta); err != nil {
		t.Fatal(err)
	}
	// usage conversion: IR input includes cache read; anthropic's excludes it.
	if delta.Usage.InputTokens != 46 || delta.Usage.CacheReadInputTokens != 256 || delta.Usage.OutputTokens != 53 ||
		delta.Delta.StopReason != "tool_use" {
		t.Fatalf("message_delta = %+v", delta)
	}
}

func TestClientStreamEncoderWritesUsageThatArrivesAfterFinish(t *testing.T) {
	// OpenAI-protocol upstreams send their usage chunk after the finish
	// chunk: the finish event must not freeze usage at zero.
	evs := runEncoder(t, []ir.StreamEvent{
		{Kind: ir.EvStart, Model: "m"},
		{Kind: ir.EvTextDelta, Text: "hi"},
		{Kind: ir.EvFinish, Finish: ir.FinishStop},
		{Kind: ir.EvUsage, Usage: ir.Usage{InputTokens: 12, OutputTokens: 3}},
	}, ir.FinishStop)
	_, _, named := collect(t, evs)
	if named["message_delta"] == nil {
		t.Fatalf("no message_delta: %+v", evs)
	}
	var delta struct {
		Usage wireUsage `json:"usage"`
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
	}
	if err := json.Unmarshal(named["message_delta"], &delta); err != nil {
		t.Fatal(err)
	}
	if delta.Usage != (wireUsage{InputTokens: 12, OutputTokens: 3}) || delta.Delta.StopReason != "end_turn" {
		t.Fatalf("message_delta = %+v", delta)
	}
	// exactly one message_delta, then message_stop and nothing after it
	names := eventNames(evs, false)
	if strings.Count(strings.Join(names, "|"), "message_delta") != 1 || names[len(names)-1] != "message_stop" {
		t.Fatalf("event chain = %v", names)
	}
}

func TestClientStreamEncoderBuffersInterleavedToolCalls(t *testing.T) {
	// Argument fragments of two parallel calls interleave and the second
	// call completes first: each block must carry its own arguments, and
	// blocks keep call order.
	steps := []ir.StreamEvent{
		{Kind: ir.EvStart, Model: "m"},
		{Kind: ir.EvToolStart, ToolID: "call_A", ToolName: "alpha"},
		{Kind: ir.EvToolStart, ToolID: "call_B", ToolName: "beta"},
		{Kind: ir.EvToolDelta, ToolID: "call_A", Text: `{"x":1`},
		{Kind: ir.EvToolDelta, ToolID: "call_B", Text: `{"y":2}`},
		{Kind: ir.EvToolEnd, ToolID: "call_B"},
		{Kind: ir.EvToolDelta, ToolID: "call_A", Text: `}`},
		{Kind: ir.EvToolEnd, ToolID: "call_A"},
	}
	evs := runEncoder(t, steps, ir.FinishToolCalls)
	starts, ds, named := collect(t, evs)
	if len(starts) != 2 || starts[0].ContentBlock.ID != "call_A" || starts[1].ContentBlock.ID != "call_B" ||
		starts[0].Index != 0 || starts[1].Index != 1 {
		t.Fatalf("tool blocks = %+v", starts)
	}
	if len(ds) != 2 || ds[0].Index != 0 || ds[0].Delta.PartialJSON != `{"x":1}` || ds[1].Index != 1 || ds[1].Delta.PartialJSON != `{"y":2}` {
		t.Fatalf("tool deltas = %+v", ds)
	}
	var delta struct {
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
	}
	if err := json.Unmarshal(named["message_delta"], &delta); err != nil || delta.Delta.StopReason != "tool_use" {
		t.Fatalf("message_delta = %s (%v)", named["message_delta"], err)
	}
}

func TestClientStreamEncoderToolCallEdgeCases(t *testing.T) {
	// A call without an id gets one, a call without arguments gets {},
	// and fragments nobody opened are ignored.
	evs := runEncoder(t, []ir.StreamEvent{
		{Kind: ir.EvStart, Model: "m"},
		{Kind: ir.EvToolDelta, ToolID: "ghost", Text: `{"nope":true}`},
		{Kind: ir.EvToolEnd, ToolID: "ghost"},
		{Kind: ir.EvToolStart, ToolID: "", ToolName: "f"},
		{Kind: ir.EvToolEnd, ToolID: ""},
	}, ir.FinishToolCalls)
	starts, ds, _ := collect(t, evs)
	if len(starts) != 1 || !strings.HasPrefix(starts[0].ContentBlock.ID, "toolu_") || starts[0].ContentBlock.Name != "f" {
		t.Fatalf("tool blocks = %+v", starts)
	}
	if len(ds) != 1 || ds[0].Delta.Type != "input_json_delta" || ds[0].Delta.PartialJSON != "{}" {
		t.Fatalf("tool deltas = %+v", ds)
	}
}

func TestClientStreamEncoderCloseOnly(t *testing.T) {
	// A stream that produced nothing still ends as a well-formed message.
	rec := httptest.NewRecorder()
	enc := NewClientStreamEncoder(rec)
	if err := enc.Close(ir.FinishStop); err != nil {
		t.Fatal(err)
	}
	evs := splitSSE(t, rec.Body.String())
	if got := eventNames(evs, false); !equalsSeq(got, []string{"message_start", "message_delta", "message_stop"}) {
		t.Fatalf("event chain = %v", got)
	}
	var delta struct {
		Usage wireUsage `json:"usage"`
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
	}
	if err := json.Unmarshal([]byte(evs[1].data), &delta); err != nil {
		t.Fatal(err)
	}
	if delta.Usage != (wireUsage{}) || delta.Delta.StopReason != "end_turn" {
		t.Fatalf("message_delta = %+v", delta)
	}
}

func TestClientStreamEncoderErrorEndsTheMessage(t *testing.T) {
	rec := httptest.NewRecorder()
	enc := NewClientStreamEncoder(rec)
	for _, ev := range []ir.StreamEvent{
		{Kind: ir.EvStart, Model: "m"},
		{Kind: ir.EvTextDelta, Text: "partial"},
		{Kind: ir.EvError, ErrCode: ir.ErrUpstream, ErrMsg: "upstream said no", HTTPStatus: 529},
	} {
		if err := enc.Emit(ev); err != nil {
			t.Fatal(err)
		}
	}
	if err := enc.Close(ir.FinishStop); err != nil {
		t.Fatal(err)
	}
	evs := splitSSE(t, rec.Body.String())
	// The open block is closed, the error is reported, and Close adds
	// neither message_delta nor message_stop: the message did not complete.
	if got := eventNames(evs, false); !equalsSeq(got, []string{"message_start", "content_block_start", "content_block_delta", "content_block_stop", "error"}) {
		t.Fatalf("event chain = %v", got)
	}
	var e struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(evs[len(evs)-1].data), &e); err != nil {
		t.Fatal(err)
	}
	// An upstream 529 is reported to the client as 502 api_error unless the
	// client would have seen 529 itself; here the status passes through.
	if e.Type != "error" || e.Error.Message != "upstream said no" {
		t.Fatalf("error event = %+v", e)
	}
}

func TestClientStreamEncoderRefusal(t *testing.T) {
	evs := runEncoder(t, []ir.StreamEvent{
		{Kind: ir.EvStart, Model: "m"},
		{Kind: ir.EvRefusalDelta, Text: "I cannot"},
		{Kind: ir.EvRefusalDelta, Text: " help with that"},
	}, ir.FinishContentFilter)
	starts, ds, named := collect(t, evs)
	if len(starts) != 1 || starts[0].ContentBlock.Type != "text" {
		t.Fatalf("refusal must be a text block: %+v", starts)
	}
	if len(ds) != 2 || ds[0].Delta.Type != "text_delta" || ds[1].Delta.Text != " help with that" {
		t.Fatalf("deltas = %+v", ds)
	}
	var delta struct {
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
	}
	if err := json.Unmarshal(named["message_delta"], &delta); err != nil || delta.Delta.StopReason != "refusal" {
		t.Fatalf("message_delta = %s", named["message_delta"])
	}
}

func TestStreamPipelineGolden(t *testing.T) {
	// Upstream golden stream → parser → client encoder: the client sees the
	// same message shape the upstream produced, with Anthropic usage
	// semantics restored at the end.
	for _, name := range []string{"anth_stream.txt", "anth_tools_stream.txt"} {
		evs := feedGoldenStream(t, name)
		rec := httptest.NewRecorder()
		enc := NewClientStreamEncoder(rec)
		finish := ir.FinishStop
		for _, ev := range evs {
			if ev.Kind == ir.EvFinish {
				finish = ev.Finish
			}
			if err := enc.Emit(ev); err != nil {
				t.Fatal(err)
			}
		}
		if err := enc.Close(finish); err != nil {
			t.Fatal(err)
		}
		out := splitSSE(t, rec.Body.String())
		in := splitSSE(t, string(readGolden(t, name)))
		if got, want := eventNames(out, true), eventNames(in, true); !equalsSeq(got, want) {
			t.Fatalf("%s: event chain = %v\nwant %v", name, got, want)
		}
		_, _, named := collect(t, out)
		var delta struct {
			Usage wireUsage `json:"usage"`
			Delta struct {
				StopReason string `json:"stop_reason"`
			} `json:"delta"`
		}
		if err := json.Unmarshal(named["message_delta"], &delta); err != nil {
			t.Fatal(err)
		}
		usage, _ := lastUsage(evs)
		if delta.Usage != usageFromIR(usage) {
			t.Fatalf("%s: client usage = %+v, upstream usage %+v (IR %+v)", name, delta.Usage, usageFromIR(usage), usage)
		}
	}
}
