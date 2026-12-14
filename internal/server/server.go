// Package server assembles the llmgw HTTP surface: auth → read → quota →
// route → translate-or-forward → account. It owns no wire-format logic; the
// wire formats live in internal/codec/* and are referenced through the small
// interfaces below so the server stays testable with fake codecs.
//
// A request whose client protocol equals the upstream protocol is forwarded
// (the body with only model/stream rewritten, the response verbatim); every
// other pairing is translated through ir.Request / ir.Response.
package server

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"kleinia.io/llmgw/internal/ir"
	"kleinia.io/llmgw/internal/pricer"
	"kleinia.io/llmgw/internal/quota"
	"kleinia.io/llmgw/internal/router"
	"kleinia.io/llmgw/internal/store"
)

// ClientCodec is the contract every client-side codec fulfils.
type ClientCodec struct {
	Parse     func(body []byte) (ir.Request, error)
	WriteResp func(w http.ResponseWriter, res ir.Response) error
	NewEnc    func(w http.ResponseWriter) StreamEncoder
	WriteErr  func(w http.ResponseWriter, status int, kind, msg string) error
	// WriteStreamError ends an in-flight client stream with the client
	// protocol's own in-band error event. Nothing may follow it.
	WriteStreamError func(w http.ResponseWriter, status int, kind, msg string) error
}

// StreamEncoder writes client-side SSE for translated streams. Constructing
// one must not commit the HTTP status: the first Emit or Close does.
type StreamEncoder interface {
	Emit(ev ir.StreamEvent) error
	Close(finish ir.Finish) error
}

// UpstreamCodec is the upstream-side contract.
type UpstreamCodec struct {
	// Check reports why req cannot be translated to this upstream protocol
	// (nil = it can). It is consulted only for translated requests, before
	// any upstream is contacted, so an untranslatable request is answered
	// with 400 and never produces a usage row.
	Check func(req ir.Request) error
	// Build creates the upstream request for a translated call.
	Build func(ctx context.Context, baseURL, apiKey, model string, req ir.Request, stream bool) (*http.Request, error)
	// BuildRaw creates the upstream request for a forwarded call: body is
	// the client's original JSON with only the fields the codec documents
	// as its own (model, stream, usage switch) rewritten.
	BuildRaw  func(ctx context.Context, baseURL, apiKey, model string, body []byte, stream bool) (*http.Request, error)
	ParseBody func(body []byte) (ir.Response, error)
	NewParser func() StreamParser
}

// StreamParser consumes upstream SSE events and yields IR events.
type StreamParser interface {
	// Event consumes one complete upstream SSE event: name is the event:
	// field ("" when absent), data joins the event's data: lines with "\n".
	//
	// The error result is for data that is not an event of the upstream
	// protocol at all (a cut-off or garbled frame); the parser is finished
	// from then on, and the server ends the stream with an error event of
	// its own instead of passing such bytes on. A failure the upstream
	// announces through a well-formed event is delivered as an EvError.
	Event(name, data string) ([]ir.StreamEvent, error)
	// Finished reports whether the stream's own terminal marker (or an
	// in-band error) has been seen; a stream that ends without it was
	// truncated.
	Finished() bool
}

// Config controls the server.
type Config struct {
	Addr           string
	RequestTimeout time.Duration // whole call, non-streaming
	StreamTimeout  time.Duration // whole call, streaming
	// RetryFallbacks is how many additional sources to try when an upstream
	// fails before the first byte of payload.
	RetryFallbacks int

	// InternalToken, when non-empty, authenticates the kernel agent
	// carrier's forwarded calls: a request bearing
	// "x-kln-internal: <token>" is attributed to the agent identity in
	// "x-kln-aid" (or the label in "x-kln-agent") without a gateway key.
	InternalToken string
	// AIDDailyDefault bounds AID-only identities without a bound key row
	// (nil = unlimited).
	AIDDailyDefault *int64

	// OnQuotaWarn, when set, is invoked synchronously whenever an allowed
	// request has consumed >=80% of the daily-token window; ident is
	// "key:<name>" or "aid:<aid>".
	OnQuotaWarn func(ident, window string, pct float64)
}

// Server is the llmgw daemon core.
type Server struct {
	cfg      Config
	st       *store.Store
	rt       *router.Router
	codec    map[string]ClientCodec   // by client format: chat|responses|anthropic
	up       map[string]UpstreamCodec // by source type: openai|openai-responses|anthropic
	price    *pricer.Pricer
	httpc    *http.Client
	inflight inflight

	refreshMu      sync.Mutex
	refreshVersion int64
}

// New builds a Server over an opened store and router.
func New(cfg Config, st *store.Store, rt *router.Router, price *pricer.Pricer) *Server {
	if cfg.RequestTimeout == 0 {
		cfg.RequestTimeout = 300 * time.Second
	}
	if cfg.StreamTimeout == 0 {
		cfg.StreamTimeout = 600 * time.Second
	}
	if cfg.RetryFallbacks == 0 {
		cfg.RetryFallbacks = 1
	}
	return &Server{
		cfg:   cfg,
		st:    st,
		rt:    rt,
		price: price,
		httpc: &http.Client{Timeout: cfg.StreamTimeout},
	}
}

// SetCodecs installs the codec wiring (client formats and upstream types).
func (s *Server) SetCodecs(clients map[string]ClientCodec, upstreams map[string]UpstreamCodec) {
	s.codec = clients
	s.up = upstreams
}

// Handler returns the fully-wired HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("POST /v1/chat/completions", s.handleLLM("chat"))
	mux.HandleFunc("POST /v1/responses", s.handleLLM("responses"))
	mux.HandleFunc("POST /v1/messages", s.handleLLM("anthropic"))
	mux.HandleFunc("POST /v1/messages/count_tokens", s.handleCountTokens)
	mux.HandleFunc("GET /internal/usage", s.handleInternalUsage)
	return mux
}

// handleInternalUsage serves the sys.llm carrier (internal token): usage
// aggregates and recent rows as JSON. Read-only, metadata only; `recent`
// limits the number of rows (1..500, default 20) so the reply fits the
// carrier's fixed-size buffer.
func (s *Server) handleInternalUsage(w http.ResponseWriter, r *http.Request) {
	if !s.internalAuthorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "internal token required"})
		return
	}
	recent := 20
	if v := r.URL.Query().Get("recent"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "recent must be an integer between 1 and 500"})
			return
		}
		recent = n
	}
	since := time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339Nano)
	byKey, byModel, bySource, byAid, err := s.st.SummarySince(since)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	rows, err := s.st.RecentUsage(recent)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"since": since, "by_key": byKey, "by_model": byModel,
		"by_source": bySource, "by_aid": byAid, "recent": rows,
	})
}

// handleModels lists the aliases served by enabled sources. It requires a
// gateway key: the catalog names the models a deployment pays for.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	cc, ok := s.codec["chat"]
	if !ok {
		http.Error(w, "no chat codec", http.StatusInternalServerError)
		return
	}
	if _, ok := s.authenticate(r, cc, w); !ok {
		return
	}
	s.maybeRefreshSources()
	set := map[string]bool{}
	for _, src := range s.rt.Sources() {
		if !src.Enabled {
			continue
		}
		for alias := range src.Models {
			set[alias] = true
		}
	}
	names := make([]string, 0, len(set))
	for a := range set {
		names = append(names, a)
	}
	sort.Strings(names)
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	out := make([]model, 0, len(names))
	for _, n := range names {
		out = append(out, model{ID: n, Object: "model", OwnedBy: "llmgw"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": out})
}

// handleCountTokens estimates the token count of an Anthropic Messages
// request locally (the official endpoint shape). It is a rough estimator
// over the request's text; it needs the same credentials and model ACL as a
// real call and honours the same body cap.
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	cc, ok := s.codec["anthropic"]
	if !ok {
		http.Error(w, "no anthropic codec", http.StatusInternalServerError)
		return
	}
	key, ok := s.authenticate(r, cc, w)
	if !ok {
		return
	}
	body, err := readAll(r)
	if err != nil {
		cc.WriteErr(w, statusForRead(err), kindForRead(err), err.Error())
		return
	}
	var req struct {
		Model    string          `json:"model"`
		Messages json.RawMessage `json:"messages"`
		System   json.RawMessage `json:"system"`
		Tools    json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		cc.WriteErr(w, http.StatusBadRequest, "invalid_request", "request body must be a JSON object")
		return
	}
	if req.Model != "" && !s.keyAllows(key, req.Model) {
		cc.WriteErr(w, http.StatusForbidden, "model_not_allowed",
			"key '"+key.Name+"' is not allowed to use model '"+req.Model+"'")
		return
	}
	n := 0
	for _, raw := range []json.RawMessage{req.Messages, req.System, req.Tools} {
		n += estimateTokens(textContent(raw))
	}
	writeJSON(w, http.StatusOK, map[string]int64{"input_tokens": int64(n)})
}

// textContent collects the natural-language strings of a request fragment:
// plain strings and the value of every "text" member, wherever they occur.
func textContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return ""
	}
	var b strings.Builder
	var walk func(any)
	walk = func(n any) {
		switch x := n.(type) {
		case string:
			b.WriteString(x)
			b.WriteByte('\n')
		case []any:
			for _, e := range x {
				walk(e)
			}
		case map[string]any:
			if t, ok := x["text"].(string); ok {
				b.WriteString(t)
				b.WriteByte('\n')
			}
			for k, e := range x {
				if k != "text" {
					walk(e)
				}
			}
		}
	}
	walk(v)
	return b.String()
}

// handleLLM is the shared pipeline for all three client formats. Credentials
// are checked before the body is read, so an unauthenticated caller cannot
// make the daemon buffer or parse anything.
func (s *Server) handleLLM(format string) http.HandlerFunc {
	cc, ok := s.codec[format]
	if !ok {
		panic("server: no codec registered for format " + format)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		key, ok := s.authenticate(r, cc, w)
		if !ok {
			return
		}
		body, err := readAll(r)
		if err != nil {
			cc.WriteErr(w, statusForRead(err), kindForRead(err), err.Error())
			return
		}
		req, err := cc.Parse(body)
		if err != nil {
			cc.WriteErr(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if req.Model == "" {
			cc.WriteErr(w, http.StatusBadRequest, "invalid_request", "model is required")
			return
		}
		session := r.Header.Get("x-kln-session")
		if err := validateSession(session); err != nil {
			cc.WriteErr(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if !s.keyAllows(key, req.Model) {
			cc.WriteErr(w, http.StatusForbidden, "model_not_allowed",
				"key '"+key.Name+"' is not allowed to use model '"+req.Model+"'")
			return
		}
		release, ok := s.checkQuota(key, req, cc, w)
		if !ok {
			return
		}
		defer release()
		s.maybeRefreshSources()
		s.serve(w, r, serveParams{
			cc: cc, format: format, key: key, req: req, body: body,
			session: session, start: start, reqID: newReqID(),
		})
	}
}

// internalAuthorized reports whether the request carries the shared secret.
func (s *Server) internalAuthorized(r *http.Request) bool {
	return s.cfg.InternalToken != "" &&
		subtle.ConstantTimeCompare([]byte(r.Header.Get("x-kln-internal")), []byte(s.cfg.InternalToken)) == 1
}

// authenticate resolves the caller's identity: either a gateway key (Bearer
// or x-api-key) or, when the request carries the sys.llm internal token, the
// kernel-attested agent identity in x-kln-aid / x-kln-agent (no gateway key
// needed — the kernel already attested the caller at the agentfs boundary).
//
// An AID whose bound key is suspended or revoked is refused: suspending a
// key must restrict its agent, never turn it into an unrestricted identity.
// A store failure is refused as well; only "no key is bound to this AID"
// yields the synthetic identity.
func (s *Server) authenticate(r *http.Request, cc ClientCodec, w http.ResponseWriter) (store.Key, bool) {
	if s.internalAuthorized(r) {
		aid := strings.TrimSpace(r.Header.Get("x-kln-aid"))
		name := strings.TrimSpace(r.Header.Get("x-kln-agent"))
		if aid == "" && name == "" {
			cc.WriteErr(w, http.StatusBadRequest, "invalid_request", "internal auth needs x-kln-aid or x-kln-agent")
			return store.Key{}, false
		}
		if aid != "" {
			k, err := s.st.FindKeyByAID(aid)
			switch {
			case err == nil:
				if !k.Enabled || k.Suspended {
					cc.WriteErr(w, http.StatusUnauthorized, "invalid_key",
						"the key bound to this agent identity is suspended or revoked")
					return store.Key{}, false
				}
				return k, true // agentd minted a bound key: inherit limits/ACL
			case errors.Is(err, sql.ErrNoRows):
				// no bound key: synthetic identity below
			default:
				log.Printf("server: find key by aid: %v", err)
				cc.WriteErr(w, http.StatusInternalServerError, "internal_error", "cannot resolve the agent identity")
				return store.Key{}, false
			}
		}
		if name == "" {
			name = "agent:" + aid
		}
		// An identity without an AID leaves no attribution in the ledger and
		// is therefore not metered; the daily default only bounds AIDs.
		var daily *int64
		if aid != "" {
			daily = s.cfg.AIDDailyDefault
		}
		return store.Key{Name: name, Enabled: true, Models: "*", AID: aid, DailyTokens: daily}, true
	}
	token := bearerToken(r)
	if token == "" {
		cc.WriteErr(w, http.StatusUnauthorized, "invalid_key", "missing API key")
		return store.Key{}, false
	}
	key, err := s.st.FindKey(token)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			log.Printf("server: find key: %v", err)
		}
		cc.WriteErr(w, http.StatusUnauthorized, "invalid_key", "unknown, suspended or revoked key")
		return store.Key{}, false
	}
	return key, true
}

// bearerToken extracts the gateway key from "Authorization: Bearer <key>"
// (the scheme is case-insensitive) or, when no bearer credentials are
// present, from "x-api-key".
func bearerToken(r *http.Request) string {
	if h := strings.TrimSpace(r.Header.Get("Authorization")); h != "" {
		scheme, rest, found := strings.Cut(h, " ")
		if found && strings.EqualFold(scheme, "bearer") {
			return strings.TrimSpace(rest)
		}
	}
	return strings.TrimSpace(r.Header.Get("x-api-key"))
}

// keyAllows applies the model allow-list of key to alias.
func (s *Server) keyAllows(key store.Key, alias string) bool {
	if key.Models == "*" {
		return true
	}
	for _, m := range strings.Split(key.Models, ",") {
		if strings.TrimSpace(m) == alias {
			return true
		}
	}
	return false
}

// maxSessionLen bounds x-kln-session: the value is echoed into the audit
// log, so it is limited to a short run of characters that cannot forge
// another log field.
const maxSessionLen = 128

func validateSession(session string) error {
	if len(session) > maxSessionLen {
		return fmt.Errorf("x-kln-session: longer than %d bytes", maxSessionLen)
	}
	for _, c := range session {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-' || c == ':') {
			return fmt.Errorf("x-kln-session: %q is not a sequence of letters, digits, '.', '_', '-' or ':'", session)
		}
	}
	return nil
}

// checkQuota admits the request against the key's live windows plus what it
// already has in flight, and reserves the request until release runs. A
// metering failure is refused (503) rather than waved through: quota that
// silently stops counting is worse than a visible error.
func (s *Server) checkQuota(key store.Key, req ir.Request, cc ClientCodec, w http.ResponseWriter) (func(), bool) {
	limits := quota.Limits{RPM: key.RPM, TPM: key.TPM, DailyTokens: key.DailyTokens}
	if limits.RPM == nil && limits.TPM == nil && limits.DailyTokens == nil {
		return func() {}, true
	}
	var used store.Window
	var err error
	switch {
	case key.ID != 0:
		used, err = s.st.KeyWindows(key.ID)
	case key.AID != "":
		used, err = s.st.AidWindows(key.AID)
	}
	if err != nil {
		log.Printf("server: quota windows: %v", err)
		cc.WriteErr(w, http.StatusServiceUnavailable, "internal_error", "cannot read quota windows")
		return nil, false
	}
	est := int64(estimateTokens(req.Text()))
	res := s.inflight.reserve(key, est)
	v := quota.Check(used, res, est, limits, time.Now())
	if !v.Allowed {
		s.inflight.release(key, est)
		w.Header().Set("Retry-After", itoa(v.RetryAfterSec))
		cc.WriteErr(w, http.StatusTooManyRequests, "rate_limited", v.Reason)
		return nil, false
	}
	s.warnQuota(key, used.Daily, res.Tokens+est)
	return func() { s.inflight.release(key, est) }, true
}

// warnQuota fires the >=80% soft-budget hook for the daily window.
func (s *Server) warnQuota(key store.Key, daily, pending int64) {
	if s.cfg.OnQuotaWarn == nil || key.DailyTokens == nil || *key.DailyTokens <= 0 {
		return
	}
	pct := float64(daily+pending) / float64(*key.DailyTokens)
	if pct < 0.8 {
		return
	}
	ident := "key:" + key.Name
	if key.ID == 0 && key.AID != "" {
		ident = "aid:" + key.AID
	}
	s.cfg.OnQuotaWarn(ident, "daily", pct)
}

// RefreshSources reloads source configuration from the store into the router.
func (s *Server) RefreshSources() {
	srcs, err := s.st.ListSources()
	if err != nil {
		log.Printf("server: refresh sources: %v", err)
		return
	}
	var rs []router.Source
	for _, src := range srcs {
		maps, err := s.st.SourceModels(src.ID)
		if err != nil {
			log.Printf("server: source %s models: %v", src.Name, err)
			continue
		}
		m := make(map[string]string, len(maps))
		for _, mm := range maps {
			m[mm.Alias] = mm.UpstreamModel
		}
		rs = append(rs, router.Source{
			ID: src.ID, Name: src.Name, Type: src.Type,
			BaseURL: src.BaseURL, APIKey: src.APIKey,
			Priority: src.Priority, Weight: src.Weight, Enabled: src.Enabled,
			Models: m,
		})
	}
	s.rt.Update(rs)
	if v, err := s.st.DataVersion(); err == nil {
		s.refreshMu.Lock()
		s.refreshVersion = v
		s.refreshMu.Unlock()
	}
}

// maybeRefreshSources reloads the router when another connection (llmgwctl,
// the D-Bus plane) has committed changes since the last reload, so source
// edits take effect on the next request instead of on a timer.
func (s *Server) maybeRefreshSources() {
	v, err := s.st.DataVersion()
	if err != nil {
		log.Printf("server: data version: %v", err)
		return
	}
	s.refreshMu.Lock()
	seen := s.refreshVersion
	s.refreshMu.Unlock()
	if v == seen {
		return
	}
	s.RefreshSources()
}

// sameProtocol reports whether a client request can be forwarded to an
// upstream of type typ without translation.
func sameProtocol(format, typ string) bool {
	switch format {
	case "chat":
		return typ == "openai"
	case "responses":
		return typ == "openai-responses"
	case "anthropic":
		return typ == "anthropic"
	}
	return false
}
