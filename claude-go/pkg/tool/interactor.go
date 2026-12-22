package tool

import (
	"context"
	"encoding/json"
	"time"
)

// Interactor 是远程交互通道（Remote Control 审批 / AskUserQuestion 桥）。
//
// 设计边界（见 claude-go-remote-control-design.html §4.3）：
//   - 只通过 engine.RunOverrides（ctx）注入，绝不写 engine.Config，避免同一引擎
//     并发 run 之间串审批。
//   - 只在工具走完 owner 比较、NeedsConfirmation 同步闸、pre-hooks、
//     CheckPermissions/GlobalPerm 之后、到达 types.PermissionAsk（或 AskUserQuestion
//     远程提问分支）时被调用；它不是绕过权限闸的后门。
//   - nil 表示未接远程交互：所有既有非交互拒绝分支逐字节保持原样。
type Interactor interface {
	Approve(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
	Ask(ctx context.Context, req AskRequest) (AskDecision, error)
}

// ApprovalRequest 一次远程权限审批请求。
type ApprovalRequest struct {
	RequestID string
	SessionID string
	ToolUseID string
	ToolName  string
	TurnID    string
	// Subagent 非空表示由子代理发起（填子代理类型/标签），卡片据此标注归属。
	Subagent        string
	ParentToolUseID string
	Input           json.RawMessage
	Reason          string
	CreatedAt       time.Time
}

// ApprovalDecision 一次远程审批决议。
type ApprovalDecision struct {
	Allow bool
	// Message 拒绝时给模型看的人话理由（调用方负责截断到 <=2000 字符）。
	Message string
	// UpdatedInput 非空表示以修改后的参数执行；调用方必须重新跑权限判定（限界轮数）。
	UpdatedInput json.RawMessage
	// Always 仅本会话 + 当前工具/规则生效。
	Always bool
}

// AskRequest 一次远程提问请求。Questions 用 json.RawMessage 避免 pkg/tool 反向
// import pkg/tool/builtin 造成循环依赖。
type AskRequest struct {
	RequestID string
	SessionID string
	ToolUseID string
	TurnID    string
	Questions json.RawMessage
	CreatedAt time.Time
}

// AskDecision 一次远程提问决议。Cancelled 为 true 时调用方应返回可读工具错误。
type AskDecision struct {
	Answers   json.RawMessage
	Cancelled bool
	Message   string
}
