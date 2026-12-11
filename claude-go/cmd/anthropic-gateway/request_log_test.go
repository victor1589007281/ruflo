package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
)

func TestGatewayRequestLogCorrelatesRetryAndSanitizesFields(t *testing.T) {
	var calls atomic.Int32
	upstreamIDs := make(chan string, 2)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamIDs <- r.Header.Get("X-Request-ID")
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":"transient"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer up.Close()

	var logs bytes.Buffer
	previousLogOutput := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousLogOutput) })

	g := retryTestGateway(t, up.URL, modelconfig.ModelConfig{})
	body := []byte(`{"model":"p:m","max_tokens":16,"messages":[{"role":"user","content":"private prompt"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	req.Header.Set("X-Request-ID", "req-e2e_1.2")
	req.Header.Set("Authorization", "Bearer private-header")
	rec := httptest.NewRecorder()
	g.handleMessages(rec, req)

	if rec.Code != http.StatusOK || calls.Load() != 2 {
		t.Fatalf("status=%d attempts=%d body=%s", rec.Code, calls.Load(), rec.Body.String())
	}
	if got := rec.Header().Get("X-Request-ID"); got != "req-e2e_1.2" {
		t.Fatalf("response request id = %q", got)
	}
	for i := 0; i < 2; i++ {
		if got := <-upstreamIDs; got != "req-e2e_1.2" {
			t.Fatalf("upstream attempt %d request id = %q", i+1, got)
		}
	}
	text := logs.String()
	for _, want := range []string{
		"request_complete", "request_id=req-e2e_1.2", "model=p:m", "resolved=m",
		"stream=false", "status=200", "upstream_status=200", "attempts=2",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("request log missing %q:\n%s", want, text)
		}
	}
	if !regexp.MustCompile(`duration_ms=[0-9]+`).MatchString(text) {
		t.Errorf("request log missing duration: %s", text)
	}
	for _, forbidden := range []string{"private prompt", "private-header", "Authorization", "sk-test"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("request log leaked %q: %s", forbidden, text)
		}
	}
}

func TestGatewayRequestLogStreamAndGeneratedID(t *testing.T) {
	const sse = "data: {\"type\":\"message_stop\"}\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sse)
	}))
	defer up.Close()

	var logs bytes.Buffer
	previousLogOutput := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousLogOutput) })

	g := retryTestGateway(t, up.URL, modelconfig.ModelConfig{})
	body := []byte(`{"model":"p:m","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
	req.Header.Set("X-Request-ID", "invalid id with spaces")
	rec := httptest.NewRecorder()
	g.handleMessages(rec, req)

	if rec.Code != http.StatusOK || rec.Body.String() != sse {
		t.Fatalf("stream response status=%d body=%q", rec.Code, rec.Body.String())
	}
	id := rec.Header().Get("X-Request-ID")
	if !strings.HasPrefix(id, "gwreq-") || !validGatewayRequestID(id) {
		t.Fatalf("invalid request id should be replaced, got %q", id)
	}
	text := logs.String()
	for _, want := range []string{
		"request_complete", "request_id=" + id, "stream=true", "status=200",
		"upstream_status=200", "attempts=1",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("stream request log missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "invalid id with spaces") {
		t.Fatalf("untrusted request id reached logs: %s", text)
	}
}

func TestGatewayStatusWriterPreservesHTTPInterfaces(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &gatewayStatusWriter{ResponseWriter: rec}
	w.Flush()
	if w.status != http.StatusOK || rec.Code != http.StatusOK {
		t.Fatalf("flush should commit implicit 200: wrapped=%d raw=%d", w.status, rec.Code)
	}
	w.WriteHeader(http.StatusBadGateway)
	if rec.Code != http.StatusOK {
		t.Fatalf("second WriteHeader changed final status: %d", rec.Code)
	}
	if _, err := fmt.Fprint(w, "ok"); err != nil {
		t.Fatal(err)
	}
	if rec.Body.String() != "ok" {
		t.Fatalf("body=%q", rec.Body.String())
	}
}
