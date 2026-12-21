package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/gatewaytelemetry"
)

func readFeatureEvents(t *testing.T, path string) []responsesWSFeatureEvent {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read telemetry shard: %v", err)
	}
	var out []responsesWSFeatureEvent
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev responsesWSFeatureEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("decode telemetry line %q: %v", line, err)
		}
		out = append(out, ev)
	}
	return out
}

func newFeatureTestGateway(t *testing.T) (*gateway, *gatewaytelemetry.Store) {
	t.Helper()
	store, err := gatewaytelemetry.NewStore(t.TempDir(), responsesWSFeatureID, "host", "test-inst")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return &gateway{featureStore: store}, store
}

func TestFeatureEventRecordsWebSocketSuccess(t *testing.T) {
	g, store := newFeatureTestGateway(t)
	tr := &gatewayRequestTrace{id: "req-ws-ok"}
	tr.setModel("alias-ws", "opencode:deepseek-v4.1-flash", true)
	tr.setFeatureContext(
		"alias-ws", "opencode:deepseek-v4.1-flash", "deepseek-v4.1-flash",
		"opencode", api.ProtocolOpenAIResponses, api.ProtocolOpenAIResponsesWS,
		api.ProtocolOpenAIResponsesWS, "webapp", "sess-1",
	)
	tr.addOutput(42, 7, 1)
	tr.observeAPI(api.LLMCallRecord{
		Status:          "success",
		Transport:       api.ProtocolOpenAIResponsesWS,
		StopReason:      "end_turn",
		InputTokens:     100,
		OutputTokens:    20,
		CacheReadTokens: 80,
		TTFTMs:          123,
		ResponsesWS: &api.ResponsesWSObservation{
			UsedWS:         true,
			Delta:          true,
			Ephemeral:      true,
			Attempts:       1,
			SentItems:      2,
			TotalItems:     5,
			DeltaItems:     3,
			SessionID:      "ws-sess",
			ResponseID:     "resp-1",
			UpstreamStatus: "completed",
		},
	})

	g.recordFeatureEvent(tr, 200, time.Now().Add(-1500*time.Millisecond))
	events := readFeatureEvents(t, store.Path())
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	ev := events[0]
	if ev.Feature != responsesWSFeatureID || ev.Gateway != "host" || ev.Instance != "test-inst" {
		t.Fatalf("unexpected envelope: %+v", ev.Event)
	}
	if !ev.UsedWS || ev.FallbackHTTP || ev.Degraded || !ev.WSDelta || !ev.WSEphemeral {
		t.Fatalf("unexpected ws flags: %+v", ev)
	}
	if ev.Quality != "ok" || ev.Status != "success" || ev.ActualTransport != api.ProtocolOpenAIResponsesWS {
		t.Fatalf("unexpected quality/status/transport: %+v", ev)
	}
	if ev.RequestedModel != "alias-ws" || ev.Alias != "alias-ws" || ev.AliasOf != "deepseek-v4.1-flash" {
		t.Fatalf("unexpected alias metadata: %+v", ev)
	}
	if ev.ItemsSaved != 3 || ev.ItemsSent != 2 || ev.ItemsTotal != 5 || ev.ToolCalls != 1 {
		t.Fatalf("unexpected item/output counts: %+v", ev)
	}
	if ev.DurationMs < 1000 || ev.TTFTMs != 123 || ev.CacheReadTokens != 80 {
		t.Fatalf("unexpected timing/token fields: %+v", ev)
	}
	if ev.UsageSemantics != usageSemanticsAnthropicSplit {
		t.Fatalf("usage semantics marker missing: %q", ev.UsageSemantics)
	}
}

func TestFeatureEventRecordsFallbackAndEmptyQuality(t *testing.T) {
	g, store := newFeatureTestGateway(t)
	tr := &gatewayRequestTrace{id: "req-ws-fallback"}
	tr.setModel("alias-ws", "opencode:deepseek-v4.1-flash", true)
	tr.setFeatureContext(
		"alias-ws", "opencode:deepseek-v4.1-flash", "deepseek-v4.1-flash",
		"opencode", api.ProtocolOpenAIResponses, api.ProtocolOpenAIResponsesWS,
		api.ProtocolOpenAIResponsesWS, "cli", "sess-2",
	)
	tr.observeAPI(api.LLMCallRecord{
		Status:       "success",
		Transport:    api.ProtocolOpenAIResponses,
		InputTokens:  10,
		OutputTokens: 0,
		Retries:      1,
		ResponsesWS: &api.ResponsesWSObservation{
			FallbackHTTP:   true,
			FallbackReason: "ws_connect_failed",
			Attempts:       1,
			UpstreamStatus: "completed",
		},
	})

	g.recordFeatureEvent(tr, 200, time.Now().Add(-120*time.Millisecond))
	events := readFeatureEvents(t, store.Path())
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	ev := events[0]
	if ev.UsedWS || !ev.FallbackHTTP || !ev.Degraded || ev.FallbackReason != "ws_connect_failed" {
		t.Fatalf("fallback flags not recorded: %+v", ev)
	}
	if ev.ActualTransport != api.ProtocolOpenAIResponses {
		t.Fatalf("actual transport should be HTTP after fallback, got %q", ev.ActualTransport)
	}
	if ev.Quality != "empty" || ev.Status != "success" {
		t.Fatalf("empty output should be flagged empty, got quality=%q status=%q", ev.Quality, ev.Status)
	}
}

func TestFeatureEventRecordsDegenerateAndIgnoresNonWS(t *testing.T) {
	g, store := newFeatureTestGateway(t)
	tr := &gatewayRequestTrace{id: "req-ws-degenerate"}
	tr.setModel("alias-ws", "opencode:deepseek-v4.1-flash", true)
	tr.setFeatureContext(
		"alias-ws", "opencode:deepseek-v4.1-flash", "deepseek-v4.1-flash",
		"opencode", api.ProtocolOpenAIResponses, api.ProtocolOpenAIResponsesWS,
		api.ProtocolOpenAIResponsesWS, "webapp", "",
	)
	tr.observeAPI(api.LLMCallRecord{
		Status:    "error",
		ErrorKind: "degenerate_output",
		Transport: api.ProtocolOpenAIResponses,
		ResponsesWS: &api.ResponsesWSObservation{
			FallbackHTTP:   true,
			FallbackReason: "ws_degenerate",
			Attempts:       2,
		},
	})
	g.recordFeatureEvent(tr, 502, time.Now().Add(-time.Second))

	plain := &gatewayRequestTrace{id: "req-http-plain"}
	plain.setModel("glm", "opencode:glm", true)
	plain.setFeatureContext("", "opencode:glm", "", "opencode", api.ProtocolOpenAI, "", "", "cli", "")
	plain.observeAPI(api.LLMCallRecord{Status: "success", Transport: api.ProtocolOpenAI})
	g.recordFeatureEvent(plain, 200, time.Now())

	events := readFeatureEvents(t, store.Path())
	if len(events) != 1 {
		t.Fatalf("non-WS request must not be recorded; got %d events", len(events))
	}
	ev := events[0]
	if ev.Quality != "degenerate" || ev.Status != "error" || !ev.Degraded || ev.WSAttempts != 2 {
		t.Fatalf("unexpected degenerate event: %+v", ev)
	}
}

func TestFeatureEventRecordsWSOptimizationMetrics(t *testing.T) {
	g, store := newFeatureTestGateway(t)
	tr := &gatewayRequestTrace{id: "req-ws-opt"}
	tr.setModel("alias-ws", "opencode:deepseek-v4.1-flash", true)
	tr.setFeatureContext(
		"alias-ws", "opencode:deepseek-v4.1-flash", "deepseek-v4.1-flash",
		"opencode", api.ProtocolOpenAIResponses, api.ProtocolOpenAIResponsesWS,
		api.ProtocolOpenAIResponsesWS, "webapp", "sess-opt",
	)
	tr.observeAPI(api.LLMCallRecord{
		Status:       "success",
		Transport:    api.ProtocolOpenAIResponsesWS,
		InputTokens:  10,
		OutputTokens: 5,
		ResponsesWS: &api.ResponsesWSObservation{
			UsedWS:          true,
			Delta:           false,
			Ephemeral:       true,
			Attempts:        2,
			TotalItems:      4,
			FullReason:      "invariant",
			DeltaBlock:      "request_invariant_changed",
			DeltaFirstDiff:  "idx=0(prev=message.user,full=message.user)",
			FailureClass:    "connect_failed",
			BusyWaitMs:      126,
			BusyFallback:    true,
			StickyHTTP:      true,
			CompactionReset: true,
		},
	})
	g.recordFeatureEvent(tr, 200, time.Now().Add(-200*time.Millisecond))
	events := readFeatureEvents(t, store.Path())
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	ev := events[0]
	if ev.WSFullReason != "invariant" || ev.WSDeltaBlock != "request_invariant_changed" ||
		ev.WSDeltaFirstDiff != "idx=0(prev=message.user,full=message.user)" ||
		ev.WSFailureClass != "connect_failed" || ev.WSBusyWaitMs != 126 ||
		!ev.WSBusyFallback || !ev.WSStickyHTTP || !ev.WSCompactionReset {
		t.Fatalf("optimization metrics missing: %+v", ev)
	}
}
