package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/mcp"
)

func TestEmitRunEnvelopeErrorMovesNarrationOutOfFinal(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	err = emitRunEnvelope("I'll start by inspecting...", "s1", "agent_run_error", nil, nil, nil, "API 返回 400")
	w.Close()
	os.Stdout = old
	if err != nil {
		t.Fatalf("emitRunEnvelope: %v", err)
	}
	out, _ := io.ReadAll(r)
	var env map[string]any
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("envelope json: %v (%s)", err, string(out))
	}
	if env["is_error"] != true || env["final"] != "" || env["partial_final"] != "I'll start by inspecting..." || env["error_message"] != "API 返回 400" {
		t.Fatalf("error envelope fields mismatch: %v", env)
	}
}

func TestConnectMCPBatchRunsHandshakesConcurrentlyAndKeepsOrder(t *testing.T) {
	cfgs := make([]mcp.ServerConfig, 4)
	for i := range cfgs {
		cfgs[i] = mcp.ServerConfig{Name: fmt.Sprintf("s%d", i), Command: "dummy"}
	}
	cfgs = append(cfgs, mcp.ServerConfig{Name: "empty", Command: ""})
	start := time.Now()
	out := connectMCPBatch(context.Background(), cfgs, time.Second, func(ctx context.Context, cfg mcp.ServerConfig, b time.Duration) (*mcp.Connection, error) {
		time.Sleep(150 * time.Millisecond)
		if cfg.Name == "s2" {
			return nil, fmt.Errorf("boom")
		}
		return &mcp.Connection{Config: cfg}, nil
	})
	elapsed := time.Since(start)
	// 4 个有效 server 并发应约 150ms 完成（串行至少 600ms）；留足 CI 抖动余量上界取 400ms。
	if elapsed >= 400*time.Millisecond {
		t.Fatalf("MCP batch handshakes should overlap, took %s", elapsed)
	}
	if len(out) != 3 {
		t.Fatalf("expected 3 successful conns (s2 failed, empty skipped), got %d", len(out))
	}
	for i, name := range []string{"s0", "s1", "s3"} {
		if out[i].Config.Name != name {
			t.Fatalf("order mismatch at %d: got %s want %s", i, out[i].Config.Name, name)
		}
	}
}
