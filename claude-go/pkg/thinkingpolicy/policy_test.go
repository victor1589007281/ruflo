package thinkingpolicy

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestApplyToRequest_DefaultsBudgetCeiling(t *testing.T) {
	cfg := &Config{
		DefaultThinking: map[string]interface{}{"type": "enabled", "budget_tokens": 4096},
		BudgetEffort:    true,
		EffortCeiling:   "high",
	}
	// 调用方未传 thinking/effort → 注入默认 + budget_effort 映射为 low
	req := types.APIRequest{}
	res := ApplyToRequest(&req, cfg)
	if res.ThinkingType != "enabled" || res.BudgetTokens != 4096 || res.Effort != "low" {
		t.Fatalf("unexpected effective: %+v", res)
	}
	// 幂等
	res2 := ApplyToRequest(&req, cfg)
	if len(res2.Applied) != 0 {
		t.Fatalf("expected idempotent no-op, got %+v", res2.Applied)
	}

	// 显式 xhigh 被天花板压到 high（不动 max_tokens 等其它字段）
	req2 := types.APIRequest{OutputConfig: json.RawMessage(`{"effort":"xhigh"}`)}
	res3 := ApplyToRequest(&req2, cfg)
	if res3.Effort != "high" {
		t.Fatalf("ceiling failed: %+v", res3)
	}
}

func TestBuildResponsesReasoning_DisabledModes(t *testing.T) {
	dis := types.APIRequest{Model: "deepseek-v4.1-flash", Thinking: json.RawMessage(`{"type":"disabled"}`)}
	// 未配置 DisabledMode：DeepSeek 省略 reasoning（历史行为）
	if spec, _, _ := BuildResponsesReasoning(dis, nil); spec != nil {
		t.Fatalf("expected nil legacy reasoning for deepseek disabled, got %+v", spec)
	}
	// effort_none：显式下发 none（不被 DeepSeek low/high/max 目录吞掉）
	spec, wire, applied := BuildResponsesReasoning(dis, &Config{DisabledMode: DisabledEffortNone})
	if spec == nil || wire != "none" || spec.Effort != "none" {
		t.Fatalf("effort_none failed: spec=%+v wire=%s", spec, wire)
	}
	found := false
	for _, a := range applied {
		if a == "disabled_effort_none" {
			found = true
		}
	}
	if !found {
		t.Fatalf("applied missing disabled_effort_none: %v", applied)
	}
	// omit：显式省略
	if spec, _, _ := BuildResponsesReasoning(dis, &Config{DisabledMode: DisabledOmit}); spec != nil {
		t.Fatalf("omit should be nil")
	}
	// budgetEffort：4096 映射为 low 而非 medium
	en := types.APIRequest{Model: "deepseek-v4.1-flash", Thinking: json.RawMessage(`{"type":"enabled","budget_tokens":4096}`)}
	spec, wire, _ = BuildResponsesReasoning(en, &Config{BudgetEffort: true})
	if spec == nil || wire != "low" {
		t.Fatalf("budget_effort failed: %+v %s", spec, wire)
	}
}

func TestApplyAnthropicJSONBody_PreservesOtherFields(t *testing.T) {
	cfg := &Config{EffortCeiling: "high"}
	in := []byte(`{"model":"m","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"output_config":{"effort":"max"}}`)
	out := ApplyAnthropicJSONBody(in, cfg)
	var m map[string]interface{}
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	if m["max_tokens"].(float64) != 100 || m["model"] != "m" {
		t.Fatalf("unrelated fields changed: %s", string(out))
	}
	oc := m["output_config"].(map[string]interface{})
	if oc["effort"] != "high" {
		t.Fatalf("effort not capped: %v", oc)
	}
	// 未触发任何修改时逐字节原样返回
	in2 := []byte(`{"model":"m","output_config":{"effort":"low"}}`)
	if string(ApplyAnthropicJSONBody(in2, cfg)) != string(in2) {
		t.Fatalf("expected byte-identical passthrough when no-op")
	}
}

func TestOpenAIThinkingFields(t *testing.T) {
	cfg := &Config{OpenAIThinking: OpenAIThinkingBoth, DisabledMode: DisabledEffortNone}
	dis := types.APIRequest{Thinking: json.RawMessage(`{"type":"disabled"}`)}
	th, eff := OpenAIThinkingFields(dis, cfg)
	if string(th) != `{"type":"disabled"}` || eff != "none" {
		t.Fatalf("unexpected: %s %s", th, eff)
	}
	// 未开启 openaiThinking → 不透传
	th, eff = OpenAIThinkingFields(dis, nil)
	if th != nil || eff != "" {
		t.Fatalf("expected nil when disabled")
	}
}

func TestMergeAndThresholds(t *testing.T) {
	base := &Config{EffortCeiling: "max", Thresholds: &Thresholds{ThinkCharsWarn: 5000}}
	ov := &Config{EffortCeiling: "high", DisabledMode: DisabledEffortNone}
	m := Merge(base, ov)
	if m.EffortCeiling != "high" || m.DisabledMode != DisabledEffortNone {
		t.Fatalf("merge failed: %+v", m)
	}
	th := m.ResolvedThresholds()
	if th.ThinkCharsWarn != 5000 || th.ThinkCharsHigh != 20000 || th.ThinkRatioWarn != 0.75 {
		t.Fatalf("thresholds failed: %+v", th)
	}
}

func TestTrackerAndEstimate(t *testing.T) {
	tr := NewTracker()
	now := time.Now()
	tr.ObserveDelta(types.StreamDelta{Type: "content_block_start", ContentBlock: &types.ContentBlock{Type: types.ContentBlockThinking, Thinking: "ab"}}, now)
	tr.ObserveDelta(types.StreamDelta{Type: "content_block_delta", Delta: &types.DeltaContent{Type: "thinking_delta", Thinking: "cd"}}, now.Add(2*time.Second))
	tr.ObserveDelta(types.StreamDelta{Type: "content_block_delta", Index: 1, Delta: &types.DeltaContent{Type: "text_delta", Text: "hello"}}, now.Add(3*time.Second))
	tObs := tr.Finalize(1200, "end_turn")
	if tObs.ThinkingChars != 4 || tObs.TextChars != 5 || tObs.ThinkingDurationMs != 2000 {
		t.Fatalf("tracker failed: %+v", tObs)
	}
	obs := FromResponse(&types.APIResponse{
		StopReason: "max_tokens",
		Content:    []types.ContentBlock{{Type: types.ContentBlockThinking, Thinking: strings.Repeat("想", 1000)}},
		Usage:      &types.Usage{OutputTokens: 1200, ThinkingTokens: 1150},
	})
	if !obs.PureThinkingTrunc || obs.ThinkingTokens != 1150 || obs.EffectiveThinkingTokens() != 1150 {
		t.Fatalf("unexpected observation: %+v", obs)
	}
	if obs.ThinkingRatio < 0.95 {
		t.Fatalf("ratio should prefer reported tokens: %v", obs.ThinkingRatio)
	}
	est := EstimateThinkingTokens(2000, 3000, 1500, 200, 3.0, 2.0)
	if est <= 0 || est >= 2000 {
		t.Fatalf("unexpected estimate: %f", est)
	}
}
