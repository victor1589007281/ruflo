package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/edg"
	"github.com/anthropic/claude-go/pkg/engine/internal_hook"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
	"github.com/anthropic/claude-go/pkg/types"
)

func apiToolNames(tools []types.APITool) map[string]bool {
	out := make(map[string]bool, len(tools))
	for _, t := range tools {
		out[t.Name] = true
	}
	return out
}

// EDG 开启时 plan_next 默认暴露, 即使 Config.AllowedTools 是显式白名单且不含它:
// 只读托管 agent (--allowed-tools Read,Grep,...) 也必须能交图。图里的 action
// 仍然受白名单约束 —— 广告面放宽不等于能力面放宽。
func TestEDGPlanNextExposedDespiteStaticAllowlist(t *testing.T) {
	cwd := t.TempDir()
	e := edgTestEngine(t, cwd)
	e.Config.AllowedTools = map[string]bool{builtin.FileReadToolName: true}

	if !e.planNextExposed(&RunOverrides{}) {
		t.Fatal("EDG 已开 + 静态白名单不含 plan_next 时仍应默认暴露")
	}
	// 对照: 白名单对普通工具仍然生效 (Bash 不在名单里 → 不广告)。
	if e.Config.toolExposedWith(e.Config.AllowedTools, builtin.PlanNextToolName) {
		t.Fatal("前提变了: toolExposedWith 居然放行了白名单外的 plan_next, 本测试失去意义")
	}

	names := apiToolNames(e.exposedAPITools(e.Tools.APITools(), e.Config.AllowedTools, true, true))
	if !names[builtin.PlanNextToolName] {
		t.Fatal("plan_next 应在广告面上")
	}
	if names["Bash"] {
		t.Fatal("白名单外的 Bash 不该出现在广告面上")
	}

	// 图上出现白名单外的动作: 提交时整图拒收, 并把原因说清楚。
	blk := types.ContentBlock{
		Type:  types.ContentBlockToolUse,
		ID:    "plan-bash",
		Name:  builtin.PlanNextToolName,
		Input: json.RawMessage(`{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"echo hi"}}]}`),
	}
	st, msg := e.edgPlanResult(context.Background(), blk, cwd, e.Config.AllowedTools)
	if st != nil {
		t.Fatal("图里有白名单外的工具, 不该被受理")
	}
	if !msg.Content[0].IsError {
		t.Fatal("拒收必须回 is_error 的 tool_result")
	}
	if !strings.Contains(msg.Content[0].Content, "不在本会话可用范围内") {
		t.Fatalf("拒收理由应指向会话白名单, 实际: %q", msg.Content[0].Content)
	}
}

// 四条显式关闭路径都要压过默认暴露。
func TestEDGPlanNextExposedExplicitOff(t *testing.T) {
	cwd := t.TempDir()

	t.Run("EDG 关闭", func(t *testing.T) {
		e := edgTestEngine(t, cwd)
		e.Config.EDG = edg.Config{Enabled: false}
		if e.planNextExposed(&RunOverrides{}) {
			t.Fatal("EDG 关闭时不应暴露")
		}
	})

	t.Run("--no-plan-next", func(t *testing.T) {
		e := edgTestEngine(t, cwd)
		e.Config.DisablePlanNext = true
		if e.planNextExposed(&RunOverrides{}) {
			t.Fatal("DisablePlanNext 应压过默认暴露")
		}
	})

	t.Run("DisabledTools 点名", func(t *testing.T) {
		e := edgTestEngine(t, cwd)
		e.Config.DisabledTools = map[string]bool{builtin.PlanNextToolName: true}
		if e.planNextExposed(&RunOverrides{}) {
			t.Fatal("黑名单应压过默认暴露")
		}
	})

	t.Run("单轮白名单排除", func(t *testing.T) {
		e := edgTestEngine(t, cwd)
		allow := []string{builtin.FileReadToolName}
		if e.planNextExposed(&RunOverrides{AllowedTools: &allow}) {
			t.Fatal("单轮白名单不含 plan_next 时不应暴露")
		}
		// 单轮白名单里写了 plan_next 才放行。
		withPlan := []string{builtin.FileReadToolName, builtin.PlanNextToolName}
		if !e.planNextExposed(&RunOverrides{AllowedTools: &withPlan}) {
			t.Fatal("单轮白名单显式包含 plan_next 时应暴露")
		}
	})

	t.Run("注册表没有该工具", func(t *testing.T) {
		e := edgTestEngine(t, cwd)
		e.Tools = nil
		if e.planNextExposed(&RunOverrides{}) {
			t.Fatal("工具注册表不可用时不应暴露")
		}
	})
}

// 装配自报与出站广告面必须同口径: plan_next 被广告时不能在报告里算"隐藏",
// 否则对账读的是两段不同的代码 (历史上正是这种错位让一份 fail-closed 白名单
// 看起来"一致")。
func TestEDGPlanNextReportMatchesAdvertising(t *testing.T) {
	e := edgTestEngine(t, t.TempDir())
	e.Config.AllowedTools = map[string]bool{builtin.FileReadToolName: true}

	visible := map[string]bool{}
	for _, n := range e.VisibleTools() {
		visible[n] = true
	}
	hidden := map[string]bool{}
	for _, n := range e.HiddenTools() {
		hidden[n] = true
	}
	if !visible[builtin.PlanNextToolName] || hidden[builtin.PlanNextToolName] {
		t.Fatalf("plan_next 应在可见面: visible=%v hidden=%v", visible, hidden)
	}
	if visible["Bash"] || !hidden["Bash"] {
		t.Fatalf("白名单外的 Bash 应算隐藏: visible=%v hidden=%v", visible, hidden)
	}
}

// 静态白名单不含 plan_next 时, ToolGateHook 也必须与广告面同口径放行 ——
// 否则模型看到入口、调用后却先收到一条"不在本会话允许的工具清单内"的假拒绝,
// 再收到引擎的受理回执。review-agent 这类只读托管 agent 会因此放弃交图。
func TestEDGToolGateExemptsPlanNextFromStaticAllowlist(t *testing.T) {
	e := edgTestEngine(t, t.TempDir())
	e.Config.AllowedTools = map[string]bool{builtin.FileReadToolName: true}

	allow := e.toolGateAllowlist()
	if allow == nil || !allow[builtin.PlanNextToolName] {
		t.Fatalf("EDG 开启时 gate 白名单应补上 plan_next: %v", allow)
	}
	if !allow[builtin.FileReadToolName] {
		t.Fatal("原有白名单项不能丢")
	}
	if allow["Bash"] {
		t.Fatal("gate 白名单不能凭空放宽普通工具")
	}
	if e.Config.AllowedTools[builtin.PlanNextToolName] {
		t.Fatal("toolGateAllowlist 不得修改 Config.AllowedTools")
	}

	// 真实 HookChain 上验证: plan_next 块不能被 ToolGateHook 拦掉。
	e.RefreshHooks()
	res, err := e.HookChain.Execute(internal_hook.PhasePreToolUse, &internal_hook.HookContext{
		Ctx: context.Background(),
		ToolUseBlocks: []types.ContentBlock{{
			Type: types.ContentBlockToolUse,
			ID:   "plan-1",
			Name: builtin.PlanNextToolName,
		}},
	})
	if err != nil {
		t.Fatalf("HookChain: %v", err)
	}
	if res != nil {
		for _, m := range res.AppendMsgs {
			for _, b := range m.Content {
				if b.Type == types.ContentBlockToolResult && b.IsError && strings.Contains(b.Content, builtin.PlanNextToolName) {
					t.Fatalf("plan_next 被 ToolGateHook 假拒: %q", b.Content)
				}
			}
		}
		if res.ToolUseBlocks != nil && len(res.ToolUseBlocks) == 0 {
			t.Fatal("plan_next 被 hook 从工具列表里删掉了")
		}
	}

	// EDG 关闭时不能补: plan_next 不该在受限会话里被放行。
	e.Config.EDG = edg.Config{Enabled: false}
	if got := e.toolGateAllowlist(); got[builtin.PlanNextToolName] {
		t.Fatal("EDG 关闭时 gate 白名单不应补 plan_next")
	}
	// DisabledTools 点名时同样不能补 (黑名单优先)。
	e.Config.EDG = edg.Config{Enabled: true}
	e.Config.DisabledTools = map[string]bool{builtin.PlanNextToolName: true}
	if got := e.toolGateAllowlist(); got[builtin.PlanNextToolName] {
		t.Fatal("DisabledTools 点名 plan_next 时 gate 白名单不应补")
	}
}
