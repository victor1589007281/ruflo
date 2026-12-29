package thinkingpolicy

import (
	"encoding/json"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestForceHTTPForEffortNone(t *testing.T) {
	pol := &Config{DisabledMode: DisabledEffortNone, EffortCeiling: "high", BudgetEffort: true}
	disabled := types.APIRequest{Model: "deepseek-v4.1-flash", Thinking: json.RawMessage(`{"type":"disabled"}`)}
	if !ForceHTTPForEffortNone(disabled, pol) {
		t.Fatal("effort_none + thinking.disabled should require HTTP /responses on WS")
	}
	enabled := types.APIRequest{Model: "deepseek-v4.1-flash", Thinking: json.RawMessage(`{"type":"enabled","budget_tokens":4096}`)}
	if ForceHTTPForEffortNone(enabled, pol) {
		t.Fatal("enabled thinking must stay on WS (not forced to HTTP)")
	}
	// 未开启 disabledMode 的 DeepSeek：保持省略 reasoning 的历史行为，不强制切 HTTP
	noMode := &Config{EffortCeiling: "high"}
	if ForceHTTPForEffortNone(disabled, noMode) {
		t.Fatal("DeepSeek without disabledMode should omit reasoning, not force HTTP")
	}
	// nil policy 永不强制
	if ForceHTTPForEffortNone(disabled, nil) {
		t.Fatal("nil policy must not force HTTP")
	}
}

func TestApplyToRequestMarksDisabledEffortNone(t *testing.T) {
	pol := &Config{DisabledMode: DisabledEffortNone}
	req := types.APIRequest{Model: "deepseek-v4.1-flash", Thinking: json.RawMessage(`{"type":"disabled"}`)}
	eff := ApplyToRequest(&req, pol)
	found := false
	for _, a := range eff.Applied {
		if a == "disabled_effort_none" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected disabled_effort_none in Applied, got %v", eff.Applied)
	}
	// 原 Anthropic thinking 字段保持不变（协议映射由 Responses 构建层负责）
	var th map[string]string
	if err := json.Unmarshal(req.Thinking, &th); err != nil || th["type"] != "disabled" {
		t.Fatalf("req.Thinking must remain disabled, got %s", string(req.Thinking))
	}
}
