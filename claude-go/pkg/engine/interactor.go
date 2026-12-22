// interactor.go — RunOverrides.Interactor 到 ToolContext 的接线与子代理继承策略。
//
// 设计见 claude-go-remote-control-design §4.3 三处防漂移红线：
//   - 只经 RunOverrides（按 run ctx 隔离）注入，绝不写 engine.Config；
//   - 所有 ToolContext 构造点共用 applyInteractor；
//   - 子代理 RunIsolated 必须显式决定继承策略，不能默认沿用父 turn ctx 里的 Interactor。
package engine

import (
	"context"
	"strings"

	"github.com/anthropic/claude-go/pkg/tool"
)

// applyInteractor 把本 run 的 Interactor 写入 ToolContext（其余字段不动）。
func applyInteractor(tctx *tool.ToolContext, ov RunOverrides) {
	if tctx != nil {
		tctx.Interactor = ov.Interactor
	}
}

// subagentInteractorMetaKey 允许调用方通过 ctx 显式提供子代理标签与父 tool_use ID。
type subagentInteractorMetaKey struct{}

type subagentInteractorMeta struct {
	label           string
	parentToolUseID string
}

// WithSubagentInteractorMeta 在 ctx 中标注派生子代理的归属信息（供 RunIsolated 读取）。
// 外部编排层（如 Agent 工具桥 / TurnController）若已知父 tool_use ID 与 subagent_type，
// 可通过本函数注入，使开启子代理审批时卡片带上准确归属并在子代理结束时清理未决项。
func WithSubagentInteractorMeta(ctx context.Context, label, parentToolUseID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, subagentInteractorMetaKey{}, subagentInteractorMeta{
		label: label, parentToolUseID: parentToolUseID,
	})
}

// subagentInteractor 包装子代理继承的 Interactor：
//   - Approve 时补齐 Subagent 标签与 ParentToolUseID（若请求里尚未填）；
//   - Ask 原样透传（Wave 0 AskRequest 无 Subagent 字段）；
//   - CancelSubagentPending 透传给底层支持该能力的通道（如 Broker）。
type subagentInteractor struct {
	inner           tool.Interactor
	label           string
	parentToolUseID string
}

var _ tool.Interactor = (*subagentInteractor)(nil)

func (s *subagentInteractor) Approve(ctx context.Context, req tool.ApprovalRequest) (tool.ApprovalDecision, error) {
	if req.Subagent == "" {
		req.Subagent = s.label
	}
	if req.Subagent == "" {
		req.Subagent = "subagent"
	}
	if req.ParentToolUseID == "" {
		req.ParentToolUseID = s.parentToolUseID
	}
	return s.inner.Approve(ctx, req)
}

func (s *subagentInteractor) Ask(ctx context.Context, req tool.AskRequest) (tool.AskDecision, error) {
	return s.inner.Ask(ctx, req)
}

// CancelSubagentPending 撤销本装饰器所属父工具调用下的未决 pending。
// 防御：parentToolUseID 为空时绝不调用——主会话 pending 的 ParentToolUseID 也是空串，
// 误调会把主会话卡片一起取消。
func (s *subagentInteractor) CancelSubagentPending(parentToolUseID, reason string) {
	if parentToolUseID == "" {
		parentToolUseID = s.parentToolUseID
	}
	cancelSubagentPendingOf(s.inner, parentToolUseID, reason)
}

func cancelSubagentPendingOf(ia tool.Interactor, parentToolUseID, reason string) {
	if ia == nil || parentToolUseID == "" {
		return
	}
	if cp, ok := ia.(interface{ CancelSubagentPending(string, string) }); ok {
		cp.CancelSubagentPending(parentToolUseID, reason)
	}
}

// deriveSubagentInteractorContext 返回子代理运行使用的派生 ctx（绝不修改父 ctx 的值）：
//   - 父 ctx 无 Interactor：原样返回 ctx；
//   - AllowSubagentInteractor=false：在 ov 值副本上剥离 Interactor，子代理回到工具自身非交互语义；
//   - AllowSubagentInteractor=true：包装 subagentInteractor decorator 填入归属标签。
func deriveSubagentInteractorContext(ctx context.Context, subagentLabel, parentToolUseID string) context.Context {
	if ctx == nil {
		return ctx
	}
	ov, ok := RunOverridesFromContext(ctx)
	if !ok || ov.Interactor == nil {
		return ctx
	}

	if meta, ok := ctx.Value(subagentInteractorMetaKey{}).(subagentInteractorMeta); ok {
		if meta.label != "" {
			subagentLabel = meta.label
		}
		if meta.parentToolUseID != "" {
			parentToolUseID = meta.parentToolUseID
		}
	}

	childOV := ov
	if !ov.AllowSubagentInteractor {
		childOV.Interactor = nil
		childOV.AllowSubagentInteractor = false
	} else {
		if strings.TrimSpace(subagentLabel) == "" {
			subagentLabel = "subagent"
		}
		childOV.Interactor = &subagentInteractor{
			inner:           ov.Interactor,
			label:           subagentLabel,
			parentToolUseID: parentToolUseID,
		}
	}

	// 注意：这里不能调 WithRunOverrides(ctx, childOV)。若父 ov 只有 Interactor 一个非零字段，
	// 剥离后 childOV.IsZero()==true，WithRunOverrides 会直接丢弃 childOV 而不写 ctx，
	// 导致 RunOverridesFromContext(childCtx) 继续读到父 ctx 的 ov.Interactor（泄漏！）。
	// 直接写 runOverridesKey 遮蔽父值：childOV 为零值时 RunOverridesFromContext 返回零值与 false。
	return context.WithValue(ctx, runOverridesKey{}, childOV)
}
