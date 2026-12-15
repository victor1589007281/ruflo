package agent

import "github.com/anthropic/claude-go/pkg/graph"

// dev-flow — 一键开发流：规划 → 开发 → 审核 → 核对 → 提交。
//
// 节点语义：
//   - plan     : 普通 planner agent 产出实现计划；
//   - develop  : 普通 coder agent，但绑定一次性会话（ephemeral "run:{runId}"），
//     由 sessionapi 模板 dev.coder 在缺失时创建，后续轮次复用同一会话；
//   - review   : 确定性 gate，对开发结果做审核；
//   - verify   : reviewer agent，绑定 scope=change 的 verify.reviewer 会话（按 change
//     键复用固定核对员实例；缺 key 时 runner 回退 global 并记 scope_fallback）；
//   - commit   : agent 形态的提交节点，由 CommitExecutor 执行真实 git 提交；仅当
//     verify 成功（条件 ok）时入边满足才调度；
//   - rework   : verify 失败（条件 fail）时的返工分支，记录返工修复动作。
//
// 关于返工边：graph.Validate 明确拒绝环（以及自环），因此不能在 DAG 中把
// verify 直接指回 develop。这里用显式条件边承载「verify fail → 返工节点」：
// rework 节点仅在 verify 失败时被调度，commit 节点仅在 verify 成功时被调度；
// 返工后的再次开发由调用方以返工结论作为新目标重跑本工作流（或后续若引擎支持
// 带条件的 loop 重入再替换为真正的回环）。这样既保留失败分支的可观测行为，
// 又保持图的无环、可校验与可恢复。
func devFlowWorkflow() *WorkflowDef {
	return &WorkflowDef{
		Name:         "dev-flow",
		Description:  "一键开发流：规划→开发(一次性会话)→审核门禁→核对(change 级会话)→提交(CommitExecutor，verify ok 才入边)",
		Mode:         "graph",
		ProducesCode: true,
		Stages: []StageDef{
			{
				Name:   "plan",
				Agent:  "planner",
				Kind:   "agent",
				Prompt: "你是开发规划者。针对目标给出可执行的实现计划、涉及文件与验收点：\n{objective}",
			},
			{
				Name:      "develop",
				Agent:     "coder",
				Kind:      "agent",
				DependsOn: []string{"plan"},
				Prompt:    "按计划完成代码修改。目标：{objective}\n计划与上游产出：\n{prev_result}",
				Session: &graph.SessionBinding{
					Ephemeral: "run:{runId}",
					Template:  "dev.coder",
					OnMissing: "create",
				},
			},
			{
				Name:      "review",
				Agent:     "reviewer",
				Kind:      "gate",
				DependsOn: []string{"develop"},
				Prompt:    "审核开发改动与计划的一致性、正确性与风险，输出评分与问题清单。目标：{objective}\n开发产出：\n{prev_result}",
			},
			{
				Name:      "verify",
				Agent:     "reviewer",
				Kind:      "agent",
				DependsOn: []string{"review"},
				Prompt:    "核对代码改动是否满足审核结论与验收标准。目标：{objective}\n审核产出：\n{prev_result}",
				Session: &graph.SessionBinding{
					Scope:     "change",
					Template:  "verify.reviewer",
					OnMissing: "create",
				},
			},
			{
				Name:           "commit",
				Agent:          "coder",
				Kind:           "agent",
				DependsOn:      []string{"verify"},
				EdgeConditions: map[string]string{"verify": "ok"},
				Prompt:         "提交已核对通过的改动。仅提交调用方通过 commit_paths 显式声明的 repo 相对路径，并在人工批准后执行。目标：{objective}\n核对产出：\n{prev_result}",
				Commit: &graph.CommitSpec{
					// 安全默认：不猜测 develop 的文件集合，也不默认放开全仓 Paths=["."]。
					// 调用方须用 commit_paths（逗号/换行分隔）或 override.Commit.Paths 显式授权；
					// 明确需要宽松策略时仍可通过 override 同时设置 Paths=["."] 与 RequireApproval=false。
					Paths:           nil,
					RequireApproval: true,
					MaxAttempts:     2,
					MessageTemplate: "feat: dev-flow {runId}\n\n{verify_output}",
				},
			},
			{
				Name:           "rework",
				Agent:          "coder",
				Kind:           "agent",
				DependsOn:      []string{"verify"},
				EdgeConditions: map[string]string{"verify": "fail"},
				Prompt:         "核对失败，请基于核对产出整理返工修复项并实施返工。目标：{objective}\n核对产出：\n{prev_result}",
			},
		},
	}
}
