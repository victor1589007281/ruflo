package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/graph"
)

func initCommitTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("config", "user.name", "test")
	run("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "README.md")
	run("commit", "-q", "-m", "base")
	return dir
}

func writeRepoFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func repoHead(t *testing.T, dir string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func repoCommitCount(t *testing.T, dir string) int {
	t.Helper()
	out, err := exec.Command("git", "-C", dir, "rev-list", "--count", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-list count: %v", err)
	}
	n := 0
	for _, b := range strings.TrimSpace(string(out)) {
		n = n*10 + int(b-'0')
	}
	return n
}

func commitTestInput(runID, worktree string, emit func(string, map[string]any)) graph.NodeInput {
	return graph.NodeInput{
		RunID:       runID,
		Params:      map[string]string{"worktree": worktree},
		PrevOutputs: map[string]string{"verify": "PASS: all checks green"},
		Emit:        emit,
	}
}

func commitTestNode(spec *graph.CommitSpec) graph.NodeSpec {
	return graph.NodeSpec{ID: "commit", Kind: graph.NodeKindAgent, Commit: spec}
}

func TestCommitExecutor_SuccessAndIdempotentReuse(t *testing.T) {
	t.Setenv("CLAUDE_GO_STATE_DIR", t.TempDir())
	repo := initCommitTestRepo(t)
	writeRepoFile(t, repo, "allowed/a.txt", "hello\n")

	r := newCommitNodeRunner()
	emit, events := collectEvents()
	spec := &graph.CommitSpec{
		Paths:           []string{"allowed"},
		MaxAttempts:     2,
		MessageTemplate: "feat: {runId}\n\n{verify_output}",
	}
	in := commitTestInput("runCommitSuccess", repo, emit)
	res := r.RunNode(context.Background(), commitTestNode(spec), in)
	if res.Status != graph.NodeStatusCompleted || len(res.Output) != 40 {
		t.Fatalf("commit 成功结果 = %+v", res)
	}
	hash := res.Output
	if repoHead(t, repo) != hash {
		t.Fatalf("HEAD=%s 与结果 hash=%s 不一致", repoHead(t, repo), hash)
	}
	commits := findSessionEvent(*events, "node.commit")
	if len(commits) != 1 {
		t.Fatalf("node.commit 事件数 = %d, want 1", len(commits))
	}
	ev := commits[0].data
	if ev["branch"] == "" || ev["hash"] != hash || ev["commit_key"] != "runCommitSuccess:commit" {
		t.Fatalf("node.commit 字段 = %+v", ev)
	}
	if n, ok := ev["files"].(int); !ok || n != 1 {
		t.Fatalf("文件数 = %v, want 1", ev["files"])
	}
	msgOut, err := exec.Command("git", "-C", repo, "log", "-1", "--pretty=%B").Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(msgOut), "runCommitSuccess") || !strings.Contains(string(msgOut), "PASS") {
		t.Fatalf("提交消息占位符未替换: %q", string(msgOut))
	}

	countBefore := repoCommitCount(t, repo)
	emit2, events2 := collectEvents()
	res2 := r.RunNode(context.Background(), commitTestNode(spec), commitTestInput("runCommitSuccess", repo, emit2))
	if res2.Status != graph.NodeStatusCompleted || res2.Output != hash {
		t.Fatalf("幂等重试结果 = %+v, want hash %s", res2, hash)
	}
	if repoCommitCount(t, repo) != countBefore {
		t.Fatalf("幂等重试新增了提交: %d -> %d", countBefore, repoCommitCount(t, repo))
	}
	reused := findSessionEvent(*events2, "node.commit")
	if len(reused) != 1 || reused[0].data["reused"] != true {
		t.Fatalf("重试应写 reused=true 的 node.commit: %+v", *events2)
	}
}

func TestCommitExecutor_ScopeViolationLeavesHeadUnchanged(t *testing.T) {
	t.Setenv("CLAUDE_GO_STATE_DIR", t.TempDir())
	repo := initCommitTestRepo(t)
	before := repoHead(t, repo)
	writeRepoFile(t, repo, "allowed/a.txt", "inside\n")
	writeRepoFile(t, repo, "secret/outside.txt", "outside\n")

	r := newCommitNodeRunner()
	emit, events := collectEvents()
	spec := &graph.CommitSpec{Paths: []string{"allowed"}, MaxAttempts: 1}
	res := r.RunNode(context.Background(), commitTestNode(spec), commitTestInput("runCommitScope", repo, emit))
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "commit_scope_violation") {
		t.Fatalf("越界提交应为 failed commit_scope_violation, got %+v", res)
	}
	if repoHead(t, repo) != before {
		t.Fatalf("越界失败后 HEAD 改变: %s -> %s", before, repoHead(t, repo))
	}
	if len(findSessionEvent(*events, "node.commit_failed")) != 1 {
		t.Fatalf("缺少 node.commit_failed 事件: %+v", *events)
	}
}

func TestCommitExecutor_Preconditions(t *testing.T) {
	t.Setenv("CLAUDE_GO_STATE_DIR", t.TempDir())
	repo := initCommitTestRepo(t)
	r := newCommitNodeRunner()
	emit, _ := collectEvents()

	res := r.RunNode(context.Background(), commitTestNode(&graph.CommitSpec{Paths: nil}), commitTestInput("runNoPaths", repo, emit))
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "commit_paths_required") {
		t.Fatalf("空 Paths = %+v", res)
	}
	noVerify := commitTestInput("runNoVerify", repo, emit)
	noVerify.PrevOutputs = nil
	res = r.RunNode(context.Background(), commitTestNode(&graph.CommitSpec{Paths: []string{"."}}), noVerify)
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "commit_verify_required") {
		t.Fatalf("缺 verify = %+v", res)
	}
	in := commitTestInput("runAmbiguous", repo, emit)
	in.Params["ambiguous_send"] = "verify"
	res = r.RunNode(context.Background(), commitTestNode(&graph.CommitSpec{Paths: []string{"."}}), in)
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "unresolved_ambiguous_send") {
		t.Fatalf("ambiguous 应阻断提交: %+v", res)
	}
	// 工作树越界检查。
	badIn := commitTestInput("runOutside", repo, emit)
	badIn.Params["worktree"] = filepath.Join(filepath.Dir(repo), "outside-worktree")
	badIn.Params["workspace_root"] = repo
	res = r.RunNode(context.Background(), commitTestNode(&graph.CommitSpec{Paths: []string{"."}}), badIn)
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "commit_worktree_violation") {
		t.Fatalf("worktree 越界 = %+v", res)
	}
}

func TestCommitExecutor_ApprovalSuspendRejectAccept(t *testing.T) {
	t.Setenv("CLAUDE_GO_STATE_DIR", t.TempDir())
	repo := initCommitTestRepo(t)
	writeRepoFile(t, repo, "allowed/a.txt", "approved\n")
	before := repoHead(t, repo)

	r := newCommitNodeRunner()
	spec := &graph.CommitSpec{Paths: []string{"allowed"}, RequireApproval: true, MaxAttempts: 1}
	emit, events := collectEvents()
	in := commitTestInput("runApproval", repo, emit)
	res := r.RunNode(context.Background(), commitTestNode(spec), in)
	if res.Status != graph.NodeStatusSuspended || res.Pending == nil || res.Pending.Kind != "decision" {
		t.Fatalf("审批首次应 suspended decision: %+v", res)
	}
	if res.Pending.RequestID == "" || !strings.Contains(res.Pending.Prompt, "批准提交") {
		t.Fatalf("审批 Pending = %+v", res.Pending)
	}
	if repoHead(t, repo) != before {
		t.Fatal("挂起期间不应提交")
	}
	if len(findSessionEvent(*events, "node.commit.approval_requested")) != 1 {
		t.Fatalf("缺少 approval_requested 事件")
	}

	inRevive := commitTestInput("runApproval", repo, emit)
	inRevive.Revive = &graph.Revival{Response: "拒绝"}
	res = r.RunNode(context.Background(), commitTestNode(spec), inRevive)
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "commit_rejected") {
		t.Fatalf("拒绝应 failed commit_rejected: %+v", res)
	}
	if repoHead(t, repo) != before {
		t.Fatal("拒绝后不应提交")
	}

	inAccept := commitTestInput("runApproval", repo, emit)
	inAccept.Revive = &graph.Revival{Response: "批准"}
	res = r.RunNode(context.Background(), commitTestNode(spec), inAccept)
	if res.Status != graph.NodeStatusCompleted || len(res.Output) != 40 {
		t.Fatalf("批准后应提交成功: %+v", res)
	}
	commits := findSessionEvent(*events, "node.commit")
	if len(commits) != 1 || commits[0].data["approver"] != "批准" {
		t.Fatalf("审批人未入审计事件: %+v", commits)
	}
}

func TestCommitExecutor_CommitPathsParam(t *testing.T) {
	t.Setenv("CLAUDE_GO_STATE_DIR", t.TempDir())
	repo := initCommitTestRepo(t)
	writeRepoFile(t, repo, "allowed/a.txt", "a\n")
	writeRepoFile(t, repo, "allowed/b.txt", "b\n")

	r := newCommitNodeRunner()
	spec := &graph.CommitSpec{MaxAttempts: 1}
	in := commitTestInput("runCommitPathsParam", repo, nil)
	in.Params["commit_paths"] = "allowed/a.txt,\nallowed/b.txt"
	res := r.RunNode(context.Background(), commitTestNode(spec), in)
	if res.Status != graph.NodeStatusCompleted {
		t.Fatalf("commit_paths 应提供显式白名单: %+v", res)
	}

	writeRepoFile(t, repo, "outside.txt", "outside\n")
	bad := commitTestInput("runCommitPathsParamEscape", repo, nil)
	bad.Params["commit_paths"] = "../outside.txt"
	res = r.RunNode(context.Background(), commitTestNode(spec), bad)
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "commit_paths_invalid") {
		t.Fatalf("commit_paths 必须拒绝 repo 外路径: %+v", res)
	}
}

func TestCommitExecutor_VerifyVerdictFailClosed(t *testing.T) {
	t.Setenv("CLAUDE_GO_STATE_DIR", t.TempDir())
	repo := initCommitTestRepo(t)
	r := newCommitNodeRunner()
	spec := &graph.CommitSpec{Paths: []string{"allowed"}, MaxAttempts: 1}

	missing := commitTestInput("runVerdictMissing", repo, nil)
	missing.PrevOutputs["verify"] = "all checks look green, but no verdict token"
	res := r.RunNode(context.Background(), commitTestNode(spec), missing)
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "commit_verify_verdict_missing") {
		t.Fatalf("缺 PASS/FAIL 判定词必须 fail-closed: %+v", res)
	}

	failed := commitTestInput("runVerdictFail", repo, nil)
	failed.PrevOutputs["verify"] = "FAIL: acceptance criteria not met"
	res = r.RunNode(context.Background(), commitTestNode(spec), failed)
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "commit_verify_failed") {
		t.Fatalf("明确 FAIL 必须拦截: %+v", res)
	}

	for _, tc := range []struct {
		out  string
		fail bool
	}{
		{out: "PASS", fail: false},
		{out: "FAIL", fail: true},
		{out: "no verdict", fail: true},
		{out: "FAIL then PASS", fail: false},
		{out: "PASS then FAIL", fail: true},
	} {
		if got := commitVerifyOutputFailed(tc.out); got != tc.fail {
			t.Errorf("commitVerifyOutputFailed(%q) = %v, want %v", tc.out, got, tc.fail)
		}
	}
}

func TestCommitExecutor_DefaultStateDirUsesUserConfig(t *testing.T) {
	t.Setenv("CLAUDE_GO_STATE_DIR", "")
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)
	want := filepath.Join(config, "claude-go", commitStateSubdir)
	if got := commitStateDir(); got != want {
		t.Fatalf("commitStateDir() = %q, want %q（不得回退 os.TempDir）", got, want)
	}
}

func TestCommitExecutor_RecordIdentityMismatchDoesNotReuse(t *testing.T) {
	t.Setenv("CLAUDE_GO_STATE_DIR", t.TempDir())
	repoA := initCommitTestRepo(t)
	repoB := initCommitTestRepo(t)
	writeRepoFile(t, repoA, "allowed/a.txt", "a\n")
	writeRepoFile(t, repoB, "allowed/b.txt", "b\n")
	headB := repoHead(t, repoB)

	r := newCommitNodeRunner()
	spec := &graph.CommitSpec{Paths: []string{"allowed"}, MaxAttempts: 1}
	first := r.RunNode(context.Background(), commitTestNode(spec), commitTestInput("runSharedCommitKey", repoA, nil))
	if first.Status != graph.NodeStatusCompleted {
		t.Fatalf("首个仓库提交失败: %+v", first)
	}
	second := r.RunNode(context.Background(), commitTestNode(spec), commitTestInput("runSharedCommitKey", repoB, nil))
	if second.Status != graph.NodeStatusFailed || !strings.Contains(second.Err, "commit_record_identity_mismatch") {
		t.Fatalf("不同 repo 不得复用同 key 记录: %+v", second)
	}
	if repoHead(t, repoB) != headB {
		t.Fatal("身份不匹配时不得触碰第二个仓库 HEAD")
	}
}

func TestCommitExecutor_ConcurrentSameCommitKey(t *testing.T) {
	t.Setenv("CLAUDE_GO_STATE_DIR", t.TempDir())
	repo := initCommitTestRepo(t)
	writeRepoFile(t, repo, "allowed/a.txt", "once\n")
	r := newCommitNodeRunner()
	spec := &graph.CommitSpec{Paths: []string{"allowed"}, MaxAttempts: 1}
	node := commitTestNode(spec)
	in := commitTestInput("runConcurrentCommit", repo, nil)

	const callers = 6
	results := make(chan graph.NodeResult, callers)
	for i := 0; i < callers; i++ {
		go func() {
			results <- r.RunNode(context.Background(), node, in)
		}()
	}
	var hash string
	for i := 0; i < callers; i++ {
		res := <-results
		if res.Status != graph.NodeStatusCompleted {
			t.Fatalf("并发提交结果 %d = %+v", i, res)
		}
		if hash == "" {
			hash = res.Output
		} else if res.Output != hash {
			t.Fatalf("同 key 返回不同 hash: %s vs %s", hash, res.Output)
		}
	}
	if got := repoCommitCount(t, repo); got != 2 {
		t.Fatalf("同 key 并发只能新增一个提交, commit count = %d, want 2", got)
	}
}

func TestCommitExecutor_CrossProcessLockFailsClosed(t *testing.T) {
	t.Setenv("CLAUDE_GO_STATE_DIR", t.TempDir())
	repo := initCommitTestRepo(t)
	writeRepoFile(t, repo, "allowed/a.txt", "locked\n")
	before := repoHead(t, repo)
	lockPath := commitRecordPath("runCrossProcessLock:commit") + ".lock"
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, []byte("pid=other\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	r := newCommitNodeRunner()
	spec := &graph.CommitSpec{Paths: []string{"allowed"}, MaxAttempts: 1}
	res := r.RunNode(context.Background(), commitTestNode(spec), commitTestInput("runCrossProcessLock", repo, nil))
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "commit_lock_busy") {
		t.Fatalf("已有跨进程锁应 fail-closed: %+v", res)
	}
	if repoHead(t, repo) != before {
		t.Fatal("锁冲突时不得提交")
	}
}

func TestCommitExecutor_DefaultAmbiguousCleanupUsesSessionAPI(t *testing.T) {
	const runID = "run-default-ambiguous-cleanup"
	key := sessionAmbiguousKey(runID, "commit")
	globalAmbiguousSessionSends.Store(key, "already reconciled")
	t.Cleanup(func() { ClearSessionAmbiguous(runID) })
	commitAmbiguousResolved(runID, "commit")
	if _, ok := globalAmbiguousSessionSends.Load(key); ok {
		t.Fatal("默认 commit 成功清理应调用 ClearSessionAmbiguous")
	}
}

func TestCommitExecutor_AmbiguousCleanupHook(t *testing.T) {
	t.Setenv("CLAUDE_GO_STATE_DIR", t.TempDir())
	repo := initCommitTestRepo(t)
	writeRepoFile(t, repo, "allowed/a.txt", "cleanup\n")
	oldCleanup := commitAmbiguousResolved
	t.Cleanup(func() { commitAmbiguousResolved = oldCleanup })
	var gotRun, gotNode string
	commitAmbiguousResolved = func(runID, nodeID string) {
		gotRun, gotNode = runID, nodeID
	}

	r := newCommitNodeRunner()
	spec := &graph.CommitSpec{Paths: []string{"allowed"}, MaxAttempts: 1}
	res := r.RunNode(context.Background(), commitTestNode(spec), commitTestInput("runAmbiguousCleanup", repo, nil))
	if res.Status != graph.NodeStatusCompleted {
		t.Fatalf("提交失败: %+v", res)
	}
	if gotRun != "runAmbiguousCleanup" || gotNode != "commit" {
		t.Fatalf("成功后的 ambiguous 对账钩子参数 = %q/%q", gotRun, gotNode)
	}
}

func TestDevFlow_ObjectiveCommitPathsReachGraphParams(t *testing.T) {
	objective := "【dev-flow 参数】\n" +
		"repo_path: /tmp/repo\n" +
		"commit_paths: pkg/a.go,pkg/b.go\n" +
		"require_approval: true\n" +
		"【开发目标】\n实现功能"
	parsed := devFlowObjectiveParams(objective)
	if got := parsed["commit_paths"]; got != "pkg/a.go,pkg/b.go" {
		t.Fatalf("devFlowObjectiveParams commit_paths = %q", got)
	}
	params := graphRunParams(&ProductionTeam{Objective: objective}, nil, "run-devflow-params")
	if got := params["commit_paths"]; got != "pkg/a.go,pkg/b.go" {
		t.Fatalf("graph Params commit_paths = %q", got)
	}
}

func TestDevFlow_BuiltinAuditAndTranslation(t *testing.T) {
	found := false
	for _, name := range BuiltinWorkflowNames() {
		if name == "dev-flow" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("BuiltinWorkflowNames 缺少 dev-flow")
	}
	roles := NewRoleRegistryFor(t.TempDir(), t.TempDir())
	issues := AuditBuiltinWorkflows(roles)
	for _, is := range issues {
		if is.Name != "dev-flow" {
			continue
		}
		if is.Hard != "" {
			t.Fatalf("dev-flow 审计 Hard 错误: %s", is.Hard)
		}
		if is.Stages == 0 {
			t.Fatal("dev-flow 审计未检查到阶段")
		}
	}

	wf := WorkflowDefFromBuiltin("dev-flow")
	if wf == nil {
		t.Fatal("dev-flow 构造器返回 nil")
	}
	spec, err := TranslateWorkflow(wf)
	if err != nil {
		t.Fatalf("TranslateWorkflow(dev-flow) 失败: %v", err)
	}
	if err := spec.Validate(); err != nil {
		t.Fatalf("dev-flow 图校验失败: %v", err)
	}
	byID := map[string]graph.NodeSpec{}
	for _, n := range spec.Nodes {
		byID[n.ID] = n
	}
	dev := byID["develop"]
	if dev.Agent.Session == nil || dev.Agent.Session.Ephemeral != "run:{runId}" ||
		dev.Agent.Session.Template != "dev.coder" || dev.Agent.Session.OnMissing != "create" {
		t.Fatalf("develop Session = %+v", dev.Agent.Session)
	}
	ver := byID["verify"]
	if ver.Kind != graph.NodeKindAgent {
		t.Fatalf("verify kind = %q, want agent", ver.Kind)
	}
	if ver.Agent.Session == nil || ver.Agent.Session.Template != "verify.reviewer" ||
		ver.Agent.Session.Scope != "change" || ver.Agent.Session.OnMissing != "create" {
		t.Fatalf("verify Session = %+v", ver.Agent.Session)
	}
	com := byID["commit"]
	if com.Kind != graph.NodeKindAgent {
		t.Fatalf("commit kind = %q, want agent", com.Kind)
	}
	if com.Commit == nil || len(com.Commit.Paths) != 0 || com.Commit.MaxAttempts != 2 ||
		com.Commit.MessageTemplate == "" || !com.Commit.RequireApproval {
		t.Fatalf("dev-flow 应默认无路径白名单且需要人工审批, CommitSpec = %+v", com.Commit)
	}
	if com.Suspend == nil || com.Suspend.MaxRevives < 1 {
		t.Fatalf("默认 RequireApproval=true 应自动补 Suspend: %+v", com.Suspend)
	}
	if byID["review"].Kind != graph.NodeKindAgent {
		t.Fatalf("review kind = %q, want agent (独立审核会话)", byID["review"].Kind)
	}
	if byID["review"].Agent.Session == nil || byID["review"].Agent.Session.Template != "dev.reviewer" {
		t.Fatalf("review Session = %+v", byID["review"].Agent.Session)
	}
	if byID["commit"].Join != graph.JoinAnd {
		t.Fatalf("commit join = %q, want and", byID["commit"].Join)
	}

	edgeConds := map[string]string{}
	for _, e := range spec.Edges {
		edgeConds[e.From+"→"+e.To] = e.Condition
	}
	if edgeConds["verify→commit"] != "ok" {
		t.Fatalf("verify→commit 条件 = %q, want ok (all=%v)", edgeConds["verify→commit"], edgeConds)
	}
	foundRework := false
	for e, cond := range edgeConds {
		if cond == "fail" && strings.HasPrefix(e, "verify→") {
			foundRework = true
		}
	}
	if !foundRework {
		t.Fatalf("缺少 verify fail 返工条件边: %v", edgeConds)
	}
}

func TestDevFlow_OverrideSessionAndCommitMerge(t *testing.T) {
	const name = "dev-flow-override-test"
	wf := &WorkflowDef{
		Name: name,
		Mode: "graph",
		Stages: []StageDef{
			{Name: "verify", Agent: "reviewer", Kind: "agent", Session: &graph.SessionBinding{
				Template: "verify.reviewer", Scope: "change", OnMissing: "create", MaxWaitSec: 10,
			}},
			{Name: "commit", Agent: "coder", Kind: "agent", Commit: &graph.CommitSpec{Paths: []string{"."}, MaxAttempts: 1}},
		},
	}
	RegisterGraphOverride(name, WorkflowGraphOverride{Stages: map[string]StageGraphOverride{
		"verify": {Session: &graph.SessionBinding{Scope: "global", MaxDecisionRounds: 7}},
		"commit": {Commit: &graph.CommitSpec{Paths: []string{"allowed"}, RequireApproval: true, MaxAttempts: 3}},
	}})
	t.Cleanup(func() { UnregisterGraphOverride(name) })
	spec, err := TranslateWorkflow(wf)
	if err != nil {
		t.Fatalf("TranslateWorkflow: %v", err)
	}
	if err := spec.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	byID := map[string]graph.NodeSpec{}
	for _, n := range spec.Nodes {
		byID[n.ID] = n
	}
	sb := byID["verify"].Agent.Session
	if sb == nil || sb.Template != "verify.reviewer" || sb.Scope != "global" || sb.MaxWaitSec != 10 || sb.MaxDecisionRounds != 7 {
		t.Fatalf("Session 字段级合并结果 = %+v", sb)
	}
	com := byID["commit"]
	if com.Commit == nil || len(com.Commit.Paths) != 1 || com.Commit.Paths[0] != "allowed" ||
		!com.Commit.RequireApproval || com.Commit.MaxAttempts != 3 {
		t.Fatalf("Commit 覆盖结果 = %+v", com.Commit)
	}
	if com.Suspend == nil || com.Suspend.MaxRevives < 1 {
		t.Fatalf("RequireApproval 应自动补 Suspend: %+v", com.Suspend)
	}
}

func TestDevFlow_OverrideCanExplicitlyRelaxCommitSafety(t *testing.T) {
	const name = "dev-flow-explicit-relax-test"
	wf := WorkflowDefFromBuiltin("dev-flow")
	if wf == nil {
		t.Fatal("dev-flow 构造器返回 nil")
	}
	wf.Name = name
	RegisterGraphOverride(name, WorkflowGraphOverride{Stages: map[string]StageGraphOverride{
		"commit": {Commit: &graph.CommitSpec{
			Paths:           []string{"."},
			RequireApproval: false,
			MaxAttempts:     4,
		}},
	}})
	t.Cleanup(func() { UnregisterGraphOverride(name) })
	spec, err := TranslateWorkflow(wf)
	if err != nil {
		t.Fatalf("TranslateWorkflow: %v", err)
	}
	for _, n := range spec.Nodes {
		if n.ID != "commit" {
			continue
		}
		if n.Commit == nil || len(n.Commit.Paths) != 1 || n.Commit.Paths[0] != "." || n.Commit.RequireApproval {
			t.Fatalf("显式 override 应能选择宽松提交配置: %+v", n.Commit)
		}
		return
	}
	t.Fatal("缺少 commit 节点")
}

type devFlowRouteRunner struct{}

func (devFlowRouteRunner) RunNode(_ context.Context, node graph.NodeSpec, _ graph.NodeInput) graph.NodeResult {
	if node.ID == "verify" {
		return graph.NodeResult{Status: graph.NodeStatusFailed, Err: "核对失败"}
	}
	return graph.NodeResult{Status: graph.NodeStatusCompleted, Output: "ok:" + node.ID}
}

func TestDevFlow_VerifyFailSkipsCommitAndSchedulesRework(t *testing.T) {
	wf := WorkflowDefFromBuiltin("dev-flow")
	spec, err := TranslateWorkflow(wf)
	if err != nil {
		t.Fatalf("TranslateWorkflow: %v", err)
	}
	spec.Policies.DefaultRetry = &graph.RetryPolicy{MaxRetries: 0, BackoffSec: 0}
	eng := &graph.Engine{Runner: devFlowRouteRunner{}}
	rr, err := eng.Run(context.Background(), spec, graph.RunOpts{RunID: "run-devflow-fail", Objective: "实现功能"})
	if err != nil {
		t.Fatalf("Engine.Run: %v", err)
	}
	if got := rr.Nodes["rework"].Status; got != graph.NodeStatusCompleted {
		t.Fatalf("verify fail 后 rework 应被调度并完成, status=%q all=%+v", got, rr.Nodes)
	}
	if c, ok := rr.Nodes["commit"]; ok && c.Status == graph.NodeStatusCompleted {
		t.Fatalf("verify fail 后 commit 不应完成/调度: %+v", c)
	}
}
