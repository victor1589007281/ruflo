package engine

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/hooks"
	"github.com/anthropic/claude-go/pkg/permissions"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

type wp1EngineStubInteractor struct {
	mu            sync.Mutex
	approveN      int
	lastApprove   tool.ApprovalRequest
	cancelCalls   [][2]string
	approveResult tool.ApprovalDecision
}

func (s *wp1EngineStubInteractor) Approve(_ context.Context, req tool.ApprovalRequest) (tool.ApprovalDecision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.approveN++
	s.lastApprove = req
	if s.approveResult.Allow {
		return s.approveResult, nil
	}
	return tool.ApprovalDecision{Allow: true}, nil
}

func (s *wp1EngineStubInteractor) Ask(_ context.Context, _ tool.AskRequest) (tool.AskDecision, error) {
	return tool.AskDecision{Answers: json.RawMessage(`[]`)}, nil
}

func (s *wp1EngineStubInteractor) CancelSubagentPending(parentToolUseID, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelCalls = append(s.cancelCalls, [2]string{parentToolUseID, reason})
}

type wp1NeedsConfirmationChecker struct{}

func (wp1NeedsConfirmationChecker) IsConfirmed(string, json.RawMessage) bool { return true }

func TestWP1RunOverridesIsZeroAndContextRoundTrip(t *testing.T) {
	stub := &wp1EngineStubInteractor{}
	if (RunOverrides{Interactor: stub}).IsZero() {
		t.Fatal("RunOverrides{Interactor: stub}.IsZero() 必须为 false")
	}
	if (RunOverrides{AllowSubagentInteractor: true}).IsZero() {
		t.Fatal("RunOverrides{AllowSubagentInteractor: true}.IsZero() 必须为 false")
	}

	ctx := WithRunOverrides(context.Background(), RunOverrides{Interactor: stub})
	got, ok := RunOverridesFromContext(ctx)
	if !ok || got.Interactor != stub {
		t.Fatalf("WithRunOverrides/RunOverridesFromContext 未保留 Interactor: ok=%v got=%+v", ok, got)
	}

	ctx2 := WithRunOverrides(context.Background(), RunOverrides{AllowSubagentInteractor: true})
	got2, ok2 := RunOverridesFromContext(ctx2)
	if !ok2 || !got2.AllowSubagentInteractor {
		t.Fatalf("AllowSubagentInteractor 经 ctx 往返丢失: ok=%v got=%+v", ok2, got2)
	}
}

func TestWP1ApplyInteractorAndNewToolContext(t *testing.T) {
	stub := &wp1EngineStubInteractor{}
	applyInteractor(nil, RunOverrides{Interactor: stub}) // nil 安全不 panic

	tctx := &tool.ToolContext{Cwd: "/keep-me"}
	applyInteractor(tctx, RunOverrides{Interactor: stub})
	if tctx.Interactor != stub || tctx.Cwd != "/keep-me" {
		t.Fatalf("applyInteractor 写入不符: %+v", tctx)
	}

	// newToolContext（服务原生 queryLoop 与 EDG 快链）能从 ctx/ov 写入 Interactor，且保留 Confirmed。
	conf := wp1NeedsConfirmationChecker{}
	ov := RunOverrides{Interactor: stub, Confirmation: conf}
	ctx := WithRunOverrides(context.Background(), ov)
	e := &QueryEngine{Config: &Config{Cwd: "/tmp/wp1", SessionID: "s-1"}}
	nt := e.newToolContext(ctx, nil, "m1", ov, types.PermissionModeDefault)
	if nt.Interactor != stub {
		t.Fatalf("newToolContext 未写入 Interactor: %+v", nt)
	}
	if nt.Confirmed == nil {
		t.Fatalf("newToolContext 原有 Confirmed 接线被改动")
	}

	// 当 ctx 上的 ov 已被子代理策略剥离 Interactor 时，以 ctx 为准。
	childCtx := deriveSubagentInteractorContext(ctx, "explore", "tu-1")
	ntChild := e.newToolContext(childCtx, nil, "m1", ov, types.PermissionModeDefault)
	if ntChild.Interactor != nil {
		t.Fatalf("子代理剥离后 newToolContext 不应保留父 Interactor: %+v", ntChild)
	}
}

func TestWP1DeriveSubagentInteractorContext(t *testing.T) {
	// 默认不继承：父 ctx 只有 Interactor（剥离后 childOV 全零）也不能泄漏。
	stub := &wp1EngineStubInteractor{}
	parentCtx := WithRunOverrides(context.Background(), RunOverrides{Interactor: stub})
	childCtx := deriveSubagentInteractorContext(parentCtx, "explore", "tu-parent-1")
	childOV, _ := RunOverridesFromContext(childCtx)
	if childOV.Interactor != nil {
		t.Fatalf("AllowSubagentInteractor=false 时子 ctx Interactor 必须为 nil: %+v", childOV)
	}
	pov, ok := RunOverridesFromContext(parentCtx)
	if !ok || pov.Interactor != stub {
		t.Fatalf("父 ctx 的 Interactor 不应被修改: ok=%v pov=%+v", ok, pov)
	}

	// 无父 Interactor 时原样返回 ctx。
	plain := context.Background()
	if got := deriveSubagentInteractorContext(plain, "s", "t"); got != plain {
		t.Fatal("无 Interactor 时应原样返回 ctx")
	}

	// 显式开启：包装 decorator 补归属标签与父 tool_use ID。
	stub2 := &wp1EngineStubInteractor{}
	parentCtx2 := WithRunOverrides(context.Background(), RunOverrides{
		Interactor: stub2, AllowSubagentInteractor: true,
	})
	childCtx2 := deriveSubagentInteractorContext(parentCtx2, "researcher", "tu-parent-2")
	childOV2, ok2 := RunOverridesFromContext(childCtx2)
	if !ok2 || childOV2.Interactor == nil || childOV2.Interactor == stub2 {
		t.Fatalf("开启后子 ctx 应得到包装后的 Interactor: ok=%v got=%+v", ok2, childOV2)
	}
	if _, err := childOV2.Interactor.Approve(context.Background(), tool.ApprovalRequest{Input: json.RawMessage(`{}`)}); err != nil {
		t.Fatalf("Approve 失败: %v", err)
	}
	if stub2.lastApprove.Subagent != "researcher" || stub2.lastApprove.ParentToolUseID != "tu-parent-2" {
		t.Fatalf("decorator 未填 Subagent/ParentToolUseID: %+v", stub2.lastApprove)
	}

	// 已显式填写的 Subagent/ParentToolUseID 不覆盖。
	_, _ = childOV2.Interactor.Approve(context.Background(), tool.ApprovalRequest{
		Subagent: "explicit-sub", ParentToolUseID: "tu-explicit",
	})
	if stub2.lastApprove.Subagent != "explicit-sub" || stub2.lastApprove.ParentToolUseID != "tu-explicit" {
		t.Fatalf("显式归属字段不应被覆盖: %+v", stub2.lastApprove)
	}

	// 空 label 兜底为 "subagent"。
	childCtx3 := deriveSubagentInteractorContext(parentCtx2, "", "")
	_, _ = childCtx3.Value(runOverridesKey{}).(RunOverrides).Interactor.Approve(context.Background(), tool.ApprovalRequest{})
	if stub2.lastApprove.Subagent != "subagent" {
		t.Fatalf("空 label 应兜底为 subagent，实得 %q", stub2.lastApprove.Subagent)
	}

	// 清理接口透传：非空 parentToolUseID 触发底层撤销，空串不触发。
	if cp, ok := childOV2.Interactor.(interface{ CancelSubagentPending(string, string) }); !ok {
		t.Fatal("decorator 应实现 CancelSubagentPending")
	} else {
		cp.CancelSubagentPending("", "subagent finished")
	}
	if len(stub2.cancelCalls) != 1 || stub2.cancelCalls[0][0] != "tu-parent-2" || stub2.cancelCalls[0][1] != "subagent finished" {
		t.Fatalf("CancelSubagentPending 透传不符: %+v", stub2.cancelCalls)
	}
	// 底层不支持该接口时也不 panic。
	onlyInteractor := &wp1PlainInteractor{}
	childOnly := &subagentInteractor{inner: onlyInteractor, label: "s", parentToolUseID: "tu-x"}
	childOnly.CancelSubagentPending("", "done")
}

type wp1PlainInteractor struct{}

func (wp1PlainInteractor) Approve(context.Context, tool.ApprovalRequest) (tool.ApprovalDecision, error) {
	return tool.ApprovalDecision{}, nil
}
func (wp1PlainInteractor) Ask(context.Context, tool.AskRequest) (tool.AskDecision, error) {
	return tool.AskDecision{}, nil
}

type wp1IsoProbeTool struct {
	mu    sync.Mutex
	calls int
}

func (t *wp1IsoProbeTool) Name() string                 { return "wp1_iso_probe" }
func (t *wp1IsoProbeTool) Description() string          { return "wp1 probe" }
func (t *wp1IsoProbeTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (t *wp1IsoProbeTool) IsReadOnly(json.RawMessage) bool {
	return false
}
func (t *wp1IsoProbeTool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (t *wp1IsoProbeTool) CheckPermissions(json.RawMessage, *tool.ToolContext) *types.PermissionResult {
	return &types.PermissionResult{Behavior: types.PermissionAsk, Reason: "子代理工具需审批"}
}
func (t *wp1IsoProbeTool) Call(context.Context, json.RawMessage, *tool.ToolContext) (*tool.ToolResult, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.calls++
	return &tool.ToolResult{Content: "probe-ran"}, nil
}

// TestWP1RunIsolatedInteractorPolicyEndToEnd 真跑 RunIsolated 工具循环验证接线与继承收口。
func TestWP1RunIsolatedInteractorPolicyEndToEnd(t *testing.T) {
	newEngine := func(u *stateUpstreamRun, probe *wp1IsoProbeTool, cfg *Config) *QueryEngine {
		reg := tool.NewRegistry()
		reg.Register(probe)
		client := &api.Client{
			BaseURL: u.srv.URL, APIKey: "k", Model: cfg.Model,
			Client: u.srv.Client(), RetryCount: 0,
		}
		return NewQueryEngine(cfg, client, reg, hooks.NewRunner(nil, ""),
			permissions.NewChecker(types.PermissionModeDefault), nil, nil)
	}

	// 场景 A：默认（AllowSubagentInteractor=false）→ 子代理不弹主会话卡，工具按非交互拒绝。
	uA := newStateUpstream(t, 1, "done-a")
	uA.toolName = "wp1_iso_probe"
	probeA := &wp1IsoProbeTool{}
	cfgA := &Config{
		Model: "fake-model", Cwd: t.TempDir(), PermissionMode: types.PermissionModeDefault,
		IsNonInteractive: true, MaxTurns: 3,
	}
	eA := newEngine(uA, probeA, cfgA)
	stubA := &wp1EngineStubInteractor{}
	ctxA := WithRunOverrides(context.Background(), RunOverrides{Interactor: stubA})
	gotA, err := eA.RunIsolated(ctxA, "执行探测", IsolatedRunOptions{Stage: "explore", MaxTurns: 3})
	if err != nil || gotA != "done-a" {
		t.Fatalf("RunIsolated A 未正常完成: got=%q err=%v", gotA, err)
	}
	if stubA.approveN != 0 || probeA.calls != 0 {
		t.Fatalf("默认子代理不应调用主会话 Approve 也不应执行未批工具: approveN=%d calls=%d", stubA.approveN, probeA.calls)
	}
	// 父 ctx 不受污染。
	if pov, _ := RunOverridesFromContext(ctxA); pov.Interactor != stubA {
		t.Fatal("RunIsolated 不应污染父 ctx 的 RunOverrides.Interactor")
	}

	// 场景 B：AllowSubagentInteractor=true → 子代理弹卡带归属标签，退出清理未决。
	uB := newStateUpstream(t, 1, "done-b")
	uB.toolName = "wp1_iso_probe"
	probeB := &wp1IsoProbeTool{}
	cfgB := &Config{
		Model: "fake-model", Cwd: t.TempDir(), PermissionMode: types.PermissionModeDefault,
		IsNonInteractive: true, MaxTurns: 3,
	}
	eB := newEngine(uB, probeB, cfgB)
	stubB := &wp1EngineStubInteractor{}
	ctxB := WithRunOverrides(context.Background(), RunOverrides{
		Interactor: stubB, AllowSubagentInteractor: true,
	})
	ctxB = WithSubagentInteractorMeta(ctxB, "explore-agent", "tu-parent-xyz")
	gotB, err := eB.RunIsolated(ctxB, "执行探测", IsolatedRunOptions{Stage: "explore", MaxTurns: 3})
	if err != nil || gotB != "done-b" {
		t.Fatalf("RunIsolated B 未正常完成: got=%q err=%v", gotB, err)
	}
	if stubB.approveN != 1 || probeB.calls != 1 {
		t.Fatalf("开启继承后子代理应审批 1 次并执行 1 次: approveN=%d calls=%d", stubB.approveN, probeB.calls)
	}
	if stubB.lastApprove.Subagent != "explore-agent" || stubB.lastApprove.ParentToolUseID != "tu-parent-xyz" {
		t.Fatalf("子代理审批归属标签不符: %+v", stubB.lastApprove)
	}
	if len(stubB.cancelCalls) != 1 || stubB.cancelCalls[0][0] != "tu-parent-xyz" || stubB.cancelCalls[0][1] != "subagent finished" {
		t.Fatalf("RunIsolated 退出时应撤销该子代理未决 pending: %+v", stubB.cancelCalls)
	}
}
