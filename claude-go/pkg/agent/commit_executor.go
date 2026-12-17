package agent

// commit_executor — 把 graph.CommitSpec 落到真实 git 提交。
//
// 提交是外部副作用，必须同时满足：
//   - 前置条件（verify 通过、无未对账 ambiguous_send）；
//   - 路径白名单（git status 中所有改动必须是 Paths 或 commit_paths 的子集）；
//   - 可配置人工审批（内置 dev-flow 默认强制审批，复用共享挂起/答复通道）；
//   - 以 commitKey=runId:nodeID 落盘幂等记录，重试不重复提交；
//   - 每次成功/失败写 node.commit / node.commit_failed 审计事件。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/graph"
	"github.com/anthropic/claude-go/pkg/logging"
)

const (
	commitDefaultMessage = "chore: run {runId}\n\n{verify_output}"
	commitVerifyExcerpt  = 4000
	commitStderrExcerpt  = 1200
	commitStateSubdir    = "claude-go-commits"
)

type commitNodeRunner struct{}

func newCommitNodeRunner() *commitNodeRunner { return &commitNodeRunner{} }

// NewCommitNodeRunner 构造提交节点执行器（供宿主/测试注入 graph.NodeRunner）。
func NewCommitNodeRunner() *commitNodeRunner { return newCommitNodeRunner() }

// commitRecord 是 commitKey 的幂等落盘记录。
type commitRecord struct {
	CommitKey   string   `json:"commit_key"`
	Hash        string   `json:"hash"`
	Branch      string   `json:"branch,omitempty"`
	Worktree    string   `json:"worktree"`
	Repo        string   `json:"repo"`
	FilesDigest string   `json:"files_digest,omitempty"`
	Files       []string `json:"files,omitempty"`
	Approver    string   `json:"approver,omitempty"`
	Requester   string   `json:"requester,omitempty"`
	CreatedAt   string   `json:"created_at,omitempty"`
}

// RunNode 执行提交节点。
func (r *commitNodeRunner) RunNode(ctx context.Context, node graph.NodeSpec, in graph.NodeInput) graph.NodeResult {
	if ctx == nil {
		ctx = context.Background()
	}
	spec := node.Commit
	if spec == nil {
		return commitFailed(in, node, "commit_spec_missing: 节点未声明 CommitSpec", "")
	}

	cleanPaths := cleanCommitPaths(spec.Paths)
	if len(cleanPaths) == 0 {
		var err error
		cleanPaths, err = commitPathsFromParams(in)
		if err != nil {
			return commitFailed(in, node, err.Error(), "")
		}
	}
	if len(cleanPaths) == 0 {
		return commitFailed(in, node, "commit_paths_required: Paths 或 commit_paths 必填；请用逗号/换行分隔的 repo 相对路径显式授权提交范围（内置 dev-flow 不默认放开全仓）", "")
	}

	worktree, err := resolveCommitWorktree(spec, in)
	if err != nil {
		return commitFailed(in, node, err.Error(), "")
	}
	worktree, repoIdentity, err := resolveCommitRepoIdentity(ctx, worktree)
	if err != nil {
		return commitFailed(in, node, err.Error(), "")
	}

	// 方案执行契约：存在 plan_id/契约参数时，契约缺失、哈希不匹配、verify/review
	// 结构化结论不合规、测试未真实存在/执行、范围越界，全部在提交前 fail-closed。
	contract, contractErr := loadPlanContractFromInput(in)
	if contractErr != nil {
		return commitFailed(in, node, "commit_contract_gate_failed: "+contractErr.Error(), "")
	}

	verifyOutput := ""
	if in.PrevOutputs != nil {
		verifyOutput = strings.TrimSpace(in.PrevOutputs["verify"])
	}
	if verifyOutput == "" {
		return commitFailed(in, node, "commit_verify_required: 前置 verify 阶段产出缺失或为空", "")
	}
	if err := validateVerifyAgainstContract(verifyOutput, contract); err != nil {
		return commitFailed(in, node, err.Error(), "")
	}
	reviewOutput := ""
	if in.PrevOutputs != nil {
		reviewOutput = strings.TrimSpace(in.PrevOutputs["review"])
	}
	if contract != nil && reviewOutput == "" {
		return commitFailed(in, node, "commit_review_required: 已绑定方案契约时必须先经过独立 review 阶段且产出非空", "")
	}
	if reviewOutput != "" {
		if err := reviewOutputFailed(reviewOutput); err != nil {
			return commitFailed(in, node, err.Error(), "")
		}
	}

	if reason := commitUnresolvedAmbiguous(in, node); reason != "" {
		return commitFailed(in, node, "commit_ambiguous_send: unresolved_ambiguous_send: "+reason, "")
	}

	runID := strings.TrimSpace(in.RunID)
	if runID == "" {
		runID = firstParam(in, "run_id", "run.id", "graph_run_id")
	}
	commitKey := runID + ":" + node.ID

	// 从幂等记录读取到 git 提交、记录落盘必须属于同一个临界区；否则同 key
	// 的并发重试会同时看到 miss 并生成多个提交。进程内按 key 等待，跨进程用
	// O_EXCL 锁 fail-closed，宁可要求稍后重试也不冒险重复提交。
	releaseCommit, err := acquireCommitExecution(commitKey)
	if err != nil {
		return commitFailed(in, node, err.Error(), "")
	}
	defer releaseCommit()

	// 幂等：只有记录身份与当前规范化 worktree/repo 完全一致才允许复用。
	if rec, ok := loadCommitRecord(commitKey); ok {
		if err := validateCommitRecordIdentity(rec, commitKey, worktree, repoIdentity); err != nil {
			return commitFailed(in, node, err.Error(), "")
		}
		commitAmbiguousResolved(runID, node.ID)
		return r.completeFromRecord(in, node, rec, true)
	}

	// 契约中的自动化测试命令必须真实存在测试文件并在提交工作树内执行成功。
	var testGate PlanTestGateReport
	if contract != nil {
		testGate = runPlanTestGate(ctx, worktree, contract)
		emitSessionEvent(in, "node.commit.test_gate", withNodeID(node.ID, map[string]any{
			"ok":      testGate.OK,
			"total":   testGate.Total,
			"passed":  testGate.Passed,
			"errors":  testGate.Errors,
			"summary": planTestGateSummary(testGate),
		}))
		if !testGate.OK {
			reason := strings.Join(testGate.Errors, "；")
			if reason == "" {
				reason = "规划测试命令门禁未通过"
			}
			return commitFailed(in, node, "commit_test_gate_failed: "+reason, planTestGateSummary(testGate))
		}
	}

	approver := ""
	requireApproval := spec.RequireApproval
	if raw := strings.TrimSpace(firstParam(in, "require_approval", "requireApproval")); raw != "" {
		requireApproval = commitTruthy(raw)
	}
	if requireApproval {
		response := ""
		if in.Revive != nil {
			response = strings.TrimSpace(in.Revive.Response)
		}
		if response == "" {
			reqID := fmt.Sprintf("commit-approval:%s", commitKey)
			prompt := fmt.Sprintf("批准提交? 节点 %s 将在 %s 提交以下路径: %s", node.ID, worktree, strings.Join(cleanPaths, ", "))
			emitSessionEvent(in, "node.commit.approval_requested", withNodeID(node.ID, map[string]any{
				"commit_key": commitKey,
				"prompt":     prompt,
				"worktree":   worktree,
				"paths":      cleanPaths,
				"request_id": reqID,
			}))
			return graph.NodeResult{
				Status: graph.NodeStatusSuspended,
				Err:    "commit_approval_required: " + prompt,
				Pending: &graph.PendingWait{
					Kind:      "decision",
					Prompt:    prompt,
					Round:     1,
					RequestID: reqID,
				},
			}
		}
		if !commitApprovalAccepted(response) {
			return commitFailed(in, node, fmt.Sprintf("commit_rejected: 审批未通过 (%s)", response), "")
		}
		approver = response
	}
	if approver == "" {
		approver = firstParam(in, "approver", "approved_by", "approvedBy")
	}
	requester := firstParam(in, "requester", "requested_by", "requestedBy", "actor")
	if requester == "" {
		requester = "claude-go"
	}

	branchTarget := strings.TrimSpace(spec.Branch)
	if branchTarget == "" {
		branchTarget = strings.TrimSpace(firstParam(in, "branch", "target_branch", "targetBranch"))
	}
	branch, errResult := ensureCommitBranch(ctx, worktree, branchTarget, node, in)
	if errResult != nil {
		return *errResult
	}

	// 路径白名单：先取工作树状态，再判断每个改动/未跟踪文件是否在允许路径内。
	statusOut, statusErr, statusStderr := runGit(ctx, worktree, "-c", "core.quotePath=false", "status", "--porcelain", "--untracked-files=all")
	if statusErr != nil {
		return commitFailed(in, node, fmt.Sprintf("commit_status_failed: %v", statusErr), statusStderr)
	}
	changed := parseCommitStatusPaths(statusOut)
	if len(changed) == 0 {
		return commitFailed(in, node, "commit_nothing_to_commit: 工作树没有可提交改动", "")
	}
	var disallowed []string
	for _, f := range changed {
		if !commitPathAllowed(f, cleanPaths, worktree) {
			disallowed = append(disallowed, f)
		}
	}
	if len(disallowed) > 0 {
		sort.Strings(disallowed)
		reason := fmt.Sprintf("commit_scope_violation: 改动超出 Paths 白名单: %s", strings.Join(disallowed, ", "))
		return commitFailed(in, node, reason, "")
	}
	if contract != nil {
		violations := contract.ScopeViolations(changed)
		emitSessionEvent(in, "node.commit.scope_check", withNodeID(node.ID, map[string]any{
			"ok":               len(violations) == 0,
			"scope_violations": violations,
			"changed_files":    changed,
			"allowed_paths":    contract.ImplementationScope.AllowedPaths,
			"forbidden_paths":  contract.ImplementationScope.ForbiddenPaths,
		}))
		if len(violations) > 0 {
			return commitFailed(in, node, "commit_scope_violation: "+formatScopeViolations(violations), "")
		}
	}

	commitEvidence := verifyOutput
	if contract != nil {
		commitEvidence += "\n\n" + planTestGateSummary(testGate)
	}
	message := renderCommitMessage(spec.MessageTemplate, runID, node.ID, commitEvidence)
	maxAttempts := spec.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 1
	}

	var lastStderr string
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		addArgs := append([]string{"add", "--"}, changed...)
		_, addErr, addStderr := runGit(ctx, worktree, addArgs...)
		if addErr != nil {
			lastErr, lastStderr = addErr, addStderr
			continue
		}
		commitArgs := []string{"-c", "commit.gpgsign=false"}
		if strings.TrimSpace(gitConfigGet(ctx, worktree, "user.name")) == "" {
			commitArgs = append(commitArgs, "-c", "user.name=claude-go")
		}
		if strings.TrimSpace(gitConfigGet(ctx, worktree, "user.email")) == "" {
			commitArgs = append(commitArgs, "-c", "user.email=claude-go@local")
		}
		commitArgs = append(commitArgs, "commit", "-m", message)
		_, commitErr, commitStderr := runGit(ctx, worktree, commitArgs...)
		if commitErr != nil {
			lastErr, lastStderr = commitErr, commitStderr
			continue
		}
		lastErr, lastStderr = nil, ""
		break
	}
	if lastErr != nil {
		stderrSummary := summarizeCommitStderr(lastStderr)
		return commitFailed(in, node, fmt.Sprintf("commit_failed: %v", lastErr), stderrSummary)
	}

	hashOut, hashErr, hashStderr := runGit(ctx, worktree, "rev-parse", "HEAD")
	if hashErr != nil {
		return commitFailed(in, node, fmt.Sprintf("commit_rev_parse_failed: %v", hashErr), hashStderr)
	}
	hash := strings.TrimSpace(hashOut)
	if hash == "" {
		return commitFailed(in, node, "commit_rev_parse_failed: HEAD hash 为空", hashStderr)
	}
	sortedFiles := append([]string(nil), changed...)
	sort.Strings(sortedFiles)
	digest := commitFilesDigest(sortedFiles)

	rec := commitRecord{
		CommitKey:   commitKey,
		Hash:        hash,
		Branch:      branch,
		Worktree:    worktree,
		Repo:        repoIdentity,
		FilesDigest: digest,
		Files:       sortedFiles,
		Approver:    approver,
		Requester:   requester,
		CreatedAt:   time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := saveCommitRecord(rec); err != nil {
		logging.For("agent").Warn("提交成功但幂等记录写入失败", "commit_key", commitKey, "hash", hash, "err", err)
	}
	commitAmbiguousResolved(runID, node.ID)
	emitSessionEvent(in, "node.commit", withNodeID(node.ID, map[string]any{
		"commit_key":   commitKey,
		"branch":       branch,
		"worktree":     worktree,
		"hash":         hash,
		"commit":       hash,
		"files_digest": digest,
		"files":        len(sortedFiles),
		"file_count":   len(sortedFiles),
		"files_list":   sortedFiles,
		"approver":     approver,
		"requester":    requester,
		"reused":       false,
	}))
	return graph.NodeResult{Status: graph.NodeStatusCompleted, Output: hash}
}

func (r *commitNodeRunner) completeFromRecord(in graph.NodeInput, node graph.NodeSpec, rec commitRecord, reused bool) graph.NodeResult {
	emitSessionEvent(in, "node.commit", withNodeID(node.ID, map[string]any{
		"commit_key":   rec.CommitKey,
		"branch":       rec.Branch,
		"worktree":     rec.Worktree,
		"hash":         rec.Hash,
		"commit":       rec.Hash,
		"files_digest": rec.FilesDigest,
		"files":        len(rec.Files),
		"file_count":   len(rec.Files),
		"files_list":   rec.Files,
		"approver":     rec.Approver,
		"requester":    rec.Requester,
		"reused":       reused,
	}))
	return graph.NodeResult{Status: graph.NodeStatusCompleted, Output: rec.Hash}
}

func cleanCommitPaths(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// commitPathsFromParams 解析内置 dev-flow 的显式运行期白名单。只有声明为空时
// 才读取参数，避免运行期参数意外覆盖 TranslateWorkflow/override 的完整 CommitSpec。
func commitPathsFromParams(in graph.NodeInput) ([]string, error) {
	raw := firstParam(in, "commit_paths", "commitPaths")
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == '\n' || r == '\r'
	})
	paths := cleanCommitPaths(parts)
	for _, p := range paths {
		normalized := filepath.ToSlash(strings.TrimSpace(p))
		if filepath.IsAbs(p) || normalized == ".." || strings.HasPrefix(normalized, "../") {
			return nil, fmt.Errorf("commit_paths_invalid: commit_paths 仅接受 repo 相对路径，越界路径 %q", p)
		}
	}
	return paths, nil
}

// commitAmbiguousResolved 是成功提交后的对账钩子。默认通过 session runner 暴露的
// 清理入口释放当前 run/node 的进程级 ambiguous_send；测试或宿主可替换此变量做集成观测。
var commitAmbiguousResolved = func(runID, nodeID string) {
	ClearSessionAmbiguous(runID, nodeID)
}

func resolveCommitWorktree(spec *graph.CommitSpec, in graph.NodeInput) (string, error) {
	raw := strings.TrimSpace(spec.Worktree)
	if raw == "" {
		raw = firstParam(in, "worktree", "repo_path", "repoPath", "worktree_path", "worktreePath")
	}
	workspaceRootRaw := firstParam(in, "workspace_root", "workspaceRoot", "workspace", "root")
	if raw == "" && workspaceRootRaw != "" {
		raw = workspaceRootRaw
	}
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("commit_worktree_required: 未指定 worktree / repo_path")
	}
	abs := func(p string) string {
		if !filepath.IsAbs(p) {
			if a, err := filepath.Abs(p); err == nil {
				p = a
			}
		}
		return filepath.Clean(p)
	}

	if workspaceRootRaw != "" {
		rootRaw := strings.TrimSpace(workspaceRootRaw)
		root := abs(rootRaw)
		var wt string
		if filepath.IsAbs(raw) {
			wt = abs(raw)
		} else {
			// 相对 worktree 以 workspace_root 为基准，而不是进程 cwd。
			wt = filepath.Clean(filepath.Join(root, raw))
		}
		if r, err := filepath.EvalSymlinks(root); err == nil {
			root = r
		}
		if w, err := filepath.EvalSymlinks(wt); err == nil {
			wt = w
		}
		rel, err := filepath.Rel(root, wt)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
			return "", fmt.Errorf("commit_worktree_violation: worktree %s 不在 workspace_root %s 内", wt, root)
		}
		return wt, nil
	}
	wt := abs(raw)
	if w, err := filepath.EvalSymlinks(wt); err == nil {
		wt = w
	}
	return wt, nil
}

// resolveCommitRepoIdentity 把调用方给出的目录归一到 git worktree 根，并记录
// 规范化的 git-dir 身份。这样子目录、符号链接和相对路径不会绕过幂等记录校验。
func resolveCommitRepoIdentity(ctx context.Context, worktree string) (string, string, error) {
	rootOut, err, stderr := runGit(ctx, worktree, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSpace(rootOut) == "" {
		return "", "", fmt.Errorf("commit_worktree_invalid: 无法解析 git worktree %s: %v %s", worktree, err, summarizeCommitStderr(stderr))
	}
	root, err := canonicalCommitIdentityPath(strings.TrimSpace(rootOut))
	if err != nil {
		return "", "", fmt.Errorf("commit_worktree_invalid: %w", err)
	}
	repoOut, err, stderr := runGit(ctx, root, "rev-parse", "--absolute-git-dir")
	if err != nil || strings.TrimSpace(repoOut) == "" {
		return "", "", fmt.Errorf("commit_repo_identity_failed: 无法解析 repo 身份: %v %s", err, summarizeCommitStderr(stderr))
	}
	repo, err := canonicalCommitIdentityPath(strings.TrimSpace(repoOut))
	if err != nil {
		return "", "", fmt.Errorf("commit_repo_identity_failed: %w", err)
	}
	return root, repo, nil
}

func canonicalCommitIdentityPath(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("路径为空")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	canonical, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	return filepath.Clean(canonical), nil
}

func validateCommitRecordIdentity(rec commitRecord, commitKey, worktree, repoIdentity string) error {
	recordedWorktree, wtErr := canonicalCommitIdentityPath(rec.Worktree)
	recordedRepo, repoErr := canonicalCommitIdentityPath(rec.Repo)
	if rec.CommitKey != commitKey || wtErr != nil || repoErr != nil || recordedWorktree != worktree || recordedRepo != repoIdentity {
		return fmt.Errorf("commit_record_identity_mismatch: commitKey %s 的已有记录属于 worktree=%q repo=%q，当前为 worktree=%q repo=%q；拒绝跨工作树复用",
			commitKey, rec.Worktree, rec.Repo, worktree, repoIdentity)
	}
	return nil
}

func commitUnresolvedAmbiguous(in graph.NodeInput, node graph.NodeSpec) string {
	for _, key := range []string{"ambiguous_send", "unresolved_ambiguous_send", "ambiguousSend"} {
		if v, ok := firstParamOK(in, key); ok {
			lv := strings.ToLower(strings.TrimSpace(v))
			if lv != "" && lv != "false" && lv != "0" && lv != "none" && lv != "null" && lv != "[]" {
				return fmt.Sprintf("params[%s]=%s", key, strings.TrimSpace(v))
			}
		}
	}
	for _, key := range []string{"ambiguous_send_nodes", "ambiguousSendNodes"} {
		if v, ok := firstParamOK(in, key); ok {
			lv := strings.ToLower(strings.TrimSpace(v))
			if lv != "" && lv != "false" && lv != "0" && lv != "none" && lv != "null" && lv != "[]" {
				return fmt.Sprintf("params[%s]=%s", key, strings.TrimSpace(v))
			}
		}
	}
	// 同一 graph run 内若 session runner 已落过 ambiguous_send，也阻断提交。
	runID := strings.TrimSpace(in.RunID)
	if runID == "" {
		runID = firstParam(in, "run_id", "run.id", "graph_run_id")
	}
	if ambiguousRegistryBlocked() {
		return "session ambiguous_send: registry_overflow (未对账条目达到上限，需先对账清理)"
	}
	if runID != "" {
		prefix := runID + "\x00"
		var found string
		globalAmbiguousSessionSends.Range(func(k, v any) bool {
			ks, _ := k.(string)
			if strings.HasPrefix(ks, prefix) {
				if rec, ok := ambiguousValueRecord(v); ok {
					found = fmt.Sprintf("session ambiguous_send: %s", ambiguousRecordReason(rec))
					return false
				}
			}
			return true
		})
		if found != "" {
			return found
		}
	}
	// 当前节点自身 unresolved 标记。
	if v, ok := firstParamOK(in, "ambiguous_send:"+node.ID); ok && strings.TrimSpace(v) != "" && strings.ToLower(strings.TrimSpace(v)) != "false" {
		return fmt.Sprintf("params[ambiguous_send:%s]=%s", node.ID, strings.TrimSpace(v))
	}
	return ""
}

var commitVerdictRe = regexp.MustCompile(`(?i)\b(PASS|FAIL)\b`)

// commitVerifyOutputVerdict 读取 verify 产出中最后一次出现的 PASS/FAIL 结论字。
// 空字符串表示没有明确 verdict，调用方必须 fail-closed。
func commitVerifyOutputVerdict(out string) string {
	matches := commitVerdictRe.FindAllStringSubmatch(out, -1)
	if len(matches) == 0 {
		return ""
	}
	return strings.ToUpper(matches[len(matches)-1][1])
}

// commitVerifyOutputFailed 保留给现有调用/测试：只有最后一次明确判定为 PASS
// 才不算失败；FAIL 与 verdict 缺失都拒绝提交。
func commitVerifyOutputFailed(out string) bool {
	return commitVerifyOutputVerdict(out) != "PASS"
}

func commitTruthy(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on", "y":
		return true
	default:
		return false
	}
}

func commitApprovalAccepted(resp string) bool {
	l := strings.ToLower(strings.TrimSpace(resp))
	if l == "" {
		return false
	}
	for _, neg := range []string{"reject", "deny", "denied", "disapprove", "not approved", "no", "nope", "cancel", "拒绝", "不批准", "驳回", "取消", "不同意"} {
		if l == neg || strings.HasPrefix(l, neg+" ") || strings.Contains(l, neg) {
			return false
		}
	}
	for _, pos := range []string{"approve", "approved", "yes", "ok", "okay", "allow", "allowed", "lgtm", "批准", "同意", "通过"} {
		if l == pos || strings.Contains(l, pos) {
			return true
		}
	}
	return false
}

func ensureCommitBranch(ctx context.Context, worktree, target string, node graph.NodeSpec, in graph.NodeInput) (string, *graph.NodeResult) {
	out, err, stderr := runGit(ctx, worktree, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		res := commitFailed(in, node, fmt.Sprintf("commit_branch_failed: 读取当前分支失败: %v", err), stderr)
		return "", &res
	}
	current := strings.TrimSpace(out)
	if target == "" || current == target {
		return current, nil
	}
	// 目标分支不存在时尝试 -b 创建；两者都失败则 commit_branch_failed（不静默留在当前分支）。
	if _, err, _ := runGit(ctx, worktree, "rev-parse", "--verify", "refs/heads/"+target); err == nil {
		if _, coErr, coStderr := runGit(ctx, worktree, "checkout", target); coErr == nil {
			return target, nil
		} else {
			res := commitFailed(in, node, fmt.Sprintf("commit_branch_failed: checkout %s 失败: %v", target, coErr), coStderr)
			return "", &res
		}
	}
	if _, coErr, coStderr := runGit(ctx, worktree, "checkout", "-b", target); coErr != nil {
		res := commitFailed(in, node, fmt.Sprintf("commit_branch_failed: 创建并切换分支 %s 失败: %v", target, coErr), coStderr)
		return "", &res
	}
	return target, nil
}

func renderCommitMessage(tmpl, runID, nodeID, verifyOutput string) string {
	if strings.TrimSpace(tmpl) == "" {
		tmpl = commitDefaultMessage
	}
	verifyExcerpt := truncateRunes(verifyOutput, commitVerifyExcerpt)
	msg := strings.ReplaceAll(tmpl, "{runId}", runID)
	msg = strings.ReplaceAll(msg, "{nodeId}", nodeID)
	msg = strings.ReplaceAll(msg, "{verify_output}", verifyExcerpt)
	if strings.TrimSpace(msg) == "" {
		msg = "chore: run " + runID
	}
	return msg
}

func runGit(ctx context.Context, worktree string, args ...string) (string, error, string) {
	full := append([]string{"-C", worktree}, args...)
	cmd := exec.CommandContext(ctx, "git", full...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), err, stderr.String()
}

func gitConfigGet(ctx context.Context, worktree, key string) string {
	out, err, _ := runGit(ctx, worktree, "config", "--get", key)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func parseCommitStatusPaths(out string) []string {
	seen := map[string]bool{}
	var paths []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if strings.HasPrefix(p, `"`) && strings.HasSuffix(p, `"`) {
			if uq, err := unquoteGitPath(p); err == nil {
				p = uq
			}
		}
		p = filepath.ToSlash(p)
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 4 {
			continue
		}
		// porcelain v1: "XY path" (第 3 字节起是路径)。
		if line[2] != ' ' {
			continue
		}
		p := line[3:]
		if i := strings.Index(p, " -> "); i >= 0 {
			// 重命名/复制：新路径是最终结果，旧路径的删除也应纳入白名单判断。
			oldP := strings.TrimSpace(p[:i])
			newP := strings.TrimSpace(p[i+4:])
			add(oldP)
			add(newP)
			continue
		}
		add(p)
	}
	sort.Strings(paths)
	return paths
}

func unquoteGitPath(s string) (string, error) {
	// Go 的 strconv.Unquote 支持双引号转义；git 的 C-style 引号路径可由此还原。
	return strconv.Unquote(s)
}

func commitPathAllowed(file string, allowed []string, worktree string) bool {
	file = normalizeCommitPathSpec(file)
	for _, raw := range allowed {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if filepath.IsAbs(p) {
			rel, err := filepath.Rel(worktree, p)
			if err != nil {
				continue
			}
			p = rel
		}
		p = normalizeCommitPathSpec(p)
		if p == "." {
			return true
		}
		if p == "" {
			continue
		}
		if file == p || strings.HasPrefix(file, p+"/") {
			return true
		}
	}
	return false
}

func normalizeCommitPathSpec(p string) string {
	p = filepath.ToSlash(strings.TrimSpace(p))
	p = strings.TrimPrefix(p, "./")
	if p != "." {
		p = strings.TrimRight(p, "/")
	}
	return p
}

func commitFilesDigest(files []string) string {
	sorted := append([]string(nil), files...)
	sort.Strings(sorted)
	h := sha256.New()
	for _, f := range sorted {
		h.Write([]byte(f))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func commitStateDir() string {
	base := strings.TrimSpace(os.Getenv("CLAUDE_GO_STATE_DIR"))
	if base != "" {
		return filepath.Join(base, commitStateSubdir)
	}
	// 幂等记录不是临时缓存：系统重启或清理 /tmp 后仍需靠它避免重复提交。
	if configDir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(configDir) != "" {
		return filepath.Join(configDir, "claude-go", commitStateSubdir)
	}
	if homeDir, err := os.UserHomeDir(); err == nil && strings.TrimSpace(homeDir) != "" {
		return filepath.Join(homeDir, ".claude-go", commitStateSubdir)
	}
	return ""
}

func commitRecordPath(commitKey string) string {
	dir := commitStateDir()
	if dir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(commitKey))
	return filepath.Join(dir, hex.EncodeToString(sum[:])+".json")
}

type commitProcessLock struct {
	mu   sync.Mutex
	refs int
}

var commitProcessLocks = struct {
	sync.Mutex
	byKey map[string]*commitProcessLock
}{byKey: map[string]*commitProcessLock{}}

func acquireCommitProcessLock(commitKey string) func() {
	commitProcessLocks.Lock()
	entry := commitProcessLocks.byKey[commitKey]
	if entry == nil {
		entry = &commitProcessLock{}
		commitProcessLocks.byKey[commitKey] = entry
	}
	entry.refs++
	commitProcessLocks.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		commitProcessLocks.Lock()
		entry.refs--
		if entry.refs == 0 {
			delete(commitProcessLocks.byKey, commitKey)
		}
		commitProcessLocks.Unlock()
	}
}

func acquireCommitExecution(commitKey string) (func(), error) {
	unlockProcess := acquireCommitProcessLock(commitKey)
	dir := commitStateDir()
	if dir == "" {
		unlockProcess()
		return nil, errors.New("commit_state_dir_unavailable: 未设置 CLAUDE_GO_STATE_DIR，且无法确定用户配置/状态目录")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		unlockProcess()
		return nil, fmt.Errorf("commit_state_dir_failed: 创建 %s 失败: %w", dir, err)
	}
	lockPath := commitRecordPath(commitKey) + ".lock"
	f, err := os.OpenFile(lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		unlockProcess()
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("commit_lock_busy: commitKey %s 已有其他进程持有提交锁 %s；确认无进行中提交后可清理 stale lock 并重试", commitKey, lockPath)
		}
		return nil, fmt.Errorf("commit_lock_failed: 创建提交锁失败: %w", err)
	}
	if _, err := fmt.Fprintf(f, "pid=%d\ncreated_at=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		_ = f.Close()
		_ = os.Remove(lockPath)
		unlockProcess()
		return nil, fmt.Errorf("commit_lock_failed: 写入提交锁失败: %w", err)
	}
	return func() {
		_ = f.Close()
		if err := os.Remove(lockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			logging.For("agent").Warn("提交锁清理失败", "path", lockPath, "err", err)
		}
		unlockProcess()
	}, nil
}

func loadCommitRecord(commitKey string) (commitRecord, bool) {
	path := commitRecordPath(commitKey)
	if path == "" {
		return commitRecord{}, false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return commitRecord{}, false
	}
	var rec commitRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		logging.For("agent").Warn("提交幂等记录损坏，忽略", "path", path, "err", err)
		return commitRecord{}, false
	}
	if strings.TrimSpace(rec.Hash) == "" {
		return commitRecord{}, false
	}
	if rec.CommitKey == "" {
		rec.CommitKey = commitKey
	}
	return rec, true
}

func saveCommitRecord(rec commitRecord) error {
	dir := commitStateDir()
	if dir == "" {
		return errors.New("commit state dir unavailable")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	path := commitRecordPath(rec.CommitKey)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func summarizeCommitStderr(stderr string) string {
	s := strings.TrimSpace(stderr)
	if s == "" {
		return ""
	}
	return truncateRunes(s, commitStderrExcerpt)
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func commitFailed(in graph.NodeInput, node graph.NodeSpec, reason, stderr string) graph.NodeResult {
	stderrSummary := summarizeCommitStderr(stderr)
	errText := reason
	if stderrSummary != "" {
		errText += " | stderr: " + stderrSummary
	}
	emitSessionEvent(in, "node.commit_failed", withNodeID(node.ID, map[string]any{
		"reason":        truncateRunes(reason, 500),
		"stderr":        stderrSummary,
		"stderr_digest": truncateRunes(stderrSummary, 500),
		"error":         errText,
	}))
	return graph.NodeResult{Status: graph.NodeStatusFailed, Err: errText}
}
