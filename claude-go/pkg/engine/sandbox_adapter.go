package engine

import (
	"context"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/tool"
)

// sandboxToolAdapter 把 SandboxService 适配为工具窄接口 tool.ToolSandbox。
// 可信身份（OwnerID/SessionID/TrustDomain）在这里从 engine run 上下文补齐，绝不取自模型入参。
type sandboxToolAdapter struct {
	svc    sandbox.SandboxService
	engine *QueryEngine
}

// RunSandbox 实现 tool.ToolSandbox。
func (a *sandboxToolAdapter) RunSandbox(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error) {
	if a == nil || a.svc == nil {
		return sandbox.RunThroughService(ctx, spec, nil, nil, spec.TrustDomain)
	}
	if spec.TrustDomain == "" {
		spec.TrustDomain = sandbox.TrustDomainTeam
	}
	if spec.Purpose == "" {
		spec.Purpose = "tool-bash"
	}
	if a.engine != nil {
		if spec.SessionID == "" {
			spec.SessionID = a.engine.sessionFrom(ctx)
		}
		if spec.OwnerID == "" {
			spec.OwnerID = a.engine.ownerFrom(ctx)
		}
	}
	// InstanceReuse 默认由 AcquireSpecFromCommandSpec/NormalizeAcquireSpec 补为 lease（非 per_command），
	// SessionID 非空且后端支持时即可跨多轮 Bash 复用实例。
	return sandbox.RunThroughService(ctx, spec, a.svc, nil, spec.TrustDomain)
}

// toolSandbox 返回注入 ToolContext.Sandbox 的实现；开关关闭或无可用 service 时恒返回 nil，
// 使 runner.go（RunIsolated）与 edg.go（newToolContext，主循环与 EDG 共用）双路径同源。
func (e *QueryEngine) toolSandbox(ctx context.Context) tool.ToolSandbox {
	if !sandbox.BashViaServiceEnabled() {
		return nil
	}
	var svc sandbox.SandboxService
	if e != nil && e.Config != nil && e.Config.Sandbox != nil {
		svc = e.Config.Sandbox
	} else {
		svc = sandbox.DefaultService()
	}
	if svc == nil {
		return nil
	}
	return &sandboxToolAdapter{svc: svc, engine: e}
}
