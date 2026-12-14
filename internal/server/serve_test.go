package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"kleinia.io/llmgw/internal/ir"
	"kleinia.io/llmgw/internal/store"
)

const chatBody = `{"model":"m1","messages":[{"role":"user","content":"x"}]}`

// ---- error mapping -------------------------------------------------------

func TestRetryableFailureOnSingleSourceIsNotMaskedAs404(t *testing.T) {
	for _, status := range []int{500, 502, 503, 504, 429, 408} {
		rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"error":{"message":"upstream is down","type":"server_error"}}`, status)
		}, func([]byte) (ir.Response, error) {
			return ir.Response{}, &ir.UpstreamError{Kind: ir.ErrUpstream, Message: "upstream is down"}
		})
		resp := rig.chat(chatBody)
		if resp.StatusCode != status {
			t.Fatalf("upstream %d: client got %d, want the upstream's status (never a 404)", status, resp.StatusCode)
		}
		if body := bodyOf(t, resp); strings.Contains(body, "model_not_found") || !strings.Contains(body, "upstream is down") {
			t.Fatalf("upstream %d: wrong error body %s", status, body)
		}
	}
}

func TestStreamRetryableFailureKeepsUpstreamError(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "7")
		http.Error(w, `{"error":{"message":"slow down"}}`, http.StatusTooManyRequests)
	}, func([]byte) (ir.Response, error) {
		return ir.Response{}, &ir.UpstreamError{Kind: ir.ErrRateLimited, Message: "slow down"}
	})
	resp := rig.post("/v1/messages", `{"model":"m1","stream":true,"max_tokens":8,"messages":[{"role":"user","content":"x"}]}`, rig.key, nil)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("stream request got %d, want 429", resp.StatusCode)
	}
	if got := resp.Header.Get("Retry-After"); got != "7" {
		t.Fatalf("Retry-After = %q, want the upstream's 7", got)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("a stream that never started must be a JSON error, got %q", ct)
	}
}

func TestUpstreamCredentialAndModelFailuresAre502(t *testing.T) {
	for _, tc := range []struct {
		status        int
		wantInMessage string
	}{
		{http.StatusUnauthorized, "credentials"},
		{http.StatusForbidden, "credentials"},
		{http.StatusNotFound, "upstream rejected the request"},
	} {
		rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{}`, tc.status)
		}, errParse)
		resp := rig.chat(chatBody)
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("upstream %d: client got %d, want 502", tc.status, resp.StatusCode)
		}
		if body := bodyOf(t, resp); !strings.Contains(body, tc.wantInMessage) {
			t.Fatalf("upstream %d: message %q lacks %q", tc.status, body, tc.wantInMessage)
		}
		rows := lastRows(t, rig.st, 1)
		if rows[0].Status != tc.status {
			t.Fatalf("ledger must keep the upstream's status, got %+v", rows[0])
		}
	}
}

func TestNetworkFailureIsRetryableAndSanitized(t *testing.T) {
	// The higher-priority source is unreachable: the failure is retried on
	// the next source, which serves the request as a degraded attempt.
	rig := newRigWith(t, map[string]UpstreamCodec{"stubup": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{
			{Name: "dead", Type: "stubup", Enabled: true, Priority: 5, BaseURL: "http://127.0.0.1:1"},
			{Name: "live", Type: "stubup", Enabled: true, Priority: 1},
		},
		func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{"ok":true}`)) })
	resp := rig.chat(chatBody)
	if resp.StatusCode != 200 {
		t.Fatalf("got %d, want the fallback's 200", resp.StatusCode)
	}
	if !strings.Contains(bodyOf(t, resp), "m1-up") {
		t.Fatalf("fallback source did not serve the request")
	}
	rows := lastRows(t, rig.st, 2)
	var sawDegraded, sawNetwork bool
	for _, r := range rows {
		sawDegraded = sawDegraded || r.Degraded
		sawNetwork = sawNetwork || r.ErrorKind == ir.ErrNetwork
	}
	if !sawDegraded || !sawNetwork {
		t.Fatalf("want a network row plus a degraded success row, got %+v", rows)
	}
}

func TestUntranslatableRequestIs400WithoutUsageRow(t *testing.T) {
	ups := map[string]UpstreamCodec{"stubup": fakeUpstream{parse: okParse,
		check: func(ir.Request) error { return errors.New("cannot translate to the stub protocol: unsupported n > 1") }}.codec()}
	rig := newRigWith(t, ups, []rigSource{{Name: "stub", Type: "stubup", Enabled: true}},
		func(w http.ResponseWriter, _ *http.Request) { t.Error("untranslatable request reached the upstream") })
	resp := rig.chat(chatBody)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", resp.StatusCode)
	}
	var out struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(strings.NewReader(bodyOf(t, resp))).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Error != "invalid_request" || !strings.Contains(out.Message, "unsupported n > 1") {
		t.Fatalf("error should name the unsupported feature: %+v", out)
	}
	if rows := lastRows(t, rig.st, 10); len(rows) != 0 {
		t.Fatalf("untranslatable request produced usage rows: %+v", rows)
	}
	if h := resp.Header.Get(ReqIDHeader); h != "" {
		t.Fatalf("rejection carried a req id %q", h)
	}
}

// ---- forwarding ----------------------------------------------------------

func TestForwardedNonStreamIsVerbatim(t *testing.T) {
	var gotQuery, gotBody string
	rig := newRigWith(t, map[string]UpstreamCodec{"openai": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{{Name: "oai", Type: "openai", Enabled: true}},
		func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			gotQuery, gotBody = r.URL.RawQuery, string(b)
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":"chatcmpl-verbatim","object":"chat.completion","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"logprobs":"kept","usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`))
		})
	resp := rig.post("/v1/chat/completions",
		`{"model":"m1","messages":[{"role":"user","content":"x"}],"n":2,"logprobs":true,"service_tier":"auto","user":"u1"}`, rig.key, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("got %d", resp.StatusCode)
	}
	if gotQuery != "forwarded=1" {
		t.Fatalf("same-protocol call must use BuildRaw, got query %q", gotQuery)
	}
	// Everything but the model alias survives untouched.
	if !strings.Contains(gotBody, `"logprobs":true`) || !strings.Contains(gotBody, `"service_tier":"auto"`) ||
		!strings.Contains(gotBody, `"n":2`) || !strings.Contains(gotBody, `"user":"u1"`) || strings.Contains(gotBody, `"m1"`) {
		t.Fatalf("forwarded body altered: %s", gotBody)
	}
	body := bodyOf(t, resp)
	if !strings.Contains(body, `"logprobs":"kept"`) || !strings.Contains(body, "chatcmpl-verbatim") {
		t.Fatalf("upstream body must reach the client verbatim: %s", body)
	}
	if rows := lastRows(t, rig.st, 1); rows[0].In != 5 || rows[0].Out != 3 {
		t.Fatalf("forwarded call not accounted from the upstream body: %+v", rows[0])
	}
}

const usageChunk = `{"id":"c","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`
const roleChunk = `{"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`

func forwardedStreamRig(t *testing.T) *testRig {
	return newRigWith(t, map[string]UpstreamCodec{"openai": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{{Name: "oai", Type: "openai", Enabled: true}},
		func(w http.ResponseWriter, _ *http.Request) {
			sse(w, roleChunk)
			sse(w, "hi")
			sse(w, usageChunk)
			sse(w, "[DONE]")
		})
}

func TestForwardedStreamIsVerbatimAndHidesUnrequestedUsageChunk(t *testing.T) {
	rig := forwardedStreamRig(t)
	resp := rig.post("/v1/chat/completions", `{"model":"m1","stream":true,"messages":[]}`, rig.key, nil)
	body := bodyOf(t, resp)
	for _, want := range []string{roleChunk, "data: hi", "data: [DONE]"} {
		if !strings.Contains(body, want) {
			t.Fatalf("forwarded stream lacks %s: %s", want, body)
		}
	}
	if strings.Contains(body, usageChunk) {
		t.Fatalf("client did not ask for usage but received the usage chunk: %s", body)
	}
	if rows := lastRows(t, rig.st, 1); rows[0].In != 5 || rows[0].Out != 3 || rows[0].Status != 200 {
		t.Fatalf("forwarded stream not accounted: %+v", rows[0])
	}
}

func TestForwardedStreamKeepsRequestedUsageChunk(t *testing.T) {
	rig := forwardedStreamRig(t)
	resp := rig.post("/v1/chat/completions", `{"model":"m1","stream":true,"stream_options":{"include_usage":true},"messages":[]}`, rig.key, nil)
	if body := bodyOf(t, resp); !strings.Contains(body, usageChunk) {
		t.Fatalf("client asked for usage but the chunk was dropped: %s", body)
	}
}

// TestForwardedStreamHidesUsageChunkWithoutChoices covers the upstream that
// sends its usage chunk without a choices member: it is still the usage-only
// chunk, hidden unless the client asked for usage, and always accounted.
func TestForwardedStreamHidesUsageChunkWithoutChoices(t *testing.T) {
	const bareUsageChunk = `{"id":"c","object":"chat.completion.chunk","usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`
	bareRig := func() *testRig {
		return newRigWith(t, map[string]UpstreamCodec{"openai": fakeUpstream{parse: okParse}.codec()},
			[]rigSource{{Name: "oai", Type: "openai", Enabled: true}},
			func(w http.ResponseWriter, _ *http.Request) {
				sse(w, roleChunk)
				sse(w, bareUsageChunk)
				sse(w, "[DONE]")
			})
	}
	rig := bareRig()
	if body := bodyOf(t, rig.post("/v1/chat/completions", `{"model":"m1","stream":true,"messages":[]}`, rig.key, nil)); strings.Contains(body, bareUsageChunk) {
		t.Fatalf("client did not ask for usage but received the usage chunk: %s", body)
	}
	if rows := lastRows(t, rig.st, 1); rows[0].In != 5 || rows[0].Out != 3 {
		t.Fatalf("the usage chunk must still be accounted: %+v", rows[0])
	}
	rig = bareRig()
	if body := bodyOf(t, rig.post("/v1/chat/completions", `{"model":"m1","stream":true,"stream_options":{"include_usage":true},"messages":[]}`, rig.key, nil)); !strings.Contains(body, bareUsageChunk) {
		t.Fatalf("client asked for usage but the chunk was dropped: %s", body)
	}
}

// TestUsageIsAccountedWithoutAPricer pins that the ledger does not depend on
// pricing: with no pricer the row is still written and its cost is unknown.
func TestUsageIsAccountedWithoutAPricer(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) }, okParse)
	rig.srv.price = nil
	if resp := rig.chat(`{"model":"m1","messages":[]}`); resp.StatusCode != 200 {
		t.Fatalf("got %d", resp.StatusCode)
	}
	rows := lastRows(t, rig.st, 1)
	if len(rows) != 1 || rows[0].In != 5 || rows[0].Out != 3 || rows[0].Cost != nil {
		t.Fatalf("want one row carrying the upstream's tokens and no cost, got %+v", rows)
	}
}

// ---- stream failures -----------------------------------------------------

func TestTruncatedTranslatedStreamEndsWithErrorNotSuccess(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { sse(w, "hi") }, okParse)
	resp := rig.chat(`{"model":"m1","stream":true,"messages":[]}`)
	body := bodyOf(t, resp)
	if !strings.Contains(body, `"kind":"error"`) || strings.Contains(body, "[DONE]") {
		t.Fatalf("a truncated stream must end with an error event and no [DONE]: %s", body)
	}
	rows := lastRows(t, rig.st, 1)
	if rows[0].Status != http.StatusBadGateway || rows[0].ErrorKind != ir.ErrUpstream {
		t.Fatalf("truncated stream recorded as %+v, want 502/upstream_error", rows[0])
	}
	for _, h := range rig.rt.Health() {
		if h.ConsecutiveFails != 1 {
			t.Fatalf("truncation must count against the source: %+v", rig.rt.Health())
		}
	}
}

func TestTruncatedForwardedStreamAppendsClientError(t *testing.T) {
	rig := newRigWith(t, map[string]UpstreamCodec{"openai": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{{Name: "oai", Type: "openai", Enabled: true}},
		func(w http.ResponseWriter, _ *http.Request) { sse(w, "hi") })
	resp := rig.post("/v1/chat/completions", `{"model":"m1","stream":true,"messages":[]}`, rig.key, nil)
	body := bodyOf(t, resp)
	if !strings.Contains(body, "data: hi") || !strings.Contains(body, `"stream_error":true`) {
		t.Fatalf("forwarded truncated stream must carry the partial output plus an error: %s", body)
	}
	if rows := lastRows(t, rig.st, 1); rows[0].Status != http.StatusBadGateway {
		t.Fatalf("truncated forwarded stream recorded as %+v", rows[0])
	}
}

func TestInBandUpstreamErrorEndsStreamAndIsRecorded(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { sse(w, "hi"); sse(w, "err"); sse(w, "hi") }, okParse)
	resp := rig.chat(`{"model":"m1","stream":true,"messages":[]}`)
	body := bodyOf(t, resp)
	if strings.Count(body, `"kind":"text_delta"`) != 1 || strings.Contains(body, "[DONE]") || !strings.Contains(body, `"kind":"error"`) {
		t.Fatalf("nothing may follow the error event: %s", body)
	}
	if rows := lastRows(t, rig.st, 1); rows[0].Status != http.StatusBadGateway || rows[0].ErrorKind != ir.ErrUpstream {
		t.Fatalf("in-band error recorded as %+v", rows[0])
	}
}

// inBandErrorFrame is an error frame an upstream sends inside a 200 stream.
const inBandErrorFrame = "event: error\ndata: {\"error\":{\"message\":\"overloaded\",\"type\":\"server_error\"}}\n\n"

func TestForwardedInBandErrorFrameReachesTheClient(t *testing.T) {
	rig := newRigWith(t, map[string]UpstreamCodec{"openai": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{{Name: "oai", Type: "openai", Enabled: true}},
		func(w http.ResponseWriter, _ *http.Request) {
			sse(w, roleChunk)
			io.WriteString(w, inBandErrorFrame)
			sse(w, "hi")
		})
	resp := rig.post("/v1/chat/completions", `{"model":"m1","stream":true,"messages":[]}`, rig.key, nil)
	body := bodyOf(t, resp)
	if !strings.Contains(body, roleChunk) || !strings.Contains(body, inBandErrorFrame) {
		t.Fatalf("the upstream's own error frame must end the forwarded stream: %q", body)
	}
	if strings.Contains(body, "data: hi") || strings.Contains(body, "[DONE]") || strings.Contains(body, "stream_error") {
		t.Fatalf("nothing may follow the error frame, and it must not be wrapped: %q", body)
	}
	if rows := lastRows(t, rig.st, 1); rows[0].Status != 529 || rows[0].ErrorKind != ir.ErrUpstream {
		t.Fatalf("in-band error recorded as %+v, want 529/upstream_error", rows[0])
	}
}

// A stream can be cut anywhere. Whatever reached the client must stay a
// well-formed event stream that ends in a complete error event: bytes of an
// unfinished event are never passed on (an SSE client discards them anyway).
func TestForwardedStreamCutMidLineEndsInACompleteErrorEvent(t *testing.T) {
	rig := newRigWith(t, map[string]UpstreamCodec{"openai": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{{Name: "oai", Type: "openai", Enabled: true}},
		func(w http.ResponseWriter, _ *http.Request) {
			sse(w, "hi")
			io.WriteString(w, `data: {"partial`) // the connection dies here
		})
	resp := rig.post("/v1/chat/completions", `{"model":"m1","stream":true,"messages":[]}`, rig.key, nil)
	body := bodyOf(t, resp)
	if !strings.HasPrefix(body, "data: hi\n\n") || strings.Contains(body, "partial") {
		t.Fatalf("the unfinished line must not reach the client: %q", body)
	}
	if rest := strings.TrimPrefix(body, "data: hi\n\n"); !strings.HasPrefix(rest, "data: {") || !strings.HasSuffix(rest, "}\n\n") {
		t.Fatalf("the error must be one complete event on its own: %q", rest)
	}
	if rows := lastRows(t, rig.st, 1); rows[0].Status != http.StatusBadGateway {
		t.Fatalf("ledger row %+v", rows[0])
	}
}

func TestForwardedStreamCutAfterALineEndsInACompleteErrorEvent(t *testing.T) {
	rig := newRigWith(t, map[string]UpstreamCodec{"openai": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{{Name: "oai", Type: "openai", Enabled: true}},
		func(w http.ResponseWriter, _ *http.Request) {
			sse(w, "hi")
			io.WriteString(w, "data: hi\n") // the closing blank line never came
		})
	resp := rig.post("/v1/chat/completions", `{"model":"m1","stream":true,"messages":[]}`, rig.key, nil)
	body := bodyOf(t, resp)
	if strings.Count(body, "data: hi") != 1 {
		t.Fatalf("an event is delivered only once its blank line arrived: %q", body)
	}
	if !strings.Contains(body, `"stream_error":true`) || !strings.HasSuffix(body, "}\n\n") {
		t.Fatalf("the error must be one complete event on its own: %q", body)
	}
}

func TestForwardedStreamTerminatorWithoutBlankLineIsClosed(t *testing.T) {
	rig := newRigWith(t, map[string]UpstreamCodec{"openai": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{{Name: "oai", Type: "openai", Enabled: true}},
		func(w http.ResponseWriter, _ *http.Request) {
			sse(w, "hi")
			io.WriteString(w, "data: [DONE]") // complete, only the blank line is missing
		})
	resp := rig.post("/v1/chat/completions", `{"model":"m1","stream":true,"messages":[]}`, rig.key, nil)
	if body := bodyOf(t, resp); body != "data: hi\n\ndata: [DONE]\n\n" {
		t.Fatalf("a complete stream must end with a closed terminal event: %q", body)
	}
	if rows := lastRows(t, rig.st, 1); rows[0].Status != 200 {
		t.Fatalf("ledger row %+v", rows[0])
	}
}

func TestTranslatedStreamCutMidLineEndsInACompleteErrorEvent(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
		sse(w, "hi")
		io.WriteString(w, `data: {"partial`)
	}, okParse)
	resp := rig.chat(`{"model":"m1","stream":true,"messages":[]}`)
	body := bodyOf(t, resp)
	if strings.Count(body, `"kind":"text_delta"`) != 1 || strings.Contains(body, "partial") ||
		strings.Count(body, `"kind":"error"`) != 1 || strings.Contains(body, "[DONE]") {
		t.Fatalf("a cut-off translated stream must end with the error event only: %q", body)
	}
}

func TestRequestTakenByALowerPrioritySourceIsDegraded(t *testing.T) {
	var primaryCalls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the primary fails: three times, until the router puts it
		// into cooldown. The fake codecs post to the base URL itself.
		if strings.HasPrefix(r.URL.Path, "/primary") && primaryCalls.Add(1) <= 3 {
			http.Error(w, `{"error":{"message":"down"}}`, http.StatusBadGateway)
			return
		}
		w.Write([]byte(`ok`))
	}))
	t.Cleanup(up.Close)
	base := func(name string) string { return up.URL + "/" + name }
	sources := func() []rigSource {
		return []rigSource{
			{Name: "first", Type: "openai", Enabled: true, Priority: 10, BaseURL: base("primary")},
			{Name: "second", Type: "openai", Enabled: true, BaseURL: base("fallback")},
		}
	}
	codec := map[string]UpstreamCodec{"openai": fakeUpstream{parse: okParse}.codec()}
	rig := newRigWith(t, codec, sources(), func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`x`)) })
	for i := 0; i < 3; i++ {
		rig.chat(chatBody)
	}
	// The primary cools down now: the fallback takes the request without
	// any failure inside this request — and still is not what the routing
	// prefers.
	rig.chat(chatBody)
	rows := lastRows(t, rig.st, 1)
	if len(rows) != 1 || rows[0].SourceName != "second" || !rows[0].Degraded {
		t.Fatalf("a request the lower-priority source takes while the preferred one cools must be recorded as degraded: %+v", rows)
	}
	// Without any failure the preferred source serving the request is the
	// normal case: not degraded.
	fresh := newRigWith(t, codec, sources(), func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`x`)) })
	fresh.chat(chatBody)
	if rows := lastRows(t, fresh.st, 1); len(rows) != 1 || rows[0].SourceName != "first" || rows[0].Degraded {
		t.Fatalf("served by the preferred source is not degraded: %+v", rows)
	}
}

func TestInBandErrorBeforeOutputIsAnHTTPErrorAndMovesToTheNextSource(t *testing.T) {
	rig := newRigWith(t, map[string]UpstreamCodec{"openai": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{
			{Name: "first", Type: "openai", Enabled: true, Priority: 10},
			{Name: "second", Type: "openai", Enabled: true},
		},
		func(w http.ResponseWriter, _ *http.Request) {
			sse(w, "err")
		})
	resp := rig.post("/v1/chat/completions", `{"model":"m1","stream":true,"messages":[]}`, rig.key, nil)
	// Both sources fail before any output: the client sees the upstream's
	// error as a real HTTP status, never a 200 that ends silently.
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("got %d, want 502", resp.StatusCode)
	}
	if body := bodyOf(t, resp); !strings.Contains(body, "upstream said no") || strings.Contains(body, "data:") {
		t.Fatalf("error body %q", body)
	}
	if rows := lastRows(t, rig.st, 2); len(rows) != 2 || rows[0].Status != http.StatusBadGateway || rows[1].Status != http.StatusBadGateway {
		t.Fatalf("each failed attempt needs its own ledger row: %+v", rows)
	}
}

func TestInBandErrorBeforeOutputIsRetriedOnTheNextSource(t *testing.T) {
	var calls atomic.Int32
	rig := newRigWith(t, map[string]UpstreamCodec{"openai": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{
			{Name: "first", Type: "openai", Enabled: true, Priority: 10},
			{Name: "second", Type: "openai", Enabled: true},
		},
		func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				sse(w, "err")
				return
			}
			sse(w, "hi")
			sse(w, "[DONE]")
		})
	resp := rig.post("/v1/chat/completions", `{"model":"m1","stream":true,"messages":[]}`, rig.key, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != 200 || !strings.Contains(body, "data: hi") || !strings.Contains(body, "[DONE]") {
		t.Fatalf("the next source must serve the stream: %d %q", resp.StatusCode, body)
	}
	rows := lastRows(t, rig.st, 2)
	if len(rows) != 2 || rows[0].SourceName != "second" || rows[0].Status != 200 || rows[1].Status != http.StatusBadGateway {
		t.Fatalf("ledger rows %+v, want the failed attempt then the served one", rows)
	}
}

func TestStreamRequestWithNonEventBodyIsAnHTTPError(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		ctype   string
		wantMsg string
	}{
		{"json error envelope", `{"error":{"message":"soft failure","type":"server_error"}}`, "application/json", "soft failure"},
		{"html", `<html><body>502 Bad Gateway</body></html>`, "text/html", "did not return an event stream"},
		{"empty", ``, "text/event-stream", "ended before its completion marker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.ctype)
				io.WriteString(w, tc.body)
			}, envelopeParse)
			resp := rig.chat(`{"model":"m1","stream":true,"messages":[]}`)
			if resp.StatusCode != http.StatusBadGateway {
				t.Fatalf("got %d, want 502 (never a 200 empty stream)", resp.StatusCode)
			}
			if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
				t.Fatalf("content type %q, want a JSON error", ct)
			}
			if body := bodyOf(t, resp); !strings.Contains(body, tc.wantMsg) {
				t.Fatalf("error body %s lacks %q", body, tc.wantMsg)
			}
			if rows := lastRows(t, rig.st, 1); rows[0].Status != http.StatusBadGateway {
				t.Fatalf("ledger row %+v", rows[0])
			}
		})
	}
}

func TestNonStreamBodyThatIsNotACompletionIs502(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(`{}`)) },
		func([]byte) (ir.Response, error) {
			return ir.Response{}, &ir.UpstreamError{Kind: ir.ErrUpstream, Message: `upstream body is not a message (type "")`}
		})
	resp := rig.chat(chatBody)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("got %d, want 502", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("content type %q", ct)
	}
}

func TestSSEFramer(t *testing.T) {
	body := ": keep-alive\r\n\r\nevent: message_start\r\ndata: {\"a\":1}\r\n\r\n" +
		"data: {\ndata: \"b\":2}\n\n" + "data: no-blank-line-at-eof"
	fr := newSSEFramer(strings.NewReader(body))
	var got [][3]string
	for {
		name, data, raw, err := fr.next()
		if err != nil {
			if err != io.EOF {
				t.Fatal(err)
			}
			break
		}
		got = append(got, [3]string{name, data, string(raw)})
	}
	want := [][3]string{
		{"", "", ": keep-alive\r\n\r\n"},
		{"message_start", `{"a":1}`, "event: message_start\r\ndata: {\"a\":1}\r\n\r\n"},
		{"", "{\n\"b\":2}", "data: {\ndata: \"b\":2}\n\n"},
		{"", "no-blank-line-at-eof", "data: no-blank-line-at-eof"},
	}
	if len(got) != len(want) {
		t.Fatalf("framed %d events, want %d: %q", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d:\n got %q\nwant %q", i, got[i], want[i])
		}
	}
}

// ---- client disconnects --------------------------------------------------

func TestClientAbandoningNonStreamRequestIsNotAnUpstreamFailure(t *testing.T) {
	// The stub upstream answers only once the gateway has given up on the
	// call, which is how the test learns that the upstream request was
	// cancelled together with the client's.
	canceled := make(chan struct{})
	rig := newRig(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // a real upstream consumes the request before answering
		select {
		case <-r.Context().Done():
			close(canceled)
		case <-time.After(5 * time.Second):
		}
		w.Write([]byte("{}"))
	}, okParse)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequest("POST", rig.url+"/v1/chat/completions", strings.NewReader(chatBody))
	req.Header.Set("Authorization", "Bearer "+rig.key)
	errc := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req.WithContext(ctx))
		if err == nil {
			resp.Body.Close()
		}
		errc <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-errc; err == nil {
		t.Fatal("client expected a cancelled request")
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream call kept running after the client left")
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(lastRows(t, rig.st, 1)) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	rows := lastRows(t, rig.st, 1)
	if len(rows) != 1 || rows[0].Status != statusClientClosed || rows[0].ErrorKind != kindClientClosed {
		t.Fatalf("abandoned request recorded as %+v", rows)
	}
	for _, h := range rig.rt.Health() {
		if h.ConsecutiveFails != 0 {
			t.Fatalf("a client leaving must not count against the source: %+v", rig.rt.Health())
		}
	}
}

func TestHalfClosingClientGetsAnExplicit499(t *testing.T) {
	// shutdown(SHUT_WR) after the request is an EOF for the server, which
	// Go reports as a cancelled request context: the upstream call is
	// aborted and the client, still reading, must not be handed an empty
	// 200 but an explicit status.
	rig := newRig(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(400 * time.Millisecond)
		w.Write([]byte("{}"))
	}, okParse)
	conn, err := net.Dial("tcp", strings.TrimPrefix(rig.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: gw\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		rig.key, len(chatBody), chatBody)
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != statusClientClosed || !strings.Contains(bodyOf(t, resp), kindClientClosed) {
		t.Fatalf("half-closing client got %d %s", resp.StatusCode, bodyOf(t, resp))
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(lastRows(t, rig.st, 1)) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if rows := lastRows(t, rig.st, 1); len(rows) != 1 || rows[0].Status != statusClientClosed {
		t.Fatalf("ledger row %+v", rows)
	}
}

func TestHalfClosingClientMidStreamGetsTheErrorEvent(t *testing.T) {
	rig := newRigWith(t, map[string]UpstreamCodec{"openai": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{{Name: "oai", Type: "openai", Enabled: true}},
		func(w http.ResponseWriter, r *http.Request) {
			sse(w, "hi")
			<-r.Context().Done() // the gateway cancels the upstream once the client leaves
		})
	conn, err := net.Dial("tcp", strings.TrimPrefix(rig.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	body := `{"model":"m1","stream":true,"messages":[]}`
	fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: gw\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s",
		rig.key, len(body), body)
	// The body reader undoes the chunked framing, so the test sees the
	// stream's lines and not the chunk sizes.
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("status line: %v %v", resp, err)
	}
	stream := bufio.NewReader(resp.Body)
	if line, err := stream.ReadString('\n'); err != nil || !strings.Contains(line, "data: hi") {
		t.Fatalf("first stream line %q, %v", line, err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	rest, err := io.ReadAll(stream)
	if err != nil || !strings.Contains(string(rest), `"stream_error":true`) {
		t.Fatalf("a half-closing client must still get the stream's error event: %q, %v", rest, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for len(lastRows(t, rig.st, 1)) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if rows := lastRows(t, rig.st, 1); len(rows) != 1 || rows[0].Status != statusClientClosed {
		t.Fatalf("ledger row %+v", rows)
	}
}

func TestClientAbandoningStreamIsRecordedAsClosed(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, r *http.Request) {
		sse(w, "hi")
		<-r.Context().Done() // hold the stream open until the gateway cancels it
	}, okParse)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequest("POST", rig.url+"/v1/chat/completions", strings.NewReader(`{"model":"m1","stream":true,"messages":[]}`))
	req.Header.Set("Authorization", "Bearer "+rig.key)
	resp, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(resp.Body)
	if line, err := br.ReadString('\n'); err != nil || !strings.Contains(line, `"text_delta"`) {
		t.Fatalf("first stream line %q, %v", line, err)
	}
	cancel()
	resp.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	for len(lastRows(t, rig.st, 1)) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	rows := lastRows(t, rig.st, 1)
	if len(rows) != 1 || rows[0].Status != statusClientClosed {
		t.Fatalf("abandoned stream recorded as %+v", rows)
	}
	for _, h := range rig.rt.Health() {
		if h.ConsecutiveFails != 0 {
			t.Fatalf("a client leaving must not count against the source: %+v", rig.rt.Health())
		}
	}
}

// ---- request validation --------------------------------------------------

func TestCredentialsAreCheckedBeforeTheBodyIsRead(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) }, okParse)
	resp := rig.post("/v1/chat/completions", `{"model":`, "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401 for a credential-less request regardless of its body", resp.StatusCode)
	}
}

func TestMissingModelIs400(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) }, okParse)
	if resp := rig.chat(`{"messages":[]}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", resp.StatusCode)
	}
}

func TestBodyOverCapIs413NotTruncatedJSON(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) }, okParse)
	padding := strings.Repeat("a", maxBodyBytes)
	resp := rig.post("/v1/chat/completions", `{"model":"m1","x":"`+padding+`"}`, rig.key, nil)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("got %d, want 413", resp.StatusCode)
	}
}

func TestBearerSchemeIsCaseInsensitive(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) }, okParse)
	resp := rig.post("/v1/chat/completions", chatBody, "", map[string]string{"Authorization": "bearer " + rig.key})
	if resp.StatusCode != 200 {
		t.Fatalf("lowercase bearer got %d", resp.StatusCode)
	}
}

func TestSessionHeaderIsValidatedAndRecorded(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) }, okParse)
	resp := rig.post("/v1/chat/completions", chatBody, rig.key, map[string]string{"x-kln-session": "abc-123"})
	if resp.StatusCode != 200 {
		t.Fatalf("got %d", resp.StatusCode)
	}
	if rows := lastRows(t, rig.st, 1); rows[0].Session != "abc-123" {
		t.Fatalf("session not recorded: %+v", rows[0])
	}
	for _, bad := range []string{"has space", "ident=admin\tin=9", strings.Repeat("s", 200)} {
		resp := rig.post("/v1/chat/completions", chatBody, rig.key, map[string]string{"x-kln-session": bad})
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("session %q accepted with %d", bad, resp.StatusCode)
		}
	}
}

// ---- unauthenticated surface --------------------------------------------

func TestModelsRequiresAKeyAndListsOnlyEnabledSources(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) }, okParse)
	if resp := rig.get("/v1/models"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("models without a key got %d, want 401", resp.StatusCode)
	}
	if _, err := rig.st.AddSource(store.Source{Name: "off", Type: "stubup", BaseURL: rig.up, APIKey: "k", Enabled: false},
		[]store.ModelMapping{{Alias: "off-alias", UpstreamModel: "x"}}); err != nil {
		t.Fatal(err)
	}
	rig.srv.RefreshSources()
	var listed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	resp := rig.do(mustRequest(t, "GET", rig.url+"/v1/models", rig.key))
	if err := json.NewDecoder(resp.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Data) != 1 || listed.Data[0].ID != "m1" {
		t.Fatalf("enabled aliases only, got %+v", listed.Data)
	}
}

func mustRequest(t *testing.T, method, url, key string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	return req
}

func TestCountTokensRequiresAKeyAndHonoursACL(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) }, okParse)
	resp := rig.post("/v1/messages/count_tokens", `{"model":"m1","messages":[{"role":"user","content":"hi"}]}`, "", nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("count_tokens without a key got %d, want 401", resp.StatusCode)
	}
	limited, err := rig.st.AddKey("limited", "other", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp := rig.post("/v1/messages/count_tokens", `{"model":"m1","messages":[]}`, limited.Key, nil); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("count_tokens outside the allow-list got %d, want 403", resp.StatusCode)
	}
	resp = rig.post("/v1/messages/count_tokens", `{"model":"m1","messages":[{"role":"user","content":"The quick brown fox jumps over the lazy dog. `+
		strings.Repeat("The quick brown fox jumps over the lazy dog. ", 39)+`"}]}`, rig.key, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("got %d", resp.StatusCode)
	}
	var out struct {
		InputTokens int64 `json:"input_tokens"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	// 40 × 10 tokens ≈ 400: the estimate counts text, not JSON syntax or base64.
	if out.InputTokens < 300 || out.InputTokens > 600 {
		t.Fatalf("input_tokens = %d, want roughly 400", out.InputTokens)
	}
	if rows := lastRows(t, rig.st, 10); len(rows) != 0 {
		t.Fatalf("count_tokens must not write usage rows: %+v", rows)
	}
}

func TestInternalUsageHonoursTokenAndRecent(t *testing.T) {
	rig := newRigWithCfg(t, Config{InternalToken: "t0k"},
		map[string]UpstreamCodec{"stubup": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{{Name: "stub", Type: "stubup", Enabled: true}},
		func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) })
	if resp := rig.get("/internal/usage"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without token got %d", resp.StatusCode)
	}
	for i := 0; i < 3; i++ {
		rig.chat(chatBody)
	}
	internal := func(query string) *http.Response {
		req := mustRequest(t, "GET", rig.url+"/internal/usage"+query, "")
		req.Header.Set("x-kln-internal", "t0k")
		return rig.do(req)
	}
	if resp := internal("?recent=abc"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("recent=abc got %d, want 400", resp.StatusCode)
	}
	resp := internal("?recent=2")
	var out struct {
		Recent []json.RawMessage `json:"recent"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if len(out.Recent) != 2 {
		t.Fatalf("recent=%d rows, want 2", len(out.Recent))
	}
}

// ---- identity and quota --------------------------------------------------

func TestSuspendedOrRevokedAidKeyIsRefusedNotUpgraded(t *testing.T) {
	rig := newRigWithCfg(t, Config{InternalToken: "t0k"},
		map[string]UpstreamCodec{"stubup": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{{Name: "stub", Type: "stubup", Enabled: true}},
		func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) })
	if _, err := rig.st.AddKey("agentdemo", "m2", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := rig.st.BindKeyAID("agentdemo", "4242"); err != nil {
		t.Fatal(err)
	}
	call := func() *http.Response {
		return rig.post("/v1/chat/completions", chatBody, "",
			map[string]string{"x-kln-internal": "t0k", "x-kln-aid": "4242"})
	}
	// Bound key: its allow-list (m2 only) applies, so m1 is refused.
	if resp := call(); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bound key: got %d, want 403", resp.StatusCode)
	}
	if err := rig.st.SetKeySuspended("agentdemo", true); err != nil {
		t.Fatal(err)
	}
	if resp := call(); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("suspended bound key: got %d, want 401 (never an unrestricted identity)", resp.StatusCode)
	}
	if err := rig.st.SetKeySuspended("agentdemo", false); err != nil {
		t.Fatal(err)
	}
	if err := rig.st.RevokeKey("agentdemo"); err != nil {
		t.Fatal(err)
	}
	if resp := call(); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked bound key: got %d, want 401", resp.StatusCode)
	}
	// An AID with no bound key keeps the synthetic identity.
	resp := rig.post("/v1/chat/completions", chatBody, "", map[string]string{"x-kln-internal": "t0k", "x-kln-aid": "9999"})
	if resp.StatusCode != 200 {
		t.Fatalf("unbound aid: got %d", resp.StatusCode)
	}
}

func TestQuotaReservesInFlightRequests(t *testing.T) {
	var hits atomic.Int32
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		time.Sleep(300 * time.Millisecond)
		w.Write([]byte("{}"))
	}, okParse)
	rpm := int64(3)
	k, err := rig.st.AddKey("rpm3", "*", &rpm, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	statuses := make(chan int, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp := rig.post("/v1/chat/completions", chatBody, k.Key, nil)
			io.Copy(io.Discard, resp.Body)
			statuses <- resp.StatusCode
		}()
	}
	wg.Wait()
	close(statuses)
	var ok, limited int
	for s := range statuses {
		switch s {
		case 200:
			ok++
		case http.StatusTooManyRequests:
			limited++
		default:
			t.Fatalf("unexpected status %d", s)
		}
	}
	if ok != 3 || limited != 9 || hits.Load() != 3 {
		t.Fatalf("rpm 3 under 12 parallel requests: %d ok, %d limited, %d upstream hits", ok, limited, hits.Load())
	}
}

func TestQuotaRetryAfterPointsAtTheRollingWindow(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) }, okParse)
	rpm := int64(2)
	k, err := rig.st.AddKey("rpm2", "*", &rpm, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if resp := rig.post("/v1/chat/completions", chatBody, k.Key, nil); resp.StatusCode != 200 {
			t.Fatalf("request %d got %d", i, resp.StatusCode)
		}
	}
	resp := rig.post("/v1/chat/completions", chatBody, k.Key, nil)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("got %d, want 429", resp.StatusCode)
	}
	ra := resp.Header.Get("Retry-After")
	if ra == "" || strings.TrimSpace(ra) == "0" {
		t.Fatalf("Retry-After %q must be positive", ra)
	}
	// The oldest counted request ages out 60s after it was recorded.
	var n int
	fmt.Sscanf(ra, "%d", &n)
	if n < 50 || n > 60 {
		t.Fatalf("Retry-After = %d, want 50..60 (the rolling window), not the wall-clock minute", n)
	}
}

func TestTokenQuotaRefusesOversizedRequestUpFront(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) }, okParse)
	tpm := int64(1000)
	k, err := rig.st.AddKey("tpm1k", "*", nil, &tpm, nil)
	if err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("word ", 2400) // ≈ 3000 tokens
	resp := rig.post("/v1/chat/completions", `{"model":"m1","messages":[{"role":"user","content":"`+big+`"}]}`, k.Key, nil)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("a 3000-token request against tpm 1000 got %d, want 429", resp.StatusCode)
	}
	if rows := lastRows(t, rig.st, 10); len(rows) != 0 {
		t.Fatalf("a refused request must not reach the ledger or the upstream: %+v", rows)
	}
}

// ---- source reload -------------------------------------------------------

func TestSourceEditsTakeEffectOnTheNextRequest(t *testing.T) {
	dbPath := t.TempDir() + "/state.db"
	rig := newRigOpt(t, rigOpt{dbPath: dbPath},
		map[string]UpstreamCodec{"stubup": fakeUpstream{parse: okParse}.codec()},
		[]rigSource{{Name: "stub", Type: "stubup", Enabled: true}},
		func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) })
	if resp := rig.chat(`{"model":"late-model","messages":[]}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown alias got %d, want 404", resp.StatusCode)
	}
	// Another connection, as llmgwctl uses: no timer tick is involved.
	other, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.AddSource(store.Source{Name: "late", Type: "stubup", BaseURL: rig.up, APIKey: "k", Enabled: true},
		[]store.ModelMapping{{Alias: "late-model", UpstreamModel: "late-up"}}); err != nil {
		t.Fatal(err)
	}
	resp := rig.chat(`{"model":"late-model","messages":[]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("new source not picked up on the next request: got %d", resp.StatusCode)
	}
}
