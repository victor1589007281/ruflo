package remotecontrol

import (
	"bufio"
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

	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/httpauth"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// orchestrator_wave2_integration_test.go — 编排层离线集成测试：
// 真实 WP5 Manager (路由/鉴权/ACL/flock/Bus/SSE) + WP9 rc_session_* 工具打到真实 HTTP 路由上，
// 仅 TurnEngine 替换为内存假实现（绝不触发真实模型或子进程）。

const (
	orchAdminSecret  = "orch-test-admin-secret-0001"
	orchAppAToken    = "orch-test-app-a-token-0001"
	orchAppBToken    = "orch-test-app-b-token-0001"
	orchWebappToken  = "orch-test-webapp-token-0001"
	orchAppAName     = "orchapp-a"
	orchAppBName     = "orchapp-b"
	orchBaseSessionP = "/api/sessions/"
)

type orchFakeTE struct {
	mu          sync.Mutex
	st          *PersistedState
	store       Store
	bus         Bus
	ensureCalls int
	msgCalls    int
	permCalls   int
	closed      bool
}

func newOrchFakeTE(sid string, deps TurnDeps) *orchFakeTE {
	st := DefaultPersistedState(sid)
	if existing, err := deps.Store.Load(); err == nil && existing != nil {
		st = ClonePersistedState(existing)
	} else {
		_ = deps.Store.Save(st)
	}
	return &orchFakeTE{st: st, store: deps.Store, bus: deps.Bus}
}

func (t *orchFakeTE) persistLocked() {
	if t.store != nil {
		t.st.Seq = t.busSeq()
		_ = t.store.Save(t.st)
	}
}

func (t *orchFakeTE) busSeq() uint64 {
	if t.bus != nil {
		return t.bus.Seq()
	}
	return t.st.Seq
}

func orchCloneState(st *PersistedState) *PersistedState {
	b, _ := json.Marshal(st)
	var out PersistedState
	_ = json.Unmarshal(b, &out)
	return &out
}

func (t *orchFakeTE) Ensure(ctx context.Context, cfg SessionConfig) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ensureCalls++
	if cfg.Model != "" {
		t.st.Config.Model = cfg.Model
		t.persistLocked()
	}
	return nil
}

func (t *orchFakeTE) PostMessage(ctx context.Context, text, turnKey string, attachments []Attachment, preApprove []AllowRule) (*PostMessageResult, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.msgCalls++
	if len(preApprove) > 0 {
		t.st.AllowRules = turnMergeAllowRules(t.st.AllowRules, preApprove, time.Now())
	}
	if turnKey != "" {
		if rec, ok := t.st.TurnKeys[turnKey]; ok {
			return &PostMessageResult{ItemID: rec.ItemID, TurnID: rec.TurnID, Idempotent: true}, nil
		}
	}
	res := &PostMessageResult{ItemID: fmt.Sprintf("itm-%d", t.msgCalls), TurnID: fmt.Sprintf("turn-%d", t.msgCalls)}
	if turnKey != "" {
		t.st.TurnKeys[turnKey] = TurnKeyRecord{TurnKey: turnKey, ItemID: res.ItemID, TurnID: res.TurnID, Status: "queued", UpdatedAt: time.Now()}
	}
	t.persistLocked()
	return res, nil
}

func (t *orchFakeTE) Inject(ctx context.Context, text, messageID string) (bool, string, error) {
	return true, messageID, nil
}

func (t *orchFakeTE) Interrupt(ctx context.Context, mode, text, turnKey string) error { return nil }

func (t *orchFakeTE) UpdateConfig(ctx context.Context, patch ConfigPatch) (*ConfigResult, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := turnValidatePatch(patch); err != nil {
		return nil, err
	}
	next, changed := turnApplyPatch(t.st.Config, patch)
	t.st.Config = next
	if patch.ClearAllowRules {
		t.st.AllowRules = []AllowRule{}
	}
	t.persistLocked()
	return &ConfigResult{Applied: changed, Pending: false, Config: next}, nil
}

func (t *orchFakeTE) DismissInterrupt(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.st.Interrupted = nil
	t.persistLocked()
	return nil
}

func (t *orchFakeTE) Resume(ctx context.Context, instruction string) (*PostMessageResult, error) {
	return t.PostMessage(ctx, instruction, "", nil, nil)
}

func (t *orchFakeTE) Handoff(ctx context.Context, to string, drainOutbox bool) ([]OutboxItem, bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := append([]OutboxItem(nil), t.st.Outbox...)
	t.st.Outbox = []OutboxItem{}
	t.st.OwnerTrack = to
	t.persistLocked()
	return out, true, nil
}

func (t *orchFakeTE) Snapshot() *PersistedState {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.store != nil {
		if st, err := t.store.Load(); err == nil && st != nil {
			cp := ClonePersistedState(st)
			if t.bus != nil {
				cp.Seq = t.bus.Seq()
			}
			t.st = cp
		}
	}
	return orchCloneState(t.st)
}

func (t *orchFakeTE) Subscribe(after *uint64, bufSize int) (<-chan Frame, func()) {
	return t.bus.Subscribe(after, bufSize)
}

func (t *orchFakeTE) BindOwner(ownerApp, ownerKey string) (*PersistedState, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if ownerKey != "" {
		if t.st.OwnerKey != "" && t.st.OwnerKey != ownerKey {
			return nil, ErrNotFound
		}
		t.st.OwnerKey = ownerKey
		t.st.OwnerApp = ownerApp
		t.persistLocked()
	}
	return orchCloneState(t.st), nil
}

func (t *orchFakeTE) Dispose(ctx context.Context, killRunner bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
}

func (t *orchFakeTE) setPending(p []PendingItem) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.st.Pending = p
	t.persistLocked()
}

type orchRecordedReq struct {
	Method   string
	Path     string
	RawQuery string
}

type orchHarness struct {
	mgr   *Manager
	srv   *httptest.Server
	tes   *sync.Map
	mu    *sync.Mutex
	reqs  *[]orchRecordedReq
	apps  []httpauth.AppEntry
	close func()
}

func orchNewHarness(t *testing.T) *orchHarness {
	t.Helper()
	apps := []httpauth.AppEntry{
		{App: "webapp", Token: orchWebappToken},
		{App: orchAppAName, Token: orchAppAToken},
		{App: orchAppBName, Token: orchAppBToken},
	}
	mgr, err := NewManager(ManagerDeps{
		StateDir:   t.TempDir(),
		Secret:     orchAdminSecret,
		Apps:       apps,
		Config:     feishu.RemoteControlSection{},
		InstanceID: "orch-test-instance",
		Now:        time.Now,
		Logf:       func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	tes := &sync.Map{}
	mgr.testTurnEngineFactory = func(sid string, deps TurnDeps) (TurnEngine, error) {
		te := newOrchFakeTE(sid, deps)
		tes.Store(sid, te)
		return te, nil
	}

	var mu sync.Mutex
	reqs := []orchRecordedReq{}
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, orchRecordedReq{Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery})
		mu.Unlock()

		const prefix = orchBaseSessionP
		if !strings.HasPrefix(r.URL.Path, prefix) {
			http.NotFound(w, r)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, prefix)
		parts := strings.Split(rest, "/")
		if len(parts) < 2 || parts[0] == "" || parts[1] != "rc" {
			http.NotFound(w, r)
			return
		}
		var sub []string
		for _, s := range parts[2:] {
			if s != "" {
				sub = append(sub, s)
			}
		}
		mgr.HandleRC(w, r, parts[0], sub)
	})
	wrapped := httpauth.Middleware(httpauth.Config{
		Secret:          orchAdminSecret,
		Apps:            apps,
		ProtectPrefixes: []string{"/"},
	})(inner)

	srv := httptest.NewServer(wrapped)
	h := &orchHarness{
		mgr: mgr, srv: srv, tes: tes, mu: &mu, reqs: &reqs, apps: apps,
		close: func() {
			srv.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			mgr.Shutdown(ctx)
		},
	}
	t.Cleanup(h.close)
	return h
}

func (h *orchHarness) te(sid string) *orchFakeTE {
	v, ok := h.tes.Load(sid)
	if !ok {
		return nil
	}
	return v.(*orchFakeTE)
}

func (h *orchHarness) do(t *testing.T, method, sid, sub string, body any, headers map[string]string) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	u := h.srv.URL + orchBaseSessionP + sid + "/rc"
	if sub != "" {
		u += "/" + sub
	}
	req, err := http.NewRequest(method, u, rdr)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("Do %s %s: %v", method, u, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = map[string]any{"_raw": string(raw)}
	}
	return resp.StatusCode, out
}

func orchBearer(tok string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + tok}
}

func (h *orchHarness) countReqs(method, suffix string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range *h.reqs {
		if r.Method == method && strings.HasSuffix(r.Path, suffix) {
			n++
		}
	}
	return n
}

func TestOrchestratorRCAuthMatrixAndACL(t *testing.T) {
	h := orchNewHarness(t)
	const sid = "orch-s1"

	// 无 token → 401
	if st, _ := h.do(t, "GET", sid, "state", nil, nil); st != http.StatusUnauthorized {
		t.Fatalf("no token: got %d want 401", st)
	}
	// 错 token → 401
	if st, _ := h.do(t, "GET", sid, "state", nil, orchBearer("wrong-token")); st != http.StatusUnauthorized {
		t.Fatalf("wrong token: got %d want 401", st)
	}
	// ?token= 查询参数不生效 → 401（且请求从未带 Authorization）
	req, _ := http.NewRequest("GET", h.srv.URL+orchBaseSessionP+sid+"/rc/state?token="+orchAdminSecret, nil)
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("query token req: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("query ?token=: got %d want 401", resp.StatusCode)
	}
	// /rc/internal/* 永不公开暴露
	if st, _ := h.do(t, "POST", sid, "internal/permission", map[string]any{}, orchBearer(orchAdminSecret)); st != http.StatusNotFound {
		t.Fatalf("internal route: got %d want 404", st)
	}

	// app A 首绑 ownerKey=app:orchapp-a；伪造 X-App-Id 与 X-RC-User 不覆盖已验证身份
	st, body := h.do(t, "POST", sid, "messages", map[string]any{"text": "hi"}, map[string]string{
		"Authorization": "Bearer " + orchAppAToken,
		"X-App-Id":      orchAppBName,
		"X-RC-User":     "spoofed-user",
	})
	if st != http.StatusAccepted {
		t.Fatalf("app A first message: got %d want 202 body=%v", st, body)
	}
	st, sBody := h.do(t, "GET", sid, "state", nil, orchBearer(orchAppAToken))
	if st != http.StatusOK || sBody["ownerKey"] != "app:"+orchAppAName || sBody["ownerApp"] != orchAppAName {
		t.Fatalf("ownerKey after bind: status=%d body=%v", st, sBody)
	}

	// app B 未授权 → 404（含读和 ACL 写）
	if st, _ := h.do(t, "GET", sid, "state", nil, orchBearer(orchAppBToken)); st != http.StatusNotFound {
		t.Fatalf("app B un-ACL'd read: got %d want 404", st)
	}
	if st, _ := h.do(t, "POST", sid, "acl", map[string]any{"add": []string{"app:" + orchAppBName}}, orchBearer(orchAppBToken)); st != http.StatusNotFound {
		t.Fatalf("app B ACL write: got %d want 404", st)
	}

	// admin 加 ACL 后 app B 可读但 ownerKey 不变，ACL 成员仍无 handoff 权限（ownerLike 限制）
	st, aclBody := h.do(t, "POST", sid, "acl", map[string]any{"add": []string{"app:" + orchAppBName}}, orchBearer(orchAdminSecret))
	if st != http.StatusOK {
		t.Fatalf("admin ACL add: got %d body=%v", st, aclBody)
	}
	st, sBody = h.do(t, "GET", sid, "state", nil, orchBearer(orchAppBToken))
	if st != http.StatusOK || sBody["ownerKey"] != "app:"+orchAppAName {
		t.Fatalf("app B after ACL: status=%d ownerKey=%v", st, sBody["ownerKey"])
	}
	if st, _ := h.do(t, "POST", sid, "acl", map[string]any{"add": []string{"app:x"}}, orchBearer(orchAppBToken)); st != http.StatusNotFound {
		t.Fatalf("ACL member non-owner ACL write: got %d want 404", st)
	}

	// webapp token 必须带 X-RC-User，映射 ownerKey=user:<id>，不同用户隔离
	if st, _ := h.do(t, "GET", "orch-w1", "state", nil, orchBearer(orchWebappToken)); st != http.StatusBadRequest {
		t.Fatalf("webapp token without X-RC-User: got %d want 400", st)
	}
	wHdr := map[string]string{"Authorization": "Bearer " + orchWebappToken, "X-RC-User": "u-1"}
	st, wBody := h.do(t, "GET", "orch-w1", "state", nil, wHdr)
	if st != http.StatusOK || wBody["ownerKey"] != "user:u-1" {
		t.Fatalf("webapp u-1 bind: status=%d body=%v", st, wBody)
	}
	wOther := map[string]string{"Authorization": "Bearer " + orchWebappToken, "X-RC-User": "u-2"}
	if st, _ := h.do(t, "GET", "orch-w1", "state", nil, wOther); st != http.StatusNotFound {
		t.Fatalf("webapp u-2 cross-user read: got %d want 404", st)
	}

	// SessionBusStore 对已存在会话返回真实 Bus/Store
	if b, s, ok := h.mgr.SessionBusStore(sid); !ok || b == nil || s == nil {
		t.Fatalf("SessionBusStore(%s) = ok=%v", sid, ok)
	}
}

func orchCallTool(t *testing.T, tl tool.Tool, ctx context.Context, input map[string]any, srcSID string) (map[string]any, bool) {
	t.Helper()
	raw, _ := json.Marshal(input)
	res, err := tl.Call(ctx, raw, &tool.ToolContext{SessionID: srcSID})
	if err != nil {
		t.Fatalf("tool %s err: %v", tl.Name(), err)
	}
	if res == nil {
		t.Fatalf("tool %s nil result", tl.Name())
	}
	m := map[string]any{}
	_ = json.Unmarshal([]byte(res.Content), &m)
	return m, res.IsError
}

func TestOrchestratorWPRCToolsLiveManager(t *testing.T) {
	h := orchNewHarness(t)
	const src = "orch-src-a"
	const tgt = "orch-tgt-b"
	const tgtNoACL = "orch-tgt-noacl"

	// 源会话 SA 属 app-a，开 agentInterop 并 preApprove rc_session_send / rc_session_approve
	st, _ := h.do(t, "POST", src, "messages", map[string]any{
		"text":       "seed source",
		"preApprove": []map[string]any{{"toolName": RCToolSessionSendName}, {"toolName": RCToolSessionApproveName}},
	}, orchBearer(orchAppAToken))
	if st != http.StatusAccepted {
		t.Fatalf("seed src failed: %d", st)
	}
	if st, _ := h.do(t, "POST", src, "config", map[string]any{"agentInterop": true}, orchBearer(orchAppAToken)); st != http.StatusOK {
		t.Fatalf("src config agentInterop failed: %d", st)
	}

	// 目标 SB 属 app-b，未给 app-a 任何 ACL
	if st, _ := h.do(t, "POST", tgt, "messages", map[string]any{"text": "seed target"}, orchBearer(orchAppBToken)); st != http.StatusAccepted {
		t.Fatalf("seed tgt failed: %d", st)
	}
	if st, _ := h.do(t, "POST", tgtNoACL, "messages", map[string]any{"text": "seed target2"}, orchBearer(orchAppBToken)); st != http.StatusAccepted {
		t.Fatalf("seed tgt2 failed: %d", st)
	}

	// 注册 WP9 工具：TokenFunc 故意给 admin secret —— 即使 token 是管理员，
	// WP9 工具自身的 target ownerKey/acl 门禁仍必须拒绝未授权目标（cross_owner_forbidden），且零写请求。
	reg := tool.NewRegistry()
	if err := RegisterRCTools(reg, RCToolsOptions{
		BaseURL: h.srv.URL,
		TokenFunc: func() string {
			return orchAdminSecret
		},
		DefaultTimeoutSeconds: 2,
	}); err != nil {
		t.Fatalf("RegisterRCTools: %v", err)
	}
	sendTool, _ := reg.Get(RCToolSessionSendName)
	approveTool, _ := reg.Get(RCToolSessionApproveName)
	ctxA := types.WithApp(context.Background(), orchAppAName)
	tctxSrc := src

	// 1. callerAppId 防伪：0 HTTP 写请求
	msgBefore := h.countReqs("POST", "/rc/messages")
	m, isErr := orchCallTool(t, sendTool, ctxA, map[string]any{
		"sessionId": tgt, "text": "hi", "callerAppId": orchAppAName,
	}, tctxSrc)
	if !isErr || m["code"] != "caller_spoof" {
		t.Fatalf("spoof expected caller_spoof, got isErr=%v m=%v", isErr, m)
	}
	if got := h.countReqs("POST", "/rc/messages"); got != msgBefore {
		t.Fatalf("caller_spoof caused HTTP writes: %d -> %d", msgBefore, got)
	}

	// 2. 跨 owner 未 ACL 目标：cross_owner_forbidden，0 POST /rc/messages（即便 TokenFunc 是 admin）
	m, isErr = orchCallTool(t, sendTool, ctxA, map[string]any{
		"sessionId": tgtNoACL, "text": "cross-owner attempt",
	}, tctxSrc)
	if !isErr || m["code"] != "cross_owner_forbidden" {
		t.Fatalf("expected cross_owner_forbidden, got isErr=%v m=%v", isErr, m)
	}
	if got := h.countReqs("POST", "/rc/messages"); got != msgBefore {
		t.Fatalf("cross_owner_forbidden caused POST /messages: %d -> %d", msgBefore, got)
	}
	if te := h.te(tgtNoACL); te != nil {
		if n := te.Snapshot().TurnKeys; len(n) != 0 {
			t.Fatalf("target turnKeys unexpectedly modified: %v", n)
		}
	}

	// 3. admin 给目标加 ACL app:orchapp-a 后，rc_session_send 成功落进真实 Manager PostMessage，自动带 it- turnKey
	if st, _ := h.do(t, "POST", tgt, "acl", map[string]any{"add": []string{"app:" + orchAppAName}}, orchBearer(orchAdminSecret)); st != http.StatusOK {
		t.Fatalf("admin ACL add on tgt failed: %d", st)
	}
	m, isErr = orchCallTool(t, sendTool, ctxA, map[string]any{
		"sessionId": tgt, "text": "agent-to-agent hello",
	}, tctxSrc)
	if isErr {
		t.Fatalf("expected send success after ACL, got %v", m)
	}
	if tk, _ := m["turnKey"].(string); !strings.HasPrefix(tk, "it-") {
		t.Fatalf("expected it- turnKey, got %v", m["turnKey"])
	}
	if got := h.countReqs("POST", "/rc/messages"); got != msgBefore+1 {
		t.Fatalf("expected exactly 1 POST /messages after ACL, got delta %d", got-msgBefore)
	}
	// 验证所有工具 HTTP 请求都不带 ?token= 查询参数
	h.mu.Lock()
	for _, r := range *h.reqs {
		if strings.Contains(r.RawQuery, "token=") {
			t.Fatalf("token leaked into query: %s?%s", r.Path, r.RawQuery)
		}
	}
	h.mu.Unlock()

	// 4. rc_session_approve 高风险 Bash 自动 allow:true 被拒 high_risk_requires_human，0 POST /rc/permission
	if st, _ := h.do(t, "POST", tgt, "acl", map[string]any{"add": []string{"app:" + orchAppAName}}, orchBearer(orchAdminSecret)); st != http.StatusOK {
		t.Fatalf("acl ensure failed: %d", st)
	}
	// 源 SA 也开 ACL 读目标没问题（admin TokenFunc 读目标 state 已由 ownerKey 匹配/ACL 通过）
	h.te(tgt).setPending([]PendingItem{{
		ID: "perm-bash-1", Kind: "permission", ToolName: "Bash",
		Input: json.RawMessage(`{"command":"echo hi"}`), CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute),
	}})
	// allowRules 需放行 rc_session_approve：通过源会话 owner 发 preApprove 补齐
	if st, _ := h.do(t, "POST", src, "messages", map[string]any{
		"text": "add approve rule", "preApprove": []map[string]any{{"toolName": RCToolSessionApproveName}},
	}, orchBearer(orchAppAToken)); st != http.StatusAccepted {
		t.Fatalf("preApprove approve rule failed: %d", st)
	}
	permBefore := h.countReqs("POST", "/rc/permission")
	m, isErr = orchCallTool(t, approveTool, ctxA, map[string]any{
		"sessionId": tgt, "id": "perm-bash-1", "allow": true,
	}, tctxSrc)
	if !isErr || m["code"] != "high_risk_requires_human" {
		t.Fatalf("expected high_risk_requires_human, got isErr=%v m=%v", isErr, m)
	}
	if got := h.countReqs("POST", "/rc/permission"); got != permBefore {
		t.Fatalf("high_risk_requires_human leaked POST /permission: %d -> %d", permBefore, got)
	}

	// 5. 源 agentInterop=false 时拒绝跨会话写（agent_interop_disabled）
	const srcOff = "orch-src-off"
	if st, _ := h.do(t, "POST", srcOff, "messages", map[string]any{
		"text": "seed src off", "preApprove": []map[string]any{{"toolName": RCToolSessionSendName}},
	}, orchBearer(orchAppAToken)); st != http.StatusAccepted {
		t.Fatalf("seed srcOff failed: %d", st)
	}
	msgBefore = h.countReqs("POST", "/rc/messages")
	m, isErr = orchCallTool(t, sendTool, ctxA, map[string]any{
		"sessionId": tgt, "text": "should fail source gate",
	}, srcOff)
	if !isErr || m["code"] != "agent_interop_disabled" {
		t.Fatalf("expected agent_interop_disabled, got isErr=%v m=%v", isErr, m)
	}
	if got := h.countReqs("POST", "/rc/messages"); got != msgBefore {
		t.Fatalf("source policy denial still sent POST /messages: %d -> %d", msgBefore, got)
	}
}

func TestOrchestratorSyntheticGapSSEWithoutID(t *testing.T) {
	h := orchNewHarness(t)
	const sid = "orch-sse-gap"

	// 先加载会话（admin 不绑定具体 ownerKey）
	if st, _ := h.do(t, "GET", sid, "state", nil, orchBearer(orchAdminSecret)); st != http.StatusOK {
		t.Fatalf("load state failed: %d", st)
	}
	b, _, ok := h.mgr.SessionBusStore(sid)
	if !ok || b == nil {
		t.Fatalf("SessionBusStore failed")
	}
	// 预发一条普通帧 seq=1，SSE 带 Last-Event-ID: 0 立即确定性回放
	f1, err := b.Publish("turn_start", map[string]any{"turnId": "t-orch-1", "model": "test-model"})
	if err != nil {
		t.Fatalf("Publish: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", h.srv.URL+orchBaseSessionP+sid+"/rc/events", nil)
	req.Header.Set("Authorization", "Bearer "+orchAdminSecret)
	req.Header.Set("Last-Event-ID", fmt.Sprintf("%d", f1.Seq-1))
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status %d", resp.StatusCode)
	}

	// 订阅已建立后发送合成 rc_gap（不占 seq），多发几次消除订阅建立竞态
	go func() {
		for i := 0; i < 20; i++ {
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
				b.PublishSynthetic("rc_gap", map[string]any{"from": 1, "to": 3})
			}
		}
	}()

	type sseBlock struct {
		idLines []string
		event   string
	}
	var blocks []sseBlock
	var cur sseBlock
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if cur.event != "" || len(cur.idLines) > 0 {
				blocks = append(blocks, cur)
			}
			cur = sseBlock{}
			// 已同时拿到普通帧与合成 rc_gap 帧即可返回
			gotNormal, gotGap := false, false
			for _, blk := range blocks {
				if blk.event == "turn_start" && len(blk.idLines) == 1 {
					gotNormal = true
				}
				if blk.event == "rc_gap" {
					gotGap = true
				}
			}
			if gotNormal && gotGap {
				cancel()
				break
			}
			continue
		}
		if strings.HasPrefix(line, "id:") {
			cur.idLines = append(cur.idLines, strings.TrimSpace(strings.TrimPrefix(line, "id:")))
		} else if strings.HasPrefix(line, "event:") {
			cur.event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
	}

	foundNormal, foundGap := false, false
	for _, blk := range blocks {
		switch blk.event {
		case "turn_start":
			if len(blk.idLines) == 1 && blk.idLines[0] == fmt.Sprintf("%d", f1.Seq) {
				foundNormal = true
			}
		case "rc_gap":
			foundGap = true
			if len(blk.idLines) != 0 {
				t.Fatalf("synthetic rc_gap SSE block must have NO id: line, got %v", blk.idLines)
			}
		}
	}
	if !foundNormal || !foundGap {
		t.Fatalf("missing SSE frames: foundNormal=%v foundGap=%v blocks=%+v", foundNormal, foundGap, blocks)
	}
}
