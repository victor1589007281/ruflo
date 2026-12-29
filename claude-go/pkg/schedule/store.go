package schedule

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"

	_ "modernc.org/sqlite"
)

// Fixed-width 9-digit UTC fractional seconds keeps lexicographic order identical
// to chronological order while remaining valid RFC3339Nano.
const dbTimeLayout = "2006-01-02T15:04:05.000000000Z"

func formatDBTime(t time.Time) string { return t.UTC().Format(dbTimeLayout) }

func formatJSONTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func nullTimeDB(s string) any {
	if s == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return s
	}
	return formatDBTime(t)
}

func parseDBTime(s string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, s)
}

func dbTimeToJSON(ns sql.NullString) string {
	if !ns.Valid || ns.String == "" {
		return ""
	}
	t, err := parseDBTime(ns.String)
	if err != nil {
		return ""
	}
	return formatJSONTime(t)
}

type dbQuerier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func openSQLite(dbPath string) (*sql.DB, error) {
	if dbPath == "" {
		dbPath = ":memory:"
	}
	dsn := dbPath
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	if dbPath != ":memory:" && !strings.HasPrefix(dsn, "file:") {
		if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create schedule db dir: %w", err)
			}
		}
	}
	// 纯 Go modernc.org/sqlite（与 botstore 一致），支持 CGO_ENABLED=0 的控制面镜像。
	dsn = dsn + sep + "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// A single connection serializes short metadata transactions and makes
	// :memory: databases connection-safe with no SQLITE_BUSY surprises.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("open schedule sqlite: %w", err)
	}
	if err := migrateSchema(context.Background(), db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func migrateSchema(ctx context.Context, db *sql.DB) error {
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if version < 1 {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		stmts := []string{
			`CREATE TABLE IF NOT EXISTS scheduled_tasks (
				id TEXT PRIMARY KEY,
				external_id TEXT UNIQUE,
				name TEXT NOT NULL,
				enabled INTEGER NOT NULL DEFAULT 1,
				status TEXT NOT NULL DEFAULT 'active',
				cron TEXT NOT NULL DEFAULT '',
				timezone TEXT NOT NULL DEFAULT 'Asia/Shanghai',
				once INTEGER NOT NULL DEFAULT 0,
				run_at TEXT,
				next_run_at TEXT,
				last_run_key TEXT NOT NULL DEFAULT '',
				last_run_id TEXT NOT NULL DEFAULT '',
				last_run_at TEXT,
				last_status TEXT NOT NULL DEFAULT '',
				last_error TEXT NOT NULL DEFAULT '',
				target_json TEXT NOT NULL DEFAULT '{}',
				policy_json TEXT NOT NULL DEFAULT '{}',
				lease_owner TEXT,
				lease_until TEXT,
				overlap_policy TEXT NOT NULL DEFAULT 'skip',
				catch_up INTEGER NOT NULL DEFAULT 0,
				created_at TEXT NOT NULL,
				updated_at TEXT NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS task_runs (
				id TEXT PRIMARY KEY,
				task_id TEXT NOT NULL,
				run_key TEXT NOT NULL DEFAULT '',
				scheduled_for TEXT,
				started_at TEXT,
				finished_at TEXT,
				status TEXT NOT NULL,
				external_run_id TEXT NOT NULL DEFAULT '',
				subject_key TEXT NOT NULL DEFAULT '',
				session_id TEXT NOT NULL DEFAULT '',
				verdict TEXT NOT NULL DEFAULT '',
				summary TEXT NOT NULL DEFAULT '',
				report_markdown TEXT NOT NULL DEFAULT '',
				input_tokens INTEGER NOT NULL DEFAULT 0,
				output_tokens INTEGER NOT NULL DEFAULT 0,
				error TEXT NOT NULL DEFAULT '',
				cancel_reason TEXT NOT NULL DEFAULT '',
				cancel_source TEXT NOT NULL DEFAULT '',
				budget_json TEXT NOT NULL DEFAULT ''
			)`,
			`CREATE INDEX IF NOT EXISTS idx_scheduled_tasks_due ON scheduled_tasks(enabled, next_run_at)`,
			`CREATE INDEX IF NOT EXISTS idx_task_runs_task_started ON task_runs(task_id, started_at)`,
			`CREATE INDEX IF NOT EXISTS idx_task_runs_status ON task_runs(status)`,
			`PRAGMA user_version = 1`,
		}
		for _, s := range stmts {
			if _, err := tx.ExecContext(ctx, s); err != nil {
				return fmt.Errorf("schema migration v1: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	// 已存在 user_version=1 的库同样需要幂等补齐新增列；新库 CREATE 已含列，此处为 no-op。
	// 注意保持 user_version=1（服务契约测试断言为 1），升级 user_version 不属于本次变更。
	if err := ensureTaskRunColumns(ctx, db); err != nil {
		return err
	}
	return nil
}

var taskRunExtraColumns = []struct{ name, ddl string }{
	{"cancel_reason", `ALTER TABLE task_runs ADD COLUMN cancel_reason TEXT NOT NULL DEFAULT ''`},
	{"cancel_source", `ALTER TABLE task_runs ADD COLUMN cancel_source TEXT NOT NULL DEFAULT ''`},
	{"budget_json", `ALTER TABLE task_runs ADD COLUMN budget_json TEXT NOT NULL DEFAULT ''`},
}

func ensureTaskRunColumns(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(task_runs)`)
	if err != nil {
		return fmt.Errorf("pragma table_info(task_runs): %w", err)
	}
	have := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull int
		var dflt any
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	// SQLite SetMaxOpenConns(1) 下必须先关闭 rows，再在事务内执行 ALTER TABLE。
	if err := rows.Close(); err != nil {
		return err
	}
	for _, col := range taskRunExtraColumns {
		if !have[col.name] {
			if _, err := tx.ExecContext(ctx, col.ddl); err != nil {
				return fmt.Errorf("add column task_runs.%s: %w", col.name, err)
			}
		}
	}
	return tx.Commit()
}

const taskColumns = `id, COALESCE(external_id,''), name, enabled, status, cron, timezone, once,
	run_at, next_run_at, last_run_key, last_run_id, last_run_at, last_status, last_error,
	target_json, policy_json, overlap_policy, catch_up, created_at, updated_at`

func scanTask(row interface{ Scan(...any) error }) (Task, error) {
	var t Task
	var enabled, once, catchUp int
	var runAt, nextRun, lastRun sql.NullString
	var targetJSON, policyJSON string
	var createdAt, updatedAt string
	err := row.Scan(
		&t.ID, &t.ExternalID, &t.Name, &enabled, &t.Status, &t.Cron, &t.Timezone, &once,
		&runAt, &nextRun, &t.LastRunKey, &t.LastRunID, &lastRun, &t.LastStatus, &t.LastError,
		&targetJSON, &policyJSON, &t.OverlapPolicy, &catchUp, &createdAt, &updatedAt,
	)
	if err != nil {
		return t, err
	}
	t.Enabled = enabled != 0
	t.Once = once != 0
	t.CatchUp = catchUp != 0
	if err := json.Unmarshal([]byte(targetJSON), &t.Target); err != nil {
		return t, fmt.Errorf("decode target_json for %s: %w", t.ID, err)
	}
	if err := json.Unmarshal([]byte(policyJSON), &t.Policy); err != nil {
		return t, fmt.Errorf("decode policy_json for %s: %w", t.ID, err)
	}
	if t.Policy.Budget == nil {
		// 旧 policy_json 无 budget 字段：读取时按旧平铺规则迁移出契约视图，不改写旧平铺字段与 DB JSON。
		if b, berr := legacyPolicyBudget(t.Policy, t.Target.Kind); berr == nil {
			t.Policy.Budget = b
		}
	} else {
		// 历史落盘的 Budget：兼容归一旧平铺越界值（>上限 → unlimited）与零值边界；非法 mode/负数保留供严格校验报错。
		t.Policy.Budget = budget.SanitizeLegacyContract(t.Policy.Budget)
	}
	if t.Target.DigestGroup == nil {
		t.Target.DigestGroup = []string{}
	}
	if runAt.Valid && runAt.String != "" {
		if rt, err := parseDBTime(runAt.String); err == nil {
			s := formatJSONTime(rt)
			t.RunAt = &s
		}
	}
	t.NextRunAt = dbTimeToJSON(nextRun)
	t.LastRunAt = dbTimeToJSON(lastRun)
	if t.CreatedAt = dbTimeToJSON(sql.NullString{String: createdAt, Valid: createdAt != ""}); t.CreatedAt == "" {
		t.CreatedAt = createdAt
	}
	if t.UpdatedAt = dbTimeToJSON(sql.NullString{String: updatedAt, Valid: updatedAt != ""}); t.UpdatedAt == "" {
		t.UpdatedAt = updatedAt
	}
	loc, err := time.LoadLocation(t.Timezone)
	if err != nil {
		loc = time.UTC
	}
	if nextRun.Valid && nextRun.String != "" {
		if nt, err := parseDBTime(nextRun.String); err == nil {
			t.NextRunAtLocal = nt.In(loc).Format("2006-01-02 15:04") + " (" + t.Timezone + ")"
		}
	}
	return t, nil
}

func getTaskQ(ctx context.Context, q dbQuerier, id string) (*Task, error) {
	row := q.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM scheduled_tasks WHERE id = ?`, id)
	t, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func getTaskByExternalIDQ(ctx context.Context, q dbQuerier, externalID string) (*Task, error) {
	row := q.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM scheduled_tasks WHERE external_id = ?`, externalID)
	t, err := scanTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func externalIDParam(externalID string) any {
	if strings.TrimSpace(externalID) == "" {
		return nil
	}
	return externalID
}

type taskWriteParams struct {
	nextRunDB string // RFC3339 or "" -> NULL
	runAtDB   string
}

func insertTaskQ(ctx context.Context, q dbQuerier, t *Task, p taskWriteParams) error {
	tj, err := json.Marshal(t.Target)
	if err != nil {
		return err
	}
	pj, err := json.Marshal(t.Policy)
	if err != nil {
		return err
	}
	_, err = q.ExecContext(ctx, `INSERT INTO scheduled_tasks (
		id, external_id, name, enabled, status, cron, timezone, once, run_at, next_run_at,
		last_run_key, last_run_id, last_run_at, last_status, last_error, target_json, policy_json,
		lease_owner, lease_until, overlap_policy, catch_up, created_at, updated_at
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, externalIDParam(t.ExternalID), t.Name, boolInt(t.Enabled), t.Status, t.Cron, t.Timezone, boolInt(t.Once),
		nullTimeDB(p.runAtDB), nullTimeDB(p.nextRunDB),
		t.LastRunKey, t.LastRunID, nullTimeDB(t.LastRunAt), t.LastStatus, t.LastError, string(tj), string(pj),
		nil, nil, nonEmptyStr(t.OverlapPolicy, OverlapSkip), boolInt(t.CatchUp),
		formatDBTime(mustParseTime(t.CreatedAt)), formatDBTime(mustParseTime(t.UpdatedAt)),
	)
	return err
}

func updateTaskRowQ(ctx context.Context, q dbQuerier, t *Task, p taskWriteParams) error {
	tj, err := json.Marshal(t.Target)
	if err != nil {
		return err
	}
	pj, err := json.Marshal(t.Policy)
	if err != nil {
		return err
	}
	leaseOwner, leaseUntil := any(nil), any(nil)
	_, err = q.ExecContext(ctx, `UPDATE scheduled_tasks SET
		external_id=?, name=?, enabled=?, status=?, cron=?, timezone=?, once=?, run_at=?, next_run_at=?,
		last_run_key=?, last_run_id=?, last_run_at=?, last_status=?, last_error=?, target_json=?, policy_json=?,
		lease_owner=?, lease_until=?, overlap_policy=?, catch_up=?, updated_at=?
		WHERE id=?`,
		externalIDParam(t.ExternalID), t.Name, boolInt(t.Enabled), t.Status, t.Cron, t.Timezone, boolInt(t.Once),
		nullTimeDB(p.runAtDB), nullTimeDB(p.nextRunDB),
		t.LastRunKey, t.LastRunID, nullTimeDB(t.LastRunAt), t.LastStatus, t.LastError, string(tj), string(pj),
		leaseOwner, leaseUntil, nonEmptyStr(t.OverlapPolicy, OverlapSkip), boolInt(t.CatchUp),
		formatDBTime(mustParseTime(t.UpdatedAt)), t.ID,
	)
	return err
}

func listTasksQ(ctx context.Context, q dbQuerier, includeArchived bool) ([]Task, error) {
	query := `SELECT ` + taskColumns + ` FROM scheduled_tasks`
	if !includeArchived {
		query += ` WHERE status != 'archived'`
	}
	query += ` ORDER BY created_at DESC, id ASC`
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func listDueTasksQ(ctx context.Context, q dbQuerier, nowDB string, limit int) ([]Task, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := q.QueryContext(ctx, `SELECT `+taskColumns+` FROM scheduled_tasks
		WHERE enabled = 1 AND status = 'active' AND next_run_at IS NOT NULL AND next_run_at <= ?
		ORDER BY next_run_at ASC, id ASC LIMIT ?`, nowDB, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Task{}
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

const runColumns = `r.id, r.task_id, COALESCE(t.name,''), r.run_key,
	COALESCE(r.scheduled_for,''), COALESCE(r.started_at,''), COALESCE(r.finished_at,''),
	r.status, r.external_run_id, r.subject_key, r.session_id, r.verdict, r.summary,
	r.report_markdown, r.input_tokens, r.output_tokens, r.error,
	COALESCE(r.cancel_reason,''), COALESCE(r.cancel_source,''), COALESCE(r.budget_json,'')`

func scanRun(row interface{ Scan(...any) error }) (TaskRun, error) {
	var r TaskRun
	var sched, started, finished sql.NullString
	var cancelReason, cancelSource, budgetJSON sql.NullString
	err := row.Scan(
		&r.ID, &r.TaskID, &r.TaskName, &r.RunKey, &sched, &started, &finished,
		&r.Status, &r.ExternalRunID, &r.SubjectKey, &r.SessionID, &r.Verdict, &r.Summary,
		&r.ReportMarkdown, &r.InputTokens, &r.OutputTokens, &r.Error,
		&cancelReason, &cancelSource, &budgetJSON,
	)
	if err != nil {
		return r, err
	}
	r.CancelReason = cancelReason.String
	r.CancelSource = cancelSource.String
	r.BudgetJSON = budgetJSON.String
	r.ScheduledFor = dbTimeToJSON(sched)
	r.StartedAt = dbTimeToJSON(started)
	r.FinishedAt = dbTimeToJSON(finished)
	return r, nil
}

func getRunQ(ctx context.Context, q dbQuerier, runID string) (*TaskRun, error) {
	row := q.QueryRowContext(ctx, `SELECT `+runColumns+` FROM task_runs r LEFT JOIN scheduled_tasks t ON t.id = r.task_id WHERE r.id = ?`, runID)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func insertRunQ(ctx context.Context, q dbQuerier, r *TaskRun) error {
	_, err := q.ExecContext(ctx, `INSERT INTO task_runs (
		id, task_id, run_key, scheduled_for, started_at, finished_at, status, external_run_id,
		subject_key, session_id, verdict, summary, report_markdown, input_tokens, output_tokens, error,
		cancel_reason, cancel_source, budget_json
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.TaskID, r.RunKey, nullTimeDB(r.ScheduledFor), nullTimeDB(r.StartedAt), nullTimeDB(r.FinishedAt),
		r.Status, r.ExternalRunID, r.SubjectKey, r.SessionID, r.Verdict, r.Summary, r.ReportMarkdown,
		r.InputTokens, r.OutputTokens, r.Error, r.CancelReason, r.CancelSource, r.BudgetJSON,
	)
	return err
}

func updateRunResultQ(ctx context.Context, q dbQuerier, r *TaskRun) error {
	_, err := q.ExecContext(ctx, `UPDATE task_runs SET
		finished_at=?, status=?, external_run_id=?, subject_key=?, session_id=?, verdict=?, summary=?,
		report_markdown=?, input_tokens=?, output_tokens=?, error=?, cancel_reason=?, cancel_source=?, budget_json=?
		WHERE id=?`,
		nullTimeDB(r.FinishedAt), r.Status, r.ExternalRunID, r.SubjectKey, r.SessionID, r.Verdict, r.Summary,
		r.ReportMarkdown, r.InputTokens, r.OutputTokens, r.Error, r.CancelReason, r.CancelSource, r.BudgetJSON, r.ID,
	)
	return err
}

func listRunsQ(ctx context.Context, q dbQuerier, taskID string, limit int) ([]TaskRun, error) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 500 {
		limit = 500
	}
	rows, err := q.QueryContext(ctx, `SELECT `+runColumns+` FROM task_runs r LEFT JOIN scheduled_tasks t ON t.id = r.task_id
		WHERE r.task_id = ? ORDER BY r.started_at DESC, r.id DESC LIMIT ?`, taskID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TaskRun{}
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func countRunningRunsQ(ctx context.Context, q dbQuerier, taskID string) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_runs WHERE task_id = ? AND status = 'running'`, taskID).Scan(&n)
	return n, err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nonEmptyStr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func mustParseTime(s string) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	return time.Now().UTC()
}
