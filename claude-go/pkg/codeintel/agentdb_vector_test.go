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
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"hits": hits})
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
