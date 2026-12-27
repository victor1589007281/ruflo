package codeintel

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// mockAgentDBServer 在 httptest 上模拟 agentDB 向量 HTTP 协议（只存在于测试内存中，绝不碰真实端口）。
type mockAgentDBServer struct {
	mu            sync.Mutex
	points        map[string]agentDBPoint
	createCount   int
	upsertCalls   int
	searchCalls   int
	batchDelOK    bool // false 时 /points/delete 返回 404，触发单删回退
	upsertFail    int  // 非 0 时 upsert 返回该状态码
	searchDelay   time.Duration
	lastUpsertReq map[string]interface{}
	lastSearchReq map[string]interface{}
	collBodies    []map[string]interface{}
	singleDelIDs  []string
	searchStats   map[string]interface{} // 非 nil 时覆盖默认 search stats 响应
}

// clearAgentDBVectorConfigEnv 清空 agentDB 向量配置环境变量，保证测试不依赖宿主机 env。
func clearAgentDBVectorConfigEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		agentDBIndexingEffortEnv,
		agentDBQuantizationEnv,
		agentDBRescoreFactorEnv,
		agentDBRequireTenantFilterEnv,
		agentDBTenantFieldEnv,
		agentDBTenantValueEnv,
	} {
		t.Setenv(k, "")
	}
}

func newMockAgentDB(t *testing.T) (*mockAgentDBServer, *httptest.Server) {
	m := &mockAgentDBServer{points: map[string]agentDBPoint{}, batchDelOK: true}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		p := r.URL.Path
		switch {
		case r.Method == http.MethodPost && p == "/v1/vector/collections/":
			m.createCount++
			var body map[string]interface{}
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.collBodies = append(m.collBodies, body)
			if m.createCount > 1 {
				w.WriteHeader(http.StatusConflict) // 已存在必须被当作成功忽略
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"error": "collection exists"})
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/points/delete"):
			if !m.batchDelOK {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var body struct {
				IDs []uint64 `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, id := range body.IDs {
				delete(m.points, strconv.FormatUint(id, 10))
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"deleted": len(body.IDs)})
		case r.Method == http.MethodDelete && strings.Contains(p, "/points/"):
			id := p[strings.LastIndex(p, "/")+1:]
			m.singleDelIDs = append(m.singleDelIDs, id)
			switch id {
			case "101":
				w.WriteHeader(http.StatusNotFound) // 已不存在 -> 容忍
			case "102":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"point NOT_FOUND in collection"}`)) // 500 not found -> 容忍
			case "999":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"disk io failure"}`)) // 真错误必须报错
			default:
				delete(m.points, id)
				w.WriteHeader(http.StatusNoContent)
			}
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/points"):
			if m.upsertFail != 0 {
				w.WriteHeader(m.upsertFail)
				_, _ = w.Write([]byte(`{"error":"injected upsert failure"}`))
				return
			}
			m.upsertCalls++
			var body struct {
				Items []struct {
					ID      json.RawMessage        `json:"id"`
					Vector  []float32              `json:"vector"`
					Payload map[string]interface{} `json:"payload"`
				} `json:"items"`
			}
			rawBody, _ := ioReadAllBody(r)
			_ = json.Unmarshal(rawBody, &body)
			_ = json.Unmarshal(rawBody, &m.lastUpsertReq)
			for _, it := range body.Items {
				// 验证 uint64 整数编码（JSON 文本不含小数点/科学计数）
				ids := string(it.ID)
				if strings.Contains(ids, ".") || strings.Contains(ids, "e") {
					panic("id is not a plain uint64 JSON integer: " + ids)
				}
				u64, _ := strconv.ParseUint(ids, 10, 64)
				m.points[strconv.FormatUint(u64, 10)] = agentDBPoint{ID: u64, Vector: it.Vector, Payload: it.Payload}
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"ok": true})
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/search"):
			m.searchCalls++
			if m.searchDelay > 0 {
				time.Sleep(m.searchDelay)
			}
			var req struct {
				Vector []float32 `json:"vector"`
				TopK   int       `json:"top_k"`
			}
			rawBody, _ := ioReadAllBody(r)
			_ = json.Unmarshal(rawBody, &req)
			_ = json.Unmarshal(rawBody, &m.lastSearchReq)
			type pair struct {
				id   uint64
				dist float64
			}
			var pairs []pair
			for _, pt := range m.points {
				// cosine distance = 1 - dot（L2 归一化向量下）
				var dot float64
				for i := 0; i < len(req.Vector) && i < len(pt.Vector); i++ {
					dot += float64(req.Vector[i]) * float64(pt.Vector[i])
				}
				pairs = append(pairs, pair{id: pt.ID, dist: 1 - dot})
			}
			// 故意按距离从大到小返回，测试客户端必须自己转成 1-score 并按相似度降序排
			sort.Slice(pairs, func(i, j int) bool { return pairs[i].dist > pairs[j].dist })
			hits := []map[string]interface{}{}
			for i, pr := range pairs {
				if i >= req.TopK {
					break
				}
				hits = append(hits, map[string]interface{}{
					"id": pr.id, "score": pr.dist, "payload": m.points[strconv.FormatUint(pr.id, 10)].Payload,
				})
			}
			stats := m.searchStats
			if stats == nil {
				stats = map[string]interface{}{
					"partial": false, "scanned": len(pairs), "total": len(m.points), "exact": true,
					"filterApprox": false, "visited_count": len(pairs), "budget_exhausted": false,
					"quantized": true, "rescored": len(hits),
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"hits": hits, "stats": stats})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return m, srv
}

func ioReadAllBody(r *http.Request) ([]byte, error) {
	var buf bytes.Buffer
	_, err := buf.ReadFrom(r.Body)
	return buf.Bytes(), err
}

func TestAgentDBProtocolClient(t *testing.T) {
	clearAgentDBVectorConfigEnv(t)
	ctx := context.Background()
	m, srv := newMockAgentDB(t)
	c := newAgentDBVectorClient(srv.URL, 2*time.Second)

	// 集合名与主键算法
	repo := "/repo/x"
	name1 := agentDBCollectionName(repo, "main")
	name2 := agentDBCollectionName(repo, "main")
	if name1 != name2 || !strings.HasPrefix(name1, "ci_") || len(name1) != 19 {
		t.Fatalf("collection name format wrong: %q", name1)
	}
	id1 := agentDBPointID(repo, "main", "src/a.go", "buildEngine")
	idLineMoved := agentDBPointID(repo, "main", "src/a.go", "buildEngine") // 不含行号参数
	if id1 != idLineMoved {
		t.Fatalf("point ID must be line-independent")
	}
	if agentDBPointID(repo, "main", "src/b.go", "buildEngine") == id1 {
		t.Fatalf("different file must produce different point ID")
	}

	// 1) ensureCollection：首次创建 + 第二次 409 忽略
	if err := c.ensureCollection(ctx, name1, 4); err != nil {
		t.Fatalf("ensureCollection 1 failed: %v", err)
	}
	if err := c.ensureCollection(ctx, name1, 4); err != nil {
		t.Fatalf("ensureCollection must ignore 409 conflict: %v", err)
	}
	if m.createCount != 2 {
		t.Fatalf("expected 2 create attempts, got %d", m.createCount)
	}
	cb := m.collBodies[0]
	if cb["name"] != name1 || cb["metric"] != "cosine" || cb["dimension"].(float64) != 4 {
		t.Fatalf("create collection body wrong: %#v", cb)
	}
	if cb["metadata"].(map[string]interface{})["indexed_fields"] == nil {
		t.Fatalf("create metadata.indexed_fields missing: %#v", cb)
	}
	if cb["indexing_effort"] != agentDBDefaultIndexingEffort ||
		cb["quantization"] != agentDBDefaultQuantization ||
		cb["rescore_factor"].(float64) != float64(agentDBDefaultRescoreFactor) {
		t.Fatalf("default create options wrong (want medium/sq8/4): %#v", cb)
	}
	if v, ok := cb["require_tenant_filter"]; !ok || v != false {
		t.Fatalf("default require_tenant_filter must be explicitly false: %#v", cb)
	}
	fields := cb["metadata"].(map[string]interface{})["indexed_fields"].([]interface{})
	if len(fields) != 2 || fields[0] != "source_id" || fields[1] != "file" {
		t.Fatalf("default metadata.indexed_fields wrong: %#v", fields)
	}

	// 2) upsertPoints 分批（超过 256 条 -> >=2 次调用），ID 为 uint64，payload 无大文本
	var pts []agentDBPoint
	for i := 0; i < 300; i++ {
		pts = append(pts, agentDBPoint{
			ID: uint64(1000 + i), Vector: []float32{1, 0, 0, 0},
			Payload: map[string]interface{}{"source_id": "a.go", "file": "a.go", "symbol_name": "Sym", "line": 1},
		})
	}
	if err := c.upsertPoints(ctx, name1, pts); err != nil {
		t.Fatalf("upsertPoints failed: %v", err)
	}
	if m.upsertCalls != 2 {
		t.Fatalf("300 points with batch size 256 should produce 2 upsert batches, got %d", m.upsertCalls)
	}

	// 3) searchSimilar：1-score 转换 + 按相似度降序（先清空刚才批量写入的同向测试点）
	m.mu.Lock()
	m.points = map[string]agentDBPoint{}
	m.mu.Unlock()
	m.points["5001"] = agentDBPoint{ID: 5001, Vector: []float32{1, 0, 0, 0}, Payload: map[string]interface{}{"symbol_name": "exact"}}
	m.points["5002"] = agentDBPoint{ID: 5002, Vector: []float32{0, 1, 0, 0}, Payload: map[string]interface{}{"symbol_name": "orth"}}
	res, err := c.searchSimilar(ctx, name1, []float32{1, 0, 0, 0}, 2)
	if err != nil {
		t.Fatalf("searchSimilar failed: %v", err)
	}
	if len(res) != 2 || res[0].Payload["symbol_name"] != "exact" || math.Abs(res[0].Similarity-1.0) > 1e-6 {
		t.Fatalf("searchSimilar must sort by 1-score descending: %#v", res)
	}
	if m.lastSearchReq["max_candidates"].(float64) != float64(agentDBMaxCandidates) {
		t.Fatalf("max_candidates must be 2000: %#v", m.lastSearchReq)
	}

	// 4) 批量删除成功路径
	if err := c.deletePoints(ctx, name1, []uint64{5001}); err != nil {
		t.Fatalf("batch delete failed: %v", err)
	}

	// 5) 批量 delete 返回 404 -> 回退单删，容忍 404 与 500(not found)
	m.batchDelOK = false
	if err := c.deletePoints(ctx, name1, []uint64{101, 102, 103}); err != nil {
		t.Fatalf("single delete fallback must tolerate 404 and 500-not-found: %v", err)
	}
	if len(m.singleDelIDs) != 3 {
		t.Fatalf("expected 3 single DELETE calls, got %v", m.singleDelIDs)
	}
	// 真正的 500 错误不能吞
	if err := c.deletePoints(ctx, name1, []uint64{999}); err == nil {
		t.Fatalf("500 non-not-found single delete must return error")
	}

	// 6) 非 2xx upsert 错误如实返回（不静默成功）
	m.upsertFail = http.StatusInternalServerError
	if err := c.upsertPoints(ctx, name1, pts[:1]); err == nil || !strings.Contains(err.Error(), "500") {
		t.Fatalf("non-2xx upsert must return error with status, got %v", err)
	}
	m.upsertFail = 0

	// 7) 超时错误如实返回（客户端 timeout 30ms < 服务端 sleep 150ms）
	slowClient := newAgentDBVectorClient(srv.URL, 30*time.Millisecond)
	m.searchDelay = 150 * time.Millisecond
	if _, err := slowClient.searchSimilar(ctx, name1, []float32{1, 0, 0, 0}, 2); err == nil {
		t.Fatalf("server timeout must surface as error, not empty results")
	}
}

func TestSemanticSearchAgentDBEndToEndAndDefaultOff(t *testing.T) {
	clearAgentDBVectorConfigEnv(t)
	repo := semWriteTinyRepo(t)
	m, adbSrv := newMockAgentDB(t)
	ollamaSrv, embedCalls := semMockOllama(t, []string{"e2e-embed:latest"}, http.StatusOK)

	// 默认未开启 agentDB：即使设置了 URL 也绝不发 agentDB 请求，走本地 JSON 缓存
	t.Setenv("CODEINTEL_VECTOR_STORE", "")
	t.Setenv("CODEINTEL_AGENTDB_URL", adbSrv.URL)
	t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", t.TempDir())
	t.Setenv("CODEINTEL_EMBED_BASE", ollamaSrv.URL)
	t.Setenv("CODEINTEL_EMBED_MODEL", "e2e-embed")
	eng := NewEngine(repo)
	qr, err := eng.SemanticSearch("alpha compute", 3)
	if err != nil {
		t.Fatalf("local SemanticSearch failed: %v", err)
	}
	if qr.Results.(map[string]interface{})["vector_store"] != nil {
		t.Fatalf("default mode must not report vector_store:agentdb")
	}
	m.mu.Lock()
	if m.createCount != 0 || m.upsertCalls != 0 || m.searchCalls != 0 {
		t.Fatalf("agentDB must never be called when CODEINTEL_VECTOR_STORE is unset: %+v", m)
	}
	m.mu.Unlock()
	if _, err := os.Stat(semanticIndexPath(repo)); err != nil {
		t.Fatalf("local mode should write semantic_index.json: %v", err)
	}

	// 开启 agentDB：集合名、向量 upsert payload、增量复用、检索命中转换
	t.Setenv("CODEINTEL_VECTOR_STORE", "agentdb")
	qr, err = eng.SemanticSearch("alpha compute", 5)
	if err != nil {
		t.Fatalf("agentDB SemanticSearch failed: %v", err)
	}
	rm := qr.Results.(map[string]interface{})
	if rm["vector_store"] != "agentdb" || rm["collection"] != agentDBCollectionName(filepath.Clean(repo), "main") {
		t.Fatalf("agentDB result metadata wrong: %#v", rm)
	}
	if rm["provider"] != "ollama:e2e-embed" || embedCalls.Load() == 0 {
		t.Fatalf("agentDB must use existing EmbeddingProvider vectors: %#v", rm)
	}
	hits := rm["hits"].([]SemanticHit)
	if len(hits) == 0 || hits[0].File == "" || hits[0].Line <= 0 || hits[0].Name == "" {
		t.Fatalf("SemanticHit conversion from agentDB payload failed: %#v", hits)
	}
	// 本地 semantic_index.json 时间戳不应因 agentDB 查询改变（不应写本地向量缓存）
	fiBefore, _ := os.Stat(semanticIndexPath(repo))
	m.mu.Lock()
	upsertAfter1 := m.upsertCalls
	searchAfter1 := m.searchCalls
	lastPayloads := m.lastUpsertReq["items"].([]interface{})
	m.mu.Unlock()
	if upsertAfter1 == 0 || searchAfter1 != 1 {
		t.Fatalf("expected upsert and search calls in agentDB mode: upsert=%d search=%d", upsertAfter1, searchAfter1)
	}
	sample := lastPayloads[0].(map[string]interface{})["payload"].(map[string]interface{})
	for _, k := range []string{"source_id", "file", "symbol_name", "hash", "line", "repo", "branch"} {
		if _, ok := sample[k]; !ok {
			t.Fatalf("upsert payload missing %q: %#v", k, sample)
		}
	}
	if sample["doc"] != nil || sample["sig"] != nil || sample["text"] != nil {
		t.Fatalf("upsert payload must not carry large source text fields: %#v", sample)
	}

	// 第二次同样语料 -> 增量跳过（0 次 upsert），manifest 不重写
	manifestPath := agentDBManifestPath(repo, rm["collection"].(string))
	mf1, err := os.Stat(manifestPath)
	if err != nil {
		t.Fatalf("agentDB manifest missing: %v", err)
	}
	qr2, err := eng.SemanticSearch("beta", 5)
	if err != nil {
		t.Fatalf("second agentDB SemanticSearch failed: %v", err)
	}
	rm2 := qr2.Results.(map[string]interface{})
	if rm2["upserted"] != 0 || rm2["reused_vectors"] != rm2["corpus"] {
		t.Fatalf("unchanged corpus should reuse all remote vectors: %#v", rm2)
	}
	m.mu.Lock()
	upsertAfter2 := m.upsertCalls
	m.mu.Unlock()
	if upsertAfter2 != upsertAfter1 {
		t.Fatalf("upsert calls increased on unchanged corpus (%d -> %d)", upsertAfter1, upsertAfter2)
	}
	mf2, _ := os.Stat(manifestPath)
	if !os.SameFile(mf1, mf2) || !mf1.ModTime().Equal(mf2.ModTime()) {
		t.Fatalf("unchanged agentDB manifest must not be rewritten")
	}
	fiAfter, _ := os.Stat(semanticIndexPath(repo))
	if !os.SameFile(fiBefore, fiAfter) || !fiBefore.ModTime().Equal(fiAfter.ModTime()) {
		t.Fatalf("agentDB mode must not write local semantic_index.json")
	}

	// 向量搜索超时/非 2xx 时 SemanticSearch 必须返回 error 而不是空 hits 成功
	m.mu.Lock()
	m.searchDelay = 0
	m.upsertFail = http.StatusBadGateway
	m.mu.Unlock()
	// 改一个符号触发增量 upsert 失败
	_ = os.WriteFile(filepath.Join(repo, "extra.go"), []byte("package demo\nfunc NewDeltaFunc() {}\n"), 0o644)
	if _, err := eng.SemanticSearch("delta", 3); err == nil {
		t.Fatalf("agentDB upsert non-2xx must propagate as SemanticSearch error")
	}

	// 缺 CODEINTEL_AGENTDB_URL 时明确报错
	t.Setenv("CODEINTEL_AGENTDB_URL", "")
	if _, err := eng.SemanticSearch("alpha", 3); err == nil || !strings.Contains(err.Error(), agentDBBaseURLEnv) {
		t.Fatalf("missing agentDB URL must return actionable error, got %v", err)
	}
}

func TestAgentDBVectorConfigResolution(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		clearAgentDBVectorConfigEnv(t)
		cfg, err := resolveAgentDBVectorConfig()
		if err != nil {
			t.Fatalf("default config must resolve: %v", err)
		}
		if cfg.IndexingEffort != "medium" || cfg.Quantization != "sq8" || cfg.RescoreFactor != 4 ||
			cfg.RequireTenantFilter || cfg.TenantField != "owner_id" || cfg.TenantValue != "" {
			t.Fatalf("default config wrong: %+v", cfg)
		}
	})

	t.Run("overrides", func(t *testing.T) {
		clearAgentDBVectorConfigEnv(t)
		t.Setenv(agentDBIndexingEffortEnv, " HIGH ")
		t.Setenv(agentDBQuantizationEnv, "none")
		t.Setenv(agentDBRescoreFactorEnv, "1024")
		t.Setenv(agentDBRequireTenantFilterEnv, "true")
		t.Setenv(agentDBTenantFieldEnv, "tenant_id")
		t.Setenv(agentDBTenantValueEnv, "  acme  ")
		cfg, err := resolveAgentDBVectorConfig()
		if err != nil {
			t.Fatalf("valid overrides must resolve: %v", err)
		}
		if cfg.IndexingEffort != "high" || cfg.Quantization != "none" || cfg.RescoreFactor != 1024 ||
			!cfg.RequireTenantFilter || cfg.TenantField != "tenant_id" || cfg.TenantValue != "acme" {
			t.Fatalf("override config wrong: %+v", cfg)
		}
	})

	t.Run("invalid values", func(t *testing.T) {
		cases := []struct {
			name string
			env  map[string]string
			want string
		}{
			{"bad indexing effort", map[string]string{agentDBIndexingEffortEnv: "turbo"}, agentDBIndexingEffortEnv},
			{"bad quantization", map[string]string{agentDBQuantizationEnv: "pq"}, agentDBQuantizationEnv},
			{"rescore zero", map[string]string{agentDBRescoreFactorEnv: "0"}, agentDBRescoreFactorEnv},
			{"rescore too large", map[string]string{agentDBRescoreFactorEnv: "1025"}, agentDBRescoreFactorEnv},
			{"rescore not int", map[string]string{agentDBRescoreFactorEnv: "4x"}, agentDBRescoreFactorEnv},
			{"bad require bool", map[string]string{agentDBRequireTenantFilterEnv: "sometimes"}, agentDBRequireTenantFilterEnv},
			{"bad tenant field", map[string]string{agentDBTenantFieldEnv: "org_id"}, agentDBTenantFieldEnv},
			{"require without tenant value", map[string]string{
				agentDBRequireTenantFilterEnv: "true",
				agentDBTenantValueEnv:         "   ",
			}, agentDBTenantValueEnv},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clearAgentDBVectorConfigEnv(t)
				for k, v := range tc.env {
					t.Setenv(k, v)
				}
				_, err := resolveAgentDBVectorConfig()
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("invalid env must return clear error mentioning %s, got %v", tc.want, err)
				}
			})
		}
	})
}

func TestAgentDBInvalidEnvFailsBeforeAnyRequest(t *testing.T) {
	clearAgentDBVectorConfigEnv(t)
	m, srv := newMockAgentDB(t)
	t.Setenv(agentDBBaseURLEnv, srv.URL)
	t.Setenv(agentDBIndexingEffortEnv, "turbo")

	if _, err := newAgentDBVectorClientFromEnv(); err == nil || !strings.Contains(err.Error(), agentDBIndexingEffortEnv) {
		t.Fatalf("newAgentDBVectorClientFromEnv must reject invalid env, got %v", err)
	}
	// 直接构造函数也必须把同一错误保留下来，并在任何网络请求前返回。
	c := newAgentDBVectorClient(srv.URL, 2*time.Second)
	ctx := context.Background()
	if err := c.ensureCollection(ctx, "ci_bad", 4); err == nil || !strings.Contains(err.Error(), agentDBIndexingEffortEnv) {
		t.Fatalf("ensureCollection must fail on invalid env, got %v", err)
	}
	if _, _, err := c.searchSimilarWithStats(ctx, "ci_bad", []float32{1, 0, 0, 0}, 1); err == nil || !strings.Contains(err.Error(), agentDBIndexingEffortEnv) {
		t.Fatalf("search must fail on invalid env, got %v", err)
	}
	if err := c.upsertPoints(ctx, "ci_bad", []agentDBPoint{{ID: 1, Vector: []float32{1, 0, 0, 0}}}); err == nil || !strings.Contains(err.Error(), agentDBIndexingEffortEnv) {
		t.Fatalf("upsert must fail on invalid env, got %v", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.createCount != 0 || m.upsertCalls != 0 || m.searchCalls != 0 {
		t.Fatalf("invalid env must not issue requests: create=%d upsert=%d search=%d", m.createCount, m.upsertCalls, m.searchCalls)
	}
}

func TestAgentDBCollectionOptionsEnvOverrides(t *testing.T) {
	cases := []struct {
		name        string
		env         map[string]string
		wantEffort  string
		wantQuant   string
		wantRescore float64
		wantRequire bool
		wantFields  []string
	}{
		{
			name: "low-none",
			env: map[string]string{
				agentDBIndexingEffortEnv: "low",
				agentDBQuantizationEnv:   "none",
				agentDBRescoreFactorEnv:  "1",
			},
			wantEffort: "low", wantQuant: "none", wantRescore: 1, wantRequire: false,
			wantFields: []string{"source_id", "file"},
		},
		{
			name: "high-sq8-tenant",
			env: map[string]string{
				agentDBIndexingEffortEnv:      "high",
				agentDBQuantizationEnv:        "sq8",
				agentDBRescoreFactorEnv:       "1024",
				agentDBRequireTenantFilterEnv: "true",
				agentDBTenantFieldEnv:         "tenant_id",
				agentDBTenantValueEnv:         "acme",
			},
			wantEffort: "high", wantQuant: "sq8", wantRescore: 1024, wantRequire: true,
			wantFields: []string{"source_id", "file", "tenant_id"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearAgentDBVectorConfigEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			m, srv := newMockAgentDB(t)
			c := newAgentDBVectorClient(srv.URL, 2*time.Second)
			ctx := context.Background()
			if err := c.ensureCollection(ctx, "ci_opts", 8); err != nil {
				t.Fatalf("ensureCollection failed: %v", err)
			}
			if err := c.ensureCollection(ctx, "ci_opts", 8); err != nil {
				t.Fatalf("existing collection 409 must still be ignored: %v", err)
			}
			if m.createCount != 2 {
				t.Fatalf("expected 2 create attempts, got %d", m.createCount)
			}
			cb := m.collBodies[0]
			if cb["indexing_effort"] != tc.wantEffort || cb["quantization"] != tc.wantQuant ||
				cb["rescore_factor"].(float64) != tc.wantRescore {
				t.Fatalf("create options wrong: %#v", cb)
			}
			v, ok := cb["require_tenant_filter"]
			if !ok || v != tc.wantRequire {
				t.Fatalf("require_tenant_filter wrong: want %v body=%#v", tc.wantRequire, cb)
			}
			fields := cb["metadata"].(map[string]interface{})["indexed_fields"].([]interface{})
			if len(fields) != len(tc.wantFields) {
				t.Fatalf("indexed_fields = %#v, want %#v", fields, tc.wantFields)
			}
			for i, want := range tc.wantFields {
				if fields[i] != want {
					t.Fatalf("indexed_fields[%d] = %v, want %q (%#v)", i, fields[i], want, fields)
				}
			}
		})
	}
}

func TestAgentDBTenantConfigPayloadAndSearchFilter(t *testing.T) {
	cases := []struct {
		name        string
		tenantField string
		wantField   string
		tenantValue string
		require     bool
	}{
		{"default owner_id", "", "owner_id", "alice", true},
		{"tenant_id override value only", "tenant_id", "tenant_id", "team-b", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearAgentDBVectorConfigEnv(t)
			t.Setenv(agentDBRequireTenantFilterEnv, strconv.FormatBool(tc.require))
			if tc.tenantField != "" {
				t.Setenv(agentDBTenantFieldEnv, tc.tenantField)
			}
			t.Setenv(agentDBTenantValueEnv, tc.tenantValue)

			m, srv := newMockAgentDB(t)
			c := newAgentDBVectorClient(srv.URL, 2*time.Second)
			ctx := context.Background()
			if err := c.ensureCollection(ctx, "ci_tenant", 4); err != nil {
				t.Fatalf("ensureCollection failed: %v", err)
			}
			cb := m.collBodies[0]
			if cb["require_tenant_filter"] != tc.require {
				t.Fatalf("require_tenant_filter = %v, want %v", cb["require_tenant_filter"], tc.require)
			}

			origPayload := map[string]interface{}{"source_id": "a.go", "file": "a.go"}
			points := []agentDBPoint{{ID: 42, Vector: []float32{1, 0, 0, 0}, Payload: origPayload}}
			if err := c.upsertPoints(ctx, "ci_tenant", points); err != nil {
				t.Fatalf("upsertPoints failed: %v", err)
			}
			if _, mutated := origPayload[tc.wantField]; mutated {
				t.Fatalf("upsertPoints must not mutate caller payload map")
			}
			m.mu.Lock()
			items := m.lastUpsertReq["items"].([]interface{})
			gotPayload := items[0].(map[string]interface{})["payload"].(map[string]interface{})
			m.mu.Unlock()
			if gotPayload[tc.wantField] != tc.tenantValue {
				t.Fatalf("upsert payload missing tenant field %s=%q: %#v", tc.wantField, tc.tenantValue, gotPayload)
			}
			if gotPayload["source_id"] != "a.go" {
				t.Fatalf("upsert payload lost base fields: %#v", gotPayload)
			}

			res, stats, err := c.searchSimilarWithStats(ctx, "ci_tenant", []float32{1, 0, 0, 0}, 2)
			if err != nil {
				t.Fatalf("searchSimilarWithStats failed: %v", err)
			}
			if len(res) != 1 || stats == nil {
				t.Fatalf("unexpected search result: res=%#v stats=%#v", res, stats)
			}
			m.mu.Lock()
			filter, _ := m.lastSearchReq["filter"].(map[string]interface{})
			m.mu.Unlock()
			if len(filter) != 1 || filter[tc.wantField] != tc.tenantValue {
				t.Fatalf("search request filter = %#v, want {%s: %s}", filter, tc.wantField, tc.tenantValue)
			}
		})
	}

	t.Run("require without value errors", func(t *testing.T) {
		clearAgentDBVectorConfigEnv(t)
		m, srv := newMockAgentDB(t)
		t.Setenv(agentDBBaseURLEnv, srv.URL)
		t.Setenv(agentDBRequireTenantFilterEnv, "true")
		t.Setenv(agentDBTenantValueEnv, "   ")

		if _, err := newAgentDBVectorClientFromEnv(); err == nil ||
			!strings.Contains(err.Error(), agentDBRequireTenantFilterEnv) ||
			!strings.Contains(err.Error(), agentDBTenantValueEnv) {
			t.Fatalf("require tenant filter without value must error clearly, got %v", err)
		}
		c := newAgentDBVectorClient(srv.URL, time.Second)
		ctx := context.Background()
		if err := c.ensureCollection(ctx, "ci_tenant", 4); err == nil {
			t.Fatalf("ensureCollection must reject require-without-value")
		}
		if err := c.upsertPoints(ctx, "ci_tenant", []agentDBPoint{{ID: 1, Vector: []float32{1, 0, 0, 0}}}); err == nil {
			t.Fatalf("upsert must reject require-without-value")
		}
		if _, err := c.searchSimilar(ctx, "ci_tenant", []float32{1, 0, 0, 0}, 1); err == nil {
			t.Fatalf("search must reject require-without-value instead of sending unfiltered request")
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.createCount != 0 || m.upsertCalls != 0 || m.searchCalls != 0 {
			t.Fatalf("require-without-value must not issue requests: create=%d upsert=%d search=%d", m.createCount, m.upsertCalls, m.searchCalls)
		}
	})
}

func TestAgentDBSearchStatsParsedAndExposed(t *testing.T) {
	clearAgentDBVectorConfigEnv(t)
	m, srv := newMockAgentDB(t)
	m.mu.Lock()
	m.searchStats = map[string]interface{}{
		"partial": true, "scanned": 17, "total": 99, "exact": false,
		"filterApprox": true, "visited_count": 53, "budget_exhausted": true,
		"quantized": true, "rescored": 7,
	}
	m.mu.Unlock()
	repo := semWriteTinyRepo(t)
	ollamaSrv, _ := semMockOllama(t, []string{"stats-embed:latest"}, http.StatusOK)
	t.Setenv("CODEINTEL_VECTOR_STORE", "agentdb")
	t.Setenv("CODEINTEL_AGENTDB_URL", srv.URL)
	t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", t.TempDir())
	t.Setenv("CODEINTEL_EMBED_BASE", ollamaSrv.URL)
	t.Setenv("CODEINTEL_EMBED_MODEL", "stats-embed")

	eng := NewEngine(repo)
	qr, err := eng.SemanticSearch("alpha compute", 3)
	if err != nil {
		t.Fatalf("SemanticSearch failed: %v", err)
	}
	rm, ok := qr.Results.(map[string]interface{})
	if !ok {
		t.Fatalf("Results must be map, got %T", qr.Results)
	}
	for _, k := range []string{"hits", "corpus", "provider", "vector_store", "collection", "score_note", "note"} {
		if _, ok := rm[k]; !ok {
			t.Fatalf("existing result key %q missing: %#v", k, rm)
		}
	}
	stats, ok := rm[agentDBVectorStatsKey].(map[string]interface{})
	if !ok {
		t.Fatalf("results[%s] must be map[string]interface{}, got %T", agentDBVectorStatsKey, rm[agentDBVectorStatsKey])
	}
	wantStats := map[string]interface{}{
		"partial": true, "scanned": 17, "total": 99, "exact": false,
		"filterApprox": true, "visited_count": 53, "budget_exhausted": true,
		"quantized": true, "rescored": 7,
	}
	if len(stats) != len(wantStats) {
		t.Fatalf("parsed stats = %#v, want %#v", stats, wantStats)
	}
	for k, want := range wantStats {
		if stats[k] != want {
			t.Fatalf("stats[%q] = %#v, want %#v (all=%#v)", k, stats[k], want, stats)
		}
	}

	// 工具输出 JSON 中必须保留 vector_stats 字段名与全部统计字段。
	rawOut := MarshalQueryResultsForTool(qr)
	var decoded map[string]interface{}
	if err := json.Unmarshal([]byte(rawOut), &decoded); err != nil {
		t.Fatalf("tool output JSON invalid: %v", err)
	}
	vs, ok := decoded[agentDBVectorStatsKey].(map[string]interface{})
	if !ok {
		t.Fatalf("tool output missing vector_stats object: %s", rawOut)
	}
	if vs["partial"] != true || vs["scanned"].(float64) != 17 || vs["total"].(float64) != 99 ||
		vs["exact"] != false || vs["filterApprox"] != true || vs["visited_count"].(float64) != 53 ||
		vs["budget_exhausted"] != true || vs["quantized"] != true || vs["rescored"].(float64) != 7 {
		t.Fatalf("vector_stats JSON fields wrong: %#v", vs)
	}
}

func TestSemanticSearchAgentDBTenantConfigSyncAndBackground(t *testing.T) {
	t.Run("sync", func(t *testing.T) {
		clearAgentDBVectorConfigEnv(t)
		repo := semWriteTinyRepo(t)
		m, srv := newMockAgentDB(t)
		ollamaSrv, _ := semMockOllama(t, []string{"tenant-embed:latest"}, http.StatusOK)
		t.Setenv("CODEINTEL_VECTOR_STORE", "agentdb")
		t.Setenv("CODEINTEL_AGENTDB_URL", srv.URL)
		t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", t.TempDir())
		t.Setenv("CODEINTEL_EMBED_BASE", ollamaSrv.URL)
		t.Setenv("CODEINTEL_EMBED_MODEL", "tenant-embed")
		t.Setenv(agentDBRequireTenantFilterEnv, "true")
		t.Setenv(agentDBTenantFieldEnv, "owner_id")
		t.Setenv(agentDBTenantValueEnv, "alice")

		eng := NewEngine(repo)
		qr, err := eng.SemanticSearch("alpha compute", 3)
		if err != nil {
			t.Fatalf("SemanticSearch failed: %v", err)
		}
		rm := qr.Results.(map[string]interface{})
		if rm[agentDBVectorStatsKey] == nil {
			t.Fatalf("agentDB results must expose vector_stats: %#v", rm)
		}
		m.mu.Lock()
		upsertCalls := m.upsertCalls
		searchCalls := m.searchCalls
		items := m.lastUpsertReq["items"].([]interface{})
		filter, _ := m.lastSearchReq["filter"].(map[string]interface{})
		cb := m.collBodies[0]
		m.mu.Unlock()
		if upsertCalls == 0 || searchCalls != 1 || len(items) == 0 {
			t.Fatalf("expected upsert+search, got upsert=%d search=%d items=%d", upsertCalls, searchCalls, len(items))
		}
		for _, it := range items {
			payload := it.(map[string]interface{})["payload"].(map[string]interface{})
			if payload["owner_id"] != "alice" {
				t.Fatalf("sync upsert payload missing tenant owner_id=alice: %#v", payload)
			}
		}
		if filter["owner_id"] != "alice" {
			t.Fatalf("sync search request filter wrong: %#v", filter)
		}
		if cb["require_tenant_filter"] != true || cb["indexing_effort"] != "medium" || cb["quantization"] != "sq8" {
			t.Fatalf("create body missing tenant/options: %#v", cb)
		}

		// 相同租户配置下语料未变：manifest 记录租户身份，第二次查询不应重复 upsert。
		q2, err := eng.SemanticSearch("beta", 3)
		if err != nil {
			t.Fatalf("second SemanticSearch failed: %v", err)
		}
		if q2.Results.(map[string]interface{})["vector_stats"] == nil {
			t.Fatalf("second query must also expose vector_stats")
		}
		m.mu.Lock()
		upsertAfter2 := m.upsertCalls
		m.mu.Unlock()
		if upsertAfter2 != upsertCalls {
			t.Fatalf("unchanged tenant manifest should reuse vectors: upsert %d -> %d", upsertCalls, upsertAfter2)
		}
	})

	t.Run("background", func(t *testing.T) {
		clearAgentDBVectorConfigEnv(t)
		repo := semWriteTinyRepo(t)
		cleanRepo := filepath.Clean(repo)
		m, srv := newMockAgentDB(t)
		ollamaSrv, _ := semMockOllama(t, []string{"tenant-embed:latest"}, http.StatusOK)
		t.Setenv("CODEINTEL_VECTOR_STORE", "agentdb")
		t.Setenv("CODEINTEL_AGENTDB_URL", srv.URL)
		t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", t.TempDir())
		t.Setenv("CODEINTEL_EMBED_BASE", ollamaSrv.URL)
		t.Setenv("CODEINTEL_EMBED_MODEL", "tenant-embed")
		t.Setenv("CODEINTEL_SEMANTIC_SYNC_MAX_PENDING", "0")
		t.Setenv(agentDBRequireTenantFilterEnv, "true")
		t.Setenv(agentDBTenantValueEnv, "bg-tenant")
		t.Cleanup(func() {
			closeAllSemanticBackgroundBuilds()
			waitSemanticBgIdle(t, cleanRepo, 10*time.Second)
		})

		eng := NewEngine(repo)
		qr, err := eng.SemanticSearch("alpha compute", 2)
		if err != nil {
			t.Fatalf("SemanticSearch (background) failed: %v", err)
		}
		rm := qr.Results.(map[string]interface{})
		if rm["building"] != true {
			t.Fatalf("expected building:true for background path: %#v", rm)
		}
		if rm[agentDBVectorStatsKey] == nil {
			t.Fatalf("background-path query must expose vector_stats: %#v", rm)
		}
		m.mu.Lock()
		filter, _ := m.lastSearchReq["filter"].(map[string]interface{})
		m.mu.Unlock()
		if filter == nil || filter["owner_id"] != "bg-tenant" {
			t.Fatalf("background-path search filter wrong: %#v", filter)
		}

		waitSemanticBgIdle(t, cleanRepo, 10*time.Second)
		st := getSemanticBgState(cleanRepo)
		if _, bgErr := semanticBgStatus(st); bgErr != "" {
			t.Fatalf("background build failed: %s", bgErr)
		}
		m.mu.Lock()
		items := m.lastUpsertReq["items"].([]interface{})
		m.mu.Unlock()
		if len(items) == 0 {
			t.Fatalf("background build did not upsert points")
		}
		for _, it := range items {
			payload := it.(map[string]interface{})["payload"].(map[string]interface{})
			if payload["owner_id"] != "bg-tenant" {
				t.Fatalf("background upsert payload missing tenant owner_id=bg-tenant: %#v", payload)
			}
		}
	})
}

func TestSemanticSearchAgentDBTenantConfigChangeReupserts(t *testing.T) {
	clearAgentDBVectorConfigEnv(t)
	repo := semWriteTinyRepo(t)
	m, srv := newMockAgentDB(t)
	ollamaSrv, _ := semMockOllama(t, []string{"tenant-embed:latest"}, http.StatusOK)
	t.Setenv("CODEINTEL_VECTOR_STORE", "agentdb")
	t.Setenv("CODEINTEL_AGENTDB_URL", srv.URL)
	t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", t.TempDir())
	t.Setenv("CODEINTEL_EMBED_BASE", ollamaSrv.URL)
	t.Setenv("CODEINTEL_EMBED_MODEL", "tenant-embed")
	eng := NewEngine(repo)

	if _, err := eng.SemanticSearch("alpha", 3); err != nil {
		t.Fatalf("initial SemanticSearch failed: %v", err)
	}
	m.mu.Lock()
	upsertAfter1 := m.upsertCalls
	firstPayload := m.lastUpsertReq["items"].([]interface{})[0].(map[string]interface{})["payload"].(map[string]interface{})
	m.mu.Unlock()
	if upsertAfter1 == 0 {
		t.Fatalf("initial query should upsert vectors")
	}
	if _, has := firstPayload["owner_id"]; has {
		t.Fatalf("no-tenant payload must not contain owner_id: %#v", firstPayload)
	}

	// 之后启用租户：旧 manifest 记录无租户身份，必须全量重写 payload 后再带过滤检索。
	t.Setenv(agentDBRequireTenantFilterEnv, "true")
	t.Setenv(agentDBTenantValueEnv, "alice")
	if _, err := eng.SemanticSearch("alpha", 3); err != nil {
		t.Fatalf("tenant SemanticSearch failed: %v", err)
	}
	m.mu.Lock()
	upsertAfter2 := m.upsertCalls
	items := m.lastUpsertReq["items"].([]interface{})
	filter, _ := m.lastSearchReq["filter"].(map[string]interface{})
	m.mu.Unlock()
	if upsertAfter2 <= upsertAfter1 {
		t.Fatalf("enabling tenant config must force re-upsert: upsert %d -> %d", upsertAfter1, upsertAfter2)
	}
	for _, it := range items {
		payload := it.(map[string]interface{})["payload"].(map[string]interface{})
		if payload["owner_id"] != "alice" {
			t.Fatalf("re-upserted payload missing tenant owner_id=alice: %#v", payload)
		}
	}
	if filter["owner_id"] != "alice" {
		t.Fatalf("search after enabling tenant must carry filter, got %#v", filter)
	}

	// 相同租户配置再次查询：manifest 已记录 tenant，复用不再 upsert。
	if _, err := eng.SemanticSearch("alpha", 3); err != nil {
		t.Fatalf("repeat tenant SemanticSearch failed: %v", err)
	}
	m.mu.Lock()
	upsertAfter3 := m.upsertCalls
	m.mu.Unlock()
	if upsertAfter3 != upsertAfter2 {
		t.Fatalf("unchanged tenant manifest should reuse vectors: upsert %d -> %d", upsertAfter2, upsertAfter3)
	}
}
