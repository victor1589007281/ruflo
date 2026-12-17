package sessionapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestWebappServiceTokenRequiresEnv(t *testing.T) {
	t.Setenv("CLAUDE_AGENT_WEBAPP_TOKEN", "")
	t.Setenv("CLAUDE_AGENT_SERVICE_TOKEN", "")
	if got := webappServiceToken(); got != "" {
		t.Fatalf("缺少环境变量时不应有硬编码默认凭据, got %q", got)
	}
	t.Setenv("CLAUDE_AGENT_SERVICE_TOKEN", "svc-token")
	if got := webappServiceToken(); got != "svc-token" {
		t.Fatalf("webappServiceToken() = %q, want svc-token", got)
	}
}

func TestWebappExecutorRejectsMissingToken(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	w := &WebappExecutor{baseURL: srv.URL, token: "", client: &http.Client{}, lastRun: map[string]string{}}
	_, err := w.Get(context.Background(), "b1")
	if err == nil || !strings.Contains(err.Error(), "webapp_session_token_missing") {
		t.Fatalf("缺少 token 时应明确报错, got %v", err)
	}
	if atomic.LoadInt32(&hits) != 0 {
		t.Fatalf("缺少 token 时不应发出请求, hits=%d", hits)
	}
}

func TestWebappExecutorRunWithTurnKeyAndCancelledSentinel(t *testing.T) {
	var (
		mu       sync.Mutex
		gotKey   string
		gotToken string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotToken = r.Header.Get("X-Webapp-Service-Token")
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/turns"):
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode turns body: %v", err)
			}
			key, _ := body["turnKey"].(string)
			mu.Lock()
			gotKey = key
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(webappTurnResp{OK: true, TurnID: "t1", Status: "running"})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/turns/t1"):
			_ = json.NewEncoder(w).Encode(webappTurnResp{OK: true, TurnID: "t1", Status: "cancelled"})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	w := &WebappExecutor{baseURL: srv.URL, token: "expected-token", client: &http.Client{}, lastRun: map[string]string{}}
	_, err := w.RunWithTurnKey(context.Background(), "wa-123", "graph:verify:1", "b1", "hello", nil)
	if !errors.Is(err, ErrRunCancelled) {
		t.Fatalf("cancelled 终态应返回 ErrRunCancelled, got %v", err)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatalf("外部终态 cancelled 不应被映射成 context.Canceled: %v", err)
	}
	if !strings.Contains(err.Error(), "turn_id=t1") {
		t.Fatalf("错误应带 turn_id 便于诊断: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotKey != "graph:verify:1" {
		t.Fatalf("turnKey = %q, want graph:verify:1", gotKey)
	}
	if gotToken != "expected-token" {
		t.Fatalf("service token header = %q, want expected-token", gotToken)
	}
}
