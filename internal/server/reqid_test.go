package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"kleinia.io/llmgw/internal/ir"
)

// Req-id header tests. The contract under test:
// x-kln-req-id rides on every response that produced at least one usage
// row — success, terminal error and exhausted retries, stream and
// non-stream — and is absent on responses that produced none (auth, parse,
// ACL, quota and routing rejections), because agenttrace counts "req_id
// visible but no matching usage row" as a bypass call.

func TestReqIDHeaderNonStreamSuccess(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) }, okParse)
	resp := rig.chat(`{"model":"m1","messages":[{"role":"user","content":"x"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	hdr := resp.Header.Get(ReqIDHeader)
	if !reqIDRe.MatchString(hdr) {
		t.Fatalf("header %q does not match req_<16hex>", hdr)
	}
	rows := lastRows(t, rig.st, 1)
	if len(rows) != 1 || rows[0].ReqID != hdr {
		t.Fatalf("usage row req_id %v does not match header %q", rows, hdr)
	}
	if rows[0].Status != 200 || rows[0].Stream || rows[0].ErrorKind != "" {
		t.Fatalf("unexpected row %+v", rows[0])
	}
}

func TestReqIDHeaderStreamSuccess(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { sse(w, "hi"); sse(w, "fin") }, okParse)
	resp := rig.chat(`{"model":"m1","stream":true,"messages":[{"role":"user","content":"x"}]}`)
	// Headers must carry the id before any body byte is consumed.
	hdr := resp.Header.Get(ReqIDHeader)
	if !reqIDRe.MatchString(hdr) {
		t.Fatalf("stream response header %q does not match req_<16hex>", hdr)
	}
	if body := bodyOf(t, resp); !strings.Contains(body, "[DONE]") {
		t.Fatalf("stream body incomplete: %q", body)
	}
	rows := lastRows(t, rig.st, 1)
	if len(rows) != 1 || rows[0].ReqID != hdr || !rows[0].Stream {
		t.Fatalf("stream usage row %+v does not match header %q", rows, hdr)
	}
}

func TestReqIDHeaderTerminalUpstreamError(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusBadRequest)
	}, errParse)
	resp := rig.chat(`{"model":"m1","messages":[{"role":"user","content":"x"}]}`)
	if resp.StatusCode != 400 {
		t.Fatalf("status %d (want 400)", resp.StatusCode)
	}
	hdr := resp.Header.Get(ReqIDHeader)
	if !reqIDRe.MatchString(hdr) {
		t.Fatalf("terminal-error response missing valid header: %q", hdr)
	}
	rows := rowsWithID(t, rig.st, hdr)
	if len(rows) != 1 || rows[0].Status != 400 || rows[0].ErrorKind != ir.ErrUpstream {
		t.Fatalf("error usage row %+v does not match header %q", rows, hdr)
	}
	// A failed attempt carries no made-up token counts.
	if rows[0].In != 0 || rows[0].Out != 0 || rows[0].Estimated {
		t.Fatalf("failed attempt metered: %+v", rows[0])
	}
}

func TestReqIDHeaderRetryExhausted(t *testing.T) {
	// Two sources, both failing retryably: every attempt writes a usage row
	// sharing one req id, and the final error response still carries it.
	rig := newRigWith(t, map[string]UpstreamCodec{"stubup": fakeUpstream{parse: errParse}.codec()},
		[]rigSource{
			{Name: "stub0", Type: "stubup", Enabled: true, Priority: 2},
			{Name: "stub1", Type: "stubup", Enabled: true, Priority: 1},
		}, func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "boom", http.StatusInternalServerError)
		})
	resp := rig.chat(`{"model":"m1","messages":[{"role":"user","content":"x"}]}`)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status %d (want the upstream's 500)", resp.StatusCode)
	}
	hdr := resp.Header.Get(ReqIDHeader)
	if !reqIDRe.MatchString(hdr) {
		t.Fatalf("exhausted-retry response missing valid header: %q", hdr)
	}
	if mine := rowsWithID(t, rig.st, hdr); len(mine) != 2 {
		t.Fatalf("want 2 usage rows (one per attempt) with req id %s, got %d", hdr, len(mine))
	}
	// The fallback attempt is the degraded one.
	rows := rowsWithID(t, rig.st, hdr)
	if !rows[0].Degraded || rows[1].Degraded {
		t.Fatalf("degraded flags wrong: %+v", rows)
	}
}

func TestReqIDHeaderAbsentWithoutUsageRow(t *testing.T) {
	rig := newRig(t, func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("{}")) }, okParse)
	other, err := rig.st.AddKey("other", "m2", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		body    string
		key     string
		headers map[string]string
		want    int
	}{
		{"unknown model", `{"model":"nope"}`, rig.key, nil, 404},
		{"missing auth", `{"model":"m1"}`, "", nil, 401},
		{"bad key", `{"model":"m1"}`, "sk-kln-bogus", nil, 401},
		{"unparseable body", `{"model":`, rig.key, nil, 400},
		{"model outside allow-list", `{"model":"m1"}`, other.Key, nil, 403},
		{"oversized session id", `{"model":"m1"}`, rig.key, map[string]string{"x-kln-session": strings.Repeat("s", 129)}, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(lastRows(t, rig.st, 100))
			resp := rig.post("/v1/chat/completions", tc.body, tc.key, tc.headers)
			if resp.StatusCode != tc.want {
				t.Fatalf("status %d (want %d)", resp.StatusCode, tc.want)
			}
			if h := resp.Header.Get(ReqIDHeader); h != "" {
				t.Fatalf("rejection carried %s: %q — ids without a usage row read as bypass calls", ReqIDHeader, h)
			}
			if after := len(lastRows(t, rig.st, 100)); after != before {
				t.Fatalf("usage rows written for a rejected request: %d -> %d", before, after)
			}
		})
	}
}

func TestNewReqIDFormatAndWriteReqID(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		id := newReqID()
		if !reqIDRe.MatchString(id) {
			t.Fatalf("id %q does not match req_<16hex>", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
	rec := httptest.NewRecorder()
	writeReqID(rec, "")
	if got := rec.Header().Get(ReqIDHeader); got != "" {
		t.Fatalf("empty id must not write the header, got %q", got)
	}
	writeReqID(rec, "req_deadbeefdeadbeef")
	if got := rec.Header().Get(ReqIDHeader); got != "req_deadbeefdeadbeef" {
		t.Fatalf("header not written: %q", got)
	}
}
