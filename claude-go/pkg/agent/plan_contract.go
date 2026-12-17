package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/graph"
)

// PlanExecutionContract 是 webapp 规划阶段落盘、开发流冻结后交给 claude-go 的
// 方案执行契约。字段与 webapp 的 planningContract.ts 保持同构；未知字段忽略。
type PlanExecutionContract struct {
	Version             int                       `json:"version"`
	PlanID              string                    `json:"plan_id"`
	PlanTitle           string                    `json:"plan_title"`
	PlanRound           int                       `json:"plan_round"`
	RepoPath            string                    `json:"repo_path"`
	Branch              string                    `json:"branch"`
	BaselineID          string                    `json:"baseline_id"`
	BaselineHash        string                    `json:"baseline_hash"`
	FrozenAt            int64                     `json:"frozen_at"`
	Requirements        []PlanContractRequirement `json:"requirements"`
	IntegrationTests    PlanContractIntegration   `json:"integration_tests"`
	TestScenarios       []PlanContractScenario    `json:"test_scenarios"`
	Contracts           []PlanContractInterface   `json:"contracts"`
	ImplementationScope PlanContractScope         `json:"implementation_scope"`
	Risks               []PlanContractRisk        `json:"risks"`
	Rules               PlanContractRules         `json:"rules"`
}

type PlanContractRequirement struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Priority     string   `json:"priority"`
	Description  string   `json:"description"`
	Acceptance   []string `json:"acceptance"`
	MilestoneIDs []string `json:"milestone_ids"`
}

type PlanContractScenario struct {
	ID             string   `json:"id"`
	RequirementIDs []string `json:"requirement_ids"`
	AcceptanceRefs []string `json:"acceptance_refs"`
	Title          string   `json:"title"`
	Priority       string   `json:"priority"`
	Risk           string   `json:"risk"`
	Level          string   `json:"level"`
	Preconditions  []string `json:"preconditions"`
	Steps          []string `json:"steps"`
	Expected       string   `json:"expected"`
	Command        string   `json:"command"`
	TestPath       string   `json:"test_path"`
	Automated      bool     `json:"automated"`
	Negative       bool     `json:"negative"`
	ContractID     string   `json:"contract_id"`
	ManualReason   string   `json:"manual_reason"`
}

type PlanContractInterface struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Path        string `json:"path"`
	Definition  string `json:"definition"`
	Description string `json:"description"`
}

type PlanContractScope struct {
	AllowedPaths   []string `json:"allowed_paths"`
	ForbiddenPaths []string `json:"forbidden_paths"`
	Modules        []string `json:"modules"`
	Notes          string   `json:"notes"`
}

type PlanContractIntegration struct {
	Environment struct {
		Name         string   `json:"name"`
		Topology     string   `json:"topology"`
		Dependencies []string `json:"dependencies"`
		Fixtures     []string `json:"fixtures"`
		Cleanup      string   `json:"cleanup"`
		Notes        string   `json:"notes"`
	} `json:"environment"`
	EntryCriteria []string `json:"entry_criteria"`
	ExitCriteria  []string `json:"exit_criteria"`
	Gaps          []string `json:"gaps"`
}

type PlanContractRisk struct {
	Risk           string   `json:"risk"`
	Impact         string   `json:"impact"`
	Likelihood     string   `json:"likelihood"`
	Mitigation     string   `json:"mitigation"`
	RequirementIDs []string `json:"requirement_ids"`
}

type PlanContractRules struct {
	RequiredScenarioIDs []string              `json:"required_scenario_ids"`
	RequiredCommands    []PlanContractCommand `json:"required_commands"`
	AllowedPaths        []string              `json:"allowed_paths"`
	ForbiddenPaths      []string              `json:"forbidden_paths"`
	ExitCriteria        []string              `json:"exit_criteria"`
	MinPassScenarios    int                   `json:"min_pass_scenarios"`
}

type PlanContractCommand struct {
	ScenarioID string `json:"scenario_id"`
	Command    string `json:"command"`
	TestPath   string `json:"test_path"`
	Level      string `json:"level"`
	Negative   bool   `json:"negative"`
	Priority   string `json:"priority"`
	Risk       string `json:"risk"`
}

type PlanScopeViolation struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

func (c *PlanExecutionContract) EffectiveRequiredScenarioIDs() []string {
	if c == nil {
		return nil
	}
	if len(c.Rules.RequiredScenarioIDs) > 0 {
		return c.Rules.RequiredScenarioIDs
	}
	out := make([]string, 0, len(c.TestScenarios))
	for _, s := range c.TestScenarios {
		if strings.TrimSpace(s.ID) != "" {
			out = append(out, s.ID)
		}
	}
	return out
}

func (c *PlanExecutionContract) AutomatedScenarios() []PlanContractScenario {
	if c == nil {
		return nil
	}
	out := make([]PlanContractScenario, 0, len(c.TestScenarios))
	for _, s := range c.TestScenarios {
		if s.Automated {
			out = append(out, s)
		}
	}
	return out
}

// loadPlanContractFromInput 读取 objective 头声明的冻结契约。
// 仅在调用方启用了方案契约时返回错误；旧的无 plan_id 运行保持兼容。
func loadPlanContractFromInput(in graph.NodeInput) (*PlanExecutionContract, error) {
	pathRaw := strings.TrimSpace(firstParam(in, "plan_contract_path", "contract_path"))
	b64 := strings.TrimSpace(firstParam(in, "plan_contract_b64"))
	planID := strings.TrimSpace(firstParam(in, "plan_id"))
	if pathRaw == "" && b64 == "" {
		if planID != "" {
			return nil, fmt.Errorf("plan_contract_required: 方案开发流缺少 plan_contract_path（plan_id=%s）；请从规划页冻结基线后重新发起", planID)
		}
		return nil, nil
	}
	var raw []byte
	var err error
	if pathRaw != "" {
		raw, err = os.ReadFile(pathRaw)
		if err != nil {
			return nil, fmt.Errorf("plan_contract_unreadable: 读取方案契约 %s 失败: %w", pathRaw, err)
		}
	} else {
		raw, err = base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return nil, fmt.Errorf("plan_contract_b64_invalid: 契约 base64 解码失败: %w", err)
		}
	}
	var c PlanExecutionContract
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("plan_contract_invalid: 契约 JSON 解析失败: %w", err)
	}
	if c.Version <= 0 || strings.TrimSpace(c.PlanID) == "" {
		return nil, fmt.Errorf("plan_contract_invalid: 契约缺少 version/plan_id")
	}
	if c.ImplementationScope.AllowedPaths == nil {
		c.ImplementationScope.AllowedPaths = []string{}
	}
	if expectedHash := strings.TrimSpace(firstParam(in, "plan_hash", "baseline_hash")); expectedHash != "" && c.BaselineHash != "" && expectedHash != c.BaselineHash {
		return nil, fmt.Errorf("plan_contract_hash_mismatch: 参数 plan_hash=%s 与契约 baseline_hash=%s 不一致", expectedHash, c.BaselineHash)
	}
	if expectedID := strings.TrimSpace(firstParam(in, "plan_baseline_id", "baseline_id")); expectedID != "" && c.BaselineID != "" && expectedID != c.BaselineID {
		return nil, fmt.Errorf("plan_contract_baseline_mismatch: 参数 plan_baseline_id=%s 与契约 baseline_id=%s 不一致", expectedID, c.BaselineID)
	}
	return &c, nil
}

func scopeMatchPattern(pattern, rel string) bool {
	raw := strings.ReplaceAll(strings.TrimSpace(pattern), "\\", "/")
	if raw == "" {
		return false
	}
	if raw == "." || raw == "*" || raw == "**" || raw == "./" {
		return true
	}
	dirOnly := strings.HasSuffix(raw, "/")
	clean := strings.TrimPrefix(path.Clean(raw), "./")
	rel = strings.TrimPrefix(path.Clean(strings.ReplaceAll(rel, "\\", "/")), "./")
	if !strings.ContainsAny(clean, "*?[") {
		if dirOnly {
			return rel == clean || strings.HasPrefix(rel, clean+"/")
		}
		return rel == clean || strings.HasPrefix(rel, clean+"/")
	}
	// 简化 glob：** 跨目录，* 不跨目录，? 单字符。
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(clean); i++ {
		ch := clean[i]
		switch ch {
		case '*':
			if i+1 < len(clean) && clean[i+1] == '*' {
				b.WriteString(".*")
				i++
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(ch)))
		}
	}
	if dirOnly {
		b.WriteString("(/.*)?$")
	} else {
		b.WriteString("$")
	}
	re, err := regexp.Compile(b.String())
	if err != nil {
		return false
	}
	return re.MatchString(rel)
}

func normalizeRelForScope(p string) (string, bool) {
	s := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if s == "" {
		return "", false
	}
	s = strings.TrimPrefix(s, "./")
	if strings.HasPrefix(s, "/") || strings.Contains(s, "\x00") {
		return "", false
	}
	clean := path.Clean(s)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return clean, true
}

func (c *PlanExecutionContract) ScopeViolations(changed []string) []PlanScopeViolation {
	if c == nil {
		return nil
	}
	allowed := c.ImplementationScope.AllowedPaths
	if len(allowed) == 0 {
		allowed = c.Rules.AllowedPaths
	}
	forbidden := c.ImplementationScope.ForbiddenPaths
	if len(forbidden) == 0 {
		forbidden = c.Rules.ForbiddenPaths
	}
	var out []PlanScopeViolation
	for _, raw := range changed {
		rel, ok := normalizeRelForScope(raw)
		if !ok {
			out = append(out, PlanScopeViolation{Path: raw, Reason: "路径非法或越出仓库根目录"})
			continue
		}
		for _, f := range forbidden {
			if scopeMatchPattern(f, rel) {
				out = append(out, PlanScopeViolation{Path: rel, Reason: "命中 implementation_scope.forbidden_paths: " + f})
				break
			}
		}
		if len(allowed) > 0 {
			matched := false
			for _, a := range allowed {
				if scopeMatchPattern(a, rel) {
					matched = true
					break
				}
			}
			if !matched {
				out = append(out, PlanScopeViolation{Path: rel, Reason: "不在 implementation_scope.allowed_paths 允许范围内"})
			}
		}
	}
	return out
}

func (c *PlanExecutionContract) PromptSummary() string {
	if c == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "方案契约（权威，冻结基线 id=%s hash=%s，plan_id=%s，第 %d 轮）：\n", c.BaselineID, c.BaselineHash, c.PlanID, c.PlanRound)
	b.WriteString("需求与验收：\n")
	for _, r := range c.Requirements {
		fmt.Fprintf(&b, "- %s [%s] %s；验收：", r.ID, r.Priority, r.Title)
		for i, a := range r.Acceptance {
			if i > 0 {
				b.WriteString("；")
			}
			fmt.Fprintf(&b, "%s:%d %s", r.ID, i+1, a)
		}
		if desc := strings.TrimSpace(r.Description); desc != "" {
			fmt.Fprintf(&b, "；描述：%s", clipContractText(desc, 400))
		}
		b.WriteString("\n")
	}
	if env := c.IntegrationTests.Environment; env.Name != "" || env.Topology != "" {
		fmt.Fprintf(&b, "集成测试环境：%s · %s；依赖=%s；数据=%s；清理=%s\n",
			env.Name, clipContractText(env.Topology, 500),
			strings.Join(env.Dependencies, "、"), strings.Join(env.Fixtures, "；"), clipContractText(env.Cleanup, 300))
	}
	if len(c.IntegrationTests.EntryCriteria) > 0 {
		fmt.Fprintf(&b, "入口条件：%s\n", strings.Join(c.IntegrationTests.EntryCriteria, "；"))
	}
	if len(c.IntegrationTests.ExitCriteria) > 0 {
		fmt.Fprintf(&b, "退出条件：%s\n", strings.Join(c.IntegrationTests.ExitCriteria, "；"))
	}
	if len(c.IntegrationTests.Gaps) > 0 {
		fmt.Fprintf(&b, "已知缺口：%s\n", strings.Join(c.IntegrationTests.Gaps, "；"))
	}
	b.WriteString("测试场景（必须逐项落地并给出结果；automated 场景会由提交门禁真实执行 command）：\n")
	for _, s := range c.TestScenarios {
		mode := "manual"
		if s.Automated {
			mode = "automated"
		}
		neg := ""
		if s.Negative {
			neg = "/negative"
		}
		fmt.Fprintf(&b, "- %s [%s/%s/%s/%s%s] %s；需求=%s；验收=%s",
			s.ID, s.Priority, s.Risk, s.Level, mode, neg, s.Title,
			strings.Join(s.RequirementIDs, ","), strings.Join(s.AcceptanceRefs, ","))
		if s.ContractID != "" {
			fmt.Fprintf(&b, "；契约=%s", s.ContractID)
		}
		if s.Command != "" {
			fmt.Fprintf(&b, "；command=`%s`", clipContractText(s.Command, 300))
		}
		if s.TestPath != "" {
			fmt.Fprintf(&b, "；test_path=`%s`", s.TestPath)
		}
		if s.Expected != "" {
			fmt.Fprintf(&b, "；预期=%s", clipContractText(s.Expected, 400))
		}
		if len(s.Steps) > 0 {
			fmt.Fprintf(&b, "；步骤=%s", clipContractText(strings.Join(s.Steps, " -> "), 500))
		}
		if !s.Automated && s.ManualReason != "" {
			fmt.Fprintf(&b, "；人工理由=%s", clipContractText(s.ManualReason, 200))
		}
		b.WriteString("\n")
	}
	if len(c.Contracts) > 0 {
		b.WriteString("接口/数据契约：\n")
		for _, ct := range c.Contracts {
			fmt.Fprintf(&b, "- %s %s [%s] path=%s；定义=%s；说明=%s\n",
				ct.ID, ct.Name, ct.Kind, ct.Path, clipContractText(ct.Definition, 800), clipContractText(ct.Description, 300))
		}
	}
	scope := c.ImplementationScope
	b.WriteString("实现范围（必须遵守）：\n")
	fmt.Fprintf(&b, "- allowed_paths: %s\n", strings.Join(scope.AllowedPaths, ", "))
	if len(scope.ForbiddenPaths) > 0 {
		fmt.Fprintf(&b, "- forbidden_paths: %s\n", strings.Join(scope.ForbiddenPaths, ", "))
	}
	if len(scope.Modules) > 0 {
		fmt.Fprintf(&b, "- modules: %s\n", strings.Join(scope.Modules, ", "))
	}
	if scope.Notes != "" {
		fmt.Fprintf(&b, "- notes: %s\n", clipContractText(scope.Notes, 500))
	}
	return b.String()
}

func clipContractText(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

type PlanGitDiff struct {
	Root        string
	Changed     []string
	Status      string
	Diff        string
	Violations  []PlanScopeViolation
	Unavailable string
}

func collectPlanGitDiff(ctx context.Context, worktree string, contract *PlanExecutionContract, diffLimit int) PlanGitDiff {
	out := PlanGitDiff{}
	if diffLimit <= 0 {
		diffLimit = 24000
	}
	worktree = strings.TrimSpace(worktree)
	if worktree == "" {
		out.Unavailable = "未提供 worktree/repo_path，无法生成 git diff"
		return out
	}
	if abs, err := filepath.Abs(worktree); err == nil {
		worktree = abs
	}
	rootOut, err, stderr := runGit(ctx, worktree, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSpace(rootOut) == "" {
		out.Unavailable = fmt.Sprintf("无法解析 git 仓库 %s: %v %s", worktree, err, clipContractText(stderr, 300))
		return out
	}
	root := strings.TrimSpace(rootOut)
	out.Root = root
	statusOut, statusErr, _ := runGit(ctx, root, "-c", "core.quotePath=false", "status", "--porcelain", "--untracked-files=all")
	if statusErr == nil {
		out.Status = statusOut
		out.Changed = parseCommitStatusPaths(statusOut)
	}
	var diffParts []string
	addDiff := func(args ...string) {
		d, derr, _ := runGit(ctx, root, append([]string{"-c", "core.quotePath=false"}, args...)...)
		if derr == nil && strings.TrimSpace(d) != "" {
			diffParts = append(diffParts, strings.TrimSpace(d))
		}
	}
	addDiff("diff", "--no-color", "--unified=3", "HEAD", "--")
	addDiff("diff", "--no-color", "--unified=3", "--cached", "--")
	if len(diffParts) == 0 {
		addDiff("diff", "--no-color", "--unified=3", "--")
	}
	// 未跟踪文件内容也纳入真实改动证据。
	for _, f := range out.Changed {
		if _, ok := normalizeRelForScope(f); !ok {
			continue
		}
		abs := filepath.Join(root, filepath.FromSlash(f))
		st, statErr := os.Stat(abs)
		if statErr != nil || st.IsDir() {
			continue
		}
		if b, rerr := os.ReadFile(abs); rerr == nil {
			diffParts = append(diffParts, fmt.Sprintf("--- untracked/%s\n%s", f, string(b)))
		}
	}
	diff := strings.Join(diffParts, "\n\n")
	if len(diff) > diffLimit {
		diff = diff[:diffLimit] + "\n…（diff 已截断，完整内容请读取工作树文件）"
	}
	out.Diff = diff
	if contract != nil {
		out.Violations = contract.ScopeViolations(out.Changed)
	}
	return out
}

func planWorktreeFromInput(in graph.NodeInput) string {
	for _, k := range []string{"worktree", "repo_path", "repoPath", "worktree_path"} {
		if v := strings.TrimSpace(firstParam(in, k)); v != "" {
			return v
		}
	}
	return ""
}

func formatScopeViolations(vs []PlanScopeViolation) string {
	if len(vs) == 0 {
		return "无范围越界"
	}
	var parts []string
	for _, v := range vs {
		parts = append(parts, fmt.Sprintf("%s（%s）", v.Path, v.Reason))
	}
	return strings.Join(parts, "；")
}

// appendPlanContextForNode 给 review/verify/develop 会话或普通节点注入契约与真实 diff。
func appendPlanContextForNode(in graph.NodeInput, nodeID string) string {
	contract, err := loadPlanContractFromInput(in)
	if err != nil {
		return "\n\n## 方案契约加载失败\n" + err.Error()
	}
	if contract == nil {
		return ""
	}
	var b strings.Builder
	if nodeID == "develop" || nodeID == "rework" || nodeID == "plan" {
		b.WriteString("\n\n## 方案执行契约（权威）\n")
		b.WriteString(contract.PromptSummary())
		b.WriteString("\n必须按契约实现，保持 allowed_paths 范围；自动化场景测试必须真实存在并可运行，不得删除/跳过/弱化测试。\n")
		return b.String()
	}
	b.WriteString("\n\n## 方案执行契约（权威）\n")
	b.WriteString(contract.PromptSummary())
	worktree := planWorktreeFromInput(in)
	diff := collectPlanGitDiff(context.Background(), worktree, contract, 24000)
	b.WriteString("\n## 工作区真实改动（git diff/status）\n")
	if diff.Unavailable != "" {
		b.WriteString("（" + diff.Unavailable + "）\n")
	} else {
		fmt.Fprintf(&b, "changed_files=%s\n", strings.Join(diff.Changed, ", "))
		if len(diff.Changed) == 0 {
			b.WriteString("（git status 无改动；若声称已开发请判 FAIL）\n")
		}
		b.WriteString("```diff\n")
		b.WriteString(diff.Diff)
		b.WriteString("\n```\n")
	}
	b.WriteString("## 确定性范围检查（claude-go 计算）\n")
	b.WriteString(formatScopeViolations(diff.Violations) + "\n")
	if nodeID == "review" {
		b.WriteString("\n要求：只基于真实 diff 与契约独立审核，不得复述开发自述。输出严格 JSON：{\"verdict\":\"PASS|FAIL\",\"pass\":true|false,\"score\":0-100,\"summary\":\"...\",\"scope_violations\":[{\"path\":\"...\",\"reason\":\"...\"}],\"findings\":[{\"severity\":\"high|medium|low\",\"requirement_id\":\"R1\",\"file\":\"...\",\"title\":\"...\",\"evidence\":\"...\",\"suggestion\":\"...\"}]}。存在未覆盖需求/测试缺失/越界/高危问题必须 pass=false。\n")
	}
	if nodeID == "verify" {
		b.WriteString("\n要求：按契约 test_scenarios 逐场景核对并输出严格 JSON（verdict/pass/summary/scenario_results/missing_scenarios/scope_violations/test_evidence/findings）。每个场景 status 只能是 PASS/FAIL/UNVERIFIED；无法从 diff/代码/测试断言确认必须写 UNVERIFIED，不得猜测。真实测试命令由提交门禁执行。\n")
	}
	return b.String()
}

// 提交门禁：validateStructuredVerifyAgainstContract 解析 verify 的 JSON 结论并逐场景校验。
type verifyScenarioResult struct {
	ID       string `json:"id"`
	Scenario string `json:"scenario_id"`
	Status   string `json:"status"`
	Verdict  string `json:"verdict"`
	Evidence string `json:"evidence"`
	Command  string `json:"command"`
	ExitCode *int   `json:"exit_code"`
}

type verifyFindings struct {
	Severity string `json:"severity"`
	Title    string `json:"title"`
	Evidence string `json:"evidence"`
}

type verifyGateResult struct {
	Verdict          string                 `json:"verdict"`
	Pass             *bool                  `json:"pass"`
	Summary          string                 `json:"summary"`
	ScenarioResults  []verifyScenarioResult `json:"scenario_results"`
	MissingScenarios []string               `json:"missing_scenarios"`
	ScopeViolations  []any                  `json:"scope_violations"`
	TestEvidence     []any                  `json:"test_evidence"`
	Findings         []verifyFindings       `json:"findings"`
}

func parseVerifyGateResult(out string) (*verifyGateResult, bool) {
	candidates := extractJSONObjectCandidates(out)
	for i := len(candidates) - 1; i >= 0; i-- {
		raw := candidates[i]
		var probe map[string]json.RawMessage
		if err := json.Unmarshal([]byte(raw), &probe); err != nil {
			continue
		}
		_, hasVerdict := probe["verdict"]
		_, hasPass := probe["pass"]
		_, hasScenarios := probe["scenario_results"]
		_, hasMissing := probe["missing_scenarios"]
		if !hasVerdict && !hasPass && !hasScenarios && !hasMissing {
			continue
		}
		var r verifyGateResult
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			continue
		}
		return &r, true
	}
	return nil, false
}

// validateVerifyAgainstContract 校验 verify 产出。契约存在时要求严格 JSON 逐场景 PASS；
// 无契约的旧运行回落到 PASS/FAIL 文本判定。
func validateVerifyAgainstContract(out string, contract *PlanExecutionContract) error {
	if contract == nil {
		switch commitVerifyOutputVerdict(out) {
		case "":
			return fmt.Errorf("commit_verify_verdict_missing: verify 产出必须包含明确的 PASS 或 FAIL 判定词")
		case "FAIL":
			return fmt.Errorf("commit_verify_failed: verify 阶段结论为 FAIL，拒绝提交")
		}
		return nil
	}
	res, ok := parseVerifyGateResult(out)
	if !ok {
		return fmt.Errorf("commit_verify_structured_missing: 已绑定方案契约时必须输出严格 JSON 核对结果（含 verdict/pass/scenario_results），禁止仅返回 PASS/FAIL 文本")
	}
	passed := res.Verdict != "" && strings.EqualFold(strings.TrimSpace(res.Verdict), "PASS")
	if res.Pass != nil {
		passed = passed && *res.Pass
	}
	if res.Pass == nil && res.Verdict == "" {
		return fmt.Errorf("commit_verify_verdict_missing: verify JSON 缺少 verdict/pass")
	}
	if !passed {
		msg := strings.TrimSpace(res.Summary)
		if msg == "" {
			msg = "verdict/pass 为 FAIL"
		}
		return fmt.Errorf("commit_verify_failed: verify 结论未通过：%s", clipContractText(msg, 600))
	}
	if len(res.MissingScenarios) > 0 {
		return fmt.Errorf("commit_verify_missing_scenarios: verify 缺少场景 %s", strings.Join(res.MissingScenarios, ", "))
	}
	if len(res.ScopeViolations) > 0 {
		b, _ := json.Marshal(res.ScopeViolations)
		return fmt.Errorf("commit_verify_scope_violation: verify 报告范围越界 %s", clipContractText(string(b), 800))
	}
	for _, f := range res.Findings {
		if strings.EqualFold(strings.TrimSpace(f.Severity), "high") {
			return fmt.Errorf("commit_verify_high_finding: verify 存在高危问题：%s（%s）", f.Title, clipContractText(f.Evidence, 300))
		}
	}
	required := contract.EffectiveRequiredScenarioIDs()
	statusByID := map[string]string{}
	for _, sr := range res.ScenarioResults {
		id := strings.TrimSpace(sr.ID)
		if id == "" {
			id = strings.TrimSpace(sr.Scenario)
		}
		if id == "" {
			continue
		}
		status := strings.ToUpper(strings.TrimSpace(sr.Status))
		if status == "" {
			status = strings.ToUpper(strings.TrimSpace(sr.Verdict))
		}
		statusByID[id] = status
	}
	var failed []string
	for _, id := range required {
		status, ok := statusByID[id]
		if !ok || status == "" {
			failed = append(failed, id+"=MISSING")
			continue
		}
		if status != "PASS" && status != "PASSED" && status != "OK" {
			failed = append(failed, id+"="+status)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("commit_verify_scenarios_failed: 场景未全部 PASS: %s", strings.Join(failed, ", "))
	}
	return nil
}

func reviewOutputFailed(out string) error {
	out = strings.TrimSpace(out)
	if out == "" {
		return nil
	}
	candidates := extractJSONObjectCandidates(out)
	for i := len(candidates) - 1; i >= 0; i-- {
		var probe map[string]json.RawMessage
		if err := json.Unmarshal([]byte(candidates[i]), &probe); err != nil {
			continue
		}
		_, hasVerdict := probe["verdict"]
		_, hasPass := probe["pass"]
		if !hasVerdict && !hasPass {
			continue
		}
		var r struct {
			Verdict         string           `json:"verdict"`
			Pass            *bool            `json:"pass"`
			Summary         string           `json:"summary"`
			ScopeViolations []any            `json:"scope_violations"`
			Findings        []verifyFindings `json:"findings"`
		}
		if err := json.Unmarshal([]byte(candidates[i]), &r); err != nil {
			continue
		}
		passed := !strings.EqualFold(strings.TrimSpace(r.Verdict), "FAIL")
		if r.Pass != nil && !*r.Pass {
			passed = false
		}
		if strings.EqualFold(strings.TrimSpace(r.Verdict), "PASS") && r.Pass == nil {
			passed = true
		}
		if !passed {
			return fmt.Errorf("commit_review_failed: 开发审核未通过：%s", clipContractText(strings.TrimSpace(r.Summary), 600))
		}
		if len(r.ScopeViolations) > 0 {
			return fmt.Errorf("commit_review_scope_violation: 开发审核报告范围越界")
		}
		for _, f := range r.Findings {
			if strings.EqualFold(strings.TrimSpace(f.Severity), "high") {
				return fmt.Errorf("commit_review_high_finding: 开发审核存在高危问题：%s（%s）", f.Title, clipContractText(f.Evidence, 300))
			}
		}
		return nil
	}
	return fmt.Errorf("commit_review_structured_missing: review 阶段必须输出含 verdict/pass 的严格 JSON")
}

type PlanTestScenarioResult struct {
	ScenarioID string `json:"scenario_id"`
	Command    string `json:"command"`
	TestPath   string `json:"test_path"`
	Level      string `json:"level"`
	Priority   string `json:"priority"`
	OK         bool   `json:"ok"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
	Output     string `json:"output_excerpt,omitempty"`
	Error      string `json:"error,omitempty"`
}

type PlanTestGateReport struct {
	OK      bool                     `json:"ok"`
	Total   int                      `json:"total"`
	Passed  int                      `json:"passed"`
	Results []PlanTestScenarioResult `json:"results"`
	Errors  []string                 `json:"errors,omitempty"`
}

func planTestTimeout() time.Duration {
	sec := 300
	if raw := strings.TrimSpace(os.Getenv("CLAUDE_GO_PLAN_TEST_TIMEOUT_SEC")); raw != "" {
		var n int
		if _, err := fmt.Sscanf(raw, "%d", &n); err == nil && n > 0 {
			sec = n
		}
	}
	return time.Duration(sec) * time.Second
}

func validateContractTestPath(worktree, testPath string) (string, error) {
	rel, ok := normalizeRelForScope(testPath)
	if !ok {
		return "", fmt.Errorf("test_path 非法: %s", testPath)
	}
	root, err := filepath.Abs(worktree)
	if err != nil {
		return "", err
	}
	abs := filepath.Join(root, filepath.FromSlash(rel))
	clean, err := filepath.Abs(abs)
	if err != nil {
		return "", err
	}
	if clean != root && !strings.HasPrefix(clean, root+string(filepath.Separator)) {
		return "", fmt.Errorf("test_path 越出工作树: %s", testPath)
	}
	if _, err := os.Stat(clean); err != nil {
		return "", fmt.Errorf("test_path 不存在: %s", testPath)
	}
	return clean, nil
}

// runPlanTestGate 真实执行契约中的自动化场景命令。测试路径必须先存在，
// 命令非零退出、超时或缺失任何自动化场景命令都 fail-closed。
func runPlanTestGate(ctx context.Context, worktree string, contract *PlanExecutionContract) PlanTestGateReport {
	report := PlanTestGateReport{OK: true}
	if contract == nil {
		return report
	}
	root, err := filepath.Abs(strings.TrimSpace(worktree))
	if err != nil || strings.TrimSpace(worktree) == "" {
		report.OK = false
		report.Errors = append(report.Errors, "未提供 worktree，无法执行规划测试命令")
		return report
	}
	timeout := planTestTimeout()
	for _, sc := range contract.TestScenarios {
		if !sc.Automated {
			continue
		}
		res := PlanTestScenarioResult{
			ScenarioID: sc.ID, Command: sc.Command, TestPath: sc.TestPath,
			Level: sc.Level, Priority: sc.Priority,
		}
		report.Total++
		if strings.TrimSpace(sc.Command) == "" || strings.TrimSpace(sc.TestPath) == "" {
			res.Error = "自动化场景缺少 command 或 test_path"
			report.Results = append(report.Results, res)
			report.OK = false
			report.Errors = append(report.Errors, fmt.Sprintf("%s: %s", sc.ID, res.Error))
			continue
		}
		if _, err := validateContractTestPath(root, sc.TestPath); err != nil {
			res.Error = err.Error()
			report.Results = append(report.Results, res)
			report.OK = false
			report.Errors = append(report.Errors, fmt.Sprintf("%s: %s", sc.ID, res.Error))
			continue
		}
		cmdCtx, cancel := context.WithTimeout(ctx, timeout)
		start := time.Now()
		cmd := exec.CommandContext(cmdCtx, "bash", "-lc", sc.Command)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CI=true")
		out, runErr := cmd.CombinedOutput()
		dur := time.Since(start).Milliseconds()
		cancel()
		res.DurationMS = dur
		res.Output = clipContractText(string(out), 4000)
		if runErr != nil {
			code := 1
			if ee, ok := runErr.(*exec.ExitError); ok {
				code = ee.ExitCode()
			}
			res.ExitCode = code
			res.Error = runErr.Error()
			if cmdCtx.Err() == context.DeadlineExceeded {
				res.Error = fmt.Sprintf("测试命令超时（%s）", timeout)
			}
		} else {
			res.ExitCode = 0
			res.OK = true
			report.Passed++
		}
		report.Results = append(report.Results, res)
		if !res.OK {
			report.OK = false
			report.Errors = append(report.Errors, fmt.Sprintf("%s 测试失败（exit=%d）: %s", sc.ID, res.ExitCode, clipContractText(res.Error, 200)))
		}
	}
	if report.Total == 0 && len(contract.TestScenarios) > 0 {
		report.OK = false
		report.Errors = append(report.Errors, "契约存在测试场景但没有任何可执行的自动化场景")
	}
	return report
}

func planTestGateSummary(r PlanTestGateReport) string {
	if r.Total == 0 {
		return "规划测试门禁：无自动化场景"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "规划测试门禁：%d/%d 通过", r.Passed, r.Total)
	for _, res := range r.Results {
		if res.OK {
			fmt.Fprintf(&b, "\n- %s PASS (%s)", res.ScenarioID, res.Command)
		} else {
			fmt.Fprintf(&b, "\n- %s FAIL exit=%d %s: %s", res.ScenarioID, res.ExitCode, res.Command, clipContractText(res.Error, 200))
		}
	}
	return b.String()
}
