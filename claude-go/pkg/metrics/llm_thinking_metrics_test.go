package metrics

import (
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/api"
)

func TestLLMThinkingMetricsRecordAndJSONL(t *testing.T) {
	dir := t.TempDir()
	c := NewCollector(dir)
	ts := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	model := "thinking-metrics-test-model"

	// 1. 常规成功思考调用: 上游未报告 ThinkingTokens, 用 ThinkingTokensEst。
	recordLLMCall(c, api.LLMCallRecord{
		Model: model, Status: "success", Timestamp: ts,
		OutputTokens: 2500, ThinkingChars: 5000, TextChars: 200,
		ThinkingTokensEst: 1500, ThinkingRatio: 0.6, ThinkingDurationMs: 4000,
	})
	// 2. 上游精确报告 ThinkingTokens > ThinkingTokensEst, 且纯思考截断。
	recordLLMCall(c, api.LLMCallRecord{
		Model: model, Status: "success", Timestamp: ts,
		OutputTokens: 2000, StopReason: "max_tokens",
		ThinkingChars: 9000, TextChars: 0, ThinkingTokens: 2000, ThinkingTokensEst: 1700,
		ThinkingRatio: 1, ThinkingDurationMs: 8000, PureThinkingTruncation: true,
	})
	// 3. 无思考的成功调用: ThinkingChars 显式记 0, ratio/duration 不记录, tokens_est 记 0。
	recordLLMCall(c, api.LLMCallRecord{
		Model: model, Status: "success", Timestamp: ts,
		OutputTokens: 300, TextChars: 800,
	})
	// 4. 配额耗尽: error 与 retry_success 各一次, 均计一次 quota_exhausted, 不计 rate_limit。
	recordLLMCall(c, api.LLMCallRecord{
		Model: model, Status: "error", ErrorKind: "quota_exhausted", Timestamp: ts,
	})
	recordLLMCall(c, api.LLMCallRecord{
		Model: model, Status: "retry_success", ErrorKind: "quota_exhausted", Timestamp: ts,
	})

	evts := readLLMEvents(t, dir)

	tc := eventsNamed(evts, MLLMThinkingChars)
	if len(tc) != 4 {
		t.Fatalf("%s events = %d, want 4 (success + retry_success 均含显式 0)", MLLMThinkingChars, len(tc))
	}
	if tc[0].Value != 5000 || tc[1].Value != 9000 || tc[2].Value != 0 || tc[3].Value != 0 {
		t.Fatalf("unexpected thinking_chars values: %v %v %v %v", tc[0].Value, tc[1].Value, tc[2].Value, tc[3].Value)
	}
	if tc[0].Module != "llm" || tc[0].Labels["model"] != model {
		t.Fatalf("unexpected event module/labels: %+v", tc[0])
	}

	txt := eventsNamed(evts, MLLMTextChars)
	if len(txt) != 4 || txt[0].Value != 200 || txt[1].Value != 0 || txt[2].Value != 800 || txt[3].Value != 0 {
		t.Fatalf("unexpected text_chars events: %+v", txt)
	}

	est := eventsNamed(evts, MLLMThinkingTokensEst)
	if len(est) != 4 || est[0].Value != 1500 || est[1].Value != 2000 || est[2].Value != 0 || est[3].Value != 0 {
		t.Fatalf("unexpected thinking_tokens_est events (上游 ThinkingTokens 应优先): %+v", est)
	}

	ratio := eventsNamed(evts, MLLMThinkingRatio)
	if len(ratio) != 3 || ratio[0].Value != 0.6 || ratio[1].Value != 1 || ratio[2].Value != 0 {
		t.Fatalf("unexpected thinking_ratio events: %+v", ratio)
	}

	dur := eventsNamed(evts, MLLMThinkingDurationMs)
	if len(dur) != 2 || dur[0].Value != 4000 || dur[1].Value != 8000 {
		t.Fatalf("unexpected thinking_duration_ms events: %+v", dur)
	}

	trunc := eventsNamed(evts, MLLMPureThinkingTrunc)
	if len(trunc) != 1 || trunc[0].Value != 1 {
		t.Fatalf("unexpected pure_thinking_truncation events: %+v", trunc)
	}

	quota := eventsNamed(evts, MLLMQuotaExhaustedCount)
	if len(quota) != 2 {
		t.Fatalf("quota_exhausted events = %d, want 2 (error + retry_success)", len(quota))
	}
	rl := eventsNamed(evts, MLLMRateLimitCount)
	if len(rl) != 0 {
		t.Fatalf("quota_exhausted must not be counted as rate_limit: %+v", rl)
	}

	// Prometheus registry 与 MetricType / catalog 目录同步。
	families, err := PrometheusRegistry().Gather()
	if err != nil {
		t.Fatalf("Gather prometheus failed: %v", err)
	}
	wantFamilies := map[string]bool{
		"claude_go_llm_thinking_chars":                 false,
		"claude_go_llm_text_chars":                     false,
		"claude_go_llm_thinking_tokens_est":            false,
		"claude_go_llm_thinking_ratio":                 false,
		"claude_go_llm_thinking_duration_ms":           false,
		"claude_go_llm_pure_thinking_truncation_count": false,
		"claude_go_llm_quota_exhausted_count":          false,
	}
	for _, mf := range families {
		if _, ok := wantFamilies[mf.GetName()]; ok {
			wantFamilies[mf.GetName()] = true
			for _, m := range mf.GetMetric() {
				// 确认 labels 数量与 llmLabels 一致 (fillLabels 补齐 13 个 label, 不多不少)。
				if len(m.GetLabel()) != 13 {
					t.Fatalf("%s label count = %d, want 13", mf.GetName(), len(m.GetLabel()))
				}
			}
		}
	}
	for name, found := range wantFamilies {
		if !found {
			t.Fatalf("prometheus family %s not registered/found", name)
		}
	}

	catNames := make(map[string]bool)
	for _, desc := range catalog {
		catNames[desc.Name] = true
	}
	for _, n := range []string{
		MLLMThinkingChars, MLLMTextChars, MLLMThinkingTokensEst, MLLMThinkingRatio,
		MLLMThinkingDurationMs, MLLMPureThinkingTrunc, MLLMQuotaExhaustedCount,
	} {
		if !catNames[n] {
			t.Fatalf("catalog missing entry for %s", n)
		}
		if MetricType[n] == "" {
			t.Fatalf("MetricType missing entry for %s", n)
		}
	}
}
