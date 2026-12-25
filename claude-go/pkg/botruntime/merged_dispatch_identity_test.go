package botruntime

import (
	"context"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

func setupMergedQualityRole(t *testing.T) (*Runtime, *botstore.Store, string, string, string, string) {
	t.Helper()
	ts, _ := newFakeWebappEnsureServer(t)
	we := sessionapi.NewWebappExecutorWith(ts.URL, "test-token", ts.Client())
	fx := newFakeExecutor()
	fx.setHook(func(ctx context.Context, hostRunID, sessionID, prompt string) (string, error) {
		return "## 直连确认\n\n我是「AI 运行质量官」，正常收到消息。", nil
	})
	hybrid := &hybridWebappExec{WebappExecutor: we, fx: fx}

	st := openTestStore(t)
	rt, err := New(st, fx, Config{Cwd: t.TempDir(), WorkerExecutor: hybrid, MaxTurnSlots: 8, MaxConcurrentRuns: 8})
	if err != nil {
		t.Fatalf("New runtime: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	t.Setenv("BOT_ROLE_BACKUP_DIR", t.TempDir())

	uid := "u_merged_identity"
	targetKey := "subj_wsc_1bdd_target"
	targetSID := "1bdd9e65-1111-4222-8333-444444444444"
	srcKey := "subj_sched_de83_source"
	srcSID := "5f677461-2222-4222-8333-555555555555"

	seedRoleSubject(t, st, uid, targetKey, "AI 运行质量官", botcontract.KindBot, targetSID)
	seedRoleSubject(t, st, uid, srcKey, "AI 运行质量日报", botcontract.KindBot, srcSID)

	if _, err := rt.BindNativeRole(context.Background(), uid, botcontract.RoleBindNativeRequest{
		SubjectKey:       targetKey,
		Name:             "AI 运行质量官",
		Role:             "AI 运行质量官",
		SessionID:        targetSID,
		Cwd:              "/home/victor/base/git/gitee/webapp-service",
		ModelAlias:       "opencode:deepseek-v4.1-flash",
		PermMode:         "bypass",
		TimeoutSec:       1800,
		MergeSubjectKeys: []string{srcKey},
	}); err != nil {
		t.Fatalf("BindNativeRole: %v", err)
	}
	return rt, st, uid, targetKey, targetSID, srcKey
}

func assertCanonicalQualityIntact(t *testing.T, rt *Runtime, uid, targetKey, targetSID, srcKey string) {
	t.Helper()
	ctx := context.Background()
	sub, ok, err := rt.findSubject(ctx, uid, targetKey)
	if err != nil || !ok {
		t.Fatalf("canonical subject missing: ok=%v err=%v", ok, err)
	}
	if sub.Name != "AI 运行质量官" || sub.Role != "AI 运行质量官" {
		t.Fatalf("canonical name/role clobbered: name=%q role=%q", sub.Name, sub.Role)
	}
	if sub.Species != botcontract.SpeciesBee {
		t.Fatalf("canonical species clobbered: %q (want bee)", sub.Species)
	}
	m, err := rt.loadRoleMeta(ctx, uid, targetKey)
	if err != nil || m == nil {
		t.Fatalf("canonical roleMeta missing: %v", err)
	}
	if m.TimeoutSec != 1800 || m.SessionID != targetSID {
		t.Fatalf("canonical roleMeta clobbered: timeoutSec=%d sessionID=%q", m.TimeoutSec, m.SessionID)
	}
	src, ok, _ := rt.findSubject(ctx, uid, srcKey)
	if !ok || src.Name != "AI 运行质量日报" {
		t.Fatalf("source historical subjects row must be kept: %+v ok=%v", src, ok)
	}
}

func TestAskColleagueMergedSourceRedirectsWithoutClobberingCanonical(t *testing.T) {
	rt, st, uid, targetKey, targetSID, srcKey := setupMergedQualityRole(t)
	ctx := context.Background()

	// Super Bot 按旧派生 key 直接问同事（不传 timeoutSec -> 默认等待超时 900s，也不能污染持久 1800s）。
	res, err := rt.askColleague(ctx, uid, srcKey, "请确认你是哪个角色", 0, 0, 0, nil)
	if err != nil {
		t.Fatalf("askColleague err: %v", err)
	}
	if res["ok"] != true || res["status"] != botcontract.RunStateCompleted {
		t.Fatalf("askColleague not completed: %#v", res)
	}
	assertCanonicalQualityIntact(t, rt, uid, targetKey, targetSID, srcKey)

	runs, err := st.ListRuns(ctx, uid, "", nil, 20)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	var found bool
	for _, r := range runs {
		if r.Prompt == "请确认你是哪个角色" {
			found = true
			if r.SubjectKey != targetKey || r.SessionID != targetSID {
				t.Fatalf("run recorded under wrong subject/session: subject=%s session=%s", r.SubjectKey, r.SessionID)
			}
		}
	}
	if !found {
		t.Fatal("askColleague run not found in runs")
	}
}

func TestDispatchMergedSourceIgnoresSourceCarriedIdentity(t *testing.T) {
	rt, _, uid, targetKey, targetSID, srcKey := setupMergedQualityRole(t)
	ctx := context.Background()

	// 调用方先用源 subjectKey 查出源卡片 Name/Role/SessionID/Species 后透传给 Dispatch（schedule.go 路径）。
	run, sub, err := rt.Dispatch(ctx, uid, botcontract.DispatchRequest{
		SubjectKey:  srcKey,
		SubjectKind: botcontract.KindBot,
		SessionID:   "5f677461-2222-4222-8333-555555555555",
		Name:        "AI 运行质量日报",
		Role:        "Super Bot 同事",
		Species:     botcontract.SpeciesDog,
		Title:       "AI 运行质量日报",
		Prompt:      "定时日报投递",
		TimeoutSec:  300, // 单次运行超时也不应改写角色持久 1800s
	})
	if err != nil {
		t.Fatalf("Dispatch err: %v", err)
	}
	if sub.Key != targetKey || run.SubjectKey != targetKey {
		t.Fatalf("dispatch did not redirect to canonical: sub=%s run=%s", sub.Key, run.SubjectKey)
	}
	if sub.Name != "AI 运行质量官" || sub.Role != "AI 运行质量官" || sub.SessionID != targetSID {
		t.Fatalf("dispatch returned clobbered subject: %+v", sub)
	}
	assertCanonicalQualityIntact(t, rt, uid, targetKey, targetSID, srcKey)
}
