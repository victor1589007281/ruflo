package agentdbsemantic

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// 验证分支/主库统一 {"results":[...]} 响应与 branch / fusion / keyword_weight 透传。
func TestSearchMemoryWithOptionsUnifiedResults(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/memory/search" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if body["branch"] != "exp-1" {
			t.Errorf("branch=%v", body["branch"])
		}
		if body["fusion"] != "rrf" {
			t.Errorf("fusion=%v", body["fusion"])
		}
		if kw, ok := body["keyword_weight"].(float64); !ok || kw != 0 {
			t.Errorf("keyword_weight=%v", body["keyword_weight"])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{
				{"id": "m1", "content": "hello", "score": 0.83, "relevance": 0.91, "tags": []string{"t1"}},
			},
		})
	}))
	defer srv.Close()

	kw := 0.0
	hits, err := New(srv.URL).SearchMemoryWithOptions(context.Background(), "q", SearchOptions{
		TopK: 5, Branch: "exp-1", Fusion: "rrf", KeywordWeight: &kw,
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != "m1" || hits[0].Relevance != 0.91 || hits[0].Tags[0] != "t1" {
		t.Fatalf("unexpected hits: %+v", hits)
	}
}
