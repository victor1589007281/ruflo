package botruntime

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/budget"
)

func TestRoleBudgetPromptAndSpecBudget(t *testing.T) {
	banned := []string{"没有最大轮数限制", "无限制", "无 --max-turns 限制"}

	bUnlim := budget.New(budget.SourceAPIRequest)
	bUnlim.MaxTurns = budget.Unlimited()
	bUnlim.WallTimeoutSec = budget.Unlimited()
	tUnlim := roleBudgetConstraintTextForBudget(bUnlim)
	if !strings.Contains(tUnlim, "不设固定上限") {
		t.Fatalf("unlimited text missing 不设固定上限: %q", tUnlim)
	}
	for _, b := range banned {
		if strings.Contains(tUnlim, b) {
			t.Fatalf("unlimited text contains banned phrase %q: %s", b, tUnlim)
		}
	}

	bInh := budget.New(budget.SourceRoleMeta)
	tInh := roleBudgetConstraintTextForBudget(bInh)
	if !strings.Contains(tInh, "继承") {
		t.Fatalf("inherit text must mention 继承: %q", tInh)
	}
	if strings.Contains(tInh, "不设固定上限") {
		t.Fatalf("inherit text must NOT claim unlimited: %q", tInh)
	}
	for _, b := range banned {
		if strings.Contains(tInh, b) {
			t.Fatalf("inherit text contains banned phrase %q: %s", b, tInh)
		}
	}

	bBound := budget.New(budget.SourceRoleMeta)
	bBound.MaxTurns = budget.Bounded(80)
	bBound.WallTimeoutSec = budget.Bounded(3600)
	bBound.MaxTokens = budget.Bounded(50000)
	tBound := roleBudgetConstraintTextForBudget(bBound)
	for _, want := range []string{"上限为 80 轮", "3600 秒", string(budget.SourceRoleMeta)} {
		if !strings.Contains(tBound, want) {
			t.Fatalf("bounded text missing %q: %s", want, tBound)
		}
	}

	// buildRoleWorkerSpec / buildRcWorkerSpec 在 req.Budget 非空时透传 Budget 并投影平铺字段。
	reqBound := botcontract.DispatchRequest{Role: "行研官", Budget: bBound, ModelAlias: "keep-model"}
	sp1 := buildRoleWorkerSpec("sess_b1", reqBound, "subj_b1", "keep-model", "/tmp", false, false)
	if sp1.Budget == nil || sp1.MaxTurns != 80 || sp1.MaxTokens != 50000 || !strings.Contains(sp1.SystemPrompt, "上限为 80 轮") {
		t.Fatalf("buildRoleWorkerSpec budget projection wrong: maxTurns=%d maxTokens=%d budgetNil=%v", sp1.MaxTurns, sp1.MaxTokens, sp1.Budget == nil)
	}
	if sp1.ModelAlias != "keep-model" || reqBound.Budget.MaxTurns.Value == nil || *reqBound.Budget.MaxTurns.Value != 80 {
		t.Fatal("model value or input budget mutated")
	}

	reqUnlim := botcontract.DispatchRequest{Role: "行研官", Budget: bUnlim}
	sp2 := buildRoleWorkerSpec("sess_b2", reqUnlim, "subj_b2", "", "/tmp", false, false)
	if sp2.Budget == nil || sp2.MaxTurns != 0 || sp2.Budget.MaxTurns.Mode != budget.ModeUnlimited {
		t.Fatalf("unlimited spec projection wrong: %+v", sp2)
	}

	sp3 := buildRcWorkerSpec("sess_b3", reqBound, "subj_b3", "", "/tmp")
	if sp3.Budget == nil || sp3.MaxTurns != 80 || sp3.MaxTokens != 50000 || !strings.Contains(sp3.SystemPrompt, "上限为 80 轮") {
		t.Fatalf("buildRcWorkerSpec budget projection wrong: %+v", sp3)
	}

	// req.Budget == nil 时保持原字段与旧提示词。
	spLegacy := buildRoleWorkerSpec("sess_b4", botcontract.DispatchRequest{MaxTurns: 0, TimeoutSec: 0}, "subj_b4", "", "/tmp", false, false)
	if spLegacy.Budget != nil || !strings.Contains(spLegacy.SystemPrompt, "单次运行未单独指定轮数上限") {
		t.Fatalf("legacy prompt/spec changed when Budget nil: %+v", spLegacy)
	}
}

func TestDispatchAndRoleConfigBudgetValidationAndMerge(t *testing.T) {
	ctx := context.Background()
	uid := "u_budget"

	t.Run("Dispatch rejects negative flat and invalid Budget with ErrInvalidInput before creating run", func(t *testing.T) {
		rt, st := newTestRuntimeWithCfg(t, Config{Cwd: t.TempDir()})
		cases := []struct {
			name string
			req  botcontract.DispatchRequest
			want string
		}{
			{"neg maxTurns", botcontract.DispatchRequest{Prompt: "p", MaxTurns: -1}, "maxTurns"},
			{"neg maxTokens", botcontract.DispatchRequest{Prompt: "p", MaxTokens: -5}, "maxTokens"},
			{"neg timeoutSec", botcontract.DispatchRequest{Prompt: "p", TimeoutSec: -10}, "timeoutSec"},
			{"invalid budget mode", botcontract.DispatchRequest{Prompt: "p", Budget: &budget.Contract{
				SchemaVersion: 1, Source: "api_request", MaxTurns: budget.Bound{Mode: "weird"},
			}}, "budget"},
			{"invalid budget bounded zero", botcontract.DispatchRequest{Prompt: "p", Budget: &budget.Contract{
				SchemaVersion: 1, Source: "api_request", MaxTurns: budget.Bounded(0),
			}}, "budget"},
			{"invalid budget schemaVersion", botcontract.DispatchRequest{Prompt: "p", Budget: &budget.Contract{
				SchemaVersion: 2, Source: "api_request",
			}}, "budget"},
		}
		for _, tc := range cases {
			_, _, err := rt.Dispatch(ctx, uid, tc.req)
			if !errors.Is(err, botcontract.ErrInvalidInput) {
				t.Fatalf("%s: expected ErrInvalidInput, got %v", tc.name, err)
			}
			if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Fatalf("%s: error must mention %s, got %v", tc.name, tc.want, err)
			}
		}
		runs, err := st.ListRuns(ctx, uid, "", nil, 50)
		if err != nil || len(runs) != 0 {
			t.Fatalf("rejected Dispatch must not create run rows, got %d (err=%v)", len(runs), err)
		}
	})

	t.Run("UpdateRoleConfig validation returns ErrInvalidInput and never partially persists", func(t *testing.T) {
		rt, _ := newTestRuntimeWithCfg(t, Config{Cwd: t.TempDir()})
		perm := "default"
		neg := -3
		zero := 0
		big := 90000
		for _, tc := range []struct {
			patch botcontract.RoleConfigPatch
			want  string
		}{
			{botcontract.RoleConfigPatch{MaxTurns: &neg, PermMode: &perm}, "maxTurns"},
			{botcontract.RoleConfigPatch{MaxTokens: &neg}, "maxTokens"},
			{botcontract.RoleConfigPatch{TimeoutSec: &zero}, "timeoutSec"},
			{botcontract.RoleConfigPatch{TimeoutSec: &neg}, "timeoutSec"},
			{botcontract.RoleConfigPatch{TimeoutSec: &big}, "timeoutSec"},
			{botcontract.RoleConfigPatch{Budget: &budget.Contract{SchemaVersion: 1, Source: "role_meta", MaxTokens: budget.Bounded(10)}}, "budget"},
		} {
			_, err := rt.UpdateRoleConfig(ctx, uid, "subj_cfg_val", tc.patch)
			if !errors.Is(err, botcontract.ErrInvalidInput) || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want)) {
				t.Fatalf("UpdateRoleConfig(%+v) err = %v, want ErrInvalidInput naming %s", tc.patch, err, tc.want)
			}
		}
		m, err := rt.loadRoleMeta(ctx, uid, "subj_cfg_val")
		if err != nil || m != nil {
			t.Fatalf("failed UpdateRoleConfig must not write bot_role_meta row, got %+v err=%v", m, err)
		}
	})

	t.Run("roleMeta Budget and MaxTurnsUnlimited roundtrip via loadRoleMeta and RoleDTO", func(t *testing.T) {
		rt, _ := newTestRuntimeWithCfg(t, Config{Cwd: t.TempDir()})
		b := budget.New(budget.SourceRoleMeta)
		b.WallTimeoutSec = budget.Bounded(3600)
		b.MaxTurns = budget.Bounded(80)
		b.MaxTokens = budget.Bounded(50000)
		dto, err := rt.UpdateRoleConfig(ctx, uid, "subj_rt_budget", botcontract.RoleConfigPatch{Budget: b})
		if err != nil {
			t.Fatalf("UpdateRoleConfig budget: %v", err)
		}
		if dto.Budget == nil || dto.MaxTurns != 80 || dto.TimeoutSec != 3600 || dto.MaxTokens != 50000 || dto.MaxTurnsUnlimited {
			t.Fatalf("RoleDTO budget fields wrong: %+v", dto)
		}
		m, err := rt.loadRoleMeta(ctx, uid, "subj_rt_budget")
		if err != nil || m == nil || m.Budget == nil || m.Budget.MaxTurns.Mode != budget.ModeBounded || m.Budget.Source != budget.SourceRoleMeta {
			t.Fatalf("loadRoleMeta budget wrong: %+v err=%v", m, err)
		}

		// 显式 maxTurnsUnlimited 切换为 unlimited 三态。
		unlim := true
		dto2, err := rt.UpdateRoleConfig(ctx, uid, "subj_rt_budget", botcontract.RoleConfigPatch{MaxTurnsUnlimited: &unlim})
		if err != nil {
			t.Fatalf("UpdateRoleConfig maxTurnsUnlimited: %v", err)
		}
		if !dto2.MaxTurnsUnlimited || dto2.MaxTurns != 0 || dto2.Budget == nil || dto2.Budget.MaxTurns.Mode != budget.ModeUnlimited {
			t.Fatalf("MaxTurnsUnlimited patch wrong: %+v", dto2)
		}
		// 模型字段不被预算改动触碰。
		if m.ModelAlias != dto2.ModelAlias {
			t.Fatal("ModelAlias unexpectedly changed")
		}
	})

	t.Run("Dispatch merges roleMeta.Budget under request budget and persists budget_json", func(t *testing.T) {
		botExec := newFakeExecutor()
		st := openTestStore(t)
		rt, err := New(st, newFakeExecutor(), Config{Cwd: t.TempDir(), WorkerExecutor: botExec, MaxConcurrentRuns: 2, MaxTurnSlots: 2})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		t.Cleanup(func() { _ = rt.Close() })

		roleB := budget.New(budget.SourceRoleMeta)
		roleB.WallTimeoutSec = budget.Bounded(3600)
		roleB.MaxTurns = budget.Bounded(80)
		roleB.MaxTokens = budget.Bounded(50000)
		if _, err := rt.UpdateRoleConfig(ctx, uid, "subj_merge_b", botcontract.RoleConfigPatch{Budget: roleB}); err != nil {
			t.Fatalf("seed roleMeta budget: %v", err)
		}
		// roleMeta.TimeoutSec 同步成了 3600；请求只覆盖 maxTurns=25，wall/maxTokens 从角色预算继承。
		reqB := budget.New(budget.SourceAPIRequest)
		reqB.MaxTurns = budget.Bounded(25)
		run, _, err := rt.Dispatch(ctx, uid, botcontract.DispatchRequest{
			SubjectKey:   "subj_merge_b",
			ExecutorType: "claude_native",
			Prompt:       "merged budget dispatch",
			Budget:       reqB,
		})
		if err != nil {
			t.Fatalf("Dispatch: %v", err)
		}
		if run.BudgetJSON == "" {
			t.Fatal("run.BudgetJSON must be persisted when budget present")
		}
		parsed, err := budget.Parse([]byte(run.BudgetJSON))
		if err != nil || parsed.Effective == nil || parsed.Effective.MaxTurns == nil || *parsed.Effective.MaxTurns != 25 ||
			parsed.Effective.WallTimeoutSec == nil || *parsed.Effective.WallTimeoutSec != 3600 ||
			parsed.Effective.MaxTokens == nil || *parsed.Effective.MaxTokens != 50000 {
			t.Fatalf("merged BudgetJSON mismatch: %s err=%v", run.BudgetJSON, err)
		}
		spec, gerr := botExec.Get(ctx, run.SessionID)
		if gerr != nil {
			t.Fatalf("botExec.Get spec: %v", gerr)
		}
		if spec.Budget == nil || spec.MaxTurns != 25 || spec.MaxTokens != 50000 {
			t.Fatalf("spec budget/maxTurns/maxTokens wrong: maxTurns=%d maxTokens=%d budgetNil=%v", spec.MaxTurns, spec.MaxTokens, spec.Budget == nil)
		}
		waitCond(t, 3*time.Second, "merged dispatch turn finishes", func() bool {
			c, gerr := st.GetRun(ctx, uid, run.ID)
			return gerr == nil && c != nil && (c.State == botcontract.RunStateCompleted || c.State == botcontract.RunStateFailed)
		})
	})

	t.Run("legacy 19-col bot_role_meta migrates all 3 columns and roundtrips budget_json", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := filepath.Join(dir, "legacy_role_meta.db")
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		_, err = raw.Exec(`CREATE TABLE bot_role_meta (
    user_id TEXT NOT NULL, subject_key TEXT NOT NULL,
    executor_type TEXT NOT NULL DEFAULT '', agent_name TEXT NOT NULL DEFAULT '',
    model_alias TEXT NOT NULL DEFAULT '', max_turns INTEGER NOT NULL DEFAULT 0,
    max_tokens INTEGER NOT NULL DEFAULT 0, timeout_sec INTEGER NOT NULL DEFAULT 0,
    session_policy TEXT NOT NULL DEFAULT '', perm_mode TEXT NOT NULL DEFAULT '',
    tool_profile TEXT NOT NULL DEFAULT '', allowed_tools_json TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '', legacy_session_ids_json TEXT NOT NULL DEFAULT '[]',
    legacy_subject_keys_json TEXT NOT NULL DEFAULT '[]', merged_into TEXT NOT NULL DEFAULT '',
    is_schedule_derived INTEGER NOT NULL DEFAULT 0, archived INTEGER NOT NULL DEFAULT 0,
    updated_at TEXT NOT NULL DEFAULT '', PRIMARY KEY (user_id, subject_key));
INSERT INTO bot_role_meta (user_id, subject_key, executor_type, session_id, max_turns) VALUES ('u', 'subj_x', 'claude_native', 'sid-x', 40);`)
		_ = raw.Close()
		if err != nil {
			t.Fatalf("seed 19-col table: %v", err)
		}
		st, err := botstore.Open(dbPath)
		if err != nil {
			t.Fatalf("botstore.Open: %v", err)
		}
		defer st.Close()
		rt, err := New(st, newFakeExecutor(), Config{Cwd: dir})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer rt.Close()

		m, err := rt.loadRoleMeta(ctx, "u", "subj_x")
		if err != nil || m == nil || m.MaxTurns != 40 || m.Budget != nil || m.MaxTurnsUnlimited {
			t.Fatalf("migrated legacy meta wrong: %+v err=%v", m, err)
		}
		b := budget.New(budget.SourceRoleMeta)
		b.MaxTurns = budget.Bounded(99)
		m.Budget = b
		m.MaxTurnsUnlimited = false
		m.MaxTurns = 99
		if err := rt.upsertRoleMeta(ctx, *m); err != nil {
			t.Fatalf("upsertRoleMeta after 3-column migration: %v", err)
		}
		m2, err := rt.loadRoleMeta(ctx, "u", "subj_x")
		if err != nil || m2.Budget == nil || m2.Budget.LegacyMaxTurns() != 99 {
			t.Fatalf("budget_json roundtrip after migration failed: %+v err=%v", m2, err)
		}
	})
}

func TestReconcileOrphansRCRemoteBusyFailSafe(t *testing.T) {
	ctx := context.Background()
	uid := "u_g19"

	newOrphan := func(t *testing.T, st *botstore.Store, runID, sessionID, leaseOffset string) *botcontract.Run {
		t.Helper()
		now := nowStr()
		lease := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
		if leaseOffset != "" {
			d, _ := time.ParseDuration(leaseOffset)
			lease = time.Now().UTC().Add(d).Format(time.RFC3339Nano)
		}
		r := &botcontract.Run{
			ID: runID, UserID: uid, SubjectKey: "subj_g19", SessionID: sessionID,
			State: botcontract.RunStateRunning, CreatedAt: now, UpdatedAt: now, StartedAt: now, LeaseUntil: lease, FenceToken: 3,
		}
		if err := st.CreateRun(ctx, uid, r); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
		return r
	}

	t.Run("RC session busy/uncertain/not-busy + cache + non-expired skip", func(t *testing.T) {
		st := openTestStore(t)
		rt, err := New(st, newFakeExecutor(), Config{Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer rt.Close()
		rt.noteUser(uid)

		sid := "rc_sess_g19"
		rt.markRCSession(sid)
		seedOrphan := newOrphan(t, st, "run_rc_1", sid, "")

		// 1) 远端忙 → 不回收。
		var calls atomic.Int32
		probeResBusy, probeResOK := true, true
		rt.remoteBusyProbe = func(_ context.Context, s string) (bool, bool) {
			calls.Add(1)
			if s != sid {
				t.Errorf("probe sessionID = %q, want %s", s, sid)
			}
			return probeResBusy, probeResOK
		}
		if n := rt.reconcileOrphansOnce(ctx); n != 0 {
			t.Fatalf("busy probe must prevent reclaim, got n=%d", n)
		}
		if got, _ := st.GetRun(ctx, uid, seedOrphan.ID); got.State != botcontract.RunStateRunning {
			t.Fatalf("run state changed to %s on busy probe", got.State)
		}
		// 2) TTL 缓存命中 → 第二次对账不再调用 probe。
		if n := rt.reconcileOrphansOnce(ctx); n != 0 || calls.Load() != 1 {
			t.Fatalf("expected cached probe (calls=1), got calls=%d n=%d", calls.Load(), n)
		}

		// 3) 状态不确定 (ok=false) → fail-safe 不回收。
		rt.remoteBusyCache = sync.Map{}
		probeResBusy, probeResOK = false, false
		if n := rt.reconcileOrphansOnce(ctx); n != 0 {
			t.Fatalf("uncertain probe must not reclaim, got n=%d", n)
		}

		// 4) 明确不忙 (busy=false, ok=true) → 回收为 failed 且 fence_token +1。
		rt.remoteBusyCache = sync.Map{}
		probeResBusy, probeResOK = false, true
		if n := rt.reconcileOrphansOnce(ctx); n != 1 {
			t.Fatalf("expected 1 reclaimed run, got %d", n)
		}
		got, _ := st.GetRun(ctx, uid, seedOrphan.ID)
		if got.State != botcontract.RunStateFailed || got.FenceToken != seedOrphan.FenceToken+1 {
			t.Fatalf("reclaimed run wrong: state=%s fence=%d (orig %d)", got.State, got.FenceToken, seedOrphan.FenceToken)
		}
	})

	t.Run("non-expired lease never probes and non-RC local orphan reaped without probe", func(t *testing.T) {
		st := openTestStore(t)
		rt, err := New(st, newFakeExecutor(), Config{Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer rt.Close()
		rt.noteUser(uid)
		rcSess := "rc_sess_g19_fresh"
		rt.markRCSession(rcSess)
		fresh := newOrphan(t, st, "run_rc_fresh", rcSess, "30m")
		localSess := "bot_sess_local_g19"
		localOrphan := newOrphan(t, st, "run_local_1", localSess, "")

		var calls atomic.Int32
		rt.remoteBusyProbe = func(context.Context, string) (bool, bool) {
			calls.Add(1)
			return false, true
		}
		n := rt.reconcileOrphansOnce(ctx)
		if n != 1 {
			t.Fatalf("expected only local non-RC orphan reclaimed (n=1), got %d", n)
		}
		if calls.Load() != 0 {
			t.Fatalf("probe must not run for non-expired RC lease or non-RC session, calls=%d", calls.Load())
		}
		if c, _ := st.GetRun(ctx, uid, fresh.ID); c.State != botcontract.RunStateRunning {
			t.Fatalf("non-expired RC run must stay running, got %s", c.State)
		}
		if c, _ := st.GetRun(ctx, uid, localOrphan.ID); c.State != botcontract.RunStateFailed {
			t.Fatalf("local orphan should be reclaimed, got %s", c.State)
		}
	})

	t.Run("default HTTP probe auth path busy extraction errors and token-empty zero network", func(t *testing.T) {
		var stateMu sync.Mutex
		var hits atomic.Int32
		lastPath, lastAuth := "", ""
		statusCode := http.StatusOK
		body := `{"busy":true}`
		var releaseSlow chan struct{}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			stateMu.Lock()
			p, a, code, b, slow := r.URL.Path, r.Header.Get("Authorization"), statusCode, body, releaseSlow
			stateMu.Unlock()
			hits.Add(1)
			stateMu.Lock()
			lastPath, lastAuth = p, a
			stateMu.Unlock()
			if slow != nil {
				<-slow
			}
			w.WriteHeader(code)
			_, _ = w.Write([]byte(b))
		}))
		defer srv.Close()

		setResp := func(code int, b string) {
			stateMu.Lock()
			statusCode, body = code, b
			stateMu.Unlock()
		}
		setSlow := func(ch chan struct{}) {
			stateMu.Lock()
			releaseSlow = ch
			stateMu.Unlock()
		}
		getPathAuth := func() (string, string) {
			stateMu.Lock()
			defer stateMu.Unlock()
			return lastPath, lastAuth
		}

		t.Setenv("CLAUDE_GO_REMOTE_BASE_URL", srv.URL)
		t.Setenv("CLAUDE_GO_REMOTE_TOKEN", "tok-test")
		t.Setenv("CLAUDE_GO_APP_TOKEN", "")

		rt, err := New(openTestStore(t), newFakeExecutor(), Config{Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer rt.Close()

		sid := "sess_http_probe"
		busy, ok := rt.defaultRemoteBusyProbe(context.Background(), sid)
		gotPath, gotAuth := getPathAuth()
		if !busy || !ok || gotPath != "/api/sessions/"+sid+"/rc/state" || gotAuth != "Bearer tok-test" {
			t.Fatalf("HTTP probe busy case wrong: busy=%v ok=%v path=%q auth=%q", busy, ok, gotPath, gotAuth)
		}

		setResp(http.StatusOK, `{"busy":false}`)
		if b, ok := rt.defaultRemoteBusyProbe(context.Background(), sid); b || !ok {
			t.Fatalf("busy:false should return (false,true), got (%v,%v)", b, ok)
		}
		setResp(http.StatusOK, `{"state":{"busy":true}}`)
		if b, ok := rt.defaultRemoteBusyProbe(context.Background(), sid); !b || !ok {
			t.Fatalf("nested state.busy:true should return (true,true), got (%v,%v)", b, ok)
		}
		setResp(http.StatusOK, `{}`)
		if _, ok := rt.defaultRemoteBusyProbe(context.Background(), sid); ok {
			t.Fatal("missing busy field must be uncertain (ok=false)")
		}
		setResp(http.StatusInternalServerError, `{}`)
		if _, ok := rt.defaultRemoteBusyProbe(context.Background(), sid); ok {
			t.Fatal("500 status must be uncertain (ok=false)")
		}
		setResp(http.StatusOK, body)

		// 超时路径：服务端阻塞，短 ctx 到期 → ok=false，不阻塞测试退出。
		slowCh := make(chan struct{})
		setSlow(slowCh)
		cctx, ccancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		_, ok = rt.defaultRemoteBusyProbe(cctx, sid)
		ccancel()
		close(slowCh)
		setSlow(nil)
		if ok {
			t.Fatal("timed out probe must return ok=false")
		}

		// token 为空：绝不发起任何 HTTP 请求。
		before := hits.Load()
		t.Setenv("CLAUDE_GO_REMOTE_TOKEN", "")
		t.Setenv("CLAUDE_GO_APP_TOKEN", "")
		if _, ok := rt.defaultRemoteBusyProbe(context.Background(), sid); ok {
			t.Fatal("empty token must return ok=false")
		}
		if hits.Load() != before {
			t.Fatalf("empty token triggered network I/O: before=%d after=%d", before, hits.Load())
		}

		// 通过 reconcileOrphansOnce 集成：走默认 HTTP 探针 busy=true 时保留，busy=false 时回收。
		t.Setenv("CLAUDE_GO_REMOTE_TOKEN", "tok-test")
		sid2 := "rc_sess_http_g19"
		stHTTP := openTestStore(t)
		rtHTTP, err := New(stHTTP, newFakeExecutor(), Config{Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("New rtHTTP: %v", err)
		}
		defer rtHTTP.Close()
		rtHTTP.noteUser(uid)
		rtHTTP.markRCSession(sid2)
		newOrphan(t, stHTTP, "run_rc_http", sid2, "")
		setResp(http.StatusOK, `{"busy":true}`)
		if n := rtHTTP.reconcileOrphansOnce(ctx); n != 0 {
			t.Fatalf("default HTTP busy=true must prevent reclaim, got %d", n)
		}
		setResp(http.StatusOK, `{"busy":false}`)
		rtHTTP.remoteBusyCache = sync.Map{}
		if n := rtHTTP.reconcileOrphansOnce(ctx); n != 1 {
			t.Fatalf("default HTTP busy=false should reclaim expired RC orphan, got %d", n)
		}
	})
}
