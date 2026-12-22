package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// initRepo 建一个带一次提交的临时 git 仓库。
func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "-A")
	run("commit", "-m", "init")
	return dir
}

func TestEnsureReuseAndNaming(t *testing.T) {
	repo := initRepo(t)
	m := NewManager()
	info1, err := m.Ensure(repo, "s1", "w1", "")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if !strings.HasPrefix(info1.Branch, "feat/auto-") {
		t.Fatalf("分支命名不符合 Bunny 约定: %s", info1.Branch)
	}
	if !strings.HasPrefix(info1.Name, "feat-auto-") {
		t.Fatalf("目录命名不符合 dash 形约定: %s", info1.Name)
	}
	if info1.Path != filepath.Join(repo, ".worktrees", info1.Name) {
		t.Fatalf("路径错: %s", info1.Path)
	}
	// 同 worker 复用
	info2, err := m.Ensure(repo, "s1", "w1", "")
	if err != nil {
		t.Fatalf("Ensure 复用: %v", err)
	}
	if info2.Name != info1.Name {
		t.Fatalf("同 worker 没复用: %s vs %s", info1.Name, info2.Name)
	}
	// 不同 worker 新建
	info3, err := m.Ensure(repo, "s1", "w2", "")
	if err != nil {
		t.Fatalf("Ensure w2: %v", err)
	}
	if info3.Name == info1.Name {
		t.Fatalf("不同 worker 复用了同一个 worktree")
	}
	// 磁盘上真的存在
	if st, err := os.Stat(info1.Path); err != nil || !st.IsDir() {
		t.Fatalf("worktree 目录不存在: %v", err)
	}
}

func TestCheckpointIdempotent(t *testing.T) {
	repo := initRepo(t)
	m := NewManager()
	info, err := m.Ensure(repo, "s1", "w1", "")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	// 改文件 → 检查点
	if err := os.WriteFile(filepath.Join(info.Path, "b.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha1, err := m.Checkpoint(repo, "w1", "key-1", "cp1")
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if sha1 == "" {
		t.Fatalf("sha 为空")
	}
	// 同 key 重放 → 同 SHA
	sha2, err := m.Checkpoint(repo, "w1", "key-1", "cp1")
	if err != nil {
		t.Fatalf("Checkpoint 重放: %v", err)
	}
	if sha1 != sha2 {
		t.Fatalf("幂等失效: %s vs %s", sha1, sha2)
	}
	// 无改动 → 返回 HEAD, 不造空提交
	sha3, err := m.Checkpoint(repo, "w1", "key-2", "cp2")
	if err != nil {
		t.Fatalf("Checkpoint 空: %v", err)
	}
	if sha3 != sha1 {
		t.Fatalf("空改动应返回同一 HEAD: %s vs %s", sha3, sha1)
	}
}

func TestIntegrateCleanAndConflict(t *testing.T) {
	repo := initRepo(t)
	m := NewManager()

	// 干净集成: w1 加文件
	w1, err := m.Ensure(repo, "s1", "w1", "")
	if err != nil {
		t.Fatalf("Ensure w1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(w1.Path, "f1.txt"), []byte("w1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// dry-run: 预检但不真合
	pre, err := m.Integrate(repo, "s1", "w1", false)
	if err != nil {
		t.Fatalf("Integrate dry-run: %v", err)
	}
	if pre.State != "precheck_ok" {
		t.Fatalf("dry-run 应 precheck_ok: %s", pre.State)
	}
	// 主仓还没合进去
	if _, err := os.Stat(filepath.Join(repo, "f1.txt")); !os.IsNotExist(err) {
		t.Fatalf("dry-run 不该真合")
	}
	// 确认集成
	res, err := m.Integrate(repo, "s1", "w1", true)
	if err != nil {
		t.Fatalf("Integrate: %v", err)
	}
	if res.State != StateIntegrated {
		t.Fatalf("应 integrated: %s", res.State)
	}
	if _, err := os.Stat(filepath.Join(repo, "f1.txt")); err != nil {
		t.Fatalf("集成后主仓应有 f1.txt: %v", err)
	}

	// 冲突: w2 先从当前 HEAD 拉分支, 然后主仓与 w2 各自改 a.txt 同一行
	w2, err := m.Ensure(repo, "s1", "w2", "")
	if err != nil {
		t.Fatalf("Ensure w2: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("hello-main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCmd(repo, "add", "-A")
	gitCmd(repo, "commit", "-m", "main changes a.txt")
	// w2 基于旧版 a.txt (=hello) 改同一行 → 与 main 分叉, 冲突
	if err := os.WriteFile(filepath.Join(w2.Path, "a.txt"), []byte("hello-w2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res2, err := m.Integrate(repo, "s1", "w2", true)
	if err != nil {
		t.Fatalf("Integrate 冲突: %v", err)
	}
	if res2.State != StateIntegrationConflict {
		t.Fatalf("应 integration_conflict: %s", res2.State)
	}
	if len(res2.ConflictFiles) == 0 {
		t.Fatalf("冲突文件清单为空")
	}
	found := false
	for _, f := range res2.ConflictFiles {
		if strings.Contains(f, "a.txt") {
			found = true
		}
	}
	if !found {
		t.Fatalf("冲突文件应含 a.txt: %v", res2.ConflictFiles)
	}
	// w2 分支原样保留
	if _, err := os.Stat(filepath.Join(w2.Path, "a.txt")); err != nil {
		t.Fatalf("冲突后 worktree 应保留: %v", err)
	}
}

func TestRemoveByNameAndReconcile(t *testing.T) {
	repo := initRepo(t)
	m := NewManager()
	info, err := m.Ensure(repo, "s1", "w1", "")
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if err := m.Remove(repo, info.Name); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(info.Path); !os.IsNotExist(err) {
		t.Fatalf("Remove 后目录应消失")
	}
	// 全部移除后登记表空
	if got := m.List(repo); len(got) != 0 {
		t.Fatalf("Remove 后登记非空: %d", len(got))
	}
	// Reconcile: 造一个未登记的孤儿目录
	orphan := filepath.Join(repo, ".worktrees", "feat-auto-orphan1")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}
	orphans, err := m.Reconcile(repo)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(orphans) != 1 || orphans[0].Name != "feat-auto-orphan1" {
		t.Fatalf("Reconcile 应发现孤儿: %+v", orphans)
	}
}

func gitCmd(dir string, args ...string) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	_ = cmd.Run()
}
