package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/memsync"
)

// runServer 用 io.Pipe 喂入协议行，收集 stdout 的每一行并解析为 JSON。
// 同时断言 stdout 只有协议 JSON（每行都可解析）。
func runServer(t *testing.T, client *memsync.Client, actor, owner string, lines []string) []map[string]any {
	t.Helper()
	pr, pw := io.Pipe()
	go func() {
		for _, line := range lines {
			if _, err := io.WriteString(pw, line+"\n"); err != nil {
				return
			}
		}
		_ = pw.Close()
	}()

	var out bytes.Buffer
	srv := &server{client: client, actor: actor, owner: owner}
	done := make(chan error, 1)
	go func() { done <- srv.serve(pr, &out) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve timed out")
	}

	var responses []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("stdout line is not protocol JSON: %q (%v)", line, err)
		}
		responses = append(responses, m)
	}
	return responses
}

func byID(t *testing.T, responses []map[string]any) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, m := range responses {
		out[fmt.Sprint(m["id"])] = m
	}
	return out
}

func TestInitializeAndToolsList(t *testing.T) {
	responses := runServer(t, memsync.NewClient("http://127.0.0.1:1"), "claude-code", "claude-code", []string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
	})
	if len(responses) != 2 {
		t.Fatalf("responses = %d (%#v), notification must not get a response", len(responses), responses)
	}
	m := byID(t, responses)
	init := m["1"]
	if init["jsonrpc"] != "2.0" {
		t.Errorf("jsonrpc = %#v", init["jsonrpc"])
	}
	res, _ := init["result"].(map[string]any)
	if res["protocolVersion"] != protocolVersion {
		t.Errorf("protocolVersion = %#v", res["protocolVersion"])
	}
	info, _ := res["serverInfo"].(map[string]any)
	if info["name"] != "memd" || info["version"] != "0.1.0" {
		t.Errorf("serverInfo = %#v", info)
	}
	if _, ok := res["capabilities"].(map[string]any)["tools"]; !ok {
		t.Errorf("capabilities.tools missing: %#v", res["capabilities"])
	}

	list := m["2"]["result"].(map[string]any)
	tools, _ := list["tools"].([]any)
	if len(tools) != 8 {
		t.Fatalf("tools = %d", len(tools))
	}
	names := map[string]bool{}
	for _, item := range tools {
		tm := item.(map[string]any)
		names[tm["name"].(string)] = true
		if _, ok := tm["inputSchema"].(map[string]any); !ok {
			t.Errorf("tool %v missing inputSchema", tm["name"])
		}
	}
	for _, want := range []string{
		"memory_search", "memory_read", "memory_feedback", "memory_write", "entity_resolve",
		"memory_promote", "memory_evaluate", "memory_forget",
	} {
		if !names[want] {
			t.Errorf("missing tool %s (got %#v)", want, names)
		}
	}
}

func TestToolCallSearchAndRead(t *testing.T) {
	var mu sync.Mutex
	var searchBody map[string]any
	readFeedback := make(chan map[string]string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/mem/search":
			mu.Lock()
			_ = json.NewDecoder(r.Body).Decode(&searchBody)
			mu.Unlock()
			_, _ = w.Write([]byte(`[{"id":"mem_1","content":"LogDB WAL","trust":"observed","scope":[{"kind":"system","id":"LogDB"}]}]`))
		case "/v1/mem/read":
			if r.URL.Query().Get("id") != "mem_1" || r.URL.Query().Get("max_chars") != "100" {
				t.Errorf("read query = %s", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"id":"mem_1","content":"hello body","trust":"observed"}`))
		case "/v1/mem/feedback":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			readFeedback <- body
			_, _ = w.Write([]byte(`{"ok":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	responses := runServer(t, memsync.NewClient(srv.URL), "claude-code", "claude-code", []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_search","arguments":{"query_text":"WAL","scope":"system:LogDB","top_k":3}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_read","arguments":{"id":"mem_1","max_chars":100}}}`,
	})
	m := byID(t, responses)

	search := m["1"]["result"].(map[string]any)
	if isErr, _ := search["isError"].(bool); isErr {
		t.Fatalf("search isError: %#v", search)
	}
	text := search["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "mem_1") || !strings.Contains(text, "LogDB WAL") {
		t.Errorf("search text = %q", text)
	}
	mu.Lock()
	if searchBody["query_text"] != "WAL" {
		t.Errorf("query_text = %#v", searchBody["query_text"])
	}
	if top, _ := searchBody["top_k"].(float64); top != 3 {
		t.Errorf("top_k = %#v", searchBody["top_k"])
	}
	scope, _ := searchBody["scope"].(map[string]any)
	if scope["id"] != "LogDB" {
		t.Errorf("scope = %#v", searchBody["scope"])
	}
	mu.Unlock()

	read := m["2"]["result"].(map[string]any)
	rtext := read["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(rtext, "hello body") || !strings.Contains(rtext, "observed") {
		t.Errorf("read text = %q", rtext)
	}
	select {
	case feedback := <-readFeedback:
		if feedback["id"] != "mem_1" || feedback["signal"] != "used" || feedback["source"] != memoryReadFeedbackSource {
			t.Errorf("automatic read feedback = %#v", feedback)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for automatic memory_read feedback")
	}
}

func TestToolCallFeedback(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/mem/feedback" || r.Method != http.MethodPost {
			t.Errorf("feedback request = %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "signal": body["signal"]})
	}))
	defer srv.Close()

	responses := runServer(t, memsync.NewClient(srv.URL), "claude-code", "claude-code", []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_feedback","arguments":{"id":"mem_1","signal":"used"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_feedback","arguments":{"id":"mem_2","signal":"WRONG"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"memory_feedback","arguments":{"id":"mem_3","signal":"stale"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"memory_feedback","arguments":{"id":"mem_4","signal":"maybe"}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"memory_feedback","arguments":{"signal":"used"}}}`,
	})
	m := byID(t, responses)
	for i, signal := range []string{"used", "wrong", "stale"} {
		result := m[fmt.Sprint(i+1)]["result"].(map[string]any)
		if isErr, _ := result["isError"].(bool); isErr {
			t.Fatalf("feedback %s isError: %#v", signal, result)
		}
		text := result["content"].([]any)[0].(map[string]any)["text"].(string)
		if !strings.Contains(text, signal) {
			t.Errorf("feedback %s response = %q", signal, text)
		}
	}
	for _, id := range []string{"4", "5"} {
		result := m[id]["result"].(map[string]any)
		if isErr, _ := result["isError"].(bool); !isErr {
			t.Errorf("invalid feedback id=%s must be isError: %#v", id, result)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 3 {
		t.Fatalf("feedback requests = %d, invalid calls must not use HTTP", len(bodies))
	}
	for i, signal := range []string{"used", "wrong", "stale"} {
		if bodies[i]["signal"] != signal || bodies[i]["source"] != memoryFeedbackSource {
			t.Errorf("feedback body %d = %#v", i, bodies[i])
		}
	}
}

func TestMemsyncBearerTokenFromEnv(t *testing.T) {
	const token = "test-only-token"
	// Never let this test read or print the developer's canonical token file.
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEMD_TOKEN_FILE", "")
	var mu sync.Mutex
	var authorized []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authorized = append(authorized, r.Header.Get("Authorization") == "Bearer "+token)
		mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
	}))
	defer srv.Close()

	t.Setenv("MEMD_URL", srv.URL)
	t.Setenv("MEMD_TOKEN", "  "+token+"  ")
	client := memsync.NewClientFromEnv()
	_, err := client.Search(context.Background(), memsync.SearchRequest{QueryText: "WAL"})
	if err == nil {
		t.Fatal("401 response must return an error")
	}
	if strings.Contains(err.Error(), token) {
		t.Fatalf("error leaked bearer token: %v", err)
	}

	t.Setenv("MEMD_TOKEN", "")
	client = memsync.NewClientFromEnv()
	_, _ = client.Search(context.Background(), memsync.SearchRequest{QueryText: "WAL"})
	mu.Lock()
	defer mu.Unlock()
	if len(authorized) != 2 || !authorized[0] || authorized[1] {
		t.Errorf("Authorization presence = %#v, want [true false]", authorized)
	}
}

func TestManagementToolsForwardBearerToken(t *testing.T) {
	const token = "test-only-management-token"
	var mu sync.Mutex
	var paths []string
	var authorized []bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		authorized = append(authorized, r.Header.Get("Authorization") == "Bearer "+token)
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/mem/promote", "/v1/mem/evaluate":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidate_id": "cand_1", "status": "evaluating", "source_id": "mem_1",
				"target_scope":  []map[string]string{{"kind": "system", "id": "LogDB"}},
				"reproductions": []any{}, "required": 2,
			})
		case "/v1/mem/record":
			_ = json.NewEncoder(w).Encode(map[string]any{"deleted": true, "id": "mem_1"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := memsync.NewClient(srv.URL)
	client.Token = token
	responses := runServer(t, client, "claude-code", "victor", []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_promote","arguments":{"action":"status","candidate_id":"cand_1"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_evaluate","arguments":{"candidate_id":"cand_1","actor":"eval1","result":"pass","session_id":"s-1"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"memory_forget","arguments":{"id":"mem_1"}}}`,
	})
	for id, response := range byID(t, responses) {
		result := response["result"].(map[string]any)
		if isErr, _ := result["isError"].(bool); isErr {
			t.Errorf("management tool %s returned error: %#v", id, result)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	wantPaths := []string{"/v1/mem/promote", "/v1/mem/evaluate", "/v1/mem/record"}
	if len(paths) != len(wantPaths) {
		t.Fatalf("management request count = %d, want %d", len(paths), len(wantPaths))
	}
	for i := range wantPaths {
		if paths[i] != wantPaths[i] || !authorized[i] {
			t.Errorf("request %d path/authorized = %q/%v", i, paths[i], authorized[i])
		}
	}
}

func TestToolCallWrite(t *testing.T) {
	t.Setenv("MEMD_ACTOR", "test-actor")
	t.Setenv("MEMD_OWNER", "")

	var mu sync.Mutex
	var writes []memsync.WriteRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/mem/write" && r.Method == http.MethodPost {
			var req memsync.WriteRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode write: %v", err)
			}
			mu.Lock()
			writes = append(writes, req)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"id":"mem_new","decision":"appended","embedding_status":"pending"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	responses := runServer(t, memsync.NewClient(srv.URL), defaultActor(), defaultOwner(), []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_write","arguments":{"content":"记住一条新事实"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_write","arguments":{"content":"伪权威","trust":"authoritative"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"memory_search","arguments":{"query_text":"   "}}}`,
	})
	m := byID(t, responses)

	write := m["1"]["result"].(map[string]any)
	if isErr, _ := write["isError"].(bool); isErr {
		t.Fatalf("write isError: %#v", write)
	}
	text := write["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "mem_new") {
		t.Errorf("write text = %q", text)
	}

	mu.Lock()
	if len(writes) != 1 {
		t.Fatalf("writes = %d, authoritative write must be rejected before network", len(writes))
	}
	got := writes[0]
	mu.Unlock()

	if len(got.WriteID) != 36 || strings.Count(got.WriteID, "-") != 4 {
		t.Errorf("write_id = %q", got.WriteID)
	}
	if got.Lane != "hot" || got.Actor != "test-actor" || got.OwnerID != "test-actor" {
		t.Errorf("lane/actor/owner = %q/%q/%q", got.Lane, got.Actor, got.OwnerID)
	}
	if got.Record.Kind != "fact" || got.Record.Layer != "L3" {
		t.Errorf("kind/layer = %q/%q", got.Record.Kind, got.Record.Layer)
	}
	if got.Record.Trust != memsync.TrustInferred {
		t.Errorf("default trust = %q", got.Record.Trust)
	}
	if len(got.Record.Scope) != 1 || got.Record.Scope[0] != memsync.UnknownScope {
		t.Errorf("scope = %#v", got.Record.Scope)
	}
	if got.AllowUnknownScope {
		t.Error("unknown scope must not be silently allowed; server must return 422 candidates")
	}
	if got.ConfirmedScope != nil {
		t.Errorf("confirmed_scope = %#v", got.ConfirmedScope)
	}

	auth := m["2"]["result"].(map[string]any)
	if isErr, _ := auth["isError"].(bool); !isErr {
		t.Errorf("authoritative write must be isError: %#v", auth)
	}
	blank := m["3"]["result"].(map[string]any)
	if isErr, _ := blank["isError"].(bool); !isErr {
		t.Errorf("blank query must be isError: %#v", blank)
	}
}

func TestUnknownToolAndParseError(t *testing.T) {
	responses := runServer(t, memsync.NewClient("http://127.0.0.1:1"), "a", "o", []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"nope","arguments":{}}}`,
		`not json`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/bogus"}`,
	})
	m := byID(t, responses)

	unknown := m["1"]["error"].(map[string]any)
	if int(unknown["code"].(float64)) != codeMethodNotFound {
		t.Errorf("unknown tool code = %#v", unknown["code"])
	}
	var parse map[string]any
	for _, r := range responses {
		if r["id"] == nil {
			parse = r
		}
	}
	if parse == nil {
		t.Fatalf("no parse error response: %#v", responses)
	}
	if int(parse["error"].(map[string]any)["code"].(float64)) != codeParse {
		t.Errorf("parse error = %#v", parse)
	}
	bogus := m["2"]["error"].(map[string]any)
	if int(bogus["code"].(float64)) != codeMethodNotFound {
		t.Errorf("bogus method code = %#v", bogus["code"])
	}
}

func TestToolCallPromote(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/mem/promote" || r.Method != http.MethodPost {
			t.Errorf("promote request = %s %s, 期望 POST /v1/mem/promote", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode promote: %v", err)
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"candidate_id":  "cand_1",
			"status":        "pending_evaluation",
			"source_id":     "mem_1",
			"target_scope":  []map[string]string{{"kind": "system", "id": "LogDB"}},
			"reproductions": []any{},
			"required":      2,
		})
	}))
	defer srv.Close()

	responses := runServer(t, memsync.NewClient(srv.URL), "claude-code", "claude-code", []string{
		// 创建候选：target_scope 字符串形态。
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_promote","arguments":{"id":"mem_1","target_scope":"system:LogDB","write_id":"w-1","actor":"alice"}}}`,
		// 状态查询。
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_promote","arguments":{"action":"status","candidate_id":"cand_1"}}}`,
		// 审批。
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"memory_promote","arguments":{"action":"approve","candidate_id":"cand_1","actor":"authority","note":"ok"}}}`,
		// 创建候选：target_scope 数组形态。
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"memory_promote","arguments":{"id":"mem_2","target_scope":[{"kind":"system","id":"InnoDB"}],"write_id":"w-2","actor":"bob"}}}`,
		// 以下三条校验失败，不得发请求：approve 缺 actor、status 缺 candidate_id、创建缺 write_id。
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"memory_promote","arguments":{"action":"approve","candidate_id":"cand_1"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"memory_promote","arguments":{"action":"status"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"memory_promote","arguments":{"id":"mem_3","target_scope":"system:LogDB","actor":"bob"}}}`,
	})
	m := byID(t, responses)

	createRes := m["1"]["result"].(map[string]any)
	if isErr, _ := createRes["isError"].(bool); isErr {
		t.Fatalf("promote create isError: %#v", createRes)
	}
	text := createRes["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "cand_1") || !strings.Contains(text, "pending_evaluation") {
		t.Errorf("promote text = %q", text)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 4 {
		t.Fatalf("promote requests = %d, 校验失败的不应发请求", len(bodies))
	}

	create := bodies[0]
	if create["id"] != "mem_1" || create["write_id"] != "w-1" || create["actor"] != "alice" {
		t.Errorf("create body = %#v", create)
	}
	if _, ok := create["action"]; ok {
		t.Errorf("空 action 不应出现在请求体: %#v", create)
	}
	ts, _ := create["target_scope"].([]any)
	if len(ts) != 1 || ts[0].(map[string]any)["kind"] != "system" || ts[0].(map[string]any)["id"] != "LogDB" {
		t.Errorf("create target_scope = %#v", create["target_scope"])
	}

	status := bodies[1]
	if status["action"] != "status" || status["candidate_id"] != "cand_1" {
		t.Errorf("status body = %#v", status)
	}
	if _, ok := status["id"]; ok {
		t.Errorf("status 不应携带 id: %#v", status)
	}

	approve := bodies[2]
	if approve["action"] != "approve" || approve["actor"] != "authority" || approve["note"] != "ok" {
		t.Errorf("approve body = %#v", approve)
	}

	arr := bodies[3]
	ts, _ = arr["target_scope"].([]any)
	if len(ts) != 1 || ts[0].(map[string]any)["kind"] != "system" || ts[0].(map[string]any)["id"] != "InnoDB" {
		t.Errorf("array target_scope = %#v", arr["target_scope"])
	}

	for _, id := range []string{"5", "6", "7"} {
		res := m[id]["result"].(map[string]any)
		if isErr, _ := res["isError"].(bool); !isErr {
			t.Errorf("id=%s 应 isError: %#v", id, res)
		}
	}
}

func TestToolCallEvaluate(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/mem/evaluate" || r.Method != http.MethodPost {
			t.Errorf("evaluate request = %s %s, 期望 POST /v1/mem/evaluate", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode evaluate: %v", err)
		}
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()

		switch body["candidate_id"] {
		case "cand_denied":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"requires scope_authority","reason":"target scope not authorized"}`))
		case "cand_bad":
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"message":"evidence.scope does not match target_scope","reason":"no target scope hit"}`))
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidate_id": "cand_1",
				"status":       "evaluating",
				"source_id":    "mem_1",
				"target_scope": []map[string]string{{"kind": "system", "id": "LogDB"}},
				"reproductions": []map[string]any{{
					"actor": "eval1", "session_id": "s-1", "result": "pass",
					"scope": []map[string]string{{"kind": "system", "id": "LogDB"}},
					"at":    "2026-12-12T00:00:00Z",
				}},
				"required": 2,
			})
		}
	}))
	defer srv.Close()

	responses := runServer(t, memsync.NewClient(srv.URL), "claude-code", "claude-code", []string{
		// happy path：带 evidence。
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_evaluate","arguments":{"candidate_id":"cand_1","actor":"eval1","result":"pass","session_id":"s-1","evidence":{"scope":[{"kind":"system","id":"LogDB"}],"detail":"go test ./pkg/logdb -count=1"}}}}`,
		// fail 无 evidence（应省略 evidence 字段）。
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_evaluate","arguments":{"candidate_id":"cand_1","actor":"eval2","result":"fail","session_id":"s-2"}}}`,
		// 403 透传。
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"memory_evaluate","arguments":{"candidate_id":"cand_denied","actor":"eval1","result":"pass","session_id":"s-3"}}}`,
		// 422 透传。
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"memory_evaluate","arguments":{"candidate_id":"cand_bad","actor":"eval1","result":"pass","session_id":"s-4"}}}`,
		// 校验失败，不得发请求。
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"memory_evaluate","arguments":{"candidate_id":"cand_1","actor":"eval1","session_id":"s-5"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"memory_evaluate","arguments":{"candidate_id":"cand_1","actor":"eval1","result":"maybe","session_id":"s-6"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"memory_evaluate","arguments":{"candidate_id":"cand_1","actor":"eval1","result":"pass","session_id":"s-7","evidence":"not-an-object"}}}`,
	})
	m := byID(t, responses)

	ok := m["1"]["result"].(map[string]any)
	if isErr, _ := ok["isError"].(bool); isErr {
		t.Fatalf("evaluate isError: %#v", ok)
	}
	text := ok["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "evaluating") || !strings.Contains(text, "eval1") {
		t.Errorf("evaluate text = %q", text)
	}

	denied := m["3"]["result"].(map[string]any)
	if isErr, _ := denied["isError"].(bool); !isErr {
		t.Fatalf("403 应 isError: %#v", denied)
	}
	deniedText := denied["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(deniedText, "scope_authority") || !strings.Contains(deniedText, "403") {
		t.Errorf("403 透传 = %q", deniedText)
	}

	bad := m["4"]["result"].(map[string]any)
	badText := bad["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(badText, "does not match") || !strings.Contains(badText, "422") {
		t.Errorf("422 透传 = %q", badText)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 4 {
		t.Fatalf("evaluate requests = %d, 校验失败的不应发请求", len(bodies))
	}
	pass := bodies[0]
	if pass["candidate_id"] != "cand_1" || pass["actor"] != "eval1" ||
		pass["result"] != "pass" || pass["session_id"] != "s-1" {
		t.Errorf("evaluate body = %#v", pass)
	}
	ev, _ := pass["evidence"].(map[string]any)
	scopes, _ := ev["scope"].([]any)
	if len(scopes) != 1 || scopes[0].(map[string]any)["id"] != "LogDB" {
		t.Errorf("evidence = %#v", pass["evidence"])
	}
	if ev["detail"] != "go test ./pkg/logdb -count=1" {
		t.Errorf("evidence.detail = %#v", ev["detail"])
	}
	failBody := bodies[1]
	if failBody["result"] != "fail" {
		t.Errorf("fail result = %#v", failBody["result"])
	}
	if _, ok := failBody["evidence"]; ok {
		t.Errorf("未提供 evidence 时不应发送该字段: %#v", failBody)
	}

	for _, id := range []string{"5", "6", "7"} {
		res := m[id]["result"].(map[string]any)
		if isErr, _ := res["isError"].(bool); !isErr {
			t.Errorf("id=%s 应 isError: %#v", id, res)
		}
	}
}

func TestEntityResolve(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/mem/entity" || r.URL.Query().Get("name") != "logdb" {
			t.Errorf("entity request = %s", r.URL.String())
		}
		_, _ = w.Write([]byte(`{"systems":["LogDB"],"repos":["LogDBStorage"],"aliases":["logdb"]}`))
	}))
	defer srv.Close()

	responses := runServer(t, memsync.NewClient(srv.URL), "a", "o", []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"entity_resolve","arguments":{"name":"logdb"}}}`,
	})
	m := byID(t, responses)
	text := m["1"]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, "LogDBStorage") {
		t.Errorf("entity text = %q", text)
	}
}

func TestToolCallForget(t *testing.T) {
	var mu sync.Mutex
	var methods, paths, ids, actors, reasons []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		paths = append(paths, r.URL.Path)
		ids = append(ids, r.URL.Query().Get("id"))
		actors = append(actors, r.URL.Query().Get("actor"))
		reasons = append(reasons, r.URL.Query().Get("reason"))
		mu.Unlock()
		if r.URL.Query().Get("id") == "mem_missing" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":"not_found","reason":"unknown id"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"deleted":                     true,
			"id":                          "mem_1",
			"write_id_removed":            true,
			"pending_removed":             false,
			"promote_candidates_retained": 0,
		})
	}))
	defer srv.Close()

	responses := runServer(t, memsync.NewClient(srv.URL), "claude-code", "victor", []string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_forget","arguments":{"id":"mem_1","reason":"cleanup e2e"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_forget","arguments":{"id":"mem_missing"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"memory_forget","arguments":{}}}`,
	})
	m := byID(t, responses)

	ok := m["1"]["result"].(map[string]any)
	if isErr, _ := ok["isError"].(bool); isErr {
		t.Fatalf("forget ok isError: %#v", ok)
	}
	text := ok["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(text, `"deleted": true`) || !strings.Contains(text, "mem_1") {
		t.Errorf("forget text = %q", text)
	}

	for _, id := range []string{"2", "3"} {
		res := m[id]["result"].(map[string]any)
		if isErr, _ := res["isError"].(bool); !isErr {
			t.Errorf("id=%s 应 isError: %#v", id, res)
		}
	}
	if !strings.Contains(m["2"]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string), "404") {
		t.Errorf("404 应带状态码: %#v", m["2"]["result"])
	}
	if !strings.Contains(m["3"]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string), "id is required") {
		t.Errorf("缺 id 文案不符: %#v", m["3"]["result"])
	}

	mu.Lock()
	defer mu.Unlock()
	// 缺 id 的调用应在适配器层被拒，不发 HTTP。
	if len(paths) != 2 {
		t.Fatalf("HTTP 请求数 = %d, 期望 2", len(paths))
	}
	if methods[0] != http.MethodDelete || paths[0] != "/v1/mem/record" {
		t.Errorf("请求 = %s %s, 期望 DELETE /v1/mem/record", methods[0], paths[0])
	}
	if ids[0] != "mem_1" || actors[0] != "user:victor" || reasons[0] != "cleanup e2e" {
		t.Errorf("query = id=%q actor=%q reason=%q", ids[0], actors[0], reasons[0])
	}
}
