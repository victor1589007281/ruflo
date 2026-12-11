package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/api"
)

func TestIsolatedPositiveEnv(t *testing.T) {
	const key = "CLAUDE_GO_TEST_POSITIVE_INT"
	for _, tc := range []struct {
		value string
		want  int
	}{{"", 0}, {"0", 0}, {"-1", 0}, {"bad", 0}, {"250", 250}, {" 180000 ", 180000}} {
		t.Setenv(key, tc.value)
		if got := isolatedPositiveEnv(key); got != tc.want {
			t.Fatalf("value %q: got %d want %d", tc.value, got, tc.want)
		}
	}
}

func TestRequestMetricDTOsExportOnlySanitizedFields(t *testing.T) {
	requests := requestMetricDTOs([]api.LLMCallRecord{{
		CallID: "c1", RunID: "r1", NodeID: "design", TurnID: "t1", Model: "m",
		Stream: true, DurationSec: 1.25, TTFTMs: 40, HTTPStatus: 200, Retries: 1,
		InputTokens: 10, OutputTokens: 5, StopReason: "end_turn",
		BaseURL: "https://user:private@example.invalid", ErrorMessage: "private upstream body",
	}})
	data := map[string]any{"usage": map[string]any{"llm_calls": requests}}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, forbidden := range []string{"private", "example.invalid", "base_url", "error_message"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("sanitized envelope leaked %q: %s", forbidden, text)
		}
	}
	if len(requests) != 1 || requests[0]["call_id"] != "c1" || requests[0]["duration_ms"] != int64(1250) ||
		requests[0]["ttft_ms"] != float64(40) || requests[0]["stream"] != true {
		t.Fatalf("unexpected request DTO: %+v", requests)
	}
}
