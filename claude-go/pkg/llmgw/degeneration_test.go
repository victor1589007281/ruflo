package llmgw

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func degenerateFrames(n int) string {
	cycle := []string{".", "Emit.", "Ok.", "Done.", "Go.", "Now.", "Write."}
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString("event: content_block_delta\n")
		fmt.Fprintf(&b, "data: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n",
			cycle[i%len(cycle)])
	}
	return b.String()
}

func TestGatewayStopsDegenerateStream(t *testing.T) {
	full := degenerateFrames(2000)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, full)
	}))
	defer up.Close()

	dir := t.TempDir()
	gw := httptest.NewServer(newTestServer(t, up.URL, dir).Handler())
	defer gw.Close()

	resp, err := http.Post(gw.URL+"/messages", "application/json",
		strings.NewReader(`{"model":"k3","stream":true,"messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (headers were already flushed)", resp.StatusCode)
	}
	if !strings.Contains(string(body), "degenerate_output") && !strings.Contains(string(body), "api_error") {
		t.Fatalf("no degenerate error event in body: %s", body)
	}
	if strings.Count(string(body), `"type":"content_block_delta"`) >= 2000 {
		t.Fatal("gateway forwarded the entire loop")
	}
	if len(body) >= len(full) {
		t.Fatalf("body was not truncated: got %d bytes, upstream sent %d", len(body), len(full))
	}

	rec := readFirstRecord(t, filepath.Join(dir, "access.jsonl"))
	if rec.DegenerateReason == "" || rec.DegenerateAtRunes == 0 {
		t.Fatalf("access record missing degeneracy fields: %+v", rec)
	}
	if rec.Err == "" {
		t.Fatalf("access record missing error: %+v", rec)
	}
}

func TestGatewayRejectsDegenerateNonStream(t *testing.T) {
	text := strings.Repeat(".Emit.Ok.Done.Go.Now.Write.\n", 500)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", "999999")
		fmt.Fprintf(w, `{"id":"m1","content":[{"type":"text","text":%q}],"usage":{"input_tokens":1,"output_tokens":2}}`, text)
	}))
	defer up.Close()

	dir := t.TempDir()
	gw := httptest.NewServer(newTestServer(t, up.URL, dir).Handler())
	defer gw.Close()

	resp, err := http.Post(gw.URL+"/messages", "application/json",
		strings.NewReader(`{"model":"k3","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body=%s", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Claude-Go-Degenerate") == "" {
		t.Fatal("missing X-Claude-Go-Degenerate header")
	}
	if !strings.Contains(string(body), "degenerate_output") {
		t.Fatalf("error body missing degenerate_output: %s", body)
	}
	if resp.ContentLength == 999999 {
		t.Fatal("stale upstream Content-Length was not removed")
	}

	rec := readFirstRecord(t, filepath.Join(dir, "access.jsonl"))
	if rec.Status != http.StatusBadGateway || rec.DegenerateReason == "" {
		t.Fatalf("access record wrong: %+v", rec)
	}
}
