package internal_hook

import (
	"context"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestAutoModeHookWithAutoPlanDisabledSkipsComplexAutoPlan(t *testing.T) {
	complexPrompt := "帮我设计并实现一个多文件功能，并且需要数据库迁移，同时要补充测试。"
	var planCalls []bool
	h := newAutoModeHook("heuristic", func(on bool) { planCalls = append(planCalls, on) }, nil, false)

	// 1) 普通 ctx：复杂任务照常进自动规划。
	res, err := h.Execute(preReqCtx([]types.Message{userMsg(complexPrompt)}, 0))
	if err != nil || res == nil {
		t.Fatalf("普通 ctx 下复杂任务应进入自动规划: res=%v err=%v", res, err)
	}
	if len(planCalls) != 1 || !planCalls[0] {
		t.Fatalf("普通 ctx 应调用 SetPlanMode(true): %v", planCalls)
	}

	// 2) 禁用 ctx：不注入规划引导；若上一轮遗留 autoPlanActive=true，则复位并清 plan flag。
	planCalls = nil
	c := preReqCtx([]types.Message{userMsg(complexPrompt)}, 0)
	c.Ctx = WithAutoPlanDisabled(context.Background())
	res2, err := h.Execute(c)
	if err != nil || res2 != nil {
		t.Fatalf("禁用 ctx 不应返回注入结果: res=%v err=%v", res2, err)
	}
	if len(planCalls) != 1 || planCalls[0] != false {
		t.Fatalf("禁用 ctx 应清理遗留 autoPlanActive 状态并调用 SetPlanMode(false): %v", planCalls)
	}

	// 3) 未遗留 active 状态时：禁用 ctx 连 SetPlanMode 都不调用。
	planCalls = nil
	if _, err := h.Execute(c); err != nil {
		t.Fatal(err)
	}
	if len(planCalls) != 0 {
		t.Fatalf("无遗留状态时不应调用 SetPlanMode: %v", planCalls)
	}
}
