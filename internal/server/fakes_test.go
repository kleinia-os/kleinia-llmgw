package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"kleinia.io/llmgw/internal/ir"
	"kleinia.io/llmgw/internal/pricer"
	"kleinia.io/llmgw/internal/router"
	"kleinia.io/llmgw/internal/store"
)

// ---- fake codecs ---------------------------------------------------------

// fakeEnc is a client stream encoder: every event becomes one SSE frame of
// its kind; Close adds [DONE] unless an error event already ended the
// stream, mirroring the real encoders' contract.
type fakeEnc struct {
	w      http.ResponseWriter
	failed bool
}

func (e *fakeEnc) Emit(ev ir.StreamEvent) error {
	if ev.Kind == ir.EvError {
		e.failed = true
	}
	fmt.Fprintf(e.w, "data: {\"kind\":%q}\n\n", ev.Kind)
	return nil
}

func (e *fakeEnc) Close(ir.Finish) error {
	if e.failed {
		return nil
	}
	io.WriteString(e.w, "data: [DONE]\n\n")
	return nil
}

// fakeParser turns the stub upstream's event payloads into IR events:
// "hi" is a text delta, "fin" the finish, "err" an in-band upstream error,
// "garbage" a parse failure, "[DONE]" a bare terminator. A JSON object is an
// in-band error when it carries an "error" member (status 529), otherwise it
// is inspected for a usage object.
type fakeParser struct{ finished bool }

func (p *fakeParser) Event(name, data string) ([]ir.StreamEvent, error) {
	switch data {
	case "hi":
		return []ir.StreamEvent{{Kind: ir.EvTextDelta, Text: "hi"}}, nil
	case "fin":
		p.finished = true
		return []ir.StreamEvent{{Kind: ir.EvFinish, Finish: ir.FinishStop}}, nil
	case "err":
		p.finished = true
		return []ir.StreamEvent{{Kind: ir.EvError, ErrCode: ir.ErrUpstream, ErrMsg: "upstream said no"}}, nil
	case "garbage":
		return nil, errors.New("not JSON")
	case "[DONE]":
		p.finished = true
		return nil, nil
	}
	var chunk struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Choices []json.RawMessage `json:"choices"`
		Usage   *struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return nil, errors.New("not JSON")
	}
	if chunk.Error != nil {
		p.finished = true
		return []ir.StreamEvent{{Kind: ir.EvError, ErrCode: ir.ErrUpstream,
			ErrMsg: chunk.Error.Message, HTTPStatus: 529}}, nil
	}
	if chunk.Usage != nil {
		return []ir.StreamEvent{{Kind: ir.EvUsage, Usage: ir.Usage{
			InputTokens: chunk.Usage.PromptTokens, OutputTokens: chunk.Usage.CompletionTokens}}}, nil
	}
	return nil, nil
}

func (p *fakeParser) Finished() bool { return p.finished }

func fakeClientCodec() ClientCodec {
	return ClientCodec{
		Parse: func(body []byte) (ir.Request, error) {
			var r struct {
				Model    string `json:"model"`
				Stream   bool   `json:"stream"`
				Messages []struct {
					Role    string          `json:"role"`
					Content json.RawMessage `json:"content"`
				} `json:"messages"`
				StreamOptions *struct {
					IncludeUsage bool `json:"include_usage"`
				} `json:"stream_options"`
			}
			if err := json.Unmarshal(body, &r); err != nil {
				return ir.Request{}, errors.New("body: must be a JSON object")
			}
			req := ir.Request{Model: r.Model, Stream: r.Stream,
				IncludeUsage: r.StreamOptions != nil && r.StreamOptions.IncludeUsage}
			for _, m := range r.Messages {
				var text string
				_ = json.Unmarshal(m.Content, &text)
				req.Messages = append(req.Messages, ir.Message{Role: ir.Role(m.Role),
					Content: []ir.Part{{Type: ir.PartText, Text: text}}})
			}
			return req, nil
		},
		WriteResp: func(w http.ResponseWriter, res ir.Response) error {
			writeJSON(w, http.StatusOK, map[string]string{"model": res.Model})
			return nil
		},
		NewEnc: func(w http.ResponseWriter) StreamEncoder { return &fakeEnc{w: w} },
		WriteErr: func(w http.ResponseWriter, status int, kind, msg string) error {
			writeJSON(w, status, map[string]string{"error": kind, "message": msg})
			return nil
		},
		WriteStreamError: func(w http.ResponseWriter, status int, kind, msg string) error {
			fmt.Fprintf(w, "data: {\"error\":%q,\"message\":%q,\"stream_error\":true}\n\n", kind, msg)
			return nil
		},
	}
}

// fakeUpstream is the stub upstream codec. ParseBody is canned per test;
// BuildRaw posts the client's body untouched so tests can see what a
// forwarded request carried.
type fakeUpstream struct {
	parse func([]byte) (ir.Response, error)
	check func(ir.Request) error
}

func (f fakeUpstream) codec() UpstreamCodec {
	return UpstreamCodec{
		Check: f.check,
		Build: func(ctx context.Context, baseURL, apiKey, model string, req ir.Request, stream bool) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, "POST", baseURL+"?translated=1", strings.NewReader("{}"))
		},
		BuildRaw: func(ctx context.Context, baseURL, apiKey, model string, body []byte, stream bool) (*http.Request, error) {
			// Same overlay a real codec applies: model and stream only.
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(body, &obj); err != nil {
				return nil, err
			}
			obj["model"], _ = json.Marshal(model)
			obj["stream"], _ = json.Marshal(stream)
			b, _ := json.Marshal(obj)
			return http.NewRequestWithContext(ctx, "POST", baseURL+"?forwarded=1", strings.NewReader(string(b)))
		},
		ParseBody: f.parse,
		NewParser: func() StreamParser { return &fakeParser{} },
	}
}

func okParse([]byte) (ir.Response, error) {
	return ir.Response{Model: "m1-up", Content: []ir.Part{{Type: ir.PartText, Text: "ok"}},
		FinishReason: ir.FinishStop, Usage: ir.Usage{InputTokens: 5, OutputTokens: 3}}, nil
}

func errParse([]byte) (ir.Response, error) {
	return ir.Response{}, &ir.UpstreamError{Kind: ir.ErrUpstream, Message: "bad input"}
}

// envelopeParse turns an OpenAI-style error body into its UpstreamError and
// fails on anything else, like the real codecs do.
func envelopeParse(body []byte) (ir.Response, error) {
	var env struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil || env.Error.Message == "" {
		return ir.Response{}, errors.New("not an error envelope")
	}
	return ir.Response{}, &ir.UpstreamError{Kind: ir.ErrUpstream, Message: env.Error.Message}
}

// ---- test rig ------------------------------------------------------------

// testRig is a wired Server over an in-memory store: fake client codecs for
// all three formats, one unlimited key, and a stub upstream HTTP server.
type testRig struct {
	t   *testing.T
	st  *store.Store
	rt  *router.Router
	srv *Server
	url string // gateway base URL
	up  string // stub upstream base URL
	key string // gateway key secret
}

type rigSource = store.Source

// rigOpt carries the non-default parts of a rig.
type rigOpt struct {
	cfg    Config
	dbPath string // "" = private in-memory database
	// clients replaces the fake client codecs (nil = fakes). It has to be
	// installed before the handler is built: each route captures its codec.
	clients map[string]ClientCodec
}

// newRig wires one "stubup" source (alias m1 → m1-up) in front of upstream.
func newRig(t *testing.T, upstream http.HandlerFunc, parse func([]byte) (ir.Response, error)) *testRig {
	t.Helper()
	return newRigOpt(t, rigOpt{}, map[string]UpstreamCodec{"stubup": fakeUpstream{parse: parse}.codec()},
		[]rigSource{{Name: "stub", Type: "stubup", Enabled: true}}, upstream)
}

func newRigWith(t *testing.T, ups map[string]UpstreamCodec, sources []rigSource, upstream http.HandlerFunc) *testRig {
	t.Helper()
	return newRigOpt(t, rigOpt{}, ups, sources, upstream)
}

func newRigWithCfg(t *testing.T, cfg Config, ups map[string]UpstreamCodec, sources []rigSource, upstream http.HandlerFunc) *testRig {
	t.Helper()
	return newRigOpt(t, rigOpt{cfg: cfg}, ups, sources, upstream)
}

// newRigOpt wires arbitrary upstream codecs and sources. A source without a
// base URL gets the stub upstream's URL; every source gets the m1 → m1-up
// mapping.
func newRigOpt(t *testing.T, opt rigOpt, ups map[string]UpstreamCodec, sources []rigSource, upstream http.HandlerFunc) *testRig {
	t.Helper()
	dbPath := opt.dbPath
	if dbPath == "" {
		dbPath = ":memory:"
	}
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	for _, src := range sources {
		if src.BaseURL == "" {
			src.BaseURL = up.URL
		}
		if _, err := st.AddSource(src, []store.ModelMapping{{Alias: "m1", UpstreamModel: "m1-up"}}); err != nil {
			t.Fatal(err)
		}
	}
	key, err := st.AddKey("rig", "*", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	price, err := pricer.LoadPrices("")
	if err != nil {
		t.Fatal(err)
	}
	rt := router.New(nil)
	srv := New(opt.cfg, st, rt, price)
	clients := opt.clients
	if clients == nil {
		clients = map[string]ClientCodec{}
		for _, f := range []string{"chat", "responses", "anthropic"} {
			clients[f] = fakeClientCodec()
		}
	}
	srv.SetCodecs(clients, ups)
	srv.RefreshSources()
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &testRig{t: t, st: st, rt: rt, srv: srv, url: ts.URL, up: up.URL, key: key.Key}
}

var reqIDRe = regexp.MustCompile(`^req_[0-9a-f]{16}$`)

// chat posts body to /v1/chat/completions with the rig key.
func (g *testRig) chat(body string) *http.Response {
	g.t.Helper()
	return g.post("/v1/chat/completions", body, g.key, nil)
}

// post sends body with an explicit key ("" sends no credentials) and extra
// headers to path.
func (g *testRig) post(path, body, key string, headers map[string]string) *http.Response {
	g.t.Helper()
	req, err := http.NewRequest("POST", g.url+path, strings.NewReader(body))
	if err != nil {
		g.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return g.do(req)
}

// get sends a credential-less GET to path.
func (g *testRig) get(path string) *http.Response {
	g.t.Helper()
	req, err := http.NewRequest("GET", g.url+path, nil)
	if err != nil {
		g.t.Fatal(err)
	}
	return g.do(req)
}

func (g *testRig) do(req *http.Request) *http.Response {
	g.t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func bodyOf(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func lastRows(t *testing.T, st *store.Store, n int) []store.UsageRow {
	t.Helper()
	rows, err := st.RecentUsage(n)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func rowsWithID(t *testing.T, st *store.Store, id string) []store.UsageRow {
	t.Helper()
	var mine []store.UsageRow
	for _, r := range lastRows(t, st, 100) {
		if r.ReqID == id {
			mine = append(mine, r)
		}
	}
	return mine
}

// sse writes one SSE event and flushes it.
func sse(w http.ResponseWriter, data string) {
	fmt.Fprintf(w, "data: %s\n\n", data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}
