package schedule

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type mockExecutor struct {
	mu    sync.Mutex
	fn    func(ctx context.Context, task Task, run TaskRun) (RunOutcome, error)
	calls int32
}

func (m *mockExecutor) Execute(ctx context.Context, task Task, run TaskRun) (RunOutcome, error) {
	atomic.AddInt32(&m.calls, 1)
	m.mu.Lock()
	fn := m.fn
	m.mu.Unlock()
	if fn == nil {
		return RunOutcome{Accepted: true, ExternalRunID: "sbrun_default", Summary: "ok"}, nil
	}
	return fn(ctx, task, run)
}

func (m *mockExecutor) callCount() int { return int(atomic.LoadInt32(&m.calls)) }

func newTestService(t *testing.T, cfg Config) *Service {
	t.Helper()
	if cfg.DBPath == "" {
		cfg.DBPath = filepath.Join(t.TempDir(), "schedule.db")
	}
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = 50 * time.Millisecond
	}
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = 2 * time.Second
	}
	svc, err := NewService(cfg)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	t.Cleanup(svc.Close)
	return svc
}

func forceDue(t *testing.T, svc *Service, taskID string) {
	t.Helper()
	past := formatDBTime(time.Now().UTC().Add(-time.Minute))
	if _, err := svc.db.Exec(`UPDATE scheduled_tasks SET next_run_at=?, lease_until=NULL WHERE id=?`, past, taskID); err != nil {
		t.Fatalf("forceDue: %v", err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("timeout waiting for: %s", msg)
	}
}

func TestSchemaUserVersion(t *testing.T) {
	svc := newTestService(t, Config{})
	var v int
	if err := svc.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != 1 {
		t.Fatalf("user_version = %d, want 1", v)
	}
	// Explicit :memory: DBPath also works.
	msvc, err := NewService(Config{DBPath: ":memory:"})
	if err != nil {
		t.Fatalf(":memory: NewService failed: %v", err)
	}
	defer msvc.Close()
	if _, err := msvc.Create(context.Background(), TaskInput{Cron: "0 1 * * *"}); err != nil {
		t.Fatalf(":memory: create failed: %v", err)
	}
}

func TestAcceptanceDiscipline(t *testing.T) {
	var step int32
	ex := &mockExecutor{}
	ex.fn = func(ctx context.Context, task Task, run TaskRun) (RunOutcome, error) {
		n := atomic.AddInt32(&step, 1)
		if n == 1 {
			return RunOutcome{Accepted: false, ErrorText: "rejected: invalid subject"}, errors.New("dispatch rejected by runtime")
		}
		return RunOutcome{
			Accepted:       true,
			ExternalRunID:  "sbrun_ok_2",
			SubjectKey:     "subj_fixed",
			SessionID:      "sess_abc",
			Verdict:        "ready",
			Summary:        "summary ok",
			ReportMarkdown: "# Report\nfull body",
			InputTokens:    120,
			OutputTokens:   340,
		}, nil
	}
	svc := newTestService(t, Config{Executor: ex})

	task, err := svc.Create(context.Background(), TaskInput{
		Name:     "日报",
		Cron:     "0 6 * * *",
		Timezone: "Asia/Shanghai",
		Target:   Target{Kind: TargetBotDispatch, SubjectKey: "subj_x", Prompt: "generate report"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.LastRunKey != "" {
		t.Fatalf("initial LastRunKey should be empty, got %q", task.LastRunKey)
	}

	// 1st trigger: rejected at dispatch (Accepted=false, err!=nil) -> do NOT advance lastRunKey.
	forceDue(t, svc, task.ID)
	if err := svc.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool {
		runs, _ := svc.ListRuns(context.Background(), task.ID, 10)
		return len(runs) == 1 && runs[0].Status != RunStatusRunning
	}, "first run terminal")

	runs, _ := svc.ListRuns(context.Background(), task.ID, 10)
	if runs[0].Status != RunStatusFailed {
		t.Fatalf("run1 status = %q, want failed", runs[0].Status)
	}
	if !strings.Contains(runs[0].Error, "dispatch rejected") {
		t.Fatalf("run1 error = %q, want dispatch rejected", runs[0].Error)
	}
	t1, _ := svc.Get(context.Background(), task.ID)
	if t1.LastRunKey != "" {
		t.Fatalf("rejected run must NOT advance lastRunKey, got %q", t1.LastRunKey)
	}
	if t1.LastRunAt != "" {
		t.Fatalf("rejected run must NOT advance lastRunAt, got %q", t1.LastRunAt)
	}
	if !strings.Contains(t1.LastError, "dispatch rejected") {
		t.Fatalf("lastError must record rejection, got %q", t1.LastError)
	}
	if t1.NextRunAt == "" {
		t.Fatal("next_run_at should be pushed to next cron occurrence")
	} else if nt, err := time.Parse(time.RFC3339, t1.NextRunAt); err != nil || nt.Before(time.Now().Add(-time.Minute)) {
		t.Fatalf("next_run_at should be a future time, got %q", t1.NextRunAt)
	}

	// 2nd trigger: accepted -> advance lastRunKey, clear lastError, run completed.
	forceDue(t, svc, task.ID)
	if err := svc.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool {
		runs, _ := svc.ListRuns(context.Background(), task.ID, 10)
		return len(runs) == 2 && runs[0].Status != RunStatusRunning && runs[1].Status != RunStatusRunning
	}, "second run terminal")

	runs, _ = svc.ListRuns(context.Background(), task.ID, 10)
	t2, _ := svc.Get(context.Background(), task.ID)
	if t2.LastRunKey == "" {
		t.Fatal("accepted run must advance lastRunKey")
	}
	if matched, _ := regexp.MatchString(`^\d{4}-\d{2}-\d{2}`, t2.LastRunKey); !matched {
		t.Fatalf("lastRunKey should start with date YYYY-MM-DD, got %q", t2.LastRunKey)
	}
	if t2.LastRunAt == "" || t2.LastStatus != RunStatusCompleted || t2.LastError != "" {
		t.Fatalf("unexpected task after success: lastRunAt=%q lastStatus=%q lastError=%q", t2.LastRunAt, t2.LastStatus, t2.LastError)
	}
	var foundOK *TaskRun
	for i := range runs {
		if runs[i].ExternalRunID == "sbrun_ok_2" {
			foundOK = &runs[i]
		}
	}
	if foundOK == nil {
		t.Fatal("expected run with ExternalRunID sbrun_ok_2")
	}
	if foundOK.ReportMarkdown != "# Report\nfull body" || foundOK.InputTokens != 120 || foundOK.OutputTokens != 340 || foundOK.SessionID != "sess_abc" {
		t.Fatalf("run outcome fields not persisted: %+v", *foundOK)
	}
}

func TestOverlapSkipAndConcurrencyGuard(t *testing.T) {
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	var inFlight int32
	var maxInFlight int32
	ex := &mockExecutor{}
	ex.fn = func(ctx context.Context, task Task, run TaskRun) (RunOutcome, error) {
		cur := atomic.AddInt32(&inFlight, 1)
		for {
			prev := atomic.LoadInt32(&maxInFlight)
			if cur <= prev || atomic.CompareAndSwapInt32(&maxInFlight, prev, cur) {
				break
			}
		}
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		atomic.AddInt32(&inFlight, -1)
		return RunOutcome{Accepted: true, ExternalRunID: "sbrun_ov"}, nil
	}
	svc := newTestService(t, Config{Executor: ex, TickInterval: 5 * time.Second}) // disable auto tick; drive manually
	task, err := svc.Create(context.Background(), TaskInput{
		Name: "long task", Cron: "* * * * *",
		Target: Target{Kind: TargetBotDispatch, Prompt: "slow"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Launch first execution via RunNow.
	runID1, err := svc.RunNow(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first run did not start")
	}

	// While running, due tick must write a skipped run and not start a second executor call.
	forceDue(t, svc, task.ID)
	if err := svc.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Manual RunNow while running must also be skipped.
	runID2, err := svc.RunNow(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if runID2 == runID1 || !strings.HasPrefix(runID2, "trun_") {
		t.Fatalf("expected a distinct task_run id for skipped run, got %q vs %q", runID2, runID1)
	}
	r2, err := svc.GetRun(context.Background(), runID2)
	if err != nil || r2.Status != RunStatusSkipped {
		t.Fatalf("manual overlap run expected skipped, got %+v err=%v", r2, err)
	}
	if ex.callCount() != 1 {
		t.Fatalf("overlap caused concurrent Execute calls: count=%d, want 1", ex.callCount())
	}

	runs, _ := svc.ListRuns(context.Background(), task.ID, 20)
	skippedCount := 0
	for _, r := range runs {
		if r.Status == RunStatusSkipped {
			skippedCount++
		}
	}
	if skippedCount < 2 {
		t.Fatalf("expected at least 2 skipped task_runs records, got %d", skippedCount)
	}
	curTask, _ := svc.Get(context.Background(), task.ID)
	if strings.Contains(curTask.LastError, "skipped") {
		t.Fatalf("overlap skip must not pollute lastError, got %q", curTask.LastError)
	}

	close(release)
	waitFor(t, 3*time.Second, func() bool {
		r, _ := svc.GetRun(context.Background(), runID1)
		return r != nil && r.Status == RunStatusCompleted
	}, "first run completed")

	// After completion, next trigger executes normally.
	if _, err := svc.RunNow(context.Background(), task.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("second sequential run did not start")
	}
	if maxInFlight != 1 {
		t.Fatalf("max concurrent executions = %d, want 1", maxInFlight)
	}
}

func TestOnceAndRunAtAutoArchive(t *testing.T) {
	ex := &mockExecutor{}
	svc := newTestService(t, Config{Executor: ex})

	onceTask, err := svc.Create(context.Background(), TaskInput{
		Name: "once cron", Cron: "*/5 * * * *", Once: true,
		Target: Target{Kind: TargetBotDispatch, Prompt: "hi"},
	})
	if err != nil {
		t.Fatal(err)
	}
	future := time.Now().UTC().Add(2 * time.Hour).Format(time.RFC3339)
	runAtTask, err := svc.Create(context.Background(), TaskInput{
		Name: "at once", RunAt: future,
		Target: Target{Kind: TargetBotDispatch, Prompt: "hi"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !runAtTask.Once || runAtTask.RunAt == nil {
		t.Fatalf("runAt must imply once, got once=%v runAt=%v", runAtTask.Once, runAtTask.RunAt)
	}
	if *runAtTask.RunAt != future {
		t.Fatalf("runAt roundtrip got %v want %s", *runAtTask.RunAt, future)
	}

	forceDue(t, svc, onceTask.ID)
	forceDue(t, svc, runAtTask.ID)
	if err := svc.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}

	waitFor(t, 3*time.Second, func() bool {
		t1, _ := svc.Get(context.Background(), onceTask.ID)
		t2, _ := svc.Get(context.Background(), runAtTask.ID)
		return t1 != nil && t2 != nil && t1.Status == StatusArchived && t2.Status == StatusArchived
	}, "both once tasks archived")

	for _, id := range []string{onceTask.ID, runAtTask.ID} {
		tk, _ := svc.Get(context.Background(), id)
		if tk.Enabled || tk.Status != StatusArchived {
			t.Fatalf("once task %s expected enabled=false archived, got enabled=%v status=%s", id, tk.Enabled, tk.Status)
		}
		runs, _ := svc.ListRuns(context.Background(), id, 10)
		if len(runs) != 1 {
			t.Fatalf("once task %s expected exactly 1 run, got %d", id, len(runs))
		}
	}
	active, err := svc.List(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range active {
		if tk.ID == onceTask.ID || tk.ID == runAtTask.ID {
			t.Fatal("archived once task appeared in default list")
		}
	}
	all, _ := svc.List(context.Background(), true)
	if len(all) != 2 {
		t.Fatalf("includeArchived list expected 2 tasks, got %d", len(all))
	}

	// Further ticks must not fire archived tasks again.
	_ = svc.Tick(context.Background())
	time.Sleep(80 * time.Millisecond)
	if ex.callCount() != 2 {
		t.Fatalf("expected exactly 2 executions, got %d", ex.callCount())
	}
}

func TestStartBackgroundTickLoop(t *testing.T) {
	var called int32
	ex := &mockExecutor{}
	ex.fn = func(ctx context.Context, task Task, run TaskRun) (RunOutcome, error) {
		atomic.AddInt32(&called, 1)
		return RunOutcome{Accepted: true, ExternalRunID: "sbrun_loop"}, nil
	}
	svc := newTestService(t, Config{Executor: ex, TickInterval: 50 * time.Millisecond})
	task, err := svc.Create(context.Background(), TaskInput{
		Name: "loop", Cron: "*/10 * * * *", Enabled: true,
		Target: Target{Kind: TargetBotDispatch, Prompt: "tick me"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Make it overdue so Start's loop picks it up promptly.
	forceDue(t, svc, task.ID)

	ctx, cancel := context.WithCancel(context.Background())
	svc.Start(ctx) // non-blocking

	waitFor(t, 3*time.Second, func() bool { return atomic.LoadInt32(&called) >= 1 }, "background loop to trigger overdue task")
	cancel()

	// Wait until run is terminal.
	waitFor(t, 3*time.Second, func() bool {
		runs, _ := svc.ListRuns(context.Background(), task.ID, 10)
		return len(runs) >= 1 && runs[0].Status != RunStatusRunning
	}, "loop run finished")

	// After ctx cancel, loop should stop picking up new forced due times.
	time.Sleep(120 * time.Millisecond)
	before := atomic.LoadInt32(&called)
	forceDue(t, svc, task.ID)
	time.Sleep(200 * time.Millisecond)
	if atomic.LoadInt32(&called) != before {
		t.Fatalf("loop kept running after ctx cancel: before=%d after=%d", before, called)
	}
}

func TestExecutionTimeoutMarksFailed(t *testing.T) {
	ex := &mockExecutor{}
	ex.fn = func(ctx context.Context, task Task, run TaskRun) (RunOutcome, error) {
		<-ctx.Done()
		return RunOutcome{Accepted: false}, ctx.Err()
	}
	svc := newTestService(t, Config{Executor: ex})
	task, err := svc.Create(context.Background(), TaskInput{
		Name: "timeout task", Cron: "0 3 * * *",
		Target: Target{Kind: TargetBotDispatch, Prompt: "hang"},
		Policy: Policy{TimeoutSec: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	runID, err := svc.RunNow(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		r, _ := svc.GetRun(context.Background(), runID)
		return r != nil && r.Status != RunStatusRunning
	}, "timeout run to reach terminal")
	r, _ := svc.GetRun(context.Background(), runID)
	if r.Status != RunStatusFailed {
		t.Fatalf("timed out run status = %q, want failed", r.Status)
	}
	if !strings.Contains(strings.ToLower(r.Error), "timeout") {
		t.Fatalf("timed out run error must contain 'timeout', got %q", r.Error)
	}
	tk, _ := svc.Get(context.Background(), task.ID)
	if tk.LastRunKey != "" {
		t.Fatalf("unaccepted timeout must not advance lastRunKey, got %q", tk.LastRunKey)
	}
}

func TestCommandWhitelistAndBuiltinSync(t *testing.T) {
	svcEmpty := newTestService(t, Config{CommandWhitelist: nil})
	ct, err := svcEmpty.Create(context.Background(), TaskInput{
		Name: "cmd", Cron: "0 1 * * *",
		Target: Target{Kind: TargetCommand, Command: "echo hi"},
	})
	if err != nil {
		t.Fatal(err)
	}
	rid, err := svcEmpty.RunNow(context.Background(), ct.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool {
		r, _ := svcEmpty.GetRun(context.Background(), rid)
		return r != nil && r.Status != RunStatusRunning
	}, "command run finish")
	r, _ := svcEmpty.GetRun(context.Background(), rid)
	if r.Status != RunStatusFailed || !strings.Contains(r.Error, "Whitelist") && !strings.Contains(r.Error, "whitelist") {
		t.Fatalf("empty whitelist should reject command clearly, got status=%q err=%q", r.Status, r.Error)
	}
	ctAfter, _ := svcEmpty.Get(context.Background(), ct.ID)
	if ctAfter.LastRunKey != "" {
		t.Fatal("rejected command must not advance lastRunKey")
	}

	// Whitelisted echo works; non-whitelisted executable is rejected; no shell injection.
	svc := newTestService(t, Config{CommandWhitelist: []string{"/bin/echo"}})
	marker := filepath.Join(t.TempDir(), "pwned")
	okTask, _ := svc.Create(context.Background(), TaskInput{
		Name: "echo", Cron: "0 1 * * *",
		Target: Target{Kind: TargetCommand, Command: fmt.Sprintf("/bin/echo hello safe; touch %s", marker)},
	})
	ridOK, err := svc.RunNow(context.Background(), okTask.ID)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool {
		r, _ := svc.GetRun(context.Background(), ridOK)
		return r != nil && r.Status != RunStatusRunning
	}, "echo command finish")
	rOK, _ := svc.GetRun(context.Background(), ridOK)
	if rOK.Status != RunStatusCompleted || !strings.Contains(rOK.ReportMarkdown, "hello safe") {
		t.Fatalf("echo expected completed with output, got %+v", rOK)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("shell injection happened: marker file exists err=%v", err)
	}

	shTask, _ := svc.Create(context.Background(), TaskInput{
		Name: "sh", Cron: "0 1 * * *",
		Target: Target{Kind: TargetCommand, Command: "/bin/sh -c 'echo bad'"},
	})
	ridSh, _ := svc.RunNow(context.Background(), shTask.ID)
	waitFor(t, 2*time.Second, func() bool {
		r, _ := svc.GetRun(context.Background(), ridSh)
		return r != nil && r.Status != RunStatusRunning
	}, "sh rejected")
	rSh, _ := svc.GetRun(context.Background(), ridSh)
	if rSh.Status != RunStatusFailed {
		t.Fatalf("non-whitelisted /bin/sh must fail, got %+v", rSh)
	}

	// Builtin sync runner integration (source passed through).
	var gotSource string
	svcSync := newTestService(t, Config{
		BuiltinSyncRunner: func(ctx context.Context, source string) (string, error) {
			gotSource = source
			return "新增 3 · 更新 1", nil
		},
	})
	st, err := svcSync.Create(context.Background(), TaskInput{
		Name: "weread sync", Cron: "30 6 * * *",
		Target: Target{Kind: TargetBuiltinSync, SyncSource: "weread"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if st.Policy.TimeoutSec != 600 {
		t.Fatalf("builtin_sync default timeoutSec should be 600, got %d", st.Policy.TimeoutSec)
	}
	ridS, _ := svcSync.RunNow(context.Background(), st.ID)
	waitFor(t, 2*time.Second, func() bool {
		r, _ := svcSync.GetRun(context.Background(), ridS)
		return r != nil && r.Status != RunStatusRunning
	}, "builtin sync finish")
	rS, _ := svcSync.GetRun(context.Background(), ridS)
	if rS.Status != RunStatusCompleted || gotSource != "weread" || rS.Summary != "新增 3 · 更新 1" {
		t.Fatalf("builtin sync result mismatch: gotSource=%q run=%+v", gotSource, rS)
	}
}

func TestPresetsAndImportIdempotency(t *testing.T) {
	svc := newTestService(t, Config{})

	d1, err := svc.Create(context.Background(), TaskInput{Preset: "daily"})
	if err != nil || d1.Cron != "0 9 * * *" || d1.Timezone != "Asia/Shanghai" {
		t.Fatalf("daily default preset: cron=%q tz=%q err=%v", d1.Cron, d1.Timezone, err)
	}
	d2, err := svc.Create(context.Background(), TaskInput{Preset: "daily", Time: "06:30", Timezone: "Asia/Shanghai"})
	if err != nil || d2.Cron != "30 6 * * *" {
		t.Fatalf("daily 06:30 preset: cron=%q err=%v", d2.Cron, err)
	}
	w1, err := svc.Create(context.Background(), TaskInput{Preset: "weekly", Time: "07:15"})
	if err != nil || w1.Cron != "15 7 * * 1" {
		t.Fatalf("weekly default dow=1: cron=%q err=%v", w1.Cron, err)
	}
	w2, err := svc.Create(context.Background(), TaskInput{Preset: "weekly", Time: "07:15", DayOfWeek: 5})
	if err != nil || w2.Cron != "15 7 * * 5" {
		t.Fatalf("weekly dow=5: cron=%q err=%v", w2.Cron, err)
	}
	e1, err := svc.Create(context.Background(), TaskInput{Preset: "everyMinutes", EveryMinutes: 15})
	if err != nil || e1.Cron != "*/15 * * * *" {
		t.Fatalf("everyMinutes=15: cron=%q err=%v", e1.Cron, err)
	}

	// Invalid inputs -> ValidationError (HTTP 400).
	for _, in := range []TaskInput{
		{Cron: "61 * * * *"},
		{Preset: "everyMinutes", EveryMinutes: 90},
		{Preset: "everyMinutes", EveryMinutes: 0},
		{Preset: "daily", Time: "25:00"},
		{Timezone: "Not/AZone", Cron: "0 1 * * *"},
		{Target: Target{Kind: "bogus"}, Cron: "0 1 * * *"},
	} {
		if _, err := svc.Create(context.Background(), in); err == nil {
			t.Fatalf("expected validation error for %+v", in)
		} else {
			var ve *ValidationError
			if !errors.As(err, &ve) {
				t.Fatalf("expected *ValidationError, got %T: %v", err, err)
			}
		}
	}

	// ImportTasks idempotency by ExternalID.
	inputs := []TaskInput{
		{ExternalID: "ext-1", Name: "orig name", Cron: "0 8 * * *", LastRunKey: "2026-12-24"},
		{ExternalID: "ext-2", Name: "second", Preset: "daily"},
	}
	imp, skp, err := svc.ImportTasks(context.Background(), inputs, false)
	if err != nil || imp != 2 || skp != 0 {
		t.Fatalf("first import: imp=%d skp=%d err=%v", imp, skp, err)
	}
	// Overwrite attempt on ext-1 must be skipped and not overwrite name/lastRunKey.
	imp, skp, err = svc.ImportTasks(context.Background(), []TaskInput{
		{ExternalID: "ext-1", Name: "HACKED NAME", Cron: "0 1 * * *"},
	}, false)
	if err != nil || imp != 0 || skp != 1 {
		t.Fatalf("idempotent re-import: imp=%d skp=%d err=%v", imp, skp, err)
	}
	got, err := getTaskByExternalIDQ(context.Background(), svc.db, "ext-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "orig name" || got.Cron != "0 8 * * *" || got.LastRunKey != "2026-12-24" {
		t.Fatalf("import overwrote existing task: %+v", got)
	}

	// dryRun returns simulated counts without persisting.
	imp, skp, err = svc.ImportTasks(context.Background(), []TaskInput{
		{ExternalID: "ext-new", Name: "new", Cron: "0 9 * * *"},
		{ExternalID: "ext-1", Name: "dup", Cron: "0 9 * * *"},
	}, true)
	if err != nil || imp != 1 || skp != 1 {
		t.Fatalf("dryRun counts: imp=%d skp=%d err=%v", imp, skp, err)
	}
	if existing, _ := getTaskByExternalIDQ(context.Background(), svc.db, "ext-new"); existing != nil {
		t.Fatal("dryRun must not persist new tasks")
	}

	// Empty ExternalID always creates a new task.
	imp, _, err = svc.ImportTasks(context.Background(), []TaskInput{{Name: "anon", Cron: "0 1 * * *"}}, false)
	if err != nil || imp != 1 {
		t.Fatalf("empty ExternalID import failed: imp=%d err=%v", imp, err)
	}

	// Import with one bad cron must reject whole batch atomically.
	_, _, err = svc.ImportTasks(context.Background(), []TaskInput{
		{ExternalID: "atomic-ok", Cron: "0 2 * * *"},
		{ExternalID: "atomic-bad", Cron: "99 * * * *"},
	}, false)
	if err == nil {
		t.Fatal("expected batch import with invalid cron to fail")
	}
	if existing, _ := getTaskByExternalIDQ(context.Background(), svc.db, "atomic-ok"); existing != nil {
		t.Fatal("partial import happened despite invalid sibling cron")
	}
}

func TestLastRunKeyPreventsSameDayDuplicateTick(t *testing.T) {
	ex := &mockExecutor{}
	svc := newTestService(t, Config{Executor: ex})
	todayShanghai := time.Now().In(svc.loadLocation("Asia/Shanghai")).Format("2006-01-02")
	task, err := svc.Create(context.Background(), TaskInput{
		Name:       "migrated daily",
		Cron:       "0 6 * * *",
		Timezone:   "Asia/Shanghai",
		LastRunKey: todayShanghai,
		Target:     Target{Kind: TargetBotDispatch, Prompt: "daily"},
	})
	if err != nil {
		t.Fatal(err)
	}
	forceDue(t, svc, task.ID)
	if err := svc.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if ex.callCount() != 0 {
		t.Fatalf("task with lastRunKey==today must not run again today (calls=%d)", ex.callCount())
	}
	runs, _ := svc.ListRuns(context.Background(), task.ID, 10)
	if len(runs) != 0 {
		t.Fatalf("expected no task_runs rows for lastRunKey-skipped slot, got %d", len(runs))
	}
	tk, _ := svc.Get(context.Background(), task.ID)
	nt, err := time.Parse(time.RFC3339, tk.NextRunAt)
	if err != nil || !nt.After(time.Now()) {
		t.Fatalf("next_run_at should advance past now after lastRunKey skip, got %q", tk.NextRunAt)
	}
}

func TestImportLegacyCronFormatsAndIdempotency(t *testing.T) {
	// Production format: map keyed by id (matches /mnt/data/claude-go/cron/cron_jobs.json shape).
	mapJSON := `{
		"cron-1": {"id":"cron-1","name":"IMA 笔记同步","schedule":"0 6 * * *","jobType":"sync","payload":"ima","chatId":"","enabled":true},
		"cron-2": {"id":"cron-2","name":"微信读书笔记同步","schedule":"30 6 * * *","jobType":"sync","payload":"weread","enabled":true},
		"cron-3": {"id":"cron-3","name":"每日读书","schedule":"15 7 * * *","jobType":"sync","payload":"读书","enabled":true},
		"cron-4": {"id":"cron-4","name":"query job","schedule":"0 1 * * *","jobType":"query","payload":"hi","enabled":true},
		"cron-5": {"id":"cron-5","name":"disabled ima","schedule":"0 2 * * *","jobType":"sync","payload":"ima","enabled":false}
	}`

	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"map format", mapJSON, 3},
		{"array format", `[
			{"id":"a1","name":"IMA","schedule":"0 6 * * *","jobType":"sync","payload":"ima","enabled":true},
			{"id":"a2","name":"WR","schedule":"30 6 * * *","jobType":"sync","payload":"weread","enabled":true},
			{"id":"a3","name":"off","schedule":"30 6 * * *","jobType":"sync","payload":"ima","enabled":false}
		]`, 2},
		{"jobs wrapper", `{"jobs":[{"id":"j1","name":"weread 笔记","schedule":"0 7 * * *","jobType":"sync","payload":"weread","enabled":true}]}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p := filepath.Join(dir, "cron_jobs.json")
			if err := os.WriteFile(p, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			svc := newTestService(t, Config{LegacyCronPath: p})

			// dryRun first: counts reported, nothing persisted.
			imp, skp, _, err := svc.ImportLegacyCron(context.Background(), true)
			if err != nil || imp != tc.want || skp != 0 {
				t.Fatalf("dryRun: imp=%d skp=%d err=%v, want imp=%d skp=0", imp, skp, err, tc.want)
			}
			existing, _ := svc.List(context.Background(), true)
			if len(existing) != 0 {
				t.Fatalf("dryRun persisted %d tasks", len(existing))
			}

			imp, skp, details, err := svc.ImportLegacyCron(context.Background(), false)
			if err != nil || imp != tc.want || skp != 0 {
				t.Fatalf("real import: imp=%d skp=%d err=%v details=%v", imp, skp, err, details)
			}
			// Second run: pure idempotent skip, no overwrites, no duplicates.
			imp2, skp2, _, err := svc.ImportLegacyCron(context.Background(), false)
			if err != nil || imp2 != 0 || skp2 != tc.want {
				t.Fatalf("second import should skip all: imp=%d skp=%d err=%v", imp2, skp2, err)
			}
			tasks, _ := svc.List(context.Background(), false)
			if len(tasks) != tc.want {
				t.Fatalf("task count = %d, want %d", len(tasks), tc.want)
			}
			for _, tk := range tasks {
				if tk.Target.Kind != TargetBuiltinSync {
					t.Fatalf("expected builtin_sync target, got %q", tk.Target.Kind)
				}
				if tk.Timezone != "Asia/Shanghai" {
					t.Fatalf("expected Asia/Shanghai timezone, got %q", tk.Timezone)
				}
				if tk.Policy.TimeoutSec != 600 {
					t.Fatalf("expected timeoutSec=600, got %d", tk.Policy.TimeoutSec)
				}
				if !strings.HasPrefix(tk.ExternalID, "cronjob:") {
					t.Fatalf("expected externalId cronjob:*, got %q", tk.ExternalID)
				}
				if tk.Target.SyncSource != "ima" && tk.Target.SyncSource != "weread" {
					t.Fatalf("unexpected syncSource %q", tk.Target.SyncSource)
				}
			}
		})
	}

	// Verify exact cron-1/cron-2 mapping and UTC nextRunAt for 0 6 * * * Asia/Shanghai.
	dir := t.TempDir()
	p := filepath.Join(dir, "cron_jobs.json")
	_ = os.WriteFile(p, []byte(mapJSON), 0o644)
	svc := newTestService(t, Config{LegacyCronPath: p})
	if _, _, _, err := svc.ImportLegacyCron(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	c1, err := getTaskByExternalIDQ(context.Background(), svc.db, "cronjob:cron-1")
	if err != nil {
		t.Fatal(err)
	}
	if c1.Cron != "0 6 * * *" || c1.Target.SyncSource != "ima" {
		t.Fatalf("cron-1 mapping wrong: cron=%q source=%q", c1.Cron, c1.Target.SyncSource)
	}
	nt, _ := time.Parse(time.RFC3339, c1.NextRunAt)
	if nt.Hour() != 22 || nt.Minute() != 0 {
		t.Fatalf("0 6 * * * Asia/Shanghai nextRunAt should be 22:00Z, got %s", c1.NextRunAt)
	}
	if !strings.Contains(c1.NextRunAtLocal, "06:00 (Asia/Shanghai)") {
		t.Fatalf("nextRunAtLocal wrong: %q", c1.NextRunAtLocal)
	}
	c2, _ := getTaskByExternalIDQ(context.Background(), svc.db, "cronjob:cron-2")
	if c2.Target.SyncSource != "weread" {
		t.Fatalf("cron-2 expected weread, got %q", c2.Target.SyncSource)
	}
}

func TestMissingLegacyCronFileIsGraceful(t *testing.T) {
	svc := newTestService(t, Config{LegacyCronPath: filepath.Join(t.TempDir(), "nonexistent.json")})
	imp, skp, details, err := svc.ImportLegacyCron(context.Background(), false)
	if err != nil || imp != 0 || skp != 0 || len(details) == 0 {
		t.Fatalf("missing legacy file should be graceful: imp=%d skp=%d details=%v err=%v", imp, skp, details, err)
	}
}
