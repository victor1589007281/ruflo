package tool

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/permissions"
	"github.com/anthropic/claude-go/pkg/types"
)

type wp1FakeTool struct {
	name      string
	readOnly  bool
	needConf  bool
	permFn    func(json.RawMessage) *types.PermissionResult
	permCalls int
	calls     int
	gotInputs []string
}

func (t *wp1FakeTool) Name() string                    { return t.name }
func (t *wp1FakeTool) Description() string             { return "wp1 fake tool" }
func (t *wp1FakeTool) InputSchema() json.RawMessage    { return json.RawMessage(`{"type":"object"}`) }
func (t *wp1FakeTool) IsReadOnly(json.RawMessage) bool { return t.readOnly }
func (t *wp1FakeTool) IsConcurrencySafe(json.RawMessage) bool {
	return false
}
func (t *wp1FakeTool) NeedsConfirmation() bool { return t.needConf }

func (t *wp1FakeTool) CheckPermissions(in json.RawMessage, _ *ToolContext) *types.PermissionResult {
	t.permCalls++
	if t.permFn != nil {
		return t.permFn(in)
	}
	return &types.PermissionResult{Behavior: types.PermissionAsk, Reason: "默认需审批"}
}

func (t *wp1FakeTool) Call(_ context.Context, in json.RawMessage, _ *ToolContext) (*ToolResult, error) {
	t.calls++
	t.gotInputs = append(t.gotInputs, string(in))
	return &ToolResult{Content: "ran:" + string(in)}, nil
}

type wp1StubInteractor struct {
	mu        sync.Mutex
	approveFn func(context.Context, ApprovalRequest) (ApprovalDecision, error)
	approveN  int
	reqs      []ApprovalRequest
}

func (s *wp1StubInteractor) Approve(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	s.mu.Lock()
	s.approveN++
	s.reqs = append(s.reqs, req)
	fn := s.approveFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return ApprovalDecision{Allow: true}, nil
}

func (s *wp1StubInteractor) Ask(_ context.Context, _ AskRequest) (AskDecision, error) {
	return AskDecision{}, nil
}

type wp1SpyGlobalPerm struct {
	checkCalls int
	lastInput  string
	rules      []string
	mergeFn    func(string, json.RawMessage, bool, *types.PermissionResult) types.PermissionResult
}

func (g *wp1SpyGlobalPerm) CheckGlobal(name string, in json.RawMessage, ro bool, tp *types.PermissionResult) types.PermissionResult {
	g.checkCalls++
	g.lastInput = string(in)
	if g.mergeFn != nil {
		return g.mergeFn(name, in, ro, tp)
	}
	if tp != nil {
		return *tp
	}
	return types.PermissionResult{Behavior: types.PermissionAllow}
}

func (g *wp1SpyGlobalPerm) AddSessionAllowRule(toolName string) {
	g.rules = append(g.rules, toolName)
}

func wp1RunAskTool(t *testing.T, tl *wp1FakeTool, tctx *ToolContext, input string) types.ContentBlock {
	t.Helper()
	reg := NewRegistry()
	reg.Register(tl)
	block := types.ContentBlock{
		Type: types.ContentBlockToolUse, ID: "tu-wp1-1", Name: tl.Name(),
		Input: json.RawMessage(input),
	}
	msg := RunToolUse(context.Background(), block, reg, tctx, nil)
	if len(msg.Content) != 1 || msg.Content[0].Type != types.ContentBlockToolResult {
		t.Fatalf("期望单条 tool_result，实得 %+v", msg)
	}
	return msg.Content[0]
}

func TestWP1RemoteApprovalAllowExecutesOriginalInput(t *testing.T) {
	tl := &wp1FakeTool{name: "wp1_bash"}
	stub := &wp1StubInteractor{}
	tctx := &ToolContext{
		IsNonInteractive: true, SessionID: "sess-1", Interactor: stub,
	}
	reg := NewRegistry()
	reg.Register(tl)
	msg := RunToolUse(context.Background(), types.ContentBlock{
		Type: types.ContentBlockToolUse, ID: "tu-42", Name: tl.Name(),
		Input: json.RawMessage(`{"cmd":"ls"}`),
	}, reg, tctx, nil)

	cb := msg.Content[0]
	if cb.IsError || !strings.Contains(cb.Content, `{"cmd":"ls"}`) {
		t.Fatalf("批准后应执行成功: %+v", cb)
	}
	if tl.calls != 1 || len(tl.gotInputs) != 1 || tl.gotInputs[0] != `{"cmd":"ls"}` {
		t.Fatalf("工具应收到原参数执行一次，实得 calls=%d inputs=%v", tl.calls, tl.gotInputs)
	}
	if stub.approveN != 1 {
		t.Fatalf("Approve 应恰好调用 1 次，实得 %d", stub.approveN)
	}
	req := stub.reqs[0]
	if req.RequestID == "" || req.SessionID != "sess-1" || req.ToolUseID != "tu-42" ||
		req.ToolName != tl.Name() || req.Reason != "默认需审批" || req.CreatedAt.IsZero() {
		t.Fatalf("ApprovalRequest 字段不符: %+v", req)
	}
	if string(req.Input) != `{"cmd":"ls"}` {
		t.Fatalf("Approve 收到的 input 不符: %s", req.Input)
	}
}

func TestWP1RemoteApprovalDenyAndLongMessageTruncation(t *testing.T) {
	// 普通拒绝
	tl := &wp1FakeTool{name: "wp1_deny"}
	stub := &wp1StubInteractor{approveFn: func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		return ApprovalDecision{Allow: false, Message: "风险太高，不允许执行"}, nil
	}}
	tctx := &ToolContext{IsNonInteractive: true, Interactor: stub}
	cb := wp1RunAskTool(t, tl, tctx, `{"x":1}`)
	if tl.calls != 0 || !cb.IsError || cb.Content != "风险太高，不允许执行" {
		t.Fatalf("拒绝分支不符: calls=%d cb=%+v", tl.calls, cb)
	}

	// 超过 2000 字符的长拒绝理由（含多字节中文）
	longMsg := strings.Repeat("拒", 2500) + "tail"
	tl2 := &wp1FakeTool{name: "wp1_deny_long"}
	stub2 := &wp1StubInteractor{approveFn: func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		return ApprovalDecision{Allow: false, Message: longMsg}, nil
	}}
	cb2 := wp1RunAskTool(t, tl2, &ToolContext{IsNonInteractive: true, Interactor: stub2}, `{}`)
	if tl2.calls != 0 || !cb2.IsError {
		t.Fatalf("超长拒绝未拦住工具: calls=%d cb=%+v", tl2.calls, cb2)
	}
	if n := utf8.RuneCountInString(cb2.Content); n > 2000 {
		t.Fatalf("拒绝理由超过 2000 rune: %d", n)
	}
	if cb2.Content != string([]rune(longMsg)[:2000]) {
		t.Fatalf("截断内容不符预期")
	}

	// 空 message 默认文案
	tl3 := &wp1FakeTool{name: "wp1_deny_empty"}
	stub3 := &wp1StubInteractor{approveFn: func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		return ApprovalDecision{Allow: false}, nil
	}}
	cb3 := wp1RunAskTool(t, tl3, &ToolContext{IsNonInteractive: true, Interactor: stub3}, `{}`)
	if cb3.Content != "用户拒绝了该工具操作" || !cb3.IsError {
		t.Fatalf("空 message 默认拒绝文案不符: %+v", cb3)
	}
}

func TestWP1RemoteApprovalUpdatedInputReachesCallAndRechecks(t *testing.T) {
	tl := &wp1FakeTool{
		name: "wp1_write",
		permFn: func(in json.RawMessage) *types.PermissionResult {
			if strings.Contains(string(in), `"safe"`) {
				return nil // allow
			}
			return &types.PermissionResult{Behavior: types.PermissionAsk, Reason: "危险路径"}
		},
	}
	stub := &wp1StubInteractor{approveFn: func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		return ApprovalDecision{Allow: true, UpdatedInput: json.RawMessage(`{"path":"safe"}`)}, nil
	}}
	tctx := &ToolContext{IsNonInteractive: true, Interactor: stub}
	cb := wp1RunAskTool(t, tl, tctx, `{"path":"etc/passwd"}`)
	if tl.calls != 1 || len(tl.gotInputs) != 1 || tl.gotInputs[0] != `{"path":"safe"}` {
		t.Fatalf("UpdatedInput 未传给 t.Call: calls=%d inputs=%v err=%v msg=%s", tl.calls, tl.gotInputs, cb.IsError, cb.Content)
	}
	if tl.permCalls != 2 {
		t.Fatalf("CheckPermissions 应重跑（初始 1 + 改参重验 1），实得 %d", tl.permCalls)
	}
	if cb.IsError {
		t.Fatalf("放行不应是错误结果: %s", cb.Content)
	}

	// GlobalPerm.CheckGlobal 也应在重验时被调用，且能 veto。
	tl2 := &wp1FakeTool{name: "wp1_gp_recheck", permFn: func(in json.RawMessage) *types.PermissionResult {
		if strings.Contains(string(in), `"safe"`) {
			return nil
		}
		return &types.PermissionResult{Behavior: types.PermissionAsk}
	}}
	gp := &wp1SpyGlobalPerm{}
	tctx2 := &ToolContext{IsNonInteractive: true, Interactor: stub, GlobalPerm: gp}
	cb2 := wp1RunAskTool(t, tl2, tctx2, `{"a":1}`)
	if tl2.calls != 1 || gp.checkCalls != 2 || gp.lastInput != `{"path":"safe"}` {
		t.Fatalf("GlobalPerm 重验不符: calls=%d checkCalls=%d lastInput=%s cb=%s", tl2.calls, gp.checkCalls, gp.lastInput, cb2.Content)
	}
}

func TestWP1RemoteApprovalUpdatedInputInvalidJSON(t *testing.T) {
	for _, bad := range []string{`[1,2]`, `"str"`, `null`, `{"broken":`} {
		tl := &wp1FakeTool{name: "wp1_badupd"}
		stub := &wp1StubInteractor{approveFn: func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
			return ApprovalDecision{Allow: true, UpdatedInput: json.RawMessage(bad)}, nil
		}}
		cb := wp1RunAskTool(t, tl, &ToolContext{IsNonInteractive: true, Interactor: stub}, `{"a":1}`)
		if tl.calls != 0 || !cb.IsError || cb.Content != "updatedInput 不是合法 JSON 对象" {
			t.Fatalf("非法 updatedInput %s 未被拒绝: calls=%d cb=%+v", bad, tl.calls, cb)
		}
		if stub.approveN != 1 {
			t.Fatalf("非法 updatedInput 不应重发审批，Approve 次数=%d", stub.approveN)
		}
	}
}

func TestWP1RemoteApprovalMultiRoundAndExhaustion(t *testing.T) {
	// 第一次改后仍 Ask，第二次改后 Allow
	tl := &wp1FakeTool{name: "wp1_multi", permFn: func(in json.RawMessage) *types.PermissionResult {
		if strings.TrimSpace(string(in)) == `{"step":2}` {
			return nil
		}
		return &types.PermissionResult{Behavior: types.PermissionAsk, Reason: "继续确认"}
	}}
	round := 0
	stub := &wp1StubInteractor{approveFn: func(_ context.Context, req ApprovalRequest) (ApprovalDecision, error) {
		round++
		if round == 1 {
			if string(req.Input) != `{"step":0}` {
				t.Errorf("第 1 轮 Approve 应收到原参数，实得 %s", req.Input)
			}
			return ApprovalDecision{Allow: true, UpdatedInput: json.RawMessage(`{"step":1}`)}, nil
		}
		if string(req.Input) != `{"step":1}` {
			t.Errorf("第 2 轮 Approve 应收到第 1 轮改后的参数，实得 %s", req.Input)
		}
		return ApprovalDecision{Allow: true, UpdatedInput: json.RawMessage(`{"step":2}`)}, nil
	}}
	cb := wp1RunAskTool(t, tl, &ToolContext{IsNonInteractive: true, Interactor: stub}, `{"step":0}`)
	if tl.calls != 1 || tl.gotInputs[0] != `{"step":2}` {
		t.Fatalf("两轮后应按第二次参数执行: calls=%d inputs=%v msg=%s", tl.calls, tl.gotInputs, cb.Content)
	}
	if stub.approveN != 2 {
		t.Fatalf("Approve 应恰好 2 次，实得 %d", stub.approveN)
	}
	ids := map[string]bool{}
	for _, r := range stub.reqs {
		ids[r.RequestID] = true
	}
	if len(ids) != 2 {
		t.Fatalf("每轮 RequestID 必须唯一: %+v", ids)
	}

	// 连续 3 次改后仍 Ask → 超限拒绝、工具不执行
	tl2 := &wp1FakeTool{name: "wp1_exhaust", permFn: func(json.RawMessage) *types.PermissionResult {
		return &types.PermissionResult{Behavior: types.PermissionAsk}
	}}
	n := 0
	stub2 := &wp1StubInteractor{approveFn: func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		n++
		return ApprovalDecision{Allow: true, UpdatedInput: json.RawMessage(`{"n":` + strconv.Itoa(n) + `}`)}, nil
	}}
	cb2 := wp1RunAskTool(t, tl2, &ToolContext{IsNonInteractive: true, Interactor: stub2}, `{"n":0}`)
	if tl2.calls != 0 || !cb2.IsError || !strings.Contains(cb2.Content, "已达最大重试次数") {
		t.Fatalf("3 轮耗尽后应拒绝且工具不执行: calls=%d cb=%+v", tl2.calls, cb2)
	}
	if stub2.approveN != 3 {
		t.Fatalf("超限场景 Approve 应恰好 3 次，实得 %d", stub2.approveN)
	}
}

func TestWP1RemoteApprovalUpdatedInputHitsHardDeny(t *testing.T) {
	tl := &wp1FakeTool{name: "wp1_harddeny", permFn: func(in json.RawMessage) *types.PermissionResult {
		if strings.Contains(string(in), `rm -rf`) {
			return &types.PermissionResult{Behavior: types.PermissionDeny, Reason: "命中全局禁删策略"}
		}
		return &types.PermissionResult{Behavior: types.PermissionAsk}
	}}
	stub := &wp1StubInteractor{approveFn: func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		return ApprovalDecision{Allow: true, UpdatedInput: json.RawMessage(`{"cmd":"rm -rf /"}`)}, nil
	}}
	cb := wp1RunAskTool(t, tl, &ToolContext{IsNonInteractive: true, Interactor: stub}, `{"cmd":"ls"}`)
	if tl.calls != 0 || !cb.IsError || !strings.Contains(cb.Content, "命中全局禁删策略") {
		t.Fatalf("硬拒绝不应执行工具: calls=%d cb=%+v", tl.calls, cb)
	}
	if stub.approveN != 1 {
		t.Fatalf("硬拒绝后不应再问第 2 次，Approve=%d", stub.approveN)
	}
}

func TestWP1RemoteApprovalFailClosedOnErrorAndCancel(t *testing.T) {
	tl := &wp1FakeTool{name: "wp1_err"}
	stub := &wp1StubInteractor{approveFn: func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		return ApprovalDecision{Allow: true}, errors.New("internal broker secret detail")
	}}
	cb := wp1RunAskTool(t, tl, &ToolContext{IsNonInteractive: true, Interactor: stub}, `{}`)
	if tl.calls != 0 || !cb.IsError || cb.Content != "远程审批已中断或失败" {
		t.Fatalf("Approve 报错应 fail-closed: calls=%d cb=%+v", tl.calls, cb)
	}
	if strings.Contains(cb.Content, "secret") {
		t.Fatalf("不应向模型泄露内部错误细节: %s", cb.Content)
	}

	// ctx 已取消
	tl2 := &wp1FakeTool{name: "wp1_cancel"}
	stub2 := &wp1StubInteractor{}
	reg := NewRegistry()
	reg.Register(tl2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	msg := RunToolUse(ctx, types.ContentBlock{
		Type: types.ContentBlockToolUse, ID: "tu-c", Name: tl2.Name(), Input: json.RawMessage(`{}`),
	}, reg, &ToolContext{IsNonInteractive: true, Interactor: stub2}, nil)
	if tl2.calls != 0 || !msg.Content[0].IsError || msg.Content[0].Content != "interrupted by user" {
		t.Fatalf("ctx 取消应 fail-closed: calls=%d cb=%+v", tl2.calls, msg.Content[0])
	}
}

func TestWP1RemoteApprovalAlwaysWritesSessionRule(t *testing.T) {
	// 用真实 permissions.Checker 验证 AddSessionAllowRule 生效。
	checker := permissions.NewChecker(types.PermissionModeDefault)
	tl := &wp1FakeTool{name: "wp1_always_tool"} // CheckPermissions 恒 Ask
	stub := &wp1StubInteractor{approveFn: func(context.Context, ApprovalRequest) (ApprovalDecision, error) {
		return ApprovalDecision{Allow: true, Always: true}, nil
	}}
	tctx := &ToolContext{IsNonInteractive: true, Interactor: stub, GlobalPerm: checker}
	// 第一次（写入 session allow 前）default 模式非只读 → Ask；批准后 Allow。
	cb := wp1RunAskTool(t, tl, tctx, `{}`)
	if tl.calls != 1 || cb.IsError {
		t.Fatalf("Always 放行应执行一次: calls=%d cb=%+v", tl.calls, cb)
	}
	if len(checker.AllowRules) != 1 || checker.AllowRules[0].ToolName != tl.Name() {
		t.Fatalf("session allow 规则未记录: %+v", checker.AllowRules)
	}
	if got := checker.CheckGlobal(tl.Name(), json.RawMessage(`{}`), false, nil); got.Behavior != types.PermissionAllow {
		t.Fatalf("写入 session allow 后同工具应放行: %+v", got)
	}
}

func TestWP1NilInteractorNonInteractiveByteIdentical(t *testing.T) {
	// 与改造前 HEAD 非交互拒绝分支硬编码文案逐字节一致。
	tl := &wp1FakeTool{name: "wp1_nil_interactor", permFn: func(json.RawMessage) *types.PermissionResult {
		return &types.PermissionResult{Behavior: types.PermissionAsk, Reason: "需要 root 权限"}
	}}
	reg := NewRegistry()
	reg.Register(tl)
	msg := RunToolUse(context.Background(), types.ContentBlock{
		Type: types.ContentBlockToolUse, ID: "tu-orig", Name: tl.Name(), Input: json.RawMessage(`{"a":1}`),
	}, reg, &ToolContext{IsNonInteractive: true}, nil)
	if len(msg.Content) != 1 || msg.Content[0].Content != "权限待确认: 需要 root 权限" ||
		!msg.Content[0].IsError || msg.Content[0].ToolUseID != "tu-orig" {
		t.Fatalf("无 Interactor 非交互拒绝结果漂移: %+v", msg)
	}
	if tl.calls != 0 {
		t.Fatalf("拒绝场景工具不应执行")
	}

	// 空 reason 默认文案同样逐字保留。
	tl2 := &wp1FakeTool{name: "wp1_nil_default_reason", permFn: func(json.RawMessage) *types.PermissionResult {
		return &types.PermissionResult{Behavior: types.PermissionAsk}
	}}
	reg2 := NewRegistry()
	reg2.Register(tl2)
	msg2 := RunToolUse(context.Background(), types.ContentBlock{
		Type: types.ContentBlockToolUse, ID: "tu-orig2", Name: tl2.Name(), Input: json.RawMessage(`{}`),
	}, reg2, &ToolContext{IsNonInteractive: true}, nil)
	if msg2.Content[0].Content != "权限待确认: 需要用户确认后方可执行该工具" || !msg2.Content[0].IsError {
		t.Fatalf("默认 reason 文案漂移: %q", msg2.Content[0].Content)
	}
}

func TestWP1InteractorDoesNotBypassHardDenyOrNeedsConfirmation(t *testing.T) {
	// 权限硬拒绝：Interactor 不应被咨询。
	tl := &wp1FakeTool{name: "wp1_perm_deny", permFn: func(json.RawMessage) *types.PermissionResult {
		return &types.PermissionResult{Behavior: types.PermissionDeny, Reason: "策略硬拒"}
	}}
	stub := &wp1StubInteractor{}
	cb := wp1RunAskTool(t, tl, &ToolContext{IsNonInteractive: true, Interactor: stub}, `{}`)
	if cb.Content != "策略硬拒" || stub.approveN != 0 || tl.calls != 0 {
		t.Fatalf("硬拒绝不应触发 Interactor: cb=%s approveN=%d", cb.Content, stub.approveN)
	}

	// NeedsConfirmation 同步确认闸：Interactor 不能替代同步预授权确认。
	tl2 := &wp1FakeTool{name: "wp1_needconf", needConf: true}
	stub2 := &wp1StubInteractor{}
	cb2 := wp1RunAskTool(t, tl2, &ToolContext{IsNonInteractive: true, Interactor: stub2}, `{}`)
	if tl2.calls != 0 || !cb2.IsError || !strings.Contains(cb2.Content, "需要确认") {
		t.Fatalf("未确认工具不应被 Interactor 绕过确认闸: calls=%d cb=%s", tl2.calls, cb2.Content)
	}
	if stub2.approveN != 0 {
		t.Fatalf("NeedsConfirmation 拦截不应调用 Interactor.Approve")
	}
}
