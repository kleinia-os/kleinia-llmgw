package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"kleinia.io/llmgw/internal/ir"
	"kleinia.io/llmgw/internal/router"
	"kleinia.io/llmgw/internal/store"
)

type serveParams struct {
	cc      ClientCodec
	format  string
	key     store.Key
	req     ir.Request
	body    []byte // the client's original JSON, forwarded as-is for same-protocol calls
	session string
	reqID   string
	start   time.Time
	// degraded is true when the request is served by a source the router
	// does not prefer for its model: after an earlier source failed, or when
	// a preferred source is cooling and a lower-priority one takes the
	// request straight away.
	degraded bool
}

// attempt is the outcome of one upstream attempt.
type attempt struct {
	// done: the response is finished — a success, a terminal error, or a
	// failure after output began (it cannot be retried).
	done bool
	// closed: done because the client abandoned the request before any
	// payload byte; the response is still uncommitted and gets an explicit
	// 499 instead of an empty 200.
	closed bool
	ue     *ir.UpstreamError
}

// serve routes the request and runs every attempt: route → forward or
// translate → account. Sources are tried in the router's order; an attempt
// that fails before any payload byte moves on to the next source. When no
// source is left, the client sees the last attempt's real error — never a
// "model not found" invented by the retry bookkeeping.
func (s *Server) serve(w http.ResponseWriter, r *http.Request, p serveParams) {
	exclude := map[int64]bool{}
	var last *ir.UpstreamError
	var untranslatable error
	preferred, routed := s.rt.PreferredPriority(p.req.Model)
	for n := 0; n <= s.cfg.RetryFallbacks; n++ {
		src, err := s.rt.PickExcluding(p.req.Model, p.session, exclude)
		if err != nil {
			if n == 0 && errors.Is(err, router.ErrUnknownModel) && untranslatable == nil {
				p.cc.WriteErr(w, http.StatusNotFound, "model_not_found",
					fmt.Sprintf("no source provides model %q", p.req.Model))
				return
			}
			break
		}
		exclude[src.ID] = true
		uc, ok := s.up[src.Type]
		if !ok {
			log.Printf("server: source %q has unsupported type %q", src.Name, src.Type)
			s.rt.ReportFailure(src.ID)
			last = &ir.UpstreamError{Kind: ir.ErrUpstream, Status: http.StatusBadGateway,
				Message: "source " + src.Name + " has an unsupported type"}
			continue
		}
		if !sameProtocol(p.format, src.Type) && uc.Check != nil {
			if err := uc.Check(p.req); err != nil {
				untranslatable = err
				continue
			}
		}
		p.degraded = n > 0 || (routed && src.Priority < preferred)
		writeReqID(w, p.reqID)
		var a attempt
		if p.req.Stream {
			a = s.serveStream(w, r, uc, src, p)
		} else {
			a = s.serveOnce(w, r, uc, src, p)
		}
		if a.done {
			if a.closed {
				// A client that half-closed its side is still reading: tell it
				// why there is no answer (a fully closed socket discards this).
				p.cc.WriteErr(w, statusClientClosed, kindClientClosed,
					"the client closed the connection before the response was complete")
			}
			return
		}
		last = a.ue
	}
	switch {
	case last != nil:
		writeReqID(w, p.reqID)
		s.writeUpstreamError(w, p.cc, last)
	case untranslatable != nil:
		p.cc.WriteErr(w, http.StatusBadRequest, "invalid_request", untranslatable.Error())
	default:
		p.cc.WriteErr(w, http.StatusBadGateway, "upstream_error", "no candidate source could serve the request")
	}
}

// writeUpstreamError renders an upstream failure for the client. Problems
// with a source's own credentials or model list are the deployment's, not
// the client's: they surface as 502 with the upstream's explanation instead
// of borrowing a client-error status.
func (s *Server) writeUpstreamError(w http.ResponseWriter, cc ClientCodec, ue *ir.UpstreamError) {
	status, kind, msg := clientError(ue)
	if status == http.StatusTooManyRequests && ue.RetryAfterSec > 0 {
		w.Header().Set("Retry-After", itoa(ue.RetryAfterSec))
	}
	cc.WriteErr(w, status, kind, msg)
}

// clientError maps an upstream failure to the status, error code and
// message the client sees.
func clientError(ue *ir.UpstreamError) (status int, kind, msg string) {
	kind, msg = ue.Kind, ue.Message
	if kind == "" {
		kind = ir.ErrUpstream
	}
	switch ue.Status {
	case 0:
		status = http.StatusBadGateway
	case http.StatusUnauthorized, http.StatusForbidden:
		status = http.StatusBadGateway
		msg = "upstream rejected the gateway's credentials: " + msg
	case http.StatusNotFound:
		status = http.StatusBadGateway
		msg = "upstream rejected the request: " + msg
	default:
		status = ue.Status
	}
	return status, kind, msg
}

// upstreamFailure converts a failed upstream response into the error the
// ledger and the client see, keeping the upstream's status and Retry-After.
func upstreamFailure(resp *http.Response, uc UpstreamCodec, body []byte) *ir.UpstreamError {
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
	_, err := uc.ParseBody(body)
	var ue *ir.UpstreamError
	if errors.As(err, &ue) {
		if resp.StatusCode >= 400 {
			ue.Status = resp.StatusCode
		}
		ue.RetryAfterSec = retryAfter
		return ue
	}
	status := resp.StatusCode
	if status < 400 {
		status = http.StatusBadGateway
	}
	return &ir.UpstreamError{Kind: ir.ErrUpstream, Status: status,
		Message: "upstream returned " + resp.Status, RetryAfterSec: retryAfter}
}

// networkError is the ledger/client view of a transport failure. The
// transport's own text names the upstream address and stays in the log.
func networkError(err error) *ir.UpstreamError {
	log.Printf("server: upstream transport: %v", err)
	return &ir.UpstreamError{Kind: ir.ErrNetwork, Message: "upstream unreachable"}
}

// clientAbandoned reports whether the client went away before the response
// completed.
func clientAbandoned(r *http.Request) bool { return r.Context().Err() != nil }

// buildRequest creates the upstream request for one attempt: the client's
// body with its overlays when the protocols match, the translated request
// otherwise.
func buildRequest(ctx context.Context, uc UpstreamCodec, src *router.Source, p serveParams, forward, stream bool) (*http.Request, error) {
	model := src.Models[p.req.Model]
	if forward {
		return uc.BuildRaw(ctx, src.BaseURL, src.APIKey, model, p.body, stream)
	}
	return uc.Build(ctx, src.BaseURL, src.APIKey, model, p.req, stream)
}

// buildFailure is the error recorded when the upstream request cannot be
// built; it is never retryable (every source of that type would fail).
func buildFailure(err error) *ir.UpstreamError {
	log.Printf("server: build upstream request: %v", err)
	return &ir.UpstreamError{Kind: ir.ErrUpstream, Status: http.StatusBadGateway,
		Message: "cannot build the upstream request"}
}

// failed records a failed attempt. The client abandoning the request is
// neither an upstream failure nor retryable; any other failure before any
// payload byte counts against the source and may move on to the next one.
func (s *Server) failed(r *http.Request, src *router.Source, p serveParams, ue *ir.UpstreamError, latency time.Duration, u ir.Usage, stream bool) attempt {
	if ue.Kind == ir.ErrNetwork && clientAbandoned(r) {
		s.recordAttempt(p, src, u, latency, 0, statusClientClosed, kindClientClosed, stream)
		return attempt{done: true, closed: true}
	}
	s.rt.ReportFailure(src.ID)
	status := ue.Status
	if status == 0 {
		status = http.StatusBadGateway
	}
	s.recordAttempt(p, src, u, latency, 0, status, ue.Kind, stream)
	return attempt{ue: ue}
}

// serveOnce performs one non-streaming upstream attempt.
func (s *Server) serveOnce(w http.ResponseWriter, r *http.Request, uc UpstreamCodec, src *router.Source, p serveParams) attempt {
	forward := sameProtocol(p.format, src.Type)
	res, body, ue, latency := s.execUpstream(r, uc, src, p, forward)
	if ue != nil {
		return s.failed(r, src, p, ue, latency, ir.Usage{}, false)
	}
	s.rt.ReportSuccess(src.ID, p.session)
	if res.Model == "" {
		res.Model = src.Models[p.req.Model]
	}
	if forward {
		// Same protocol: the upstream body is the client's answer verbatim.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(body); err != nil {
			log.Printf("server: write response: %v", err)
		}
	} else if err := p.cc.WriteResp(w, res); err != nil {
		log.Printf("server: write response: %v", err)
	}
	s.recordAttempt(p, src, res.Usage, latency, 0, http.StatusOK, "", false)
	return attempt{done: true}
}

// execUpstream performs one complete non-streaming upstream call and returns
// the parsed response together with the raw body (what a forwarded call
// writes back).
func (s *Server) execUpstream(r *http.Request, uc UpstreamCodec, src *router.Source, p serveParams, forward bool) (ir.Response, []byte, *ir.UpstreamError, time.Duration) {
	start := time.Now()
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()
	hreq, err := buildRequest(ctx, uc, src, p, forward, false)
	if err != nil {
		return ir.Response{}, nil, buildFailure(err), 0
	}
	resp, err := s.httpc.Do(hreq)
	if err != nil {
		return ir.Response{}, nil, networkError(fmt.Errorf("%s: %w", src.Name, err)), time.Since(start)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return ir.Response{}, nil, networkError(fmt.Errorf("reading from %s: %w", src.Name, err)), time.Since(start)
	}
	latency := time.Since(start)
	if resp.StatusCode >= 400 {
		return ir.Response{}, nil, upstreamFailure(resp, uc, body), latency
	}
	res, err := uc.ParseBody(body)
	if err != nil {
		// A 2xx body that is not a completion is a broken upstream, not an
		// empty answer.
		var ue *ir.UpstreamError
		if errors.As(err, &ue) {
			if ue.Status < 400 {
				ue.Status = http.StatusBadGateway
			}
			return ir.Response{}, nil, ue, latency
		}
		log.Printf("server: upstream %s returned an unusable body: %v", src.Name, err)
		return ir.Response{}, nil, &ir.UpstreamError{Kind: ir.ErrUpstream,
			Status: http.StatusBadGateway, Message: "upstream returned an unusable response"}, latency
	}
	return res, body, nil, latency
}

// serveStream performs one streaming upstream attempt. A same-protocol
// stream is forwarded byte-for-byte while the server observes it; a
// translated stream is re-encoded from the observed events. The response
// status stays uncommitted until the first output, so a failure before that
// point still reaches the client as a real HTTP error.
func (s *Server) serveStream(w http.ResponseWriter, r *http.Request, uc UpstreamCodec, src *router.Source, p serveParams) attempt {
	forward := sameProtocol(p.format, src.Type)
	hreq, err := buildRequest(r.Context(), uc, src, p, forward, true)
	if err != nil {
		ue := buildFailure(err)
		s.recordAttempt(p, src, ir.Usage{}, 0, 0, ue.Status, ue.Kind, true)
		return attempt{ue: ue}
	}
	resp, err := s.httpc.Do(hreq)
	if err != nil {
		return s.failed(r, src, p, networkError(fmt.Errorf("%s: %w", src.Name, err)), time.Since(p.start), ir.Usage{}, true)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return s.failed(r, src, p, upstreamFailure(resp, uc, body), time.Since(p.start), ir.Usage{}, true)
	}
	return s.relayStream(w, r, uc, src, p, forward, resp)
}

// relay is the per-stream state of relayStream.
type relay struct {
	s       *Server
	w       http.ResponseWriter
	r       *http.Request
	uc      UpstreamCodec
	src     *router.Source
	p       serveParams
	forward bool
	acc     *streamAccountant
	enc     StreamEncoder // nil when forward
	// committed turns true with the first byte written to the client.
	committed bool
	// terminator is what still has to be written to close the last
	// forwarded SSE event ("" once it is closed), so that another event can
	// follow without merging into it.
	terminator string
	// pending buffers comment lines seen before the first data event, so
	// they are forwarded without committing the status early.
	pending []byte
	first   bool
	ttft    time.Duration
}

// relayStream copies the upstream stream to the client and accounts for it.
func (s *Server) relayStream(w http.ResponseWriter, r *http.Request, uc UpstreamCodec, src *router.Source, p serveParams, forward bool, resp *http.Response) attempt {
	rl := &relay{s: s, w: w, r: r, uc: uc, src: src, p: p, forward: forward,
		acc: newStreamAccountant(p.req), first: true}
	if !forward {
		rl.enc = p.cc.NewEnc(w)
	} else {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
	}
	parser := uc.NewParser()
	// The OpenAI usage chunk exists only because the gateway asked for it;
	// clients that did not ask must not see it.
	dropUsage := forward && src.Type == "openai" && !p.req.IncludeUsage
	fr := newSSEFramer(resp.Body)
	for {
		name, data, raw, err := fr.next()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				if clientAbandoned(r) {
					return rl.abandon()
				}
				return rl.fail(networkError(fmt.Errorf("stream from %s: %w", src.Name, err)))
			}
			break
		}
		if len(raw) == 0 {
			break
		}
		if data == "" {
			// A comment or blank line. Before the first data event nothing
			// may be committed yet; an empty remainder at EOF means the body
			// never became an event stream at all.
			if fr.eof && !rl.committed && len(rl.pending) == 0 && !isEventStreamFraming(raw) {
				return rl.notEventStream(resp, raw)
			}
			rl.pending = append(rl.pending, raw...)
			if fr.eof {
				break
			}
			continue
		}
		// The parser stays consulted past its terminal marker: an
		// OpenAI-compatible upstream sends the usage chunk after
		// finish_reason. Of what follows the marker only usage is kept —
		// nothing else belongs to the message — and a late usage event is
		// still handed to the encoders, which write their terminal event
		// when the stream closes.
		trailing := parser.Finished()
		evs, perr := parser.Event(name, data)
		if trailing {
			perr = nil
			kept := evs[:0]
			for _, ev := range evs {
				if ev.Kind == ir.EvUsage {
					kept = append(kept, ev)
				}
			}
			evs = kept
		}
		if perr != nil {
			return rl.fail(&ir.UpstreamError{Kind: ir.ErrUpstream, Status: http.StatusBadGateway,
				Message: "upstream sent a malformed stream event: " + perr.Error()})
		}
		var errEv *ir.StreamEvent
		for i := range evs {
			if evs[i].Kind == ir.EvError {
				errEv = &evs[i]
				break
			}
			rl.acc.feed(evs[i])
		}
		if rl.first {
			rl.ttft = time.Since(p.start)
			rl.first = false
		}
		if errEv != nil {
			ue := &ir.UpstreamError{Kind: errEv.ErrCode, Message: errEv.ErrMsg,
				Status: errEv.HTTPStatus}
			if ue.Kind == "" {
				ue.Kind = ir.ErrUpstream
			}
			if !rl.committed {
				// Nothing reached the client yet: for the caller this is the
				// same as an HTTP-level failure, so it takes that path (ledger
				// row, router health, next source).
				return rl.fail(ue)
			}
			// Output began, so the stream can only be ended. A forwarded
			// stream carries the upstream's own error frame: the client
			// speaks that protocol and reads it natively. A translated one is
			// re-encoded from the observed events, the error included.
			skip := !rl.forward
			if err := rl.write(raw, evs, skip); err != nil {
				return rl.abandon()
			}
			return rl.upstreamError(ue)
		}
		// An event that reaches the end of the body without its closing
		// blank line was never completed. Unless it is the stream's
		// terminal marker it is not passed on — a client that follows the
		// SSE rules discards it — and the stream is reported as cut off
		// after the loop.
		if fr.eof && eventTerminator(raw) != "" && !parser.Finished() {
			continue
		}
		skip := dropUsage && isUsageOnlyChunk(data)
		if err := rl.write(raw, evs, skip); err != nil {
			return rl.abandon()
		}
		if clientAbandoned(r) {
			return rl.abandon()
		}
	}
	if !parser.Finished() {
		return rl.fail(&ir.UpstreamError{Kind: ir.ErrUpstream, Status: http.StatusBadGateway,
			Message: "upstream stream ended before its completion marker"})
	}
	if !rl.forward {
		if err := rl.enc.Close(rl.acc.finish); err != nil {
			return rl.abandon()
		}
		rl.flush()
	} else if rl.terminator != "" {
		// The terminal marker arrived without its blank line: close it, so
		// the forwarded stream is a well-formed event stream.
		if _, err := io.WriteString(rl.w, rl.terminator); err != nil {
			return rl.abandon()
		}
		rl.terminator = ""
		rl.flush()
	}
	s.rt.ReportSuccess(src.ID, p.session)
	s.recordAttempt(p, src, rl.acc.finalUsage(), time.Since(p.start), rl.ttft, http.StatusOK, "", true)
	return attempt{done: true}
}

func (rl *relay) flush() {
	if f, ok := rl.w.(http.Flusher); ok {
		f.Flush()
	}
}

// write delivers one event to the client: the raw bytes for a forwarded
// stream (unless skip asks to drop a usage-only chunk), the re-encoded
// events for a translated one. Pending comment lines go out first.
func (rl *relay) write(raw []byte, evs []ir.StreamEvent, skip bool) error {
	if len(rl.pending) > 0 {
		if _, err := rl.w.Write(rl.pending); err != nil {
			return err
		}
		rl.pending = nil
	}
	if rl.forward {
		if !skip {
			if _, err := rl.w.Write(raw); err != nil {
				return err
			}
			rl.terminator = eventTerminator(raw)
		}
	} else {
		for _, ev := range evs {
			if err := rl.enc.Emit(ev); err != nil {
				return err
			}
		}
	}
	rl.committed = true
	rl.flush()
	return nil
}

// fail ends the stream with a failure: before any output it takes the
// normal error path (ledger row, router health, retry or HTTP error); after
// output began it appends the client protocol's in-band error event and
// records the failure.
func (rl *relay) fail(ue *ir.UpstreamError) attempt {
	if !rl.committed {
		return rl.s.failed(rl.r, rl.src, rl.p, ue, time.Since(rl.p.start), rl.acc.reported(), true)
	}
	status, kind, msg := clientError(ue)
	rl.clientStreamError(status, kind, msg)
	rl.s.rt.ReportFailure(rl.src.ID)
	rl.s.recordAttempt(rl.p, rl.src, rl.acc.reported(), time.Since(rl.p.start), rl.ttft, status, kind, true)
	return attempt{done: true}
}

// upstreamError records an in-band upstream error (an error frame inside an
// otherwise healthy stream) that the client has already been shown.
func (rl *relay) upstreamError(ue *ir.UpstreamError) attempt {
	status, kind, _ := clientError(ue)
	rl.s.rt.ReportFailure(rl.src.ID)
	rl.s.recordAttempt(rl.p, rl.src, rl.acc.reported(), time.Since(rl.p.start), rl.ttft, status, kind, true)
	return attempt{done: true}
}

// clientStreamError ends a stream that already carried output with an error
// event in the client's protocol. Nothing valid follows it.
func (rl *relay) clientStreamError(status int, kind, msg string) {
	if rl.forward {
		if rl.terminator != "" {
			// The last forwarded event was left open: close it, or the
			// error event would merge into it.
			_, _ = io.WriteString(rl.w, rl.terminator)
			rl.terminator = ""
		}
		_ = rl.p.cc.WriteStreamError(rl.w, status, kind, msg)
		return
	}
	if err := rl.enc.Emit(ir.StreamEvent{Kind: ir.EvError, ErrCode: kind, ErrMsg: msg,
		HTTPStatus: status}); err != nil {
		log.Printf("server: emit error event: %v", err)
	}
	rl.flush()
}

// abandon records a client that went away mid-stream: no upstream failure,
// nothing to retry. A client that only half-closed its side still reads, so
// the stream is ended with the protocol's error event rather than cut off.
func (rl *relay) abandon() attempt {
	rl.s.recordAttempt(rl.p, rl.src, rl.acc.reported(), time.Since(rl.p.start), rl.ttft,
		statusClientClosed, kindClientClosed, true)
	if rl.committed {
		rl.clientStreamError(statusClientClosed, kindClientClosed,
			"the client closed the connection before the response was complete")
	}
	return attempt{done: true}
}

// notEventStream handles a 200 response whose body is not an event stream:
// an error envelope served with the wrong status, or plain garbage.
func (rl *relay) notEventStream(resp *http.Response, head []byte) attempt {
	rest, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
	body := append(append([]byte(nil), head...), rest...)
	_, err := rl.uc.ParseBody(body)
	var ue *ir.UpstreamError
	if errors.As(err, &ue) {
		ue.Status = http.StatusBadGateway
	} else {
		log.Printf("server: upstream %s returned a non-stream body", rl.src.Name)
		ue = &ir.UpstreamError{Kind: ir.ErrUpstream, Status: http.StatusBadGateway,
			Message: "upstream did not return an event stream"}
	}
	return rl.s.failed(rl.r, rl.src, rl.p, ue, time.Since(rl.p.start), ir.Usage{}, true)
}

// eventTerminator returns what is missing to close the SSE event that ends
// with raw: nothing when its blank line is there, the line breaks that
// complete it otherwise.
func eventTerminator(raw []byte) string {
	switch {
	case bytes.HasSuffix(raw, []byte("\n\n")), bytes.HasSuffix(raw, []byte("\r\n\r\n")):
		return ""
	case bytes.HasSuffix(raw, []byte("\r\n")), bytes.HasSuffix(raw, []byte("\n")):
		return "\n"
	default:
		return "\n\n"
	}
}

// isEventStreamFraming reports whether raw uses SSE framing (field lines
// such as "event:", "id:", "retry:") without carrying any data yet.
func isEventStreamFraming(raw []byte) bool {
	for _, line := range strings.Split(strings.TrimRight(string(raw), "\r\n"), "\n") {
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		field, _, _ := strings.Cut(line, ":")
		switch field {
		case "event", "id", "retry":
		default:
			return false
		}
	}
	return true
}
