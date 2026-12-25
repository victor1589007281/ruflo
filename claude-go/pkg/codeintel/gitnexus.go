// gitnexus.go — GitNexus CLI 薄包装。
//
// 所有方法均为 exec 调用，零自定义逻辑。
package codeintel

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// GitNexus GitNexus CLI 包装器。
type GitNexus struct {
	RepoPath     string
	IndexBaseDir string
	MaxHeapMB    int           // Node.js V8 最大堆内存（MB），0 表示使用 GitNexus 默认值
	IndexTimeout time.Duration // analyze 执行超时，0 表示默认 2h
	// Force 强制全量重建 (gitnexus analyze --force --index-only): 清理损坏的
	// 本地图库 / FTS 索引 (如 invalid UTF-8、增量写回不一致、WAL 恢复半写)。
	Force bool
	paths *ToolPaths
}

// NewGitNexus 创建 GitNexus 包装器。
func NewGitNexus(repoPath string) *GitNexus {
	return &GitNexus{RepoPath: repoPath}
}

// ensurePaths 惰性发现并缓存 GitNexus/Graphify 的工具路径。
func (g *GitNexus) ensurePaths() (*ToolPaths, error) {
	if g.paths != nil {
		return g.paths, nil
	}
	paths, err := DiscoverTools()
	if err != nil {
		return nil, err
	}
	g.paths = paths
	return paths, nil
}

// setupIndex 在配置了索引基目录时把仓库注册进 IndexManager; 未配置或管理器不可用则跳过。
func (g *GitNexus) setupIndex() error {
	if g.IndexBaseDir == "" {
		return nil
	}
	im := NewIndexManager(g.IndexBaseDir)
	if im == nil {
		return nil
	}
	_, _, err := im.SetupRepoIndex(g.RepoPath)
	return err
}

// Analyze 执行 gitnexus analyze（全量索引）。
func (g *GitNexus) Analyze() (*QueryResult, error) {
	return g.AnalyzeContext(context.Background())
}

// AnalyzeContext 同 Analyze，但允许上游 ctx 取消中断 analyze 子进程。
func (g *GitNexus) AnalyzeContext(ctx context.Context) (*QueryResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := g.setupIndex(); err != nil {
		return nil, fmt.Errorf("setup index: %w", err)
	}
	paths, err := g.ensurePaths()
	if err != nil {
		return nil, err
	}
	start := time.Now()

	var env []string
	if g.MaxHeapMB > 0 {
		nodeOpts := os.Getenv("NODE_OPTIONS")
		if nodeOpts != "" {
			nodeOpts += " "
		}
		nodeOpts += fmt.Sprintf("--max-old-space-size=%d", g.MaxHeapMB)
		env = append(env, "NODE_OPTIONS="+nodeOpts)
	}
	env = append(env,
		"GITNEXUS_WORKER_POOL_SIZE=32",
		"GITNEXUS_CHUNK_BYTE_BUDGET=8388608",
		"GITNEXUS_PARSE_CHUNK_CONCURRENCY=4",
	)

	timeout := g.IndexTimeout
	if timeout <= 0 {
		timeout = 2 * time.Hour
	}
	args := []string{paths.GitNexusPath, "analyze"}
	if g.Force {
		args = append(args, "--force")
	}
	args = append(args, "--index-only", "--worker-timeout", "60", ".")
	stdout, stderr, err := runWithTimeoutEnvContext(ctx, g.RepoPath, timeout, env, paths.NodePath, args...)
	combined := append(stderr, '\n')
	combined = append(combined, stdout...)
	if err != nil {
		return wrapError("gitnexus_analyze", combined, execError("gitnexus", err, stderr), start), nil
	}
	return wrapResult("gitnexus_analyze", filterJSONOutput(combined), start), nil
}

// Status 执行 gitnexus status。
func (g *GitNexus) Status() (*QueryResult, error) {
	paths, err := g.ensurePaths()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	stdout, stderr, err := runTool(g.RepoPath, paths.NodePath, paths.GitNexusPath, "status")
	combined := append(stderr, '\n')
	combined = append(combined, stdout...)
	if err != nil {
		return wrapError("gitnexus_status", combined, execError("gitnexus", err, stderr), start), nil
	}
	return wrapResult("gitnexus_status", filterJSONOutput(combined), start), nil
}

// Query 执行 gitnexus query <search_query>。
func (g *GitNexus) Query(q string) (*QueryResult, error) {
	paths, err := g.ensurePaths()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	stdout, stderr, err := runTool(g.RepoPath, paths.NodePath, paths.GitNexusPath, "query", q, "--repo", g.RepoPath)
	combined := append(stderr, '\n')
	combined = append(combined, stdout...)
	if err != nil {
		return wrapError("gitnexus_query", combined, execError("gitnexus", err, stderr), start), nil
	}
	return wrapResult("gitnexus_query", filterJSONOutput(combined), start), nil
}

// Context 执行 gitnexus context <name>。
//
// ★ 必须带 --repo：全局注册表里有多台仓库（本机 47 个）时，不带 --repo 的
// `context` 会直接抛 "Multiple repositories indexed. Specify which one with the
// "repo" parameter." 并以非零码退出 —— 而 Engine 把非零码当成 "gitnexus miss"，
// 静默降级到 Native 的 `rg` 文本搜索。症状是每次查询都 engine=native_*，
// 看起来"查到了"（文本命中），实际上**调用的图一次都没用上**。
// --repo 接受绝对路径（local-backend.resolveRepoFromCache 的 looksLikePath 分支），
// 所以这里不需要先把路径映射成显示名。
func (g *GitNexus) Context(name string) (*QueryResult, error) {
	return g.ContextWithFile(name, "")
}

// ContextWithFile 同 Context，但在同名符号跨文件歧义时用 -f 指定文件。
// 注意：gitnexus 的 -f 是"消歧义"而不是"按文件列大纲" —— 它只会挑该文件里的那个
// 同名符号，不会返回整份文件的结构。
func (g *GitNexus) ContextWithFile(name, filePath string) (*QueryResult, error) {
	paths, err := g.ensurePaths()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	args := []string{"context", name, "--repo", g.RepoPath}
	if filePath != "" {
		args = append(args, "-f", filePath)
	}
	argv := append([]string{paths.GitNexusPath}, args...)
	stdout, stderr, err := runTool(g.RepoPath, paths.NodePath, argv...)
	combined := append(stderr, '\n')
	combined = append(combined, stdout...)
	if err != nil {
		return wrapError("gitnexus_context", combined, execError("gitnexus", err, stderr), start), nil
	}
	return wrapResult("gitnexus_context", filterJSONOutput(combined), start), nil
}

// Impact 执行 gitnexus impact <target>（使用 CLI 默认深度）。
func (g *GitNexus) Impact(target string) (*QueryResult, error) {
	return g.ImpactWithDepth(target, 0)
}

// ImpactWithDepth 执行 gitnexus impact <target>，depth > 0 时传 --depth <n>（CLI 默认 3）。
func (g *GitNexus) ImpactWithDepth(target string, depth int) (*QueryResult, error) {
	paths, err := g.ensurePaths()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	argv := buildGitNexusImpactArgs(paths.GitNexusPath, g.RepoPath, target, depth)
	stdout, stderr, err := runTool(g.RepoPath, paths.NodePath, argv...)
	combined := append(stderr, '\n')
	combined = append(combined, stdout...)
	if err != nil {
		return wrapError("gitnexus_impact", combined, execError("gitnexus", err, stderr), start), nil
	}
	return wrapResult("gitnexus_impact", filterJSONOutput(combined), start), nil
}

// buildGitNexusImpactArgs 构造 gitnexus impact 的完整 argv（node 后的参数从 CLI 入口开始）。
func buildGitNexusImpactArgs(gitNexusPath, repoPath, target string, depth int) []string {
	argv := []string{gitNexusPath, "impact", target, "--repo", repoPath}
	if depth > 0 {
		argv = append(argv, "--depth", strconv.Itoa(depth))
	}
	return argv
}

// DetectChanges 执行 gitnexus detect-changes。
func (g *GitNexus) DetectChanges() (*QueryResult, error) {
	paths, err := g.ensurePaths()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	stdout, stderr, err := runTool(g.RepoPath, paths.NodePath, paths.GitNexusPath, "detect-changes", "--repo", g.RepoPath)
	combined := append(stderr, '\n')
	combined = append(combined, stdout...)
	if err != nil {
		return wrapError("gitnexus_detect_changes", combined, execError("gitnexus", err, stderr), start), nil
	}
	return wrapResult("gitnexus_detect_changes", filterJSONOutput(combined), start), nil
}

// List 执行 gitnexus list（列出所有索引仓库）。
func (g *GitNexus) List() (*QueryResult, error) {
	paths, err := g.ensurePaths()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	stdout, stderr, err := runTool(g.RepoPath, paths.NodePath, paths.GitNexusPath, "list")
	combined := append(stderr, '\n')
	combined = append(combined, stdout...)
	if err != nil {
		return wrapError("gitnexus_list", combined, execError("gitnexus", err, stderr), start), nil
	}
	return wrapResult("gitnexus_list", filterJSONOutput(combined), start), nil
}

// Cypher 执行原始 Cypher 查询（gitnexus cypher）。
func (g *GitNexus) Cypher(query string) (*QueryResult, error) {
	paths, err := g.ensurePaths()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	stdout, stderr, err := runTool(g.RepoPath, paths.NodePath, paths.GitNexusPath, "cypher", query)
	combined := append(stderr, '\n')
	combined = append(combined, stdout...)
	if err != nil {
		return wrapError("gitnexus_cypher", combined, execError("gitnexus", err, stderr), start), nil
	}
	return wrapResult("gitnexus_cypher", filterJSONOutput(combined), start), nil
}

// gitnexusIndexedFrom 从一次 GitNexus.Status() 结果推断是否已索引。
// GitNexus.Status() 经 wrapResult/tryParseJSON 后结果形如
// {"output": "...仓库: X\n索引提交: abc\n状态: ✅ 已是最新..."}（CLI 报错时经
// wrapError 含 "error" 键）。老逻辑读取并不存在的 "Status" 键 → 恒 false，
// 只因此前 Status 路径从不调用它才未暴露。这里改为解析权威的 CLI 文本。
// 抽为独立函数，使各状态入口共用同一判定，避免重复解析。
func gitnexusIndexedFrom(qr *QueryResult, err error) bool {
	if err != nil || qr == nil {
		return false
	}
	m, ok := qr.Results.(map[string]interface{})
	if !ok {
		return false
	}
	if _, isErr := m["error"]; isErr { // wrapError：CLI 报错 → 视为未索引
		return false
	}
	out, _ := m["output"].(string)
	if out == "" {
		return false
	}
	for _, neg := range []string{"未索引", "尚未索引", "未建立索引", "not indexed"} {
		if strings.Contains(out, neg) {
			return false
		}
	}
	// 已索引判据：状态行含索引提交或"已是最新/需要更新"（后者=已索引但需增量更新）。
	// 同时匹配英文输出（gitnexus CLI 随版本在中/英之间变动，实测最新版输出
	// "Status: ✅ up-to-date" / "Indexed commit:"，纯中文匹配会误判未索引）。
	return strings.Contains(out, "索引提交") ||
		strings.Contains(out, "已是最新") ||
		strings.Contains(out, "需要更新") ||
		strings.Contains(out, "up-to-date") ||
		strings.Contains(out, "up to date") ||
		strings.Contains(out, "Indexed commit")
}

// IsIndexed 检查当前仓库是否已被 GitNexus 索引。
func (g *GitNexus) IsIndexed() bool {
	return gitnexusIndexedFrom(g.Status())
}

// Navigate 符号导航（alias to Context）。
func (g *GitNexus) Navigate(branchName string, q NavigateQuery) (*QueryResult, error) {
	return g.ContextWithFile(q.Symbol, q.FilePath)
}

// FindRefs 图谱引用上下文（gitnexus context，含 incoming/outgoing 调用边）。
// 完整的 find_refs 工具契约（图谱上下文 + textMatches 源码文本引用）在 Engine.FindRefs 组合。
func (g *GitNexus) FindRefs(branchName string, q NavigateQuery) (*QueryResult, error) {
	return g.ContextWithFile(q.Symbol, q.FilePath)
}

// CrossShard 跨片查询（alias to Query）。
func (g *GitNexus) CrossShard(branchName string, q CrossShardQuery) (*QueryResult, error) {
	return g.Query(q.Symbol)
}

// ImpactQuery 影响分析（包装 ImpactWithDepth；target 优先于 file_path，接通 depth）。
func (g *GitNexus) ImpactQuery(branchName string, q ImpactQuery) (*QueryResult, error) {
	target := strings.TrimSpace(q.Target)
	if target == "" {
		target = strings.TrimSpace(q.FilePath)
	}
	return g.ImpactWithDepth(target, q.Depth)
}
