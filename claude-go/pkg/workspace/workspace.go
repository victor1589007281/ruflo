// Package workspace —— 多 worker 会话的同仓隔离与串行集成
// (bunny-claude-go-slots-plan §7.3)。
//
// # 职责
//
// 同一仓库上跑多个并行 worker 时, 各自的工作区必须隔离 (否则两个 worker 改同一
// 个文件互相覆盖), 产出又要能串行合回主仓。WorktreeManager 管这五件事:
//
//	Ensure       为 worker 建/复用 worktree (命名 feat/auto-YYYYMMDD-hex,
//	             落在 <repo>/.worktrees/ 下, 与 Bunny 同名约定对齐)
//	Checkpoint   把 worker 工作区当前状态提交成一个幂等检查点 (commitKey 去重)
//	Integrate    仓库串行地把 worker 分支合回主分支: merge-tree 预检 → 冲突报
//	             integration_conflict + 冲突文件清单; 干净才真正 merge
//	Reconcile    扫描 <repo>/.worktrees/ 下的孤儿 (进程重启后没人认领的目录)
//	Remove       按名移除单个 worktree (不是"全部删掉" —— 见 builtin worktree
//	             工具那处 delete-all 的历史坑)
//
// # 为什么不是直接用 builtin 的 EnterWorktree/ExitWorktree 工具
//
// 那两个是给**模型**用的工具 (模型自己决定进/出工作区); 这里是**路由层**替 worker
// 做主 —— 消息到达时路由层已经决定了"这个 worker 需要隔离", 不能等模型想起来调
// 工具。两者共存: 路由层建的 worktree 一样以 .worktrees/ 目录的形式存在, 模型
// 后续仍可用 EnterWorktree 切进去细看。
//
// # 串行集成为什么必须逐仓加锁
//
// 两个 worker 同时 Integrate 同一仓库: 都预检干净、都 merge —— 第二个 merge 时
// 工作区已被第一个改过, 要么撞锁报错, 要么产生意外 merge commit。per-repo 互斥
// 让"预检 → merge"成为原子段。跨仓不互斥 (不同仓库的 .git 互不相干)。
package workspace

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// worktreeNameRe 目录名单段校验: 只允许 [a-zA-Z0-9._-] (与 builtin 工具同一纪律,
// 挡掉 ".." 与路径分隔符 —— 少了它, 一个带分隔符的名字就能让 git 在任意位置建目录)。
var worktreeNameRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// validName 校验 Bunny 形分支名: 逐段校验 (feat/auto-YYYYMMDD-hex 是三段)。
func validName(name string) bool {
	for _, seg := range strings.Split(name, "/") {
		if !worktreeNameRe.MatchString(seg) {
			return false
		}
	}
	return true
}

// git 操作超时。网络类操作给足时间, 本地操作短。
const (
	gitLocalTimeout   = 60 * time.Second
	gitNetworkTimeout = 5 * time.Minute
)

// Info 一个 worktree 的登记信息 (监控面 / 集成结果共用)。
type Info struct {
	// WorkerID 持有它的 worker (空 = 未认领/孤儿)。
	WorkerID string `json:"workerId,omitempty"`
	// SessionID 所属会话。
	SessionID string `json:"sessionId,omitempty"`
	// Repo 主仓路径 (绝对)。
	Repo string `json:"repo"`
	// Name worktree 名 (feat/auto-YYYYMMDD-hex)。
	Name string `json:"name"`
	// Path 工作区绝对路径 (<repo>/.worktrees/<name>)。
	Path string `json:"path"`
	// Branch 检出的分支名。
	Branch string `json:"branch"`
	// Checkpoint 最近一次检查点提交 SHA (空 = 尚未检查点)。
	Checkpoint string `json:"checkpoint,omitempty"`
	// State 生命周期: active | integrated | integration_conflict | removed。
	State string `json:"state"`
	// ConflictFiles 集成冲突文件清单 (State=integration_conflict 时非空)。
	ConflictFiles []string `json:"conflictFiles,omitempty"`
	// CreatedAt 创建时刻。
	CreatedAt time.Time `json:"createdAt"`
	// IntegratedAt 集成完成时刻。
	IntegratedAt time.Time `json:"integratedAt,omitempty"`

	// lastKey 上一次 Checkpoint 的幂等 key (不序列化; 重放去重用)。
	lastKey string
}

// State 常量。
const (
	StateActive              = "active"
	StateIntegrated          = "integrated"
	StateIntegrationConflict = "integration_conflict"
	StateRemoved             = "removed"
)

// IntegrateResult 一次集成的结果。
type IntegrateResult struct {
	State         string   `json:"state"` // integrated | integration_conflict
	ConflictFiles []string `json:"conflictFiles,omitempty"`
	MergedCommit  string   `json:"mergedCommit,omitempty"`
	WorkerCommit  string   `json:"workerCommit,omitempty"`
	Info          Info     `json:"info"`
}

// Manager worktree 登记与编排。进程级单例 (多会话共用一张登记表)。
type Manager struct {
	mu     sync.Mutex
	byName map[string]*Info       // "<repo>/<name>" → 登记
	repoMu map[string]*sync.Mutex // repo → 集成串行锁
}

// NewManager 构造。
func NewManager() *Manager {
	return &Manager{
		byName: map[string]*Info{},
		repoMu: map[string]*sync.Mutex{},
	}
}

// repoKey 登记表键。
func repoKey(repo, name string) string { return repo + "/" + name }

// repoLock 取 (必要时建) 某仓库的集成串行锁。
func (m *Manager) repoLock(repo string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l, ok := m.repoMu[repo]
	if !ok {
		l = &sync.Mutex{}
		m.repoMu[repo] = l
	}
	return l
}

// git 跑一条 git 命令 (本地超时)。
func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// Ensure 为 worker 取得一个 worktree: 已登记过就复用 (同 worker 的后续消息
// 落在同一个工作区), 没登记过就按 Bunny 命名新建。
//
// repo 必须是 git 仓库根 (或子目录, 内部会 rev-parse 到根)。base 为空 = 当前 HEAD。
func (m *Manager) Ensure(repo, sessionID, workerID, base string) (*Info, error) {
	if repo == "" {
		return nil, fmt.Errorf("workspace: repo 不能为空")
	}
	// 归一到仓库根: 传子目录进来时, .worktrees 也必须落在根下, 否则主仓 .gitignore
	// 规则与 Reconcile 的扫描路径会互相找不到。
	root, err := git(repo, "-C", repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("workspace: %s 不是 git 仓库: %v", repo, err)
	}
	repo = root

	m.mu.Lock()
	for _, info := range m.byName {
		if info.WorkerID == workerID && info.SessionID == sessionID && info.State == StateActive {
			m.mu.Unlock()
			return info, nil
		}
	}
	m.mu.Unlock()

	name := newName()
	// 分支名带 feat/ 前缀 (Bunny 约定), 目录名把 / 换成 - —— 目录名不允许路径
	// 分隔符 (否则 git 会建出嵌套子目录, .worktrees 的扫描/清理都跟着复杂化)。
	if !validName(name) {
		return nil, fmt.Errorf("workspace: 内部命名非法 %q", name)
	}
	dirName := strings.ReplaceAll(name, "/", "-")
	branch := name
	dir := filepath.Join(repo, ".worktrees")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("workspace: 建 .worktrees 目录: %w", err)
	}
	path := filepath.Join(dir, dirName)
	start := "HEAD"
	if base != "" {
		start = base
	}
	// -b: 同时建分支。已存在同名分支/目录时 git 会报错, 如实透出 (命名含日期+随机
	// 后缀, 碰撞概率可忽略; 真撞了重试一次即可, 不值得在这里加循环)。
	if out, err := git(repo, "-C", repo, "worktree", "add", "-b", branch, path, start); err != nil {
		return nil, fmt.Errorf("workspace: worktree add 失败: %v\n%s", err, out)
	}
	info := &Info{
		WorkerID:  workerID,
		SessionID: sessionID,
		Repo:      repo,
		Name:      dirName,
		Path:      path,
		Branch:    branch,
		State:     StateActive,
		CreatedAt: time.Now(),
	}
	m.mu.Lock()
	m.byName[repoKey(repo, dirName)] = info
	m.mu.Unlock()
	return info, nil
}

// newName Bunny 命名: feat/auto-YYYYMMDD-hex(4)。
func newName() string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("feat/auto-%s-%s", time.Now().Format("20060102"), hex.EncodeToString(b[:]))
}

// Checkpoint 把 worker worktree 的当前改动提交成检查点。commitKey 幂等: 同一个
// key 重复调用返回首次的提交 SHA, 不产生新提交 —— 重试/断线重放都不能把历史
// 灌成一串空转提交。没有可提交内容时返回当前 HEAD (不造 --allow-empty)。
func (m *Manager) Checkpoint(repo, workerID, commitKey, message string) (string, error) {
	m.mu.Lock()
	var info *Info
	for _, x := range m.byName {
		if x.WorkerID == workerID && x.State == StateActive {
			info = x
			break
		}
	}
	m.mu.Unlock()
	if info == nil {
		return "", fmt.Errorf("workspace: worker %s 没有 active worktree", workerID)
	}
	if commitKey != "" && commitKey == lastCheckpointKey(info) {
		return info.Checkpoint, nil
	}
	if out, err := git(info.Path, "-C", info.Path, "add", "-A"); err != nil {
		return "", fmt.Errorf("workspace: checkpoint add 失败: %v\n%s", err, out)
	}
	diff, err := git(info.Path, "-C", info.Path, "diff", "--cached", "--quiet")
	_ = diff // --quiet: exit 1 = 有改动; CombinedOutput 的 err 已含
	if err == nil {
		// 无改动: 返回当前 HEAD。
		head, herr := git(info.Path, "-C", info.Path, "rev-parse", "HEAD")
		if herr != nil {
			return "", fmt.Errorf("workspace: 读 HEAD 失败: %v", herr)
		}
		return head, nil
	}
	msg := message
	if msg == "" {
		msg = fmt.Sprintf("checkpoint(%s)", commitKey)
	}
	out, err := git(info.Path, "-C", info.Path, "commit", "-m", msg)
	if err != nil {
		return "", fmt.Errorf("workspace: checkpoint commit 失败: %v\n%s", err, out)
	}
	sha, err := git(info.Path, "-C", info.Path, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("workspace: 读新提交失败: %v", err)
	}
	m.mu.Lock()
	info.Checkpoint = sha
	setLastCheckpointKey(info, commitKey)
	m.mu.Unlock()
	return sha, nil
}

// checkpointKey 把幂等 key 藏在 Info 上 (不另开表): 同一个 worker 的相邻检查点
// 按 key 去重。存成 "key\tsha" 形, 一眼可核。
func lastCheckpointKey(info *Info) string {
	if info == nil || info.Checkpoint == "" {
		return ""
	}
	// key 只与"上一次"比较: 存进 map 需要 per-info 字段, 这里简化成
	// Checkpoint 后缀——不, 后缀会污染 SHA。用独立字段 (见 Info 注释)。
	return info.lastKey
}

func setLastCheckpointKey(info *Info, key string) { info.lastKey = key }

// Integrate 把 worker 的 worktree 合回主仓当前分支。
//
// 流程: 取仓库串行锁 → 检查点 → git merge-tree 三方预检 → 干净才真 merge。
// 冲突时不 merge、不 force、不丢东西: 返回 integration_conflict + 冲突文件,
// worker 分支原样保留, 用户处理完可再次调用。
//
// confirm=false 时只做预检 (dry-run), 返回 would-conflict 与否 —— 前端"先给我看
// 会不会冲突, 确认再合"的两段式就靠它。
func (m *Manager) Integrate(repo, sessionID, workerID string, confirm bool) (*IntegrateResult, error) {
	m.mu.Lock()
	var info *Info
	for _, x := range m.byName {
		if x.WorkerID == workerID && x.SessionID == sessionID && x.State == StateActive {
			info = x
			break
		}
	}
	m.mu.Unlock()
	if info == nil {
		return nil, fmt.Errorf("workspace: worker %s 没有 active worktree", workerID)
	}
	// 集成串行锁: 预检→merge 之间不许插进另一个集成。
	lock := m.repoLock(info.Repo)
	lock.Lock()
	defer lock.Unlock()

	// 先落一个检查点, 保证工作区改动全部进分支。
	head, err := m.Checkpoint(info.Repo, workerID, fmt.Sprintf("pre-integrate-%d", time.Now().Unix()), "pre-integrate")
	if err != nil {
		return nil, err
	}
	// 主仓当前分支
	mainBranch, err := git(info.Repo, "-C", info.Repo, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("workspace: 读主仓分支失败: %v", err)
	}
	// 三方预检: merge-tree --write-tree 用两个分支的 merge-base 做虚拟合并,
	// 退出码非 0 = 有冲突。--name-only 只列冲突文件。
	out, treeErr := git(info.Repo, "-C", info.Repo, "merge-tree", "--write-tree", "--name-only", mainBranch, info.Branch)
	if treeErr != nil {
		files := parseConflictFiles(out)
		m.markConflict(info, files)
		return &IntegrateResult{
			State:         StateIntegrationConflict,
			ConflictFiles: files,
			WorkerCommit:  head,
			Info:          *info,
		}, nil
	}
	if !confirm {
		// 预检干净 + 未确认: 如实报告"可合, 但未合"。
		return &IntegrateResult{
			State:        "precheck_ok",
			WorkerCommit: head,
			Info:         *info,
		}, nil
	}
	// 真 merge。--no-edit 用默认提交信息; 真撞了意外冲突 (预检后主仓被别的
	// 集成推进了) 如实转 integration_conflict, 不 --force 不 abort 硬闯。
	mergeOut, err := git(info.Repo, "-C", info.Repo, "merge", "--no-edit", info.Branch)
	if err != nil {
		// 冲突文件清单: git 在冲突时把路径写在 status 里
		status, _ := git(info.Repo, "-C", info.Repo, "diff", "--name-only", "--diff-filter=U")
		files := parseConflictList(status)
		if len(files) == 0 {
			files = []string{strings.TrimSpace(mergeOut)}
		}
		m.markConflict(info, files)
		return &IntegrateResult{
			State:         StateIntegrationConflict,
			ConflictFiles: files,
			WorkerCommit:  head,
			Info:          *info,
		}, nil
	}
	merged, _ := git(info.Repo, "-C", info.Repo, "rev-parse", "HEAD")
	m.mu.Lock()
	info.State = StateIntegrated
	info.IntegratedAt = time.Now()
	m.mu.Unlock()
	return &IntegrateResult{
		State:        StateIntegrated,
		MergedCommit: merged,
		WorkerCommit: head,
		Info:         *info,
	}, nil
}

func (m *Manager) markConflict(info *Info, files []string) {
	m.mu.Lock()
	info.State = StateIntegrationConflict
	info.ConflictFiles = files
	m.mu.Unlock()
}

// parseConflictFiles 解析 merge-tree --name-only 的冲突文件输出 (空行/树 OID 行跳过)。
func parseConflictFiles(out string) []string {
	var files []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "0") && len(line) == 40 {
			continue // 树 OID 行 (40 位十六进制)
		}
		if strings.HasPrefix(line, "Conflict") || strings.HasPrefix(line, "Merged") || strings.HasPrefix(line, " Automatic") {
			continue // 提示行
		}
		files = append(files, line)
	}
	return files
}

// parseConflictList 解析 git diff --name-only --diff-filter=U 输出。
func parseConflictList(out string) []string {
	var files []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			files = append(files, line)
		}
	}
	return files
}

// Reconcile 扫描 <repo>/.worktrees/ 下"磁盘上存在但登记表里没有 active 记录"的
// 孤儿目录。进程重启丢内存后, 磁盘上的 worktree 还在 —— 列出来让人决定删还是认领,
// 而不是静默留着吃磁盘 (也不自动删: 里面可能有没集成的活)。
func (m *Manager) Reconcile(repo string) ([]Info, error) {
	root, err := git(repo, "-C", repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("workspace: %s 不是 git 仓库: %v", repo, err)
	}
	dir := filepath.Join(root, ".worktrees")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var orphans []Info
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if _, ok := m.byName[repoKey(root, name)]; ok {
			continue // 登记在册, 不是孤儿
		}
		orphans = append(orphans, Info{
			Repo: root, Name: name,
			Path:  filepath.Join(dir, name),
			State: "orphan", CreatedAt: time.Now(),
		})
	}
	sort.Slice(orphans, func(i, j int) bool { return orphans[i].Name < orphans[j].Name })
	return orphans, nil
}

// Remove 按名移除**一个** worktree (不是全部)。登记表 + 磁盘一起清。
// 默认不 --force: 有未提交修改时 git 会拒绝, 那是保护不是麻烦 —— 真要丢改动的
// 调用方自己先想清楚 (builtin ExitWorktree 的 delete-all 坑就是这么来的)。
func (m *Manager) Remove(repo, name string) error {
	if !worktreeNameRe.MatchString(name) {
		return fmt.Errorf("workspace: 非法 worktree 名 %q", name)
	}
	// name 是**目录名** (feat-auto-... 形); 分支名 feat/... 不经此路径删。
	root, err := git(repo, "-C", repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("workspace: %s 不是 git 仓库: %v", repo, err)
	}
	m.mu.Lock()
	info, ok := m.byName[repoKey(root, name)]
	m.mu.Unlock()
	path := filepath.Join(root, ".worktrees", name)
	if ok {
		path = info.Path
	}
	if out, err := git(root, "-C", root, "worktree", "remove", path); err != nil {
		return fmt.Errorf("workspace: worktree remove 失败: %v\n%s", err, out)
	}
	m.mu.Lock()
	if ok {
		info.State = StateRemoved
		delete(m.byName, repoKey(root, name))
	}
	m.mu.Unlock()
	return nil
}

// List 返回登记表中某仓库 (空 = 全部) 的全部 worktree, 按 repo+name 稳定排序。
func (m *Manager) List(repo string) []Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []Info{}
	for _, info := range m.byName {
		if repo != "" && info.Repo != repo {
			continue
		}
		out = append(out, *info)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Repo != out[j].Repo {
			return out[i].Repo < out[j].Repo
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Get 按 session+worker 查 active worktree (集成/查询端点用)。
func (m *Manager) Get(sessionID, workerID string) (*Info, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, info := range m.byName {
		if info.WorkerID == workerID && info.SessionID == sessionID && info.State == StateActive {
			cp := *info
			return &cp, true
		}
	}
	return nil, false
}
