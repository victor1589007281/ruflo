package botruntime

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// classifyRunError 将 exec.Run 的错误分类为运行终态：failed / ambiguous / cancelled，
// 或在 RunStateReader 查到确定 completed 终态时恢复为 completed（reply 一并返回）。
// 绝不自动重发 ambiguous 的运行。
func classifyRunError(err error, exec sessionapi.SessionExecutor, sessionID, hostRunID string) (state, reply, errText string) {
	if err == nil {
		return "", "", ""
	}
	msg := err.Error()
	errText = msg
	if errText == "" {
		errText = "未知运行错误"
	}

	// 1. 明确的整体超时 / deadline exceeded → failed（不盲目重试）。
	if errors.Is(err, context.DeadlineExceeded) || strings.Contains(strings.ToLower(msg), "context deadline exceeded") {
		return botcontract.RunStateFailed, "", "执行超时（deadline exceeded）: " + errText
	}
	if errors.Is(err, context.Canceled) {
		return botcontract.RunStateCancelled, "", "执行被取消: " + errText
	}

	// 1b. max_turns_exhausted / max_turns / session_busy 是确定的未完成终态，必须判 failed，
	// 放在 network 判断之前，绝不能落入 RunStateReader 恢复 completed 的分支。
	lowerMsg := strings.ToLower(msg)
	if strings.Contains(lowerMsg, "max_turns_exhausted") || strings.Contains(lowerMsg, "max_turns") {
		return botcontract.RunStateFailed, "", errText
	}
	if strings.Contains(lowerMsg, "session_busy:") {
		return botcontract.RunStateFailed, "", errText
	}

	// 2. 网络类不确定错误 → 查 RunStateReader；查不到确定终态则保持 ambiguous 并禁止自动重发。
	if isNetworkUncertain(err, msg) {
		if reader, ok := exec.(sessionapi.RunStateReader); ok {
			for attempt := 0; attempt < 3; attempt++ {
				sr, found := reader.LookupRun(sessionID, hostRunID)
				if found {
					switch sr.Status {
					case sessionapi.RunCompleted:
						return botcontract.RunStateCompleted, sr.Reply, ""
					case sessionapi.RunFailed:
						et := sr.Error
						if et == "" {
							et = "远端 run 档案标记 failed"
						}
						return botcontract.RunStateFailed, "", et
					case sessionapi.RunCancelled:
						return botcontract.RunStateCancelled, sr.Reply, sr.Error
					}
				}
				if attempt < 2 {
					time.Sleep(100 * time.Millisecond)
				}
			}
		}
		return botcontract.RunStateAmbiguous, "", "运行结果不确定（网络异常且未查到确定终态，禁止自动重发）: " + errText
	}

	return botcontract.RunStateFailed, "", errText
}

func isNetworkUncertain(err error, msg string) bool {
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	m := strings.ToLower(msg)
	patterns := []string{
		"connection reset", "unexpected eof", "eof", "broken pipe",
		"dial tcp", "no such host", "network is unreachable", "connection refused",
		"tls handshake", "bad gateway", "service unavailable", "gateway timeout",
		"status 502", "status 503", "status 504", "502 bad", "503 service", "504 gateway",
		"i/o timeout", "transport connection", "remote closed", "use of closed network connection",
	}
	for _, p := range patterns {
		if strings.Contains(m, p) {
			return true
		}
	}
	return false
}

// classifyRunErrorWithReason 在保持 classifyRunError 三返回值签名与 legacy 行为不变的前提下，
// 额外返回 cancel_reason / cancel_source：
//   - CANCEL_REASON_V1 关闭（默认）时完全沿用 legacy state/reply/errText，且 reason/source 为空；
//   - CANCEL_REASON_V1 开启时：typed reason（ctx cause / ReasonError / Cause / ReasonCode()）优先；
//     无 typed reason 时仅对明确的超时、取消、max_turns/max_tokens 与真实网络传输错误做语义映射；
//     普通业务错误保持 NULL（reason/source 为空），不用宽松子串把业务文本里的 "503"/"stream" 误判为 upstream_error。
func classifyRunErrorWithReason(ctx context.Context, err error, exec sessionapi.SessionExecutor, sessionID, hostRunID string) (state, reply, errText, reason, source string) {
	if err == nil {
		return "", "", "", "", ""
	}
	lState, lReply, lErrText := classifyRunError(err, exec, sessionID, hostRunID)
	if !cancelReasonV1Enabled() {
		return lState, lReply, lErrText, "", ""
	}

	var code termreason.Code
	var src string
	typed := false

	// 1. 高信号：ctx cause（优先级高于上游重试耗尽等包装错误）。
	if ctx != nil && ctx.Err() != nil {
		if c := termreason.CauseFromContext(ctx); c != nil && termreason.Valid(c.Code) {
			code, src, typed = c.Code, c.Source, true
		}
	}

	// 2. typed error 链：ReasonError（含 sessionapi.RunCancelledError 包装）、termreason.Cause、TimeoutCause、ReasonCode()。
	if !typed || ctx == nil || ctx.Err() == nil {
		var re *termreason.ReasonError
		var tc *termreason.Cause
		var bc *budget.TimeoutCause
		var rc interface{ ReasonCode() termreason.Code }
		switch {
		case errors.As(err, &re) && re != nil:
			if !termreason.Valid(re.Code) {
				// 空/非法 Code 边界：不写错误 reason，保持 legacy 归类。
				return lState, lReply, lErrText, "", ""
			}
			code, src, typed = re.Code, re.Source, true
		case errors.As(err, &tc) && tc != nil:
			if !termreason.Valid(tc.Code) {
				return lState, lReply, lErrText, "", ""
			}
			code, src, typed = tc.Code, tc.Source, true
		case errors.As(err, &bc) && bc != nil:
			if bc.Kind == budget.TimeoutKindWall || bc.Kind == string(termreason.WallTimeout) {
				code = termreason.WallTimeout
			} else {
				code = termreason.TurnTimeout
			}
			typed = true
		case errors.As(err, &rc) && rc != nil:
			if c := rc.ReasonCode(); termreason.Valid(c) {
				code, typed = c, true
			}
		}
	}

	// 3. 非 typed 的高信号语义（sentinel / 精确文本），不做宽泛启发式。
	lowerMsg := strings.ToLower(err.Error())
	if !typed {
		switch {
		case errors.Is(err, context.DeadlineExceeded) || strings.Contains(lowerMsg, "context deadline exceeded"):
			code, typed = termreason.TurnTimeout, true
		case errors.Is(err, sessionapi.ErrRunCancelled):
			code, src, typed = termreason.UserCancel, "user", true
		case errors.Is(err, context.Canceled):
			code, typed = termreason.ParentCancel, true
		case strings.Contains(lowerMsg, "max_tokens_exhausted"):
			code, typed = termreason.MaxTokens, true
		case strings.Contains(lowerMsg, "max_turns_exhausted") || strings.Contains(lowerMsg, "max_turns"):
			code, typed = termreason.MaxTurns, true
		case strings.Contains(lowerMsg, "upstream_first_byte_timeout") || strings.Contains(lowerMsg, "first_byte_timeout"):
			code, typed = termreason.FirstByteTimeout, true
		case strings.Contains(lowerMsg, "llm_retry_budget_exhausted"):
			code, typed = termreason.UpstreamError, true
		case lState != botcontract.RunStateAmbiguous && isGenuineNetworkTransport(err, lowerMsg):
			code, typed = termreason.UpstreamError, true
		}
	}

	if code == "" || !termreason.Valid(code) {
		return lState, lReply, lErrText, "", ""
	}
	if lState == botcontract.RunStateAmbiguous && !isTypedReasonErr(err) {
		// 未确定终态的网络异常保持 ambiguous，不贴取消/失败原因。
		return lState, lReply, lErrText, "", ""
	}

	// cancel_source 必须是运行组件/执行来源，不混用 budget.Source（schedule_policy/api_request 等预算来源）。
	if code == termreason.TurnTimeout || code == termreason.WallTimeout {
		switch src {
		case "", budget.SourceSchedulePolicy, budget.SourceScheduleOverride:
			if strings.HasPrefix(src, "schedule") {
				src = "schedule"
			} else {
				src = "botruntime"
			}
		case budget.SourceRoleMeta, budget.SourceAPIRequest, budget.SourcePlatformDefault:
			src = "botruntime"
		}
	}
	if src == "" {
		src = termreason.DefaultSource(code)
	}

	finalState := lState
	switch code {
	case termreason.UserCancel, termreason.ShutdownDrain, termreason.ParentCancel:
		finalState = botcontract.RunStateCancelled
	case termreason.TurnTimeout:
		if cancelStrictStatusMapEnabled() {
			finalState = botcontract.RunStateFailed
		} else {
			// 兼容窗口期：仅 turn_timeout 保留 cancelled 状态习惯但写 cancel_reason='turn_timeout'（§3.6.2）；
			// wall_timeout 与其余超时按 D2 直接落 failed，与 webapp statusForCancelReason 保持一致。
			finalState = botcontract.RunStateCancelled
		}
	default:
		if termreason.StatusFor(code) == "cancelled" {
			finalState = botcontract.RunStateCancelled
		} else {
			finalState = botcontract.RunStateFailed
		}
	}
	if finalState == botcontract.RunStateCompleted || finalState == botcontract.RunStateAmbiguous {
		return finalState, lReply, lErrText, "", ""
	}
	outErr := lErrText
	if outErr == "" {
		outErr = string(code)
	}
	if finalState == botcontract.RunStateCancelled {
		// cancelled 不带“部分成果误当回复”的 reply（与 legacy cancelled 分支一致）。
		return finalState, "", outErr, string(code), src
	}
	if lState == botcontract.RunStateFailed && code == termreason.MaxTurns {
		return finalState, lReply, outErr, string(code), src
	}
	return finalState, lReply, outErr, string(code), src
}

func isTypedReasonErr(err error) bool {
	var re *termreason.ReasonError
	var tc *termreason.Cause
	return errors.As(err, &re) || errors.As(err, &tc)
}

func isGenuineNetworkTransport(err error, lowerMsg string) bool {
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	patterns := []string{
		"connection reset", "broken pipe", "dial tcp", "no such host", "connection refused",
		"network is unreachable", "tls handshake timeout", "tls handshake failure",
		"bad gateway", "service unavailable", "gateway timeout",
		"status 502", "status 503", "status 504", "502 bad gateway", "503 service", "504 gateway",
		"i/o timeout", "transport connection", "use of closed network connection",
	}
	for _, p := range patterns {
		if strings.Contains(lowerMsg, p) {
			return true
		}
	}
	return false
}
