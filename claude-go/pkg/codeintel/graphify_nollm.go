// graphify_nollm.go — Graphify 纯算法查询（零 LLM）。
//
// 职责: 直接读取 graphify-out/graph.json，在 Go 中实现 BFS/DFS/最短路径，
//
//	完全不调用 graphify query/path/explain（这些命令内部使用 LLM 生成摘要）。
//
// 存储: 使用 DiskGraphIndex 按需磁盘加载 + LRU 缓存，避免全量载入内存。
// 适用场景: 用户明确要求"构建零 LLM"时的查询兜底，或作为 graphify CLI 的加速缓存。
package codeintel

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ============================================================================
// Graph JSON 数据结构（NetworkX node-link 格式）
// ============================================================================

// GraphNode 图谱节点。
type GraphNode struct {
	ID             string `json:"id"`
	Label          string `json:"label"`
	FileType       string `json:"file_type"`
	SourceFile     string `json:"source_file"`
	SourceLocation string `json:"source_location"`
	Community      string `json:"community,omitempty"`
}

// UnmarshalJSON 兼容 graphify graph.json 里 community 为整数 ID 或字符串两种形态。
// 真实 graphify 产物（如 ruflo/claude-go）的 community 是 int（如 184），标准库直接
// 反序列化到 string 会报错，导致 readNodeAt 全部失败、GetNode 恒返回 false。
func (n *GraphNode) UnmarshalJSON(data []byte) error {
	type plain GraphNode
	aux := struct {
		*plain
		Community json.RawMessage `json:"community"`
	}{plain: (*plain)(n)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if len(aux.Community) > 0 {
		var s string
		if err := json.Unmarshal(aux.Community, &s); err == nil {
			n.Community = s
		} else {
			var num json.Number
			if err := json.Unmarshal(aux.Community, &num); err == nil {
				n.Community = num.String()
			} else {
				n.Community = ""
			}
		}
	}
	return nil
}

// GraphLink 图谱边。
type GraphLink struct {
	Source     string  `json:"source"`
	Target     string  `json:"target"`
	Relation   string  `json:"relation"`
	Confidence string  `json:"confidence"`
	SourceFile string  `json:"source_file,omitempty"`
	SourceLoc  string  `json:"source_location,omitempty"`
	Weight     float64 `json:"weight"`
}

// ============================================================================
// 零 LLM 查询实现
// ============================================================================

// GraphifyNoLLM 零 LLM 查询引擎。
type GraphifyNoLLM struct {
	RepoPath string
	disk     *DiskGraphIndex
}

// NewGraphifyNoLLM 创建零 LLM 查询引擎。
func NewGraphifyNoLLM(repoPath string) *GraphifyNoLLM {
	return &GraphifyNoLLM{RepoPath: repoPath}
}

// ensureDisk 懒加载磁盘图索引 (带 LRU 缓存), 只在首次查询时打开 graph.json。
func (g *GraphifyNoLLM) ensureDisk() (*DiskGraphIndex, error) {
	if g.disk != nil {
		return g.disk, nil
	}
	disk, err := OpenDiskGraphIndex(g.RepoPath, 10000, 50000)
	if err != nil {
		return nil, err
	}
	g.disk = disk
	return disk, nil
}

// Close 关闭底层磁盘索引。
func (g *GraphifyNoLLM) Close() error {
	if g.disk != nil {
		return g.disk.Close()
	}
	return nil
}

// QueryBFS BFS 遍历查询（零 LLM）。
// 匹配 label 包含 question 关键词的节点，做 BFS 遍历。
func (g *GraphifyNoLLM) QueryBFS(question string, maxDepth int, relationFilter []string) (*QueryResult, error) {
	start := time.Now()
	disk, err := g.ensureDisk()
	if err != nil {
		return nil, err
	}
	if maxDepth <= 0 {
		maxDepth = 2
	}

	// 1. 找到起始节点（label 匹配 question 中的关键词）
	startNodes := g.findStartNodes(disk, question)
	if len(startNodes) == 0 {
		return wrapResult("graphify_bfs_nollm", mustJSON(map[string]interface{}{
			"question": question,
			"status":   "not_found",
			"message":  "no matching nodes in graph",
		}), start), nil
	}

	// 2. BFS
	visited := make(map[string]bool)
	var resultNodes []*GraphNode
	var resultEdges []*GraphLink
	queue := []bfsItem{}

	for _, n := range startNodes {
		if !visited[n.ID] {
			visited[n.ID] = true
			queue = append(queue, bfsItem{nodeID: n.ID, depth: 0})
			resultNodes = append(resultNodes, n)
		}
	}

	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]
		if item.depth >= maxDepth {
			continue
		}
		links := disk.GetEdgesBySource(item.nodeID)
		for _, link := range links {
			if !matchRelationFilter(link.Relation, relationFilter) {
				continue
			}
			resultEdges = append(resultEdges, link)
			if !visited[link.Target] {
				visited[link.Target] = true
				if targetNode, ok := disk.GetNode(link.Target); ok {
					resultNodes = append(resultNodes, targetNode)
					queue = append(queue, bfsItem{nodeID: link.Target, depth: item.depth + 1})
				}
			}
		}
	}

	result := map[string]interface{}{
		"question":        question,
		"algorithm":       "bfs",
		"max_depth":       maxDepth,
		"start_nodes":     len(startNodes),
		"nodes_found":     len(resultNodes),
		"edges_found":     len(resultEdges),
		"relation_filter": relationFilter,
		"nodes":           graphNodesToMaps(resultNodes),
		"edges":           graphLinksToMaps(resultEdges),
		"engine":          "graphify_nollm",
		"llm_tokens":      0,
	}
	return wrapResult("graphify_bfs_nollm", mustJSON(result), start), nil
}

type bfsItem struct {
	nodeID string
	depth  int
}

// PathDijkstra 最短路径（零 LLM）。
// 边权均为 1.0，实现为 BFS 最短路径。
func (g *GraphifyNoLLM) PathDijkstra(src, dst string) (*QueryResult, error) {
	start := time.Now()
	disk, err := g.ensureDisk()
	if err != nil {
		return nil, err
	}

	srcNodes := disk.GetNodesByLabel(src)
	dstNodes := disk.GetNodesByLabel(dst)
	if len(srcNodes) == 0 || len(dstNodes) == 0 {
		return wrapResult("graphify_path_nollm", mustJSON(map[string]interface{}{
			"source":  src,
			"target":  dst,
			"status":  "not_found",
			"message": "source or target node not in graph",
		}), start), nil
	}

	// 对每个 src-dst 组合尝试找最短路径，取 hops 最少的一条
	var bestPath []string
	var bestEdges []map[string]interface{}
	bestLen := -1

	for _, sNode := range srcNodes {
		for _, dNode := range dstNodes {
			path, edges := bfsShortestPath(disk, sNode.ID, dNode.ID)
			if len(path) > 0 && (bestLen == -1 || len(path) < bestLen) {
				bestPath = path
				bestEdges = edges
				bestLen = len(path)
			}
		}
	}

	if bestLen == -1 {
		return wrapResult("graphify_path_nollm", mustJSON(map[string]interface{}{
			"source":  src,
			"target":  dst,
			"status":  "no_path",
			"message": "no path found between source and target",
		}), start), nil
	}

	// 将 ID path 转为 label path
	labelPath := make([]string, len(bestPath))
	for i, id := range bestPath {
		if n, ok := disk.GetNode(id); ok {
			labelPath[i] = n.Label
		} else {
			labelPath[i] = id
		}
	}

	result := map[string]interface{}{
		"source":     src,
		"target":     dst,
		"hops":       len(bestPath) - 1,
		"path_ids":   bestPath,
		"path":       labelPath,
		"edges":      bestEdges,
		"engine":     "graphify_nollm",
		"llm_tokens": 0,
	}
	return wrapResult("graphify_path_nollm", mustJSON(result), start), nil
}

// ExplainNode 节点解释（零 LLM）。
// 返回节点的邻居（1-hop incoming + outgoing）。
func (g *GraphifyNoLLM) ExplainNode(nodeLabel string) (*QueryResult, error) {
	start := time.Now()
	disk, err := g.ensureDisk()
	if err != nil {
		return nil, err
	}

	nodes := disk.GetNodesByLabel(nodeLabel)
	if len(nodes) == 0 {
		return wrapResult("graphify_explain_nollm", mustJSON(map[string]interface{}{
			"node":    nodeLabel,
			"status":  "not_found",
			"message": "node not in graph",
		}), start), nil
	}

	var allNeighbors []map[string]interface{}
	for _, n := range nodes {
		neighbors := explainSingleNode(disk, n)
		allNeighbors = append(allNeighbors, neighbors...)
	}

	result := map[string]interface{}{
		"node":       nodeLabel,
		"matches":    len(nodes),
		"neighbors":  allNeighbors,
		"engine":     "graphify_nollm",
		"llm_tokens": 0,
	}
	return wrapResult("graphify_explain_nollm", mustJSON(result), start), nil
}

// Communities 社区列表（零 LLM）。
// 读取 graph.json 中节点的 community 字段，按社区聚合。
func (g *GraphifyNoLLM) Communities(topN int) (*QueryResult, error) {
	start := time.Now()
	disk, err := g.ensureDisk()
	if err != nil {
		return nil, err
	}

	communityMap := make(map[string][]*GraphNode)
	for _, id := range disk.GetAllNodeIDs() {
		n, ok := disk.GetNode(id)
		if !ok {
			continue
		}
		comm := n.Community
		if comm == "" {
			comm = "uncategorized"
		}
		communityMap[comm] = append(communityMap[comm], n)
	}

	type commStat struct {
		Name  string `json:"name"`
		Count int    `json:"count"`
	}
	var stats []commStat
	for name, nodes := range communityMap {
		stats = append(stats, commStat{Name: name, Count: len(nodes)})
	}
	sort.Slice(stats, func(i, j int) bool {
		return stats[i].Count > stats[j].Count
	})
	if topN > 0 && len(stats) > topN {
		stats = stats[:topN]
	}

	result := map[string]interface{}{
		"communities": stats,
		"total":       len(communityMap),
		"engine":      "graphify_nollm",
		"llm_tokens":  0,
	}
	return wrapResult("graphify_communities_nollm", mustJSON(result), start), nil
}

// GodNodes 高度数节点（零 LLM，按总度数降序）。
func (g *GraphifyNoLLM) GodNodes(topN int) (*QueryResult, error) {
	return g.GodNodesWithFilter(topN, "", "")
}

// GodNodesWithFilter 按真实图谱度数统计 Top-N 节点（零 LLM、不走自然语言 BFS 查询），
// 支持 shard（路径前缀/子串，或直接写语言名如 go/ts/py）与 language 过滤后再截取 topN。
//
// 返回的每个节点直接带 file/path/source_file、degree、inDegree、outDegree 等字段，
// 顶层带 shard / shardScope 说明本次统计范围。找不到图或读图失败返回明确 error。
func (g *GraphifyNoLLM) GodNodesWithFilter(topN int, shard, language string) (*QueryResult, error) {
	start := time.Now()
	shard = strings.TrimSpace(shard)
	language = strings.TrimSpace(language)
	if topN <= 0 {
		topN = defaultGodNodesTopN
	}
	if topN > maxGodNodesTopN {
		topN = maxGodNodesTopN
	}
	disk, err := g.ensureDisk()
	if err != nil {
		return nil, err
	}

	type godItem struct {
		node *GraphNode
		deg  int
		inD  int
		outD int
	}
	items := make([]godItem, 0, 1024)
	for _, id := range disk.GetAllNodeIDs() {
		inD, outD := len(disk.idx.EdgesByTarget[id]), len(disk.idx.EdgesBySource[id])
		deg := inD + outD
		if deg == 0 {
			continue
		}
		n, ok := disk.GetNode(id)
		if !ok || n == nil {
			continue
		}
		if !matchGodNodeScope(n.SourceFile, shard, language) {
			continue
		}
		items = append(items, godItem{node: n, deg: deg, inD: inD, outD: outD})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].deg != items[j].deg {
			return items[i].deg > items[j].deg
		}
		return items[i].node.ID < items[j].node.ID
	})
	if len(items) > topN {
		items = items[:topN]
	}

	list := make([]map[string]interface{}, 0, len(items))
	for _, it := range items {
		m := map[string]interface{}{
			"id":          it.node.ID,
			"label":       it.node.Label,
			"name":        it.node.Label,
			"file":        it.node.SourceFile,
			"path":        it.node.SourceFile,
			"source_file": it.node.SourceFile,
			"degree":      it.deg,
			"inDegree":    it.inD,
			"outDegree":   it.outD,
		}
		if it.node.Community != "" {
			m["community"] = it.node.Community
		}
		list = append(list, m)
	}

	shardLabel := shard
	if shardLabel == "" {
		shardLabel = "all"
	}
	scopeDesc := "全仓图谱按总度数(入度+出度)排序"
	if shard != "" || language != "" {
		scopeDesc = "按 shard/language 过滤后按总度数(入度+出度)排序"
	}
	result := map[string]interface{}{
		"top_nodes":  list,
		"nodes":      list,
		"count":      len(list),
		"shard":      shardLabel,
		"shardScope": fmt.Sprintf("repo=%s shard=%s language=%s (%s)", g.RepoPath, shardLabel, language, scopeDesc),
		"repo_path":  g.RepoPath,
		"graph_file": filepath.Join(g.RepoPath, "graphify-out", "graph.json"),
		"engine":     "graphify_nollm",
		"llm_tokens": 0,
	}
	if language != "" {
		result["language"] = language
	}
	return &QueryResult{
		QueryType: "graphify_god_nodes_nollm",
		Results:   result,
		Tokens:    len(mustJSON(result)) / 4,
		LatencyMs: time.Since(start).Milliseconds(),
	}, nil
}

const (
	defaultGodNodesTopN = 20
	maxGodNodesTopN     = 200
)

// languageExtMatch 判断 sourceFile 是否属于给定语言标签（go/ts/py/rs 等）。
func languageExtMatch(sourceFile, language string) bool {
	ext := strings.ToLower(filepath.Ext(sourceFile))
	switch strings.ToLower(strings.TrimSpace(language)) {
	case "go", "golang":
		return ext == ".go"
	case "ts", "tsx", "typescript":
		return ext == ".ts" || ext == ".tsx"
	case "js", "jsx", "javascript", "mjs":
		return ext == ".js" || ext == ".jsx" || ext == ".mjs" || ext == ".cjs"
	case "py", "python":
		return ext == ".py"
	case "rs", "rust":
		return ext == ".rs"
	default:
		return true
	}
}

func isLanguageKeyword(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "go", "golang", "ts", "tsx", "typescript", "js", "jsx", "javascript", "mjs", "py", "python", "rs", "rust":
		return true
	default:
		return false
	}
}

// matchGodNodeScope 匹配 shard（路径前缀/目录段，或语言关键字）与 language 过滤。
func matchGodNodeScope(sourceFile, shard, language string) bool {
	file := filepath.ToSlash(strings.TrimPrefix(sourceFile, "./"))
	if language != "" && !languageExtMatch(file, language) {
		return false
	}
	if shard == "" {
		return true
	}
	if isLanguageKeyword(shard) {
		return languageExtMatch(file, shard)
	}
	prefix := strings.TrimSuffix(filepath.ToSlash(strings.TrimPrefix(shard, "./")), "/")
	if strings.HasPrefix(file, prefix+"/") || file == prefix {
		return true
	}
	// monorepo 图里 source_file 可能带仓库子目录前缀（如 claude-go/pkg/...），允许按目录段命中。
	return strings.Contains(file, "/"+prefix+"/")
}

// ============================================================================
// DiskGraphIndex 扩展方法（供 GraphifyNoLLM 使用）
// ============================================================================

// NodeDegree 返回节点的总度数（出度 + 入度），利用内存索引直接计数。
func (d *DiskGraphIndex) NodeDegree(id string) int {
	return len(d.idx.EdgesBySource[id]) + len(d.idx.EdgesByTarget[id])
}

// ============================================================================
// 私有辅助
// ============================================================================

// findStartNodes 把问题按空白切词, 取长度 ≥3 的词在节点 label 上做子串匹配, 得到 BFS 起点集合。
func (g *GraphifyNoLLM) findStartNodes(disk *DiskGraphIndex, question string) []*GraphNode {
	words := strings.Fields(strings.ToLower(question))
	var startNodes []*GraphNode
	seen := make(map[string]bool)

	for _, word := range words {
		word = strings.TrimRight(word, "?.,!;:")
		if len(word) < 3 {
			continue
		}
		// 遍历所有节点 ID，检查 label 是否匹配
		for _, id := range disk.GetAllNodeIDs() {
			if seen[id] {
				continue
			}
			n, ok := disk.GetNode(id)
			if !ok {
				continue
			}
			if strings.Contains(strings.ToLower(n.Label), word) {
				seen[id] = true
				startNodes = append(startNodes, n)
			}
		}
	}
	return startNodes
}

// matchRelationFilter 判断边的 relation 是否命中过滤器; 过滤器为空表示全放行。
func matchRelationFilter(relation string, filters []string) bool {
	if len(filters) == 0 {
		return true
	}
	for _, f := range filters {
		if strings.EqualFold(relation, f) || strings.Contains(strings.ToLower(relation), strings.ToLower(f)) {
			return true
		}
	}
	return false
}

// bfsShortestPath 在图上做 BFS 最短路径, 返回节点 ID 路径与沿途边。
//
// 算法解读：
//
//	原理：所有边权相同 (皆为 1) 时, BFS 首次到达目标即为最短路径 —— 不需要 Dijkstra 的
//	      优先队列, 一个普通队列就够。
//	关键不变量：visited 必须在**入队时**标记, 而不是出队时。若在出队时标记, 同一节点会被
//	      多个前驱重复入队, 队列膨胀到 O(E), 且回溯取到的可能是非最短的那条前驱。
//	代价与边界：O(V+E) 时间与 O(V) 内存 (visited / edgeUsed 两张表)。图不可达时返回
//	      (nil, nil), 由调用方区分"无路径"。
//	设计权衡：用 map 存 previous / edgeUsed 而不是切片下标 —— 图节点 ID 是任意字符串,
//	      不保证连续; 换来的是无需先给节点编号。
func bfsShortestPath(disk *DiskGraphIndex, srcID, dstID string) ([]string, []map[string]interface{}) {
	if srcID == dstID {
		return []string{srcID}, nil
	}

	visited := make(map[string]string) // node -> previous node
	edgeUsed := make(map[string]*GraphLink)
	queue := []string{srcID}
	visited[srcID] = srcID

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		links := disk.GetEdgesBySource(curr)
		for _, link := range links {
			next := link.Target
			if _, ok := visited[next]; !ok {
				visited[next] = curr
				edgeUsed[next] = link
				if next == dstID {
					// 回溯路径
					// 每步前插到头部: previous 链是 终点→起点, 前插后 path 与 edges 才同序对齐。
					path := []string{dstID}
					edges := []map[string]interface{}{}
					for p := dstID; p != srcID; p = visited[p] {
						path = append([]string{visited[p]}, path...)
						if e, ok := edgeUsed[p]; ok {
							edges = append([]map[string]interface{}{graphLinkToMap(e)}, edges...)
						}
					}
					return path, edges
				}
				queue = append(queue, next)
			}
		}
	}
	return nil, nil
}

// explainSingleNode 汇总一个节点的 1-hop 邻居: 出边取目标、入边取源, 各带上关系与置信度。
func explainSingleNode(disk *DiskGraphIndex, n *GraphNode) []map[string]interface{} {
	var out []map[string]interface{}
	for _, link := range disk.GetEdgesBySource(n.ID) {
		target, ok := disk.GetNode(link.Target)
		if !ok {
			continue
		}
		out = append(out, map[string]interface{}{
			"direction":  "outgoing",
			"relation":   link.Relation,
			"node":       graphNodeToMap(target),
			"confidence": link.Confidence,
		})
	}
	for _, link := range disk.GetEdgesByTarget(n.ID) {
		source, ok := disk.GetNode(link.Source)
		if !ok {
			continue
		}
		out = append(out, map[string]interface{}{
			"direction":  "incoming",
			"relation":   link.Relation,
			"node":       graphNodeToMap(source),
			"confidence": link.Confidence,
		})
	}
	return out
}

// graphNodeToMap 把节点结构转成可直接序列化的 map。
func graphNodeToMap(n *GraphNode) map[string]interface{} {
	return map[string]interface{}{
		"id":              n.ID,
		"label":           n.Label,
		"file_type":       n.FileType,
		"source_file":     n.SourceFile,
		"source_location": n.SourceLocation,
		"community":       n.Community,
	}
}

// graphNodesToMaps 批量转换节点; 返回等长切片而非 nil, 便于序列化成 []。
func graphNodesToMaps(nodes []*GraphNode) []map[string]interface{} {
	out := make([]map[string]interface{}, len(nodes))
	for i, n := range nodes {
		out[i] = graphNodeToMap(n)
	}
	return out
}

// graphLinkToMap 把边结构转成可直接序列化的 map。
func graphLinkToMap(l *GraphLink) map[string]interface{} {
	return map[string]interface{}{
		"source":     l.Source,
		"target":     l.Target,
		"relation":   l.Relation,
		"confidence": l.Confidence,
		"weight":     l.Weight,
	}
}

// graphLinksToMaps 批量转换边。
func graphLinksToMaps(links []*GraphLink) []map[string]interface{} {
	out := make([]map[string]interface{}, len(links))
	for i, l := range links {
		out[i] = graphLinkToMap(l)
	}
	return out
}
