// builtin_pipeline_roots_test.go — 内置工作流的"隐式根"体检。
//
// 动态工作流在注册/装载时由 validateSingleImplicitRoot 硬性拒绝多隐式根;
// 内置工作流走的是 ValidateStagesOnly (它有意不查依赖关系, 因为部分内置的
// stage 列表不是完整 DAG)。但内置里 mode ∈ pipeline/fanout/adversarial 的那些
// 确实会落到 executePipeline + filterParallel 兜底上, 所以它们必须自己守住
// 同一条不变量。这条测试就是那条不变量在内置表上的落点 —— 新增内置工作流时,
// 若忘了写 dependsOn, 这里会红, 而不是等到某次真实执行才发现下游拿到空上游。
package agent

import (
	"strings"
	"testing"
)

func TestBuiltinPipelineWorkflowsHaveSingleImplicitRoot(t *testing.T) {
	for _, n := range BuiltinWorkflowNames() {
		def := WorkflowDefFromBuiltin(n)
		if def == nil {
			continue
		}
		switch def.Mode {
		case "pipeline", "fanout", "adversarial":
		default:
			continue
		}
		var roots []string
		for _, s := range def.Stages {
			if len(s.DependsOn) == 0 && !s.Parallel {
				roots = append(roots, s.Name)
			}
		}
		if len(roots) > 1 {
			t.Errorf("内置工作流 %q (mode=%s) 有 %d 个隐式根阶段 %v: 它们会被 filterParallel 兜底并行启动, 下游 {prev_result} 为空。"+
				"请用 DependsOn 串成 DAG, 或显式标 parallel: true",
				n, def.Mode, len(roots), strings.Join(roots, ", "))
		}
	}
}
