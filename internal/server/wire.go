package server

import (
	"net/http"

	"kleinia.io/llmgw/internal/codec/anthropic"
	"kleinia.io/llmgw/internal/codec/openaichat"
	"kleinia.io/llmgw/internal/codec/openairesponses"
)

// WireDefault returns the default codec wiring: client formats chat /
// responses / anthropic, upstream types openai (chat-completions transport),
// openai-responses (Responses transport) and anthropic (Messages transport).
// Each package implements both sides of its protocol, so a request whose
// client format equals the upstream type is forwarded by that same codec's
// BuildRaw and every other pairing is translated through the IR.
func WireDefault() (map[string]ClientCodec, map[string]UpstreamCodec) {
	clients := map[string]ClientCodec{
		"chat": {
			Parse:            openaichat.ParseClientRequest,
			WriteResp:        openaichat.WriteClientResponse,
			NewEnc:           func(w http.ResponseWriter) StreamEncoder { return openaichat.NewClientStreamEncoder(w) },
			WriteErr:         openaichat.WriteClientError,
			WriteStreamError: openaichat.WriteClientStreamError,
		},
		"responses": {
			Parse:            openairesponses.ParseClientRequest,
			WriteResp:        openairesponses.WriteClientResponse,
			NewEnc:           func(w http.ResponseWriter) StreamEncoder { return openairesponses.NewClientStreamEncoder(w) },
			WriteErr:         openairesponses.WriteClientError,
			WriteStreamError: openairesponses.WriteClientStreamError,
		},
		"anthropic": {
			Parse:            anthropic.ParseClientRequest,
			WriteResp:        anthropic.WriteClientResponse,
			NewEnc:           func(w http.ResponseWriter) StreamEncoder { return anthropic.NewClientStreamEncoder(w) },
			WriteErr:         anthropic.WriteClientError,
			WriteStreamError: anthropic.WriteClientStreamError,
		},
	}
	upstreams := map[string]UpstreamCodec{
		"openai": {
			Check:     openaichat.CheckCrossProtocol,
			Build:     openaichat.BuildUpstreamRequest,
			BuildRaw:  openaichat.BuildUpstreamRequestRaw,
			ParseBody: openaichat.ParseUpstreamBody,
			NewParser: func() StreamParser { return openaichat.NewUpstreamStreamParser() },
		},
		"openai-responses": {
			Check:     openairesponses.CheckCrossProtocol,
			Build:     openairesponses.BuildUpstreamRequest,
			BuildRaw:  openairesponses.BuildUpstreamRequestRaw,
			ParseBody: openairesponses.ParseUpstreamBody,
			NewParser: func() StreamParser { return openairesponses.NewUpstreamStreamParser() },
		},
		"anthropic": {
			Check:     anthropic.CheckCrossProtocol,
			Build:     anthropic.BuildUpstreamRequest,
			BuildRaw:  anthropic.BuildUpstreamRequestRaw,
			ParseBody: anthropic.ParseUpstreamBody,
			NewParser: func() StreamParser { return anthropic.NewUpstreamStreamParser() },
		},
	}
	return clients, upstreams
}
