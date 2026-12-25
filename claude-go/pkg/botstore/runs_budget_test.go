package botstore

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestRunBudgetAndCancelRoundTrip(t *testing.T) {
	ctx := context.Background()
	st, err := Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	const uid = "u-budget"
	r := &botcontract.Run{
		ID:           "run-b1",
		SubjectKey:   "subj1",
		SessionID:    "sess1",
		State:        botcontract.RunStateRunning,
		Prompt:       "do work",
		CancelReason: "turn_timeout",
		CancelSource: "schedule",
		BudgetJSON:   `{"schemaVersion":1,"source":"schedule_policy"}`,
	}
	if err := st.CreateRun(ctx, uid, r); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}
	got, err := st.GetRun(ctx, uid, r.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if got.CancelReason != "turn_timeout" || got.CancelSource != "schedule" || got.BudgetJSON == "" {
		t.Fatalf("CreateRun roundtrip mismatch: %+v", got)
	}
	lst, err := st.ListRuns(ctx, uid, "subj1", nil, 10)
	if err != nil || len(lst) != 1 || lst[0].CancelReason != "turn_timeout" {
		t.Fatalf("ListRuns roundtrip: %v %+v", err, lst)
	}
	if act, err := st.ListActiveRuns(ctx, uid); err != nil || len(act) != 1 || act[0].BudgetJSON != r.BudgetJSON {
		t.Fatalf("ListActiveRuns roundtrip: %v %+v", err, act)
	}
	if act, err := st.ActiveRunBySession(ctx, uid, "sess1"); err != nil || act.CancelSource != "schedule" {
		t.Fatalf("ActiveRunBySession roundtrip: %v %+v", err, act)
	}
	if _, _, err := st.Bootstrap(ctx, uid); err != nil {
		t.Fatalf("Bootstrap scanRun: %v", err)
	}

	// UpdateRun with RunPatch new fields.
	cr, cs, bj := "user_cancel", "user", `{"schemaVersion":1,"maxTurns":{"mode":"unlimited"}}`
	if _, err := st.UpdateRun(ctx, uid, r.ID, botcontract.RunPatch{
		CancelReason: &cr, CancelSource: &cs, BudgetJSON: &bj,
	}); err != nil {
		t.Fatalf("UpdateRun: %v", err)
	}
	got, _ = st.GetRun(ctx, uid, r.ID)
	if got.CancelReason != "user_cancel" || got.CancelSource != "user" || got.BudgetJSON != bj {
		t.Fatalf("UpdateRun patch mismatch: %+v", got)
	}

	// UpdateRunState preserves reason on non-completed states and clears on completed.
	if _, err := st.UpdateRunState(ctx, uid, r.ID, botcontract.RunStateRunning, botcontract.RunStateFailed, "", "boom"); err != nil {
		t.Fatalf("UpdateRunState failed: %v", err)
	}
	got, _ = st.GetRun(ctx, uid, r.ID)
	if got.CancelReason != "user_cancel" || got.CancelSource != "user" {
		t.Fatalf("failed should keep reason when not explicitly replaced: %+v", got)
	}
	// TransitionRunTerminal explicit write + completed clears.
	if ok, err := st.TransitionRunTerminal(ctx, uid, r.ID, botcontract.RunStateFailed, botcontract.RunStateCancelled, "", "ctx", "shutdown_drain", "drain_handler"); err != nil || !ok {
		t.Fatalf("TransitionRunTerminal: ok=%v err=%v", ok, err)
	}
	got, _ = st.GetRun(ctx, uid, r.ID)
	if got.CancelReason != "shutdown_drain" || got.CancelSource != "drain_handler" || got.State != botcontract.RunStateCancelled {
		t.Fatalf("TransitionRunTerminal mismatch: %+v", got)
	}
	if ok, err := st.TransitionRunTerminal(ctx, uid, r.ID, botcontract.RunStateCancelled, botcontract.RunStateCompleted, "done", "", "user_cancel", "user"); err != nil || !ok {
		t.Fatalf("TransitionRunTerminal completed: ok=%v err=%v", ok, err)
	}
	got, _ = st.GetRun(ctx, uid, r.ID)
	if got.CancelReason != "" || got.CancelSource != "" {
		t.Fatalf("completed must clear cancel reason/source: %+v", got)
	}
	if ok, err := st.TransitionRunTerminal(ctx, uid, r.ID, botcontract.RunStateFailed, botcontract.RunStateCompleted, "done", "", "user_cancel", "user"); err == nil && ok {
		// fromState mismatch path already covered above; ensure no accidental write on wrong fromState.
		t.Fatalf("unexpected CAS transition from wrong fromState")
	}

	// UpsertRun (INSERT + ON CONFLICT DO UPDATE SET) with 25 columns.
	up := &botcontract.Run{
		ID: "run-upsert", SubjectKey: "subj2", SessionID: "sess2",
		State: botcontract.RunStateRunning, CancelReason: "wall_timeout", CancelSource: "review_budget", BudgetJSON: `{"k":1}`,
	}
	if err := st.MutateTx(ctx, uid, func(tx *Tx) error { return tx.UpsertRun(up) }); err != nil {
		t.Fatalf("UpsertRun insert: %v", err)
	}
	up.CancelReason = "max_turns"
	up.CancelSource = "engine"
	up.BudgetJSON = `{"k":2}`
	if err := st.MutateTx(ctx, uid, func(tx *Tx) error { return tx.UpsertRun(up) }); err != nil {
		t.Fatalf("UpsertRun conflict: %v", err)
	}
	gotUp, err := st.GetRun(ctx, uid, "run-upsert")
	if err != nil || gotUp.CancelReason != "max_turns" || gotUp.CancelSource != "engine" || gotUp.BudgetJSON != `{"k":2}` {
		t.Fatalf("UpsertRun roundtrip mismatch: %+v err=%v", gotUp, err)
	}

	// TouchRunLease updates only lease_until/updated_at and only for running rows.
	until := time.Now().UTC().Add(10 * time.Minute)
	if ok, err := st.TouchRunLease(ctx, uid, "run-upsert", until); err != nil || !ok {
		t.Fatalf("TouchRunLease running: ok=%v err=%v", ok, err)
	}
	touched, _ := st.GetRun(ctx, uid, "run-upsert")
	if touched.LeaseUntil == "" || touched.CancelReason != "max_turns" || touched.BudgetJSON != `{"k":2}` {
		t.Fatalf("TouchRunLease must not clobber reason/budget: %+v", touched)
	}
	if ok, err := st.TouchRunLease(ctx, uid, r.ID, until); err != nil || ok {
		t.Fatalf("TouchRunLease on non-running should be no-op: ok=%v err=%v", ok, err)
	}

	// NULL row compatibility (e.g. pre-existing / external writer with NULL columns).

	// Baseline 22-column explicit INSERT from an old binary still works.
	_, err = st.db.ExecContext(ctx, `INSERT INTO runs (id, user_id, subject_key, session_id, host_run_id, parent_run_id, state, prompt, reply, error, model_alias, attempt, fence_token, lease_owner, lease_until, result_card_json, input_tokens, output_tokens, created_at, started_at, finished_at, updated_at)
		VALUES ('run-old22', ?, 's', 'sess-old', '', '', 'queued', 'p', '', '', '', 1, 1, '', '', '', 0, 0, ?, '', '', ?)`, uid, nowISO(), nowISO())
	if err != nil {
		t.Fatalf("baseline 22-col insert: %v", err)
	}
	oldRow, err := st.GetRun(ctx, uid, "run-old22")
	if err != nil || oldRow.CancelReason != "" || oldRow.BudgetJSON != "" {
		t.Fatalf("22-col row read: %+v err=%v", oldRow, err)
	}

	// Simulate external/webapp table with nullable cancel columns returning NULLs to scanRun.
	var colsNoTail []string
	for _, c := range runColumnNames[:22] {
		colsNoTail = append(colsNoTail, c)
	}
	_, err = st.db.ExecContext(ctx, `CREATE VIEW runs_nullable_view AS SELECT `+strings.Join(colsNoTail, ", ")+`,
		NULL AS cancel_reason, NULL AS cancel_source, NULL AS budget_json FROM runs WHERE id = 'run-old22'`)
	if err != nil {
		t.Fatalf("create view: %v", err)
	}
	legacyNulls, err := queryRuns(ctx, st.db, `SELECT `+runCols+` FROM runs_nullable_view`)
	if err != nil || len(legacyNulls) != 1 {
		t.Fatalf("query nullable view: %v len=%d", err, len(legacyNulls))
	}
	legacyNull := legacyNulls[0]
	if legacyNull.CancelReason != "" || legacyNull.CancelSource != "" || legacyNull.BudgetJSON != "" {
		t.Fatalf("NULL row should map to zero strings: %+v", legacyNull)
	}
}

func TestRunsMigrationOnPreExistingDB(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy-bot.db")

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `CREATE TABLE runs (
		id TEXT PRIMARY KEY,
		user_id TEXT NOT NULL,
		subject_key TEXT NOT NULL DEFAULT '',
		session_id TEXT NOT NULL DEFAULT '',
		host_run_id TEXT NOT NULL DEFAULT '',
		parent_run_id TEXT NOT NULL DEFAULT '',
		state TEXT NOT NULL DEFAULT 'queued',
		prompt TEXT NOT NULL DEFAULT '',
		reply TEXT NOT NULL DEFAULT '',
		error TEXT NOT NULL DEFAULT '',
		model_alias TEXT NOT NULL DEFAULT '',
		attempt INTEGER NOT NULL DEFAULT 1,
		fence_token INTEGER NOT NULL DEFAULT 1,
		lease_owner TEXT NOT NULL DEFAULT '',
		lease_until TEXT NOT NULL DEFAULT '',
		result_card_json TEXT NOT NULL DEFAULT '',
		input_tokens INTEGER NOT NULL DEFAULT 0,
		output_tokens INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL,
		started_at TEXT NOT NULL DEFAULT '',
		finished_at TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL
	)`)
	if err != nil {
		t.Fatalf("legacy create runs: %v", err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO runs (id, user_id, state, created_at, updated_at) VALUES ('r-legacy', 'u1', 'running', '2026-12-25T00:00:00Z', '2026-12-25T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrated: %v", err)
	}
	got, err := st.GetRun(ctx, "u1", "r-legacy")
	if err != nil {
		t.Fatalf("GetRun after migration: %v", err)
	}
	if got.CancelReason != "" || got.CancelSource != "" || got.BudgetJSON != "" || got.State != botcontract.RunStateRunning {
		t.Fatalf("legacy row after migration: %+v", got)
	}
	st.Close()

	// Reopen must be idempotent.
	st2, err := Open(path)
	if err != nil {
		t.Fatalf("second Open idempotent: %v", err)
	}
	defer st2.Close()
	rows, err := st2.db.QueryContext(ctx, `PRAGMA table_info(runs)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var cid, nn, pk int
		var name, ctype string
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &nn, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(name, "cancel_") || name == "budget_json" {
			counts[name]++
		}
	}
	for _, col := range []string{"cancel_reason", "cancel_source", "budget_json"} {
		if counts[col] != 1 {
			t.Fatalf("column %s count = %d, want 1", col, counts[col])
		}
	}
}
