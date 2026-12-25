// query.go — 查询路由器（v3.1）。
//
// 路由策略：
//  1. 优先调用 GitNexus / Graphify CLI（外部索引）
//  2. 缓存最近 60s 的查询结果（避免重复 exec）
//  3. GitNexus 返回 ambiguous / not_found → 自动降级到 Native 兜底
//  4. Graphify 返回空结果 → 提示用户可能未索引
package codeintel

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ErrEmptyQueryTarget 表示结构性查询缺少目标（symbol；impact 用 target 或 file_path）。
//
// 为什么必须报错而不是"查不到"：空目标会一路走到 Native 兜底，变成
// `rg -w <empty> <repo>` —— 它匹配**全仓每一行**。实测 agentDB 的 `find_refs` 带空
// symbol 返回 `count: 21100`、首条是 `deploy/build-and-load.sh:1` 的 shebang，
// 与查询意图零关系。调用方（模型）拿到的是一个"成功"的超大结果集，会把噪声
// 当结论写进报告；而参数拼错（例如 JSON 里写成 `query` 而不是 `symbol`）本该
// 立刻可见。空目标属于**参数错**，不是**没找到**。
var ErrEmptyQueryTarget = errors.New("codeintel: empty query target (need symbol; impact needs target symbol or file_path)")

// requireQueryTarget 校验结构性查询的目标非空，并把查询类型带进错误文本。
func requireQueryTarget(queryType, field, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%w: query_type=%s missing %s", ErrEmptyQueryTarget, queryType, field)
	}
	return nil
}

// ValidateQueryTarget 按 query_type 校验必填目标（symbol / file_path / target_symbol）。
//
// 两个 MCP 入口（内置工具的 Call 与 HTTP JSON-RPC 的 toolQuery）都在分派前调它 ——
// 它们各自把 `symbol` 解成不同字段名，靠引擎层守只能拿到"已进兜底"的错。
// 不需要目标的类型（communities / god_nodes / surprises）直通。
// impact 若只传了 target 参数，请调 ValidateQueryTargetExt。
func ValidateQueryTarget(queryType, symbol, filePath, targetSymbol string) error {
	return ValidateQueryTargetExt(queryType, symbol, filePath, targetSymbol, "")
}

// ValidateQueryTargetExt 同 ValidateQueryTarget，额外支持 impact 的 target 参数（优先级 target > file_path）。
func ValidateQueryTargetExt(queryType, symbol, filePath, targetSymbol, impactTarget string) error {
	switch queryType {
	case "navigate", "find_refs", "cross_shard", "query", "explain", "semantic":
		return requireQueryTarget(queryType, "symbol", symbol)
	case "impact":
		if strings.TrimSpace(impactTarget) != "" {
			return nil
		}
		return requireQueryTarget(queryType, "file_path (or target symbol)", filePath)
	case "path":
		if err := requireQueryTarget(queryType, "symbol", symbol); err != nil {
			return err
		}
		return requireQueryTarget(queryType, "target_symbol", targetSymbol)
	}
	return nil
}

// Engine 查询路由器。
type Engine struct {
	repoPath         string
	GitNexus         *GitNexus
	Graphify         *Graphify
	GraphifyNoLLM    *GraphifyNoLLM
	Native           *NativeEngine
	Store            *Store
	cache            *queryCache
	vectorCache      *VectorCache
	metrics          *MetricsCollector
	globalIndex      *GlobalIndex
	repoID           string
	incrementalMgr   *IncrementalIndexManager
	implicitFeedback *ImplicitFeedbackCollector
}

// NewEngine 创建查询路由器。
func NewEngine(repoPath string) *Engine {
	return &Engine{
		repoPath:      repoPath,
		GitNexus:      NewGitNexus(repoPath),
		Graphify:      NewGraphify(repoPath),
		GraphifyNoLLM: NewGraphifyNoLLM(repoPath),
		Native:        NewNativeEngine(repoPath),
		Store:         NewStore(repoPath),
		cache:         newQueryCache(60 * time.Second),
		vectorCache:   NewVectorCache(repoPath),
		metrics:       NewMetricsCollector(repoPath),
	}
}

// SetGlobalIndex 绑定全局索引管理器，用于查询前 readiness 检查。
func (e *Engine) SetGlobalIndex(gi *GlobalIndex, repoID string) {
	e.globalIndex = gi
	e.repoID = repoID
}

// SetIncrementalManager 绑定增量索引管理器。
func (e *Engine) SetIncrementalManager(mgr *IncrementalIndexManager) {
	e.incrementalMgr = mgr
}

// SetImplicitFeedbackCollector 绑定隐式反馈采集器。
func (e *Engine) SetImplicitFeedbackCollector(collector *ImplicitFeedbackCollector) {
	e.implicitFeedback = collector
}

// Navigate 符号导航 → GitNexus context → Native 兜底。
func (e *Engine) Navigate(branchName string, q NavigateQuery) (*QueryResult, error) {
	start := time.Now()
	if err := requireQueryTarget("navigate", "symbol", q.Symbol); err != nil {
		e.recordQuery("navigate", "gitnexus", nil, err, false, time.Since(start).Milliseconds())
		return nil, err
	}
	qr, err := e.GitNexus.Navigate(branchName, q)
	fallback := false
	if err != nil || isEmptyResult(qr) {
		qr, err = e.Native.FallbackSearch(q.Symbol)
		fallback = true
	} else if isGitNexusMiss(qr) {
		qr, err = e.Native.FallbackSearch(q.Symbol)
		fallback = true
	}
	e.recordQuery("navigate", "gitnexus", qr, err, fallback, time.Since(start).Milliseconds())
	return qr, err
}

// Impact 影响分析 → GitNexus impact（支持 target 参数与 depth）→ 带标记的 Native 兜底。
//
// 绝不静默假成功：gitnexus 返回 error / risk=UNKNOWN / target=null / status=not_found
// 都会被识别为 miss，走 Native 文本兜底并显式标注 isFallback=true、warning、found 与
// 提示（文件路径需先查符号名）；不会把 {"impactedCount":0,"risk":"UNKNOWN"} 原样当成功返回。
func (e *Engine) Impact(branchName string, q ImpactQuery) (*QueryResult, error) {
	start := time.Now()
	target := strings.TrimSpace(q.Target)
	if target == "" {
		target = strings.TrimSpace(q.FilePath)
	}
	if err := requireQueryTarget("impact", "target (or file_path)", target); err != nil {
		e.recordQuery("impact", "gitnexus", nil, err, false, time.Since(start).Milliseconds())
		return nil, err
	}
	gnQR, gnErr := e.GitNexus.ImpactQuery(branchName, ImpactQuery{Target: target, FilePath: target, Depth: q.Depth})
	qr := gnQR
	fallback := false
	if gnErr != nil || isEmptyResult(gnQR) || isImpactNotFound(gnQR) {
		fallback = true
		isFileTarget := looksLikeSourceFilePath(e.repoPath, target)
		fallbackSym := target
		if isFileTarget {
			base := filepath.Base(strings.ReplaceAll(target, "\\", "/"))
			fallbackSym = strings.TrimSuffix(base, filepath.Ext(base))
		}
		fbQR, fbErr := e.Native.FallbackSearch(fallbackSym)
		qr = fbQR
		if fbErr != nil || qr == nil {
			e.recordQuery("impact", "native_fallback", qr, fbErr, true, time.Since(start).Milliseconds())
			if fbErr != nil {
				return nil, fmt.Errorf("impact fallback failed for target %q: %w", target, fbErr)
			}
			return nil, fmt.Errorf("impact target %q not found in graph and native fallback returned no result", target)
		}
		if m, ok := qr.Results.(map[string]interface{}); ok {
			found := nativeFallbackHasMatches(m)
			m["target"] = target
			m["queriedTarget"] = target
			m["isFallback"] = true
			m["engine"] = "native_fallback"
			m["warning"] = nativeFallbackWarning
			m["found"] = found
			if isFileTarget {
				m["impactHint"] = fmt.Sprintf("未找到目标符号 %q（传入值疑似文件路径）；impact 的 target 需填符号名而非文件路径；如果目标是文件请先用 navigate/context 查文件内符号。当前返回文件名主干 %q 的文本兜底结果，非图谱影响面。", target, fallbackSym)
			} else {
				m["impactHint"] = fmt.Sprintf("未找到目标符号 %q 的图谱影响面；当前返回文本正则兜底（isFallback=true），非图谱调用边。请确认符号拼写或先用 navigate 定位。", target)
			}
			if gnErr != nil {
				m["gitnexusError"] = gnErr.Error()
			} else if gm, ok := gnQR.Results.(map[string]interface{}); ok {
				if es, ok := gm["error"].(string); ok && es != "" {
					m["gitnexusError"] = es
				} else if st, ok := gm["status"].(string); ok {
					m["gitnexusStatus"] = st
				}
			}
			qr.QueryType = "impact"
			qr.Tokens = len(mustJSON(qr.Results)) / 4
		}
		e.recordQuery("impact", "native_fallback", qr, nil, true, time.Since(start).Milliseconds())
		return qr, nil
	}
	if qr != nil {
		qr.QueryType = "impact"
	}
	e.recordQuery("impact", "gitnexus", qr, gnErr, fallback, time.Since(start).Milliseconds())
	return qr, gnErr
}

// isImpactNotFound 判断 impact 结果是否是"未找到目标 / 执行失败"的假 0 影响结果。
// ambiguous 且有 candidates 时保留候选供调用方消歧，不算 miss。
func isImpactNotFound(qr *QueryResult) bool {
	if isGitNexusMiss(qr) {
		return true
	}
	if m, ok := qr.Results.(map[string]interface{}); ok {
		if st, _ := m["status"].(string); strings.EqualFold(st, "ambiguous") {
			return false
		}
		if risk, _ := m["risk"].(string); strings.EqualFold(risk, "UNKNOWN") {
			return true
		}
	}
	return false
}

func nativeFallbackHasMatches(m map[string]interface{}) bool {
	countIn := func(v interface{}) int {
		switch sub := v.(type) {
		case map[string]interface{}:
			switch c := sub["count"].(type) {
			case int:
				return c
			case float64:
				return int(c)
			}
		}
		return 0
	}
	return countIn(m["references"]) > 0 || countIn(m["definitions"]) > 0
}

// looksLikeSourceFilePath 判断传入的 impact 目标是否像文件路径而非符号名。
func looksLikeSourceFilePath(repoPath, s string) bool {
	if s == "" || strings.HasSuffix(s, "/") {
		return false
	}
	ext := strings.ToLower(filepath.Ext(s))
	switch ext {
	case ".go", ".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".py", ".rs", ".java",
		".c", ".cc", ".cpp", ".h", ".hpp", ".cs", ".rb", ".php", ".swift", ".kt", ".vue":
		return true
	}
	if repoPath != "" && (strings.ContainsAny(s, "/\\")) {
		if st, err := os.Stat(filepath.Join(repoPath, s)); err == nil && !st.IsDir() {
			return true
		}
	}
	return false
}

// FindRefs 符号引用 → GitNexus context 图谱调用上下文 + Native textMatches 文本引用列表；
// 图谱未命中时整体降级到 Native.FindReferences（isFallback=true + warning + textMatches）。
func (e *Engine) FindRefs(branchName string, q NavigateQuery) (*QueryResult, error) {
	start := time.Now()
	if err := requireQueryTarget("find_refs", "symbol", q.Symbol); err != nil {
		e.recordQuery("find_refs", "gitnexus", nil, err, false, time.Since(start).Milliseconds())
		return nil, err
	}
	graphQR, graphErr := e.GitNexus.FindRefs(branchName, q)
	refQR, refErr := e.Native.FindReferences(q.Symbol, findRefsTextMatchLimit)
	textMatches := extractTextMatches(refQR, findRefsTextMatchLimit)

	graphOK := graphErr == nil && !isEmptyResult(graphQR) && !isGitNexusMiss(graphQR)
	if graphOK {
		if m, ok := graphQR.Results.(map[string]interface{}); ok {
			out := copyStringMap(m)
			if _, hasEng := out["engine"]; !hasEng {
				out["engine"] = "gitnexus_context+native_references"
			}
			out["isFallback"] = false
			out["textMatches"] = textMatches
			out["textMatchCount"] = len(textMatches)
			out["textMatchLimit"] = findRefsTextMatchLimit
			out["summary"] = "symbol/incoming/outgoing 来自 GitNexus 图谱调用上下文（graph calls）；textMatches 来自源码整词文本引用检索（file/line/text），非图谱调用边，需结合上下文核实。"
			graphQR.Results = out
			graphQR.QueryType = "find_refs"
			graphQR.Tokens = len(mustJSON(out)) / 4
			e.recordQuery("find_refs", "gitnexus+native", graphQR, nil, false, time.Since(start).Milliseconds())
			return graphQR, nil
		}
	}

	if refErr != nil || refQR == nil {
		err := refErr
		if err == nil {
			err = graphErr
		}
		e.recordQuery("find_refs", "native_references", nil, err, true, time.Since(start).Milliseconds())
		return nil, fmt.Errorf("find_refs failed (graph miss and native references failed): %w", err)
	}
	out := map[string]interface{}{}
	if m, ok := refQR.Results.(map[string]interface{}); ok {
		out = copyStringMap(m)
	}
	out["symbol"] = q.Symbol
	out["isFallback"] = true
	out["engine"] = "native_references"
	out["warning"] = nativeFallbackWarning
	out["textMatches"] = textMatches
	out["textMatchCount"] = len(textMatches)
	out["textMatchLimit"] = findRefsTextMatchLimit
	out["graphContextFound"] = false
	out["summary"] = "GitNexus 图谱调用上下文未命中（graphContextFound=false）；textMatches/references 来自 Native 源码整词文本引用检索，非图谱调用关系，请结合文件上下文核实。"
	if graphErr != nil {
		out["graphError"] = graphErr.Error()
	} else if graphQR != nil {
		if gm, ok := graphQR.Results.(map[string]interface{}); ok {
			if s, ok := gm["status"].(string); ok {
				out["graphStatus"] = s
			}
			if s, ok := gm["error"].(string); ok {
				out["graphError"] = s
			}
		}
	}
	refQR.Results = out
	refQR.QueryType = "find_refs"
	refQR.Tokens = len(mustJSON(out)) / 4
	e.recordQuery("find_refs", "native_references", refQR, nil, true, time.Since(start).Milliseconds())
	return refQR, nil
}

const findRefsTextMatchLimit = 200

func extractTextMatches(refQR *QueryResult, limit int) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, 32)
	if refQR == nil || refQR.Results == nil {
		return out
	}
	m, ok := refQR.Results.(map[string]interface{})
	if !ok {
		return out
	}
	refs, ok := m["references"].([]map[string]interface{})
	if !ok {
		return out
	}
	for _, r := range refs {
		f, _ := r["file"].(string)
		if isBuildArtifactPath(f) {
			continue
		}
		content := r["content"]
		out = append(out, map[string]interface{}{
			"file":    f,
			"line":    r["line"],
			"text":    content,
			"content": content,
		})
		if len(out) >= limit {
			break
		}
	}
	return out
}

func copyStringMap(m map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(m)+8)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Communities 社区列表 → Graphify query。
func (e *Engine) Communities(branchName string, q CommunityQuery) (*QueryResult, error) {
	start := time.Now()
	qr, err := e.Graphify.Communities(branchName, q)
	e.recordQuery("communities", "graphify", qr, err, false, time.Since(start).Milliseconds())
	return qr, err
}

// GodNodes 高度数节点 → 直接读取 graphify-out/graph.json 做真实度数统计（GraphifyNoLLM）。
// 绝不再 fallback 去拼英文自然语言查询 "top N god nodes in ..."。
func (e *Engine) GodNodes(branchName, shardName string, topN int) (*QueryResult, error) {
	return e.GodNodesWithScope(branchName, shardName, "", topN)
}

// GodNodesWithScope 同 GodNodes，额外支持 language 过滤（如 go/ts/py）。
func (e *Engine) GodNodesWithScope(branchName, shardName, language string, topN int) (*QueryResult, error) {
	start := time.Now()
	graphPath := filepath.Join(e.repoPath, "graphify-out", "graph.json")
	if st, err := os.Stat(graphPath); err != nil || st.IsDir() {
		err := fmt.Errorf("graphify god_nodes: 未找到仓库 %s 的 graphify 图谱文件 %s；请先运行 code_intel_init 或 graphify update 构建图谱（god_nodes 不会回退到自然语言 BFS 查询）", e.repoPath, graphPath)
		e.recordQuery("god_nodes", "graphify_nollm", nil, err, false, time.Since(start).Milliseconds())
		return nil, err
	}
	gn := NewGraphifyNoLLM(e.repoPath)
	defer gn.Close()
	qr, err := gn.GodNodesWithFilter(topN, shardName, language)
	e.recordQuery("god_nodes", "graphify_nollm", qr, err, false, time.Since(start).Milliseconds())
	if err != nil {
		return nil, fmt.Errorf("graphify god_nodes 度数统计失败 (repo=%s, graph=%s): %w", e.repoPath, graphPath, err)
	}
	return qr, nil
}

// Path 最短路径 → Graphify path。
func (e *Engine) Path(branchName string, src, dst string) (*QueryResult, error) {
	start := time.Now()
	if err := requireQueryTarget("path", "symbol", src); err != nil {
		e.recordQuery("path", "graphify", nil, err, false, time.Since(start).Milliseconds())
		return nil, err
	}
	if err := requireQueryTarget("path", "target_symbol", dst); err != nil {
		e.recordQuery("path", "graphify", nil, err, false, time.Since(start).Milliseconds())
		return nil, err
	}
	qr, err := e.Graphify.Path(src, dst)
	e.recordQuery("path", "graphify", qr, err, false, time.Since(start).Milliseconds())
	return qr, err
}

// Surprises 异常边 → Graphify query。
func (e *Engine) Surprises(branchName, shardName string, topN int) (*QueryResult, error) {
	start := time.Now()
	qr, err := e.Graphify.Surprises(branchName, shardName, topN)
	e.recordQuery("surprises", "graphify", qr, err, false, time.Since(start).Milliseconds())
	return qr, err
}

// CrossShard 跨片查询 → GitNexus query → Native 兜底。
func (e *Engine) CrossShard(branchName string, q CrossShardQuery) (*QueryResult, error) {
	start := time.Now()
	if err := requireQueryTarget("cross_shard", "symbol", q.Symbol); err != nil {
		e.recordQuery("cross_shard", "gitnexus", nil, err, false, time.Since(start).Milliseconds())
		return nil, err
	}
	qr, err := e.GitNexus.CrossShard(branchName, q)
	fallback := false
	if err != nil || isEmptyResult(qr) || isGitNexusMiss(qr) {
		qr, err = e.Native.FindReferences(q.Symbol, 50)
		fallback = true
	}
	e.recordQuery("cross_shard", "gitnexus", qr, err, fallback, time.Since(start).Milliseconds())
	return qr, err
}

// Status 返回两个工具的状态汇总。
func (e *Engine) Status(branchName string) (*QueryResult, error) {
	start := time.Now()

	gnStatus, gnErr := e.GitNexus.Status()
	gnIndexed := gitnexusIndexedFrom(gnStatus, gnErr)
	gfIndexed := e.Graphify.IsIndexed()

	// 单一真相源 = live 索引器。历史上 Store.MarkGitNexusIndexed/MarkGraphifyIndexed
	// 从未被任何路径调用，且 state.*_indexed 除本函数外无人读取（纯展示用），
	// 故直接以 live 检查结果回填，消除 graphify_indexed(live) 与
	// state.graphify_indexed(旧值恒 false) 自相矛盾，令 CLIENT/API/MCP 三入口一致。
	state, _ := e.Store.LoadState()
	if state == nil {
		state = &RepoState{RepoPath: e.Store.RepoPath}
	}
	state.GitNexusIndexed = gnIndexed
	state.GraphifyIndexed = gfIndexed

	result := map[string]interface{}{
		"repo_path":        e.Store.RepoPath,
		"gitnexus_status":  safeResult(gnStatus),
		"gitnexus_error":   errString(gnErr),
		"gitnexus_indexed": gnIndexed,
		"graphify_indexed": gfIndexed,
		"state":            state,
	}
	content, _ := json.MarshalIndent(result, "", "  ")
	return &QueryResult{
		QueryType: "status",
		Results:   result,
		Tokens:    len(content) / 4,
		LatencyMs: time.Since(start).Milliseconds(),
	}, nil
}

// UnifiedQuery 统一查询入口。
func (e *Engine) UnifiedQuery(branchName string, q UnifiedQuery) (*QueryResult, error) {
	queryText := unifiedQueryText(q)

	// 隐式反馈：观察是否有重查行为
	if e.implicitFeedback != nil {
		e.implicitFeedback.ObserveQuery(queryText)
	}

	// L1: 精确查询缓存（TTL 60s）
	cacheKey := fmt.Sprintf("%s:%s:%s:%s:%s:%d", q.QueryType, q.Symbol, q.Target, q.FilePath, q.Shard, q.Depth)
	if cached := e.cache.get(cacheKey); cached != nil {
		if e.metrics != nil {
			e.metrics.RecordQuery(QueryMetrics{
				Timestamp: time.Now(),
				QueryType: q.QueryType,
				Engine:    "l1_cache",
				Success:   true,
				CacheHit:  true,
			})
		}
		return cached, nil
	}

	// L1.5: 全局索引 readiness 检查（引导降级）
	if e.globalIndex != nil && e.repoID != "" {
		readiness := e.globalIndex.CheckQueryReady(e.repoID, branchName)
		if !readiness.Ready {
			result := map[string]interface{}{
				"ready":         false,
				"repo_exists":   readiness.RepoExists,
				"branch_exists": readiness.BranchExists,
				"commit_match":  readiness.CommitMatch,
				"current_head":  readiness.CurrentHead,
				"indexed_head":  readiness.IndexedHead,
				"suggestion":    readiness.Suggestion,
			}
			content, _ := json.MarshalIndent(result, "", "  ")
			return &QueryResult{
				QueryType: q.QueryType,
				Results:   result,
				Tokens:    len(content) / 4,
				LatencyMs: 0,
			}, nil
		}
	}

	// L2: 语义相似缓存（向量相似度）
	if cached, hit := e.vectorCache.FindSimilar(queryText); hit {
		if e.metrics != nil {
			e.metrics.RecordQuery(QueryMetrics{
				Timestamp: time.Now(),
				QueryType: q.QueryType,
				Engine:    "l2_cache",
				Success:   true,
				CacheHit:  true,
			})
		}
		return cached, nil
	}

	var qr *QueryResult
	var err error

	switch q.QueryType {
	case QueryNavigate:
		qr, err = e.Navigate(branchName, NavigateQuery{Symbol: q.Symbol, Depth: q.Depth, Shard: q.Shard})
	case QueryImpact:
		qr, err = e.Impact(branchName, ImpactQuery{Target: q.Target, FilePath: q.FilePath, Depth: q.Depth})
	case QueryFindRefs:
		qr, err = e.FindRefs(branchName, NavigateQuery{Symbol: q.Symbol, Shard: q.Shard})
	case QueryCommunities:
		qr, err = e.Communities(branchName, CommunityQuery{Shard: q.Shard, TopN: q.TopN})
	case QueryGodNodes:
		qr, err = e.GodNodes(branchName, q.Shard, q.TopN)
	case QueryPath:
		qr, err = e.Path(branchName, q.Symbol, q.TargetSymbol)
	case QuerySurprises:
		qr, err = e.Surprises(branchName, q.Shard, q.TopN)
	case QueryCrossShard:
		qr, err = e.CrossShard(branchName, CrossShardQuery{Symbol: q.Symbol, TargetShard: q.TargetShard})
	case QueryStatus:
		qr, err = e.Status(branchName)
	default:
		return nil, fmt.Errorf("unknown query_type: %s", q.QueryType)
	}

	// 增量索引合并：如果分支有增量变更且查询符号受影响，尝试合并增量结果
	if err == nil && qr != nil && e.incrementalMgr != nil && e.repoID != "" {
		if delta, ok := e.incrementalMgr.GetDelta(e.repoID, branchName); ok && delta.IsSymbolAffected(q.Symbol) {
			// 重新查询当前 HEAD（增量），与基线结果合并
			var deltaQr *QueryResult
			var deltaErr error
			switch q.QueryType {
			case QueryNavigate:
				deltaQr, deltaErr = e.Navigate(branchName, NavigateQuery{Symbol: q.Symbol, Depth: q.Depth, Shard: q.Shard})
			case QueryFindRefs:
				deltaQr, deltaErr = e.FindRefs(branchName, NavigateQuery{Symbol: q.Symbol, Shard: q.Shard})
			case QueryImpact:
				deltaQr, deltaErr = e.Impact(branchName, ImpactQuery{Target: q.Target, FilePath: q.FilePath, Depth: q.Depth})
			}
			if deltaErr == nil && deltaQr != nil {
				qr = MergeWithBaseline(qr, deltaQr)
			}
		}
	}

	if err == nil && qr != nil {
		e.cache.set(cacheKey, qr)
		e.vectorCache.Store(queryText, qr)
	}

	// 隐式反馈：记录本次查询，启动超时观察
	//
	// 注意: 这里的 cacheHit 是在上面 e.cache.set(cacheKey, qr) **之后**读的, 因此对本
	// 分支而言它恒为 true —— 真正"本次是否命中缓存"在 L1 那段就已经判过了。要修正得把
	// 那次判定的结果带到此处, 而不是回读缓存。
	if e.implicitFeedback != nil {
		cacheHit := e.cache.get(cacheKey) != nil
		e.implicitFeedback.TrackQuery(queryText, cacheHit)
	}

	return qr, err
}

// RecordFeedback 记录用户对查询结果的反馈，用于 VectorCache 阈值自校准。
// 由外部 Tool / MCP handler 在获取用户反馈后调用。
func (e *Engine) RecordFeedback(queryText string, hit bool, rating int, clicked, resent bool) {
	if e.vectorCache != nil {
		e.vectorCache.RecordFeedback(queryText, hit, rating, clicked, resent)
	}
}

// unifiedQueryText 将 UnifiedQuery 转换为用于语义缓存的查询文本。
func unifiedQueryText(q UnifiedQuery) string {
	parts := []string{q.QueryType, q.Symbol, q.Target, q.FilePath, q.Shard, q.TargetSymbol, q.TargetShard}
	var nonEmpty []string
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	return strings.Join(nonEmpty, " ")
}

// ============================================================================
// 降级判断
// ============================================================================

// isEmptyResult 判断查询结果是否为空 (nil 或 Results 为 nil), 是降级到 Native 的第一道判据。
func isEmptyResult(qr *QueryResult) bool {
	if qr == nil || qr.Results == nil {
		return true
	}
	return false
}

// isGitNexusMiss 判断 GitNexus 的返回是否应视为"没找到"从而降级到 Native 兜底。
//
// 算法解读：
//
//	原理：区分三种返回 —— not_found (真没找到) / ambiguous (找到多个候选, 需消歧) /
//	      正常结果。前者与"ambiguous 但一个候选都没有"都要降级到 Native 兜底查询;
//	      而 ambiguous **且有**候选时不能降级, 因为 GitNexus 的候选比 Native 的模糊
//	      匹配更精确, 丢掉它等于用更差的结果覆盖更好的结果。
//	关键不变量：只有"确实没有可用信息"才返回 true —— 误判为 miss 会多跑一次 Native
//	      查询 (浪费但不致命), 误判为 hit 则会把一个空/歧义结果当成答案交给上层。
//	      因此这里的默认方向是**不降级**, 只在能确证无信息时才降级。
//	代价与边界：靠 map[string]interface{} 的类型断言解析候选, 只认 []interface{} 与
//	      []map[string]interface{} 两种形态; 其它形态 (如 [][]string) 会落进"无候选"
//	      分支被当成 miss。末尾那段"没有 symbol/target/candidates 字段才视为 miss"是
//	      兜底: 一个只有 status 的 map 会被判为 miss。
//	设计权衡：没有按 status 做白名单 (只放行 "ok"), 因为 GitNexus 各子命令的 status
//	      取值并不统一 —— 白名单会把新出现的合法状态一并误杀成 miss。
func isGitNexusMiss(qr *QueryResult) bool {
	if qr == nil || qr.Results == nil {
		return true
	}
	m, ok := qr.Results.(map[string]interface{})
	if !ok {
		return false
	}
	// GitNexus context/status/impact 返回的 miss 标记
	if status, ok := m["status"].(string); ok {
		if status == "not_found" || status == "error" {
			return true
		}
		// ambiguous 但 candidates 非空 → 保留 GitNexus 结果（比 Native 更精确）
		if status == "ambiguous" {
			if cands, ok := m["candidates"].([]interface{}); ok && len(cands) > 0 {
				return false
			}
			if cands, ok := m["candidates"].([]map[string]interface{}); ok && len(cands) > 0 {
				return false
			}
			return true // ambiguous 但无 candidates，降级到 Native
		}
	}
	// wrapError（CLI 非零退出）或 gitnexus impact 的 {"error":"Target ... not found",...}：
	// 带有 error 字段一律视为未成功命中，不能因为有 target 键就当成功返回。
	if errVal, hasErr := m["error"]; hasErr && errVal != nil {
		if s, isStr := errVal.(string); !isStr || strings.TrimSpace(s) != "" {
			return true
		}
	}
	// target 键存在但值为 null（gitnexus 某些失败路径会返回 "target": null）也视为 miss。
	if targetVal, hasTarget := m["target"]; hasTarget && targetVal == nil {
		return true
	}
	// impact 的 risk=UNKNOWN 且无候选时属于失败/未命中（risk 字段只出现在 impact 结果里）。
	if risk, ok := m["risk"].(string); ok && strings.EqualFold(risk, "UNKNOWN") {
		if ic, hasIC := m["impactedCount"]; !hasIC || ic == nil {
			return true
		}
		switch c := m["impactedCount"].(type) {
		case int:
			if c == 0 {
				return true
			}
		case float64:
			if c == 0 {
				return true
			}
		}
	}
	// 没有 symbol/target/candidates 字段才视为 miss
	if _, ok := m["symbol"]; !ok {
		if targetVal, ok := m["target"]; !ok || targetVal == nil {
			if _, ok := m["candidates"]; !ok {
				return true
			}
		}
	}
	return false
}

// ============================================================================
// 简单内存缓存（TTL）
// ============================================================================

type cacheEntry struct {
	result    *QueryResult
	expiresAt time.Time
}

type queryCache struct {
	ttl     time.Duration
	entries map[string]*cacheEntry
}

// newQueryCache 创建带 TTL 的查询结果缓存 (条目在读取时惰性过期)。
func newQueryCache(ttl time.Duration) *queryCache {
	return &queryCache{
		ttl:     ttl,
		entries: make(map[string]*cacheEntry),
	}
}

// get 按 key 取缓存结果; 已过期则就地删除并返回 nil。
//
// 注意: 过期是**惰性**的 —— 只有被再次读取的键才会被清理, 再没被查询过的键会一直
// 留在 entries 里 (map 没有容量上限, 也没有后台清理)。键由 query_type/symbol/
// file_path/shard 拼成, 基数随查询过的符号数增长。
// 注意: entries 是无锁 map, 而 Engine 的查询入口可被多个 handler 并发调用。
func (c *queryCache) get(key string) *QueryResult {
	ent, ok := c.entries[key]
	if !ok {
		return nil
	}
	if time.Now().After(ent.expiresAt) {
		delete(c.entries, key)
		return nil
	}
	return ent.result
}

// set 写入缓存结果, 过期时间按写入时刻 + ttl 计算 (每次写入都重新计时)。
func (c *queryCache) set(key string, qr *QueryResult) {
	c.entries[key] = &cacheEntry{
		result:    qr,
		expiresAt: time.Now().Add(c.ttl),
	}
}

// ============================================================================
// 私有辅助
// ============================================================================

// safeResult 取查询结果的 payload; qr 为 nil 时返回 nil (供状态汇总直接拼进 JSON)。
func safeResult(qr *QueryResult) interface{} {
	if qr == nil {
		return nil
	}
	return qr.Results
}

// errString 把 error 转成字符串; nil 时返回空串 —— 让调用方不必为"无错误"分支写特判。
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// recordQuery 记录查询指标。
func (e *Engine) recordQuery(queryType, engine string, qr *QueryResult, err error, fallback bool, latencyMs int64) {
	if e.metrics == nil {
		return
	}
	resultCount := 0
	if qr != nil && qr.Results != nil {
		switch v := qr.Results.(type) {
		case []interface{}:
			resultCount = len(v)
		case []map[string]interface{}:
			resultCount = len(v)
		case map[string]interface{}:
			resultCount = len(v)
		}
	}
	e.metrics.RecordQuery(QueryMetrics{
		Timestamp:   time.Now(),
		QueryType:   queryType,
		Engine:      engine,
		LatencyMs:   latencyMs,
		Success:     err == nil,
		Fallback:    fallback,
		ResultCount: resultCount,
	})
}
