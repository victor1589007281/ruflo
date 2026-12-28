package schedule

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// Service is the unified scheduling kernel. Safe for concurrent use.
type Service struct {
	cfg       Config
	db        *sql.DB
	defaultTZ string

	mu                sync.Mutex
	executor          Executor
	builtinSyncRunner BuiltinSyncRunner
	commandWhitelist  []string
	running           map[string]bool
	closed            bool

	tickMu sync.Mutex

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	startOnce sync.Once
	closeOnce sync.Once
	closeErr  error

	ownerID string
}

// NewService opens (and migrates) the SQLite store. Start(ctx) starts the loop.
func NewService(cfg Config) (*Service, error) {
	tz := cfg.DefaultTimezone
	if tz == "" {
		tz = cfg.TimezoneDefault
	}
	if tz == "" {
		tz = "Asia/Shanghai"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return nil, fmt.Errorf("invalid DefaultTimezone %q: %w", tz, err)
	}
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = 15 * time.Second
	}
	if cfg.LeaseDuration <= 0 {
		cfg.LeaseDuration = 2 * time.Minute
	}
	db, err := openSQLite(cfg.DBPath)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	// Runs left 'running' by a crashed previous process must not permanently
	// wedge overlap checks after restart.
	_, err = db.Exec(`UPDATE task_runs SET status='failed', finished_at=?, error='server_restart' WHERE status='running'`, formatDBTime(now))
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("reconcile stale runs: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		cfg:               cfg,
		db:                db,
		defaultTZ:         tz,
		executor:          cfg.Executor,
		builtinSyncRunner: cfg.BuiltinSyncRunner,
		commandWhitelist:  append([]string(nil), cfg.CommandWhitelist...),
		running:           make(map[string]bool),
		ctx:               ctx,
		cancel:            cancel,
		ownerID:           newID("lease"),
	}
	return s, nil
}

// SetExecutor sets or replaces the business executor at runtime.
func (s *Service) SetExecutor(ex Executor) {
	s.mu.Lock()
	s.executor = ex
	s.mu.Unlock()
}

// SetBuiltinSyncRunner sets or replaces the built-in sync function at runtime.
func (s *Service) SetBuiltinSyncRunner(fn BuiltinSyncRunner) {
	s.mu.Lock()
	s.builtinSyncRunner = fn
	s.mu.Unlock()
}

// Start launches the tick loop in a background goroutine (non-blocking).
// Cancelling ctx stops the loop and cancels in-flight execution contexts.
// Close must be called to release DB resources.
func (s *Service) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.startOnce.Do(func() {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			ticker := time.NewTicker(s.cfg.TickInterval)
			defer ticker.Stop()
			s.safeTick()
			for {
				select {
				case <-ctx.Done():
					s.cancel()
					return
				case <-s.ctx.Done():
					return
				case <-ticker.C:
					s.safeTick()
				}
			}
		}()
	})
}

func (s *Service) safeTick() {
	defer func() {
		_ = recover() // never let a background tick panic kill the host process
	}()
	_ = s.Tick(s.ctx)
}

// Close idempotently stops the loop, cancels running executions and closes SQLite.
func (s *Service) Close() {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		s.cancel()

		done := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
		s.closeErr = s.db.Close()
	})
}

func (s *Service) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func (s *Service) loadLocation(tz string) *time.Location {
	if tz == "" {
		tz = s.defaultTZ
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc, err = time.LoadLocation(s.defaultTZ)
	}
	if err != nil {
		return time.UTC
	}
	return loc
}

// Tick runs one scan of due enabled tasks. Exported for deterministic driving/tests.
func (s *Service) Tick(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.tickMu.Lock()
	defer s.tickMu.Unlock()
	if s.isClosed() {
		return nil
	}

	now := time.Now().UTC()
	nowDB := formatDBTime(now)
	due, err := listDueTasksQ(ctx, s.db, nowDB, 200)
	if err != nil {
		return err
	}

	type pendingExec struct {
		task Task
		run  TaskRun
	}
	var toStart []pendingExec

	// Hold s.mu across claim+overlap+insert so concurrent Tick / RunNow cannot
	// double-dispatch the same task within this process.
	s.mu.Lock()
	for i := range due {
		task := due[i]
		loc := s.loadLocation(task.Timezone)
		periodKey := runKeyForTask(&task, now, loc)

		// SQLite CAS lease: prevents cross-process / cross-service duplicate pickup.
		leaseUntil := formatDBTime(now.Add(s.cfg.LeaseDuration))
		res, err := s.db.ExecContext(ctx, `UPDATE scheduled_tasks
			SET lease_owner=?, lease_until=?
			WHERE id=? AND enabled=1 AND (lease_until IS NULL OR lease_until='' OR lease_until < ?)`,
			s.ownerID, leaseUntil, task.ID, nowDB)
		if err != nil {
			continue
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue // lease held by someone else
		}

		// Period idempotency: BFF migrate may pass lastRunKey for today.
		if !task.Once && task.RunAt == nil && task.LastRunKey != "" && task.LastRunKey == periodKey {
			s.advanceDueTask(ctx, &task, now, loc)
			continue
		}

		// Overlap policy (default skip): never run two instances of the same task at once.
		overlapPolicy := nonEmptyStr(task.OverlapPolicy, OverlapSkip)
		if overlapPolicy != OverlapAllow {
			nRunning, _ := countRunningRunsQ(ctx, s.db, task.ID)
			if s.running[task.ID] || nRunning > 0 {
				sr := TaskRun{
					ID:           newID("trun"),
					TaskID:       task.ID,
					TaskName:     task.Name,
					RunKey:       periodKey,
					ScheduledFor: firstNonEmpty(task.NextRunAt, formatJSONTime(now)),
					StartedAt:    formatJSONTime(now),
					FinishedAt:   formatJSONTime(now),
					Status:       RunStatusSkipped,
					SubjectKey:   task.Target.SubjectKey,
					Summary:      "skipped: previous run still running",
				}
				_ = insertRunQ(ctx, s.db, &sr)
				s.advanceDueTask(ctx, &task, now, loc)
				continue
			}
		}

		projPolicy, frozenBudget, berr := buildRunBudgetAndProjection(task.Policy, task.Target.Kind, nil)
		if berr == nil {
			task.Policy = projPolicy
		}
		run := TaskRun{
			ID:           newID("trun"),
			TaskID:       task.ID,
			TaskName:     task.Name,
			RunKey:       periodKey,
			ScheduledFor: firstNonEmpty(task.NextRunAt, formatJSONTime(now)),
			StartedAt:    formatJSONTime(now),
			Status:       RunStatusRunning,
			SubjectKey:   task.Target.SubjectKey,
			BudgetJSON:   marshalBudgetJSON(frozenBudget),
		}
		if err := insertRunQ(ctx, s.db, &run); err != nil {
			s.clearLease(ctx, task.ID)
			continue
		}
		if task.Once || task.RunAt != nil {
			_, _ = s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET next_run_at=NULL, enabled=0, status=?, lease_owner=NULL, lease_until=NULL, updated_at=? WHERE id=?`,
				StatusArchived, formatDBTime(now), task.ID)
			task.Enabled = false
			task.Status = StatusArchived
		} else {
			nextRunDB := nextRunDBAfter(&task, now, loc)
			_, _ = s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET next_run_at=?, lease_owner=NULL, lease_until=NULL, updated_at=? WHERE id=?`,
				nullStrOrNil(nextRunDB), formatDBTime(now), task.ID)
			if nextRunDB != "" {
				if nt, err := parseDBTime(nextRunDB); err == nil {
					task.NextRunAt = formatJSONTime(nt)
				}
			}
		}
		s.running[task.ID] = true
		toStart = append(toStart, pendingExec{task: task, run: run})
	}
	s.mu.Unlock()

	for _, p := range toStart {
		p := p
		s.wg.Add(1)
		go s.executeRun(p.task, p.run)
	}
	return nil
}

func nullStrOrNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *Service) clearLease(ctx context.Context, taskID string) {
	_, _ = s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET lease_owner=NULL, lease_until=NULL WHERE id=?`, taskID)
}

func (s *Service) advanceDueTask(ctx context.Context, task *Task, now time.Time, loc *time.Location) {
	nextRunDB := nextRunDBAfter(task, now, loc)
	_, _ = s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET next_run_at=?, lease_owner=NULL, lease_until=NULL, updated_at=? WHERE id=?`,
		nullStrOrNil(nextRunDB), formatDBTime(now), task.ID)
}

func nextRunDBAfter(task *Task, now time.Time, loc *time.Location) string {
	if task.Once || task.RunAt != nil || strings.TrimSpace(task.Cron) == "" {
		return ""
	}
	expr, err := ParseCron(task.Cron)
	if err != nil {
		return ""
	}
	next, err := expr.Next(now, loc)
	if err != nil {
		return ""
	}
	return formatDBTime(next)
}

// RunNow triggers a task asynchronously right now and returns the task_runs primary
// key (trun_...). Optional override overlays Target/Policy for this single run only.
func (s *Service) RunNow(ctx context.Context, id string, override ...TaskInput) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	task, err := getTaskQ(ctx, s.db, id)
	if err != nil {
		return "", err
	}
	var runBudget *budget.Contract
	if len(override) > 0 {
		ov := override[0]
		// 入口先校验负平铺与显式 Budget（400），必须在插入 task_runs 之前失败，避免产生孤儿 run 行。
		if err := validateFlatPolicyNonNegative(ov.Policy); err != nil {
			return "", err
		}
		if ov.Policy.Budget != nil {
			if _, err := validateBudgetInput(ov.Policy.Budget, budget.SourceScheduleOverride); err != nil {
				return "", badRequestf("invalid budget: %v", err)
			}
		}
		if ov.Target.Kind != "" {
			task.Target.Kind = ov.Target.Kind
		}
		if ov.Target.SubjectKey != "" {
			task.Target.SubjectKey = ov.Target.SubjectKey
		}
		if ov.Target.RoleName != "" {
			task.Target.RoleName = ov.Target.RoleName
		}
		if ov.Target.Prompt != "" {
			task.Target.Prompt = ov.Target.Prompt
		}
		if ov.Target.SyncSource != "" {
			task.Target.SyncSource = ov.Target.SyncSource
		}
		if ov.Target.Command != "" {
			task.Target.Command = ov.Target.Command
		}
		if ov.Target.DigestGroup != nil {
			task.Target.DigestGroup = ov.Target.DigestGroup
		}
		if ov.Target.ReportMode != "" {
			task.Target.ReportMode = ov.Target.ReportMode
		}
		mergedPolicy, fb, merr := buildRunBudgetAndProjection(task.Policy, task.Target.Kind, &ov.Policy)
		if merr != nil {
			return "", merr
		}
		task.Policy = mergedPolicy
		runBudget = fb
	} else {
		projPolicy, fb, berr := buildRunBudgetAndProjection(task.Policy, task.Target.Kind, nil)
		if berr != nil {
			return "", berr
		}
		task.Policy = projPolicy
		runBudget = fb
	}

	now := time.Now().UTC()
	loc := s.loadLocation(task.Timezone)
	periodKey := runKeyForTask(task, now, loc)
	overlapPolicy := nonEmptyStr(task.OverlapPolicy, OverlapSkip)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", errors.New("schedule service is closed")
	}
	if overlapPolicy != OverlapAllow {
		nRunning, _ := countRunningRunsQ(ctx, s.db, task.ID)
		if s.running[task.ID] || nRunning > 0 {
			sr := TaskRun{
				ID:           newID("trun"),
				TaskID:       task.ID,
				TaskName:     task.Name,
				RunKey:       periodKey,
				ScheduledFor: formatJSONTime(now),
				StartedAt:    formatJSONTime(now),
				FinishedAt:   formatJSONTime(now),
				Status:       RunStatusSkipped,
				SubjectKey:   task.Target.SubjectKey,
				Summary:      "skipped: previous run still running",
			}
			err := insertRunQ(ctx, s.db, &sr)
			s.mu.Unlock()
			if err != nil {
				return "", err
			}
			return sr.ID, nil
		}
	}

	run := TaskRun{
		ID:           newID("trun"),
		TaskID:       task.ID,
		TaskName:     task.Name,
		RunKey:       periodKey,
		ScheduledFor: formatJSONTime(now),
		StartedAt:    formatJSONTime(now),
		Status:       RunStatusRunning,
		SubjectKey:   task.Target.SubjectKey,
		BudgetJSON:   marshalBudgetJSON(runBudget),
	}
	if err := insertRunQ(ctx, s.db, &run); err != nil {
		s.mu.Unlock()
		return "", err
	}
	if task.Once || task.RunAt != nil {
		_, _ = s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET next_run_at=NULL, enabled=0, status=?, updated_at=? WHERE id=?`,
			StatusArchived, formatDBTime(now), task.ID)
	} else {
		nextRunDB := nextRunDBAfter(task, now, loc)
		if nextRunDB != "" {
			_, _ = s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET next_run_at=?, updated_at=? WHERE id=?`, nextRunDB, formatDBTime(now), task.ID)
		}
	}
	s.running[task.ID] = true
	execTask := *task
	s.mu.Unlock()

	s.wg.Add(1)
	go s.executeRun(execTask, run)
	return run.ID, nil
}

func (s *Service) getExecutor() Executor {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.executor
}

func (s *Service) executeRun(task Task, run TaskRun) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.running, task.ID)
		s.mu.Unlock()
	}()
	defer func() {
		if rec := recover(); rec != nil {
			r := run
			r.Status = RunStatusFailed
			r.FinishedAt = formatJSONTime(time.Now().UTC())
			r.Error = fmt.Sprintf("executor panic: %v", rec)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = updateRunResultQ(ctx, s.db, &r)
			_, _ = s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET last_status=?, last_error=?, updated_at=? WHERE id=?`,
				RunStatusFailed, r.Error, formatDBTime(time.Now().UTC()), task.ID)
		}
	}()

	timeoutSec := task.Policy.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = defaultTimeoutForKind(task.Target.Kind)
	}
	budgetSrc := budget.SourceSchedulePolicy
	wallUnlimited := false
	if task.Policy.Budget != nil {
		if task.Policy.Budget.Source != "" {
			budgetSrc = task.Policy.Budget.Source
		}
		if budget.Enabled() && task.Policy.Budget.WallTimeoutSec.Mode == budget.ModeUnlimited {
			wallUnlimited = true
		}
	}
	if run.BudgetJSON == "" && task.Policy.Budget != nil {
		run.BudgetJSON = marshalBudgetJSON(task.Policy.Budget)
	}
	var execCtx context.Context
	var cancel context.CancelFunc
	if wallUnlimited {
		execCtx, cancel = context.WithCancel(s.ctx)
	} else {
		execCtx, cancel = context.WithTimeoutCause(s.ctx, time.Duration(timeoutSec)*time.Second, &budget.TimeoutCause{
			Kind:     budget.TimeoutKindTurn,
			LimitSec: float64(timeoutSec),
			Source:   budgetSrc,
		})
	}
	defer cancel()

	outcome, execErr := s.invokeExecutor(execCtx, task, run)

	timedOut := errors.Is(execCtx.Err(), context.DeadlineExceeded) || errors.Is(execErr, context.DeadlineExceeded)
	errText := ""
	if execErr != nil {
		errText = execErr.Error()
	}
	if outcome.ErrorText != "" {
		if errText != "" {
			errText += "; "
		}
		errText += outcome.ErrorText
	}
	if timedOut {
		errText = fmt.Sprintf("timeout after %ds: %s", timeoutSec, strings.TrimPrefix(errText, "context deadline exceeded"))
		errText = strings.TrimSpace(errText)
		if strings.HasSuffix(errText, ":") {
			errText = fmt.Sprintf("timeout after %ds", timeoutSec)
		}
	}

	// Acceptance discipline (contract §2.5):
	// Only accepted executions advance last_run_key and last_run_at.
	accepted := outcome.Accepted || execErr == nil || outcome.ExternalRunID != ""
	runStatus := RunStatusCompleted
	if !accepted || errText != "" {
		runStatus = RunStatusFailed
	}

	now := time.Now().UTC()
	run.Status = runStatus
	run.FinishedAt = formatJSONTime(now)
	run.ExternalRunID = outcome.ExternalRunID
	run.SubjectKey = firstNonEmpty(outcome.SubjectKey, run.SubjectKey)
	run.SessionID = outcome.SessionID
	run.Verdict = outcome.Verdict
	run.Summary = outcome.Summary
	run.ReportMarkdown = outcome.ReportMarkdown
	run.InputTokens = outcome.InputTokens
	run.OutputTokens = outcome.OutputTokens
	run.Error = errText
	run.CancelReason, run.CancelSource = runCancelFields(execCtx, timedOut, execErr)

	ctx, cancelDB := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelDB()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	if err := updateRunResultQ(ctx, tx, &run); err != nil {
		return
	}
	cur, err := getTaskQ(ctx, tx, task.ID)
	if err == nil {
		cur.LastRunID = run.ID
		if accepted {
			loc := s.loadLocation(cur.Timezone)
			keyTime := now
			if st, e := time.Parse(time.RFC3339, run.StartedAt); e == nil {
				keyTime = st
			}
			cur.LastRunKey = runKeyForTask(cur, keyTime, loc)
			cur.LastRunAt = run.FinishedAt
		}
		cur.LastStatus = runStatus
		cur.LastError = errText

		nextRunDB := cur.NextRunAt
		if cur.Once || cur.RunAt != nil {
			cur.Enabled = false
			cur.Status = StatusArchived
			nextRunDB = ""
		} else if cur.Cron != "" {
			// Advance next_run_at to next future slot from now (avoids failure retry storms
			// within the same minute and is idempotent under frequent ticks).
			nextRunDB = nextRunDBAfter(cur, now, s.loadLocation(cur.Timezone))
		}
		_ = updateTaskRowQ(ctx, tx, cur, taskWriteParams{nextRunDB: nextRunDB, runAtDB: runAtDBOf(cur)})
	}
	_ = tx.Commit()
}

func runAtDBOf(t *Task) string {
	if t.RunAt == nil {
		return ""
	}
	return *t.RunAt
}

func runKeyForTask(task *Task, t time.Time, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	if strings.TrimSpace(task.Cron) != "" {
		if expr, err := ParseCron(task.Cron); err == nil {
			return expr.runKeyFor(t, loc)
		}
	}
	return t.In(loc).Format("2006-01-02")
}

func (s *Service) invokeExecutor(ctx context.Context, task Task, run TaskRun) (RunOutcome, error) {
	kind := task.Target.Kind
	if kind == "" {
		kind = TargetBotDispatch
	}
	switch kind {
	case TargetBuiltinSync:
		source := normalizeSyncSource(task.Target.SyncSource)
		if source == "" {
			source = inferSyncSource(task.Target.Prompt, task.Name)
		}
		if source == "" {
			msg := "builtin_sync target missing valid syncSource (expected \"ima\" or \"weread\")"
			return RunOutcome{Accepted: false, ErrorText: msg}, errors.New(msg)
		}
		task.Target.SyncSource = source
		s.mu.Lock()
		runner := s.builtinSyncRunner
		ex := s.executor
		s.mu.Unlock()
		if runner != nil {
			out, err := runner(ctx, source)
			if err != nil {
				return RunOutcome{Accepted: true, ErrorText: err.Error()}, err
			}
			return RunOutcome{Accepted: true, Summary: out, ReportMarkdown: out, Verdict: "ready"}, nil
		}
		if ex != nil {
			return ex.Execute(ctx, task, run)
		}
		msg := "builtin sync runner is not configured (Config.BuiltinSyncRunner is nil)"
		return RunOutcome{Accepted: false, ErrorText: msg}, errors.New(msg)

	case TargetCommand:
		return s.runCommand(ctx, task.Target.Command)

	default:
		ex := s.getExecutor()
		if ex == nil {
			msg := "schedule executor is not configured (SetExecutor or Config.Executor)"
			return RunOutcome{Accepted: false, ErrorText: msg}, errors.New(msg)
		}
		return ex.Execute(ctx, task, run)
	}
}

// --- CRUD & query methods ---

// Create creates a new task from input.
func (s *Service) Create(ctx context.Context, in TaskInput) (*Task, error) {
	return s.createTask(ctx, in, nil)
}

func (s *Service) createTask(ctx context.Context, in TaskInput, raw map[string]json.RawMessage) (*Task, error) {
	task, nextRunDB, runAtDB, err := s.buildNewTask(in, raw)
	if err != nil {
		return nil, err
	}
	if err := insertTaskQ(ctx, s.db, &task, taskWriteParams{nextRunDB: nextRunDB, runAtDB: runAtDB}); err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return nil, badRequestf("externalId %q already exists", task.ExternalID)
		}
		return nil, err
	}
	return getTaskQ(ctx, s.db, task.ID)
}

func (s *Service) buildNewTask(in TaskInput, raw map[string]json.RawMessage) (Task, string, string, error) {
	tz := strings.TrimSpace(in.Timezone)
	if tz == "" {
		tz = s.defaultTZ
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return Task{}, "", "", badRequestf("invalid timezone %q: %v", tz, err)
	}
	target, err := normalizeTarget(in.Target)
	if err != nil {
		return Task{}, "", "", err
	}
	policy, err := normalizePolicyChecked(in.Policy, target.Kind)
	if err != nil {
		return Task{}, "", "", err
	}

	cronStr, once, runAtStr, nextRunTime, err := resolveScheduleSpec(in, raw, loc)
	if err != nil {
		return Task{}, "", "", err
	}

	enabled := true
	if raw != nil {
		if v, ok := raw["enabled"]; ok {
			if err := json.Unmarshal(v, &enabled); err != nil {
				return Task{}, "", "", badRequestf("enabled must be a boolean")
			}
		} else if in.Status == StatusPaused {
			enabled = false
		}
	} else if in.Status == StatusPaused {
		enabled = false
	}

	overlap := nonEmptyStr(in.OverlapPolicy, OverlapSkip)
	if overlap != OverlapSkip && overlap != OverlapAllow {
		return Task{}, "", "", badRequestf("invalid overlapPolicy %q (expected skip or allow)", overlap)
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = defaultTaskName(target)
	}
	now := time.Now().UTC()
	status := StatusActive
	if !enabled {
		status = StatusPaused
	}
	nextRunDB := ""
	if !nextRunTime.IsZero() {
		nextRunDB = formatDBTime(nextRunTime)
	}
	runAtDB := ""
	if runAtStr != "" {
		rt, _ := time.Parse(time.RFC3339Nano, runAtStr)
		runAtDB = formatDBTime(rt)
	}
	task := Task{
		ID:            newID("sch"),
		ExternalID:    strings.TrimSpace(in.ExternalID),
		Name:          name,
		Enabled:       enabled,
		Status:        status,
		Cron:          cronStr,
		Timezone:      tz,
		Once:          once,
		LastRunKey:    in.LastRunKey,
		Target:        target,
		Policy:        policy,
		OverlapPolicy: overlap,
		CatchUp:       in.CatchUp,
		CreatedAt:     formatJSONTime(now),
		UpdatedAt:     formatJSONTime(now),
	}
	if !nextRunTime.IsZero() {
		task.NextRunAt = formatJSONTime(nextRunTime)
	}
	return task, nextRunDB, runAtDB, nil
}

func defaultTaskName(t Target) string {
	if t.Prompt != "" {
		line := strings.SplitN(strings.TrimSpace(t.Prompt), "\n", 2)[0]
		r := []rune(line)
		if len(r) > 30 {
			return string(r[:30]) + "..."
		}
		return line
	}
	if t.Kind == TargetBuiltinSync && t.SyncSource != "" {
		return t.SyncSource + " sync"
	}
	return "定时任务"
}

// resolveScheduleSpec computes (cron, once, runAtRFC3339, nextRunTime, error)
// from a fully merged input. runAt non-empty implies one-shot.
func resolveScheduleSpec(in TaskInput, raw map[string]json.RawMessage, loc *time.Location) (string, bool, string, time.Time, error) {
	cronStr := strings.TrimSpace(in.Cron)
	runAtStr := strings.TrimSpace(in.RunAt)

	preset := strings.TrimSpace(in.Preset)
	if preset == "" && in.EveryMinutes > 0 && cronStr == "" {
		preset = "everyMinutes"
	}
	if preset != "" {
		switch preset {
		case "daily":
			m, h, err := parseHHMM(in.Time)
			if err != nil {
				return "", false, "", time.Time{}, err
			}
			cronStr = fmt.Sprintf("%d %d * * *", m, h)
			runAtStr = ""
		case "weekly":
			dow := 1
			if raw != nil {
				if _, ok := raw["dayOfWeek"]; ok {
					dow = in.DayOfWeek
				}
			} else if in.DayOfWeek != 0 {
				dow = in.DayOfWeek
			}
			if dow < 0 || dow > 7 {
				return "", false, "", time.Time{}, badRequestf("dayOfWeek must be 0-7 (0/7 = Sunday), got %d", dow)
			}
			if dow == 7 {
				dow = 0
			}
			m, h, err := parseHHMM(in.Time)
			if err != nil {
				return "", false, "", time.Time{}, err
			}
			cronStr = fmt.Sprintf("%d %d * * %d", m, h, dow)
			runAtStr = ""
		case "everyMinutes":
			n := in.EveryMinutes
			if n < 1 || n > 60 {
				return "", false, "", time.Time{}, badRequestf("everyMinutes must be between 1 and 60 (got %d); for intervals > 60 minutes pass an explicit hour cron", n)
			}
			cronStr = fmt.Sprintf("*/%d * * * *", n)
			runAtStr = ""
		default:
			return "", false, "", time.Time{}, badRequestf("invalid preset %q (expected daily, weekly or everyMinutes)", preset)
		}
	}

	now := time.Now().UTC()
	var runAtTime time.Time
	if runAtStr != "" {
		rt, err := parseRunAt(runAtStr, loc)
		if err != nil {
			return "", false, "", time.Time{}, err
		}
		runAtTime = rt.UTC()
		runAtStr = formatJSONTime(runAtTime)
	}

	if cronStr == "" && runAtStr == "" {
		return "", false, "", time.Time{}, badRequestf("cron (or preset / runAt) is required")
	}

	var cronNext time.Time
	if cronStr != "" {
		expr, err := ParseCron(cronStr)
		if err != nil {
			return "", false, "", time.Time{}, badRequestf("invalid cron %q: %v", cronStr, err)
		}
		nt, err := expr.Next(now, loc)
		if err != nil {
			return "", false, "", time.Time{}, badRequestf("cron %q never fires within 5 years: %v", cronStr, err)
		}
		cronNext = nt
	}

	nextRun := cronNext
	if runAtStr != "" {
		nextRun = runAtTime
	}
	once := in.Once || runAtStr != ""
	return cronStr, once, runAtStr, nextRun, nil
}

func parseHHMM(s string) (int, int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		s = "09:00"
	}
	parts := strings.Split(s, ":")
	if len(parts) != 2 || len(parts[1]) != 2 || len(parts[0]) < 1 || len(parts[0]) > 2 {
		return 0, 0, badRequestf("invalid time %q (expected HH:MM)", s)
	}
	h, err1 := parseCronInt(parts[0], nil)
	m, err2 := parseCronInt(parts[1], nil)
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, 0, badRequestf("invalid time %q (hour 0-23, minute 0-59)", s)
	}
	return m, h, nil
}

func parseRunAt(s string, loc *time.Location) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, loc); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation("2006-01-02 15:04", s, loc); err == nil {
		return t, nil
	}
	return time.Time{}, badRequestf("invalid runAt %q (expected RFC3339 such as 2026-12-25T09:00:00+08:00)", s)
}

// Get returns a task by ID (ErrNotFound when missing).
func (s *Service) Get(ctx context.Context, id string) (*Task, error) {
	return getTaskQ(ctx, s.db, id)
}

// List lists non-archived tasks, or all tasks when includeArchived is true.
func (s *Service) List(ctx context.Context, includeArchived bool) ([]Task, error) {
	return listTasksQ(ctx, s.db, includeArchived)
}

// Update updates a task (raw=nil uses non-zero fields of in).
func (s *Service) Update(ctx context.Context, id string, in TaskInput) (*Task, error) {
	return s.updateTask(ctx, id, in, nil)
}

func (s *Service) updateTask(ctx context.Context, id string, in TaskInput, raw map[string]json.RawMessage) (*Task, error) {
	cur, err := getTaskQ(ctx, s.db, id)
	if err != nil {
		return nil, err
	}
	wasEnabled := cur.Enabled

	if raw != nil {
		if _, ok := raw["name"]; ok {
			if strings.TrimSpace(in.Name) == "" {
				return nil, badRequestf("name must not be empty")
			}
			cur.Name = strings.TrimSpace(in.Name)
		}
		if _, ok := raw["timezone"]; ok {
			tz := strings.TrimSpace(in.Timezone)
			if tz == "" {
				tz = s.defaultTZ
			}
			if _, err := time.LoadLocation(tz); err != nil {
				return nil, badRequestf("invalid timezone %q: %v", tz, err)
			}
			cur.Timezone = tz
		}
		if _, ok := raw["target"]; ok {
			if err := json.Unmarshal(raw["target"], &cur.Target); err != nil {
				return nil, badRequestf("invalid target object: %v", err)
			}
			nt, err := normalizeTarget(cur.Target)
			if err != nil {
				return nil, err
			}
			cur.Target = nt
		}
		if _, ok := raw["policy"]; ok {
			if err := json.Unmarshal(raw["policy"], &cur.Policy); err != nil {
				return nil, badRequestf("invalid policy object: %v", err)
			}
			// 若本次 patch 未显式携带 budget 子对象，允许新的平铺 maxTurns/maxTokens/timeoutSec 重建契约，
			// 避免历史 cur.Policy.Budget 里的旧 bounded 值反向覆盖刚改的平铺字段。
			var polMap map[string]json.RawMessage
			_ = json.Unmarshal(raw["policy"], &polMap)
			if _, hasPolBudget := polMap["budget"]; !hasPolBudget {
				cur.Policy.Budget = nil
			}
			pol, err := normalizePolicyChecked(cur.Policy, cur.Target.Kind)
			if err != nil {
				return nil, err
			}
			cur.Policy = pol
		}
		if _, ok := raw["enabled"]; ok {
			cur.Enabled = in.Enabled
			if cur.Enabled {
				cur.Status = StatusActive
			} else {
				cur.Status = StatusPaused
			}
		}
		if _, ok := raw["overlapPolicy"]; ok {
			ov := in.OverlapPolicy
			if ov != OverlapSkip && ov != OverlapAllow {
				return nil, badRequestf("invalid overlapPolicy %q", ov)
			}
			cur.OverlapPolicy = ov
		}
		if _, ok := raw["catchUp"]; ok {
			cur.CatchUp = in.CatchUp
		}
		if _, ok := raw["lastRunKey"]; ok {
			cur.LastRunKey = in.LastRunKey
		}
	} else {
		if in.Name != "" {
			cur.Name = in.Name
		}
		if in.Timezone != "" {
			if _, err := time.LoadLocation(in.Timezone); err != nil {
				return nil, badRequestf("invalid timezone %q: %v", in.Timezone, err)
			}
			cur.Timezone = in.Timezone
		}
		if hasNonEmptyTarget(in.Target) {
			t, err := normalizeTarget(in.Target)
			if err != nil {
				return nil, err
			}
			cur.Target = t
		}
		if err := validateFlatPolicyNonNegative(in.Policy); err != nil {
			return nil, err
		}
		if in.Policy.Budget != nil {
			if _, err := validateBudgetInput(in.Policy.Budget, budget.SourceSchedulePolicy); err != nil {
				return nil, badRequestf("invalid budget: %v", err)
			}
		}
		if hasNonEmptyPolicy(in.Policy) {
			pol, err := normalizePolicyChecked(in.Policy, cur.Target.Kind)
			if err != nil {
				return nil, err
			}
			cur.Policy = pol
		}
		if in.OverlapPolicy != "" {
			if in.OverlapPolicy != OverlapSkip && in.OverlapPolicy != OverlapAllow {
				return nil, badRequestf("invalid overlapPolicy %q", in.OverlapPolicy)
			}
			cur.OverlapPolicy = in.OverlapPolicy
		}
		if in.LastRunKey != "" {
			cur.LastRunKey = in.LastRunKey
		}
	}

	// Schedule-related keys that require next_run_at recomputation.
	scheduleChanged := false
	if raw != nil {
		for _, k := range []string{"cron", "timezone", "preset", "time", "dayOfWeek", "everyMinutes", "runAt", "once"} {
			if _, ok := raw[k]; ok {
				scheduleChanged = true
				break
			}
		}
	} else {
		scheduleChanged = in.Cron != "" || in.Preset != "" || in.RunAt != "" || in.Once || in.EveryMinutes != 0 || in.Timezone != ""
	}
	enabledJustTurnedOn := cur.Enabled && !wasEnabled

	var nextRunDB string
	var runAtDB string
	if scheduleChanged || enabledJustTurnedOn || (strings.TrimSpace(cur.Cron) == "" && cur.RunAt == nil) {
		loc := s.loadLocation(cur.Timezone)
		merged := TaskInput{
			Cron:         cur.Cron,
			RunAt:        "",
			Once:         cur.Once,
			Preset:       in.Preset,
			Time:         in.Time,
			DayOfWeek:    in.DayOfWeek,
			EveryMinutes: in.EveryMinutes,
		}
		if cur.RunAt != nil {
			merged.RunAt = *cur.RunAt
		}
		if raw == nil {
			if in.Cron != "" {
				merged.Cron = in.Cron
				merged.RunAt = ""
			}
			if in.RunAt != "" {
				merged.RunAt = in.RunAt
			}
			if in.Timezone != "" {
				// timezone already updated on cur
			}
			if in.Once {
				merged.Once = true
			}
		} else {
			if _, ok := raw["cron"]; ok {
				merged.Cron = strings.TrimSpace(in.Cron)
				merged.RunAt = ""
				if _, onceOK := raw["once"]; !onceOK {
					merged.Once = false
				}
			}
			if _, ok := raw["runAt"]; ok {
				merged.RunAt = strings.TrimSpace(in.RunAt)
				if merged.RunAt == "" {
					merged.Once = false
				}
			}
			if _, ok := raw["once"]; ok {
				merged.Once = in.Once
			}
			if in.Preset != "" || in.EveryMinutes > 0 {
				merged.RunAt = ""
			}
		}
		cronStr, once, runAtStr, nextT, err := resolveScheduleSpec(merged, raw, loc)
		if err != nil {
			return nil, err
		}
		cur.Cron = cronStr
		cur.Once = once
		if runAtStr != "" {
			cur.RunAt = &runAtStr
			runAtDB = runAtStr
		} else {
			cur.RunAt = nil
			runAtDB = ""
		}
		if !nextT.IsZero() {
			nextRunDB = formatDBTime(nextT)
			cur.NextRunAt = formatJSONTime(nextT)
		} else {
			cur.NextRunAt = ""
		}
	} else {
		nextRunDB = cur.NextRunAt
		runAtDB = runAtDBOf(cur)
	}
	// Keep status coherent with enabled unless archived via explicit enabled=false above.
	if !cur.Enabled && cur.Status != StatusArchived {
		cur.Status = StatusPaused
	} else if cur.Enabled {
		cur.Status = StatusActive
	}
	cur.UpdatedAt = formatJSONTime(time.Now().UTC())
	if err := updateTaskRowQ(ctx, s.db, cur, taskWriteParams{nextRunDB: nextRunDB, runAtDB: runAtDB}); err != nil {
		return nil, err
	}
	return getTaskQ(ctx, s.db, id)
}

func hasNonEmptyTarget(t Target) bool {
	return t.Kind != "" || t.SubjectKey != "" || t.RoleName != "" || t.Prompt != "" || t.SyncSource != "" || t.Command != "" || t.ReportMode != "" || len(t.DigestGroup) > 0
}

func hasNonEmptyPolicy(p Policy) bool {
	return p.ExecutorType != "" || p.AgentName != "" || p.ModelAlias != "" || p.MaxTurns != 0 || p.MaxTokens != 0 || p.TimeoutSec != 0 || p.SessionPolicy != "" || p.OneShot || p.ToolProfile != "" || len(p.AllowedTools) > 0 || p.Budget != nil
}

// runCancelFields 计算 task_runs.cancel_reason / cancel_source。
// 规则（§3.3/§3.6.2）：超时 → turn_timeout + schedule；ctx 取消/自定义 cause → 对应原因码；
// 显式 typed ReasonError / ReasonCode 接口 → 其 Code；普通业务失败一律留空 ""，绝不伪造原因。
func runCancelFields(execCtx context.Context, timedOut bool, execErr error) (string, string) {
	if timedOut || errors.Is(execErr, context.DeadlineExceeded) {
		return string(termreason.TurnTimeout), "schedule"
	}
	if execCtx != nil && execCtx.Err() != nil {
		code := termreason.FromContext(execCtx)
		if code == "" {
			if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
				code = termreason.TurnTimeout
			} else {
				code = termreason.ParentCancel
			}
		}
		return string(code), termreason.SourceOf(execCtx, nil, code)
	}
	if execErr != nil {
		var re *termreason.ReasonError
		if errors.As(execErr, &re) && re != nil && re.Code != "" && termreason.IsValidCode(string(re.Code)) {
			src := re.Source
			if src == "" {
				src = termreason.DefaultSource(re.Code)
			}
			return string(re.Code), src
		}
		var coder interface{ ReasonCode() termreason.Code }
		if errors.As(execErr, &coder) {
			code := coder.ReasonCode()
			if code != "" && termreason.IsValidCode(string(code)) {
				return string(code), termreason.DefaultSource(code)
			}
		}
	}
	return "", ""
}

// Delete soft-archives a task (status='archived', enabled=false).
func (s *Service) Delete(ctx context.Context, id string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE scheduled_tasks SET status=?, enabled=0, next_run_at=NULL, updated_at=? WHERE id=?`,
		StatusArchived, formatDBTime(time.Now().UTC()), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetRun fetches a run record by its trun_... ID.
func (s *Service) GetRun(ctx context.Context, runID string) (*TaskRun, error) {
	return getRunQ(ctx, s.db, runID)
}

// ListRuns returns runs for a task ordered by started_at DESC.
func (s *Service) ListRuns(ctx context.Context, taskID string, limit int) ([]TaskRun, error) {
	if _, err := getTaskQ(ctx, s.db, taskID); err != nil {
		return nil, err
	}
	return listRunsQ(ctx, s.db, taskID, limit)
}

// --- Import ---

// ImportTasks idempotently imports tasks by ExternalID. Existing non-empty
// ExternalIDs are skipped and never overwritten. Empty ExternalIDs always create.
func (s *Service) ImportTasks(ctx context.Context, inputs []TaskInput, dryRun bool) (imported int, skipped int, err error) {
	return s.importTasksInternal(ctx, inputs, nil, dryRun)
}

func (s *Service) importTasksInternal(ctx context.Context, inputs []TaskInput, raws []map[string]json.RawMessage, dryRun bool) (int, int, error) {
	// Validate everything first so a single bad cron rejects the batch with 400
	// and never leaves partial imports behind.
	type candidate struct {
		task      Task
		nextRunDB string
		runAtDB   string
	}
	cands := make([]candidate, len(inputs))
	for i, in := range inputs {
		var raw map[string]json.RawMessage
		if i < len(raws) {
			raw = raws[i]
		}
		t, nextRunDB, runAtDB, err := s.buildNewTask(in, raw)
		if err != nil {
			return 0, 0, badRequestf("task[%d] (%s): %v", i, in.Name, err)
		}
		cands[i] = candidate{task: t, nextRunDB: nextRunDB, runAtDB: runAtDB}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()

	seenExt := map[string]bool{}
	var imported, skipped int
	for _, c := range cands {
		if c.task.ExternalID != "" {
			if seenExt[c.task.ExternalID] {
				skipped++
				continue
			}
			existing, err := getTaskByExternalIDQ(ctx, tx, c.task.ExternalID)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return 0, 0, err
			}
			if existing != nil {
				skipped++
				seenExt[c.task.ExternalID] = true
				continue
			}
		}
		if !dryRun {
			if err := insertTaskQ(ctx, tx, &c.task, taskWriteParams{nextRunDB: c.nextRunDB, runAtDB: c.runAtDB}); err != nil {
				return 0, 0, err
			}
		}
		if c.task.ExternalID != "" {
			seenExt[c.task.ExternalID] = true
		}
		imported++
	}

	if dryRun {
		return imported, skipped, nil // tx rolled back by defer
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return imported, skipped, nil
}

// --- Legacy cron_jobs.json import ---

type legacyJob struct {
	id       string
	name     string
	schedule string
	jobType  string
	payload  string
	enabled  bool
}

func parseLegacyJobs(data []byte) ([]legacyJob, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}
	var jobs []legacyJob
	appendObj := func(obj map[string]any, fallbackID string) {
		id := rawString(obj, "id")
		if id == "" {
			id = fallbackID
		}
		payload := ""
		switch pv := obj["payload"].(type) {
		case string:
			payload = pv
		case nil:
			payload = ""
		default:
			b, _ := json.Marshal(pv)
			payload = string(b)
		}
		enabled := true
		if ev, ok := obj["enabled"]; ok {
			if eb, ok := ev.(bool); ok {
				enabled = eb
			}
		}
		sched := rawString(obj, "schedule")
		if sched == "" {
			sched = rawString(obj, "cron")
		}
		jt := rawString(obj, "jobType")
		if jt == "" {
			jt = rawString(obj, "type")
		}
		jobs = append(jobs, legacyJob{
			id:       id,
			name:     rawString(obj, "name"),
			schedule: sched,
			jobType:  jt,
			payload:  payload,
			enabled:  enabled,
		})
	}

	if trimmed[0] == '[' {
		var arr []map[string]any
		if err := json.Unmarshal(trimmed, &arr); err != nil {
			return nil, fmt.Errorf("parse legacy cron array: %w", err)
		}
		for i, obj := range arr {
			appendObj(obj, fmt.Sprintf("idx-%d", i+1))
		}
		return jobs, nil
	}

	var root map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &root); err != nil {
		return nil, fmt.Errorf("parse legacy cron JSON object: %w", err)
	}
	// Format {"jobs":[...]} or {"jobs":{...}}
	if jobsRaw, ok := root["jobs"]; ok {
		jt := bytes.TrimSpace(jobsRaw)
		if len(jt) > 0 && jt[0] == '[' {
			var arr []map[string]any
			if err := json.Unmarshal(jt, &arr); err != nil {
				return nil, fmt.Errorf("parse legacy cron jobs array: %w", err)
			}
			for i, obj := range arr {
				appendObj(obj, fmt.Sprintf("idx-%d", i+1))
			}
			return jobs, nil
		}
		var m map[string]map[string]any
		if err := json.Unmarshal(jt, &m); err == nil {
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				appendObj(m[k], k)
			}
			return jobs, nil
		}
	}
	// Format map[string]job (production cron_jobs.json written by agent.CronScheduler).
	type mapEntry struct {
		key string
		val map[string]any
	}
	var entries []mapEntry
	for k, v := range root {
		var obj map[string]any
		if err := json.Unmarshal(v, &obj); err != nil {
			continue // ignore non-object metadata keys
		}
		entries = append(entries, mapEntry{key: k, val: obj})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].key < entries[j].key })
	for _, e := range entries {
		appendObj(e.val, e.key)
	}
	return jobs, nil
}

func rawString(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatInt(int64(t), 10)
	case json.Number:
		return t.String()
	default:
		return fmt.Sprint(t)
	}
}

func normalizeSyncSource(s string) string {
	t := strings.ToLower(strings.TrimSpace(s))
	switch t {
	case "ima":
		return "ima"
	case "weread", "we_read", "wechat_read", "wechat-read":
		return "weread"
	}
	return matchSyncSourceInText(s)
}

func matchSyncSourceInText(s string) string {
	l := strings.ToLower(s)
	if strings.Contains(l, "weread") || strings.Contains(l, "微信读书") || strings.Contains(l, "读书") {
		return "weread"
	}
	if strings.Contains(l, "ima") {
		return "ima"
	}
	if strings.Contains(l, "笔记") {
		return "ima"
	}
	return ""
}

func inferSyncSource(payload, name string) string {
	if s := normalizeSyncSource(payload); s != "" {
		return s
	}
	return matchSyncSourceInText(payload + " " + name)
}

// ImportLegacyCron imports enabled jobType=="sync" jobs from cfg.LegacyCronPath
// into builtin_sync tasks with timezone Asia/Shanghai and timeoutSec 600,
// keyed idempotently by externalId = "cronjob:"+id.
func (s *Service) ImportLegacyCron(ctx context.Context, dryRun bool) (imported int, skipped int, details []string, err error) {
	details = []string{}
	path := s.cfg.LegacyCronPath
	if path == "" {
		details = append(details, "LegacyCronPath is not configured; nothing to migrate")
		return 0, 0, details, nil
	}
	data, rerr := os.ReadFile(path)
	if rerr != nil {
		if os.IsNotExist(rerr) {
			details = append(details, fmt.Sprintf("legacy cron file %s does not exist; nothing to migrate", path))
			return 0, 0, details, nil
		}
		return 0, 0, details, rerr
	}
	jobs, perr := parseLegacyJobs(data)
	if perr != nil {
		return 0, 0, details, perr
	}

	var inputs []TaskInput
	var labels []string
	for _, j := range jobs {
		if strings.ToLower(strings.TrimSpace(j.jobType)) != "sync" {
			details = append(details, fmt.Sprintf("skip %s (%s): jobType=%q is not sync", j.id, j.name, j.jobType))
			continue
		}
		if !j.enabled {
			details = append(details, fmt.Sprintf("skip %s (%s): disabled", j.id, j.name))
			continue
		}
		source := inferSyncSource(j.payload, j.name)
		if source == "" {
			details = append(details, fmt.Sprintf("skip %s (%s): cannot identify sync source (ima/weread) from payload=%q", j.id, j.name, j.payload))
			continue
		}
		if strings.TrimSpace(j.schedule) == "" {
			details = append(details, fmt.Sprintf("skip %s (%s): empty schedule", j.id, j.name))
			continue
		}
		if _, err := ParseCron(j.schedule); err != nil {
			details = append(details, fmt.Sprintf("skip %s (%s): invalid cron %q: %v", j.id, j.name, j.schedule, err))
			continue
		}
		inputs = append(inputs, TaskInput{
			ExternalID: "cronjob:" + j.id,
			Name:       nonEmptyStr(j.name, source+" sync"),
			Enabled:    true,
			Cron:       j.schedule, // keep original schedule expression
			Timezone:   "Asia/Shanghai",
			Target: Target{
				Kind:       TargetBuiltinSync,
				SyncSource: source,
				Prompt:     j.payload,
				ReportMode: "role_only",
			},
			Policy: Policy{
				ExecutorType:  "claude_native",
				TimeoutSec:    600,
				SessionPolicy: "reuse_role_session",
			},
		})
		labels = append(labels, fmt.Sprintf("cronjob:%s (%s, cron %s)", j.id, source, j.schedule))
	}

	// Import one-by-one through the atomic idempotent helper so details map 1:1 to
	// imported vs already-existing (skipped) external IDs.
	for i, in := range inputs {
		imp, skp, err := s.ImportTasks(ctx, []TaskInput{in}, dryRun)
		if err != nil {
			return imported, skipped, details, err
		}
		if imp > 0 {
			imported++
			if dryRun {
				details = append(details, "would import "+labels[i])
			} else {
				details = append(details, "imported "+labels[i])
			}
		}
		if skp > 0 {
			skipped++
			details = append(details, "skipped existing "+labels[i])
		}
	}
	return imported, skipped, details, nil
}

// --- Whitelist command runner ---

type cappedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (w *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	rem := w.limit - w.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			p = p[:rem]
		}
		w.buf.Write(p)
	}
	return n, nil
}

func (s *Service) runCommand(ctx context.Context, commandLine string) (RunOutcome, error) {
	s.mu.Lock()
	whitelist := append([]string(nil), s.commandWhitelist...)
	s.mu.Unlock()

	if len(whitelist) == 0 {
		msg := "command target rejected: CommandWhitelist is empty (command execution disabled by security default)"
		return RunOutcome{Accepted: false, ErrorText: msg}, errors.New(msg)
	}
	argv, err := splitCommandLine(commandLine)
	if err != nil || len(argv) == 0 {
		msg := fmt.Sprintf("invalid command line: %v", err)
		if err == nil {
			msg = "empty command"
		}
		return RunOutcome{Accepted: false, ErrorText: msg}, errors.New(msg)
	}
	if !isWhitelistedExecutable(argv[0], whitelist) {
		msg := fmt.Sprintf("command executable %q is not in CommandWhitelist", argv[0])
		return RunOutcome{Accepted: false, ErrorText: msg}, errors.New(msg)
	}

	// Direct exec without a shell so shell metacharacters cannot chain commands.
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	out := &cappedBuffer{limit: 256 * 1024}
	cmd.Stdout = out
	cmd.Stderr = out
	runErr := cmd.Run()
	text := out.buf.String()
	if runErr != nil {
		errText := fmt.Sprintf("command exited with error: %v", runErr)
		summaryTail := truncateRunes(strings.TrimSpace(text), 1000)
		if summaryTail != "" {
			errText += ": " + summaryTail
		}
		// Process started and ran to terminal state -> Accepted=true (execution failure).
		return RunOutcome{Accepted: true, ErrorText: errText, Summary: summaryTail, ReportMarkdown: text}, runErr
	}
	return RunOutcome{
		Accepted:       true,
		Summary:        truncateRunes(strings.TrimSpace(text), 2000),
		ReportMarkdown: text,
		Verdict:        "ready",
	}, nil
}

func isWhitelistedExecutable(exe string, whitelist []string) bool {
	cleanExe := filepath.Clean(exe)
	base := filepath.Base(cleanExe)
	for _, w := range whitelist {
		w = strings.TrimSpace(w)
		if w == "" {
			continue
		}
		if strings.Contains(w, "/") {
			wc := filepath.Clean(w)
			if cleanExe == wc {
				return true
			}
			// Also compare resolved absolute path when available.
			if absExe, err1 := filepath.Abs(cleanExe); err1 == nil {
				if absW, err2 := filepath.Abs(wc); err2 == nil && absExe == absW {
					return true
				}
			}
		} else if strings.HasPrefix(base, w) || strings.HasPrefix(exe, w) {
			return true
		}
	}
	return false
}

// splitCommandLine splits a command string on whitespace honoring single and
// double quotes and backslash escapes, without invoking a shell.
func splitCommandLine(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inSingle, inDouble, escaped, started := false, false, false, false
	for _, r := range s {
		switch {
		case escaped:
			cur.WriteRune(r)
			escaped = false
			started = true
		case r == '\\' && !inSingle:
			escaped = true
			started = true
		case r == '\'' && !inDouble:
			inSingle = !inSingle
			started = true
		case r == '"' && !inSingle:
			inDouble = !inDouble
			started = true
		case (r == ' ' || r == '\t' || r == '\n' || r == '\r') && !inSingle && !inDouble:
			if started {
				args = append(args, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteRune(r)
			started = true
		}
	}
	if escaped || inSingle || inDouble {
		return nil, errors.New("unterminated quote or escape in command")
	}
	if started {
		args = append(args, cur.String())
	}
	return args, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func truncateRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	r := []rune(s)
	return string(r[:maxRunes])
}
