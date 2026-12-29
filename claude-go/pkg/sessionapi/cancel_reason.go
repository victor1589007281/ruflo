package sessionapi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// RunCancelledError 携带具体 cancel_reason 的远端/外部回合终态错误（§3.3.3/G7）。
// 嵌入 *termreason.ReasonError 使 errors.As(err, &re) 可直接读到 Code/Source，
// 同时 Is(ErrRunCancelled) 命中旧哨兵，保持既有调用方兼容。
type RunCancelledError struct {
	*termreason.ReasonError
}

func (r *RunCancelledError) Unwrap() error {
	if r == nil {
		return nil
	}
	return r.ReasonError
}

func (r *RunCancelledError) Is(target error) bool {
	if r == nil {
		return false
	}
	if target == ErrRunCancelled {
		return true
	}
	if r.ReasonError == nil {
		return false
	}
	return r.ReasonError.Is(target)
}

// cloneBudgetContract 深拷贝 Budget 契约（含各 Bound.Value 与 Effective 指针），避免共享可变指针。
func cloneBudgetContract(c *budget.Contract) *budget.Contract {
	if c == nil {
		return nil
	}
	out := *c
	if c.WallTimeoutSec.Value != nil {
		v := *c.WallTimeoutSec.Value
		out.WallTimeoutSec.Value = &v
	}
	if c.MaxTurns.Value != nil {
		v := *c.MaxTurns.Value
		out.MaxTurns.Value = &v
	}
	if c.MaxTokens.Value != nil {
		v := *c.MaxTokens.Value
		out.MaxTokens.Value = &v
	}
	if c.Effective != nil {
		eff := *c.Effective
		if eff.WallTimeoutSec != nil {
			v := *eff.WallTimeoutSec
			eff.WallTimeoutSec = &v
		}
		if eff.MaxTurns != nil {
			v := *eff.MaxTurns
			eff.MaxTurns = &v
		}
		if eff.MaxTokens != nil {
			v := *eff.MaxTokens
			eff.MaxTokens = &v
		}
		out.Effective = &eff
	}
	return &out
}

// normalizeBudgetCopy 归一预算副本（先做旧落盘兼容归一：越界平铺值→unlimited、零值→inherit，
// 再剥离 inherit/unlimited 的 Value 并补 SchemaVersion/Source）；校验失败时退回兼容归一后的深拷贝，
// 绝不修改调用方传入的指针。
func normalizeBudgetCopy(c *budget.Contract) *budget.Contract {
	if c == nil {
		return nil
	}
	san := budget.SanitizeLegacyContract(c)
	if nb, err := budget.NormalizeAndValidate(san); err == nil {
		return nb
	}
	return cloneBudgetContract(san)
}

// turnCancelReasonFields 从远端 turn 视图读取 camelCase / snake_case 别名。
func (t webappTurnResp) cancelFields() (reason, source string) {
	reason = strings.TrimSpace(t.CancelReason)
	if reason == "" {
		reason = strings.TrimSpace(t.CancelReasonSnake)
	}
	source = strings.TrimSpace(t.CancelSource)
	if source == "" {
		source = strings.TrimSpace(t.CancelSourceSnake)
	}
	return reason, source
}

// remoteTerminalReasonError 把远端 cancelled/failed 终态映射为携带 cancelReason 的 *RunCancelledError。
// 返回 nil 表示远端未给出合法 cancelReason，调用方应保持旧错误格式。
func remoteTerminalReasonError(turnID, status string, view webappTurnResp) *RunCancelledError {
	codeStr, src := view.cancelFields()
	if codeStr == "" || !termreason.IsValidCode(codeStr) {
		return nil
	}
	code := termreason.Code(codeStr)
	if src == "" {
		src = termreason.DefaultSource(code)
	}
	msg := strings.TrimSpace(view.Error)
	if msg == "" {
		msg = strings.TrimSpace(view.Reply)
	}
	detail := msg
	if detail == "" {
		detail = "status=" + status
	}
	base := detail
	if !strings.HasPrefix(detail, string(code)+":") {
		base = (&termreason.Cause{Code: code, Source: src, Detail: detail}).Error()
	}
	re := termreason.NewReasonError(code, src, fmt.Sprintf("%s (turn_id=%s)", base, turnID), nil)
	return &RunCancelledError{ReasonError: re}
}

// localContextReasonError 在调用方 ctx 取消/超时时构造带具体 cause 的 *termreason.ReasonError。
// Unwrap 链保留 ctx.Err()，使 errors.Is(context.DeadlineExceeded) / errors.Is(context.Canceled) 成立。
func localContextReasonError(ctx context.Context) (re *termreason.ReasonError, timeoutSec int) {
	code := termreason.FromContext(ctx)
	if code == "" {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			code = termreason.TurnTimeout
		} else {
			code = termreason.ParentCancel
		}
	}
	src := termreason.SourceOf(ctx, nil, code)
	var detail string
	var tc *budget.TimeoutCause
	if errors.As(context.Cause(ctx), &tc) && tc != nil {
		if tc.Kind == budget.TimeoutKindWall {
			code = termreason.WallTimeout
		} else if tc.Kind == budget.TimeoutKindTurn {
			code = termreason.TurnTimeout
		}
		detail = tc.Error()
		if tc.LimitSec > 0 {
			timeoutSec = int(math.Round(tc.LimitSec))
		}
	}
	var rc *termreason.Cause
	if detail == "" && errors.As(context.Cause(ctx), &rc) && rc != nil {
		if rc.Source != "" {
			src = rc.Source
		}
		detail = rc.Error()
	}
	if src == "" {
		src = termreason.DefaultSource(code)
	}
	if detail == "" {
		detail = string(code)
	}
	msg := fmt.Sprintf("%s (ctx_err=%v)", detail, ctx.Err())
	re = termreason.NewReasonError(code, src, msg, ctx.Err())
	return re, timeoutSec
}
