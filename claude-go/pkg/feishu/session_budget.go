package feishu

import (
	"context"
	"fmt"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/engine"
	"github.com/anthropic/claude-go/pkg/engine/internal_hook"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// turnBudgetAppliedKey 标记本回合预算（轮数覆盖、墙钟、run 级 token 闸门）已经由
// 调用方（native runner / worker runtime / 直接会话入口）解析并应用完毕。
// ReserveAndRunStream 看到该标记后不再重复解析，避免覆盖已有覆盖或重复包墙钟。
type turnBudgetAppliedKey struct{}

// MarkTurnBudgetApplied 标记 ctx 上的回合预算已应用（幂等、nil-safe）。
func MarkTurnBudgetApplied(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if TurnBudgetAppliedFromContext(ctx) {
		return ctx
	}
	return context.WithValue(ctx, turnBudgetAppliedKey{}, true)
}

// TurnBudgetAppliedFromContext 报告 ctx 是否已标记回合预算应用。
func TurnBudgetAppliedFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(turnBudgetAppliedKey{}).(bool)
	return v
}

// specHasExplicitTurnBudget 报告 spec 是否显式声明了任何回合预算维度。
// 没有显式预算的会话保持 legacy 引擎默认配置（含测试里手工设置的 Config.MaxTurns）。
func specHasExplicitTurnBudget(sp sessionapi.Spec) bool {
	if sp.Budget != nil || sp.MaxTurns > 0 || sp.MaxTurnsUnlimited || sp.MaxTokens > 0 {
		return true
	}
	return false
}

// applySessionTurnBudget 为直接会话入口（ProcessMessage / ProcessMessageStream /
// ReserveAndRunStream）应用 spec 声明的三态预算。仅在 BUDGET_CONTRACT_V1 开启、
// 调用方尚未应用预算、且 spec 显式声明预算时生效；否则原样返回（legacy 行为不变）。
// 绝不为 inherit 生成 MaxTurnsOverride，也绝不把 run 级 MaxTokens 写进 ov.Budget/MaxTokens。
func (sm *SessionManager) applySessionTurnBudget(ctx context.Context, sess *Session) (context.Context, func(), error) {
	noop := func() {}
	if !budget.Enabled() || ctx == nil || TurnBudgetAppliedFromContext(ctx) || sm == nil || sess == nil || sess.Engine == nil {
		return ctx, noop, nil
	}
	sp, has := sm.specFor(sess.ChatID)
	if !has || !specHasExplicitTurnBudget(sp) {
		return ctx, noop, nil
	}
	tb, err := resolveWorkerTurnBudget(sp, true)
	if err != nil {
		return ctx, noop, err
	}
	if tb == nil {
		return ctx, noop, nil
	}
	ov, _ := engine.RunOverridesFromContext(ctx)
	if ov.MaxTurnsOverride == nil {
		applyWorkerBudgetRunOverrides(&ov, tb)
	}
	// 绝不设置 ov.Budget / ov.MaxTokens：它们是单次请求输出上限，不是 run 级 token 预算。
	ctx = engine.WithRunOverrides(ctx, ov)

	cancelWall := func() {}
	if dur, tc := workerBudgetWallTimeout(tb); dur > 0 {
		ctx, cancelWall = context.WithTimeoutCause(ctx, dur, tc)
	}
	restoreGate := func() {}
	switch tb.MaxTokens.Mode {
	case budget.ModeBounded:
		if tb.MaxTokens.Value != nil {
			old := sess.Engine.RunBudget
			sess.Engine.RunBudget = internal_hook.NewRunBudgetGate(*tb.MaxTokens.Value)
			restoreGate = func() { sess.Engine.RunBudget = old }
		}
	case budget.ModeUnlimited:
		// 显式 unlimited 必须清掉上一回合可能残留的 run 级 token 闸门，回合结束还原。
		old := sess.Engine.RunBudget
		sess.Engine.RunBudget = nil
		restoreGate = func() { sess.Engine.RunBudget = old }
	}
	ctx = MarkTurnBudgetApplied(ctx)
	return ctx, func() {
		restoreGate()
		cancelWall()
	}, nil
}

// maxTurnsFallbackForRun 按 ctx 的显式轮数覆盖计算 max_turns 错误兜底值：
// 显式 unlimited（*MaxTurnsOverride==0）时返回 0，绝不再误报 Config.MaxTurns=40。
func maxTurnsFallbackForRun(ctx context.Context, cfgMaxTurns int) int {
	if ov, ok := engine.RunOverridesFromContext(ctx); ok && ov.MaxTurnsOverride != nil {
		v := *ov.MaxTurnsOverride
		if v < 0 {
			return 0
		}
		return v
	}
	return cfgMaxTurns
}

// sanitizeSpecBudget 对持久化/legacy spec.Budget 做兼容归一（越界平铺值→unlimited、零值/inherit
// 剥除 value）并严格校验；非法 mode / 负数边界 / 低于下界的显式值仍报错（HTTP 映射 400）。
func sanitizeSpecBudget(sp sessionapi.Spec) (sessionapi.Spec, error) {
	if sp.Budget == nil {
		return sp, nil
	}
	san := budget.SanitizeLegacyContract(sp.Budget)
	if err := san.Validate(); err != nil {
		return sp, fmt.Errorf("%w: invalid budget: %v", sessionapi.ErrInvalidSpec, err)
	}
	if nb, err := budget.NormalizeAndValidate(san); err == nil {
		sp.Budget = nb
	} else {
		sp.Budget = san
	}
	return sp, nil
}
