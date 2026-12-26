package botruntime

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// TestBindBotRcSessionSkipsFixedRoleTrackRewrite 验证桌面批量绑定不会把固定角色
// （claude_native / webapp_claude）的会话轨道改写为 bunny，且优先沿用角色既有会话 ID。
func TestBindBotRcSessionSkipsFixedRoleTrackRewrite(t *testing.T) {
	var mu sync.Mutex
	var reqs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, r.Method+" "+r.URL.Path)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	st := openTestStore(t)
	r, err := New(st, newFakeExecutor(), Config{
		WorkerExecutor: sessionapi.NewWebappExecutorWith(srv.URL, "test-token", nil),
		Cwd:            t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	ctx := context.Background()
	uid := "u_fixed_bind"
	roleSID := "1bdd9e65-1111-4222-8333-444444444444"
	subKey := "subj_wsc_" + roleSID
	seedRoleSubject(t, st, uid, subKey, "AI 运行质量官", botcontract.KindBot, roleSID)
	if err := r.upsertRoleMeta(ctx, roleMetaRow{
		UserID: uid, SubjectKey: subKey, ExecutorType: "claude_native",
		SessionID: roleSID, PermMode: "bypass",
	}); err != nil {
		t.Fatalf("upsertRoleMeta: %v", err)
	}

	sub, ok, err := r.findSubject(ctx, uid, subKey)
	if err != nil || !ok {
		t.Fatalf("findSubject: ok=%v err=%v", ok, err)
	}
	gotSID, err := r.BindBotRcSession(ctx, uid, sub)
	if err != nil {
		t.Fatalf("BindBotRcSession: %v", err)
	}
	if gotSID != roleSID {
		t.Fatalf("sessionID=%q want %q", gotSID, roleSID)
	}
	mu.Lock()
	gotReqs := append([]string(nil), reqs...)
	mu.Unlock()
	if len(gotReqs) != 0 {
		t.Fatalf("fixed role must not trigger webapp ensure requests, got %v", gotReqs)
	}
	if !r.isRCSession(roleSID) {
		t.Fatal("fixed role session must stay on RC track")
	}
	if r.isBunnyBotSession(roleSID) {
		t.Fatal("fixed role session must not be treated as bunny session")
	}
}

// TestBindBotRcSessionPreservesExistingTrack 验证普通同事批绑定遇到既有执行轨道时保留原轨道，
// 不会把用户/角色选定的 rc 轨道悄悄改写回默认 bunny。
func TestBindBotRcSessionPreservesExistingTrack(t *testing.T) {
	var mu sync.Mutex
	var ensureBodies []map[string]any
	subKey := "subj_keep_track"
	sid := "aaaaaaaa-1111-4222-8333-444444444444"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/internal/claude-agent-sessions/bindings/") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "binding_key": sid, "session_id": sid,
				"template": BotRcTemplate, "template_hash": "h1",
				"remote_backend": "claude-go", "executionTrack": "rc",
				"model": "kimi:k3.2-flash", "spec_cwd": "/tmp",
			})
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/internal/claude-agent-sessions/ensure" {
			raw, _ := io.ReadAll(r.Body)
			var b map[string]any
			_ = json.Unmarshal(raw, &b)
			mu.Lock()
			ensureBodies = append(ensureBodies, b)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"binding_key":"` + sid + `","session_id":"` + sid + `","template":"desk.bot-rc","template_hash":"h1","remote_backend":"claude-go","executionTrack":"rc"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	st := openTestStore(t)
	r, err := New(st, newFakeExecutor(), Config{
		WorkerExecutor: sessionapi.NewWebappExecutorWith(srv.URL, "test-token", nil),
		Cwd:            t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	ctx := context.Background()
	uid := "u_keep_track"
	seedRoleSubject(t, st, uid, subKey, "普通同事", botcontract.KindBot, sid)
	sub, ok, err := r.findSubject(ctx, uid, subKey)
	if err != nil || !ok {
		t.Fatalf("findSubject: ok=%v err=%v", ok, err)
	}
	if _, err := r.BindBotRcSession(ctx, uid, sub); err != nil {
		t.Fatalf("BindBotRcSession: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(ensureBodies) == 0 {
		t.Fatal("expected webapp ensure request")
	}
	if got := ensureBodies[0]["executionTrack"]; got != "rc" {
		t.Fatalf("ensure executionTrack=%v want rc (existing spec track preserved)", got)
	}
}

// TestIdleNudgeSelfHealsFixedRoleSpecToRC 验证固定角色空闲 nudge 遇到缺失或被改成 bunny 的
// Spec 时，按 bot_role_meta 重建并钉回 rc + 对应 executor，绝不落 bunny。
func TestIdleNudgeSelfHealsFixedRoleSpecToRC(t *testing.T) {
	ctx := context.Background()
	rt, st := newTestRuntimeWithCfg(t, Config{})
	uid := "u_idle_heal"
	sid := "1bdd9e65-5555-4222-8333-666666666666"
	subKey := "subj_heal_" + sid
	seedRoleSubject(t, st, uid, subKey, "AI 运行质量官", botcontract.KindBot, sid)
	if err := rt.upsertRoleMeta(ctx, roleMetaRow{
		UserID: uid, SubjectKey: subKey, ExecutorType: "claude_native",
		SessionID: sid, ModelAlias: "opencode:deepseek-v4.1-flash",
		PermMode: "bypass", ToolProfile: "coding",
	}); err != nil {
		t.Fatalf("upsertRoleMeta: %v", err)
	}
	rt.markRCSession(sid)

	// 历史批绑定把这个会话的 Spec 改成了 bunny。
	fx := rt.exec.(*fakeExecutor)
	fx.mu.Lock()
	fx.specs[sid] = sessionapi.Spec{
		ID: sid, Template: BotRcTemplate, Backend: "webapp-claude-go-rc",
		ExecutionTrack: "bunny", Executor: "native",
	}
	fx.mu.Unlock()

	sub, ok, err := rt.findSubject(ctx, uid, subKey)
	if err != nil || !ok {
		t.Fatalf("findSubject: ok=%v err=%v", ok, err)
	}
	receipt, err := rt.SteerOrSupplement(ctx, uid, subKey, "发一下今天的质量日报", "auto")
	if err != nil {
		t.Fatalf("SteerOrSupplement: %v", err)
	}
	if receipt.Disposition != botcontract.DispStartedNewTurn {
		t.Fatalf("disposition=%q want %q", receipt.Disposition, botcontract.DispStartedNewTurn)
	}
	_ = sub

	fx.mu.Lock()
	spec := fx.specs[sid]
	fx.mu.Unlock()
	if spec.ExecutionTrack != "rc" {
		t.Fatalf("healed spec executionTrack=%q want rc", spec.ExecutionTrack)
	}
	if spec.Executor != "native" {
		t.Fatalf("healed spec executor=%q want native", spec.Executor)
	}
	if spec.ModelAlias != "opencode:deepseek-v4.1-flash" {
		t.Fatalf("healed spec model=%q", spec.ModelAlias)
	}
	if !strings.Contains(spec.SystemPrompt, "固定专家角色") {
		t.Fatalf("healed spec prompt not rebuilt from role meta: %q", spec.SystemPrompt)
	}
	if !rt.isNativeSession(sid) || rt.isBunnyBotSession(sid) {
		t.Fatal("healed fixed role session must be native + non-bunny")
	}
}
