package remotecontrol

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/engine"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// budget_cancel.go — BudgetContract 与取消归因共享辅助（native / native_detached / TurnController 共用，
// 保证两条执行轨道的归因逻辑只有一份实现、绝不漂移）。
//
// 注意依赖方向：本文件只依赖 pkg/budget、pkg/termreason、pkg/engine，不直接 import pkg/api；
// api.ErrFirstTokenTimeout / ErrRetryBudgetExhausted 由 feishu 层转换为 *termreason.ReasonError 后传回，
// termreason.ClassifyTurnEnd 内部也能识别文本与哨兵。

func cancelReasonV1Enabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("CANCEL_REASON_V1")))
	return v == "true" || v == "1"
}

func budgetMaxTurnsUnlimitedDefault() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("BUDGET_MAX_TURNS_UNLIMITED_DEFAULT")))
	return v == "true" || v == "1"
}

// resolveTurnBudget 在 BUDGET_CONTRACT_V1 开启时按 §3.2.3 字段级独立继承合并本回合生效预算：
//
//  1. itemBudget（/rc/messages body.budget 透传到 OutboxItem.Budget，最高优先级）
//  2. cfg.Budget（会话级默认预算）
//  3. legacySession（cfg.MaxTurns / cfg.MaxTokens 旧平铺正整数投影为 bounded）
//  4. platformDefault（受 BUDGET_MAX_TURNS_UNLIMITED_DEFAULT 控制 maxTurns 平台默认）
//
// 返回冻结 Effective 后的契约副本；flag 关闭时返回 (nil, nil)。
func resolveTurnBudget(itemBudget *budget.Contract, cfg SessionConfig) (*budget.Contract, error) {
	if !budget.Enabled() {
		return nil, nil
	}
	sessLegacy := budget.New(budget.SourceSessionConfig)
	sessLegacy.MaxTurns = budget.FromLegacyIntCompat(cfg.MaxTurns, "maxTurns")
	sessLegacy.MaxTokens = budget.FromLegacyIntCompat(cfg.MaxTokens, "maxTokens")
	plat := budget.New(budget.SourcePlatformDefault)
	if budgetMaxTurnsUnlimitedDefault() {
		plat.MaxTurns = budget.Unlimited()
	}
	merged, err := budget.MergePriority(budget.SanitizeLegacyContract(itemBudget), budget.SanitizeLegacyContract(cfg.Budget), sessLegacy, plat)
	if err != nil {
		// 显式结构化入参（itemBudget / cfg.Budget）已在入口严格校验；此处失败只可能来自旧平铺
		// cfg.MaxTurns / cfg.MaxTokens 正整数低于新契约下界（如历史 MaxTokens=1000），按旧平铺值宽松合并。
		if itemBudget != nil || cfg.Budget != nil {
			return nil, fmt.Errorf("%w: invalid budget: %v", ErrInvalidInput, err)
		}
		merged = mergeBudgetPriorityLoose(sessLegacy, plat)
	}
	return merged.FreezeEffective(), nil
}

// mergeBudgetPriorityLoose 仅用于旧平铺会话字段低于新契约下界时的兼容合并：逐字段取首个非 inherit，
// 不施加范围校验。
func mergeBudgetPriorityLoose(layers ...*budget.Contract) *budget.Contract {
	pick := func(f func(*budget.Contract) budget.Bound) budget.Bound {
		for _, l := range layers {
			if l == nil {
				continue
			}
			b := f(l)
			m := b.Mode
			if m == "" {
				m = budget.ModeInherit
			}
			if m != budget.ModeInherit {
				if m != budget.ModeBounded {
					b.Value = nil
				}
				return b
			}
		}
		return budget.Inherit()
	}
	out := &budget.Contract{
		SchemaVersion:  1,
		WallTimeoutSec: pick(func(c *budget.Contract) budget.Bound { return c.WallTimeoutSec }),
		MaxTurns:       pick(func(c *budget.Contract) budget.Bound { return c.MaxTurns }),
		MaxTokens:      pick(func(c *budget.Contract) budget.Bound { return c.MaxTokens }),
		Source:         budget.SourcePlatformDefault,
	}
	for _, l := range layers {
		if l == nil {
			continue
		}
		nonInherit := func(b budget.Bound) bool { return b.Mode != "" && b.Mode != budget.ModeInherit }
		if nonInherit(l.WallTimeoutSec) || nonInherit(l.MaxTurns) || nonInherit(l.MaxTokens) {
			if l.Source != "" {
				out.Source = l.Source
				out.SourceDetail = l.SourceDetail
			}
			break
		}
	}
	eff := out.ComputeEffective()
	out.Effective = &eff
	return out.FreezeEffective()
}

// applyBudgetRunOverrides 把已解析预算中的 maxTurns 映射到 RunOverrides 指针覆盖字段。
// 绝不把 run 级 MaxTokens 预算写进 ov.MaxTokens / ov.MaxTokensOverride / ov.Budget（那些是引擎单次请求输出 token 上限），
// run 级 token 预算统一由 installNativeRunBudget（RunBudgetGate）执行。
// 返回本回合 run 级 token 预算上限（0 = 不施加本回合覆盖，由调用方决定是否用 cfg.MaxTokens）。
func applyBudgetRunOverrides(ov *engine.RunOverrides, b *budget.Contract) (runMaxTokens int) {
	if ov == nil || b == nil || !budget.Enabled() {
		return 0
	}
	switch b.MaxTurns.Mode {
	case budget.ModeBounded:
		if b.MaxTurns.Value != nil {
			v := *b.MaxTurns.Value
			ov.MaxTurnsOverride = &v
			ov.MaxTurns = v
		}
	case budget.ModeUnlimited:
		z := 0
		ov.MaxTurnsOverride = &z
		ov.MaxTurns = 0
	}
	if b.MaxTokens.Mode == budget.ModeBounded && b.MaxTokens.Value != nil {
		return *b.MaxTokens.Value
	}
	return 0
}

// nativeBudgetWallTimeout 返回本回合预算墙钟（wallTimeoutSec 在该回合预算内映射为 turn_timeout）。
// 未配置 bounded wallTimeoutSec 时返回 (0, nil)。
func nativeBudgetWallTimeout(b *budget.Contract) (time.Duration, *budget.TimeoutCause) {
	if b == nil || !budget.Enabled() {
		return 0, nil
	}
	sec := int64(0)
	if b.WallTimeoutSec.Mode == budget.ModeBounded && b.WallTimeoutSec.Value != nil {
		sec = int64(*b.WallTimeoutSec.Value)
	} else if b.Effective != nil && b.Effective.WallTimeoutSec != nil {
		sec = *b.Effective.WallTimeoutSec
	}
	if sec <= 0 {
		return 0, nil
	}
	return time.Duration(sec) * time.Second, &budget.TimeoutCause{
		Kind:     budget.TimeoutKindTurn,
		LimitSec: float64(sec),
		Source:   b.Source,
	}
}

// causeForInterruptRequest 由 InterruptRequest 构造标准 *termreason.Cause。
func causeForInterruptRequest(req InterruptRequest, code termreason.Code, source string) *termreason.Cause {
	if source == "" {
		source = termreason.DefaultSource(code)
	}
	limit := ""
	if req.TimeoutSec > 0 && (code == termreason.TurnTimeout || code == termreason.WallTimeout) {
		limit = fmt.Sprintf("%ds", req.TimeoutSec)
	}
	return &termreason.Cause{Code: code, Source: source, Limit: limit}
}

// normalizeInterruptReason 校验并归一 InterruptRequest 的 reason / source。
func normalizeInterruptReason(req InterruptRequest) (code termreason.Code, source string, err error) {
	raw := strings.TrimSpace(req.Reason)
	if raw == "" {
		raw = string(termreason.UserCancel)
	}
	if !termreason.IsValidCode(raw) {
		return "", "", ErrInvalidCancelReason
	}
	code = termreason.Code(raw)
	source = strings.TrimSpace(req.Source)
	if source == "" {
		source = termreason.DefaultSource(code)
	}
	return code, source, nil
}

// classifyNativeOutcomeV1 是 flag CANCEL_REASON_V1 开启时 native 与 native_detached 共用的终态归因函数。
//
// 判定优先级（与 §3.4.4 矩阵一致）：
//  1. 已发生的超时（budgetCtx Err()==DeadlineExceeded 或 TimeoutCause）→ failed + turn_timeout / wall_timeout + TimedOut=true；
//  2. 取消（*termreason.Cause / *ReasonError cause、legacy nativeRunCancelCause、localReason、裸 cancel）：
//     user_cancel / shutdown_drain / parent_cancel → cancelled；timeout/service_restart → failed；
//  3. run 级 token 预算耗尽（budgetExceeded 且未超时未取消）→ failed + max_tokens；
//  4. termreason.ClassifyTurnEnd（覆盖 max_turns、max_tokens、first_byte_timeout、upstream_error 及 NULL 边界）；
//  5. 正常完成 → completed + CancelReason=""。
func classifyNativeOutcomeV1(budgetCtx, runCtx context.Context, localReason string, err error, base TurnRunResult, budgetExceeded bool, budgetLimit, budgetSpent int) TurnRunResult {
	if budgetCtx == nil {
		budgetCtx = runCtx
	}
	out := base
	out.CancelReason = ""
	out.CancelSource = ""
	out.ErrText = ""
	out.TimedOut = false

	isTimeoutCtx := budgetCtx != nil && errors.Is(budgetCtx.Err(), context.DeadlineExceeded)
	// 0. 终态先行保护：引擎明确正常返回（err == nil 且未触发 run token 预算且 base.Status 为 completed/空）时，
	// 不被紧随其后的并发 Interrupt 翻转成取消。
	if err == nil && !budgetExceeded && (base.Status == "" || base.Status == "completed") {
		// 但若 streamer 显式返回了非空 base.CancelReason（如 first_byte 等）则交给 ClassifyTurnEnd 处理。
		if base.CancelReason == "" {
			out.Status = "completed"
			return out
		}
	}
	// 1. 超时优先（预算墙钟 WithTimeoutCause 到期，或父级 deadline 传导）。
	if isTimeoutCtx {
		st, code, src, msg := termreason.ClassifyTurnEnd(budgetCtx, err, termreason.TerminalInfo{CancelReason: string(termreason.TurnTimeout)})
		if code != termreason.WallTimeout && code != termreason.TurnTimeout {
			code = termreason.TurnTimeout
			st = termreason.StatusFor(code)
			src = termreason.SourceOf(budgetCtx, runCtx, code)
			msg = (&termreason.Cause{Code: code, Source: src}).Error()
		}
		if msg == "" {
			msg = string(code)
		}
		out.Status = st
		out.CancelReason = string(code)
		out.CancelSource = src
		out.ErrText = msg
		out.TimedOut = true
		return out
	}

	// 2a. 兼容 legacy NativeRunner.Interrupt/Dispose(kill=true) 的本地 nativeRunCancelCause（未带 *termreason.Cause）。
	if budgetCtx == nil || budgetCtx.Err() != nil {
		rawCause := context.Cause(budgetCtx)
		legacyReason := nativeCancelCauseReason(rawCause)
		if legacyReason == "" && localReason != "" {
			// localReason 兜底仅在 context.Cause 不是显式 *termreason.Cause 时使用。
			var tc *termreason.Cause
			if !errors.As(rawCause, &tc) {
				legacyReason = localReason
			}
		}
		switch legacyReason {
		case CancelReasonUserInterrupt:
			out.Status = "cancelled"
			out.CancelReason = string(termreason.UserCancel)
			out.CancelSource = termreason.DefaultSource(termreason.UserCancel)
			out.ErrText = "interrupted by user"
			return out
		case CancelReasonRunnerDispose:
			out.Status = "cancelled"
			out.CancelReason = string(termreason.ShutdownDrain)
			out.CancelSource = termreason.DefaultSource(termreason.ShutdownDrain)
			out.ErrText = "native runner disposed"
			return out
		}
	}

	// 3. run 级 token 预算耗尽（ctx 未取消）：优先于通用错误文本归类。
	if budgetExceeded && (budgetCtx == nil || budgetCtx.Err() == nil) {
		out.Status = "failed"
		out.CancelReason = string(termreason.MaxTokens)
		out.CancelSource = termreason.DefaultSource(termreason.MaxTokens)
		out.ErrText = fmt.Sprintf("max_tokens_exhausted: run token budget exceeded (limit=%d, spent=%d)", budgetLimit, budgetSpent)
		return out
	}

	// 4. 统一走 termreason.ClassifyTurnEnd（内部已处理 *termreason.Cause、*ReasonError、first_byte_timeout 等）。
	st, code, src, msg := termreason.ClassifyTurnEnd(budgetCtx, err, termreason.TerminalInfo{
		Status:       base.Status,
		CancelReason: base.CancelReason,
		ErrText:      base.ErrText,
	})
	if st == "completed" {
		// 防御：res.Status 明确非 completed 但 ClassifyTurnEnd 未见错误时尊重非 completed 状态。
		if base.Status != "" && base.Status != "completed" {
			st = base.Status
			if st == "interrupted" {
				st = "cancelled"
			}
			if base.CancelReason != "" && termreason.IsValidCode(base.CancelReason) {
				code = termreason.Code(base.CancelReason)
				st = termreason.StatusFor(code)
			}
			msg = base.ErrText
		} else {
			return out
		}
	}
	out.Status = st
	if code != "" {
		out.CancelReason = string(code)
	}
	if src != "" {
		out.CancelSource = src
	} else if out.CancelReason != "" {
		out.CancelSource = termreason.SourceOf(budgetCtx, runCtx, termreason.Code(out.CancelReason))
	}
	if base.CancelSource != "" && base.CancelReason == out.CancelReason && (budgetCtx == nil || budgetCtx.Err() == nil) {
		out.CancelSource = base.CancelSource
		if base.ErrText != "" {
			msg = base.ErrText
		}
	}
	if msg == "" {
		msg = base.ErrText
		if msg == "" && err != nil {
			msg = err.Error()
		}
	}
	out.ErrText = msg
	out.TimedOut = out.CancelReason == string(termreason.TurnTimeout) || out.CancelReason == string(termreason.WallTimeout)
	return out
}
