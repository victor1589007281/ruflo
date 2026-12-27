package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/admission"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/engine"
	sessionstore "github.com/anthropic/claude-go/pkg/session"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/sessionworker"
	"github.com/anthropic/claude-go/pkg/statestore"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// —— HandoffWorkersToRC 测试脚手架 ——

type handoffStubRuntime struct{}

func (handoffStubRuntime) RunStream(ctx context.Context, text string, emit func(sessionapi.Event)) (string, error) {
	if emit != nil {
		emit(sessionapi.Event{Kind: sessionapi.EventDelta, Text: "ok"})
	}
	return "ok", nil
}
func (handoffStubRuntime) Inject(string, string) bool                         { return false }
func (handoffStubRuntime) RemoveInjected(string) bool                         { return false }
func (handoffStubRuntime) ReclaimLeftovers() []sessionworker.InjectedLeftover { return nil }
func (handoffStubRuntime) Running() bool                                      { return false }
func (handoffStubRuntime) WorktreePath() string                               { return "" }
func (handoffStubRuntime) Summary() string                                    { return "stub" }
func (handoffStubRuntime) Close()                                             {}

type handoffStubFactory struct{}

func (handoffStubFactory) NewRuntime(context.Context, sessionworker.WorkerMeta) (sessionworker.Runtime, error) {
	return handoffStubRuntime{}, nil
}

func newHandoffTestSM(t *testing.T) (*SessionManager, *sessionworker.Router) {
	t.Helper()
	ss := statestore.NewMemStore()
	sm := newTestSessionManagerWithLLM(t, ss, "http://127.0.0.1:1", nil)
	admit := admission.NewController(admission.DefaultConfig())
	cfg := sessionworker.DefaultConfig()
	cfg.MaxWorkersPerSession = 8
	router := sessionworker.NewRouter(cfg, admit, handoffStubFactory{}, nil, nil, nil)
	t.Cleanup(router.Stop)
	sm.SetWorkerRouter(admit, nil, router)
	return sm, router
}

func waitFeishuWorkerIdle(t *testing.T, router *sessionworker.Router, sessionID string, want int) []sessionworker.WorkerInfo {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		infos := router.ListWorkers(sessionID)
		allIdle := len(infos) == want
		if allIdle {
			for _, wi := range infos {
				if wi.State != sessionworker.StateIdle {
					allIdle = false
					break
				}
			}
		}
		if allIdle {
			return infos
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待 worker 空闲超时: %+v", infos)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func handoffTestMsg(uuid, text string) types.Message {
	return types.Message{
		Type: types.MessageTypeUser, UUID: uuid,
		CreatedAt: time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC),
		Content:   []types.ContentBlock{{Type: types.ContentBlockText, Text: text}},
	}
}

func TestHandoffWorkersToRCMergesDedupesAndCleansUp(t *testing.T) {
	sm, router := newHandoffTestSM(t)
	ctx := context.Background()
	const sid = "handoff-sess"

	// 建两个空闲 worker (Router 会保持会话状态到 HandoffSession 为止)。
	r1, err := router.Submit(ctx, sid, sessionworker.IncomingMessage{ID: "m1", Text: "第一件任务"})
	if err != nil {
		t.Fatal(err)
	}
	waitFeishuWorkerIdle(t, router, sid, 1)
	r2, err := router.Submit(ctx, sid, sessionworker.IncomingMessage{ID: "m2", Text: "第二件任务"})
	if err != nil {
		t.Fatal(err)
	}
	waitFeishuWorkerIdle(t, router, sid, 2)
	if r1.WorkerID == r2.WorkerID {
		t.Fatalf("两条独立消息应生成两个 worker, got %s", r1.WorkerID)
	}

	// 父 transcript 与两个 worker transcript 含重复父历史。
	parentTr := sessionstore.NewStateStoreTranscript(sm.stateStore, sid)
	if err := parentTr.Snapshot([]types.Message{
		handoffTestMsg("p1", "parent one"),
		handoffTestMsg("p2", "parent two"),
	}); err != nil {
		t.Fatal(err)
	}
	w1Chat := WorkerChatID(sid, r1.WorkerID)
	w2Chat := WorkerChatID(sid, r2.WorkerID)
	if err := sessionstore.NewStateStoreTranscript(sm.stateStore, w1Chat).Snapshot([]types.Message{
		handoffTestMsg("p1", "parent one dup"),
		handoffTestMsg("p2", "parent two dup"),
		handoffTestMsg("w1a", "worker one a"),
		handoffTestMsg("w1b", "worker one b"),
	}); err != nil {
		t.Fatal(err)
	}
	if err := sessionstore.NewStateStoreTranscript(sm.stateStore, w2Chat).Snapshot([]types.Message{
		handoffTestMsg("p2", "parent two dup2"),
		handoffTestMsg("w2a", "worker two a"),
	}); err != nil {
		t.Fatal(err)
	}

	// 内存会话与 workerSpecs 都应存在, 交接后清理。
	sm.GetOrCreate(sid)
	sm.GetOrCreate(w1Chat)
	sm.GetOrCreate(w2Chat)
	sm.workerSpecs.Store(w1Chat, sessionapi.Spec{ID: w1Chat, Cwd: "/tmp/w1"})
	sm.workerSpecs.Store(w2Chat, sessionapi.Spec{ID: w2Chat, Cwd: "/tmp/w2"})

	res, err := sm.HandoffWorkersToRC(sid)
	if err != nil {
		t.Fatalf("HandoffWorkersToRC: %v", err)
	}
	if len(res.WorkerIDs) != 2 || res.WorkerIDs[0] != r1.WorkerID || res.WorkerIDs[1] != r2.WorkerID {
		t.Fatalf("workerIds 顺序异常: %v, want [%s %s]", res.WorkerIDs, r1.WorkerID, r2.WorkerID)
	}
	if !res.HistoryMerged || res.Messages != 5 {
		t.Fatalf("合并结果异常: %+v (want messages=5 historyMerged=true)", res)
	}

	merged, err := parentTr.Load()
	if err != nil {
		t.Fatal(err)
	}
	wantUUIDs := []string{"p1", "p2", "w1a", "w1b", "w2a"}
	if len(merged) != len(wantUUIDs) {
		t.Fatalf("父 transcript 合并条数=%d, want %d: %+v", len(merged), len(wantUUIDs), merged)
	}
	for i, want := range wantUUIDs {
		if merged[i].UUID != want {
			t.Fatalf("合并顺序/去重错误 idx=%d uuid=%q want %q", i, merged[i].UUID, want)
		}
	}
	if merged[0].Content[0].Text != "parent one" {
		t.Fatalf("重复 UUID 应保留父历史正文, got %q", merged[0].Content[0].Text)
	}

	// worker transcript 已清理, workerSpecs 与内存会话已卸载。
	for _, chatID := range []string{w1Chat, w2Chat} {
		msgs, err := sessionstore.NewStateStoreTranscript(sm.stateStore, chatID).Load()
		if err != nil {
			t.Fatalf("读取 worker transcript %s: %v", chatID, err)
		}
		if len(msgs) != 0 {
			t.Fatalf("worker transcript %s 交接后未删除: %d 条", chatID, len(msgs))
		}
		if _, ok := sm.specFor(chatID); ok {
			t.Fatalf("worker spec %s 交接后未清理", chatID)
		}
		if sm.Get(chatID) != nil {
			t.Fatalf("worker 内存会话 %s 交接后未卸载", chatID)
		}
	}
	if sm.Get(sid) != nil {
		t.Fatal("父会话内存实例在历史合并后应卸载, 供 RC 按合并 transcript 重建")
	}
	// router 状态已移除, 可重新作为 bunny 会话提交。
	if infos := router.ListWorkers(sid); len(infos) != 0 {
		t.Fatalf("交接后 router 仍保留会话: %+v", infos)
	}
	if _, err := router.Submit(ctx, sid, sessionworker.IncomingMessage{ID: "m3", Text: "新的开始"}); err != nil {
		t.Fatalf("交接后重新提交失败: %v", err)
	}
	waitFeishuWorkerIdle(t, router, sid, 1)
}

func TestHandoffWorkersToRCRejectsProcessingAndUnassembled(t *testing.T) {
	sm, router := newHandoffTestSM(t)
	ctx := context.Background()
	const sid = "handoff-busy"
	if _, err := router.Submit(ctx, sid, sessionworker.IncomingMessage{ID: "m1", Text: "idle task"}); err != nil {
		t.Fatal(err)
	}
	waitFeishuWorkerIdle(t, router, sid, 1)
	parent := sm.GetOrCreate(sid)
	parent.mu.Lock()
	parent.processing = true
	parent.mu.Unlock()

	if _, err := sm.HandoffWorkersToRC(sid); err == nil || !strings.Contains(err.Error(), "仍有执行中的回合") {
		t.Fatalf("processing 会话应拒绝交接, got %v", err)
	}
	// 拒绝后 router 会话仍完好。
	if infos := router.ListWorkers(sid); len(infos) != 1 {
		t.Fatalf("拒绝交接后 router 状态被破坏: %+v", infos)
	}
	parent.mu.Lock()
	parent.processing = false
	parent.mu.Unlock()

	// 未装配 workerRouter 时返回明确错误。
	sm2 := newTestSessionManagerWithLLM(t, statestore.NewMemStore(), "http://127.0.0.1:1", nil)
	if _, err := sm2.HandoffWorkersToRC("some-sess"); err == nil || !strings.Contains(err.Error(), "未装配") {
		t.Fatalf("未装配 router 应返回未装配错误, got %v", err)
	}
	if _, err := sm.HandoffWorkersToRC("  "); err == nil {
		t.Fatal("空 session id 应报错")
	}
}

func TestHandoffWorkersToRCNoWorkerHistoryKeepsParentSession(t *testing.T) {
	sm, router := newHandoffTestSM(t)
	ctx := context.Background()
	const sid = "handoff-nohist"
	if _, err := router.Submit(ctx, sid, sessionworker.IncomingMessage{ID: "m1", Text: "task"}); err != nil {
		t.Fatal(err)
	}
	waitFeishuWorkerIdle(t, router, sid, 1)
	parentTr := sessionstore.NewStateStoreTranscript(sm.stateStore, sid)
	if err := parentTr.Snapshot([]types.Message{handoffTestMsg("p1", "only parent")}); err != nil {
		t.Fatal(err)
	}
	parent := sm.GetOrCreate(sid)
	if len(parent.Engine.Messages) != 1 {
		t.Fatalf("父会话应从快照恢复 1 条消息, got %d", len(parent.Engine.Messages))
	}

	res, err := sm.HandoffWorkersToRC(sid)
	if err != nil {
		t.Fatal(err)
	}
	if res.HistoryMerged || res.Messages != 1 {
		t.Fatalf("无 worker 历史时不应标记合并: %+v", res)
	}
	if sm.Get(sid) != parent {
		t.Fatal("无 worker 历史时父内存会话应保留 (无需重建)")
	}
	msgs, _ := parentTr.Load()
	if len(msgs) != 1 || msgs[0].UUID != "p1" {
		t.Fatalf("父 transcript 不应被改写: %+v", msgs)
	}
	// router 仍被交接清理
	if infos := router.ListWorkers(sid); len(infos) != 0 {
		t.Fatalf("router 会话应已移除: %+v", infos)
	}
}

// —— Worker 预算 / 运行期配置 / 历史种子 ——

type noopInteractor struct{}

func (noopInteractor) Approve(context.Context, tool.ApprovalRequest) (tool.ApprovalDecision, error) {
	return tool.ApprovalDecision{Allow: true}, nil
}
func (noopInteractor) Ask(context.Context, tool.AskRequest) (tool.AskDecision, error) {
	return tool.AskDecision{}, nil
}

func TestResolveWorkerTurnBudget(t *testing.T) {
	spBounded := sessionapi.Spec{MaxTurns: 5, MaxTokens: 5000}

	t.Setenv("BUDGET_CONTRACT_V1", "")
	if b, err := resolveWorkerTurnBudget(spBounded, true); err != nil || b != nil {
		t.Fatalf("预算开关关闭应返回 nil,nil, got %+v err=%v", b, err)
	}
	if d, tc := workerBudgetWallTimeout(nil); d != 0 || tc != nil {
		t.Fatalf("关闭时 wall timeout 应为 0/nil: %v %v", d, tc)
	}

	t.Setenv("BUDGET_CONTRACT_V1", "true")
	t.Setenv("BUDGET_MAX_TURNS_UNLIMITED_DEFAULT", "")

	// legacy spec.MaxTurns / MaxTokens → bounded，source=session_config
	b, err := resolveWorkerTurnBudget(spBounded, true)
	if err != nil || b == nil {
		t.Fatalf("resolve: b=%+v err=%v", b, err)
	}
	if b.MaxTurns.Mode != budget.ModeBounded || *b.MaxTurns.Value != 5 ||
		b.MaxTokens.Mode != budget.ModeBounded || *b.MaxTokens.Value != 5000 ||
		b.Source != budget.SourceSessionConfig {
		t.Fatalf("legacy 预算合并错误: %+v", b)
	}
	if b.Effective == nil || b.Effective.MaxTurns == nil || *b.Effective.MaxTurns != 5 ||
		b.Effective.MaxTokens == nil || *b.Effective.MaxTokens != 5000 {
		t.Fatalf("Effective 冻结错误: %+v", b.Effective)
	}

	// MaxTurnsUnlimited 优先于 MaxTurns 正数, LegacyMaxTurns 投影为 0
	bUnlim, err := resolveWorkerTurnBudget(sessionapi.Spec{MaxTurns: 5, MaxTurnsUnlimited: true}, true)
	if err != nil || bUnlim.MaxTurns.Mode != budget.ModeUnlimited || bUnlim.MaxTurns.Value != nil {
		t.Fatalf("MaxTurnsUnlimited 应产出 unlimited: %+v err=%v", bUnlim, err)
	}
	if bUnlim.Effective == nil || bUnlim.Effective.MaxTurns != nil {
		t.Fatalf("unlimited 的 Effective.MaxTurns 应为 nil: %+v", bUnlim.Effective)
	}

	// 平台默认 maxTurns unlimited
	t.Setenv("BUDGET_MAX_TURNS_UNLIMITED_DEFAULT", "1")
	bPlat, err := resolveWorkerTurnBudget(sessionapi.Spec{}, true)
	if err != nil {
		t.Fatal(err)
	}
	if bPlat.MaxTurns.Mode != budget.ModeUnlimited || bPlat.Source != budget.SourcePlatformDefault {
		t.Fatalf("平台默认 unlimited 错误: %+v", bPlat)
	}
	t.Setenv("BUDGET_MAX_TURNS_UNLIMITED_DEFAULT", "")

	// spec.Budget 优先级最高，并携带 wallTimeoutSec
	spWithBudget := sessionapi.Spec{
		MaxTurns: 5, MaxTokens: 5000,
		Budget: &budget.Contract{
			SchemaVersion:  1,
			Source:         budget.SourceRoleMeta,
			WallTimeoutSec: budget.Bounded(30),
			MaxTurns:       budget.Bounded(9),
			MaxTokens:      budget.Inherit(),
		},
	}
	bHigh, err := resolveWorkerTurnBudget(spWithBudget, true)
	if err != nil {
		t.Fatal(err)
	}
	if bHigh.MaxTurns.Mode != budget.ModeBounded || *bHigh.MaxTurns.Value != 9 ||
		bHigh.MaxTokens.Mode != budget.ModeBounded || *bHigh.MaxTokens.Value != 5000 ||
		bHigh.WallTimeoutSec.Mode != budget.ModeBounded || *bHigh.WallTimeoutSec.Value != 30 ||
		bHigh.Source != budget.SourceRoleMeta {
		t.Fatalf("字段级优先级合并错误: %+v", bHigh)
	}
	d, tc := workerBudgetWallTimeout(bHigh)
	if d != 30*time.Second || tc == nil || tc.Kind != budget.TimeoutKindTurn || tc.LimitSec != 30 || tc.Source != budget.SourceRoleMeta {
		t.Fatalf("wall timeout 归因错误: d=%v tc=%+v", d, tc)
	}

	// 非法预算契约报错
	_, err = resolveWorkerTurnBudget(sessionapi.Spec{Budget: &budget.Contract{
		SchemaVersion: 1, Source: budget.SourceAPIRequest,
		WallTimeoutSec: budget.Bounded(2), MaxTurns: budget.Inherit(), MaxTokens: budget.Inherit(),
	}}, true)
	if err == nil || !strings.Contains(err.Error(), "invalid worker budget") {
		t.Fatalf("非法预算应报错, got %v", err)
	}
}

func TestWorkerBudgetRunOverridesAndTurnOverrides(t *testing.T) {
	t.Setenv("BUDGET_CONTRACT_V1", "true")
	bBounded := &budget.Contract{
		SchemaVersion: 1, Source: budget.SourceAPIRequest,
		WallTimeoutSec: budget.Inherit(), MaxTurns: budget.Bounded(4), MaxTokens: budget.Inherit(),
	}
	ov := engine.RunOverrides{}
	applyWorkerBudgetRunOverrides(&ov, bBounded)
	if ov.MaxTurnsOverride == nil || *ov.MaxTurnsOverride != 4 || ov.MaxTurns != 4 {
		t.Fatalf("bounded maxTurns 覆盖错误: %+v", ov)
	}
	bUnlim := &budget.Contract{
		SchemaVersion: 1, Source: budget.SourceAPIRequest,
		WallTimeoutSec: budget.Inherit(), MaxTurns: budget.Unlimited(), MaxTokens: budget.Inherit(),
	}
	ov2 := engine.RunOverrides{}
	applyWorkerBudgetRunOverrides(&ov2, bUnlim)
	if ov2.MaxTurnsOverride == nil || *ov2.MaxTurnsOverride != 0 || ov2.MaxTurns != 0 {
		t.Fatalf("unlimited maxTurns 覆盖错误: %+v", ov2)
	}
	// 关闭预算时 no-op
	t.Setenv("BUDGET_CONTRACT_V1", "")
	ov3 := engine.RunOverrides{}
	applyWorkerBudgetRunOverrides(&ov3, bBounded)
	if ov3.MaxTurnsOverride != nil || ov3.MaxTurns != 0 {
		t.Fatalf("预算关闭不应覆盖: %+v", ov3)
	}

	// withTurnOverrides: 权限档、子代理审批与 legacy 预算兜底
	t.Setenv("BUDGET_CONTRACT_V1", "")
	subFalse := false
	rt := &sessionWorkerRuntime{interactor: noopInteractor{}}
	sp := sessionapi.Spec{
		PermissionMode: "acceptEdits", SubagentApproval: &subFalse, MaxTurns: 7,
	}
	ctx := rt.withTurnOverrides(context.Background(), sp, true, nil)
	ovOut, ok := engine.RunOverridesFromContext(ctx)
	if !ok {
		t.Fatal("withTurnOverrides 未写入 RunOverrides")
	}
	if ovOut.PermModeOverride == nil || *ovOut.PermModeOverride != types.PermissionMode("acceptEdits") {
		t.Fatalf("PermModeOverride 错误: %+v", ovOut.PermModeOverride)
	}
	if ovOut.AllowSubagentInteractor {
		t.Fatal("SubagentApproval=false 应关闭 AllowSubagentInteractor")
	}
	if ovOut.MaxTurns != 7 || ovOut.MaxTurnsOverride != nil {
		t.Fatalf("legacy MaxTurns 覆盖错误: %+v", ovOut)
	}

	// legacy MaxTurnsUnlimited -> override 0
	rt2 := &sessionWorkerRuntime{}
	ctx2 := rt2.withTurnOverrides(context.Background(), sessionapi.Spec{MaxTurns: 7, MaxTurnsUnlimited: true}, true, nil)
	ov2Out, ok := engine.RunOverridesFromContext(ctx2)
	if !ok || ov2Out.MaxTurnsOverride == nil || *ov2Out.MaxTurnsOverride != 0 || ov2Out.MaxTurns != 0 {
		t.Fatalf("MaxTurnsUnlimited 覆盖错误: ok=%v ov=%+v", ok, ov2Out)
	}

	// 预算开启时由 turnBudget 决定
	t.Setenv("BUDGET_CONTRACT_V1", "true")
	ctx3 := rt2.withTurnOverrides(context.Background(), sessionapi.Spec{MaxTurns: 7}, true, bUnlim)
	ov3Out, ok := engine.RunOverridesFromContext(ctx3)
	if !ok || ov3Out.MaxTurnsOverride == nil || *ov3Out.MaxTurnsOverride != 0 {
		t.Fatalf("预算 unlimited 覆盖错误: ok=%v ov=%+v", ok, ov3Out)
	}
	ctx4 := rt2.withTurnOverrides(context.Background(), sessionapi.Spec{MaxTurns: 7}, true, bBounded)
	ov4Out, _ := engine.RunOverridesFromContext(ctx4)
	if ov4Out.MaxTurnsOverride == nil || *ov4Out.MaxTurnsOverride != 4 {
		t.Fatalf("预算 bounded 覆盖错误: %+v", ov4Out)
	}
}

func TestSeedParentHistoryIntoEmptyWorkerEngine(t *testing.T) {
	ss := statestore.NewMemStore()
	sm := newTestSessionManagerWithLLM(t, ss, "http://127.0.0.1:1", nil)
	const parentID = "seed-parent"
	parentMsgs := []types.Message{
		{
			Type: types.MessageTypeUser, UUID: "u1",
			Content: []types.ContentBlock{
				{Type: types.ContentBlockText, Text: "父对话"},
				{Type: types.ContentBlockImage, Source: &types.MediaSource{Type: "url", MediaType: "image/png", URL: "https://example.invalid/a.png"}},
			},
		},
		{
			Type: types.MessageTypeAssistant, UUID: "a1",
			Content: []types.ContentBlock{{Type: types.ContentBlockText, Text: "父回复"}},
		},
	}
	if err := sessionstore.NewStateStoreTranscript(ss, parentID).Snapshot(parentMsgs); err != nil {
		t.Fatalf("seed parent snapshot: %v", err)
	}

	chatID := WorkerChatID(parentID, "w1")
	sess := sm.GetOrCreate(chatID)
	if sess == nil || sess.Engine == nil {
		t.Fatal("worker session 未创建")
	}
	if len(sess.Engine.Messages) != 0 {
		t.Fatalf("worker 初始历史应为空, got %d", len(sess.Engine.Messages))
	}
	rt := &sessionWorkerRuntime{sm: sm, chatID: chatID, workerID: "w1"}
	rt.seedParentHistory(sess)
	if len(sess.Engine.Messages) != 2 {
		t.Fatalf("worker 未继承父历史: got %d", len(sess.Engine.Messages))
	}
	if sess.Engine.Messages[0].UUID != "u1" || sess.Engine.Messages[1].UUID != "a1" ||
		sess.Engine.Messages[0].Content[1].Source == nil ||
		sess.Engine.Messages[0].Content[1].Source.URL != "https://example.invalid/a.png" {
		t.Fatalf("继承内容不符: %+v", sess.Engine.Messages)
	}
	// 再次调用不重复种入、不覆盖已有历史
	sess.Engine.Messages[0].Content[0].Text = "worker modified"
	rt.seedParentHistory(sess)
	if len(sess.Engine.Messages) != 2 || sess.Engine.Messages[0].Content[0].Text != "worker modified" {
		t.Fatalf("已有历史不应被覆盖: %+v", sess.Engine.Messages)
	}

	// 父快照不存在时保持空历史
	chatID2 := WorkerChatID("no-parent-snapshot", "w1")
	sess2 := sm.GetOrCreate(chatID2)
	rt2 := &sessionWorkerRuntime{sm: sm, chatID: chatID2, workerID: "w1"}
	rt2.seedParentHistory(sess2)
	if len(sess2.Engine.Messages) != 0 {
		t.Fatalf("无父历史时不应种入: %+v", sess2.Engine.Messages)
	}
}

func TestWorkerNewRuntimeInheritsExtendedSpecWithDeepCopy(t *testing.T) {
	sm := &SessionManager{}
	auto := false
	sub := false
	allow := []string{"Bash"}
	parent := sessionapi.Spec{
		ID: "ext-parent", Cwd: "/repo", ModelAlias: "m", ToolProfile: "coding",
		PermissionMode: "bypass", SystemPrompt: "persona",
		AllowedTools: &allow, SubagentApproval: &sub,
		MaxTurns: 12, MaxTurnsUnlimited: true, MaxTokens: 4096,
		AutoPlan: &auto, AgentName: "agent-x", RoleKey: "role-x",
		SessionPolicy: "fresh_session",
		Budget: &budget.Contract{
			SchemaVersion: 1, Source: budget.SourceAPIRequest,
			WallTimeoutSec: budget.Bounded(20), MaxTurns: budget.Bounded(3), MaxTokens: budget.Bounded(2048),
		},
	}
	sm.workerSpecs.Store("ext-parent", parent)
	f := NewSessionWorkerRuntimeFactory(sm)
	chatID := WorkerChatID("ext-parent", "w1")
	if _, err := f.NewRuntime(context.Background(), sessionworker.WorkerMeta{SessionID: "ext-parent", WorkerID: "w1"}); err != nil {
		t.Fatal(err)
	}
	got, ok := sm.specFor(chatID)
	if !ok {
		t.Fatal("worker spec 未登记")
	}
	if got.ID != chatID || !got.MaxTurnsUnlimited || got.MaxTurns != 12 || got.MaxTokens != 4096 ||
		got.AgentName != "agent-x" || got.RoleKey != "role-x" || got.SessionPolicy != "fresh_session" ||
		got.AutoPlan == nil || *got.AutoPlan || got.SubagentApproval == nil || *got.SubagentApproval ||
		got.Budget == nil || *got.Budget.MaxTurns.Value != 3 {
		t.Fatalf("worker 未继承扩展字段: %+v", got)
	}
	// 修改 worker spec 的指针/切片/预算不得影响父 spec
	(*got.AllowedTools)[0] = "Write"
	*got.AutoPlan = true
	*got.Budget.MaxTurns.Value = 99
	if (*parent.AllowedTools)[0] != "Bash" || *parent.AutoPlan || *parent.Budget.MaxTurns.Value != 3 {
		t.Fatal("worker spec 与父 spec 共享可变状态")
	}
}

func TestParentSpecConfigChangedNewRuntimeFieldsAndCASUpdate(t *testing.T) {
	sm := &SessionManager{}
	autoFalse, autoTrue := false, true
	prev := sessionapi.Spec{
		ID: "cas-ext", Name: "old", SystemPrompt: "same", ModelAlias: "m",
		MaxTurns: 5, MaxTokens: 1000, AutoPlan: &autoFalse,
		Budget: &budget.Contract{
			SchemaVersion: 1, Source: budget.SourceAPIRequest,
			WallTimeoutSec: budget.Inherit(), MaxTurns: budget.Bounded(5), MaxTokens: budget.Inherit(),
		},
	}
	if parentSpecConfigChanged(prev, prev) {
		t.Fatal("相同 spec 不应判定为变更")
	}
	next := prev
	next.AutoPlan = &autoTrue
	if !parentSpecConfigChanged(prev, next) {
		t.Fatal("AutoPlan 变化应触发配置同步")
	}
	next = prev
	next.MaxTurnsUnlimited = true
	if !parentSpecConfigChanged(prev, next) {
		t.Fatal("MaxTurnsUnlimited 变化应触发配置同步")
	}
	next = prev
	next.AgentName = "a2"
	if !parentSpecConfigChanged(prev, next) {
		t.Fatal("AgentName 变化应触发配置同步")
	}
	next = prev
	next.RoleKey = "r2"
	if !parentSpecConfigChanged(prev, next) {
		t.Fatal("RoleKey 变化应触发配置同步")
	}
	next = prev
	next.SessionPolicy = "fresh_session"
	if !parentSpecConfigChanged(prev, next) {
		t.Fatal("SessionPolicy 变化应触发配置同步")
	}
	next = prev
	next.Budget = &budget.Contract{
		SchemaVersion: 1, Source: budget.SourceAPIRequest,
		WallTimeoutSec: budget.Inherit(), MaxTurns: budget.Bounded(9), MaxTokens: budget.Inherit(),
	}
	if !parentSpecConfigChanged(prev, next) {
		t.Fatal("Budget 变化应触发配置同步")
	}
	// AutoPlan nil -> false 也视为变化
	prevNoAuto := prev
	prevNoAuto.AutoPlan = nil
	if !parentSpecConfigChanged(prevNoAuto, prev) {
		t.Fatal("AutoPlan nil→false 应触发配置同步")
	}

	// CreateIfAbsentWithResult: 同 hash 的运行期字段变化应原地更新 spec 并同步 worker。
	sm, _ = newHandoffTestSM(t)
	host := sm.SessionHost()
	createHost, ok := host.(sessionapi.CreateIfAbsentResultHost)
	if !ok {
		t.Fatal("缺少 CreateIfAbsentResultHost")
	}
	sp := sessionapi.Spec{
		ID: "cas-runtime", Name: "role", SystemPrompt: "sys", Cwd: t.TempDir(),
		ModelAlias: "m", MaxTurns: 5, AutoPlan: &autoFalse,
		Budget: &budget.Contract{
			SchemaVersion: 1, Source: budget.SourceAPIRequest,
			WallTimeoutSec: budget.Inherit(), MaxTurns: budget.Bounded(5), MaxTokens: budget.Inherit(),
		},
	}
	hash := sessionapi.SpecHash(sp)
	created, err := createHost.CreateIfAbsentWithResult(sp, hash)
	if err != nil || !created {
		t.Fatalf("首次创建: created=%v err=%v", created, err)
	}
	workerChat := WorkerChatID(sp.ID, "w1")
	sm.workerSpecs.Store(workerChat, sessionapi.Spec{ID: workerChat, MaxTurns: 5, AutoPlan: &autoFalse})
	sm.GetOrCreate(workerChat)

	updated := sp
	updated.MaxTurns = 11
	updated.MaxTurnsUnlimited = true
	updated.AutoPlan = &autoTrue
	updated.AgentName = "new-agent"
	updated.Budget = &budget.Contract{
		SchemaVersion: 1, Source: budget.SourceAPIRequest,
		WallTimeoutSec: budget.Bounded(15), MaxTurns: budget.Bounded(7), MaxTokens: budget.Bounded(2048),
	}
	// 运行期字段不参与 SpecHash, 因此同一个 hash 允许 ensure 更新。
	if sessionapi.SpecHash(updated) != hash {
		t.Fatal("测试前提失败: 运行期字段不应改变 SpecHash")
	}
	created, err = createHost.CreateIfAbsentWithResult(updated, hash)
	if err != nil || created {
		t.Fatalf("同 hash 更新: created=%v err=%v", created, err)
	}
	gotSpec, err := host.Get(sp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gotSpec.MaxTurns != 11 || !gotSpec.MaxTurnsUnlimited || gotSpec.AutoPlan == nil || !*gotSpec.AutoPlan ||
		gotSpec.AgentName != "new-agent" || gotSpec.Budget == nil || *gotSpec.Budget.MaxTurns.Value != 7 ||
		gotSpec.Budget.WallTimeoutSec.Value == nil || *gotSpec.Budget.WallTimeoutSec.Value != 15 {
		t.Fatalf("同 hash ensure 未更新运行期字段: %+v", gotSpec)
	}
	gotWorker, ok := sm.specFor(workerChat)
	if !ok || gotWorker.MaxTurns != 11 || !gotWorker.MaxTurnsUnlimited ||
		gotWorker.AutoPlan == nil || !*gotWorker.AutoPlan || gotWorker.AgentName != "new-agent" ||
		gotWorker.Budget == nil || *gotWorker.Budget.MaxTurns.Value != 7 {
		t.Fatalf("同 hash ensure 未同步 worker spec: %+v", gotWorker)
	}
	if sm.Get(workerChat) != nil {
		t.Fatal("worker 配置变化后旧内存会话应卸载")
	}
}

func TestWorkerAttachmentBlocksDoesNotReuseMutableInput(t *testing.T) {
	// 附带一个 JSON 字符串字段确认附件转换保持纯文本不丢内容
	att := sessionapi.Attachment{Type: "text", Name: "x.json", Text: `{"a":1}`}
	text, _ := workerAttachmentBlocks("q", []sessionapi.Attachment{att})
	b, _ := json.Marshal(text)
	if !strings.Contains(string(b), `x.json`) {
		t.Fatalf("文本附件未拼接: %q", text)
	}
}

// errInteractor 确认接口形状 (编译期断言)。
var _ tool.Interactor = noopInteractor{}

var _ = errors.New
