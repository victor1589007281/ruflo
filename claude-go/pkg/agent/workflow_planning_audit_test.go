package agent

import (
	"context"
	"strings"
	"testing"
)

func TestPlanningAuditWorkflow_证据链与完整矩阵契约(t *testing.T) {
	def := WorkflowDefFromBuiltin("planning-audit")
	if def == nil {
		t.Fatal("内置 planning-audit 工作流未注册")
	}
	if def.Mode != "pipeline" {
		t.Fatalf("mode=%q, want pipeline", def.Mode)
	}
	if len(def.Stages) != 3 {
		t.Fatalf("stages=%d, want audit/challenge/adjudicate", len(def.Stages))
	}
	for i, name := range []string{"audit", "challenge", "adjudicate"} {
		st := def.Stages[i]
		if st.Name != name || st.Agent != "planning-auditor" {
			t.Errorf("stage[%d]=%s/%s, want %s/planning-auditor", i, st.Name, st.Agent, name)
		}
		for _, keyword := range []string{"requirements", "implementation_evidence", "test_evidence", "unverified", "evidence_level"} {
			if !strings.Contains(st.Prompt, keyword) {
				t.Errorf("stage %s 缺少证据契约 %q", st.Name, keyword)
			}
		}
		// 团队执行路径按角色名推断档位, 角色工具表不生效; 阶段必须自己钉住只读名单。
		// 少了这一条, 模型会拿到 StructuredOutput, 把审核对象塞进工具入参, 阶段正文
		// 只剩"已提交", webapp 的严格 JSON 解析三阶段全灭 (Deep 实测)。
		if st.Tools == nil || st.Tools.Allow == nil {
			t.Fatalf("stage %s 未声明工具白名单", st.Name)
		}
		if got := strings.Join(*st.Tools.Allow, ","); got != "Read,Grep,Glob" {
			t.Fatalf("stage %s 工具面必须只读, got %q", st.Name, got)
		}
	}
	if got := def.Stages[1].DependsOn; len(got) != 1 || got[0] != "audit" {
		t.Fatalf("challenge dependsOn=%v", got)
	}
	if got := def.Stages[2].DependsOn; len(got) != 1 || got[0] != "challenge" {
		t.Fatalf("adjudicate dependsOn=%v", got)
	}
}

func TestPlanningAuditorRole_只读且不伪造运行时结论(t *testing.T) {
	roles := NewRoleRegistry(t.TempDir())
	role := roles.Get("planning-auditor")
	if role == nil {
		t.Fatal("planning-auditor 内置角色缺失")
	}
	if role.MaxTurns < 12 || role.FinalizeTurns != 1 {
		t.Fatalf("审核预算不足或没有收口: max=%d finalize=%d", role.MaxTurns, role.FinalizeTurns)
	}
	if role.MaxTokens < 32768 {
		t.Fatalf("完整规划矩阵的输出预算过低: maxTokens=%d", role.MaxTokens)
	}
	budget := 16384
	applyRoleOutputBudget(roles, "planning-auditor", false, &budget)
	if budget != role.MaxTokens {
		t.Fatalf("工作流没有应用角色输出预算: got=%d want=%d", budget, role.MaxTokens)
	}
	applyRoleOutputBudget(roles, "planning-auditor", true, &budget)
	if budget != role.MaxTokens {
		t.Fatal("未改模型时不应重复改写输出预算")
	}
	stageModelBudget := 8192
	applyRoleOutputBudget(roles, "planning-auditor", true, &stageModelBudget)
	if stageModelBudget != 8192 {
		t.Fatalf("阶段显式模型预算被角色覆盖: got=%d", stageModelBudget)
	}
	if got := strings.Join(role.Tools, ","); got != "Read,Grep,Glob" {
		t.Fatalf("规划审核必须硬限制为只读工具，got %q", got)
	}
	for _, keyword := range []string{"规划条目", "unverified", "不得声称运行过测试", "file:line"} {
		if !strings.Contains(role.SystemPrompt, keyword) {
			t.Errorf("角色提示词缺少 %q", keyword)
		}
	}
}

// TestPlanningAuditPrompt_阶段契约不被角色模板吞掉 锁住 Deep 团队路径的根因修复。
//
// 角色模板 (roles.go 的 planning-auditor) 自带 {objective}, 旧组合逻辑据此认为
// "目标已承载" 而整段丢弃 StageDef.Prompt —— 而严格 JSON 契约只在 StageDef.Prompt
// 里。实测 Deep 的三阶段因此全部输出自造 schema, webapp 解析必然失败。
func TestPlanningAuditPrompt_阶段契约不被角色模板吞掉(t *testing.T) {
	roles := NewRoleRegistry(t.TempDir())
	def := WorkflowDefFromBuiltin(planningAuditWorkflowName)
	if def == nil {
		t.Fatal("内置 planning-audit 工作流未注册")
	}
	objective := "请对仓库 /tmp/dts 做规划符合度审核。\nPLANNING_AUDIT_RUNTIME_JSON={\"version\":1}"
	for _, stage := range def.Stages {
		got := buildStagePromptWithRoles(stage, objective, nil, roles)
		if n := strings.Count(got, objective); n != 1 {
			t.Fatalf("阶段 %s 的目标应出现且只出现一次, got %d", stage.Name, n)
		}
		for _, keyword := range []string{"只输出一个严格 JSON", `"verdict"`, "审核纪律"} {
			if !strings.Contains(got, keyword) {
				t.Fatalf("阶段 %s 未把输出契约送达模型, 缺少 %q", stage.Name, keyword)
			}
		}
	}
}

func planningRuntimeObjective(payload string) string {
	return "请做规划符合度审核。\n\n以下运行参数由 webapp 生成：\n" + planningAuditRuntimePrefix + payload
}

func TestPlanningAuditRuntime_按阶段应用模型与有界预算(t *testing.T) {
	def := WorkflowDefFromBuiltin(planningAuditWorkflowName)
	if def == nil {
		t.Fatal("内置 planning-audit 工作流未注册")
	}
	objective := planningRuntimeObjective(`{"version":1,"model":"opencode:deepseek-v4.1-flash","stages":{"audit":{"maxTurns":26,"maxTokens":28672,"timeoutSec":660},"challenge":{"maxTurns":18,"maxTokens":32768,"timeoutSec":900}}}`)
	got := applyPlanningAuditRuntimeControls(context.Background(), def, objective)
	if got == def {
		t.Fatal("命中运行参数时应返回副本，而不是修改共享定义")
	}
	if def.Stages[0].Model != "" || def.Stages[0].MaxTokens != 0 {
		t.Fatal("注册表里的共享定义被就地修改")
	}
	audit := got.Stages[0]
	if audit.Model != "opencode:deepseek-v4.1-flash" || audit.MaxTurns != 26 || audit.MaxTokens != 28672 || audit.TimeoutSec != 660 {
		t.Fatalf("audit 阶段预算未应用: %+v", audit)
	}
	challenge := got.Stages[1]
	if challenge.MaxTurns != 18 || challenge.MaxTokens != 32768 || challenge.TimeoutSec != 900 {
		t.Fatalf("challenge 阶段预算未应用: %+v", challenge)
	}
	// 未声明的阶段保持原样（不继承相邻阶段的预算）。
	if got.Stages[2].MaxTokens != 0 || got.Stages[2].TimeoutSec != 0 {
		t.Fatalf("adjudicate 不应被隐式赋值: %+v", got.Stages[2])
	}

	// 恢复路径没有工作流名，只对三个审定阶段生效。
	single := applyPlanningAuditSingleStageControls(context.Background(), def.Stages[0], objective)
	if single.MaxTokens != 28672 || single.Model != "opencode:deepseek-v4.1-flash" {
		t.Fatalf("单阶段恢复路径未应用预算: %+v", single)
	}

	// 非规划工作流不消费该行。
	other := &WorkflowDef{Name: "code-review", Stages: []StageDef{{Name: "audit", Agent: "review-agent"}}}
	if out := applyPlanningAuditRuntimeControls(context.Background(), other, objective); out != other {
		t.Fatal("非 planning-audit 工作流不应被改写")
	}
}

func TestPlanningAuditRuntime_非法输入不放大预算(t *testing.T) {
	def := WorkflowDefFromBuiltin(planningAuditWorkflowName)
	cases := map[string]string{
		"未知阶段":   `{"version":1,"stages":{"final":{"maxTokens":65536}}}`,
		"版本不对":   `{"version":2,"stages":{"audit":{"maxTokens":32768}}}`,
		"token 超限": `{"version":1,"stages":{"audit":{"maxTokens":999999}}}`,
		"turn 负数":  `{"version":1,"stages":{"audit":{"maxTurns":-1}}}`,
		"超时过短":   `{"version":1,"stages":{"audit":{"timeoutSec":5}}}`,
		"未知字段":   `{"version":1,"stages":{"audit":{"maxTokens":32768}},"unbounded":true}`,
		"字段类型错":  `{"version":1,"stages":{"audit":{"maxTokens":"65536"}}}`,
		"非法模型名":  `{"version":1,"model":"bad model!","stages":{"audit":{"maxTokens":32768}}}`,
		"尾随内容":   `{"version":1,"stages":{"audit":{"maxTokens":32768}}}{}`,
		"空阶段表":   `{"version":1,"stages":{}}`,
	}
	for name, payload := range cases {
		got := applyPlanningAuditRuntimeControls(context.Background(), def, planningRuntimeObjective(payload))
		if got != def {
			t.Errorf("%s：非法参数不应改写定义", name)
		}
		for _, st := range got.Stages {
			if st.MaxTokens != 0 || st.MaxTurns != 0 {
				t.Errorf("%s：非法参数被应用成预算 %+v", name, st)
			}
		}
	}
	// 重复运行参数行同样拒绝。
	dup := planningRuntimeObjective(`{"version":1,"stages":{"audit":{"maxTokens":32768}}}`) +
		"\n" + planningAuditRuntimePrefix + `{"version":1,"stages":{"audit":{"maxTokens":65536}}}`
	if got := applyPlanningAuditRuntimeControls(context.Background(), def, dup); got != def {
		t.Fatal("重复运行参数行应整体拒绝")
	}
	// 未携带运行参数时完全不动。
	if got := applyPlanningAuditRuntimeControls(context.Background(), def, "普通 objective"); got != def {
		t.Fatal("没有运行参数行时不应改写定义")
	}
}
