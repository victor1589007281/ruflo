package codeintel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// semMockOllama 在 httptest 上模拟 Ollama /api/tags 与 /api/embed，绝不连真实 :11434。
func semMockOllama(t *testing.T, models []string, embedStatus int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	embedCalls := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			list := make([]map[string]string, 0, len(models))
			for _, m := range models {
				list = append(list, map[string]string{"name": m})
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"models": list})
		case "/api/embed":
			embedCalls.Add(1)
			if embedStatus != 0 && embedStatus != http.StatusOK {
				w.WriteHeader(embedStatus)
				_, _ = w.Write([]byte(`{"error":"model not found"}`))
				return
			}
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			vecs := make([][]float32, len(req.Input))
			for i := range req.Input {
				v := ngramVector(req.Input[i])
				vecs[i] = v[:16]
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"embeddings": vecs})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, embedCalls
}

// closedLocalServerURL 返回一个已在监听后被关闭的 127.0.0.1 临时端口，确保连接立即失败且不碰真实服务。
func closedLocalServerURL(t *testing.T) string {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	u := s.URL
	s.Close()
	return u
}

func semWriteTinyRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	code := `package demo
// AlphaCompute compresses buffers for storage.
func AlphaCompute() int { return 1 }

// BetaStore writes records to disk.
func BetaStore() int { return 2 }
`
	if err := os.WriteFile(filepath.Join(repo, "demo.go"), []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestSemanticCacheDirOverrideAndDirtyOnlyAtomicWrite(t *testing.T) {
	repo := semWriteTinyRepo(t)
	cacheDir := t.TempDir()
	t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", cacheDir)
	// 显式关闭 Ollama 可达性 -> 走确定性的本地 ngram3，无外网/本地 11434 连接。
	t.Setenv("CODEINTEL_EMBED_BASE", closedLocalServerURL(t))
	t.Setenv("CODEINTEL_EMBED_MODEL", "")

	wantPath := filepath.Join(cacheDir, semanticIndexFileName)
	if got := semanticIndexPath(repo); got != wantPath {
		t.Fatalf("CODEINTEL_SEMANTIC_CACHE_DIR override failed: got %s want %s", got, wantPath)
	}

	eng := NewEngine(repo)
	qr, err := eng.SemanticSearch("alpha compute", 5)
	if err != nil {
		t.Fatalf("SemanticSearch 1 failed: %v", err)
	}
	res := qr.Results.(map[string]interface{})
	if res["provider"] != "ngram3" || res["provider_note"] == nil {
		t.Fatalf("expected ngram3 fallback with provider_note: %#v", res)
	}

	fi1, err := os.Stat(wantPath)
	if err != nil {
		t.Fatalf("semantic_index.json not written: %v", err)
	}
	b1, _ := os.ReadFile(wantPath)
	// 缓存不应落在 repo 默认目录里
	if _, err := os.Stat(filepath.Join(repo, vectorCacheDir)); !os.IsNotExist(err) {
		t.Fatalf("default repo cache dir should not exist when override set, err=%v", err)
	}

	// 第二次只读查询（换 query 词，不改源码）：inode / mtime / size / 内容全部不得变化
	qr2, err := eng.SemanticSearch("beta store", 5)
	if err != nil {
		t.Fatalf("SemanticSearch 2 failed: %v", err)
	}
	if _, hasWarn := qr2.Results.(map[string]interface{})["cache_warning"]; hasWarn {
		t.Fatalf("clean cache should not produce cache_warning: %#v", qr2.Results)
	}
	fi2, _ := os.Stat(wantPath)
	b2, _ := os.ReadFile(wantPath)
	if !os.SameFile(fi1, fi2) || !fi1.ModTime().Equal(fi2.ModTime()) || fi1.Size() != fi2.Size() || string(b1) != string(b2) {
		t.Fatalf("read-only query rewrote unchanged cache (SameFile=%v mtime1=%v mtime2=%v)", os.SameFile(fi1, fi2), fi1.ModTime(), fi2.ModTime())
	}

	// 第三次改源码内容变化 -> 原子重写（新 inode，内容更新，无残留 .tmp 文件）
	newCode := `package demo
func AlphaCompute() int { return 1 }
func BetaStore() int { return 2 }
func GammaAdded() int { return 3 }
`
	if err := os.WriteFile(filepath.Join(repo, "demo.go"), []byte(newCode), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := eng.SemanticSearch("gamma", 5); err != nil {
		t.Fatalf("SemanticSearch 3 failed: %v", err)
	}
	fi3, _ := os.Stat(wantPath)
	b3, _ := os.ReadFile(wantPath)
	if os.SameFile(fi1, fi3) {
		t.Fatalf("content change must atomically rename a new inode")
	}
	if len(b3) == 0 || string(b3) == string(b1) {
		t.Fatalf("rewritten cache content did not change")
	}
	leftovers, _ := filepath.Glob(filepath.Join(cacheDir, "*.tmp"))
	if len(leftovers) != 0 {
		t.Fatalf("atomic write left temp files behind: %v", leftovers)
	}
}

func TestLoadSemanticIndexErrorsAndRecovery(t *testing.T) {
	repo := semWriteTinyRepo(t)
	cacheDir := t.TempDir()
	t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", cacheDir)
	t.Setenv("CODEINTEL_EMBED_BASE", closedLocalServerURL(t))
	t.Setenv("CODEINTEL_EMBED_MODEL", "")

	// 1) 不存在 -> (nil, nil)
	idx, err := loadSemanticIndex(repo)
	if idx != nil || err != nil {
		t.Fatalf("missing cache must return (nil,nil), got %#v %v", idx, err)
	}

	// 2) 坏 JSON -> 非 nil error，上层 SemanticSearch 告警并重建修复
	p := semanticIndexPath(repo)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{not-valid-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSemanticIndex(repo); err == nil {
		t.Fatalf("corrupt JSON must return error from loadSemanticIndex")
	}
	eng := NewEngine(repo)
	qr, err := eng.SemanticSearch("alpha", 3)
	if err != nil {
		t.Fatalf("SemanticSearch must recover from corrupt cache: %v", err)
	}
	if qr.Results.(map[string]interface{})["cache_warning"] == nil {
		t.Fatalf("SemanticSearch should surface cache_warning when recovering from corruption")
	}
	idx, err = loadSemanticIndex(repo)
	if err != nil || idx == nil || len(idx.Symbols) != len(idx.Vectors) {
		t.Fatalf("cache not repaired properly: idx=%v err=%v", idx != nil, err)
	}

	// 3) 长度不一致 -> 非 nil error
	badLen := semanticIndex{Provider: "ngram3", Symbols: []SymbolDoc{{Name: "a"}}, Vectors: [][]float32{}}
	raw, _ := json.Marshal(badLen)
	_ = os.WriteFile(p, raw, 0o644)
	if _, err := loadSemanticIndex(repo); err == nil || !strings.Contains(err.Error(), "长度不一致") {
		t.Fatalf("length mismatch must report corruption error, got %v", err)
	}

	// 4) 写入路径错误必须向上抛（缓存目录被同名普通文件占住 -> MkdirAll/写失败，不吞错误）
	blockedDir := filepath.Join(cacheDir, "blocked")
	if err := os.WriteFile(blockedDir, []byte("i am a file, not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", blockedDir)
	if _, err := eng.SemanticSearch("alpha", 3); err == nil {
		t.Fatalf("unwritable cache path must return write error, got nil")
	}
}

func TestSelectProviderModelExistence(t *testing.T) {
	t.Run("bare model matches latest and latest matches bare", func(t *testing.T) {
		for _, serverName := range []string{"nomic-embed-text", "nomic-embed-text:latest"} {
			srv, embedCalls := semMockOllama(t, []string{serverName}, http.StatusOK)
			t.Setenv("CODEINTEL_EMBED_BASE", srv.URL)
			t.Setenv("CODEINTEL_EMBED_MODEL", "")
			p, note, err := selectProvider(nil)
			if err != nil || p.Name() != "ollama:nomic-embed-text" {
				t.Fatalf("model %s should be detected (note=%q): %v", serverName, note, err)
			}
			t.Setenv("CODEINTEL_EMBED_MODEL", "nomic-embed-text:latest")
			p2, _, err := selectProvider(nil)
			if err != nil || p2.Name() != "ollama:nomic-embed-text:latest" {
				t.Fatalf("explicit :latest with server %s failed: %v", serverName, err)
			}
			if embedCalls.Load() != 0 {
				t.Fatalf("selectProvider must never call /api/embed during probe")
			}
		}
	})

	t.Run("default model missing falls back ngram3 with zero embed calls", func(t *testing.T) {
		srv, embedCalls := semMockOllama(t, []string{"qwen2.5:0.5b"}, http.StatusOK)
		t.Setenv("CODEINTEL_EMBED_BASE", srv.URL)
		t.Setenv("CODEINTEL_EMBED_MODEL", "")
		p, note, err := selectProvider(nil)
		if err != nil || p.Name() != "ngram3" || !strings.Contains(note, "未安装默认嵌入模型") {
			t.Fatalf("missing default model should fall back ngram3 without error: p=%v note=%q err=%v", p, note, err)
		}
		// 端到端 SemanticSearch 同样不应打 /api/embed（不触发 404）
		repo := semWriteTinyRepo(t)
		t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", t.TempDir())
		qr, err := NewEngine(repo).SemanticSearch("compress", 3)
		if err != nil {
			t.Fatalf("SemanticSearch with missing default model failed: %v", err)
		}
		if qr.Results.(map[string]interface{})["provider"] != "ngram3" {
			t.Fatalf("expected ngram3 provider in SemanticSearch: %#v", qr.Results)
		}
		if embedCalls.Load() != 0 {
			t.Fatalf("/api/embed called %d times on missing model; want 0 (no 404, no auto-pull)", embedCalls.Load())
		}
	})

	t.Run("explicit model missing returns actionable error without pull or embed", func(t *testing.T) {
		srv, embedCalls := semMockOllama(t, []string{}, http.StatusOK)
		t.Setenv("CODEINTEL_EMBED_BASE", srv.URL)
		t.Setenv("CODEINTEL_EMBED_MODEL", "custom-embed-x")
		p, _, err := selectProvider(nil)
		if err == nil || p != nil {
			t.Fatalf("explicit missing model must return error, got p=%v err=%v", p, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "未安装") || !strings.Contains(msg, "ollama pull custom-embed-x") || !strings.Contains(msg, "未触发任何自动拉取") {
			t.Fatalf("error message not actionable: %q", msg)
		}
		repo := semWriteTinyRepo(t)
		t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", t.TempDir())
		if _, serr := NewEngine(repo).SemanticSearch("x", 3); serr == nil || !strings.Contains(serr.Error(), "未安装") {
			t.Fatalf("SemanticSearch should propagate explicit model missing error, got %v", serr)
		}
		if embedCalls.Load() != 0 {
			t.Fatalf("explicit missing model triggered %d embed calls; want 0", embedCalls.Load())
		}
	})

	t.Run("ollama unreachable falls back ngram3", func(t *testing.T) {
		t.Setenv("CODEINTEL_EMBED_BASE", closedLocalServerURL(t))
		t.Setenv("CODEINTEL_EMBED_MODEL", "")
		p, note, err := selectProvider(nil)
		if err != nil || p.Name() != "ngram3" || note == "" {
			t.Fatalf("unreachable ollama should use ngram3: p=%v note=%q err=%v", p, note, err)
		}
	})

	t.Run("ollama non-200 /api/tags falls back ngram3", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()
		t.Setenv("CODEINTEL_EMBED_BASE", srv.URL)
		t.Setenv("CODEINTEL_EMBED_MODEL", "")
		p, _, err := selectProvider(nil)
		if err != nil || p.Name() != "ngram3" {
			t.Fatalf("non-200 tags should fall back ngram3: %v %v", p, err)
		}
	})
}

func TestDefaultFlowsDoNotEnableSemanticOrVectorStore(t *testing.T) {
	// 默认环境（不设 CODEINTEL_VECTOR_STORE）下 agentDB 分支关闭，且 init/query 不触发语义嵌入。
	t.Setenv("CODEINTEL_VECTOR_STORE", "")
	if useAgentDBVectorStore() {
		t.Fatalf("useAgentDBVectorStore must be false by default")
	}
	// 即便 repo 已有 graphify graph.json，普通 navigate/impact 也不会调用 /api/embed（由 fake node 决定）。
	srv, embedCalls := semMockOllama(t, []string{"nomic-embed-text:latest"}, http.StatusOK)
	t.Setenv("CODEINTEL_EMBED_BASE", srv.URL)
	t.Setenv("CODEINTEL_EMBED_MODEL", "")
	t.Setenv("CODEINTEL_SEMANTIC_CACHE_DIR", t.TempDir())
	_ = NewEngine(t.TempDir())
	if embedCalls.Load() != 0 {
		t.Fatalf("NewEngine default construction must not trigger embeddings")
	}
}
