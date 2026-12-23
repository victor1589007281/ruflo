package botruntime

import (
	"context"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/sessionapi"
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
