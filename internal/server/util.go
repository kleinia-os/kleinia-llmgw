package server

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

// maxBodyBytes caps every request body (LLM calls and count_tokens).
const maxBodyBytes = 32 << 20

// maxEventBytes caps one upstream SSE event (a single tool-call argument
// delta can be large, but not unbounded).
const maxEventBytes = 64 << 20

// maxErrorBodyBytes caps how much of a failed upstream body is read to
// extract an error envelope.
const maxErrorBodyBytes = 1 << 20

// statusClientClosed is recorded for requests the client abandoned before
// the response completed (it is never sent on the wire).
const statusClientClosed = 499

// kindClientClosed marks usage rows of abandoned requests.
const kindClientClosed = "client_closed"

// newReqID mints a per-request correlation id (audit log ↔ usage row ↔
// response header). Empty string means minting failed: no correlation is
// possible and writeReqID must stay silent.
func newReqID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return "req_" + hex.EncodeToString(b[:])
}

// ReqIDHeader carries the gateway's internal request id back to the caller
// so agenttrace spans can be reconciled 1:1 against usage rows (the value
// is exactly the usage.req_id / audit-log req_id, never an upstream id).
// It is set only where at least one usage row will exist — see serve.
const ReqIDHeader = "X-Kln-Req-Id"

// writeReqID exposes the correlation id on the response. An empty id (mint
// failure) writes nothing: clients fall back to session+time-window
// matching instead of correlating against a non-unique sentinel.
func writeReqID(w http.ResponseWriter, id string) {
	if id != "" {
		w.Header().Set(ReqIDHeader, id)
	}
}

// errBodyTooLarge is returned by readAll for a body above maxBodyBytes.
var errBodyTooLarge = errors.New("request body exceeds 32 MiB")

// readAll reads a request body up to maxBodyBytes. A larger body is an
// error (the caller answers 413) instead of being silently truncated into
// an unparseable prefix.
func readAll(r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		return nil, errors.New("reading the request body failed")
	}
	if len(b) > maxBodyBytes {
		return nil, errBodyTooLarge
	}
	return b, nil
}

func statusForRead(err error) int {
	if errors.Is(err, errBodyTooLarge) {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

func kindForRead(err error) string {
	if errors.Is(err, errBodyTooLarge) {
		return "request_too_large"
	}
	return "invalid_request"
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func itoa(n int) string { return strconv.Itoa(n) }

// estimateTokens is a crude local estimate used where no upstream number
// exists or cannot exist yet: roughly 1 token per 2 runes for CJK-heavy
// text, 1 per 4 for ASCII. Results derived from it are always marked
// Estimated.
func estimateTokens(s string) int {
	runes := utf8.RuneCountInString(s)
	if runes == 0 {
		return 0
	}
	ascii := 0
	for _, r := range s {
		if r < 0x80 {
			ascii++
		}
	}
	nonASCII := runes - ascii
	return (ascii+3)/4 + (nonASCII+1)/2
}

// parseRetryAfter reads an HTTP Retry-After header that carries a number of
// seconds (the HTTP-date form yields 0).
func parseRetryAfter(h string) int {
	n, err := strconv.Atoi(strings.TrimSpace(h))
	if err != nil || n < 1 || n > 86400 {
		return 0
	}
	return n
}

// sseFramer splits an upstream body into SSE events. next returns the
// event's name, its data lines joined with "\n", and raw: exactly the bytes
// the event occupied (comment lines included), so a forwarded stream can be
// written verbatim. A comment-only block comes back as an event without
// data.
type sseFramer struct {
	br  *bufio.Reader
	eof bool
}

func newSSEFramer(r io.Reader) *sseFramer {
	return &sseFramer{br: bufio.NewReaderSize(r, 64<<10)}
}

func (f *sseFramer) next() (name, data string, raw []byte, err error) {
	if f.eof {
		return "", "", nil, io.EOF
	}
	var event string
	var datas []string
	for {
		line, rerr := f.br.ReadBytes('\n')
		raw = append(raw, line...)
		if len(raw) > maxEventBytes {
			return "", "", nil, errors.New("upstream event exceeds 64 MiB")
		}
		// s is the line without its terminator; an unterminated last line at
		// EOF is still a line.
		s := strings.TrimRight(string(line), "\r\n")
		if s != "" && !strings.HasPrefix(s, ":") {
			field, value, _ := strings.Cut(s, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				event = value
			case "data":
				datas = append(datas, value)
			}
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				return "", "", nil, rerr
			}
			f.eof = true
			return event, strings.Join(datas, "\n"), raw, nil
		}
		if s == "" {
			return event, strings.Join(datas, "\n"), raw, nil
		}
	}
}

// isUsageOnlyChunk reports whether an OpenAI chat stream chunk carries only
// a usage object (the final chunk when stream_options.include_usage is set:
// an empty choices array by the OpenAI spelling, none at all from some
// compatible upstreams). Forwarded streams drop it when the client did not
// ask for usage, so clients keep seeing exactly what they would have seen
// upstream.
func isUsageOnlyChunk(data string) bool {
	var chunk struct {
		Choices json.RawMessage `json:"choices"`
		Usage   json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return false
	}
	if len(chunk.Usage) == 0 || string(chunk.Usage) == "null" {
		return false
	}
	choices := string(chunk.Choices)
	return choices == "" || choices == "[]" || choices == "null"
}
