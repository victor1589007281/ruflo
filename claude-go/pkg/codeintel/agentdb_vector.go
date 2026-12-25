// agentdb_vector.go — 可选的 agentDB 向量后端（仅显式配置环境变量时启用）。
//
// 铁律：
//   - 默认关闭。只有 CODEINTEL_VECTOR_STORE=agentdb 且 CODEINTEL_AGENTDB_URL 非空才走这里；
//     未配置时 SemanticSearch 完全走原有本地 semantic_index.json + 暴力余弦路径。
//   - 本文件只做向量传输与检索（标准库 net/http，无新增外部依赖）；所有向量仍由
//     semantic_search.go 的 EmbeddingProvider（Ollama 或本地 ngram3）预先算好。
//   - 绝不自动 ollama pull，也不写本地 semantic_index.json；增量复用状态记录在本文件
//     独立的 manifest 文件中（同样只在内容变化时原子写入）。
//   - agentDB 返回的 score 是 cosine 距离（1 - dot，越小越近），对外相似度统一转换为
//     Similarity = 1 - score（越大越近），并按 Similarity 降序返回。
package codeintel

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 协议常量集中在文件顶部，后端接口或端口形态微调时只需改这一处。
const (
	agentDBVectorStoreEnv  = "CODEINTEL_VECTOR_STORE"
	agentDBBaseURLEnv      = "CODEINTEL_AGENTDB_URL"
	agentDBHTTPTimeout     = 30 * time.Second
	agentDBUpsertBatchSize = 256 // 协议建议 200-500 一批
	agentDBMaxCandidates   = 2000
	agentDBCollectionsPath = "/v1/vector/collections/" // 注意创建接口要求末尾斜杠
	agentDBPointsSuffix    = "/points"
	agentDBSearchSuffix    = "/search"
	agentDBBatchDeleteSfx  = "/points/delete"
	agentDBMetric          = "cosine"
	agentDBDefaultBranch   = "main"
	agentDBManifestPrefix  = "agentdb_manifest_"
	agentDBMaxErrBodyBytes = 4096
)

// agentDBVectorClient 只封装 agentDB HTTP 向量协议。
type agentDBVectorClient struct {
	baseURL string
	hc      *http.Client
}

type agentDBPoint struct {
	ID      uint64                 `json:"id"`
	Vector  []float32              `json:"vector"`
	Payload map[string]interface{} `json:"payload"`
}

type agentDBSearchResult struct {
	ID         uint64
	Score      float64 // agentDB 原始 cosine distance
	Similarity float64 // 1 - score，越大越相似
	Payload    map[string]interface{}
}

type agentDBRawHit struct {
	ID      uint64                 `json:"id"`
	Score   float64                `json:"score"`
	Payload map[string]interface{} `json:"payload"`
}

type agentDBManifest struct {
	Provider   string            `json:"provider"`
	Collection string            `json:"collection"`
	Dimension  int               `json:"dimension"`
	Points     map[string]string `json:"points"` // pointID(十进制字符串) -> SymbolDoc.Hash
	UpdatedAt  time.Time         `json:"updated_at"`
}

// useAgentDBVectorStore 判断向量库后端是否被显式切到 agentdb（默认 false）。
func useAgentDBVectorStore() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(agentDBVectorStoreEnv)), "agentdb")
}

func newAgentDBVectorClient(baseURL string, timeout time.Duration) *agentDBVectorClient {
	if timeout <= 0 {
		timeout = agentDBHTTPTimeout
	}
	return &agentDBVectorClient{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		hc:      &http.Client{Timeout: timeout},
	}
}

func newAgentDBVectorClientFromEnv() (*agentDBVectorClient, error) {
	u := strings.TrimSpace(os.Getenv(agentDBBaseURLEnv))
	if u == "" {
		return nil, fmt.Errorf("%s=agentdb 已启用，但未设置 %s（例如 http://127.0.0.1:19190）；拒绝静默退回空结果", agentDBVectorStoreEnv, agentDBBaseURLEnv)
	}
	return newAgentDBVectorClient(u, agentDBHTTPTimeout), nil
}

// agentDBCollectionName 按 repo + branch 生成稳定集合名：ci_ + sha256 前 16 位十六进制。
func agentDBCollectionName(repo, branch string) string {
	sum := sha256.Sum256([]byte(repo + "|" + branch))
	return "ci_" + hex.EncodeToString(sum[:8])
}

// agentDBPointID 生成稳定 uint64 主键：不含行号，符号移动行号不变则主键不变。
func agentDBPointID(repo, branch, filePath, symbolKey string) uint64 {
	sum := sha256.Sum256([]byte(repo + "|" + branch + "|" + filePath + "|" + symbolKey))
	return binary.LittleEndian.Uint64(sum[:8])
}

func (c *agentDBVectorClient) collectionURL(coll, suffix string) string {
	return c.baseURL + agentDBCollectionsPath + url.PathEscape(coll) + suffix
}

func (c *agentDBVectorClient) doJSON(ctx context.Context, method, fullURL string, body interface{}) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, fmt.Errorf("agentdb 请求编码失败: %w", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("agentdb 请求失败 (%s %s): %w", method, fullURL, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, agentDBMaxErrBodyBytes+1))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("agentdb 响应读取失败 (%s %s): %w", method, fullURL, err)
	}
	return resp.StatusCode, raw, nil
}

func non2xxError(op string, code int, body []byte) error {
	snippet := strings.TrimSpace(string(body))
	if len(snippet) > agentDBMaxErrBodyBytes {
		snippet = snippet[:agentDBMaxErrBodyBytes]
	}
	return fmt.Errorf("agentdb %s 返回非 2xx 状态 %d: %s", op, code, snippet)
}

// ensureCollection 创建集合；已存在（400/409）视为成功，其余非 2xx 返回错误。
func (c *agentDBVectorClient) ensureCollection(ctx context.Context, coll string, dim int) error {
	if dim <= 0 {
		return fmt.Errorf("agentdb ensureCollection 维度非法: %d", dim)
	}
	body := map[string]interface{}{
		"name":      coll,
		"dimension": dim,
		"metric":    agentDBMetric,
		"metadata":  map[string]interface{}{"indexed_fields": []string{"source_id", "file"}},
	}
	code, raw, err := c.doJSON(ctx, http.MethodPost, c.baseURL+agentDBCollectionsPath, body)
	if err != nil {
		return err
	}
	if (code >= 200 && code < 300) || code == http.StatusBadRequest || code == http.StatusConflict {
		return nil
	}
	return non2xxError("create collection", code, raw)
}

// upsertPoints 按 200-500 批大小（默认 256）分批写入向量与 payload。
func (c *agentDBVectorClient) upsertPoints(ctx context.Context, coll string, points []agentDBPoint) error {
	for start := 0; start < len(points); start += agentDBUpsertBatchSize {
		end := start + agentDBUpsertBatchSize
		if end > len(points) {
			end = len(points)
		}
		body := map[string]interface{}{"items": points[start:end]}
		code, raw, err := c.doJSON(ctx, http.MethodPost, c.collectionURL(coll, agentDBPointsSuffix), body)
		if err != nil {
			return err
		}
		if code < 200 || code >= 300 {
			return non2xxError(fmt.Sprintf("upsert batch %d-%d", start, end), code, raw)
		}
	}
	return nil
}

// searchSimilar 检索并返回按相似度（1 - cosine distance）从高到低排序的结果。
func (c *agentDBVectorClient) searchSimilar(ctx context.Context, coll string, vec []float32, topK int) ([]agentDBSearchResult, error) {
	if topK <= 0 {
		topK = semanticDefaultTopN
	}
	body := map[string]interface{}{
		"vector":         vec,
		"top_k":          topK,
		"max_candidates": agentDBMaxCandidates,
	}
	code, raw, err := c.doJSON(ctx, http.MethodPost, c.collectionURL(coll, agentDBSearchSuffix), body)
	if err != nil {
		return nil, err
	}
	if code < 200 || code >= 300 {
		return nil, non2xxError("search", code, raw)
	}
	var resp struct {
		Hits    []agentDBRawHit `json:"hits"`
		Results []agentDBRawHit `json:"results"`
		Points  []agentDBRawHit `json:"points"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("agentdb search 响应解析失败: %w", err)
	}
	hits := resp.Hits
	if hits == nil {
		hits = resp.Results
	}
	if hits == nil {
		hits = resp.Points
	}
	out := make([]agentDBSearchResult, 0, len(hits))
	for _, h := range hits {
		out = append(out, agentDBSearchResult{
			ID: h.ID, Score: h.Score, Similarity: 1 - h.Score, Payload: h.Payload,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Similarity != out[j].Similarity {
			return out[i].Similarity > out[j].Similarity
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// deletePoints 优先批量 POST /points/delete；服务端不支持（404）时回退逐条 DELETE /points/{id}。
// 回退单删时 404 或 500(not found) 都视为已删除，不报错。
func (c *agentDBVectorClient) deletePoints(ctx context.Context, coll string, ids []uint64) error {
	for start := 0; start < len(ids); start += agentDBUpsertBatchSize {
		end := start + agentDBUpsertBatchSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		code, raw, err := c.doJSON(ctx, http.MethodPost, c.collectionURL(coll, agentDBBatchDeleteSfx), map[string]interface{}{"ids": batch})
		if err != nil {
			return err
		}
		if code >= 200 && code < 300 {
			continue
		}
		if code != http.StatusNotFound {
			return non2xxError("batch delete", code, raw)
		}
		// 兼容不支持批量删除路由的 agentDB 版本
		for _, id := range batch {
			if err := c.deleteOnePoint(ctx, coll, id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *agentDBVectorClient) deleteOnePoint(ctx context.Context, coll string, id uint64) error {
	u := c.collectionURL(coll, agentDBPointsSuffix+"/"+strconv.FormatUint(id, 10))
	code, raw, err := c.doJSON(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	if (code >= 200 && code < 300) || code == http.StatusNotFound {
		return nil
	}
	if code == http.StatusInternalServerError && isNotFoundBody(raw) {
		return nil
	}
	return non2xxError(fmt.Sprintf("delete point %d", id), code, raw)
}

func isNotFoundBody(raw []byte) bool {
	s := strings.ToLower(string(raw))
	return strings.Contains(s, "not found") || strings.Contains(s, "not_found")
}

func agentDBManifestPath(repoPath, coll string) string {
	return filepath.Join(semanticCacheDir(repoPath), agentDBManifestPrefix+coll+".json")
}

func loadAgentDBManifest(repoPath, coll string) *agentDBManifest {
	raw, err := os.ReadFile(agentDBManifestPath(repoPath, coll))
	if err != nil {
		return nil
	}
	var m agentDBManifest
	if json.Unmarshal(raw, &m) != nil || m.Points == nil {
		return nil
	}
	return &m
}

func payloadLine(v interface{}) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	default:
		return 0
	}
}

func payloadString(v interface{}) string {
	s, _ := v.(string)
	return s
}

// semanticSearchAgentDB 在 agentDB 模式下复用语料扫描与向量生成，替换 JSON 缓存与暴力余弦。
// 增量策略：本地 manifest 记录 pointID -> 内容 hash，hash 未变的符号直接复用远端已有向量，
// 只嵌入新增/变更符号；已删除的符号批量从远端删除。仅当 manifest 内容变化时才原子写盘。
func (e *Engine) semanticSearchAgentDB(query string, topN int) (*QueryResult, error) {
	start := time.Now()
	lock := semanticLock(e.repoPath)
	lock.Lock()
	defer lock.Unlock()

	ctx := context.Background()
	client, err := newAgentDBVectorClientFromEnv()
	if err != nil {
		return nil, err
	}
	provider, providerNote, err := selectProvider(&http.Client{Timeout: 3 * time.Second})
	if err != nil {
		return nil, err
	}

	branch := agentDBDefaultBranch
	repo := filepath.Clean(e.repoPath)
	coll := agentDBCollectionName(repo, branch)

	docs, err := extractSymbolDocs(e.repoPath)
	if err != nil {
		return nil, err
	}
	// 先算一次查询向量（后续检索直接复用，不重复调 /api/embed）。
	qv, err := provider.Embed([]string{query})
	if err != nil || len(qv) == 0 || len(qv[0]) == 0 {
		return nil, fmt.Errorf("查询向量嵌入失败: %w", err)
	}
	dim := len(qv[0])

	if err := client.ensureCollection(ctx, coll, dim); err != nil {
		return nil, err
	}
	if len(docs) == 0 {
		return &QueryResult{QueryType: "semantic", Results: map[string]interface{}{
			"hits": []SemanticHit{}, "corpus": 0, "provider": provider.Name(),
			"vector_store": "agentdb", "collection": coll,
			"note": "语料为空：仓库可能只有未支持语言（当前支持 Go/TS/JS/Python/Rust）",
		}, LatencyMs: time.Since(start).Milliseconds()}, nil
	}

	manifest := loadAgentDBManifest(e.repoPath, coll)
	reusable := manifest != nil && manifest.Provider == provider.Name() && manifest.Dimension == dim
	desired := make(map[string]string, len(docs))
	var pendingDocs []SymbolDoc
	var pendingIDs []uint64
	knownDim := dim
	for _, d := range docs {
		id := agentDBPointID(repo, branch, d.File, d.Name)
		key := strconv.FormatUint(id, 10)
		desired[key] = d.Hash
		if reusable && manifest.Points[key] == d.Hash {
			continue
		}
		pendingDocs = append(pendingDocs, d)
		pendingIDs = append(pendingIDs, id)
	}

	for startIdx := 0; startIdx < len(pendingDocs); startIdx += semanticEmbedBatch {
		endIdx := startIdx + semanticEmbedBatch
		if endIdx > len(pendingDocs) {
			endIdx = len(pendingDocs)
		}
		texts := make([]string, endIdx-startIdx)
		for j := startIdx; j < endIdx; j++ {
			texts[j-startIdx] = pendingDocs[j].embedText()
		}
		vecs, eerr := provider.Embed(texts)
		if eerr != nil {
			return nil, fmt.Errorf("agentdb 模式向量嵌入批次 %d-%d 失败: %w", startIdx, endIdx, eerr)
		}
		if len(vecs) != len(texts) {
			return nil, fmt.Errorf("agentdb 模式嵌入返回数量 %d 与输入 %d 不一致", len(vecs), len(texts))
		}
		if len(vecs) > 0 && knownDim == 0 {
			knownDim = len(vecs[0])
		}
		batch := make([]agentDBPoint, 0, len(vecs))
		for j, v := range vecs {
			d := pendingDocs[startIdx+j]
			batch = append(batch, agentDBPoint{
				ID:     pendingIDs[startIdx+j],
				Vector: v,
				Payload: map[string]interface{}{
					"source_id":   d.File,
					"file":        d.File,
					"symbol_name": d.Name,
					"kind":        d.Kind,
					"hash":        d.Hash,
					"line":        d.Line,
					"repo":        repo,
					"branch":      branch,
				},
			})
		}
		if err := client.upsertPoints(ctx, coll, batch); err != nil {
			return nil, err
		}
	}

	// 清理已消失符号对应的远端点
	var staleIDs []uint64
	if manifest != nil {
		for k := range manifest.Points {
			if _, ok := desired[k]; !ok {
				if id, perr := strconv.ParseUint(k, 10, 64); perr == nil {
					staleIDs = append(staleIDs, id)
				}
			}
		}
	}
	if err := client.deletePoints(ctx, coll, staleIDs); err != nil {
		return nil, err
	}

	newManifest := &agentDBManifest{
		Provider: provider.Name(), Collection: coll, Dimension: knownDim, Points: desired,
	}
	if !manifest.contentEqual(newManifest) {
		newManifest.UpdatedAt = time.Now()
		if werr := writeJSONAtomicFile(agentDBManifestPath(e.repoPath, coll), mustJSON(newManifest)); werr != nil {
			return nil, fmt.Errorf("写 agentdb 增量 manifest 失败: %w", werr)
		}
	}

	results, err := client.searchSimilar(ctx, coll, qv[0], topN)
	if err != nil {
		return nil, err
	}
	hits := make([]SemanticHit, 0, len(results))
	for _, r := range results {
		hits = append(hits, SemanticHit{
			Name:  payloadString(r.Payload["symbol_name"]),
			Kind:  payloadString(r.Payload["kind"]),
			File:  payloadString(r.Payload["file"]),
			Line:  payloadLine(r.Payload["line"]),
			Score: math.Round(r.Similarity*1000) / 1000,
		})
	}
	resultsMap := map[string]interface{}{
		"hits":           hits,
		"corpus":         len(docs),
		"provider":       provider.Name(),
		"vector_store":   "agentdb",
		"collection":     coll,
		"reused_vectors": len(docs) - len(pendingDocs),
		"upserted":       len(pendingDocs),
		"deleted":        len(staleIDs),
		"score_note":     "score = 1 - agentDB cosine distance（越大越相似）",
		"note":           "候选非证据：命中需回 navigate/find_refs/源码行为行核实",
	}
	if providerNote != "" {
		resultsMap["provider_note"] = providerNote
	}
	return &QueryResult{
		QueryType: "semantic", Results: resultsMap, LatencyMs: time.Since(start).Milliseconds(),
	}, nil
}

func (m *agentDBManifest) contentEqual(other *agentDBManifest) bool {
	if m == nil || other == nil {
		return m == other
	}
	if m.Provider != other.Provider || m.Dimension != other.Dimension || len(m.Points) != len(other.Points) {
		return false
	}
	for k, v := range m.Points {
		if ov, ok := other.Points[k]; !ok || ov != v {
			return false
		}
	}
	return true
}
