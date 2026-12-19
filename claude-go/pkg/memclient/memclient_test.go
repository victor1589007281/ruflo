package memclient

// memclient_test.go —— 守 HTTP 契约与错误分类。
//
// 服务端由另一个 agent 并行实现，所以这里断言的是**契约本身**：路径、方法、
// 关键字段名、状态码语义。一旦任一侧擅自改字段，这组测试立刻红。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBackendFromEnv(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want Backend
	}{
		{"未设置默认 local", map[string]string{}, BackendLocal},
		{"显式 local", map[string]string{EnvMemoryBackend: "local"}, BackendLocal},
		{"memd", map[string]string{EnvMemoryBackend: "memd"}, BackendMemd},
		{"auto 大小写/空白", map[string]string{EnvMemoryBackend: "  AUTO  "}, BackendAuto},
		{"拼错收敛 local", map[string]string{EnvMemoryBackend: "memdd"}, BackendLocal},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := BackendFromEnv(func(k string) string { return tc.env[k] })
			if got != tc.want {
				t.Fatalf("BackendFromEnv = %q, 期望 %q", got, tc.want)
			}
		})
	}
	if BackendFromEnv(nil) != BackendLocal {
		t.Fatal("getenv 为 nil 时应视为 local")
	}
}

func TestNewFromEnv(t *testing.T) {
	// The default token-file probe must never touch the developer's real HOME.
	t.Setenv("HOME", t.TempDir())
	base := map[string]string{EnvMemdURL: "http://127.0.0.1:9999/", EnvMemdOwnerID: "victor"}

	envWith := func(extra map[string]string) func(string) string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return func(k string) string { return m[k] }
	}

	if c := NewFromEnv(envWith(nil)); c != nil {
		t.Fatalf("缺省 local 时不该构造客户端, 得到 %+v", c)
	}
	c := NewFromEnv(envWith(map[string]string{EnvMemoryBackend: "auto"}))
	if c == nil {
		t.Fatal("auto + URL 应构造客户端")
	}
	if c.BaseURL != "http://127.0.0.1:9999" {
		t.Fatalf("BaseURL = %q (应去掉尾斜杠)", c.BaseURL)
	}
	if c.OwnerID != "victor" || c.Backend != BackendAuto {
		t.Fatalf("owner/backend = %q/%q", c.OwnerID, c.Backend)
	}

	noURL := func(k string) string {
		if k == EnvMemoryBackend {
			return "memd"
		}
		return ""
	}
	if c := NewFromEnv(noURL); c != nil {
		t.Fatalf("memd 但 MEMD_URL 为空时应返回 nil, 得到 %+v", c)
	}
	if NewFromEnv(nil) != nil {
		t.Fatal("getenv 为 nil 时应返回 nil")
	}
}

func TestExplicitCredentialErrorStaysLocalToMemoryRequest(t *testing.T) {
	var requests int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&requests, 1)
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()

	env := map[string]string{
		EnvMemoryBackend:  "auto",
		EnvMemdURL:        srv.URL,
		"MEMD_TOKEN_FILE": filepath.Join(t.TempDir(), "missing"),
	}
	c := NewFromEnv(func(key string) string { return env[key] })
	if c == nil || !c.IsAuto() || c.CredentialErr == nil {
		t.Fatalf("auto client must retain its explicit credential error: %+v", c)
	}
	if _, err := c.Search(context.Background(), SearchRequest{QueryText: "WAL"}); err == nil {
		t.Fatal("invalid explicit token file must fail the memory request")
	}
	if got := atomic.LoadInt32(&requests); got != 0 {
		t.Fatalf("credential failure must not make an anonymous network request; got %d", got)
	}
}

func TestSearchPostsContract(t *testing.T) {
	var gotPath, gotMethod string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("解码请求失败: %v", err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{{
				"id": "mem_1", "preview": "WAL replay needs monotonic LSN",
				"kind": "fact", "layer": "L3",
				"scope": []map[string]string{{"kind": "system", "id": "LogDB"}},
				"trust": "verified", "stale": false, "created_at": "2026-12-01T00:00:00Z",
				"score": 0.9, "scope_mismatch": false,
			}},
			"coverage": "covered",
			"degraded": "embedding_unavailable",
		})
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, OwnerID: "victor", Backend: BackendMemd}
	resp, err := c.Search(context.Background(), SearchRequest{
		QueryText: "LogDB WAL", Scope: &ScopeRef{Kind: "system", ID: "LogDB"},
		TrustMin: "observed", TopK: 5,
	})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if gotPath != "/v1/mem/search" || gotMethod != http.MethodPost {
		t.Fatalf("请求 = %s %s, 期望 POST /v1/mem/search", gotMethod, gotPath)
	}
	if gotBody["query_text"] != "LogDB WAL" || gotBody["owner_id"] != "victor" {
		t.Fatalf("请求体关键字段不对: %#v", gotBody)
	}
	if gotBody["include_archived"] != false || gotBody["trust_min"] != "observed" {
		t.Fatalf("请求体 include_archived/trust_min 不对: %#v", gotBody)
	}
	if gotBody["top_k"].(float64) != 5 {
		t.Fatalf("top_k = %v", gotBody["top_k"])
	}
	scope, ok := gotBody["scope"].(map[string]any)
	if !ok || scope["kind"] != "system" || scope["id"] != "LogDB" {
		t.Fatalf("scope 未按单个对象发送 (服务端 DTO 为 *ScopeRef): %#v", gotBody["scope"])
	}
	if len(resp.Items) != 1 || resp.Items[0].ID != "mem_1" || resp.Coverage != "covered" {
		t.Fatalf("响应解析不对: %+v", resp)
	}
	if resp.Items[0].Scope[0].String() != "system:LogDB" {
		t.Fatalf("scope 渲染 = %q", resp.Items[0].Scope[0].String())
	}
}

func TestReadQuery(t *testing.T) {
	var q string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(ReadResponse{
			ID: "mem_1", Content: "body", Trust: "verified",
			Scope:           []ScopeRef{{Kind: "repo", ID: "LogDBStorage"}},
			Provenance:      json.RawMessage(`{"source":"user"}`),
			Anchors:         json.RawMessage(`[{"path":"storage/wal.go"}]`),
			EmbeddingStatus: "done",
		})
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL}
	resp, err := c.Read(context.Background(), "mem_1", 4000)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !strings.Contains(q, "id=mem_1") || !strings.Contains(q, "max_chars=4000") {
		t.Fatalf("query = %q", q)
	}
	if resp.Content != "body" || resp.Trust != "verified" || resp.Scope[0].ID != "LogDBStorage" {
		t.Fatalf("响应解析不对: %+v", resp)
	}
}

func TestWriteScopeConfirmation422(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"status":"scope_confirmation_required","candidates":[{"kind":"system","id":"LogDB"},{"kind":"repo","id":"LogDBCompute"}]}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL}
	_, err := c.Write(context.Background(), WriteRequest{
		WriteID: "w-1", Lane: "hot", Actor: "claude-go",
		Record: WriteRecord{Content: "x", Kind: "fact"},
	})
	if err == nil {
		t.Fatal("422 应返回错误")
	}
	var sc *ScopeConfirmationError
	if !errors.As(err, &sc) {
		t.Fatalf("错误类型 = %T, 期望 *ScopeConfirmationError: %v", err, err)
	}
	if len(sc.Candidates) != 2 || sc.Candidates[0].String() != "system:LogDB" {
		t.Fatalf("候选解析不对: %+v", sc.Candidates)
	}
}

func TestWritePermission403(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"agent may not publish authoritative"}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL}
	_, err := c.Write(context.Background(), WriteRequest{WriteID: "w-1", Record: WriteRecord{Content: "x"}})
	var pe *PermissionError
	if !errors.As(err, &pe) {
		t.Fatalf("错误类型 = %T, 期望 *PermissionError: %v", err, err)
	}
	var he *HTTPError
	if !errors.As(err, &he) || he.StatusCode != http.StatusForbidden {
		t.Fatalf("PermissionError 应可 unwrap 到 HTTPError 403: %v", err)
	}
}

func TestTimeoutClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Timeout: 20 * time.Millisecond}
	_, err := c.Search(context.Background(), SearchRequest{QueryText: "x"})
	var te *TimeoutError
	if !errors.As(err, &te) {
		t.Fatalf("错误类型 = %T, 期望 *TimeoutError: %v", err, err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("TimeoutError 应可 errors.Is(context.DeadlineExceeded): %v", err)
	}
}

func TestConnectionErrorClassification(t *testing.T) {
	// 端口 1 上不会有服务；连接应立刻被拒。
	c := &Client{BaseURL: "http://127.0.0.1:1", Timeout: 500 * time.Millisecond}
	_, err := c.Search(context.Background(), SearchRequest{QueryText: "x"})
	var ce *ConnError
	if !errors.As(err, &ce) {
		t.Fatalf("错误类型 = %T, 期望 *ConnError: %v", err, err)
	}
}

func TestCueRequest(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/mem/cue" {
			t.Errorf("path = %s", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		_ = json.NewEncoder(w).Encode(CueResponse{
			Items:    []IndexItem{{ID: "mem_1", Preview: "p", Trust: "verified"}},
			Coverage: "covered",
		})
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, OwnerID: "victor"}
	resp, err := c.Cue(context.Background(), CueRequest{
		Prompt: "LogDB WAL 重放", Cwd: "/repo/logdb", SessionID: "s-1",
		InjectedIDs: []string{"old_1"}, MaxItems: 6,
	})
	if err != nil {
		t.Fatalf("Cue: %v", err)
	}
	if body["prompt"] != "LogDB WAL 重放" || body["cwd"] != "/repo/logdb" || body["owner_id"] != "victor" {
		t.Fatalf("cue 请求体不对: %#v", body)
	}
	if ids, ok := body["injected_ids"].([]any); !ok || len(ids) != 1 || ids[0] != "old_1" {
		t.Fatalf("injected_ids = %#v", body["injected_ids"])
	}
	if resp.Coverage != "covered" || len(resp.Items) != 1 || resp.Items[0].ID != "mem_1" {
		t.Fatalf("cue 响应解析不对: %+v", resp)
	}
}

func TestFeedbackAndEntity(t *testing.T) {
	var paths []string
	var feedback map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/v1/mem/feedback":
			_ = json.NewDecoder(r.Body).Decode(&feedback)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/v1/mem/entity":
			if r.URL.Query().Get("name") != "LogDB" {
				t.Errorf("entity name = %q", r.URL.Query().Get("name"))
			}
			_ = json.NewEncoder(w).Encode(EntityResponse{
				Systems: []string{"LogDB"}, Repos: []string{"LogDBStorage"}, Aliases: []string{"logdb"}, Known: true,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL}
	if err := c.Feedback(context.Background(), "mem_1", "used"); err != nil {
		t.Fatalf("Feedback: %v", err)
	}
	if feedback["id"] != "mem_1" || feedback["signal"] != "used" {
		t.Fatalf("feedback 请求体不对: %#v", feedback)
	}
	e, err := c.EntityResolve(context.Background(), "LogDB")
	if err != nil {
		t.Fatalf("EntityResolve: %v", err)
	}
	if !e.Known || len(e.Systems) != 1 || e.Systems[0] != "LogDB" {
		t.Fatalf("entity 响应不对: %+v", e)
	}
	if len(paths) != 2 {
		t.Fatalf("paths = %v", paths)
	}
}

func TestEntityUnknown404IsNotError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"status":"unknown"}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL}
	e, err := c.EntityResolve(context.Background(), "Nope")
	if err != nil {
		t.Fatalf("404 应视为 unknown 而非错误: %v", err)
	}
	if e.Known || e.Status != "unknown" {
		t.Fatalf("entity = %+v", e)
	}
}

func TestAutoWarnsOnce(t *testing.T) {
	// 只验证 noteFailure 不会 panic / 不会重复进入（sync.Once 语义由标准库保证）。
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&n, 1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, Backend: BackendAuto, Timeout: 200 * time.Millisecond}
	for i := 0; i < 3; i++ {
		c.noteFailure("search", errors.New("boom"))
	}
	if got := atomic.LoadInt32(&n); got != 0 {
		t.Fatalf("noteFailure 不应发请求, 实际 %d", got)
	}
}

// TestPromoteRequestContract 守 POST /v1/mem/promote 的字段名与三种 action 语义。
func TestPromoteRequestContract(t *testing.T) {
	type captured struct {
		method, path string
		body         map[string]any
	}
	var mu sync.Mutex
	var got []captured
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("解码 promote 请求失败: %v", err)
		}
		mu.Lock()
		got = append(got, captured{method: r.Method, path: r.URL.Path, body: body})
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(PromoteResponse{
			CandidateID: "cand_1",
			Status:      "pending_evaluation",
			SourceID:    "mem_1",
			TargetScope: []ScopeRef{{Kind: "system", ID: "LogDB"}},
			Reproductions: []Reproduction{{
				Actor: "eval1", SessionID: "s-1", Result: "pass",
				Scope: []ScopeRef{{Kind: "system", ID: "LogDB"}},
				At:    "2026-12-12T00:00:00Z",
			}},
			Required: 2,
		})
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL}
	resp, err := c.Promote(context.Background(), PromoteRequest{
		ID: "mem_1", TargetScope: []ScopeRef{{Kind: "system", ID: "LogDB"}},
		WriteID: "w-1", Actor: "alice",
	})
	if err != nil {
		t.Fatalf("Promote create: %v", err)
	}
	if resp.CandidateID != "cand_1" || resp.Status != "pending_evaluation" ||
		resp.SourceID != "mem_1" || resp.Required != 2 {
		t.Fatalf("create 响应解析不对: %+v", resp)
	}
	if len(resp.Reproductions) != 1 || resp.Reproductions[0].Actor != "eval1" {
		t.Fatalf("reproductions 解析不对: %+v", resp.Reproductions)
	}

	if _, err := c.Promote(context.Background(), PromoteRequest{
		Action: "status", CandidateID: "cand_1",
	}); err != nil {
		t.Fatalf("Promote status: %v", err)
	}
	if _, err := c.Promote(context.Background(), PromoteRequest{
		Action: "approve", CandidateID: "cand_1", Actor: "authority", Note: "ok",
	}); err != nil {
		t.Fatalf("Promote approve: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 {
		t.Fatalf("promote 请求数 = %d", len(got))
	}
	for i, g := range got {
		if g.method != http.MethodPost || g.path != "/v1/mem/promote" {
			t.Fatalf("请求 #%d = %s %s, 期望 POST /v1/mem/promote", i, g.method, g.path)
		}
	}

	create := got[0].body
	if create["id"] != "mem_1" || create["write_id"] != "w-1" || create["actor"] != "alice" {
		t.Fatalf("create 请求体不对: %#v", create)
	}
	if _, ok := create["action"]; ok {
		t.Fatalf("空 action 应被 omitempty 省略: %#v", create)
	}
	ts, ok := create["target_scope"].([]any)
	if !ok || len(ts) != 1 {
		t.Fatalf("target_scope = %#v", create["target_scope"])
	}
	sc := ts[0].(map[string]any)
	if sc["kind"] != "system" || sc["id"] != "LogDB" {
		t.Fatalf("target_scope[0] = %#v (字段名必须与 agentDB 一致)", sc)
	}

	status := got[1].body
	if status["action"] != "status" || status["candidate_id"] != "cand_1" {
		t.Fatalf("status 请求体不对: %#v", status)
	}
	if _, ok := status["id"]; ok {
		t.Fatalf("status 不应携带 id: %#v", status)
	}

	approve := got[2].body
	if approve["action"] != "approve" || approve["candidate_id"] != "cand_1" ||
		approve["actor"] != "authority" || approve["note"] != "ok" {
		t.Fatalf("approve 请求体不对: %#v", approve)
	}
}

func TestPromoteValidation(t *testing.T) {
	// 不发请求：BaseURL 指向必然连不上的端口，若误发会返回 ConnError 而不是 ErrInvalidArg。
	c := &Client{BaseURL: "http://127.0.0.1:1", Timeout: 50 * time.Millisecond}
	cases := []PromoteRequest{
		{ID: "mem_1", TargetScope: []ScopeRef{{Kind: "system", ID: "LogDB"}}, Actor: "a"}, // 缺 write_id
		{WriteID: "w-1", TargetScope: []ScopeRef{{Kind: "system", ID: "LogDB"}}},          // 缺 id
		{ID: "mem_1", WriteID: "w-1"},       // 缺 target_scope
		{Action: "status"},                  // 缺 candidate_id
		{Action: "approve"},                 // 缺 candidate_id
		{Action: "bogus", CandidateID: "c"}, // 非法 action
	}
	for i, req := range cases {
		if _, err := c.Promote(context.Background(), req); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("case %d 错误 = %v, 期望 ErrInvalidArg", i, err)
		}
	}
}

func TestEvaluateRequestContract(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/mem/evaluate" || r.Method != http.MethodPost {
			t.Errorf("evaluate 请求 = %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("解码 evaluate 请求失败: %v", err)
		}
		_ = json.NewEncoder(w).Encode(PromoteResponse{
			CandidateID: "cand_1", Status: "evaluating", SourceID: "mem_1",
			TargetScope:   []ScopeRef{{Kind: "system", ID: "LogDB"}},
			Reproductions: []Reproduction{{Actor: "eval1", SessionID: "s-1", Result: "pass"}},
			Required:      2,
		})
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL}
	resp, err := c.Evaluate(context.Background(), EvaluateRequest{
		CandidateID: "cand_1", Actor: "eval1", Result: "PASS", SessionID: "s-1",
		Evidence: map[string]any{
			"scope":  []map[string]string{{"kind": "system", "id": "LogDB"}},
			"detail": "go test ./pkg/logdb -count=1",
		},
	})
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if resp.Status != "evaluating" || len(resp.Reproductions) != 1 {
		t.Fatalf("evaluate 响应解析不对: %+v", resp)
	}
	if body["candidate_id"] != "cand_1" || body["actor"] != "eval1" ||
		body["session_id"] != "s-1" {
		t.Fatalf("evaluate 请求体不对: %#v", body)
	}
	if body["result"] != "pass" {
		t.Fatalf("result 应规范为小写 pass: %#v", body["result"])
	}
	ev, ok := body["evidence"].(map[string]any)
	if !ok || ev["detail"] != "go test ./pkg/logdb -count=1" {
		t.Fatalf("evidence 应保持对象形态: %#v", body["evidence"])
	}
	scopes, _ := ev["scope"].([]any)
	if len(scopes) != 1 || scopes[0].(map[string]any)["id"] != "LogDB" {
		t.Fatalf("evidence.scope = %#v", ev["scope"])
	}
}

func TestEvaluateValidation(t *testing.T) {
	c := &Client{BaseURL: "http://127.0.0.1:1", Timeout: 50 * time.Millisecond}
	cases := []EvaluateRequest{
		{Actor: "a", Result: "pass", SessionID: "s"},                    // 缺 candidate_id
		{CandidateID: "c", Result: "pass", SessionID: "s"},              // 缺 actor
		{CandidateID: "c", Actor: "a", Result: "pass"},                  // 缺 session_id
		{CandidateID: "c", Actor: "a", Result: "maybe", SessionID: "s"}, // 非法 result
	}
	for i, req := range cases {
		if _, err := c.Evaluate(context.Background(), req); !errors.Is(err, ErrInvalidArg) {
			t.Fatalf("case %d 错误 = %v, 期望 ErrInvalidArg", i, err)
		}
	}
}

func TestPromotePermission403(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"requires scope_authority","reason":"target scope not authorized"}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL}
	_, err := c.Promote(context.Background(), PromoteRequest{
		Action: "approve", CandidateID: "cand_1", Actor: "agent",
	})
	var pe *PermissionError
	if !errors.As(err, &pe) {
		t.Fatalf("错误类型 = %T, 期望 *PermissionError: %v", err, err)
	}
	var he *HTTPError
	if !errors.As(err, &he) || he.StatusCode != http.StatusForbidden {
		t.Fatalf("PermissionError 应可 unwrap 到 HTTPError 403: %v", err)
	}
}

func TestPromoteTimeouts(t *testing.T) {
	if DefaultPromoteTimeout != 30*time.Second {
		t.Fatalf("DefaultPromoteTimeout = %s, 期望 30s", DefaultPromoteTimeout)
	}
	c := &Client{}
	if got := c.timeoutFor("promote"); got != 30*time.Second {
		t.Fatalf("promote 默认超时 = %s, 期望 30s", got)
	}
	if got := c.timeoutFor("evaluate"); got != 30*time.Second {
		t.Fatalf("evaluate 默认超时 = %s, 期望 30s", got)
	}
	// Timeout 是显式覆盖（与 write/read/search 一致）。
	c.Timeout = 7 * time.Second
	if got := c.timeoutFor("promote"); got != 7*time.Second {
		t.Fatalf("promote 覆盖超时 = %s, 期望 7s", got)
	}
	if got := c.timeoutFor("evaluate"); got != 7*time.Second {
		t.Fatalf("evaluate 覆盖超时 = %s, 期望 7s", got)
	}
}

func TestDeleteContract(t *testing.T) {
	var gotMethod, gotPath, gotID, gotActor, gotReason string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotID = r.URL.Query().Get("id")
		gotActor = r.URL.Query().Get("actor")
		gotReason = r.URL.Query().Get("reason")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"deleted":                     true,
			"id":                          "mem_1",
			"write_id_removed":            true,
			"pending_removed":             false,
			"promote_candidates_retained": 1,
		})
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, OwnerID: "victor"}
	resp, err := c.Delete(context.Background(), "mem_1", "user:victor", "cleanup e2e")
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if gotMethod != http.MethodDelete || gotPath != "/v1/mem/record" {
		t.Fatalf("请求 = %s %s, 期望 DELETE /v1/mem/record", gotMethod, gotPath)
	}
	if gotID != "mem_1" || gotActor != "user:victor" || gotReason != "cleanup e2e" {
		t.Fatalf("query = id=%q actor=%q reason=%q", gotID, gotActor, gotReason)
	}
	if !resp.Deleted || resp.ID != "mem_1" || !resp.WriteIDRemoved || resp.PendingRemoved {
		t.Fatalf("resp = %#v", resp)
	}
	if resp.PromoteCandidatesRetained != 1 {
		t.Fatalf("promote_candidates_retained = %d, 期望 1", resp.PromoteCandidatesRetained)
	}
}

func TestDeleteValidationAndTimeouts(t *testing.T) {
	if DefaultDeleteTimeout != 10*time.Second {
		t.Fatalf("DefaultDeleteTimeout = %s, 期望 10s", DefaultDeleteTimeout)
	}
	c := &Client{BaseURL: "http://127.0.0.1:1"}
	if got := c.timeoutFor("delete"); got != 10*time.Second {
		t.Fatalf("delete 默认超时 = %s, 期望 10s", got)
	}
	c.Timeout = 3 * time.Second
	if got := c.timeoutFor("delete"); got != 3*time.Second {
		t.Fatalf("delete 覆盖超时 = %s, 期望 3s", got)
	}

	if _, err := c.Delete(context.Background(), "", "user:victor", ""); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("空 id 错误 = %v, 期望 ErrInvalidArg", err)
	}
	if _, err := c.Delete(context.Background(), "mem_1", "  ", ""); !errors.Is(err, ErrInvalidArg) {
		t.Fatalf("空 actor 错误 = %v, 期望 ErrInvalidArg", err)
	}
}

func TestDeleteHTTPErrorClassification(t *testing.T) {
	cases := []struct {
		status int
		body   string
	}{
		{http.StatusNotFound, `{"status":"not_found","reason":"unknown id"}`},
		{http.StatusForbidden, `{"status":"forbidden","reason":"owner_or_authority_required"}`},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			c := &Client{BaseURL: srv.URL}
			_, err := c.Delete(context.Background(), "mem_1", "agent:other", "")
			var he *HTTPError
			if !errors.As(err, &he) || he.StatusCode != tc.status {
				t.Fatalf("错误 = %v, 期望 HTTPError %d", err, tc.status)
			}
			if tc.status == http.StatusForbidden {
				var pe *PermissionError
				if !errors.As(err, &pe) {
					t.Fatalf("403 应分类为 *PermissionError: %v", err)
				}
			}
		})
	}
}
