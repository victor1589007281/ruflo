package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/edg"
	"github.com/anthropic/claude-go/pkg/evolution/tracestore"
	"github.com/anthropic/claude-go/pkg/hooks"
	"github.com/anthropic/claude-go/pkg/permissions"
	"github.com/anthropic/claude-go/pkg/statestore"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
	"github.com/anthropic/claude-go/pkg/trace"
	"github.com/anthropic/claude-go/pkg/types"
)

// newIsolatedEDGEngine 造一个可跑 EDG 的隔离运行引擎: 注册表里有 plan_next,
// 能力白名单只含 noop_tool —— 正是 agent/stage 资产的真实形状。
func newIsolatedEDGEngine(t *testing.T, u *stateUpstreamRun, cfg *Config) *QueryEngine {
	t.Helper()
	reg := tool.NewRegistry()
	reg.Register(noopTool{})
	reg.Register(builtin.NewPlanNextTool())
	client := &api.Client{
		BaseURL: u.srv.URL, APIKey: "k", Model: cfg.Model,
		Client: u.srv.Client(), RetryCount: 0,
	}
	return NewQueryEngine(cfg, client, reg,
		hooks.NewRunner(nil, ""),
		permissions.NewChecker(types.PermissionModeAcceptEdits), nil, nil)
}

// RunIsolated 是 deck 工单与 `run --agent` 的执行面。此前它只在 system prompt
// 里追加 EDG 协议, 却用 toolExposedWith 把 plan_next 从工具表里过滤掉 ——
// 模型看得见"值得交图"的说明, 看不见入口, 于是生产 agent run 零 submitted。
//
// 这条用例把两个判据钉在**实际发出的请求体**与**审计文件**上:
//   - 能力白名单只含 noop_tool 时, plan_next 仍必须出现在请求的 tools 里;
//   - 同批首节点被引擎识别、执行、记账, 且归因字段 (role/workflow) 完整。
func TestIsolatedRunExposesAndExecutesPlanNextUnderAllowlist(t *testing.T) {
	audit := filepath.Join(t.TempDir(), "audit.jsonl")
	t.Setenv("CLAUDE_GO_EDG_AUDIT", audit)

	u := newStateUpstream(t, 0, "done")
	u.custom = func(turn int, _ seenRequest) *types.APIResponse {
		if turn != 0 {
			return nil // 后续回合走默认收尾文本
		}
		return &types.APIResponse{
			ID: "msg_plan", Type: "message", Role: "assistant", Model: "fake-model",
			Content: []types.ContentBlock{
				{Type: types.ContentBlockText, Text: "先交图"},
				{Type: types.ContentBlockToolUse, ID: "pn1", Name: builtin.PlanNextToolName,
					Input: json.RawMessage(`{"nodes":[{"id":"a","action":"noop_tool","literal_args":{}}]}`)},
				// 首节点与 plan_next 同批: 引擎应直接核对并执行, 不再要一轮。
				{Type: types.ContentBlockToolUse, ID: "n1", Name: "noop_tool", Input: json.RawMessage(`{}`)},
			},
			StopReason: "tool_use",
			Usage:      &types.Usage{InputTokens: 5, OutputTokens: 5},
		}
	}

	cfg := &Config{
		Model: "fake-model", Cwd: t.TempDir(), Role: "research-scout",
		Workflow: "deck-ticket", IsNonInteractive: true,
		PermissionMode: types.PermissionModeAcceptEdits,
		AllowedTools:   map[string]bool{"noop_tool": true},
		EDG:            edg.Config{Enabled: true},
	}
	e := newIsolatedEDGEngine(t, u, cfg)
	got, err := e.RunIsolated(context.Background(), "干活", IsolatedRunOptions{MaxTurns: 3})
	if err != nil {
		t.Fatalf("RunIsolated: %v", err)
	}
	if got != "done" {
		t.Fatalf("最终文本不对: %q", got)
	}

	reqs := u.requests()
	if len(reqs) == 0 {
		t.Fatal("上游没有收到请求")
	}
	if !containsString(reqs[0].ToolNames, builtin.PlanNextToolName) {
		t.Fatalf("能力白名单不应过滤掉 plan_next, tools=%v", reqs[0].ToolNames)
	}

	raw, err := os.ReadFile(audit)
	if err != nil {
		t.Fatalf("审计文件未写入: %v", err)
	}
	events := map[string]int{}
	var sawRole, sawWorkflow bool
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var cert edg.Certificate
		if err := json.Unmarshal([]byte(line), &cert); err != nil {
			t.Fatalf("审计行不是 JSON: %v (%s)", err, line)
		}
		events[cert.Event]++
		if cert.Role == "research-scout" {
			sawRole = true
		}
		if cert.Workflow == "deck-ticket" {
			sawWorkflow = true
		}
	}
	for _, want := range []string{"submitted", "accepted", "armed", "node_executed", "completed"} {
		if events[want] == 0 {
			t.Fatalf("缺少 %s 事件, 实际=%v\n%s", want, events, raw)
		}
	}
	if !sawRole || !sawWorkflow {
		t.Fatalf("审计凭据应带 role/workflow 归因: role=%v workflow=%v\n%s", sawRole, sawWorkflow, raw)
	}
}

// 隔离 run 不给 plan_next 放行时, 不能出现"工具不在清单内"的假拒绝 —— 它根本
// 不该被广告 (DisableTools), 而不是先广告再拒。
func TestIsolatedRunDoesNotAdvertisePlanNextWhenToolsDisabled(t *testing.T) {
	t.Setenv("CLAUDE_GO_EDG_AUDIT", filepath.Join(t.TempDir(), "audit.jsonl"))
	u := newStateUpstream(t, 0, "done")
	cfg := &Config{
		Model: "fake-model", Cwd: t.TempDir(), Role: "architect",
		IsNonInteractive: true, PermissionMode: types.PermissionModeAcceptEdits,
		EDG: edg.Config{Enabled: true},
	}
	e := newIsolatedEDGEngine(t, u, cfg)
	if _, err := e.RunIsolated(context.Background(), "想方案", IsolatedRunOptions{MaxTurns: 1, DisableTools: true}); err != nil {
		t.Fatalf("RunIsolated: %v", err)
	}
	if reqs := u.requests(); len(reqs) > 0 && containsString(reqs[0].ToolNames, builtin.PlanNextToolName) {
		t.Fatalf("DisableTools 时 plan_next 不应出现在工具表: %v", reqs[0].ToolNames)
	}
}

// 链执行的工具调用必须与原生批次同源入引用账本: 链不经过 RunTools 之后那两行
// observeMessages/observeFetches, 漏喂的后果是 CitationGate 把"刚抓过"的 URL
// 判成未抓取, 白烧一轮修订。
func TestFeedEDGLedgerRecordsChainFetch(t *testing.T) {
	l := newCitationLedger()
	msgs := []types.Message{
		{Type: types.MessageTypeAssistant, Content: []types.ContentBlock{{
			Type: types.ContentBlockToolUse, ID: "wf1", Name: "WebFetch",
			Input: json.RawMessage(`{"url":"https://example.com/report"}`),
		}}},
		{Type: types.MessageTypeUser, Content: []types.ContentBlock{{
			Type: types.ContentBlockToolResult, ToolUseID: "wf1", Content: "正文",
		}}},
	}
	feedEDGLedger(l, msgs)
	if _, ok := l.fetched["https://example.com/report"]; !ok {
		t.Fatalf("链上成功的 WebFetch 应记入 fetched, got %v", l.fetched)
	}
	// 失败的结果不算"已抓取" —— 403/404 同样带 URL, 判成证据会让审计放过打不开的页面。
	l2 := newCitationLedger()
	msgs[1].Content[0].IsError = true
	feedEDGLedger(l2, msgs)
	if len(l2.fetched) != 0 {
		t.Fatalf("失败的抓取不应入 fetched: %v", l2.fetched)
	}
}

// 快速链执行的工具调用要落 tool_call span, 并带 edg_chain 标签 —— 否则
// "确定性执行替模型跑了什么"在轨迹里完全不可见。
func TestWriteToolCallSpansMarksChain(t *testing.T) {
	store := tracestore.New(statestore.NewMemStore())
	e := &QueryEngine{TraceStore: store}
	ctx := trace.With(context.Background(), trace.IDs{RunID: "run-edg-chain", TurnID: "turn-1"})
	obs := []tool.ToolCallObservation{{
		ToolUseID: "n1", ToolName: "WebFetch",
		Input: json.RawMessage(`{"url":"https://example.com"}`), Output: "ok",
		StartedAt: time.Now(), Duration: 5 * time.Millisecond,
	}}
	e.writeToolCallSpans(ctx, obs, string(types.PermissionModeAcceptEdits), true)

	spans, err := store.ReadRun("run-edg-chain")
	if err != nil {
		t.Fatalf("ReadRun: %v", err)
	}
	if len(spans) != 1 {
		t.Fatalf("应有 1 条 tool_call span, got %d", len(spans))
	}
	sp := spans[0]
	if sp.Kind != "tool_call" || sp.Name != "WebFetch" || sp.TurnID != "turn-1" {
		t.Fatalf("span 字段不对: %+v", sp)
	}
	if sp.Attrs["edg_chain"] != true || sp.Attrs["isolated"] != true {
		t.Fatalf("链执行的 span 应带 edg_chain/isolated 标签: %+v", sp.Attrs)
	}
}

// 快速链的节点必须计入本 run 的工具预算: 隔离 run 此前既不数原生批次、也不数
// 链节点, 带 MaxToolCalls 的 stage 等于没有闸。
func TestEDGChainHonorsMaxToolCalls(t *testing.T) {
	t.Setenv("CLAUDE_GO_EDG_AUDIT", filepath.Join(t.TempDir(), "audit.jsonl"))
	cwd := t.TempDir()
	e := edgTestEngine(t, cwd)
	st := edgPlan(t, e, cwd, `{"nodes":[
		{"id":"a","action":"Bash","literal_args":{"command":"echo a"}},
		{"id":"b","action":"Bash","literal_args":{"command":"echo b"},"predecessors":["a"]}
	]}`)
	st.Armed = true

	used := 1 // 预算已被原生批次用掉一次
	var messages []types.Message
	rt := &edgChainRuntime{
		model: "fake-model", overrides: RunOverrides{MaxToolCalls: 1}, toolCallsUsed: &used,
	}
	e.edgRunChainWithRuntime(context.Background(), st, &messages, make(chan types.Message, 16), rt)

	if used != 1 {
		t.Fatalf("超预算时不应再执行节点, used=%d", used)
	}
	if st.Done["a"] || st.Done["b"] {
		t.Fatalf("预算耗尽后不应有节点执行: done=%v", st.Done)
	}
	if st.AbortReason != "tool_budget_exhausted" {
		t.Fatalf("应以 tool_budget_exhausted 中止, got %q", st.AbortReason)
	}
	if rt.terminal == nil || rt.terminal.Error == nil {
		t.Fatal("预算耗尽应返回终止错误, 而不是静默继续")
	}
}

// 原生批次同样受 MaxToolCalls 约束: 超限的那一批一个都不执行, 且每个 tool_use
// 都要补一条 error tool_result (否则历史里留下悬空 tool_use, 后续请求发不出去)。
func TestIsolatedRunEnforcesMaxToolCalls(t *testing.T) {
	t.Setenv("CLAUDE_GO_EDG_AUDIT", filepath.Join(t.TempDir(), "audit.jsonl"))
	u := newStateUpstream(t, 0, "done")
	u.custom = func(turn int, _ seenRequest) *types.APIResponse {
		if turn != 0 {
			return nil
		}
		return &types.APIResponse{
			ID: "msg_tools", Type: "message", Role: "assistant", Model: "fake-model",
			Content: []types.ContentBlock{
				{Type: types.ContentBlockToolUse, ID: "t1", Name: "noop_tool", Input: json.RawMessage(`{}`)},
				{Type: types.ContentBlockToolUse, ID: "t2", Name: "noop_tool", Input: json.RawMessage(`{}`)},
			},
			StopReason: "tool_use",
			Usage:      &types.Usage{InputTokens: 5, OutputTokens: 5},
		}
	}
	cfg := &Config{
		Model: "fake-model", Cwd: t.TempDir(), IsNonInteractive: true,
		PermissionMode: types.PermissionModeAcceptEdits,
		AllowedTools:   map[string]bool{"noop_tool": true},
		EDG:            edg.Config{Enabled: true},
	}
	e := newIsolatedEDGEngine(t, u, cfg)
	ctx := WithRunOverrides(context.Background(), RunOverrides{MaxToolCalls: 1})
	_, err := e.RunIsolated(ctx, "干活", IsolatedRunOptions{MaxTurns: 3})
	if err == nil || !strings.Contains(err.Error(), "tool call budget exhausted") {
		t.Fatalf("应因工具预算耗尽终止, got err=%v", err)
	}
	if reqs := u.requests(); len(reqs) != 1 {
		t.Fatalf("预算闸应在执行前拦住, 上游只该收到 1 次请求, got %d", len(reqs))
	}
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}
