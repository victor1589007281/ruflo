package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/permissions"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

type wp1AskStubInteractor struct {
	askFn   func(context.Context, tool.AskRequest) (tool.AskDecision, error)
	reqs    []tool.AskRequest
	approve int
}

func (s *wp1AskStubInteractor) Approve(_ context.Context, _ tool.ApprovalRequest) (tool.ApprovalDecision, error) {
	s.approve++
	return tool.ApprovalDecision{}, nil
}

func (s *wp1AskStubInteractor) Ask(ctx context.Context, req tool.AskRequest) (tool.AskDecision, error) {
	s.reqs = append(s.reqs, req)
	if s.askFn != nil {
		return s.askFn(ctx, req)
	}
	return tool.AskDecision{}, nil
}

const wp1ValidAskInput = `{"question":"选择部署方案？","options":[{"id":"a","label":"方案A","description":"灰度发布"},{"id":"b","label":"方案B"}],"allow_multiple":true,"header":"发布"}`

func TestWP1AskUserRemoteSuccessAndCanonicalQuestions(t *testing.T) {
	stub := &wp1AskStubInteractor{askFn: func(context.Context, tool.AskRequest) (tool.AskDecision, error) {
		return tool.AskDecision{Answers: json.RawMessage(`[{"answer":"a"}]`)}, nil
	}}
	tl := NewAskUserQuestionTool()
	tctx := &tool.ToolContext{IsNonInteractive: true, SessionID: "sess-ask", Interactor: stub}

	perm := tl.CheckPermissions(json.RawMessage(wp1ValidAskInput), tctx)
	if perm != nil {
		t.Fatalf("带 Interactor 时 CheckPermissions 应返回 nil，实得 %+v", perm)
	}

	res, err := tl.Call(context.Background(), json.RawMessage(wp1ValidAskInput), tctx)
	if err != nil || res == nil || res.IsError {
		t.Fatalf("远程提问应成功: res=%+v err=%v", res, err)
	}
	if !strings.Contains(res.Content, `"a"`) || res.Content != `[{"answer":"a"}]` {
		t.Fatalf("结果文本应为答案 JSON: %s", res.Content)
	}
	if len(stub.reqs) != 1 {
		t.Fatalf("Ask 应调用 1 次，实得 %d", len(stub.reqs))
	}
	req := stub.reqs[0]
	if req.RequestID == "" || !strings.HasPrefix(req.RequestID, "ask-") ||
		req.SessionID != "sess-ask" || req.CreatedAt.IsZero() {
		t.Fatalf("AskRequest 基础字段不符: %+v", req)
	}
	trimmed := strings.TrimSpace(string(req.Questions))
	if !json.Valid([]byte(trimmed)) || !strings.HasPrefix(trimmed, "[") {
		t.Fatalf("Questions 必须是合法 JSON 数组: %s", trimmed)
	}
	var qs []map[string]any
	if err := json.Unmarshal(req.Questions, &qs); err != nil || len(qs) != 1 {
		t.Fatalf("Questions 数组解析失败: %v len=%d", err, len(qs))
	}
	if qs[0]["question"] != "选择部署方案？" {
		t.Fatalf("question 未保留: %+v", qs[0])
	}
	opts, ok := qs[0]["options"].([]any)
	if !ok || len(opts) != 2 {
		t.Fatalf("options 数组不符: %+v", qs[0]["options"])
	}
	opt0, ok := opts[0].(map[string]any)
	if !ok || opt0["label"] != "方案A" || opt0["id"] != "a" || opt0["description"] != "灰度发布" {
		t.Fatalf("选项 label/id/description 未保留: %+v", opts[0])
	}
	if qs[0]["multiSelect"] != true || qs[0]["header"] != "发布" {
		t.Fatalf("multiSelect/header 未映射或保留: %+v", qs[0])
	}

	// 第二次调用 RequestID 唯一
	_, _ = tl.Call(context.Background(), json.RawMessage(wp1ValidAskInput), tctx)
	if stub.reqs[1].RequestID == req.RequestID {
		t.Fatalf("并发/多次提问 RequestID 必须唯一: %s", req.RequestID)
	}
}

func TestWP1AskUserRemoteAlreadyQuestionsArray(t *testing.T) {
	stub := &wp1AskStubInteractor{askFn: func(context.Context, tool.AskRequest) (tool.AskDecision, error) {
		return tool.AskDecision{Answers: json.RawMessage(`[]`)}, nil
	}}
	tl := NewAskUserQuestionTool()
	in := `{"questions":[{"header":"H","question":"Q1?","multiSelect":false,"options":[{"label":"L1"},{"label":"L2"}]}]}`
	res, err := tl.Call(context.Background(), json.RawMessage(in), &tool.ToolContext{Interactor: stub})
	if err != nil || res.IsError || res.Content != `[]` {
		t.Fatalf("questions 数组输入应透传为 JSON 数组: %+v err=%v", res, err)
	}
	var qs []map[string]any
	if err := json.Unmarshal(stub.reqs[0].Questions, &qs); err != nil || len(qs) != 1 || qs[0]["header"] != "H" {
		t.Fatalf("已有 questions 数组字段丢失: %s err=%v", stub.reqs[0].Questions, err)
	}
}

func TestWP1AskUserRemoteCancelledAndError(t *testing.T) {
	tl := NewAskUserQuestionTool()
	tctx := &tool.ToolContext{IsNonInteractive: true, Interactor: &wp1AskStubInteractor{
		askFn: func(context.Context, tool.AskRequest) (tool.AskDecision, error) {
			return tool.AskDecision{Cancelled: true, Message: "算了"}, nil
		},
	}}
	res, err := tl.Call(context.Background(), json.RawMessage(wp1ValidAskInput), tctx)
	if err != nil || res == nil || !res.IsError || !strings.Contains(res.Content, "算了") {
		t.Fatalf("取消提问应返回 IsError 且含理由: res=%+v err=%v", res, err)
	}

	// 取消超长 message 截断
	tctxLong := &tool.ToolContext{Interactor: &wp1AskStubInteractor{
		askFn: func(context.Context, tool.AskRequest) (tool.AskDecision, error) {
			return tool.AskDecision{Cancelled: true, Message: strings.Repeat("很", 2100)}, nil
		},
	}}
	resLong, _ := tl.Call(context.Background(), json.RawMessage(wp1ValidAskInput), tctxLong)
	if !resLong.IsError || utf8.RuneCountInString(resLong.Content) != 2000 {
		t.Fatalf("取消理由应截断到 2000 rune: %d", utf8.RuneCountInString(resLong.Content))
	}

	// Ask 报错
	tctxErr := &tool.ToolContext{Interactor: &wp1AskStubInteractor{
		askFn: func(context.Context, tool.AskRequest) (tool.AskDecision, error) {
			return tool.AskDecision{}, errors.New("broker down")
		},
	}}
	resErr, _ := tl.Call(context.Background(), json.RawMessage(wp1ValidAskInput), tctxErr)
	if resErr == nil || !resErr.IsError || resErr.Content == "" {
		t.Fatalf("Ask 报错应返回可读工具错误: %+v", resErr)
	}

	// ctx 已取消
	tctxCancel := &tool.ToolContext{Interactor: &wp1AskStubInteractor{}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resCancel, _ := tl.Call(ctx, json.RawMessage(wp1ValidAskInput), tctxCancel)
	if resCancel == nil || !resCancel.IsError {
		t.Fatalf("ctx 取消应返回 IsError: %+v", resCancel)
	}
}

func TestWP1AskUserNilOrNoInteractorByteIdenticalToHead(t *testing.T) {
	tl := NewAskUserQuestionTool()

	// 1. CheckPermissions 非交互：硬编码 HEAD 拒绝文案逐字比对。
	perm := tl.CheckPermissions(json.RawMessage(wp1ValidAskInput), &tool.ToolContext{IsNonInteractive: true})
	if perm == nil || perm.Behavior != types.PermissionDeny ||
		perm.Reason != "非交互模式无法向用户提问（AskUserQuestion 需要终端 stdin）" {
		t.Fatalf("CheckPermissions 非交互拒绝文案与 HEAD 不一致: %+v", perm)
	}

	// 2. CheckPermissions 交互且无 Interactor：返回 nil（与 HEAD 一致）。
	if p := tl.CheckPermissions(json.RawMessage(wp1ValidAskInput), &tool.ToolContext{}); p != nil {
		t.Fatalf("交互无 Interactor CheckPermissions 应返回 nil，实得 %+v", p)
	}
	if p := tl.CheckPermissions(json.RawMessage(wp1ValidAskInput), nil); p != nil {
		t.Fatalf("nil tctx CheckPermissions 应返回 nil，实得 %+v", p)
	}

	// 3. Call 非交互：硬编码 HEAD 报错文本逐字比对。
	res, err := tl.Call(context.Background(), json.RawMessage(wp1ValidAskInput), &tool.ToolContext{IsNonInteractive: true})
	if err != nil || res == nil || !res.IsError || res.Content != "错误: 非交互模式下无法执行 AskUserQuestion" {
		t.Fatalf("Call 非交互报错与 HEAD 不一致: res=%+v err=%v", res, err)
	}

	// 4. tctx == nil：走原有非 stdin 参数校验分支（不会阻塞 stdin），与 HEAD 报错文本一致。
	resNilCtx, err := tl.Call(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil || resNilCtx == nil || !resNilCtx.IsError || resNilCtx.Content != "错误: question 不能为空" {
		t.Fatalf("nil tctx Call 行为漂移: res=%+v err=%v", resNilCtx, err)
	}
}

// TestWP1AskUserRemoteEndToEndViaRunToolUse 验证在 RunToolUse 编排里：
// CheckPermissions 返回 nil → GlobalPerm 放行只读 → 进入 Call → Interactor.Ask，
// 不会因 IsNonInteractive 卡在工具权限拒绝，也不会调 stdin。
func TestWP1AskUserRemoteEndToEndViaRunToolUse(t *testing.T) {
	stub := &wp1AskStubInteractor{askFn: func(context.Context, tool.AskRequest) (tool.AskDecision, error) {
		return tool.AskDecision{Answers: json.RawMessage(`[{"question":"选择部署方案？","answer":"方案A"}]`)}, nil
	}}
	reg := tool.NewRegistry()
	reg.Register(NewAskUserQuestionTool())
	tctx := &tool.ToolContext{
		IsNonInteractive: true, SessionID: "s-e2e", Interactor: stub,
		GlobalPerm: permissions.NewChecker(types.PermissionModeDefault),
	}
	msg := tool.RunToolUse(context.Background(), types.ContentBlock{
		Type: types.ContentBlockToolUse, ID: "tu-ask-e2e", Name: AskUserQuestionToolName,
		Input: json.RawMessage(wp1ValidAskInput),
	}, reg, tctx, nil)
	if len(msg.Content) != 1 {
		t.Fatalf("期望 1 个结果块: %+v", msg)
	}
	cb := msg.Content[0]
	if cb.IsError || !strings.Contains(cb.Content, "方案A") || cb.ToolUseID != "tu-ask-e2e" {
		t.Fatalf("端到端远程 Ask 失败: %+v", cb)
	}
	if len(stub.reqs) != 1 {
		t.Fatalf("Interactor.Ask 应被调用 1 次，实得 %d", len(stub.reqs))
	}
}
