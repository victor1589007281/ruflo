package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/trace"
	"github.com/anthropic/claude-go/pkg/types"
)

func TestRunIsolatedStreamAndRequestMetricsReachRunUsage(t *testing.T) {
	var sawStream atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req types.APIRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		sawStream.Store(req.Stream)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"m\",\"content\":[],\"usage\":{\"input_tokens\":12}}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"streamed result\"}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()
	client := api.NewClient(srv.URL, "k", "m")
	client.Client = srv.Client()
	client.RetryCount = -1
	e := NewQueryEngine(&Config{}, client, tool.NewRegistry(), nil, nil, nil, nil)
	ctx := trace.With(context.Background(), trace.IDs{RunID: "run-request-metrics", NodeID: "design"})
	out, err := e.RunIsolated(ctx, "design", IsolatedRunOptions{
		MaxTurns: 1, DisableTools: true, Stream: true, RequestMetrics: true,
		RequestTimeout: time.Second, MaxAttempts: 1,
	})
	if err != nil || out != "streamed result" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if !sawStream.Load() {
		t.Fatal("isolated stream opt-in did not reach the HTTP request")
	}
	usage, ok := e.RunUsageSnapshot()
	if !ok || len(usage.Requests) != 1 {
		t.Fatalf("request metrics missing: ok=%v usage=%+v", ok, usage)
	}
	rec := usage.Requests[0]
	if !rec.Stream || rec.CallID == "" || rec.RunID != "run-request-metrics" || rec.NodeID != "design" ||
		rec.HTTPStatus != 200 || rec.InputTokens != 12 || rec.OutputTokens != 5 || rec.StopReason != "end_turn" {
		t.Fatalf("incomplete request metric: %+v", rec)
	}
}

func TestRunIsolatedAttemptCeilingIsPerModelCall(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		stop := "max_tokens"
		text := "first "
		if n > 1 {
			stop = "end_turn"
			text = "second"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(types.APIResponse{
			ID: "m", Type: "message", Role: "assistant", Model: "m",
			Content:    []types.ContentBlock{{Type: types.ContentBlockText, Text: text}},
			StopReason: stop, Usage: &types.Usage{InputTokens: 1, OutputTokens: 1},
		})
	}))
	defer srv.Close()
	client := api.NewClient(srv.URL, "k", "m")
	client.Client = srv.Client()
	client.RetryCount = 4
	e := NewQueryEngine(&Config{}, client, tool.NewRegistry(), nil, nil, nil, nil)
	out, err := e.RunIsolated(context.Background(), "write", IsolatedRunOptions{
		MaxTurns: 2, MaxAttempts: 1, RequestMetrics: true,
	})
	if err != nil || out != "first second" || calls.Load() != 2 {
		t.Fatalf("per-turn attempt budget failed: out=%q calls=%d err=%v", out, calls.Load(), err)
	}
	usage, _ := e.RunUsageSnapshot()
	if len(usage.Requests) != 2 {
		t.Fatalf("each turn needs its own request record: %+v", usage.Requests)
	}
}

func TestRunIsolatedStreamErrorStillEmitsMetricBeforeReturning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[]}}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	client := api.NewClient(srv.URL, "k", "m")
	client.Client = srv.Client()
	client.RetryCount = 4
	e := NewQueryEngine(&Config{}, client, tool.NewRegistry(), nil, nil, nil, nil)
	_, err := e.RunIsolated(context.Background(), "x", IsolatedRunOptions{
		MaxTurns: 1, DisableTools: true, Stream: true, RequestTimeout: 25 * time.Millisecond,
		MaxAttempts: 1, RequestMetrics: true,
	})
	if err == nil {
		t.Fatal("interrupted stream must fail")
	}
	usage, _ := e.RunUsageSnapshot()
	if len(usage.Requests) != 1 || !usage.Requests[0].Stream || usage.Requests[0].ErrorKind == "" {
		t.Fatalf("stream error metric must be present before RunIsolated returns: %+v", usage.Requests)
	}
}

func TestRunIsolatedRequestTimeoutIsEnforcedAndObserved(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case <-time.After(time.Second):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"late","type":"message","role":"assistant","content":[],"stop_reason":"end_turn"}`))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	client := api.NewClient(srv.URL, "k", "m")
	client.Client = srv.Client() // no client-side timeout without the opt-in control
	client.RetryCount = 4
	client.RetryBase = time.Millisecond
	e := NewQueryEngine(&Config{}, client, tool.NewRegistry(), nil, nil, nil, nil)
	_, err := e.RunIsolated(context.Background(), "x", IsolatedRunOptions{
		MaxTurns: 1, DisableTools: true, RequestTimeout: 25 * time.Millisecond,
		MaxAttempts: 1, RequestMetrics: true,
	})
	if err == nil || calls.Load() != 1 {
		t.Fatalf("timeout should fail after one attempt: calls=%d err=%v", calls.Load(), err)
	}
	usage, _ := e.RunUsageSnapshot()
	if len(usage.Requests) != 1 || usage.Requests[0].ErrorKind != "timeout" {
		t.Fatalf("timeout metric missing/misclassified: %+v", usage.Requests)
	}
}
