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

	// 向量集合构建选项（仅首次创建集合时生效）与租户过滤配置。
	agentDBIndexingEffortEnv      = "CODEINTEL_AGENTDB_INDEXING_EFFORT"
	agentDBQuantizationEnv        = "CODEINTEL_AGENTDB_QUANTIZATION"
	agentDBRescoreFactorEnv       = "CODEINTEL_AGENTDB_RESCORE_FACTOR"
	agentDBRequireTenantFilterEnv = "CODEINTEL_AGENTDB_REQUIRE_TENANT_FILTER"
	agentDBTenantFieldEnv         = "CODEINTEL_AGENTDB_TENANT_FIELD"
	agentDBTenantValueEnv         = "CODEINTEL_AGENTDB_TENANT_VALUE"

	agentDBDefaultIndexingEffort = "medium" // 等价于旧默认 M=16 / ef_construction=200
	agentDBDefaultQuantization   = "sq8"    // 新集合默认 SQ8 + rescore；设为 none 关闭
	agentDBDefaultRescoreFactor  = 4
	agentDBMaxRescoreFactor      = 1024
	agentDBDefaultTenantField    = "owner_id"

	agentDBVectorStatsKey = "vector_stats"
)

// agentDBVectorConfig 是创建集合并执行租户过滤所需的不可变配置。
// 每个 client 在构造时解析一次环境变量：同一 client 的所有操作（包括后台
// 冷构建 goroutine）复用这份配置，不在异步路径里重复读 env，避免竞态与中途漂移。
type agentDBVectorConfig struct {
	IndexingEffort      string
	Quantization        string
	RescoreFactor       int
	RequireTenantFilter bool
	TenantField         string
	TenantValue         string
}

func (cfg agentDBVectorConfig) tenantEnabled() bool {
	return cfg.TenantValue != ""
}

// manifestTenant 返回写入 manifest 的租户身份；未配置租户时两者都为空，
// 让旧 manifest（无租户字段）与默认无租户配置保持兼容复用。
func (cfg agentDBVectorConfig) manifestTenant() (field, value string) {
	if cfg.TenantValue == "" {
		return "", ""
	}
	return cfg.TenantField, cfg.TenantValue
}

// agentDBVectorClient 只封装 agentDB HTTP 向量协议。
type agentDBVectorClient struct {
	baseURL string
	hc      *http.Client
	cfg     agentDBVectorConfig
	cfgErr  error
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

// agentDBSearchStats 对齐 agentDB 向量检索响应的 stats 对象。
// partial/budget_exhausted/filterApprox 用来区分“没有更多匹配”与“预算耗尽
// 或带过滤近似检索提前返回”；quantized/rescored 反映本次是否走 SQ8+rescore。
type agentDBSearchStats struct {
	Partial         bool `json:"partial"`
	Scanned         int  `json:"scanned"`
	Total           int  `json:"total"`
	Exact           bool `json:"exact"`
	FilterApprox    bool `json:"filterApprox"`
	VisitedCount    int  `json:"visited_count"`
	BudgetExhausted bool `json:"budget_exhausted"`
	Quantized       bool `json:"quantized"`
	Rescored        int  `json:"rescored"`
}

type agentDBManifest struct {
	Provider    string            `json:"provider"`
	Collection  string            `json:"collection"`
	Dimension   int               `json:"dimension"`
	TenantField string            `json:"tenant_field,omitempty"`
	TenantValue string            `json:"tenant_value,omitempty"`
	Points      map[string]string `json:"points"` // pointID(十进制字符串) -> SymbolDoc.Hash
	UpdatedAt   time.Time         `json:"updated_at"`
}

// useAgentDBVectorStore 判断向量库后端是否被显式切到 agentdb（默认 false）。
func useAgentDBVectorStore() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv(agentDBVectorStoreEnv)), "agentdb")
}

// resolveAgentDBVectorConfig 解析并严格校验向量客户端环境变量。
// 非法值必须返回清晰错误，绝不静默回退到默认值。
func resolveAgentDBVectorConfig() (agentDBVectorConfig, error) {
	cfg := agentDBVectorConfig{
		IndexingEffort: agentDBDefaultIndexingEffort,
		Quantization:   agentDBDefaultQuantization,
		RescoreFactor:  agentDBDefaultRescoreFactor,
		TenantField:    agentDBDefaultTenantField,
	}
	if raw := strings.TrimSpace(os.Getenv(agentDBIndexingEffortEnv)); raw != "" {
		effort := strings.ToLower(raw)
		switch effort {
		case "low", "medium", "high":
			cfg.IndexingEffort = effort
		default:
			return cfg, fmt.Errorf("%s 非法值 %q（仅支持 low|medium|high）", agentDBIndexingEffortEnv, raw)
		}
	}
	if raw := strings.TrimSpace(os.Getenv(agentDBQuantizationEnv)); raw != "" {
		q := strings.ToLower(raw)
		switch q {
		case "none", "sq8":
			cfg.Quantization = q
		default:
			return cfg, fmt.Errorf("%s 非法值 %q（仅支持 none|sq8）", agentDBQuantizationEnv, raw)
		}
	}
	if raw := strings.TrimSpace(os.Getenv(agentDBRescoreFactorEnv)); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > agentDBMaxRescoreFactor {
			return cfg, fmt.Errorf("%s 非法值 %q（必须为 1..%d 的整数）", agentDBRescoreFactorEnv, raw, agentDBMaxRescoreFactor)
		}
		cfg.RescoreFactor = n
	}
	if raw := strings.TrimSpace(os.Getenv(agentDBRequireTenantFilterEnv)); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			return cfg, fmt.Errorf("%s 非法值 %q（仅支持 true|false）", agentDBRequireTenantFilterEnv, raw)
		}
		cfg.RequireTenantFilter = b
	}
	if raw := strings.TrimSpace(os.Getenv(agentDBTenantFieldEnv)); raw != "" {
		field := strings.ToLower(raw)
		switch field {
		case "owner_id", "tenant_id":
			cfg.TenantField = field
		default:
			return cfg, fmt.Errorf("%s 非法值 %q（仅支持 owner_id|tenant_id）", agentDBTenantFieldEnv, raw)
		}
	}
	cfg.TenantValue = strings.TrimSpace(os.Getenv(agentDBTenantValueEnv))
	if err := cfg.validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func (cfg agentDBVectorConfig) validate() error {
	switch cfg.IndexingEffort {
	case "low", "medium", "high":
	default:
		return fmt.Errorf("%s 非法值 %q（仅支持 low|medium|high）", agentDBIndexingEffortEnv, cfg.IndexingEffort)
	}
	switch cfg.Quantization {
	case "none", "sq8":
	default:
		return fmt.Errorf("%s 非法值 %q（仅支持 none|sq8）", agentDBQuantizationEnv, cfg.Quantization)
	}
	if cfg.RescoreFactor < 1 || cfg.RescoreFactor > agentDBMaxRescoreFactor {
		return fmt.Errorf("%s 非法值 %d（必须为 1..%d 的整数）", agentDBRescoreFactorEnv, cfg.RescoreFactor, agentDBMaxRescoreFactor)
	}
	switch cfg.TenantField {
	case "owner_id", "tenant_id":
	default:
		return fmt.Errorf("%s 非法值 %q（仅支持 owner_id|tenant_id）", agentDBTenantFieldEnv, cfg.TenantField)
	}
	if cfg.RequireTenantFilter && cfg.TenantValue == "" {
		return fmt.Errorf("%s=true 时必须设置非空的 %s；拒绝发出无租户过滤的向量检索", agentDBRequireTenantFilterEnv, agentDBTenantValueEnv)
	}
	return nil
}

// newAgentDBVectorClient 供测试与内部直接构造使用：配置在构造时按 env 解析
// 并固化到 client；若 env 非法，错误会保存在 client 上，所有网络操作都先返回
// 该错误而不会静默按默认值发请求。
func newAgentDBVectorClient(baseURL string, timeout time.Duration) *agentDBVectorClient {
	cfg, err := resolveAgentDBVectorConfig()
	c := newAgentDBVectorClientWithConfig(baseURL, timeout, cfg)
	if err != nil {
		c.cfgErr = err
	}
	return c
}

func newAgentDBVectorClientWithConfig(baseURL string, timeout time.Duration, cfg agentDBVectorConfig) *agentDBVectorClient {
	if timeout <= 0 {
		timeout = agentDBHTTPTimeout
	}
	c := &agentDBVectorClient{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		hc:      &http.Client{Timeout: timeout},
		cfg:     cfg,
	}
	if err := cfg.validate(); err != nil {
		c.cfgErr = err
	}
	return c
}

func newAgentDBVectorClientFromEnv() (*agentDBVectorClient, error) {
	u := strings.TrimSpace(os.Getenv(agentDBBaseURLEnv))
	if u == "" {
		return nil, fmt.Errorf("%s=agentdb 已启用，但未设置 %s（例如 http://127.0.0.1:19190）；拒绝静默退回空结果", agentDBVectorStoreEnv, agentDBBaseURLEnv)
	}
	cfg, err := resolveAgentDBVectorConfig()
	if err != nil {
		return nil, err
	}
	return newAgentDBVectorClientWithConfig(u, agentDBHTTPTimeout, cfg), nil
}

func (c *agentDBVectorClient) config() (agentDBVectorConfig, error) {
	if c.cfgErr != nil {
		return agentDBVectorConfig{}, c.cfgErr
	}
	return c.cfg, nil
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
	if c.cfgErr != nil {
		return 0, nil, c.cfgErr
	}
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

// ensureCollection 创建集合（带末尾斜杠 /v1/vector/collections/）。
// 严格只接受：2xx、409、或响应 body 含 "already exists"（大小写不敏感）的 400；
// 其它 4xx/5xx（包括普通 400 维度错误）一律返回明确 error。若响应暴露的维度与期望不符也报错。
func (c *agentDBVectorClient) ensureCollection(ctx context.Context, coll string, dim int) error {
	cfg, err := c.config()
	if err != nil {
		return err
	}
	if dim <= 0 {
		return fmt.Errorf("agentdb ensureCollection 维度非法: %d", dim)
	}
	// 注意：indexing_effort/quantization/rescore_factor/require_tenant_filter
	// 只在集合首次创建时生效；已存在集合（409）不会因这些选项变化而重建。
	indexedFields := []string{"source_id", "file"}
	if cfg.tenantEnabled() {
		// 租户字段加入倒排，让等值过滤可以走索引下推而不是回退扫图。
		indexedFields = append(indexedFields, cfg.TenantField)
	}
	body := map[string]interface{}{
		"name":                  coll,
		"dimension":             dim,
		"metric":                agentDBMetric,
		"indexing_effort":       cfg.IndexingEffort,
		"quantization":          cfg.Quantization,
		"rescore_factor":        cfg.RescoreFactor,
		"require_tenant_filter": cfg.RequireTenantFilter,
		"metadata":              map[string]interface{}{"indexed_fields": indexedFields},
	}
	code, raw, err := c.doJSON(ctx, http.MethodPost, c.baseURL+agentDBCollectionsPath, body)
	if err != nil {
		return err
	}
	if code >= 200 && code < 300 {
		return nil
	}
	bodyLower := strings.ToLower(string(raw))
	dimMismatch := strings.Contains(bodyLower, "dimension mismatch") ||
		strings.Contains(bodyLower, "dimension_mismatch") ||
		strings.Contains(bodyLower, "mismatching dimension") ||
		strings.Contains(bodyLower, "维度不符") || strings.Contains(bodyLower, "维度不匹配")
	if existingDim, ok := extractAgentDBDimension(raw); ok && existingDim != dim {
		dimMismatch = true
	}
	if code == http.StatusConflict {
		if dimMismatch {
			return fmt.Errorf("agentdb collection %s 已存在但向量维度不符（期望 %d 维）: %s", coll, dim, snippetBody(raw))
		}
		return c.checkExistingCollectionDim(ctx, coll, dim)
	}
	if code == http.StatusBadRequest {
		if strings.Contains(bodyLower, "already exists") && !dimMismatch {
			return c.checkExistingCollectionDim(ctx, coll, dim)
		}
		if dimMismatch {
			return fmt.Errorf("agentdb collection %s 向量维度不符（期望 %d 维）: %s", coll, dim, snippetBody(raw))
		}
	}
	return non2xxError(fmt.Sprintf("create collection %s (expect dim=%d)", coll, dim), code, raw)
}

// checkExistingCollectionDim 集合已存在时尽力核对远端维度（GET 集合信息）。
// GET 端点不存在/返回非 JSON/未暴露维度时静默跳过（向后兼容只支持创建 409 的部署），
// 但只要远端明确返回了不同维度，就报清晰错误而不是继续 upsert 才失败。
func (c *agentDBVectorClient) checkExistingCollectionDim(ctx context.Context, coll string, dim int) error {
	gctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	gcode, graw, err := c.doJSON(gctx, http.MethodGet, c.collectionURL(coll, ""), nil)
	if err != nil || gcode < 200 || gcode >= 300 {
		return nil
	}
	if existingDim, ok := extractAgentDBDimension(graw); ok && existingDim != dim {
		return fmt.Errorf("agentdb collection %s 已存在但维度不符：远端为 %d 维，当前模型要求 %d 维（请更换 collection 或重建向量索引）", coll, existingDim, dim)
	}
	return nil
}

func snippetBody(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > agentDBMaxErrBodyBytes {
		s = s[:agentDBMaxErrBodyBytes]
	}
	return s
}

// extractAgentDBDimension 尽力从响应 JSON 中提取集合维度（支持常见一层嵌套字段）。
func extractAgentDBDimension(raw []byte) (int, bool) {
	var m map[string]interface{}
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return 0, false
	}
	keys := []string{"dimension", "vector_size", "dim"}
	nestedKeys := []string{"result", "config", "params", "collection", "vectors", "vector_params"}
	var fromMap func(map[string]interface{}) (int, bool)
	fromMap = func(mm map[string]interface{}) (int, bool) {
		for _, k := range keys {
			switch v := mm[k].(type) {
			case float64:
				if v > 0 {
					return int(v), true
				}
			case int:
				if v > 0 {
					return v, true
				}
			case json.Number:
				if n, err := v.Int64(); err == nil && n > 0 {
					return int(n), true
				}
			}
		}
		for _, nk := range nestedKeys {
			if sub, ok := mm[nk].(map[string]interface{}); ok {
				if d, ok2 := fromMap(sub); ok2 {
					return d, true
				}
			}
		}
		return 0, false
	}
	return fromMap(m)
}

// DropCollection 删除远端向量集合；404（集合不存在）视为幂等成功，其它非 2xx 返回 error。
func (c *agentDBVectorClient) DropCollection(ctx context.Context, coll string) error {
	code, raw, err := c.doJSON(ctx, http.MethodDelete, c.collectionURL(coll, ""), nil)
	if err != nil {
		return err
	}
	if (code >= 200 && code < 300) || code == http.StatusNotFound {
		return nil
	}
	return non2xxError("drop collection", code, raw)
}

func (c *agentDBVectorClient) dropCollection(ctx context.Context, coll string) error {
	return c.DropCollection(ctx, coll)
}

// upsertPoints 按 200-500 批大小（默认 256）分批写入向量与 payload。
// 配置了租户值时，客户端在此统一写入 payload 租户字段（同步与后台构建路径共用），
// 复制 payload 而不修改调用方传入的 map。
func (c *agentDBVectorClient) upsertPoints(ctx context.Context, coll string, points []agentDBPoint) error {
	cfg, err := c.config()
	if err != nil {
		return err
	}
	if cfg.tenantEnabled() {
		points = withAgentDBTenantPayload(points, cfg.TenantField, cfg.TenantValue)
	}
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

func withAgentDBTenantPayload(points []agentDBPoint, field, value string) []agentDBPoint {
	out := make([]agentDBPoint, len(points))
	for i, p := range points {
		payload := make(map[string]interface{}, len(p.Payload)+1)
		for k, v := range p.Payload {
			payload[k] = v
		}
		payload[field] = value
		p.Payload = payload
		out[i] = p
	}
	return out
}

// searchSimilar 检索并返回按相似度（1 - cosine distance）从高到低排序的结果。
func (c *agentDBVectorClient) searchSimilar(ctx context.Context, coll string, vec []float32, topK int) ([]agentDBSearchResult, error) {
	results, _, err := c.searchSimilarWithStats(ctx, coll, vec, topK)
	return results, err
}

// searchSimilarWithStats 与 searchSimilar 相同，并额外返回 agentDB 的检索统计。
// 配置了租户值时，请求体携带 payload 等值 filter（字段名对齐 agentDB 协议：
// owner_id 或 tenant_id）。
func (c *agentDBVectorClient) searchSimilarWithStats(ctx context.Context, coll string, vec []float32, topK int) ([]agentDBSearchResult, *agentDBSearchStats, error) {
	cfg, err := c.config()
	if err != nil {
		return nil, nil, err
	}
	if topK <= 0 {
		topK = semanticDefaultTopN
	}
	body := map[string]interface{}{
		"vector":         vec,
		"top_k":          topK,
		"max_candidates": agentDBMaxCandidates,
	}
	if cfg.tenantEnabled() {
		body["filter"] = map[string]interface{}{cfg.TenantField: cfg.TenantValue}
	}
	code, raw, err := c.doJSON(ctx, http.MethodPost, c.collectionURL(coll, agentDBSearchSuffix), body)
	if err != nil {
		return nil, nil, err
	}
	if code < 200 || code >= 300 {
		return nil, nil, non2xxError("search", code, raw)
	}
	var resp struct {
		Hits    []agentDBRawHit     `json:"hits"`
		Results []agentDBRawHit     `json:"results"`
		Points  []agentDBRawHit     `json:"points"`
		Stats   *agentDBSearchStats `json:"stats"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, nil, fmt.Errorf("agentdb search 响应解析失败: %w", err)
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
	return out, resp.Stats, nil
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

// semanticSearchAgentDB agentDB 模式语义检索：
//   - 小增量（pending <= CODEINTEL_SEMANTIC_SYNC_MAX_PENDING，默认 64）且无后台构建在跑：
//     同步嵌入增量并检索（保持原有低延迟体验与错误透传）。
//   - 大冷构建（pending > 阈值）或已有后台构建在跑：
//     立即用远端已有向量 searchSimilar 返回当前可得结果，并标记 building/pending/corpus；
//     冷构建交给进程级 singleflight 后台 goroutine（独立 Background context + 超时预算），
//     批次限速（默认 batch=16、批间隔 120ms）保护共享 GPU 上的 memd，定期 checkpoint manifest。
func (e *Engine) semanticSearchAgentDB(query string, topN int) (*QueryResult, error) {
	start := time.Now()
	client, err := newAgentDBVectorClientFromEnv()
	if err != nil {
		return nil, err
	}
	cfg, err := client.config()
	if err != nil {
		return nil, err
	}
	provider, providerNote, err := selectProvider(&http.Client{Timeout: 3 * time.Second})
	if err != nil {
		return nil, err
	}

	repo := filepath.Clean(e.repoPath)
	branch := detectSemanticBranch(e.repoPath)
	coll := agentDBCollectionName(repo, branch)

	docs, err := extractSymbolDocs(e.repoPath)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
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
			"vector_store": "agentdb", "collection": coll, "building": false, "pending": 0,
			"note": "语料为空：仓库可能只有未支持语言（当前支持 Go/TS/JS/Python/Rust）",
		}, LatencyMs: time.Since(start).Milliseconds()}, nil
	}

	manifest := loadAgentDBManifest(e.repoPath, coll)
	tenantField, tenantValue := cfg.manifestTenant()
	desired, pendingDocs, pendingIDs := agentDBPendingPlanForTenant(manifest, docs, provider.Name(), dim, repo, branch, tenantField, tenantValue)

	bgState := getSemanticBgState(repo)
	bgRunning, bgErr := semanticBgStatus(bgState)

	if len(pendingDocs) > semanticSyncMaxPending() || bgRunning {
		building := bgRunning
		if !building && len(pendingDocs) > 0 {
			building = tryStartSemanticBg(bgState, e.agentDBBackgroundBuildFn(client, provider, coll, branch, dim))
			_, bgErr = semanticBgStatus(bgState)
		}
		results, stats, err := client.searchSimilarWithStats(ctx, coll, qv[0], topN)
		if err != nil {
			return nil, err
		}
		resMap := agentDBHitsMap(results, coll, provider, providerNote, len(docs))
		attachAgentDBSearchStats(resMap, stats)
		resMap["reused_vectors"] = len(docs) - len(pendingDocs)
		resMap["upserted"] = 0
		resMap["deleted"] = 0
		resMap["building"] = building
		resMap["pending"] = len(pendingDocs)
		if bgErr != "" {
			resMap["build_error"] = bgErr
		}
		return &QueryResult{QueryType: "semantic", Results: resMap, LatencyMs: time.Since(start).Milliseconds()}, nil
	}

	// 小增量同步路径：沿用原有错误透传与按需写 manifest 语义。
	deletedCount, err := syncAgentDBUpsert(ctx, client, provider, coll, repo, branch, dim, manifest, docs, desired, pendingDocs, pendingIDs)
	if err != nil {
		return nil, err
	}
	results, stats, err := client.searchSimilarWithStats(ctx, coll, qv[0], topN)
	if err != nil {
		return nil, err
	}
	resMap := agentDBHitsMap(results, coll, provider, providerNote, len(docs))
	attachAgentDBSearchStats(resMap, stats)
	resMap["reused_vectors"] = len(docs) - len(pendingDocs)
	resMap["upserted"] = len(pendingDocs)
	resMap["deleted"] = deletedCount
	resMap["building"] = false
	resMap["pending"] = 0
	return &QueryResult{QueryType: "semantic", Results: resMap, LatencyMs: time.Since(start).Milliseconds()}, nil
}

// agentDBPendingPlan 按 manifest 中 pointID -> hash 对比当前语料，求出期望全集与待嵌入增量。
func agentDBPendingPlan(manifest *agentDBManifest, docs []SymbolDoc, providerName string, dim int, repo, branch string) (map[string]string, []SymbolDoc, []uint64) {
	return agentDBPendingPlanForTenant(manifest, docs, providerName, dim, repo, branch, "", "")
}

// agentDBPendingPlanForTenant 在 hash 对比之外要求 manifest 记录的租户身份与当前
// 配置一致：启用/切换/移除租户字段或值时，旧点 payload 不可复用，必须全部重写。
// 无租户配置与旧 manifest（无 tenant_* 字段）仍可复用。
func agentDBPendingPlanForTenant(manifest *agentDBManifest, docs []SymbolDoc, providerName string, dim int, repo, branch, tenantField, tenantValue string) (map[string]string, []SymbolDoc, []uint64) {
	reusable := agentDBManifestReusable(manifest, providerName, dim, tenantField, tenantValue)
	desired := make(map[string]string, len(docs))
	var pendingDocs []SymbolDoc
	var pendingIDs []uint64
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
	return desired, pendingDocs, pendingIDs
}

func agentDBManifestReusable(m *agentDBManifest, providerName string, dim int, tenantField, tenantValue string) bool {
	if m == nil || m.Provider != providerName || m.Dimension != dim {
		return false
	}
	return agentDBManifestTenantMatches(m, tenantField, tenantValue)
}

func agentDBManifestTenantMatches(m *agentDBManifest, tenantField, tenantValue string) bool {
	if m == nil || m.TenantValue != tenantValue {
		return false
	}
	if tenantValue == "" {
		return true
	}
	return m.TenantField == tenantField
}

func agentDBBatchPoints(docs []SymbolDoc, ids []uint64, vecs [][]float32, repo, branch string) []agentDBPoint {
	batch := make([]agentDBPoint, 0, len(vecs))
	for j, v := range vecs {
		d := docs[j]
		batch = append(batch, agentDBPoint{
			ID:     ids[j],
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
	return batch
}

// syncAgentDBUpsert 同步小增量嵌入 + upsert + 清理已删除符号 + 原子更新 manifest。
func syncAgentDBUpsert(ctx context.Context, client *agentDBVectorClient, provider EmbeddingProvider, coll, repo, branch string, dim int, manifest *agentDBManifest, docs []SymbolDoc, desired map[string]string, pendingDocs []SymbolDoc, pendingIDs []uint64) (int, error) {
	cfg, err := client.config()
	if err != nil {
		return 0, err
	}
	batchSize := semanticEmbedBatchSize()
	for startIdx := 0; startIdx < len(pendingDocs); startIdx += batchSize {
		endIdx := startIdx + batchSize
		if endIdx > len(pendingDocs) {
			endIdx = len(pendingDocs)
		}
		texts := make([]string, endIdx-startIdx)
		for j := startIdx; j < endIdx; j++ {
			texts[j-startIdx] = pendingDocs[j].embedText()
		}
		vecs, eerr := provider.Embed(texts)
		if eerr != nil {
			return 0, fmt.Errorf("agentdb 模式向量嵌入批次 %d-%d 失败: %w", startIdx, endIdx, eerr)
		}
		if len(vecs) != len(texts) {
			return 0, fmt.Errorf("agentdb 模式嵌入返回数量 %d 与输入 %d 不一致", len(vecs), len(texts))
		}
		batch := agentDBBatchPoints(pendingDocs[startIdx:endIdx], pendingIDs[startIdx:endIdx], vecs, repo, branch)
		if err := client.upsertPoints(ctx, coll, batch); err != nil {
			return 0, err
		}
	}

	staleIDs := agentDBStaleIDs(manifest, desired)
	if err := client.deletePoints(ctx, coll, staleIDs); err != nil {
		return 0, err
	}

	tenantField, tenantValue := cfg.manifestTenant()
	newManifest := &agentDBManifest{
		Provider: provider.Name(), Collection: coll, Dimension: dim,
		TenantField: tenantField, TenantValue: tenantValue, Points: desired,
	}
	if !manifest.contentEqual(newManifest) {
		newManifest.UpdatedAt = time.Now()
		if werr := writeJSONAtomicFile(agentDBManifestPath(repo, coll), mustJSON(newManifest)); werr != nil {
			return 0, fmt.Errorf("写 agentdb 增量 manifest 失败: %w", werr)
		}
	}
	return len(staleIDs), nil
}

func agentDBStaleIDs(manifest *agentDBManifest, desired map[string]string) []uint64 {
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
	return staleIDs
}

func agentDBHitsMap(results []agentDBSearchResult, coll string, provider EmbeddingProvider, providerNote string, corpus int) map[string]interface{} {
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
		"hits":         hits,
		"corpus":       corpus,
		"provider":     provider.Name(),
		"vector_store": "agentdb",
		"collection":   coll,
		"score_note":   "score = 1 - agentDB cosine distance（越大越相似）",
		"note":         "候选非证据：命中需回 navigate/find_refs/源码行为行核实",
	}
	if providerNote != "" {
		resultsMap["provider_note"] = providerNote
	}
	return resultsMap
}

func (s *agentDBSearchStats) asMap() map[string]interface{} {
	return map[string]interface{}{
		"partial":          s.Partial,
		"scanned":          s.Scanned,
		"total":            s.Total,
		"exact":            s.Exact,
		"filterApprox":     s.FilterApprox,
		"visited_count":    s.VisitedCount,
		"budget_exhausted": s.BudgetExhausted,
		"quantized":        s.Quantized,
		"rescored":         s.Rescored,
	}
}

// attachAgentDBSearchStats 把 agentDB 检索 stats 暴露到 QueryResult results 的
// vector_stats 键（与其它 *_stats 字段一致使用 map，便于调用方按字段名消费）；
// 服务端未返回 stats（旧版本/简化 mock）时保持键缺省，避免伪造零值。
func attachAgentDBSearchStats(resultsMap map[string]interface{}, stats *agentDBSearchStats) {
	if stats != nil {
		resultsMap[agentDBVectorStatsKey] = stats.asMap()
	}
}

// agentDBBackgroundBuildFn 构造非阻塞冷构建函数：使用独立 bgCtx（与查询 HTTP 生命周期解耦），
// 每批之间 sleep 限速，每 CODEINTEL_SEMANTIC_CHECKPOINT_BATCHES 批落盘一次增量 manifest checkpoint，
// 重启或失败后重跑可凭 manifest 断点续嵌。调用时重新扫描语料与 manifest 以获得最新视图。
func (e *Engine) agentDBBackgroundBuildFn(client *agentDBVectorClient, provider EmbeddingProvider, coll, branch string, dim int) func(ctx context.Context) error {
	repoPath := e.repoPath
	repo := filepath.Clean(e.repoPath)
	return func(ctx context.Context) error {
		cfg, err := client.config()
		if err != nil {
			return err
		}
		docs, err := extractSymbolDocs(repoPath)
		if err != nil {
			return fmt.Errorf("后台语料扫描失败: %w", err)
		}
		if err := client.ensureCollection(ctx, coll, dim); err != nil {
			return err
		}
		tenantField, tenantValue := cfg.manifestTenant()
		manifest := loadAgentDBManifest(repoPath, coll)
		desired, pendingDocs, pendingIDs := agentDBPendingPlanForTenant(manifest, docs, provider.Name(), dim, repo, branch, tenantField, tenantValue)

		// pointsMap 只记录确认已在远端 upsert 过的 pointID -> hash，供中途 checkpoint 断点续传。
		pointsMap := make(map[string]string, len(desired))
		if agentDBManifestReusable(manifest, provider.Name(), dim, tenantField, tenantValue) {
			for k, h := range manifest.Points {
				if _, stillWanted := desired[k]; stillWanted {
					pointsMap[k] = h
				}
			}
		}
		saveManifest := func(points map[string]string) error {
			m := &agentDBManifest{
				Provider: provider.Name(), Collection: coll, Dimension: dim,
				TenantField: tenantField, TenantValue: tenantValue,
				Points: points, UpdatedAt: time.Now(),
			}
			return writeJSONAtomicFile(agentDBManifestPath(repoPath, coll), mustJSON(m))
		}

		batchSize := semanticEmbedBatchSize()
		ckptEvery := semanticCheckpointBatches()
		interval := semanticBatchInterval()
		batchCount := 0
		for startIdx := 0; startIdx < len(pendingDocs); startIdx += batchSize {
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("后台向量构建中断: %w", err)
			}
			endIdx := startIdx + batchSize
			if endIdx > len(pendingDocs) {
				endIdx = len(pendingDocs)
			}
			texts := make([]string, endIdx-startIdx)
			for j := startIdx; j < endIdx; j++ {
				texts[j-startIdx] = pendingDocs[j].embedText()
			}
			vecs, eerr := embedBatchContext(ctx, provider, texts)
			if eerr != nil {
				return fmt.Errorf("后台向量嵌入批次 %d-%d 失败: %w", startIdx, endIdx, eerr)
			}
			if len(vecs) != len(texts) {
				return fmt.Errorf("后台嵌入返回数量 %d 与输入 %d 不一致", len(vecs), len(texts))
			}
			batch := agentDBBatchPoints(pendingDocs[startIdx:endIdx], pendingIDs[startIdx:endIdx], vecs, repo, branch)
			if err := client.upsertPoints(ctx, coll, batch); err != nil {
				return fmt.Errorf("后台向量 upsert 批次 %d-%d 失败: %w", startIdx, endIdx, err)
			}
			for j := startIdx; j < endIdx; j++ {
				pointsMap[strconv.FormatUint(pendingIDs[j], 10)] = pendingDocs[j].Hash
			}
			batchCount++
			if batchCount%ckptEvery == 0 {
				if err := saveManifest(pointsMap); err != nil {
					return fmt.Errorf("写 agentdb manifest checkpoint 失败: %w", err)
				}
			}
			// 每批之间 sleep（最后一批无需 sleep），保护同 GPU 上的 memd
			if endIdx < len(pendingDocs) {
				if err := sleepWithContext(ctx, interval); err != nil {
					return err
				}
			}
		}

		staleIDs := agentDBStaleIDs(manifest, desired)
		if err := client.deletePoints(ctx, coll, staleIDs); err != nil {
			return fmt.Errorf("后台清理过期向量失败: %w", err)
		}
		if err := saveManifest(desired); err != nil {
			return fmt.Errorf("写 agentdb manifest 终态失败: %w", err)
		}
		return nil
	}
}

func (m *agentDBManifest) contentEqual(other *agentDBManifest) bool {
	if m == nil || other == nil {
		return m == other
	}
	if m.Provider != other.Provider || m.Dimension != other.Dimension ||
		m.TenantField != other.TenantField || m.TenantValue != other.TenantValue ||
		len(m.Points) != len(other.Points) {
		return false
	}
	for k, v := range m.Points {
		if ov, ok := other.Points[k]; !ok || ov != v {
			return false
		}
	}
	return true
}
