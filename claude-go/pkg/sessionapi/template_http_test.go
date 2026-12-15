package sessionapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestPostSessionTemplateCreateOnly(t *testing.T) {
	h := newFakeHost()
	t.Cleanup(h.release)
	ts, _ := newTestServer(t, h)

	body := `{"id":"verify-a","template":"verify.reviewer","mode":"create_only"}`
	code, resp := post(t, ts.URL+"/api/sessions", body)
	if code != http.StatusCreated {
		t.Fatalf("首次 create_only 应 201, 得到 %d: %v", code, resp)
	}
	if resp["id"] != "verify-a" {
		t.Errorf("id 不对: %v", resp["id"])
	}
	if resp["toolProfile"] != "analysis" {
		t.Errorf("模板 toolProfile 应合并进响应: %v", resp["toolProfile"])
	}
	if resp["app"] != "internal:agent-graph" {
		t.Errorf("模板 App 应保留 (不被 unknown 覆盖): %v", resp["app"])
	}
	if mt, _ := resp["maxRunTokens"].(float64); mt <= 0 {
		t.Errorf("模板 MaxRunTokens 未合并: %v", resp["maxRunTokens"])
	}
	tools, _ := resp["allowedTools"].([]any)
	if len(tools) == 0 {
		t.Fatalf("模板 AllowedTools 未合并: %v", resp["allowedTools"])
	}

	// 已有同配置 → 200 复用, spec 不被改写。
	specBefore, _ := h.Get("verify-a")
	beforeJSON, _ := json.Marshal(specBefore)
	code, resp = post(t, ts.URL+"/api/sessions", body)
	if code != http.StatusOK {
		t.Fatalf("已存在同配置应 200 复用, 得到 %d: %v", code, resp)
	}
	specAfter, _ := h.Get("verify-a")
	afterJSON, _ := json.Marshal(specAfter)
	if string(beforeJSON) != string(afterJSON) {
		t.Errorf("复用路径改写了已有 Spec:\nbefore=%s\nafter=%s", beforeJSON, afterJSON)
	}

	// 同 id 但请求覆盖字段导致 hash 漂移 → 409 template_mismatch, 不覆盖。
	changed := `{"id":"verify-a","template":"verify.reviewer","mode":"create_only","systemPrompt":"被改写的核对员"}`
	code, resp = post(t, ts.URL+"/api/sessions", changed)
	if code != http.StatusConflict {
		t.Fatalf("模板漂移应 409, 得到 %d: %v", code, resp)
	}
	if msg, _ := resp["error"].(string); !strings.Contains(msg, "template_mismatch") {
		t.Errorf("409 错误应含 template_mismatch, 得到 %q", msg)
	}
	specStill, _ := h.Get("verify-a")
	if specStill.SystemPrompt == "被改写的核对员" {
		t.Fatal("template_mismatch 后不得改写已有会话 Spec")
	}
}

func TestPostSessionCreateOnlyConcurrentStatus(t *testing.T) {
	h := newFakeHost()
	t.Cleanup(h.release)
	ts, _ := newTestServer(t, h)

	const callers = 16
	body := `{"id":"concurrent-create","template":"verify.reviewer","mode":"create_only"}`
	start := make(chan struct{})
	type createResult struct {
		code int
		body map[string]any
		err  error
	}
	results := make(chan createResult, callers)
	for i := 0; i < callers; i++ {
		go func() {
			<-start
			req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/sessions", strings.NewReader(body))
			if err != nil {
				results <- createResult{err: err}
				return
			}
			resp, err := ts.Client().Do(req)
			if err != nil {
				results <- createResult{err: err}
				return
			}
			defer resp.Body.Close()
			out := map[string]any{}
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				results <- createResult{err: err}
				return
			}
			results <- createResult{code: resp.StatusCode, body: out}
		}()
	}
	close(start)

	created, reused := 0, 0
	for i := 0; i < callers; i++ {
		got := <-results
		if got.err != nil {
			t.Fatalf("并发 create_only 请求失败: %v", got.err)
		}
		switch got.code {
		case http.StatusCreated:
			created++
		case http.StatusOK:
			reused++
		default:
			t.Fatalf("并发 create_only 状态码 = %d: %v", got.code, got.body)
		}
	}
	if created != 1 || reused != callers-1 {
		t.Fatalf("应由实际创建者独占 201: created=%d reused=%d, want 1/%d", created, reused, callers-1)
	}
}

func TestPostSessionCreateOnlyLegacyHostFallback(t *testing.T) {
	// streamFakeHost 刻意不实现 CreateIfAbsentResultHost, 锁定旧 Host 的兼容路径。
	h := newStreamFakeHost()
	ts, _ := newTestServer(t, h)
	body := `{"id":"legacy-create","template":"verify.reviewer","mode":"create_only"}`
	if code, resp := post(t, ts.URL+"/api/sessions", body); code != http.StatusCreated {
		t.Fatalf("legacy 首建应 201, 得到 %d: %v", code, resp)
	}
	if code, resp := post(t, ts.URL+"/api/sessions", body); code != http.StatusOK {
		t.Fatalf("legacy 复用应 200, 得到 %d: %v", code, resp)
	}
}

func TestPostSessionTemplateOverrideAndEnsureMode(t *testing.T) {
	h := newFakeHost()
	t.Cleanup(h.release)
	ts, _ := newTestServer(t, h)

	// 请求字段覆盖模板。
	body := `{"id":"lib-1","template":"verify.reviewer","mode":"create_only","maxRunTokens":4321,"allowedTools":[]}`
	code, resp := post(t, ts.URL+"/api/sessions", body)
	if code != http.StatusCreated {
		t.Fatalf("create_only 应 201, 得到 %d: %v", code, resp)
	}
	if mt, _ := resp["maxRunTokens"].(float64); mt != 4321 {
		t.Errorf("override MaxRunTokens 未生效: %v", resp["maxRunTokens"])
	}
	tools, ok := resp["allowedTools"].([]any)
	if !ok || len(tools) != 0 {
		t.Errorf("override &[] 应保留显式全拒: %#v", resp["allowedTools"])
	}

	// 不带 mode → Ensure 覆盖语义 (模板合并后写入)。
	body2 := `{"id":"lib-1","template":"verify.reviewer","systemPrompt":"新人格"}`
	code, resp = post(t, ts.URL+"/api/sessions", body2)
	if code != http.StatusCreated {
		t.Fatalf("不带 mode 应走 Ensure 201, 得到 %d: %v", code, resp)
	}
	got, _ := h.Get("lib-1")
	if got.SystemPrompt != "新人格" {
		t.Errorf("Ensure 应覆盖 systemPrompt, 得到 %q", got.SystemPrompt)
	}

	// 请求自报 app 覆盖模板 app (包 claimed:)。
	code, resp = post(t, ts.URL+"/api/sessions",
		`{"id":"lib-2","template":"verify.reviewer","mode":"create_only","app":"studyforge"}`)
	if code != http.StatusCreated {
		t.Fatalf("带 app override 应 201, 得到 %d: %v", code, resp)
	}
	if resp["app"] != "claimed:studyforge" {
		t.Errorf("请求自报 app 应覆盖模板并标 claimed:, 得到 %v", resp["app"])
	}
}

func TestPostSessionTemplateErrors(t *testing.T) {
	h := newFakeHost()
	t.Cleanup(h.release)
	ts, _ := newTestServer(t, h)

	if code, _ := post(t, ts.URL+"/api/sessions",
		`{"id":"x1","template":"no.such","mode":"create_only"}`); code != http.StatusBadRequest {
		t.Errorf("未知模板应 400, 得到 %d", code)
	}
	if code, _ := post(t, ts.URL+"/api/sessions",
		`{"id":"x1","template":"verify.reviewer","mode":"bogus"}`); code != http.StatusBadRequest {
		t.Errorf("非法 mode 应 400, 得到 %d", code)
	}
	// 模板不提供 id 且请求未给 → 仍必须 400。
	if code, _ := post(t, ts.URL+"/api/sessions",
		`{"template":"verify.reviewer","mode":"create_only"}`); code != http.StatusBadRequest {
		t.Errorf("缺少 id 应 400, 得到 %d", code)
	}
	// create_only + 已存在但配置不同 (非模板创建) → 409。
	if err := h.Ensure(Spec{ID: "manual-1", SystemPrompt: "别的东西"}); err != nil {
		t.Fatal(err)
	}
	code, body := post(t, ts.URL+"/api/sessions",
		`{"id":"manual-1","template":"verify.reviewer","mode":"create_only"}`)
	if code != http.StatusConflict {
		t.Errorf("已有不同配置应 409, 得到 %d: %v", code, body)
	}
}
