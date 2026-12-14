package ir

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPartJSONRoundtrip(t *testing.T) {
	p := Part{
		Type:         PartToolUse,
		ToolCallID:   "call_1",
		ToolName:     "get_weather",
		ToolArgsJSON: `{"city":"北京"}`,
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var q Part
	if err := json.Unmarshal(b, &q); err != nil {
		t.Fatal(err)
	}
	if q != p {
		t.Fatalf("roundtrip mismatch: %+v vs %+v", q, p)
	}
}

func TestUsageTotal(t *testing.T) {
	u := Usage{InputTokens: 10, OutputTokens: 5, CacheReadTokens: 3, ReasoningTokens: 4}
	if got := u.Total(); got != 15 {
		t.Fatalf("Total = %d, want 15: cache and reasoning tokens are carve-outs", got)
	}
}

func TestRequestText(t *testing.T) {
	yes := true
	r := Request{
		Messages: []Message{
			{Role: RoleSystem, Content: []Part{{Type: PartText, Text: "12345"}}},
			{Role: RoleUser, Content: []Part{{Type: PartText, Text: "ab"}, {Type: PartImage, ImageURL: "data:image/png;base64,AAAA"}}},
		},
		Tools: []Tool{{Name: "f", Description: "dd", ParametersJSON: json.RawMessage(`{"type":"object"}`), Strict: &yes}},
	}
	got := r.Text()
	// Every text, tool name, description and schema is present once; the
	// base64 image payload is not natural language and is left out.
	if strings.Contains(got, "base64") || !strings.Contains(got, "12345") || !strings.Contains(got, "ab\n") ||
		!strings.Contains(got, "f\ndd\n{\"type\":\"object\"}") {
		t.Fatalf("Text() = %q", got)
	}
}

func TestUpstreamErrorMessage(t *testing.T) {
	e := &UpstreamError{Status: 429, Kind: ErrRateLimited, Message: "slow down", RetryAfterSec: 7}
	if e.Error() != "upstream rate_limited: slow down" {
		t.Fatalf("Error() = %q", e.Error())
	}
}

func TestUnsupportedErr(t *testing.T) {
	r := Request{Unsupported: []string{"tools[type=web_search]", "n > 1"}}
	err := r.UnsupportedErr("Anthropic Messages")
	if err == nil || err.Error() != "cannot translate to the Anthropic Messages protocol: unsupported tools[type=web_search], n > 1" {
		t.Fatalf("UnsupportedErr = %v", err)
	}
	if err := (&Request{}).UnsupportedErr("Anthropic Messages"); err != nil {
		t.Fatalf("translatable request refused: %v", err)
	}
}
