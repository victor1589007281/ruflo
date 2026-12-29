package botruntime

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

func TestScheduledTaskStableSessionBudgetIsolationAndReceipt(t *testing.T) {
	fake := newFakeExecutor()
	var mu sync.Mutex
	var seenSess []string
	var seenOverrides []sessionapi.TurnRunOverrides
	var sawOverride []bool
	fake.setHook(func(ctx context.Context, hostRunID, sessionID, prompt string) (string, error) {
		mu.Lock()
		seenSess = append(seenSess, sessionID)
		tro, ok := sessionapi.TurnRunOverridesFromContext(ctx)
		seenOverrides = append(seenOverrides, tro)
		sawOverride = append(sawOverride, ok)
		mu.Unlock()
		// 触发一次可选 OnTurnProgress 回调（WebappExecutor 之外的执行器不触发也能记录基础轨迹）。
		return `{"kind":"ready","summary":"巡检正常","markdown":"## 巡检报告\n一切正常"}`, nil
	})

	rt, st := newTestRuntimeWithCfg(t, Config{WorkerExecutor: fake})
	uid := "u_sched_iso"
	subjectKey := "subj_sched_iso_role"
	roleSessionID := "11111111-2222-4333-8444-555555555555"
	seedRoleSubject(t, st, uid, subjectKey, "AI 质量官", botcontract.KindBot, roleSessionID)
	ctx := context.Background()
	if err := rt.upsertRoleMeta(ctx, roleMetaRow{
		UserID: uid, SubjectKey: subjectKey, ExecutorType: "claude_native",
		SessionID: roleSessionID, PermMode: "bypass",
		MaxTurns: 30, MaxTokens: 70000, ModelAlias: "orig-model", SessionPolicy: "reuse_role_session",
	}); err != nil {
		t.Fatalf("seed roleMeta: %v", err)
	}

	countProcessReceipts := func() (int, []botcontract.ChatMessage) {
		msgs, err := st.ListChat(context.Background(), uid, 200, 0)
		if err != nil {
			t.Fatalf("ListChat: %v", err)
		}
		var matched []botcontract.ChatMessage
		for _, m := range msgs {
			if m.Kind == "receipt" && m.Title == "定时任务过程摘要" {
				matched = append(matched, m)
			}
		}
		return len(matched), matched
	}

	in := ScheduledTaskInput{
		UserID: uid, TargetKind: "bot_dispatch", SubjectKey: subjectKey,
		Prompt: "定时巡检", MaxTurns: 5, MaxTokens: 12345, TimeoutSec: 60,
		ModelAlias: "sched-model", OneShot: true, RunKey: "rk-1",
	}
	out1, err := rt.ExecuteScheduledTask(ctx, in)
	if err != nil || !out1.Accepted {
		t.Fatalf("run1 schedule: accepted=%v err=%v out=%+v", out1.Accepted, err, out1)
	}
	if out1.Verdict != "ready" {
		t.Fatalf("run1 verdict = %q errText=%s", out1.Verdict, out1.ErrorText)
	}
	in.RunKey = "rk-2"
	out2, err := rt.ExecuteScheduledTask(ctx, in)
	if err != nil || !out2.Accepted {
		t.Fatalf("run2 schedule: accepted=%v err=%v", out2.Accepted, err)
	}

	// 即使 OneShot=true（task.Once），默认也应落在角色稳定会话上，而不是新 UUID。
	if out1.SessionID != roleSessionID || out2.SessionID != roleSessionID {
		t.Fatalf("scheduled runs must share stable role session %s, got out1=%s out2=%s", roleSessionID, out1.SessionID, out2.SessionID)
	}
	mu.Lock()
	if len(seenSess) < 2 || seenSess[0] != roleSessionID || seenSess[1] != roleSessionID {
		t.Fatalf("executor saw session IDs %v, want both %s", seenSess, roleSessionID)
	}
	for i := 0; i < 2; i++ {
		if !sawOverride[i] || seenOverrides[i].Source != "schedule" {
			t.Fatalf("run %d expected TurnRunOverrides Source=schedule, got ok=%v %+v", i, sawOverride[i], seenOverrides[i])
		}
		b := seenOverrides[i].Budget
		if b == nil || b.MaxTurns.Mode != budget.ModeBounded || b.MaxTurns.Value == nil || *b.MaxTurns.Value != 5 ||
			b.MaxTokens.Mode != budget.ModeBounded || b.MaxTokens.Value == nil || *b.MaxTokens.Value != 12345 {
			t.Fatalf("run %d per-turn budget contract wrong: %+v", i, b)
		}
	}
	mu.Unlock()

	// bot_role_meta 不被定时任务的 maxTurns/maxTokens/modelAlias/sessionPolicy 污染。
	meta, err := rt.loadRoleMeta(ctx, uid, subjectKey)
	if err != nil || meta == nil {
		t.Fatalf("loadRoleMeta: %v", err)
	}
	if meta.MaxTurns != 30 || meta.MaxTokens != 70000 || meta.ModelAlias != "orig-model" || meta.SessionPolicy != "reuse_role_session" {
		t.Fatalf("bot_role_meta polluted by schedule budget/policy/model: maxTurns=%d maxTokens=%d model=%q policy=%q",
			meta.MaxTurns, meta.MaxTokens, meta.ModelAlias, meta.SessionPolicy)
	}
	if meta.SessionID != roleSessionID {
		t.Fatalf("roleMeta.SessionID changed: %s", meta.SessionID)
	}

	// fakeExecutor 收到的 spec 必须标记 TurnBudgetOnly 且钉住目标会话，避免 WebappExecutor /ensure 携带预算。
	sp, ok := func() (sessionapi.Spec, bool) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		s, o := fake.specs[roleSessionID]
		return s, o
	}()
	if !ok || !sp.TurnBudgetOnly || sp.ExplicitSessionID != roleSessionID {
		t.Fatalf("spec for scheduled turn should have TurnBudgetOnly=true and ExplicitSessionID=%s: ok=%v %+v", roleSessionID, ok, sp)
	}

	// 定时任务过程摘要回执：每次 run 至少 1 条（deferred 落盘与 run 终态几乎同时完成，轮询最多 3s）。
	var nReceipts int
	var receipts []botcontract.ChatMessage
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		nReceipts, receipts = countProcessReceipts()
		if nReceipts >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if nReceipts < 2 {
		t.Fatalf("expected >=2 schedule process summary receipts, got %d", nReceipts)
	}
	foundBody := false
	for _, m := range receipts {
		if strings.Contains(m.Text, roleSessionID) && strings.Contains(m.Text, "过程轨迹") && strings.Contains(m.Text, "回合开始执行") {
			foundBody = true
		}
	}
	if !foundBody {
		t.Fatalf("process summary receipt missing expected fields: %+v", receipts[0].Text)
	}

	// 非定时 Dispatch（TurnBudgetOnly=false）不写“定时任务过程摘要”。
	beforeManual, _ := countProcessReceipts()
	mrun, _, err := rt.Dispatch(ctx, uid, botcontract.DispatchRequest{
		SubjectKey: subjectKey, SubjectKind: botcontract.KindBot, ExecutorType: "claude_native",
		Prompt: "手动交互轮", SessionID: roleSessionID,
	})
	if err != nil {
		t.Fatalf("manual Dispatch: %v", err)
	}
	if _, timedOut := rt.pollRunUntilTerminal(ctx, uid, mrun.ID, 10); timedOut {
		t.Fatal("manual run timed out")
	}
	time.Sleep(150 * time.Millisecond)
	afterManual, _ := countProcessReceipts()
	if afterManual != beforeManual {
		t.Fatalf("non-schedule run must not emit schedule process summary receipts: before=%d after=%d", beforeManual, afterManual)
	}
}

func TestScheduledTaskExplicitFreshSessionPolicy(t *testing.T) {
	fake := newFakeExecutor()
	rt, st := newTestRuntimeWithCfg(t, Config{WorkerExecutor: fake})
	uid := "u_sched_fresh"
	subjectKey := "subj_sched_fresh_role"
	roleSessionID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	seedRoleSubject(t, st, uid, subjectKey, "研究员", botcontract.KindBot, roleSessionID)
	ctx := context.Background()
	if err := rt.upsertRoleMeta(ctx, roleMetaRow{
		UserID: uid, SubjectKey: subjectKey, ExecutorType: "claude_native",
		SessionID: roleSessionID, PermMode: "bypass", SessionPolicy: "reuse_role_session",
	}); err != nil {
		t.Fatalf("seed roleMeta: %v", err)
	}

	base := ScheduledTaskInput{
		UserID: uid, TargetKind: "bot_dispatch", SubjectKey: subjectKey,
		Prompt: "独立会话任务", TimeoutSec: 60, SessionPolicy: "fresh_session", OneShot: true,
	}
	base.RunKey = "fresh-1"
	o1, err := rt.ExecuteScheduledTask(ctx, base)
	if err != nil {
		t.Fatalf("fresh run1: %v", err)
	}
	base.RunKey = "fresh-2"
	o2, err := rt.ExecuteScheduledTask(ctx, base)
	if err != nil {
		t.Fatalf("fresh run2: %v", err)
	}
	if o1.SessionID == "" || o2.SessionID == "" || o1.SessionID == o2.SessionID || o1.SessionID == roleSessionID {
		t.Fatalf("explicit fresh_session must produce distinct new sessions != role session: %s, %s (role=%s)", o1.SessionID, o2.SessionID, roleSessionID)
	}
	meta, err := rt.loadRoleMeta(ctx, uid, subjectKey)
	if err != nil || meta == nil {
		t.Fatalf("loadRoleMeta: %v", err)
	}
	if meta.SessionID != roleSessionID || meta.SessionPolicy != "reuse_role_session" {
		t.Fatalf("fresh_session scheduled runs must not rewrite role default session/policy: %+v", meta)
	}
}
