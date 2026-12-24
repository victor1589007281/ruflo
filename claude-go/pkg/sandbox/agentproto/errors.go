package agentproto

import "errors"

// 结构化错误码（Frame.Code / *Error.Code / ExecEvent.Code 取值）。
const (
	ErrCodeUnauthorized     = "unauthorized"
	ErrCodeBadVersion       = "bad_version"
	ErrCodeBadRequest       = "bad_request"
	ErrCodeBadFrame         = "bad_frame"
	ErrCodeFrameTooLarge    = "frame_too_large"
	ErrCodeLeaseFenced      = "lease_fenced"
	ErrCodeDuplicateRequest = "duplicate_request"
	ErrCodeEmptyCommand     = "empty_command"
	ErrCodeSpawnFailed      = "spawn_failed"
	ErrCodeInternal         = "internal"
	ErrCodeClosed           = "closed"
)

// Error 协议结构化错误。上层可用 errors.As 提取后按 Code 分流处理：
//   - unauthorized: 鉴权失败（Token 不匹配），绝不重试相同 token；
//   - bad_version: 协议版本不兼容；
//   - lease_fenced: 租约 epoch/leaseID 过旧或被抢占，需先重新 SetLease 再决定是否重放；
//   - duplicate_request: RequestID 已处理/在跑，不会二次执行命令；
//   - empty_command / spawn_failed: 请求参数错误或进程启动失败（不可盲目重放同一命令）；
//   - closed / 网络错误: 连接断开，由上层决定是否重连（k8sshell 负责有界重试）。
type Error struct {
	Code    string
	Message string
}

func (e *Error) Error() string {
	if e == nil {
		return "agentproto: <nil error>"
	}
	if e.Code == "" {
		return "agentproto: " + e.Message
	}
	if e.Message == "" {
		return "agentproto: " + e.Code
	}
	return "agentproto: " + e.Code + ": " + e.Message
}

// ErrorCode 从任意 error 中提取协议错误码；非 *Error 返回空串。
func ErrorCode(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
