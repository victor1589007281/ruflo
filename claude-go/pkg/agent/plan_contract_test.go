package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/graph"
)

func testPlanContract() *PlanExecutionContract {
	return &PlanExecutionContract{
		Version:      1,
		PlanID:       "plan-1",
		BaselineID:   "base-1",
		BaselineHash: "hash-1",
		Requirements: []PlanContractRequirement{{
			ID: "R1", Title: "功能", Priority: "P0", Acceptance: []string{"满足场景"},
		}},
		TestScenarios: []PlanContractScenario{
			{
				ID: "TS1", RequirementIDs: []string{"R1"}, AcceptanceRefs: []string{"R1:1"},
				Title: "正向", Priority: "P0", Risk: "high", Level: "integration",
				Expected: "通过", Command: "go test ./...", TestPath: "x_test.go",
				Automated: true,
			},
			{
				ID: "TS2", RequirementIDs: []string{"R1"}, AcceptanceRefs: []string{"R1:1"},
				Title: "负向", Priority: "P0", Risk: "high", Level: "integration",
				Expected: "拒绝", Command: "true", TestPath: "x_test.go",
				Automated: true, Negative: true,
			},
		},
		ImplementationScope: PlanContractScope{
			AllowedPaths:   []string{"pkg/allowed/**", "docs/plan.md"},
			ForbiddenPaths: []string{"pkg/allowed/secrets/**"},
		},
	}
}

func TestPlanContractScopeViolations(t *testing.T) {
	c := testPlanContract()
	if vs := c.ScopeViolations([]string{"pkg/allowed/a/b.go", "docs/plan.md"}); len(vs) != 0 {
		t.Fatalf("合法改动不应越界: %+v", vs)
	}
	if vs := c.ScopeViolations([]string{"pkg/other/x.go"}); len(vs) != 1 || !strings.Contains(vs[0].Reason, "allowed_paths") {
		t.Fatalf("应检测未授权路径: %+v", vs)
	}
	if vs := c.ScopeViolations([]string{"pkg/allowed/secrets/key.txt"}); len(vs) == 0 {
		t.Fatalf("应检测 forbidden_paths")
	}
	if vs := c.ScopeViolations([]string{"../escape.go"}); len(vs) != 1 {
		t.Fatalf("应拒绝越出仓库路径: %+v", vs)
	}
}

func TestValidateVerifyAgainstContract(t *testing.T) {
	c := testPlanContract()
	good := `{"verdict":"PASS","pass":true,"summary":"ok","scenario_results":[{"id":"TS1","status":"PASS","evidence":"test"},{"id":"TS2","status":"PASS","evidence":"test"}],"missing_scenarios":[],"scope_violations":[],"findings":[]}`
	if err := validateVerifyAgainstContract(good, c); err != nil {
		t.Fatalf("完整 PASS 应通过: %v", err)
	}
	cases := map[string]string{
		"缺场景":        `{"verdict":"PASS","pass":true,"scenario_results":[{"id":"TS1","status":"PASS"}]}`,
		"UNVERIFIED": `{"verdict":"PASS","pass":true,"scenario_results":[{"id":"TS1","status":"PASS"},{"id":"TS2","status":"UNVERIFIED"}]}`,
		"FAIL 结论":    `{"verdict":"FAIL","pass":false,"scenario_results":[{"id":"TS1","status":"PASS"},{"id":"TS2","status":"PASS"}]}`,
		"越界":         `{"verdict":"PASS","pass":true,"scope_violations":[{"path":"x"}],"scenario_results":[{"id":"TS1","status":"PASS"},{"id":"TS2","status":"PASS"}]}`,
		"高危":         `{"verdict":"PASS","pass":true,"findings":[{"severity":"high","title":"bug"}],"scenario_results":[{"id":"TS1","status":"PASS"},{"id":"TS2","status":"PASS"}]}`,
		"缺 JSON":     `PASS`,
	}
	for name, out := range cases {
		if err := validateVerifyAgainstContract(out, c); err == nil {
			t.Errorf("%s 应被拒绝", name)
		}
	}
	if err := validateVerifyAgainstContract("PASS", nil); err != nil {
		t.Fatalf("无契约旧路径应兼容文本 verdict: %v", err)
	}
	if err := validateVerifyAgainstContract("FAIL", nil); err == nil {
		t.Fatal("无契约 FAIL 应拒绝")
	}
}

func TestReviewOutputFailed(t *testing.T) {
	if err := reviewOutputFailed(`{"verdict":"PASS","pass":true}`); err != nil {
		t.Fatalf("PASS 不应失败: %v", err)
	}
	if err := reviewOutputFailed(`{"verdict":"FAIL","pass":false,"summary":"缺测试"}`); err == nil {
		t.Fatal("FAIL 应拒绝")
	}
	if err := reviewOutputFailed(`{"verdict":"PASS","pass":true,"findings":[{"severity":"high","title":"x"}]}`); err == nil {
		t.Fatal("high finding 应拒绝")
	}
}

func TestRunPlanTestGateRequiresExistingTestAndPassingCommand(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x_test.go"), []byte("package x"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := testPlanContract()
	c.TestScenarios[0].Command = "exit 0"
	c.TestScenarios[1].Command = "exit 0"
	rep := runPlanTestGate(context.Background(), dir, c)
	if !rep.OK || rep.Total != 2 || rep.Passed != 2 {
		t.Fatalf("应全部通过: %+v", rep)
	}
	c.TestScenarios[1].Command = "exit 3"
	rep = runPlanTestGate(context.Background(), dir, c)
	if rep.OK || rep.Passed != 1 {
		t.Fatalf("非零退出应失败: %+v", rep)
	}
	c.TestScenarios[1].Command = "exit 0"
	c.TestScenarios[0].TestPath = "missing_test.go"
	rep = runPlanTestGate(context.Background(), dir, c)
	if rep.OK || !strings.Contains(strings.Join(rep.Errors, ";"), "test_path 不存在") {
		t.Fatalf("缺少测试文件应失败: %+v", rep)
	}
}

func TestAppendPlanContextInjectsRealDiff(t *testing.T) {
	dir := t.TempDir()
	if out, err, stderr := runGit(context.Background(), dir, "init"); err != nil {
		t.Fatalf("git init: %v %s %s", err, out, stderr)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err, stderr := runGit(context.Background(), dir, "add", "a.txt"); err != nil {
		t.Fatalf("git add: %v %s", err, stderr)
	}
	if _, err, stderr := runGit(context.Background(), dir, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-m", "init"); err != nil {
		t.Fatalf("git commit: %v %s", err, stderr)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := testPlanContract()
	raw, _ := json.Marshal(c)
	contractPath := filepath.Join(dir, "contract.json")
	if err := os.WriteFile(contractPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	in := graph.NodeInput{Params: map[string]string{
		"plan_id": "plan-1", "plan_contract_path": contractPath,
		"plan_baseline_id": "base-1", "plan_hash": "hash-1", "worktree": dir,
	}}
	ctx := appendPlanContextForNode(in, "review")
	if !strings.Contains(ctx, "hello changed") {
		t.Fatalf("应注入真实 diff，实际:\n%s", ctx)
	}
	if !strings.Contains(ctx, "实现范围") || !strings.Contains(ctx, "TS1") {
		t.Fatalf("应注入契约摘要与场景")
	}
}
