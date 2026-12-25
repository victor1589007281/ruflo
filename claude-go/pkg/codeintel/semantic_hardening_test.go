package codeintel

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestAgentDBEnsureCollectionStrictRulesAndDrop(t *testing.T) {
	type stub struct {
		code   int
		body   string
		getDim int // >0 时 GET 集合返回该维度（0 则返回 404 模拟不支持查询）
	}
	var cur stub
	var createPaths []string
	var lastCreateBody map[string]interface{}
	existingCols := map[string]bool{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			// 验证创建接口严格带末尾斜杠
			if r.URL.Path != "/v1/vector/collections/" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"NOT_FOUND","message":"route"}}`))
				return
			}
			createPaths = append(createPaths, r.URL.Path)
			_ = json.NewDecoder(r.Body).Decode(&lastCreateBody)
			w.WriteHeader(cur.code)
			_, _ = w.Write([]byte(cur.body))
			return
		}
		if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/vector/collections/") {
			if cur.getDim <= 0 {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"NOT_FOUND"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"name": "ci_test_col", "dimension": cur.getDim,
			})
			return
		}
		if r.Method == http.MethodDelete {
			name := strings.TrimPrefix(r.URL.Path, "/v1/vector/collections/")
			if strings.HasPrefix(name, "fail") {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":"INTERNAL","message":"boom"}}`))
				return
			}
			if !existingCols[name] {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"NOT_FOUND","message":"collection not found"}}`))
				return
			}
			delete(existingCols, name)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := newAgentDBVectorClient(srv.URL, 2*time.Second)
	ctx := t.Context()

	cases := []struct {
		name    string
		code    int
		body    string
		wantErr bool
	}{
		{"created 201", 201, `{"ok":true}`, false},
		{"ok 200", 200, `{"ok":true}`, false},
		{"conflict 409", 409, `{"error":{"code":"COLLECTION_EXISTS","message":"collection exists"}}`, false},
		{"bad request already exists 400", 400, `{"error":{"code":"BAD_REQUEST","message":"Collection ALREADY EXISTS"}}`, false},
		{"plain bad request dimension 400", 400, `{"error":{"code":"BAD_REQUEST","message":"invalid vector dimension: must be positive"}}`, true},
		{"dimension mismatch 400", 400, `{"error":"dimension mismatch: collection has 768 dimensions, got 1024"}`, true},
		{"409 with mismatched dimension field", 409, `{"error":"COLLECTION_EXISTS","dimension":768}`, true},
		{"409 matching dimension field", 409, `{"error":"COLLECTION_EXISTS","dimension":1024}`, false},
		{"internal error 500", 500, `{"error":{"code":"INTERNAL","message":"disk full"}}`, true},
		{"bad gateway 502", 502, `bad gateway`, true},
	}
	for _, tc := range cases {
		cur = stub{code: tc.code, body: tc.body}
		err := c.ensureCollection(ctx, "ci_test_col", 1024)
		if (err != nil) != tc.wantErr {
			t.Fatalf("%s: wantErr=%v, got err=%v", tc.name, tc.wantErr, err)
		}
	}
	for _, p := range createPaths {
		if !strings.HasSuffix(p, "/") {
			t.Fatalf("create collection path must end with slash, got %q", p)
		}
	}
	meta, ok := lastCreateBody["metadata"].(map[string]interface{})
	if !ok || meta["indexed_fields"] == nil {
		t.Fatalf("indexed_fields must be inside metadata object: %#v", lastCreateBody)
	}

	// Drop: 404 -> nil，2xx -> nil，500 -> error
	if err := c.DropCollection(ctx, "missing-col"); err != nil {
		t.Fatalf("DropCollection 404 must be idempotent nil, got %v", err)
	}
	existingCols["real-col"] = true
	if err := c.DropCollection(ctx, "real-col"); err != nil {
		t.Fatalf("DropCollection 200 failed: %v", err)
	}
	if existingCols["real-col"] {
		t.Fatalf("DropCollection did not send DELETE to server")
	}
	if err := c.DropCollection(ctx, "fail-col"); err == nil {
		t.Fatalf("DropCollection 500 must return error")
	}

	// 409 但 GET 集合返回不匹配维度 -> 清晰报错；GET 返回匹配维度 -> nil
	cur = stub{code: 409, body: `{"error":{"code":"COLLECTION_EXISTS"}}`, getDim: 768}
	if err := c.ensureCollection(ctx, "ci_test_col", 1024); err == nil || !strings.Contains(err.Error(), "维度不符") {
		t.Fatalf("409 with GET dim=768 must report clear dimension error, got %v", err)
	}
	cur.getDim = 1024
	if err := c.ensureCollection(ctx, "ci_test_col", 1024); err != nil {
		t.Fatalf("409 with GET dim=1024 should succeed: %v", err)
	}
}

func TestDetectSemanticBranchFourScenarios(t *testing.T) {
	// 1) 普通 .git 目录
	repo1 := t.TempDir()
	mustWriteFile(t, filepath.Join(repo1, ".git", "HEAD"), "ref: refs/heads/feat/r3-semantic\n")
	if got := detectSemanticBranch(repo1); got != "feat/r3-semantic" {
		t.Fatalf("normal .git branch = %q", got)
	}

	// 2) worktree .git 文件（绝对与相对 gitdir 都测）
	wtGitDir := filepath.Join(t.TempDir(), "repo.git", "worktrees", "wt1")
	mustWriteFile(t, filepath.Join(wtGitDir, "HEAD"), "ref: refs/heads/worktree-branch\n")
	repo2 := t.TempDir()
	mustWriteFile(t, filepath.Join(repo2, ".git"), "gitdir: "+wtGitDir+"\n")
	if got := detectSemanticBranch(repo2); got != "worktree-branch" {
		t.Fatalf("worktree absolute gitdir branch = %q", got)
	}
	// 相对 gitdir（相对于 worktree 根目录解析）
	wtParent := t.TempDir()
	relGitDir := filepath.Join(wtParent, "mainrepo", ".git", "worktrees", "wt2")
	mustWriteFile(t, filepath.Join(relGitDir, "HEAD"), "ref: refs/heads/rel-wt-branch\n")
	wtRepo := filepath.Join(wtParent, "wt2-worktree")
	mustWriteFile(t, filepath.Join(wtRepo, ".git"), "gitdir: ../mainrepo/.git/worktrees/wt2\n")
	if got := detectSemanticBranch(wtRepo); got != "rel-wt-branch" {
		t.Fatalf("worktree relative gitdir branch = %q", got)
	}

	// 3) detached HEAD -> 短 sha
	repo3 := t.TempDir()
	sha := "0123456789abcdef0123456789abcdef01234567"
	mustWriteFile(t, filepath.Join(repo3, ".git", "HEAD"), sha+"\n")
	if got := detectSemanticBranch(repo3); got != sha[:7] {
		t.Fatalf("detached branch = %q, want %q", got, sha[:7])
	}

	// 4) 缺失 .git -> fallback main
	repo4 := t.TempDir()
	if got := detectSemanticBranch(repo4); got != "main" {
		t.Fatalf("missing .git branch = %q, want main", got)
	}
}

func TestAgentDBScoreIsDistanceConvertedToSimilarity(t *testing.T) {
	// 返回固定 cosine distance 的 hits，验证 searchSimilar 与 SemanticSearch 的 1-score 转换
	adb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/vector/collections/":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case strings.HasSuffix(r.URL.Path, "/search"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"hits": []map[string]interface{}{
					{"id": 1, "score": 0.05, "payload": map[string]interface{}{"symbol_name": "Best", "file": "a.go", "line": 1}},
					{"id": 2, "score": 0.90, "payload": map[string]interface{}{"symbol_name": "Worst", "file": "b.go", "line": 2}},
					{"id": 3, "score": 0.40, "payload": map[string]interface{}{"symbol_name": "Mid", "file": "c.go", "line": 3}},
				},
			})
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer adb.Close()
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"models": []map[string]string{{"name": "bge-m3"}}})
			return
		}
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		vecs := make([][]float32, len(req.Input))
		for i := range req.Input {
			vecs[i] = []float32{1, 0, 0, 0}
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"embeddings": vecs})
	}))
	defer ollama.Close()

	c := newAgentDBVectorClient(adb.URL, 2*time.Second)
	res, err := c.searchSimilar(t.Context(), "ci_x", []float32{1, 0}, 3)
	if err != nil || len(res) != 3 {
		t.Fatalf("searchSimilar failed: %v", err)
	}
	if res[0].ID != 1 || math.Abs(res[0].Similarity-0.95) > 1e-9 ||
		res[1].ID != 3 || math.Abs(res[1].Similarity-0.60) > 1e-9 ||
		res[2].ID != 2 || math.Abs(res[2].Similarity-0.10) > 1e-9 {
		t.Fatalf("similarity must be 1-score sorted desc: %#v", res)
	}

	t.Setenv("CODEINTEL_VECTOR_STORE", "agentdb")
	t.Setenv("CODEINTEL_AGENTDB_URL", adb.URL)
	t.Setenv("CODEINTEL_EMBED_BASE", ollama.URL)
	t.Setenv("CODEINTEL_EMBED_MODEL", "bge-m3")
	t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", t.TempDir())
	repo := semWriteTinyRepo(t)
	qr, err := NewEngine(repo).SemanticSearch("best", 3)
	if err != nil {
		t.Fatalf("SemanticSearch failed: %v", err)
	}
	hits := qr.Results.(map[string]interface{})["hits"].([]SemanticHit)
	if len(hits) != 3 || hits[0].Name != "Best" || math.Abs(hits[0].Score-0.95) > 1e-6 || math.Abs(hits[2].Score-0.10) > 1e-6 {
		t.Fatalf("SemanticHit.Score must be 1-cosineDistance: %#v", hits)
	}
}

// vectorMockAgentDB 支持大语料测试的内存 agentDB mock。
type vectorMockAgentDB struct {
	mu          sync.Mutex
	points      map[uint64]agentDBPoint
	collections map[string]int // name -> dim
	dims        []int          // 创建时收到的 dimension
}

func newVectorMockAgentDB(t *testing.T) (*vectorMockAgentDB, *httptest.Server) {
	m := &vectorMockAgentDB{points: map[uint64]agentDBPoint{}, collections: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		p := r.URL.Path
		switch {
		case r.Method == http.MethodPost && p == "/v1/vector/collections/":
			var body struct {
				Name      string `json:"name"`
				Dimension int    `json:"dimension"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			m.dims = append(m.dims, body.Dimension)
			if _, ok := m.collections[body.Name]; ok {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":{"code":"COLLECTION_EXISTS","message":"collection exists"}}`))
				return
			}
			m.collections[body.Name] = body.Dimension
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/points/delete"):
			var body struct {
				IDs []uint64 `json:"ids"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, id := range body.IDs {
				delete(m.points, id)
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"deleted": len(body.IDs)})
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/points"):
			var body struct {
				Items []agentDBPoint `json:"items"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			for _, it := range body.Items {
				m.points[it.ID] = it
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/search"):
			var req struct {
				Vector []float32 `json:"vector"`
				TopK   int       `json:"top_k"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			type hitPair struct {
				pt   agentDBPoint
				dist float64
			}
			pairs := make([]hitPair, 0, len(m.points))
			for _, pt := range m.points {
				var dot float64
				for i := 0; i < len(req.Vector) && i < len(pt.Vector); i++ {
					dot += float64(req.Vector[i]) * float64(pt.Vector[i])
				}
				pairs = append(pairs, hitPair{pt, 1 - dot})
			}
			sort.Slice(pairs, func(i, j int) bool { return pairs[i].dist < pairs[j].dist })
			hits := make([]map[string]interface{}, 0, req.TopK)
			for i := 0; i < len(pairs) && i < req.TopK; i++ {
				hits = append(hits, map[string]interface{}{
					"id": pairs[i].pt.ID, "score": pairs[i].dist, "payload": pairs[i].pt.Payload,
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"hits": hits})
		case r.Method == http.MethodDelete && strings.HasPrefix(p, "/v1/vector/collections/"):
			name := strings.TrimPrefix(p, "/v1/vector/collections/")
			if _, ok := m.collections[name]; !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":"NOT_FOUND"}}`))
				return
			}
			delete(m.collections, name)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return m, srv
}

func writeCorpusRepo(t *testing.T, symbolCount int) string {
	t.Helper()
	repo := t.TempDir()
	mustWriteFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/feat/semantic-branch\n")
	var b strings.Builder
	b.WriteString("package corpus\n\n")
	for i := 0; i < symbolCount; i++ {
		fmt.Fprintf(&b, "// ColdSymbol%04d computes batch vector index %d.\n", i, i)
		fmt.Fprintf(&b, "func ColdSymbol%04d() int { return %d }\n\n", i, i)
	}
	mustWriteFile(t, filepath.Join(repo, "corpus.go"), b.String())
	return repo
}

func snapshotTreeFiles(t *testing.T, root string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		fi, err := d.Info()
		if err == nil {
			out[rel] = fi.ModTime().UnixNano()
		}
		return nil
	})
	return out
}

func waitSemanticBgIdle(t *testing.T, repo string, timeout time.Duration) {
	t.Helper()
	st := getSemanticBgState(repo)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		running, _ := semanticBgStatus(st)
		if !running {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("semantic background build still running after %s", timeout)
}

func TestAgentDBNonBlockingColdBuildRateLimitAndCheckpoint(t *testing.T) {
	const totalSymbols = 120
	repo := writeCorpusRepo(t, totalSymbols)
	cleanRepo := filepath.Clean(repo)
	beforeTree := snapshotTreeFiles(t, repo)

	_, adbSrv := newVectorMockAgentDB(t)

	// 慢 Ollama：每批 sleep 30ms；记录 batch 大小与并发 batch 峰值；批 17 处设确定性 checkpoint 卡点
	const embedDelay = 30 * time.Millisecond
	var batchCalls atomic.Int32
	var maxBatchSize atomic.Int32
	var curBatchConc atomic.Int32
	var maxBatchConc atomic.Int32

	gateReached := make(chan struct{})
	var gateOnce sync.Once
	gate := make(chan struct{})
	var closeGateOnce sync.Once
	closeGate := func() { closeGateOnce.Do(func() { close(gate) }) }

	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"models": []map[string]string{{"name": "bge-m3:latest"}}})
		case "/api/embed":
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			isBatch := len(req.Input) > 1
			if isBatch {
				n := batchCalls.Add(1)
				if int32(len(req.Input)) > maxBatchSize.Load() {
					maxBatchSize.Store(int32(len(req.Input)))
				}
				cc := curBatchConc.Add(1)
				for {
					old := maxBatchConc.Load()
					if cc <= old || maxBatchConc.CompareAndSwap(old, cc) {
						break
					}
				}
				defer curBatchConc.Add(-1)
				// 在第 17 批（已完成 16 批 = 64 条文档）后阻塞，验证 checkpoint 已落盘
				if n == 17 {
					gateOnce.Do(func() { close(gateReached) })
					select {
					case <-gate:
					case <-time.After(10 * time.Second):
					}
				}
			}
			time.Sleep(embedDelay)
			vecs := make([][]float32, len(req.Input))
			for i, s := range req.Input {
				// 1024 维向量，与 bge-m3 维度一致
				v := ngramVector(s)
				vecs[i] = v
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"embeddings": vecs})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ollama.Close()

	cacheDir := t.TempDir()
	t.Setenv("CODEINTEL_VECTOR_STORE", "agentdb")
	t.Setenv("CODEINTEL_AGENTDB_URL", adbSrv.URL)
	t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", cacheDir)
	t.Setenv("CODEINTEL_EMBED_BASE", ollama.URL)
	t.Setenv("CODEINTEL_EMBED_MODEL", "bge-m3")
	t.Setenv("CODEINTEL_SEMANTIC_SYNC_MAX_PENDING", "20")
	t.Setenv("CODEINTEL_SEMANTIC_EMBED_BATCH", "4")
	t.Setenv("CODEINTEL_SEMANTIC_BATCH_INTERVAL_MS", "5")
	t.Setenv("CODEINTEL_SEMANTIC_CHECKPOINT_BATCHES", "4")
	t.Setenv("CODEINTEL_SEMANTIC_BG_TIMEOUT_SEC", "60")
	// 注意：上面 newVectorMockAgentDB 的 t.Cleanup(srv.Close) 先注册会后执行，这里清理 bg 先跑
	t.Cleanup(func() {
		closeGate() // 防 gate 未关闭卡住
		closeAllSemanticBackgroundBuilds()
		waitSemanticBgIdle(t, cleanRepo, 5*time.Second)
	})

	eng := NewEngine(repo)

	// 第一次查询：pending=120 > 阈值 20，必须立即返回（远小于 30 批 * 30ms = 900ms+ 的全量时间）
	t0 := time.Now()
	qr, err := eng.SemanticSearch("ColdSymbol0001 compute", 5)
	dur := time.Since(t0)
	if err != nil {
		t.Fatalf("first query failed: %v", err)
	}
	if dur > 500*time.Millisecond {
		t.Fatalf("cold query took %s, expected non-blocking <500ms", dur)
	}
	rm := qr.Results.(map[string]interface{})
	if rm["building"] != true {
		t.Fatalf("first cold query must report building:true, got %#v", rm)
	}
	if rm["pending"].(int) != totalSymbols || rm["corpus"].(int) != totalSymbols {
		t.Fatalf("building response pending/corpus wrong: %#v", rm)
	}
	if _, ok := rm["hits"].([]SemanticHit); !ok {
		t.Fatalf("hits field must remain []SemanticHit type: %T", rm["hits"])
	}

	// 并发再发多个查询：全部快速返回，不会触发第二个后台构建
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			qstart := time.Now()
			q2, err := NewEngine(repo).SemanticSearch("ColdSymbol0002", 3)
			if err != nil || q2 == nil || time.Since(qstart) > 500*time.Millisecond {
				t.Errorf("concurrent query during build failed or slow: %v %s", err, time.Since(qstart))
			}
		}()
	}
	wg.Wait()

	// 等第 17 批卡点到达（前面 16 批 * 4 = 64 条已 upsert，且每 4 批 checkpoint 已写盘）
	select {
	case <-gateReached:
	case <-time.After(10 * time.Second):
		t.Fatal("background build did not reach batch 17 gate")
	}

	// 后台构建正在跑时，另一个小查询也要立即返回 building:true
	t1 := time.Now()
	qrMid, err := eng.SemanticSearch("ColdSymbol0010", 3)
	if err != nil || time.Since(t1) > 500*time.Millisecond {
		t.Fatalf("mid-build query slow or error: %v %s", err, time.Since(t1))
	}
	if qrMid.Results.(map[string]interface{})["building"] != true {
		t.Fatalf("mid-build query must report building:true: %#v", qrMid.Results)
	}

	// 精确验证 checkpoint manifest：在 gate 放行前，points 数应为 64（16 批 * 4 条，第 17 批还没 upsert）
	coll := agentDBCollectionName(cleanRepo, "feat/semantic-branch")
	if rm["collection"] != coll {
		t.Fatalf("collection must be derived from real git branch: got %v want %s", rm["collection"], coll)
	}
	midManifest := loadAgentDBManifest(repo, coll)
	if midManifest == nil || len(midManifest.Points) != 64 {
		var got int
		if midManifest != nil {
			got = len(midManifest.Points)
		}
		t.Fatalf("checkpoint manifest at batch 17 should have 64 upserted points, got %d", got)
	}

	// 放行卡点 -> 等待后台构建完成
	closeGate()
	waitSemanticBgIdle(t, cleanRepo, 30*time.Second)

	finalManifest := loadAgentDBManifest(repo, coll)
	if finalManifest == nil || len(finalManifest.Points) != totalSymbols || finalManifest.Dimension != 1024 {
		t.Fatalf("final manifest incomplete: %#v", finalManifest != nil)
	}

	// 验证批次限速：所有 batch 请求 <= 4，总批次数恰好 ceil(120/4)=30（单飞无双跑），并发 batch 峰值 == 1
	wantBatches := totalSymbols / 4
	if batchCalls.Load() != int32(wantBatches) {
		t.Fatalf("batch embed calls = %d, want %d (singleflight violation or duplicate embed)", batchCalls.Load(), wantBatches)
	}
	if maxBatchSize.Load() > 4 {
		t.Fatalf("max batch size = %d, want <=4", maxBatchSize.Load())
	}
	if maxBatchConc.Load() != 1 {
		t.Fatalf("max concurrent batch embeds = %d, want 1 (sequential background build)", maxBatchConc.Load())
	}

	// 完成后再查：building:false, pending:0，直接返回检索结果
	qrAfter, err := eng.SemanticSearch("ColdSymbol0001", 3)
	if err != nil {
		t.Fatalf("post-build query failed: %v", err)
	}
	rmAfter := qrAfter.Results.(map[string]interface{})
	if rmAfter["building"] != false || rmAfter["pending"] != 0 || rmAfter["reused_vectors"] != totalSymbols {
		t.Fatalf("post-build metadata wrong: %#v", rmAfter)
	}
	if hits := rmAfter["hits"].([]SemanticHit); len(hits) == 0 {
		t.Fatalf("post-build search should return hits from remote vectors")
	}

	// 仓库目录零污染：没有任何新增文件（也没有 .claude-code-intel）
	afterTree := snapshotTreeFiles(t, repo)
	for p, mt := range afterTree {
		if oldMT, ok := beforeTree[p]; !ok || oldMT != mt {
			t.Fatalf("repo worktree was modified by agentdb semantic build: %s", p)
		}
	}
	if _, err := os.Stat(filepath.Join(repo, ".claude-code-intel")); !os.IsNotExist(err) {
		t.Fatalf(".claude-code-intel must not be created inside repo: %v", err)
	}
	// manifest 在外部缓存目录
	if _, err := os.Stat(agentDBManifestPath(repo, coll)); err != nil {
		t.Fatalf("manifest should exist in external cache dir: %v", err)
	}
}

func TestAgentDBBackgroundFailureBackoffAndCacheOutsideRepoDefault(t *testing.T) {
	repo := writeCorpusRepo(t, 30)
	cleanRepo := filepath.Clean(repo)
	_, adbSrv := newVectorMockAgentDB(t)

	var failBatches atomic.Bool
	failBatches.Store(true)
	var failedBatchCalls atomic.Int32

	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"models": []map[string]string{{"name": "bge-m3"}}})
		case "/api/embed":
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if failBatches.Load() && len(req.Input) > 1 {
				failedBatchCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"gpu busy"}`))
				return
			}
			vecs := make([][]float32, len(req.Input))
			for i := range req.Input {
				vecs[i] = ngramVector(req.Input[i])
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"embeddings": vecs})
		}
	}))
	defer ollama.Close()

	t.Setenv("CODEINTEL_VECTOR_STORE", "agentdb")
	t.Setenv("CODEINTEL_AGENTDB_URL", adbSrv.URL)
	// 故意不设置 CODEINTEL_SEMANTIC_CACHE_DIR，验证 agentdb 默认缓存落 HOME 下而不是仓库内
	t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", "")
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("CODEINTEL_EMBED_BASE", ollama.URL)
	t.Setenv("CODEINTEL_EMBED_MODEL", "bge-m3")
	t.Setenv("CODEINTEL_SEMANTIC_SYNC_MAX_PENDING", "4")
	t.Setenv("CODEINTEL_SEMANTIC_EMBED_BATCH", "4")
	t.Setenv("CODEINTEL_SEMANTIC_BATCH_INTERVAL_MS", "0")
	t.Setenv("CODEINTEL_SEMANTIC_BG_RETRY_SEC", "30") // 长退避窗口，验证失败后不会立刻重打 Ollama
	t.Cleanup(func() {
		closeAllSemanticBackgroundBuilds()
		waitSemanticBgIdle(t, cleanRepo, 5*time.Second)
	})

	eng := NewEngine(repo)
	qr, err := eng.SemanticSearch("cold", 3)
	if err != nil {
		t.Fatalf("query should succeed even when bg build will fail: %v", err)
	}
	if qr.Results.(map[string]interface{})["building"] != true {
		t.Fatalf("expected building:true on initial trigger")
	}
	// 等后台失败结束（failedBatchCalls >= 1 且 running=false）
	waitSemanticBgIdle(t, cleanRepo, 5*time.Second)
	callsAfterFail := failedBatchCalls.Load()
	if callsAfterFail == 0 {
		t.Fatal("background build should have attempted batch embed and failed")
	}
	st := getSemanticBgState(cleanRepo)
	_, bgErr := semanticBgStatus(st)
	if bgErr == "" {
		t.Fatal("lastError should be recorded after failed bg build")
	}

	// 退避窗口内立即再查询：不重新启动后台构建，不带 building:true，带 build_error
	qr2, err := eng.SemanticSearch("cold", 3)
	if err != nil {
		t.Fatalf("backoff query failed: %v", err)
	}
	rm2 := qr2.Results.(map[string]interface{})
	if rm2["building"] != false {
		t.Fatalf("backoff period must not report building:true: %#v", rm2)
	}
	if rm2["build_error"] == nil {
		t.Fatalf("backoff response should surface build_error: %#v", rm2)
	}
	time.Sleep(100 * time.Millisecond)
	if failedBatchCalls.Load() != callsAfterFail {
		t.Fatalf("backoff period must not re-hit Ollama batch embed (%d -> %d)", callsAfterFail, failedBatchCalls.Load())
	}

	// 模拟退避窗口结束后重试成功 -> manifest 落在外部默认缓存目录
	st.mu.Lock()
	st.nextRetry = time.Time{}
	st.mu.Unlock()
	failBatches.Store(false)
	qr3, err := eng.SemanticSearch("cold", 3)
	if err != nil {
		t.Fatalf("recovery query failed: %v", err)
	}
	if qr3.Results.(map[string]interface{})["building"] != true {
		t.Fatalf("after backoff cleared, query should trigger background rebuild: %#v", qr3.Results)
	}
	waitSemanticBgIdle(t, cleanRepo, 10*time.Second)
	coll := agentDBCollectionName(cleanRepo, "feat/semantic-branch")
	if loadAgentDBManifest(repo, coll) == nil {
		t.Fatal("manifest should be written after successful retry")
	}
	expectedCache := filepath.Join(tmpHome, ".claude-go", "codeintel", "semantic-cache")
	if _, err := os.Stat(agentDBManifestPath(repo, coll)); err != nil {
		t.Fatalf("manifest should exist in default external cache dir: %v", err)
	}
	if rel, err := filepath.Rel(repo, expectedCache); err != nil || !strings.HasPrefix(rel, "..") {
		t.Fatalf("default cache dir %s must be outside repo %s (rel=%s)", expectedCache, repo, rel)
	}
	if _, err := os.Stat(filepath.Join(repo, vectorCacheDir)); !os.IsNotExist(err) {
		t.Fatalf("agentdb mode must never create %s inside repo", vectorCacheDir)
	}
}
