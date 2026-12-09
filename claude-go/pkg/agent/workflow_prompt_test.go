package agent

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestBuildStagePromptWithRoles_PreservesObjectiveAcrossTemplateShapes(t *testing.T) {
	const objective = "先 Read /home/victor/base/git/gitee/diagramforge/tools/arch2d/runs/test/objective.md，然后严格按 BRIEF 执行。MODEL_ALIAS=opencode:hungerg-free。"
	roles := NewRoleRegistryFrom(nil)
	for _, role := range []*RoleDef{
		{Name: "persona-no-objective", Category: "workflow", SystemPrompt: "你是海报审计员，只根据源码产出模型。"},
		{Name: "role-with-objective", Category: "workflow", SystemPrompt: "你是海报审计员。\n任务：{objective}\n{prev_result}"},
	} {
		if err := roles.RegisterCustom(role); err != nil {
			t.Fatal(err)
		}
	}

	for _, c := range []struct {
		name     string
		stage    StageDef
		useRoles bool
	}{
		{
			name:     "人格角色加无目标占位的阶段说明",
			stage:    StageDef{Name: "intake", Agent: "persona-no-objective", Prompt: "先读 BRIEF，再写 MODEL_PATH。"},
			useRoles: true,
		},
		{
			name:     "人格角色加空阶段说明",
			stage:    StageDef{Name: "intake", Agent: "persona-no-objective"},
			useRoles: true,
		},
		{
			// 角色模板已含 {objective} 时, 阶段说明里的**输出契约**仍必须送达;
			// 只把目标去重, 不能像旧行为那样整段丢弃 (planning-audit 的严格
			// JSON 契约就是这样在团队路径上消失的)。
			name:     "角色模板已承载目标但仍保留阶段契约",
			stage:    StageDef{Name: "intake", Agent: "role-with-objective", Prompt: "{objective}\n\n阶段输出契约：只输出严格 JSON。"},
			useRoles: true,
		},
		{
			name:  "角色表缺失但阶段说明非空",
			stage: StageDef{Name: "intake", Agent: "unregistered", Prompt: "先读 BRIEF，再写 MODEL_PATH。"},
		},
		{
			name:  "角色表缺失且阶段说明为空",
			stage: StageDef{Name: "intake", Agent: "unregistered"},
		},
	} {
		c := c
		t.Run(c.name, func(t *testing.T) {
			var registry *RoleRegistry
			if c.useRoles {
				registry = roles
			}
			got := buildStagePromptWithRoles(c.stage, objective, nil, registry)
			if n := strings.Count(got, objective); n != 1 {
				t.Fatalf("目标应完整出现且只出现一次，实际 %d 次:\n%s", n, got)
			}
			if c.useRoles && c.stage.Agent == "role-with-objective" && !strings.Contains(got, "阶段输出契约：只输出严格 JSON") {
				t.Fatal("角色模板已含目标时仍必须拼接 stage prompt 的阶段契约")
			}
		})
	}
}

func TestBuildStagePromptWithRoles_ObjectiveFallbackIncludesDependency(t *testing.T) {
	const objective = "先 Read /home/victor/base/git/gitee/diagramforge/tools/arch2d/runs/test/objective.md。"
	roles := NewRoleRegistryFrom(nil)
	if err := roles.RegisterCustom(&RoleDef{
		Name: "persona-no-objective", Category: "workflow", SystemPrompt: "你是海报审计员。",
	}); err != nil {
		t.Fatal(err)
	}
	got := buildStagePromptWithRoles(
		StageDef{Name: "dry", Agent: "persona-no-objective", DependsOn: []string{"intake"}},
		objective, map[string]string{"intake": "model ready"}, roles,
	)
	if !strings.Contains(got, "### Dependency output from intake:") || !strings.Contains(got, "model ready") {
		t.Fatalf("目标补齐块丢失上游交接:\n%s", got)
	}
}

// TestSummarizeDependency_PreservesStrictJSONArtifact 锁住机器产物通道。
// 严格 JSON 被按散文摘要后会变成 1500 字符的残片, 下游阶段无法在上一版矩阵上
// 修订 (planning-audit 的 challenge/adjudicate 正是这样退化成独立初审的)。
func TestSummarizeDependency_PreservesStrictJSONArtifact(t *testing.T) {
	audit := `{"verdict":"request_changes","summary":"` + strings.Repeat("审核说明", 600) + `","requirements":[]}`
	if got := summarizeDependency(audit); got != audit {
		t.Fatalf("严格 JSON 产物被摘要, got %d 字符 (want %d)", len(got), len(audit))
	}
	prose := strings.Repeat("普通说明文字。", 500)
	if got := summarizeDependency(prose); !strings.HasPrefix(got, "[摘要] ") {
		t.Fatalf("散文仍应走摘要通道, got %q", got[:min(40, len(got))])
	}
}

func TestExecuteSingleStage_ObjectiveReachesRunner(t *testing.T) {
	const objective = "先 Read /home/victor/base/git/gitee/diagramforge/tools/arch2d/runs/test/objective.md，再按 BRIEF 执行。"
	var gotPrompt string
	we := &WorkflowExecutor{
		roles: NewRoleRegistryFrom(nil),
		factory: func(_ context.Context, _, _ string) (AgentRunner, error) {
			return &promptCaptureRunner{capture: func(prompt string) { gotPrompt = prompt }}, nil
		},
		notify: func(_, _ string) {},
	}
	if err := we.roles.RegisterCustom(&RoleDef{
		Name: "persona-no-objective", Category: "workflow", SystemPrompt: "你是海报审计员。",
	}); err != nil {
		t.Fatal(err)
	}
	team := newStubTeam(t, "objective-delivery")
	team.Agents["persona-no-objective"] = &BGAgent{Name: "persona-no-objective", Role: "persona-no-objective", Status: AgentStatusIdle}
	stage := StageDef{Name: "intake", Agent: "persona-no-objective", Prompt: "先读 BRIEF，再写 MODEL_PATH。"}
	res := we.ExecuteSingleStage(context.Background(), stage, objective, nil, team)
	if res.Status != TaskCompleted {
		t.Fatalf("阶段应完成: %+v", res)
	}
	if n := strings.Count(gotPrompt, objective); n != 1 {
		t.Fatalf("runner 未收到完整目标或目标重复，实际 %d 次:\n%s", n, gotPrompt)
	}
}

// TestPipelineRecovery_AppliesPlanningRuntimeBudgets 锁住团队默认执行路径。
// 团队默认走 Coordinator.runPipelineWithRecovery, 它不经过 WorkflowExecutor.Execute;
// 漏掉那里的运行参数应用, 声明的 22 分钟会被外层 10 分钟角色超时截断 (实测 DTS)。
func TestPipelineRecovery_AppliesPlanningRuntimeBudgets(t *testing.T) {
	def := WorkflowDefFromBuiltin(planningAuditWorkflowName)
	if def == nil {
		t.Fatal("内置 planning-audit 工作流未注册")
	}
	wf := &WorkflowDef{Name: planningAuditWorkflowName, Mode: "pipeline", Stages: []StageDef{def.Stages[0]}}
	objective := planningRuntimeObjective(`{"version":1,"stages":{"audit":{"maxTurns":26,"maxTokens":61440,"timeoutSec":1320}}}`)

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
	team := newStubTeam(t, "runtime-budget")
	team.Agents["planning-auditor"] = &BGAgent{Name: "planning-auditor", Role: "planning-auditor", Status: AgentStatusIdle}
	coord := &Coordinator{checkpoints: map[string]*Checkpoint{}, notify: func(_, _ string) {}}

	if _, err := coord.runPipelineWithRecovery(context.Background(), wf, objective, team, we); err != nil {
		t.Fatalf("单阶段管线应完成: %v", err)
	}
	if gotDecl.MaxTurns != 26 || gotDecl.MaxTokens != 61440 {
		t.Fatalf("阶段预算未送达执行器: %+v", gotDecl)
	}
	if remaining < 20*time.Minute {
		t.Fatalf("声明的 22 分钟被外层超时截断, 剩余仅 %s", remaining.Round(time.Second))
	}
}

type promptCaptureRunner struct {
	capture func(string)
}

func (r *promptCaptureRunner) Execute(_ context.Context, prompt string) (string, error) {
	r.capture(prompt)
	return "已读取 BRIEF 并完成源码审计，模型与计划均已落盘。\n\n## 分析\n- 结论：目标与固定路径完整送达。\n- 方案：按 BRIEF 验收。", nil
}
