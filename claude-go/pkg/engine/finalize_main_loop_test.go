// finalize_main_loop_test.go —— 主循环 (团队 stage 路径) 的 FinalizeTurns 验收。
//
// 团队阶段走 SubmitMessage/queryLoop, 不经过 RunIsolated。此前 FinalizeTurns 只在
// RunIsolated 生效, 严格 JSON 阶段跑满 maxTurns 时最后一轮仍是 tool_use, 阶段验证
// 拿到空文本判"产出过短"并耗尽重试。这里钉住三件事: 阈值提醒、最后一轮无工具、
// 最后一轮解出的 tool_use 不执行。
package engine

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

func TestMainLoopFinalizeTurnsStopsToolsAndForcesText(t *testing.T) {
	_, cfg := stateIdentity()
	cfg.MaxTurns = 4
	cfg.FinalizeTurns = 2
	cfg.FinalizeInstruction = "只输出 STRICT_JSON_CONTRACT 约定的 JSON，不要 Markdown。"
	// 永远回 tool_use: 没有主循环收口时, 只会一路执行到 max_turns。
	u := newGateSSEUpstream(t, 100)
	var calls atomic.Int32
	e := newGateSSEEngine(t, u, cfg, &calls)

	for range e.SubmitMessage(context.Background(), "做一份调研方案") {
	}

	reqs := u.requests()
	if len(reqs) != 4 {
		t.Fatalf("应发出 4 次请求, 实际 %d 次", len(reqs))
	}
	// turn 2 = 剩余 2 轮; turn 3 = 最后一轮。
	if !strings.Contains(reqs[2].Flat, "收口提醒") {
		t.Fatalf("剩余 2 轮的请求里没有收口提醒: %q", reqs[2].Flat)
	}
	last := reqs[3]
	if !strings.Contains(last.Flat, "最后一轮") || !strings.Contains(last.Flat, "STRICT_JSON_CONTRACT") {
		t.Fatalf("最后一轮缺少收口通牒或交付契约: %q", last.Flat)
	}
	if len(last.ToolNames) != 0 {
		t.Fatalf("最后一轮必须不暴露任何工具, 实际发出 %v", last.ToolNames)
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("工具应只在前 3 轮执行, 实际执行 %d 次 —— 最后一轮的 tool_use 被漏放了", n)
	}
}
