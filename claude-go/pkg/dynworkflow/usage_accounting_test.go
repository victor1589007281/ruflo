package dynworkflow

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestUsageAccountingSeparatesBillingFromContextSnapshot(t *testing.T) {
	dir := t.TempDir()
	script := `export const meta = { name: 'usage-demo', description: 'usage accounting' }
const a = await agent('first', { label: 'A' })
return a
`
	makeUsage := func(miss, hit, creation, out int) types.UsageStats {
		var u types.UsageStats
		u.AddCall(&types.Usage{InputTokens: miss, CacheReadInputTokens: hit, CacheCreationInputTokens: creation, OutputTokens: out})
		return u
	}
	var progressSnapshots []Snapshot
	res, err := Run(context.Background(), Options{
		Script:        script,
		TranscriptDir: dir,
		RunAgent: func(ctx context.Context, prompt string, opts AgentOptions) (AgentResult, error) {
			opts.OnEvent(AgentEvent{Kind: "message", Tokens: 500, Usage: makeUsage(50, 400, 10, 40), ToolResultBytes: 300})
			return AgentResult{
				Text:            "ok",
				Tokens:          500,
				ToolUses:        3,
				ToolResultBytes: 300,
				Usage:           makeUsage(50, 400, 10, 40),
			}, nil
		},
		OnProgress: func(s Snapshot) { progressSnapshots = append(progressSnapshots, s) },
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.TotalTokens != 500 || res.Usage.TotalTokens != 500 {
		t.Fatalf("total = %d usage %d", res.TotalTokens, res.Usage.TotalTokens)
	}
	if res.Usage.CacheMissTokens != 50 || res.Usage.CacheHitTokens != 400 ||
		res.Usage.CacheCreationTokens != 10 || res.Usage.OutputTokens != 40 || res.Usage.APICalls != 1 {
		t.Errorf("billing breakdown = %+v", res.Usage)
	}
	// Context snapshot (input context of the call) must remain separate from billing.
	if res.Usage.ContextSnapshotTokens != 460 || res.Usage.ContextSnapshotPeakTokens != 460 || res.Usage.ContextSnapshotAvgTokens != 460 {
		t.Errorf("context snapshot = %+v", res.Usage)
	}
	if res.ToolResultBytes != 300 || res.Snapshot.TotalToolResultBytes != 300 {
		t.Errorf("tool result bytes = %d / %d", res.ToolResultBytes, res.Snapshot.TotalToolResultBytes)
	}
	if len(res.Snapshot.Agents) != 1 || res.Snapshot.Agents[0].Usage != res.Usage {
		t.Errorf("agent usage = %+v want %+v", res.Snapshot.Agents[0].Usage, res.Usage)
	}
	// Journal stores usage breakdown so resume restores billing/context metrics.
	raw, err := os.ReadFile(filepath.Join(dir, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var foundUsage bool
	for _, line := range strings.Split(string(raw), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		}
		if m["type"] == "result" {
			if u, ok := m["usage"].(map[string]any); ok && u["api_calls"] == float64(1) && u["billing_total_tokens"] == float64(500) {
				foundUsage = true
			}
		}
	}
	if !foundUsage {
		t.Errorf("journal missing usage breakdown:\n%s", raw)
	}
	// Resume with the same call prefix replays cached usage.
	res2, err := Run(context.Background(), Options{
		Script:        script,
		TranscriptDir: dir + "/resume",
		ResumeDir:     dir,
		RunAgent: func(ctx context.Context, prompt string, opts AgentOptions) (AgentResult, error) {
			t.Fatal("resume should not invoke live agent")
			return AgentResult{}, nil
		},
	})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if res2.CachedAgents != 1 || res2.Usage != res.Usage || res2.TotalTokens != 500 || res2.ToolResultBytes != 300 {
		t.Errorf("resumed accounting = cached %d usage %+v bytes %d", res2.CachedAgents, res2.Usage, res2.ToolResultBytes)
	}
	_ = progressSnapshots
}

func TestUsageAccountingSumsRetryAttempts(t *testing.T) {
	script := `export const meta = { name: 'retry-usage', description: 'retry accounting' }
const a = await agent('do structured', {
  schema: { type: 'object', properties: { ok: { type: 'boolean' } }, required: ['ok'] }
})
return a
`
	attempts := 0
	var u1, u2 types.UsageStats
	u1.AddCall(&types.Usage{InputTokens: 100, CacheReadInputTokens: 0, OutputTokens: 20})
	u2.AddCall(&types.Usage{InputTokens: 10, CacheReadInputTokens: 200, OutputTokens: 30})
	res, err := Run(context.Background(), Options{
		Script: script,
		RunAgent: func(ctx context.Context, prompt string, opts AgentOptions) (AgentResult, error) {
			attempts++
			if attempts == 1 {
				return AgentResult{Text: "not json", Tokens: 120, Usage: u1, ToolUses: 1}, nil
			}
			return AgentResult{Text: `{"ok":true}`, Tokens: 240, Usage: u2, ToolUses: 2}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	wantTotal := 120 + 240
	if res.TotalTokens != wantTotal || res.Usage.TotalTokens != wantTotal {
		t.Errorf("total = %d usage %d, want %d", res.TotalTokens, res.Usage.TotalTokens, wantTotal)
	}
	if res.Usage.APICalls != 2 || res.Usage.CacheMissTokens != 110 || res.Usage.CacheHitTokens != 200 || res.Usage.OutputTokens != 50 {
		t.Errorf("retry billing = %+v", res.Usage)
	}
	if res.ToolUses != 3 {
		t.Errorf("tool uses = %d, want 3", res.ToolUses)
	}
	if res.Usage.ContextSnapshotTokens != 210 || res.Usage.ContextSnapshotPeakTokens != 210 || res.Usage.ContextSnapshotAvgTokens != 155 {
		t.Errorf("retry context snapshot = %+v", res.Usage)
	}
}
