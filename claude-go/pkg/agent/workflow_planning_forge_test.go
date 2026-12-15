package agent

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestPlanningForgePrompt_阶段契约完整送达(t *testing.T) {
	roles := NewRoleRegistry(t.TempDir())
	def := WorkflowDefFromBuiltin(planningForgeWorkflowName)
	if def == nil {
		t.Fatal("内置 planning-forge 工作流未注册")
	}
	objective := "需求：为数据传输服务增加断点续传。\nPLANNING_FORGE_RUNTIME_JSON={\"version\":1}"
	for _, stage := range def.Stages {
		got := buildStagePromptWithRoles(stage, objective, nil, roles)
		if n := strings.Count(got, objective); n != 1 {
			t.Fatalf("阶段 %s 的目标出现 %d 次:\n%s", stage.Name, n, got)
		}
		for _, keyword := range []string{"只输出一个严格 JSON", `"documents"`, `"acceptance"`, "规划纪律"} {
			if !strings.Contains(got, keyword) {
				t.Fatalf("阶段 %s 缺少契约关键词 %q", stage.Name, keyword)
			}
		}
	}
}

// TestPlanningForge_OnlyResearchRequiresWebSearch 锁住闸门的适用面。
//
// 设计与复核阶段的工具面里**没有** WebSearch/WebFetch; 给它们也打上
// RequireWebSearch 会让引擎在收口时注入"去调用 WebSearch", 而模型根本调不到 ——
// 白白多烧一轮请求, 最后还是零调用收口。闸门只该落在能真正联网的阶段。
func TestPlanningForge_OnlyResearchRequiresWebSearch(t *testing.T) {
	def := WorkflowDefFromBuiltin(planningForgeWorkflowName)
	if def == nil {
		t.Fatal("内置 planning-forge 工作流未注册")
	}
	for _, st := range def.Stages {
		want := st.Name == "research"
		if st.RequireWebSearch != want {
			t.Fatalf("阶段 %s RequireWebSearch=%v, 期望 %v", st.Name, st.RequireWebSearch, want)
		}
	}
}

func TestParser_PlanningForgeRuntimeDirective(t *testing.T) {
	objective := "需求：x\n" + planningForgeRuntimePrefix +
		`{"version":1,"model":"opencode:deepseek-v4.1-flash","stages":{"research":{"maxTurns":20,"maxTokens":49152,"timeoutSec":900},"design":{"maxTurns":18,"maxTokens":61440,"timeoutSec":1200},"review":{"maxTurns":12,"maxTokens":49152,"timeoutSec":600}}}`
	rt, ok, err := parsePlanningForgeRuntimeDirective(objective)
	if err != nil || !ok {
		t.Fatalf("应解析成功: ok=%v err=%v", ok, err)
	}
	if rt.Model != "opencode:deepseek-v4.1-flash" || rt.Stages["design"].MaxTurns != 18 {
		t.Fatalf("解析结果不符: %+v", rt)
	}

	// 未知阶段、越界值、重复行都必须拒绝，不能静默放大预算。
	for name, bad := range map[string]string{
		"未知阶段": planningForgeRuntimePrefix + `{"version":1,"stages":{"audit":{"maxTurns":10}}}`,
		"轮次越界": planningForgeRuntimePrefix + `{"version":1,"stages":{"research":{"maxTurns":999}}}`,
		"重复行":  planningForgeRuntimePrefix + `{"version":1,"stages":{"research":{"maxTurns":10}}}` + "\n" + planningForgeRuntimePrefix + `{"version":1,"stages":{"design":{"maxTurns":10}}}`,
	} {
		if _, _, err := parsePlanningForgeRuntimeDirective("需求\n" + bad); err == nil {
			t.Fatalf("%s 应被拒绝", name)
		}
	}
}

func TestApplyPlanningForgeRuntimeControls(t *testing.T) {
	wf := WorkflowDefFromBuiltin(planningForgeWorkflowName)
	objective := "需求：x\n" + planningForgeRuntimePrefix +
		`{"version":1,"model":"opencode:deepseek-v4.1-flash","stages":{"research":{"maxTurns":21,"maxTokens":49152,"timeoutSec":900},"design":{"maxTurns":19,"maxTokens":61440,"timeoutSec":1200},"review":{"maxTurns":13,"maxTokens":49152,"timeoutSec":600}}}`
	got := applyPlanningForgeRuntimeControls(context.Background(), wf, objective)
	if got == wf {
		t.Fatal("命中运行参数时必须返回副本")
	}
	want := map[string]int{"research": 21, "design": 19, "review": 13}
	for _, st := range got.Stages {
		if st.MaxTurns != want[st.Name] || st.Model != "opencode:deepseek-v4.1-flash" {
			t.Fatalf("阶段 %s 未应用预算: %+v", st.Name, st)
		}
	}
	// 注册表里的原定义不能被改写。
	for _, st := range wf.Stages {
		if st.MaxTurns == want[st.Name] {
			t.Fatalf("共享定义被修改: %s maxTurns=%d", st.Name, st.MaxTurns)
		}
	}
}

// TestPipelineRecovery_AppliesPlanningForgeBudgets 锁住团队默认路径。
// 与 planning-audit 同病：绕过 WorkflowExecutor.Execute 时，声明预算不会生效。
func TestPipelineRecovery_AppliesPlanningForgeBudgets(t *testing.T) {
	def := WorkflowDefFromBuiltin(planningForgeWorkflowName)
	if def == nil {
		t.Fatal("内置 planning-forge 工作流未注册")
	}
	wf := &WorkflowDef{Name: planningForgeWorkflowName, Mode: "pipeline", Stages: []StageDef{def.Stages[0]}}
	objective := "需求：x\n" + planningForgeRuntimePrefix +
		`{"version":1,"stages":{"research":{"maxTurns":21,"maxTokens":49152,"timeoutSec":900}}}`

	var gotDecl StageDecl
	var remaining time.Duration
	we := &WorkflowExecutor{
		roles: NewRoleRegistry(t.TempDir()),
		factory: func(ctx context.Context, _, _ string) (AgentRunner, error) {
			gotDecl = StageDeclFromContext(ctx)
			if dl, ok := ctx.Deadline(); ok {
				remaining = time.Until(dl)
			}
			return &promptCaptureRunner{capture: func(string) {}}, nil
		},
		notify: func(_, _ string) {},
	}
	team := newStubTeam(t, "forge-budget")
	team.Agents["planning-architect"] = &BGAgent{Name: "planning-architect", Role: "planning-architect", Status: AgentStatusIdle}
	coord := &Coordinator{checkpoints: map[string]*Checkpoint{}, notify: func(_, _ string) {}}

	if _, err := coord.runPipelineWithRecovery(context.Background(), wf, objective, team, we); err != nil {
		t.Fatalf("单阶段管线应完成: %v", err)
	}
	if gotDecl.MaxTurns != 21 || gotDecl.MaxTokens != 49152 {
		t.Fatalf("阶段预算未送达执行器: %+v", gotDecl)
	}
	// 执行器读不到这条声明, 引擎就不会装强制联网闸 —— 深度档首轮"零调用收口
	// 却声称无 WebSearch 可用"正是这么来的。
	if !gotDecl.RequireWebSearch {
		t.Fatal("调研阶段的 RequireWebSearch 未送达执行器")
	}
	if gotDecl.FinalizeTurns <= 0 || gotDecl.FinalizeInstruction == "" {
		t.Fatalf("调研阶段的 FinalizeTurns 未送达执行器: %+v", gotDecl)
	}
	if remaining < 14*time.Minute {
		t.Fatalf("声明的 15 分钟被外层超时截断, 剩余仅 %s", remaining.Round(time.Second))
	}
}

// TestPlanningForge_ResearchStageRegistersWebTools 锁住 2026-12-11 生产事故的根因:
// 阶段没写 Profile 时按角色名推断成 coding 档, 而 coding 档不注册 WebSearch/
// WebFetch; 白名单与已注册工具取交集后静默丢失, 模型交图被 EDG 判"未知工具"。
func TestPlanningForge_ResearchStageRegistersWebTools(t *testing.T) {
	def := WorkflowDefFromBuiltin(planningForgeWorkflowName)
	if def == nil {
		t.Fatal("内置 planning-forge 工作流未注册")
	}
	var research *StageDef
	for i := range def.Stages {
		if def.Stages[i].Name == "research" {
			research = &def.Stages[i]
			break
		}
	}
	if research == nil || research.Tools == nil {
		t.Fatal("调研阶段缺少 StageTools")
	}
	if research.Tools.Profile != ProfileAnalysis {
		t.Fatalf("调研阶段必须显式使用 analysis 档 (当前 %q): coding 档不注册联网工具", research.Tools.Profile)
	}
	if research.Tools.Allow == nil {
		t.Fatal("调研阶段缺少工具白名单")
	}
	has := func(name string) bool {
		for _, a := range *research.Tools.Allow {
			if a == name {
				return true
			}
		}
		return false
	}
	for _, name := range []string{"WebSearch", "WebFetch", "code_intel_query", "code_intel_status"} {
		if !has(name) {
			t.Fatalf("调研阶段白名单缺少 %s", name)
		}
	}
	if !research.RequireWebSearch || !research.RequireCodeIntel {
		t.Fatalf("调研阶段必须开启强制检索闸: webSearch=%v codeIntel=%v", research.RequireWebSearch, research.RequireCodeIntel)
	}
	for _, st := range def.Stages {
		if st.FinalizeTurns <= 0 {
			t.Fatalf("阶段 %s 必须配置 FinalizeTurns, 否则跑满 maxTurns 会以 tool_use 收尾", st.Name)
		}
		if strings.TrimSpace(st.FinalizeInstruction) == "" {
			t.Fatalf("阶段 %s 必须携带 JSON 收口契约", st.Name)
		}
	}
	// 调研阶段收口只能要调研 JSON: 把 design 的完整文档契约复制给它会让模型在
	// 尾轮硬写整套设计文档 (2026-12-15 第二轮规划卡在 5min+ 超时的直接诱因)。
	if strings.Contains(research.FinalizeInstruction, "documents 必须给出 design/") {
		t.Fatalf("调研阶段收口契约不应索要完整设计文档: %s", research.FinalizeInstruction)
	}
	if !strings.Contains(research.FinalizeInstruction, "调研") {
		t.Fatalf("调研阶段收口契约应明确只要调研 JSON: %s", research.FinalizeInstruction)
	}
}
