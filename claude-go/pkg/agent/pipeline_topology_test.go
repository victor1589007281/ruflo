// pipeline_topology_test.go — "隐式根阶段"规则验收。
//
// 背景: executePipeline 的就绪集调度把首轮全部就绪阶段交给 filterParallel,
// 而它的兜底分支把整个就绪集当成一个并行组。于是没写 dependsOn 的多阶段
// pipeline 会全部同时启动, {prev_result} 恒为空, 却每个阶段都 completed。
// 2026-12-05 的 qa-case-designer 真实团队执行就是这个形态。
//
// 这里锁两件事:
//  1. 注册/装载路径必须拒绝多隐式根 (硬错, 不是告警);
//  2. 合法的 DAG (线性链、显式 parallel、同依赖集扇出) 不能被误伤。
package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type runnerFunc func(ctx context.Context, prompt string) (string, error)

func (f runnerFunc) Execute(ctx context.Context, prompt string) (string, error) { return f(ctx, prompt) }

func stageWithPrompt(name string, deps ...string) StageDef {
	return StageDef{Name: name, Agent: "inline-agent", Prompt: "做 " + name, DependsOn: deps}
}

func TestValidateRejectsMultipleImplicitRoots(t *testing.T) {
	wf := &WorkflowDef{
		Name: "bad-pipeline",
		Mode: "pipeline",
		Stages: []StageDef{
			stageWithPrompt("需求分析"),
			stageWithPrompt("用例设计"),
			stageWithPrompt("边界扫描"),
			stageWithPrompt("自检整合"),
		},
	}
	_, err := wf.ValidateAll(nil)
	if err == nil {
		t.Fatal("四个互不依赖的阶段必须被拒绝: 执行器会把它们并行启动")
	}
	if !strings.Contains(err.Error(), "dependsOn") {
		t.Fatalf("报错必须指出 dependsOn, 便于作者照着修: %v", err)
	}
}

func TestValidateAcceptsLinearChain(t *testing.T) {
	wf := &WorkflowDef{
		Name: "linear",
		Mode: "pipeline",
		Stages: []StageDef{
			stageWithPrompt("a"),
			stageWithPrompt("b", "a"),
			stageWithPrompt("c", "b"),
		},
	}
	if _, err := wf.ValidateAll(nil); err != nil {
		t.Fatalf("线性链是合法 DAG: %v", err)
	}
}

func TestValidateAcceptsExplicitParallelRoots(t *testing.T) {
	// 从首轮就并行是允许的, 但必须显式写 parallel: true —— 意图可读。
	wf := &WorkflowDef{
		Name: "parallel-start",
		Mode: "pipeline",
		Stages: []StageDef{
			{Name: "a", Agent: "inline-agent", Prompt: "做 a", Parallel: true},
			{Name: "b", Agent: "inline-agent", Prompt: "做 b", Parallel: true},
			stageWithPrompt("c", "a", "b"),
		},
	}
	if _, err := wf.ValidateAll(nil); err != nil {
		t.Fatalf("显式 parallel 根阶段不应被拒绝: %v", err)
	}
}

func TestValidateAcceptsSameDependencyFanOut(t *testing.T) {
	// 同依赖集 = 显式扇出, 由 filterParallel 的分组分支正确并行。
	wf := &WorkflowDef{
		Name: "fan-out",
		Mode: "pipeline",
		Stages: []StageDef{
			stageWithPrompt("a"),
			stageWithPrompt("b", "a"),
			stageWithPrompt("c", "a"),
			stageWithPrompt("d", "b", "c"),
		},
	}
	if _, err := wf.ValidateAll(nil); err != nil {
		t.Fatalf("同依赖集扇出不应被拒绝: %v", err)
	}
}

func TestValidateImplicitRootRuleOnlyForPipelineExecutors(t *testing.T) {
	// graph / orchestrated 有自己的执行器, 不经过 filterParallel 兜底。
	for _, mode := range []string{"graph", "orchestrated"} {
		wf := &WorkflowDef{
			Name:   "multi-root-" + mode,
			Mode:   mode,
			Stages: []StageDef{stageWithPrompt("a"), stageWithPrompt("b")},
		}
		if _, err := wf.ValidateAll(nil); err != nil {
			t.Fatalf("mode %s 不应被 pipeline 的隐式根规则拒绝: %v", mode, err)
		}
	}
}

// TestLoadRejectsMultipleImplicitRoots 走真实装载入口: 拒绝必须表现为该文件
// 装载失败 + 带文件名的明细, 而不是静默注册成功。
func TestLoadRejectsMultipleImplicitRoots(t *testing.T) {
	dir := t.TempDir()
	body := `{
  "name": "bad-loaded",
  "mode": "pipeline",
  "stages": [
    {"name": "a", "agent": "inline-agent", "prompt": "做 a"},
    {"name": "b", "agent": "inline-agent", "prompt": "做 b"}
  ]
}`
	if err := os.WriteFile(filepath.Join(dir, "bad-loaded.json"), []byte(body), 0o644); err != nil {
		t.Fatalf("写测试工作流: %v", err)
	}
	rep := LoadWorkflowsFromDirReport(dir, nil)
	if rep.Loaded != 0 || rep.Failed != 1 {
		t.Fatalf("装载结果 = loaded %d / failed %d, 期望 0/1: %+v", rep.Loaded, rep.Failed, rep)
	}
	if len(rep.Details) != 1 || !strings.Contains(rep.Details[0], "bad-loaded.json") {
		t.Fatalf("失败明细必须带文件名: %+v", rep.Details)
	}
}

// TestExecutePipelineHonorsDeclaredChain 是端到端反证: 修好 dependsOn 之后,
// 下游阶段必须能拿到上游产出, 而不是空 {prev_result}。
func TestExecutePipelineHonorsDeclaredChain(t *testing.T) {
	var seen []string
	factory := func(ctx context.Context, role, systemPrompt string) (AgentRunner, error) {
		return runnerFunc(func(ctx context.Context, prompt string) (string, error) {
			seen = append(seen, prompt)
			return strings.Repeat("上游产出与可复核证据。", 8), nil
		}), nil
	}
	we := &WorkflowExecutor{factory: factory, notify: func(_, _ string) {}}
	team := &ProductionTeam{Name: "t", dataDir: t.TempDir(), Agents: map[string]*BGAgent{
		"inline-agent": {Name: "inline-agent", Role: "inline-agent"},
	}}
	wf := &WorkflowDef{
		Name: "chain",
		Mode: "pipeline",
		Stages: []StageDef{
			stageWithPrompt("a"),
			{Name: "b", Agent: "inline-agent", Prompt: "上游=[{prev_result}]", DependsOn: []string{"a"}},
		},
	}
	if _, err := we.executePipeline(context.Background(), wf, "目标X", team); err != nil {
		t.Fatalf("executePipeline: %v", err)
	}
	if len(seen) != 2 {
		t.Fatalf("执行阶段数 = %d, 期望 2", len(seen))
	}
	if !strings.Contains(seen[1], "上游产出") {
		t.Fatalf("下游阶段没拿到上游产出, {prev_result} 仍为空: %q", seen[1])
	}
}
