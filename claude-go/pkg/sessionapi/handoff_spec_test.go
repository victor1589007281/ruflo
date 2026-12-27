package sessionapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"github.com/anthropic/claude-go/pkg/budget"
)

type handoffTestHost struct {
	*workersTestHost

	mu           sync.Mutex
	sessionID    string
	calls        int
	result       *WorkerHandoffResult
	err          error
	failWithCode bool
}

func (h *handoffTestHost) HandoffWorkersToRC(sessionID string) (*WorkerHandoffResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.sessionID = sessionID
	h.calls++
	if h.err != nil {
		return nil, h.err
	}
	return h.result, nil
}

func TestWorkersHandoffHTTP(t *testing.T) {
	base := newWorkersTestHost()
	t.Cleanup(base.release)
	host := &handoffTestHost{workersTestHost: base}
	host.result = &WorkerHandoffResult{WorkerIDs: []string{"w1", "w2"}, Messages: 7, HistoryMerged: true}
	ts, _ := newTestServer(t, host)

	code, body := post(t, ts.URL+"/api/sessions/s-handoff/workers/handoff", "")
	if code != http.StatusOK {
		t.Fatalf("handoff 应返回 200, got %d: %v", code, body)
	}
	host.mu.Lock()
	sid, calls := host.sessionID, host.calls
	host.mu.Unlock()
	if sid != "s-handoff" || calls != 1 {
		t.Fatalf("host 调用参数异常: sessionID=%q calls=%d", sid, calls)
	}
	ids, _ := body["workerIds"].([]any)
	if len(ids) != 2 || ids[0] != "w1" || ids[1] != "w2" {
		t.Fatalf("workerIds 回传异常: %v", body)
	}
	if body["messages"].(float64) != 7 || body["historyMerged"] != true {
		t.Fatalf("交接结果字段异常: %v", body)
	}

	// 空闲检查失败 → 409 透传错误文本
	host.mu.Lock()
	host.err = errors.New("会话 s-handoff 仍有执行中的回合，不能交接")
	host.mu.Unlock()
	code, body = post(t, ts.URL+"/api/sessions/s-handoff/workers/handoff", "")
	if code != http.StatusConflict {
		t.Fatalf("busy handoff 应返回 409, got %d: %v", code, body)
	}
	if msg, _ := body["error"].(string); msg == "" {
		t.Fatalf("409 应携带错误信息: %v", body)
	}

	// 非 POST 405; 多余子路径 404
	code, _ = doJSON(t, http.MethodGet, ts.URL+"/api/sessions/s-handoff/workers/handoff", "")
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("GET handoff 应返回 405, got %d", code)
	}
	code, _ = post(t, ts.URL+"/api/sessions/s-handoff/workers/handoff/extra", "")
	if code != http.StatusNotFound {
		t.Fatalf("多余子路径应返回 404, got %d", code)
	}
}

func TestWorkersHandoffHTTPHostWithoutCapability404(t *testing.T) {
	h := newWorkersTestHost()
	t.Cleanup(h.release)
	ts, _ := newTestServer(t, h)
	code, body := post(t, ts.URL+"/api/sessions/s1/workers/handoff", "")
	if code != http.StatusNotFound {
		t.Fatalf("未实现 WorkerHandoffHost 应返回 404, got %d: %v", code, body)
	}
}

func TestWebappExecutorForwardsRuntimeConfigAndTrack(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/claude-agent-sessions/ensure":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			bodies = append(bodies, body)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "sessionId": "sess-x", "templateHash": "th-x",
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	defer srv.Close()
	t.Setenv("BUDGET_CONTRACT_V1", "")
	w := NewWebappExecutorWith(srv.URL, "tok", srv.Client())
	ctx := context.Background()

	autoFalse := false
	autoTrue := true
	allowEmpty := []string{}
	spec := Spec{
		ID:                "spec-run-1",
		Name:              "worker role",
		Backend:           "webapp-claude-go-rc",
		Template:          "desk.bot-rc",
		Executor:          "native",
		ExecutionTrack:    "bunny",
		MaxTurnsUnlimited: true,
		AgentName:         "agent-a",
		RoleKey:           "role-a",
		SessionPolicy:     "fresh_session",
		AutoPlan:          &autoFalse,
		ToolProfile:       "coding",
		AllowedTools:      &allowEmpty,
	}
	if err := w.Ensure(ctx, spec); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	b := bodies[0]
	mu.Unlock()
	if b["executor"] != "native" || b["executionTrack"] != "bunny" || b["remoteBackend"] != "claude-go" {
		t.Fatalf("executor/track 透传错误: %v", b)
	}
	if b["maxTurnsUnlimited"] != true {
		t.Fatalf("maxTurnsUnlimited 未透传: %v", b)
	}
	if b["autoPlan"] != false {
		t.Fatalf("autoPlan=false 未透传: %v", b)
	}
	if b["agentName"] != "agent-a" || b["roleKey"] != "role-a" || b["sessionPolicy"] != "fresh_session" || b["toolProfile"] != "coding" {
		t.Fatalf("角色/工具档字段透传错误: %v", b)
	}
	if at, ok := b["allowedTools"].([]any); !ok || len(at) != 0 {
		t.Fatalf("空 allowedTools 三态未保留: %v", b["allowedTools"])
	}
	if _, ok := b["maxTurns"]; ok {
		t.Fatalf("maxTurns 未指定不应发送: %v", b)
	}

	// claude-cli 强制 rc 轨道; AutoPlan=true 也照传; 显式 rc 的 native 保留 rc。
	spec2 := spec
	spec2.ID = "spec-run-2"
	spec2.Executor = "claude-cli"
	spec2.AutoPlan = &autoTrue
	spec2.ExecutionTrack = "bunny"
	if err := w.Ensure(ctx, spec2); err != nil {
		t.Fatal(err)
	}
	// native + 显式 rc 保留 rc
	spec3 := spec
	spec3.ID = "spec-run-3"
	spec3.ExecutionTrack = "rc"
	if err := w.Ensure(ctx, spec3); err != nil {
		t.Fatal(err)
	}
	// 无 executor + executionTrack bunny 也透传，且不附加 executor 字段
	spec4 := spec
	spec4.ID = "spec-run-4"
	spec4.Executor = ""
	spec4.ExecutionTrack = "bunny"
	if err := w.Ensure(ctx, spec4); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(bodies) != 4 {
		t.Fatalf("ensure 调用次数=%d, want 4", len(bodies))
	}
	b2, b3, b4 := bodies[1], bodies[2], bodies[3]
	mu.Unlock()
	if b2["executor"] != "claude-cli" || b2["executionTrack"] != "rc" || b2["autoPlan"] != true {
		t.Fatalf("claude-cli 应强制 rc 且 autoPlan=true 透传: %v", b2)
	}
	if b3["executor"] != "native" || b3["executionTrack"] != "rc" {
		t.Fatalf("native 显式 rc 应保留: %v", b3)
	}
	if b4["executionTrack"] != "bunny" {
		t.Fatalf("无 executor 的 executionTrack 未透传: %v", b4)
	}
	if _, ok := b4["executor"]; ok {
		t.Fatalf("无 executor 不应发送 executor 字段: %v", b4)
	}

	// Budget: BUDGET_CONTRACT_V1 开启时才附带 budget 对象和 budgetMode。
	t.Setenv("BUDGET_CONTRACT_V1", "true")
	spec5 := Spec{
		ID: "spec-run-5", Name: "budgeted", Template: "desk.bot-rc", OwnerID: "u1",
		Budget: &budget.Contract{
			SchemaVersion:  1,
			Source:         budget.SourceAPIRequest,
			WallTimeoutSec: budget.Bounded(60),
			MaxTurns:       budget.Bounded(5),
			MaxTokens:      budget.Bounded(10000),
		},
	}
	if err := w.Ensure(ctx, spec5); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	b5 := bodies[4]
	mu.Unlock()
	if b5["budgetMode"] != true || b5["budget"] == nil {
		t.Fatalf("预算开启时 budget 未透传: %v", b5)
	}
	if b5["maxTurns"].(float64) != 5 || b5["maxTokens"].(float64) != 10000 {
		t.Fatalf("预算 legacy 投影错误: %v", b5)
	}
}

func TestSpecHashStableForRuntimeFieldsAndCloneDeepCopy(t *testing.T) {
	auto := false
	sub := true
	allow := []string{"Read", "Bash"}
	base := Spec{
		ID: "s1", Name: "n1", Template: "tpl", Backend: "webapp-claude-go-rc",
		SystemPrompt: "sys", Cwd: "/repo", ModelAlias: "m", ToolProfile: "coding",
		AllowedTools: &allow, MaxRunTokens: 1000, App: "a", AppRef: "r",
		PermissionMode: "auto", SubagentApproval: &sub,
		MaxTurns: 3, MaxTokens: 100, AutoPlan: &auto,
	}
	h := SpecHash(base)
	if h == "" {
		t.Fatal("SpecHash 不应为空")
	}
	// 所有运行期/外部寻址扩展字段都不参与 SpecHash。
	mutated := base
	mutated.ID = "s2"
	mutated.Name = "n2"
	mutated.Template = "tpl2"
	mutated.Backend = "other"
	mutated.ExecutionTrack = "bunny"
	mutated.Executor = "native"
	mutated.MaxTurns = 99
	mutated.MaxTurnsUnlimited = true
	mutated.MaxTokens = 9999
	mutated.AgentName = "agent"
	mutated.RoleKey = "role"
	mutated.SessionPolicy = "fresh_session"
	tr := true
	mutated.AutoPlan = &tr
	mutated.Budget = &budget.Contract{
		SchemaVersion: 1, Source: budget.SourceAPIRequest,
		WallTimeoutSec: budget.Bounded(30), MaxTurns: budget.Bounded(2), MaxTokens: budget.Bounded(2048),
	}
	if got := SpecHash(mutated); got != h {
		t.Fatalf("运行期扩展字段不应改变 SpecHash: %s != %s", got, h)
	}
	// 行为字段仍改变 hash。
	changedPrompt := base
	changedPrompt.SystemPrompt = "sys2"
	if SpecHash(changedPrompt) == h {
		t.Fatal("SystemPrompt 变化应改变 SpecHash")
	}
	allDeny := []string{}
	denySpec := base
	denySpec.AllowedTools = &allDeny
	if SpecHash(denySpec) == h {
		t.Fatal("空白名单应与非空白名单 hash 不同")
	}

	// CloneSpec 深拷贝全部指针/切片/预算字段。
	orig := mutated
	orig.AllowedTools = &allow
	orig.SubagentApproval = &sub
	orig.AutoPlan = &auto
	orig.Budget = &budget.Contract{
		SchemaVersion: 1, Source: budget.SourceAPIRequest,
		WallTimeoutSec: budget.Bounded(30), MaxTurns: budget.Bounded(2), MaxTokens: budget.Bounded(2048),
	}
	cp := CloneSpec(orig)
	if !reflect.DeepEqual(cp, orig) {
		t.Fatalf("CloneSpec 值不等:\n want %+v\n got  %+v", orig, cp)
	}
	(*cp.AllowedTools)[0] = "Write"
	*cp.SubagentApproval = false
	*cp.AutoPlan = true
	*cp.Budget.MaxTurns.Value = 77
	*cp.Budget.MaxTokens.Value = 8888
	if (*orig.AllowedTools)[0] != "Read" || !*orig.SubagentApproval || *orig.AutoPlan {
		t.Fatal("CloneSpec 指针字段未深拷贝")
	}
	if *orig.Budget.MaxTurns.Value != 2 || *orig.Budget.MaxTokens.Value != 2048 {
		t.Fatal("CloneSpec Budget 未深拷贝")
	}
	// nil 保持 nil
	nilClone := CloneSpec(Spec{ID: "x"})
	if nilClone.AllowedTools != nil || nilClone.SubagentApproval != nil || nilClone.AutoPlan != nil || nilClone.Budget != nil {
		t.Fatalf("nil 指针克隆后不应变非 nil: %+v", nilClone)
	}

	// JSON 往返保真新字段。
	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatal(err)
	}
	var back Spec
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if !back.MaxTurnsUnlimited || back.AutoPlan == nil || *back.AutoPlan || back.Budget == nil || back.Budget.MaxTurns.Mode != budget.ModeBounded {
		t.Fatalf("Spec JSON 往返丢字段: %s", raw)
	}
}
