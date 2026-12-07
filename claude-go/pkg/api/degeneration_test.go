package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestStreamMessageStopsDegenerateOutput pins the API-level guard: the engine
// must see a typed terminal error, and the event channel must close without
// delivering the rest of the repetition loop.
func TestStreamMessageStopsDegenerateOutput(t *testing.T) {
	cycle := []string{".", "Emit.", "Ok.", "Done.", "Go.", "Now.", "Write."}
	var frames strings.Builder
	for i := 0; i < 2000; i++ {
		fmt.Fprintf(&frames,
			"data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n",
			cycle[i%len(cycle)])
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, frames.String())
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "k", "m")
	c.Client = srv.Client()
	c.RetryCount = 0
	got := make(chan LLMCallRecord, 1)
	c.OnLLMMetrics = func(rec LLMCallRecord) { got <- rec }

	ev, errc := c.StreamMessage(context.Background(), textMessages(), nil, nil, 100000)
	events := 0
	for range ev {
		events++
	}
	var streamErr error
	for err := range errc {
		if err != nil {
			streamErr = err
		}
	}
	if streamErr == nil {
		t.Fatal("expected a degeneracy error")
	}
	var degen *DegenerateOutputError
	if !errors.As(streamErr, &degen) {
		t.Fatalf("error type = %T (%v), want *DegenerateOutputError", streamErr, streamErr)
	}
	if degen.Reason == "" || degen.Runes == 0 {
		t.Fatalf("incomplete error: %+v", degen)
	}
	if events >= 2000 {
		t.Fatalf("forwarded all %d loop frames; guard did not stop early", events)
	}

	select {
	case rec := <-got:
		if rec.ErrorKind != "degenerate_output" {
			t.Fatalf("ErrorKind = %q, want degenerate_output", rec.ErrorKind)
		}
		if rec.Status != "error" {
			t.Fatalf("Status = %q, want error", rec.Status)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no metrics record")
	}
}

// TestSendMessageStopsDegenerateOutput covers the non-streaming path used by
// RunIsolated: the full response is checked before it is returned.
func TestSendMessageStopsDegenerateOutput(t *testing.T) {
	var text strings.Builder
	for i := 0; i < 500; i++ {
		text.WriteString([]string{".", "Emit.", "Ok.", "Done.", "Go.", "Now.", "Write."}[i%7])
		text.WriteByte('\n')
	}
	body := fmt.Sprintf(`{"id":"m","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":%q}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":500}}`, text.String())

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "k", "m")
	c.Client = srv.Client()
	c.RetryCount = 0
	resp, err := c.SendMessage(context.Background(), textMessages(), nil, nil, 100000)
	if err == nil {
		t.Fatalf("expected an error, got response %+v", resp)
	}
	var degen *DegenerateOutputError
	if !errors.As(err, &degen) {
		t.Fatalf("error type = %T (%v), want *DegenerateOutputError", err, err)
	}
}
