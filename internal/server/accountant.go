package server

import (
	"log"
	"strconv"
	"time"

	"kleinia.io/llmgw/internal/ir"
	"kleinia.io/llmgw/internal/router"
	"kleinia.io/llmgw/internal/store"
)

// streamAccountant accumulates what a stream actually delivered so usage can
// be recorded even when the upstream never reports usage.
type streamAccountant struct {
	alias   string
	reqText string

	usage    ir.Usage
	sawUsage bool
	finish   ir.Finish
	sawStop  bool
	text     []byte // everything generated: visible text, reasoning, refusals, tool arguments
}

func newStreamAccountant(req ir.Request) *streamAccountant {
	return &streamAccountant{alias: req.Model, reqText: req.Text()}
}

func (a *streamAccountant) feed(ev ir.StreamEvent) {
	switch ev.Kind {
	case ir.EvTextDelta, ir.EvThinkingDelta, ir.EvRefusalDelta, ir.EvToolDelta:
		a.text = append(a.text, ev.Text...)
	case ir.EvFinish:
		a.finish = ev.Finish
		a.sawStop = true
	case ir.EvUsage:
		// Upstreams report usage once at the end or cumulatively on every
		// chunk; in both cases the last event carries the final numbers.
		a.usage = ev.Usage
		a.sawUsage = true
	}
}

// reportedUsage returns the upstream's numbers when it reported any.
func (a *streamAccountant) reportedUsage() (ir.Usage, bool) {
	if a.sawUsage && (a.usage.InputTokens > 0 || a.usage.OutputTokens > 0) {
		return a.usage, true
	}
	return ir.Usage{}, false
}

// reported returns the upstream-reported usage so far and nothing when the
// upstream has not reported any: a failed or abandoned stream must not be
// charged estimated tokens.
func (a *streamAccountant) reported() ir.Usage {
	u, _ := a.reportedUsage()
	return u
}

// finalUsage returns upstream-reported usage when present, else a clearly
// marked local estimate over the whole request text and everything the
// stream generated.
func (a *streamAccountant) finalUsage() ir.Usage {
	if u, ok := a.reportedUsage(); ok {
		return u
	}
	return ir.Usage{
		InputTokens:  int64(estimateTokens(a.reqText)),
		OutputTokens: int64(estimateTokens(string(a.text))),
		Estimated:    true,
	}
}

// recordAttempt writes one usage row for one upstream attempt. u carries the
// upstream-reported numbers; a failed attempt has none and is recorded with
// zero tokens, so a broken upstream never eats a key's token quota.
func (s *Server) recordAttempt(p serveParams, src *router.Source, u ir.Usage,
	latency, ttft time.Duration, status int, errKind string, stream bool) {
	// The row is written whatever the pricing state: a server without a
	// pricer still accounts tokens and leaves the cost unknown.
	var cost *float64
	if s.price != nil {
		cost = s.price.Cost(p.req.Model, u)
	}
	row := store.UsageRow{
		ReqID: p.reqID, KeyID: p.key.ID, KeyName: p.key.Name, AID: p.key.AID,
		SourceID: src.ID, SourceName: src.Name,
		ClientFormat: p.format, ModelAlias: p.req.Model, UpstreamModel: src.Models[p.req.Model],
		In: u.InputTokens, Out: u.OutputTokens,
		CacheRead: u.CacheReadTokens, CacheWrite: u.CacheWriteTokens, Reasoning: u.ReasoningTokens,
		Cost:      cost,
		LatencyMS: millis(latency), TTFTMS: millis(ttft), Stream: stream, Status: status,
		Degraded: p.degraded, Session: p.session, ErrorKind: errKind, Estimated: u.Estimated,
	}
	row.TS = time.Now().UTC().Format(time.RFC3339Nano)
	if err := s.st.InsertUsage(row); err != nil {
		log.Printf("server: insert usage: %v", err)
	}
	auditLog(row)
}

// auditLog emits one journald-friendly structured line per request
// (greppable by KLEINIA_LLM_REQ). ReqID is the correlation key shared with
// the X-Kln-Req-Id response header and the usage table.
func auditLog(r store.UsageRow) {
	cost := "-"
	if r.Cost != nil {
		cost = strconv.FormatFloat(*r.Cost, 'f', -1, 64)
	}
	log.Printf("KLEINIA_LLM_REQ=1 req_id=%s ident=%s aid=%s source=%s model=%s via=%s "+
		"in=%d out=%d cache_read=%d cache_write=%d reasoning=%d cost=%s "+
		"latency_ms=%d ttft_ms=%d stream=%v status=%d degraded=%v session=%s err=%s estimated=%v",
		r.ReqID, r.KeyName, r.AID, r.SourceName, r.ModelAlias, r.ClientFormat,
		r.In, r.Out, r.CacheRead, r.CacheWrite, r.Reasoning, cost,
		r.LatencyMS, r.TTFTMS, r.Stream, r.Status, r.Degraded, r.Session, r.ErrorKind, r.Estimated)
}

func millis(d time.Duration) int64 {
	if d < 0 {
		return 0
	}
	return d.Milliseconds()
}
