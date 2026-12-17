package agent

import "github.com/anthropic/claude-go/pkg/graph"

// dev-flow — 一键开发流：规划 → 开发 → 审核 → 核对 → 提交。
//
// 节点语义：
//   - plan     : 普通 planner agent 产出实现计划；
//   - develop  : 普通 coder agent，但绑定一次性会话（ephemeral "run:{runId}"），
//     由 sessionapi 模板 dev.coder 在缺失时创建，后续轮次复用同一会话；
//   - review   : 独立审核员会话（dev.reviewer），基于真实 git diff 与冻结契约审核，
//     不复用开发会话，也不再把“最长上游产出”当代码证据；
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
				Prompt: "你是开发规划者。严格依据方案执行契约（需求/验收/测试场景/实现范围）给出可执行的实现计划、涉及文件、逐场景测试落点与验收命令：\n{objective}",
			},
			{
				Name:      "develop",
				Agent:     "coder",
				Kind:      "agent",
				DependsOn: []string{"plan"},
				Prompt:    "按冻结的方案执行契约完成代码修改、在 test_path 写真实自动化测试并运行契约中的 command。只改 allowed_paths 内文件，不删除/跳过/弱化测试，不 git commit/push。目标：{objective}\n计划与上游产出：\n{prev_result}",
				Session: &graph.SessionBinding{
					Ephemeral: "run:{runId}",
					Template:  "dev.coder",
					Backend:   "webapp-claude",
					OnMissing: "create",
				},
			},
			{
				Name:      "review",
				Agent:     "reviewer",
				Kind:      "agent",
				DependsOn: []string{"develop"},
				Prompt:    "你是独立审核员。只依据 claude-go 注入的真实 git diff/status、工作区文件与冻结方案契约审核开发改动，不复述开发自述。逐条核对需求/验收/测试场景覆盖、测试真实性、实现范围与高危问题，并输出严格 JSON（verdict/pass/score/summary/scope_violations/findings）。目标：{objective}\n开发产出（仅供参考）：\n{prev_result}",
				Session: &graph.SessionBinding{
					Scope:     "change",
					Template:  "dev.reviewer",
					Backend:   "webapp-claude",
					OnMissing: "create",
				},
			},
			{
				Name:      "verify",
				Agent:     "reviewer",
				Kind:      "agent",
				DependsOn: []string{"review"},
				Prompt:    "你是独立核对员。只依据真实 git diff/status、工作区代码/测试与冻结方案契约，按 test_scenarios 逐场景输出 PASS/FAIL/UNVERIFIED 严格 JSON。自动化测试命令由提交门禁真实执行；你只读核对，不得修改文件。目标：{objective}\n审核产出：\n{prev_result}",
				Session: &graph.SessionBinding{
					Scope:     "change",
					Template:  "verify.reviewer",
					Backend:   "webapp-claude",
					OnMissing: "create",
				},
			},
			{
				Name:           "commit",
				Agent:          "coder",
				Kind:           "agent",
				DependsOn:      []string{"review", "verify"},
				EdgeConditions: map[string]string{"verify": "ok", "review": "ok"},
				Join:           graph.JoinAnd,
				Prompt:         "提交已审核并核对通过的改动。提交前由 claude-go 确定性校验契约、verify 逐场景 JSON、review 结论、implementation_scope 与规划测试命令；仅提交调用方通过 commit_paths 显式声明的 repo 相对路径，并在人工批准后执行。目标：{objective}\n核对产出：\n{prev_result}",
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
				Prompt:         "核对失败，请按冻结契约与核对结论修复未通过场景/范围越界/测试缺失并重新自测。目标：{objective}\n核对产出：\n{prev_result}",
				Session: &graph.SessionBinding{
					Ephemeral: "run:{runId}",
					Template:  "dev.coder",
					Backend:   "webapp-claude",
					OnMissing: "create",
				},
			},
		},
	}
}
