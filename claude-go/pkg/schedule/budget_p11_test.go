package schedule

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/termreason"
)

func TestLegacyPolicyBudgetMigration(t *testing.T) {
	svc := newTestService(t, Config{})
	task, err := svc.Create(context.Background(), TaskInput{
		Name:   "legacy-default",
		Cron:   "0 9 * * *",
		Target: Target{Kind: TargetBuiltinSync, SyncSource: "ima", Prompt: "sync"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if task.Policy.TimeoutSec != 600 {
		t.Fatalf("builtin_sync default timeoutSec = %d, want 600", task.Policy.TimeoutSec)
	}
	b := task.Policy.Budget
	if b == nil {
		t.Fatal("legacy policy must migrate Budget on create/read")
	}
	if b.WallTimeoutSec.Mode != budget.ModeBounded || b.WallTimeoutSec.Value == nil || *b.WallTimeoutSec.Value != 600 {
		t.Fatalf("wallTimeoutSec = %+v, want bounded 600", b.WallTimeoutSec)
	}
	if b.Source != budget.SourcePlatformDefault {
		t.Fatalf("Source = %q, want %q", b.Source, budget.SourcePlatformDefault)
	}
	if b.MaxTurns.Mode != budget.ModeInherit || b.MaxTokens.Mode != budget.ModeInherit {
		t.Fatalf("0 flat fields must migrate to inherit, not unlimited: %+v %+v", b.MaxTurns, b.MaxTokens)
	}

	task2, err := svc.Create(context.Background(), TaskInput{
		Name:   "legacy-positive",
		Cron:   "0 9 * * *",
		Target: Target{Kind: TargetBotDispatch, SubjectKey: "subj1"},
		Policy: Policy{MaxTurns: 12, MaxTokens: 4096},
	})
	if err != nil {
		t.Fatalf("Create 2: %v", err)
	}
	if task2.Policy.TimeoutSec != 1800 || task2.Policy.Budget.WallTimeoutSec.Mode != budget.ModeBounded {
		t.Fatalf("bot_dispatch default timeout = %d", task2.Policy.TimeoutSec)
	}
	if task2.Policy.Budget.MaxTurns.Mode != budget.ModeBounded || *task2.Policy.Budget.MaxTurns.Value != 12 {
		t.Fatalf("maxTurns migration failed: %+v", task2.Policy.Budget.MaxTurns)
	}
}

func TestScheduleNegativeAndInvalidBudget400(t *testing.T) {
	svc := newTestService(t, Config{})
	ex := &mockExecutor{}
	svc.SetExecutor(ex)
	ts := httptest.NewServer(NewHTTPHandler(svc))
	defer ts.Close()
	base := ts.URL + "/api/schedules"

	createOK := `{"name":"n","cron":"0 9 * * *","target":{"kind":"bot_dispatch","subjectKey":"s1"},"policy":%s}`
	for _, badPol := range []string{
		`{"maxTurns":-1}`,
		`{"timeoutSec":-5}`,
		`{"maxTokens":-100}`,
		`{"budget":{"schemaVersion":1,"source":"schedule_policy","maxTurns":{"mode":"unlimited","value":10}}}`,
		`{"budget":{"schemaVersion":1,"source":"schedule_policy","maxTurns":{"mode":"inherit","value":10}}}`,
		`{"budget":{"schemaVersion":1,"source":"schedule_policy","maxTurns":{"mode":"bounded","value":0}}}`,
		`{"budget":{"schemaVersion":1,"source":"schedule_policy","maxTokens":{"mode":"bounded","value":10}}}`,
		`{"budget":{"schemaVersion":2,"source":"schedule_policy"}}`,
	} {
		st, _, raw := doReq(t, "POST", base, strings.ReplaceAll(createOK, "%s", badPol))
		if st != http.StatusBadRequest {
			t.Fatalf("POST bad policy %s: status=%d body=%s", badPol, st, raw)
		}
		if !strings.Contains(raw, "maxTurns") && !strings.Contains(raw, "timeoutSec") && !strings.Contains(raw, "maxTokens") && !strings.Contains(raw, "schemaVersion") && !strings.Contains(raw, "wallTimeoutSec") {
			t.Fatalf("400 error body must name field: %s", raw)
		}
	}

	// 具体字段名逐一断言。
	for field, pol := range map[string]string{
		"maxTurns":   `{"maxTurns":-1}`,
		"timeoutSec": `{"timeoutSec":-2}`,
		"maxTokens":  `{"maxTokens":-3}`,
	} {
		st, _, raw := doReq(t, "POST", base, strings.ReplaceAll(createOK, "%s", pol))
		if st != 400 || !strings.Contains(raw, field) {
			t.Fatalf("expected 400 naming %s, got st=%d body=%s", field, st, raw)
		}
	}

	task, err := svc.Create(context.Background(), TaskInput{
		Name:   "ok-task",
		Cron:   "0 9 * * *",
		Target: Target{Kind: TargetBotDispatch, SubjectKey: "s1"},
		Policy: Policy{MaxTurns: 30, TimeoutSec: 120},
	})
	if err != nil {
		t.Fatalf("Create ok: %v", err)
	}
	// Update 负数 → 400 且带字段名。
	for field, pol := range map[string]string{
		"maxTurns":   `{"maxTurns":-9}`,
		"timeoutSec": `{"timeoutSec":-1}`,
		"maxTokens":  `{"maxTokens":-1}`,
	} {
		st, _, raw := doReq(t, "PATCH", base+"/"+task.ID, `{"policy":`+pol+`}`)
		if st != 400 || !strings.Contains(raw, field) {
			t.Fatalf("PATCH expected 400 naming %s, got st=%d body=%s", field, st, raw)
		}
	}

	// RunNow override 负数 / 非法 budget → 400 且不产生 run 行、不触发 executor。
	for _, body := range []string{
		`{"policy":{"maxTurns":-4}}`,
		`{"policy":{"timeoutSec":-4}}`,
		`{"policy":{"maxTokens":-4}}`,
		`{"policy":{"budget":{"schemaVersion":1,"source":"x","maxTokens":{"mode":"unlimited","value":500}}}}`,
	} {
		st, _, raw := doReq(t, "POST", base+"/"+task.ID+"/run", body)
		if st != 400 {
			t.Fatalf("RunNow override bad %s: expected 400 got %d (%s)", body, st, raw)
		}
	}
	runs, err := svc.ListRuns(context.Background(), task.ID, 10)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 0 {
		t.Fatalf("failed RunNow validation must not create task_runs rows, got %d", len(runs))
	}
	if ex.callCount() != 0 {
		t.Fatalf("failed RunNow validation must not invoke executor, got %d calls", ex.callCount())
	}
	// PATCH 失败后原 policy 未被破坏。
	cur, err := svc.Get(context.Background(), task.ID)
	if err != nil || cur.Policy.MaxTurns != 30 || cur.Policy.TimeoutSec != 120 {
		t.Fatalf("policy mutated after rejected PATCH: %+v err=%v", cur.Policy, err)
	}
}

func TestRunNowOverrideMergesAllFieldsAndPersistsBudgetJSON(t *testing.T) {
	t.Setenv("BUDGET_CONTRACT_V1", "true")
	gotTaskCh := make(chan Task, 4)
	ex := &mockExecutor{fn: func(ctx context.Context, task Task, run TaskRun) (RunOutcome, error) {
		gotTaskCh <- task
		return RunOutcome{Accepted: true, ExternalRunID: "sbrun_m1", Summary: "done"}, nil
	}}
	svc := newTestService(t, Config{Executor: ex})
	task, err := svc.Create(context.Background(), TaskInput{
		Name:   "merge-task",
		Cron:   "0 9 * * *",
		Target: Target{Kind: TargetBotDispatch, SubjectKey: "s1"},
		Policy: Policy{MaxTurns: 50, MaxTokens: 20000, TimeoutSec: 120},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// 1) 平铺 override 仅给 maxTurns=7、maxTokens=4096：修复原来只叠 TimeoutSec 的 bug，且未给的 timeoutSec 继承 policy 120。
	ov1 := TaskInput{Policy: Policy{MaxTurns: 7, MaxTokens: 4096}}
	runID1, err := svc.RunNow(context.Background(), task.ID, ov1)
	if err != nil {
		t.Fatalf("RunNow 1: %v", err)
	}
	t1 := <-gotTaskCh
	if t1.Policy.MaxTurns != 7 || t1.Policy.MaxTokens != 4096 || t1.Policy.TimeoutSec != 120 {
		t.Fatalf("merged flat override wrong: %+v", t1.Policy)
	}
	r1, err := svc.GetRun(context.Background(), runID1)
	if err != nil || r1.BudgetJSON == "" {
		t.Fatalf("run BudgetJSON missing: %+v err=%v", r1, err)
	}
	b1, err := budget.Parse([]byte(r1.BudgetJSON))
	if err != nil {
		t.Fatalf("parse run budget_json: %v", err)
	}
	if b1.Effective == nil || b1.Effective.MaxTurns == nil || *b1.Effective.MaxTurns != 7 || b1.Effective.WallTimeoutSec == nil || *b1.Effective.WallTimeoutSec != 120 {
		t.Fatalf("frozen Effective mismatch: %+v", b1.Effective)
	}

	// 2) 显式 override Budget（部分字段 bounded，部分 inherit）：maxTurns 取 override 9，wallTimeoutSec 继承 policy 120。
	ovBudget := budget.New(budget.SourceScheduleOverride)
	ovBudget.MaxTurns = budget.Bounded(9)
	runID2, err := svc.RunNow(context.Background(), task.ID, TaskInput{Policy: Policy{Budget: ovBudget}})
	if err != nil {
		t.Fatalf("RunNow 2: %v", err)
	}
	t2 := <-gotTaskCh
	if t2.Policy.MaxTurns != 9 || t2.Policy.TimeoutSec != 120 || t2.Policy.MaxTokens != 20000 {
		t.Fatalf("partial override Budget merge wrong: %+v", t2.Policy)
	}
	// MergePriority 的 primary Source 按 wallTimeoutSec -> maxTurns -> maxTokens 顺序取首个非 inherit 层；
	// 本例 override 只给 maxTurns，wallTimeoutSec 继承自 policy，故 Source 来自 policy 层，而非 override。
	if t2.Policy.Budget.Source == "" {
		t.Fatalf("merged budget Source must be non-empty")
	}
	// 若 override 同时给出 wallTimeoutSec（或 policy 墙钟为 inherit），则 primary Source 为 schedule_override。
	ovBudgetFull := budget.New(budget.SourceScheduleOverride)
	ovBudgetFull.WallTimeoutSec = budget.Bounded(300)
	ovBudgetFull.MaxTurns = budget.Bounded(9)
	if _, err := svc.RunNow(context.Background(), task.ID, TaskInput{Policy: Policy{Budget: ovBudgetFull}}); err != nil {
		t.Fatalf("RunNow 3: %v", err)
	}
	t3 := <-gotTaskCh
	if t3.Policy.Budget.Source != budget.SourceScheduleOverride || t3.Policy.TimeoutSec != 300 || t3.Policy.MaxTurns != 9 {
		t.Fatalf("full override primary Source/projection wrong: src=%q timeout=%d maxTurns=%d", t3.Policy.Budget.Source, t3.Policy.TimeoutSec, t3.Policy.MaxTurns)
	}
	r2, err := svc.GetRun(context.Background(), runID2)
	if err != nil || r2.BudgetJSON == "" {
		t.Fatalf("run2 BudgetJSON missing: %v", err)
	}
}

func TestExecuteRunCancelReasonAndSourcePersistence(t *testing.T) {
	t.Run("timeout writes turn_timeout and keeps timeout in error", func(t *testing.T) {
		ex := &mockExecutor{fn: func(ctx context.Context, task Task, run TaskRun) (RunOutcome, error) {
			<-ctx.Done()
			return RunOutcome{Accepted: false}, ctx.Err()
		}}
		svc := newTestService(t, Config{Executor: ex})
		task, err := svc.Create(context.Background(), TaskInput{
			Name:   "to",
			Cron:   "0 9 * * *",
			Target: Target{Kind: TargetBotDispatch, SubjectKey: "s1"},
			Policy: Policy{TimeoutSec: 1},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		runID, err := svc.RunNow(context.Background(), task.ID)
		if err != nil {
			t.Fatalf("RunNow: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		var r *TaskRun
		for time.Now().Before(deadline) {
			r, err = svc.GetRun(context.Background(), runID)
			if err == nil && r.Status != RunStatusRunning {
				break
			}
			time.Sleep(30 * time.Millisecond)
		}
		if r.Status != RunStatusFailed || !strings.Contains(strings.ToLower(r.Error), "timeout") {
			t.Fatalf("timeout run status/error wrong: status=%s error=%q", r.Status, r.Error)
		}
		if r.CancelReason != "turn_timeout" || r.CancelSource != "schedule" {
			t.Fatalf("timeout cancel fields = %q/%q", r.CancelReason, r.CancelSource)
		}
	})

	t.Run("plain business failure keeps cancel_reason empty", func(t *testing.T) {
		ex := &mockExecutor{fn: func(ctx context.Context, task Task, run TaskRun) (RunOutcome, error) {
			return RunOutcome{Accepted: true, ErrorText: "503 upstream bad gateway"}, errors.New("business validation failed")
		}}
		svc := newTestService(t, Config{Executor: ex})
		task, err := svc.Create(context.Background(), TaskInput{
			Name:   "biz-fail",
			Cron:   "0 9 * * *",
			Target: Target{Kind: TargetBotDispatch, SubjectKey: "s1"},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		runID, err := svc.RunNow(context.Background(), task.ID)
		if err != nil {
			t.Fatalf("RunNow: %v", err)
		}
		time.Sleep(150 * time.Millisecond)
		r, err := svc.GetRun(context.Background(), runID)
		if err != nil || r.Status != RunStatusFailed {
			t.Fatalf("expected failed run, got %+v err=%v", r, err)
		}
		if r.CancelReason != "" || r.CancelSource != "" {
			t.Fatalf("plain business failure must have empty cancel_reason/source, got %q/%q", r.CancelReason, r.CancelSource)
		}
	})

	t.Run("typed reason error persisted", func(t *testing.T) {
		ex := &mockExecutor{fn: func(ctx context.Context, task Task, run TaskRun) (RunOutcome, error) {
			return RunOutcome{}, termreason.NewReasonError(termreason.MaxTurns, "engine", "max_turns: 40 turns", nil)
		}}
		svc := newTestService(t, Config{Executor: ex})
		task, err := svc.Create(context.Background(), TaskInput{
			Name:   "typed-fail",
			Cron:   "0 9 * * *",
			Target: Target{Kind: TargetBotDispatch, SubjectKey: "s1"},
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		runID, err := svc.RunNow(context.Background(), task.ID)
		if err != nil {
			t.Fatalf("RunNow: %v", err)
		}
		time.Sleep(150 * time.Millisecond)
		r, err := svc.GetRun(context.Background(), runID)
		if err != nil || r.CancelReason != "max_turns" || r.CancelSource != "engine" {
			t.Fatalf("typed reason persistence mismatch: %+v err=%v", r, err)
		}
	})
}

func TestRunCancelFieldsCauseMapping(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(&termreason.Cause{Code: termreason.ShutdownDrain, Source: "drain_handler"})
	cr, cs := runCancelFields(ctx, false, ctx.Err())
	if cr != "shutdown_drain" || cs != "drain_handler" {
		t.Fatalf("drain cause mapping = %q/%q", cr, cs)
	}

	bare, cancelBare := context.WithCancel(context.Background())
	cancelBare()
	cr, cs = runCancelFields(bare, false, bare.Err())
	if cr != string(termreason.ParentCancel) || cs != termreason.DefaultSource(termreason.ParentCancel) {
		t.Fatalf("bare cancel mapping = %q/%q", cr, cs)
	}
}

func TestTaskRunsMigrationFromV1AndIdempotent(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy-v1.db")

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE scheduled_tasks (
		id TEXT PRIMARY KEY, external_id TEXT UNIQUE, name TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1,
		status TEXT NOT NULL DEFAULT 'active', cron TEXT NOT NULL DEFAULT '', timezone TEXT NOT NULL DEFAULT 'Asia/Shanghai',
		once INTEGER NOT NULL DEFAULT 0, run_at TEXT, next_run_at TEXT, last_run_key TEXT NOT NULL DEFAULT '',
		last_run_id TEXT NOT NULL DEFAULT '', last_run_at TEXT, last_status TEXT NOT NULL DEFAULT '', last_error TEXT NOT NULL DEFAULT '',
		target_json TEXT NOT NULL DEFAULT '{}', policy_json TEXT NOT NULL DEFAULT '{}', lease_owner TEXT, lease_until TEXT,
		overlap_policy TEXT NOT NULL DEFAULT 'skip', catch_up INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
	);
	CREATE TABLE task_runs (
		id TEXT PRIMARY KEY, task_id TEXT NOT NULL, run_key TEXT NOT NULL DEFAULT '', scheduled_for TEXT, started_at TEXT,
		finished_at TEXT, status TEXT NOT NULL, external_run_id TEXT NOT NULL DEFAULT '', subject_key TEXT NOT NULL DEFAULT '',
		session_id TEXT NOT NULL DEFAULT '', verdict TEXT NOT NULL DEFAULT '', summary TEXT NOT NULL DEFAULT '',
		report_markdown TEXT NOT NULL DEFAULT '', input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT ''
	);
	INSERT INTO task_runs (id, task_id, status, error) VALUES ('trun_legacy', 'tsk_legacy', 'failed', 'old failure');
	PRAGMA user_version = 1;`)
	if err != nil {
		db.Close()
		t.Fatalf("seed v1 DB: %v", err)
	}
	db.Close()

	svc1, err := NewService(Config{DBPath: dbPath, TickInterval: time.Hour})
	if err != nil {
		t.Fatalf("NewService migrate: %v", err)
	}
	var ver int
	if err := svc1.db.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != 1 {
		t.Fatalf("user_version must stay 1, got %d err=%v", ver, err)
	}
	r, err := getRunQ(context.Background(), svc1.db, "trun_legacy")
	if err != nil || r.Error != "old failure" || r.CancelReason != "" || r.CancelSource != "" || r.BudgetJSON != "" {
		t.Fatalf("legacy row scan after migration wrong: %+v err=%v", r, err)
	}
	// 旧 16 列显式 INSERT（不带新列）依旧可写（DEFAULT '' 兜底）。
	if _, err := svc1.db.Exec(`INSERT INTO task_runs (id, task_id, status) VALUES ('trun_old16', 'tsk_legacy', 'completed')`); err != nil {
		t.Fatalf("baseline 16-col insert: %v", err)
	}
	svc1.Close()

	// 重开幂等，不重复 ALTER 报错。
	svc2, err := NewService(Config{DBPath: dbPath, TickInterval: time.Hour})
	if err != nil {
		t.Fatalf("reopen NewService: %v", err)
	}
	defer svc2.Close()
	rows, err := svc2.db.Query(`PRAGMA table_info(task_runs)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var cid, nn, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &nn, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		seen[name] = true
	}
	for _, c := range []string{"cancel_reason", "cancel_source", "budget_json"} {
		if !seen[c] {
			t.Fatalf("missing migrated column %s", c)
		}
	}

	// 新库 JSON 输出无 snake_case，含 budgetJson 可序列化且为合法 JSON。
	t.Setenv("BUDGET_CONTRACT_V1", "false")
	svc3 := newTestService(t, Config{})
	tk, err := svc3.Create(context.Background(), TaskInput{
		Name:   "json-check",
		Cron:   "0 10 * * *",
		Target: Target{Kind: TargetBotDispatch},
		Policy: Policy{Budget: &budget.Contract{
			SchemaVersion: 1, Source: "schedule_policy",
			WallTimeoutSec: budget.Bounded(60), MaxTurns: budget.Inherit(), MaxTokens: budget.Inherit(),
		}},
	})
	if err != nil || tk.Policy.Budget == nil {
		t.Fatalf("explicit budget Create failed: %v", err)
	}
	rawPol, _ := json.Marshal(tk.Policy)
	if strings.Contains(string(rawPol), `"max_turns"`) || strings.Contains(string(rawPol), `"wall_timeout_sec"`) {
		t.Fatalf("policy JSON must stay camelCase: %s", rawPol)
	}
}
