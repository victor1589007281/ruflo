package botstore

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

const runCols = `id, user_id, subject_key, session_id, host_run_id, parent_run_id, state, prompt, reply, error, model_alias, attempt, fence_token, lease_owner, lease_until, result_card_json, input_tokens, output_tokens, created_at, started_at, finished_at, updated_at, cancel_reason, cancel_source, budget_json`

// runColumnNames 是 runCols 的结构化形式，INSERT/UPDATE/UPSERT 的占位符与 SET 列表全部由它生成，
// 从根上杜绝 CS-11 M4 类「列数、Scan 目标与 ? 个数漂移」问题。
var runColumnNames = []string{
	"id", "user_id", "subject_key", "session_id", "host_run_id", "parent_run_id", "state",
	"prompt", "reply", "error", "model_alias", "attempt", "fence_token", "lease_owner",
	"lease_until", "result_card_json", "input_tokens", "output_tokens", "created_at",
	"started_at", "finished_at", "updated_at",
	"cancel_reason", "cancel_source", "budget_json",
}

var (
	runInsertSQL = buildRunInsertSQL()
	runUpsertSQL = buildRunUpsertSQL()
	runUpdateSQL = buildRunUpdateSQL()
	runUpdateIdx = buildRunUpdateIdx()
)

func buildPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "?"
	}
	return strings.Join(parts, ",")
}

func buildRunInsertSQL() string {
	return `INSERT INTO runs (` + strings.Join(runColumnNames, ", ") + `) VALUES (` + buildPlaceholders(len(runColumnNames)) + `)`
}

func buildRunUpsertSQL() string {
	sets := make([]string, 0, len(runColumnNames))
	for _, c := range runColumnNames {
		if c == "id" {
			continue
		}
		sets = append(sets, c+"=excluded."+c)
	}
	return buildRunInsertSQL() + ` ON CONFLICT(id) DO UPDATE SET ` + strings.Join(sets, ", ")
}

func buildRunUpdateIdx() []int {
	skip := map[string]bool{"id": true, "user_id": true, "created_at": true}
	idx := make([]int, 0, len(runColumnNames))
	for i, c := range runColumnNames {
		if !skip[c] {
			idx = append(idx, i)
		}
	}
	return idx
}

func buildRunUpdateSQL() string {
	sets := make([]string, 0, len(runUpdateIdx))
	for _, i := range runUpdateIdx {
		sets = append(sets, runColumnNames[i]+"=?")
	}
	return `UPDATE runs SET ` + strings.Join(sets, ", ") + ` WHERE user_id=? AND id=?`
}

func runValues(r *botcontract.Run) []any {
	return []any{
		r.ID, r.UserID, r.SubjectKey, r.SessionID, r.HostRunID, r.ParentRunID,
		r.State, r.Prompt, r.Reply, r.Error, r.ModelAlias, r.Attempt, r.FenceToken,
		r.LeaseOwner, r.LeaseUntil, resultCardJSON(r.ResultCard), r.InputTokens, r.OutputTokens,
		r.CreatedAt, r.StartedAt, r.FinishedAt, r.UpdatedAt,
		r.CancelReason, r.CancelSource, r.BudgetJSON,
	}
}

func scanRun(s rowScanner) (botcontract.Run, error) {
	var r botcontract.Run
	var rcJSON string
	var cancelReason, cancelSource, budgetJSON sql.NullString
	err := s.Scan(&r.ID, &r.UserID, &r.SubjectKey, &r.SessionID, &r.HostRunID, &r.ParentRunID,
		&r.State, &r.Prompt, &r.Reply, &r.Error, &r.ModelAlias, &r.Attempt, &r.FenceToken,
		&r.LeaseOwner, &r.LeaseUntil, &rcJSON, &r.InputTokens, &r.OutputTokens,
		&r.CreatedAt, &r.StartedAt, &r.FinishedAt, &r.UpdatedAt,
		&cancelReason, &cancelSource, &budgetJSON)
	if err != nil {
		return botcontract.Run{}, err
	}
	rc, err := parseResultCard(rcJSON)
	if err != nil {
		return botcontract.Run{}, err
	}
	r.ResultCard = rc
	r.CancelReason = cancelReason.String
	r.CancelSource = cancelSource.String
	r.BudgetJSON = budgetJSON.String
	return r, nil
}

func getRunTx(ctx context.Context, q dbQuerier, userID, id string) (*botcontract.Run, error) {
	row := q.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE user_id = ? AND id = ?`, userID, id)
	r, err := scanRun(row)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return &r, nil
}

func insertRunRowTx(ctx context.Context, q dbQuerier, r *botcontract.Run) error {
	_, err := q.ExecContext(ctx, runInsertSQL, runValues(r)...)
	return err
}

func updateRunRowTx(ctx context.Context, q dbQuerier, r *botcontract.Run) error {
	all := runValues(r)
	args := make([]any, 0, len(runUpdateIdx)+2)
	for _, i := range runUpdateIdx {
		args = append(args, all[i])
	}
	args = append(args, r.UserID, r.ID)
	_, err := q.ExecContext(ctx, runUpdateSQL, args...)
	return err
}

func emitRunUpdatedTx(t *Tx, r *botcontract.Run) error {
	_, err := t.event(r.UserID, botcontract.EventRunUpdated, r.ID, r)
	return err
}

// CreateRun inserts a new run and emits run.updated. Defaults: ID ("run_..."),
// State=queued, FenceToken=1, CreatedAt/UpdatedAt=now when empty. Populated fields
// (ID, State, timestamps, etc.) are written back to *r.
func (s *Store) CreateRun(ctx context.Context, userID string, r *botcontract.Run) error {
	if r == nil {
		return botcontract.ErrInvalidInput
	}
	return s.MutateTx(ctx, userID, func(t *Tx) error {
		r.UserID = userID
		if r.ID == "" {
			r.ID = newID("run")
		}
		if r.State == "" {
			r.State = botcontract.RunStateQueued
		}
		if r.Attempt == 0 {
			r.Attempt = 1
		}
		if r.FenceToken == 0 {
			r.FenceToken = 1
		}
		now := nowISO()
		if r.CreatedAt == "" {
			r.CreatedAt = now
		}
		r.UpdatedAt = now
		if err := insertRunRowTx(ctx, t.conn, r); err != nil {
			return err
		}
		return emitRunUpdatedTx(t, r)
	})
}

// UpsertRun inserts or fully updates a run row inside the current transaction and
// emits run.updated. Suitable for updating fence_token, lease_owner, lease_until
// or any run fields inside MutateTx without touching s.db.
func (t *Tx) UpsertRun(r *botcontract.Run) error {
	if r == nil {
		return botcontract.ErrInvalidInput
	}
	ctx := t.ctx
	if r.UserID == "" {
		r.UserID = t.userID
	}
	if r.ID == "" {
		r.ID = newID("run")
	}
	cur, err := getRunTx(ctx, t.conn, r.UserID, r.ID)
	if err != nil && err != botcontract.ErrNotFound {
		return err
	}
	now := nowISO()
	if cur != nil {
		if r.CreatedAt == "" {
			r.CreatedAt = cur.CreatedAt
		}
	} else {
		if r.CreatedAt == "" {
			r.CreatedAt = now
		}
		if r.State == "" {
			r.State = botcontract.RunStateQueued
		}
	}
	if r.Attempt == 0 {
		r.Attempt = 1
	}
	if r.FenceToken == 0 {
		r.FenceToken = 1
	}
	r.UpdatedAt = now

	_, err = t.conn.ExecContext(ctx, runUpsertSQL, runValues(r)...)
	if err != nil {
		return err
	}
	return emitRunUpdatedTx(t, r)
}

// UpdateRunState performs an atomic state transition on a run. When fromState is
// non-empty, it updates only if current state == fromState and returns (true, nil);
// on mismatch it returns (false, nil) without writing or emitting an event.
// 签名保持与历史 contract 完全一致；进入 completed 时自动清空 cancel_reason/cancel_source。
func (s *Store) UpdateRunState(ctx context.Context, userID, id, fromState, toState, reply, errText string) (bool, error) {
	return s.transitionRunState(ctx, userID, id, fromState, toState, reply, errText, nil, nil)
}

// TransitionRunTerminal 携带取消/超时原因执行终态 CAS（供 botruntime 归因写回）。
// toState 为 completed 时强制清空 cancel_reason/cancel_source（§3.3.1 NULL 边界）。
func (s *Store) TransitionRunTerminal(ctx context.Context, userID, id, fromState, toState, reply, errText, cancelReason, cancelSource string) (bool, error) {
	return s.transitionRunState(ctx, userID, id, fromState, toState, reply, errText, &cancelReason, &cancelSource)
}

func (s *Store) transitionRunState(ctx context.Context, userID, id, fromState, toState, reply, errText string, cancelReason, cancelSource *string) (bool, error) {
	changed := false
	err := s.MutateTx(ctx, userID, func(t *Tx) error {
		cur, err := getRunTx(ctx, t.conn, userID, id)
		if err != nil {
			return err
		}
		if fromState != "" && cur.State != fromState {
			changed = false
			return nil
		}
		upd := *cur
		now := nowISO()
		upd.State = toState
		upd.Reply = reply
		upd.Error = errText
		if toState == botcontract.RunStateRunning && upd.StartedAt == "" {
			upd.StartedAt = now
		}
		switch toState {
		case botcontract.RunStateCompleted, botcontract.RunStateFailed, botcontract.RunStateCancelled, botcontract.RunStateAmbiguous:
			upd.FinishedAt = now
		default:
			if cur.State != toState {
				upd.FinishedAt = ""
			}
		}
		if toState == botcontract.RunStateCompleted {
			upd.CancelReason = ""
			upd.CancelSource = ""
		} else if cancelReason != nil {
			upd.CancelReason = *cancelReason
			if cancelSource != nil {
				upd.CancelSource = *cancelSource
			}
		}
		upd.UpdatedAt = now
		if err := updateRunRowTx(ctx, t.conn, &upd); err != nil {
			return err
		}
		if err := emitRunUpdatedTx(t, &upd); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// TouchRunLease 仅原子更新 running 状态的 runs.lease_until / updated_at，不读改写整行，
// 因此绝不会覆盖并发写入的 ResultCard / Reply，也不会与桥接工具写库竞争。
func (s *Store) TouchRunLease(ctx context.Context, userID, id string, leaseUntil time.Time) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE runs SET lease_until=?, updated_at=? WHERE user_id=? AND id=? AND state=?`,
		leaseUntil.UTC().Format(time.RFC3339Nano), nowISO(), userID, id, botcontract.RunStateRunning)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// UpdateRun applies non-nil RunPatch fields atomically and emits run.updated.
func (s *Store) UpdateRun(ctx context.Context, userID, id string, patch botcontract.RunPatch) (*botcontract.Run, error) {
	var out *botcontract.Run
	err := s.MutateTx(ctx, userID, func(t *Tx) error {
		cur, err := getRunTx(ctx, t.conn, userID, id)
		if err != nil {
			return err
		}
		upd := *cur
		if patch.HostRunID != nil {
			upd.HostRunID = *patch.HostRunID
		}
		if patch.SessionID != nil {
			upd.SessionID = *patch.SessionID
		}
		if patch.ResultCard != nil {
			upd.ResultCard = patch.ResultCard
		}
		if patch.InputTokens != nil {
			upd.InputTokens = *patch.InputTokens
		}
		if patch.OutputTokens != nil {
			upd.OutputTokens = *patch.OutputTokens
		}
		if patch.StartedAt != nil {
			upd.StartedAt = *patch.StartedAt
		}
		if patch.FinishedAt != nil {
			upd.FinishedAt = *patch.FinishedAt
		}
		if patch.CancelReason != nil {
			upd.CancelReason = *patch.CancelReason
		}
		if patch.CancelSource != nil {
			upd.CancelSource = *patch.CancelSource
		}
		if patch.BudgetJSON != nil {
			upd.BudgetJSON = *patch.BudgetJSON
		}
		if upd.State == botcontract.RunStateCompleted {
			upd.CancelReason = ""
			upd.CancelSource = ""
		}
		upd.UpdatedAt = nowISO()
		if err := updateRunRowTx(ctx, t.conn, &upd); err != nil {
			return err
		}
		if err := emitRunUpdatedTx(t, &upd); err != nil {
			return err
		}
		out = &upd
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// GetRun returns a run by user and id (ErrNotFound if absent).
func (s *Store) GetRun(ctx context.Context, userID, id string) (*botcontract.Run, error) {
	return getRunTx(ctx, s.db, userID, id)
}

// ListRuns lists runs for userID, optionally filtered by subjectKey ("" = all) and
// states (empty = all). Returns newest first (created_at DESC) up to limit (<=0 -> 50).
func (s *Store) ListRuns(ctx context.Context, userID, subjectKey string, states []string, limit int) ([]botcontract.Run, error) {
	if limit <= 0 {
		limit = 50
	}
	query := `SELECT ` + runCols + ` FROM runs WHERE user_id = ?`
	args := []any{userID}
	if subjectKey != "" {
		query += ` AND subject_key = ?`
		args = append(args, subjectKey)
	}
	if len(states) > 0 {
		cond, condArgs := inClause("state", states)
		query += ` AND ` + cond
		args = append(args, condArgs...)
	}
	query += ` ORDER BY created_at DESC, rowid DESC LIMIT ?`
	args = append(args, limit)
	return queryRuns(ctx, s.db, query, args...)
}

func queryRuns(ctx context.Context, q dbQuerier, query string, args ...any) ([]botcontract.Run, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []botcontract.Run{}
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListActiveRuns returns runs in queued or running state for userID, oldest first.
func (s *Store) ListActiveRuns(ctx context.Context, userID string) ([]botcontract.Run, error) {
	return queryRuns(ctx, s.db, `SELECT `+runCols+` FROM runs WHERE user_id = ? AND state IN ('queued','running') ORDER BY created_at ASC, rowid ASC`, userID)
}

// ActiveRunBySession returns the newest queued/running run for sessionID, or ErrNotFound.
func (s *Store) ActiveRunBySession(ctx context.Context, userID, sessionID string) (*botcontract.Run, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+runCols+` FROM runs WHERE user_id = ? AND session_id = ? AND state IN ('queued','running') ORDER BY created_at DESC, rowid DESC LIMIT 1`,
		userID, sessionID)
	r, err := scanRun(row)
	if err != nil {
		return nil, wrapNotFound(err)
	}
	return &r, nil
}

const runInputCols = `id, run_id, session_id, subject_key, user_id, kind, text, disposition, state, created_at, consumed_at`

func scanRunInput(s rowScanner) (botcontract.RunInput, error) {
	var in botcontract.RunInput
	err := s.Scan(&in.ID, &in.RunID, &in.SessionID, &in.SubjectKey, &in.UserID,
		&in.Kind, &in.Text, &in.Disposition, &in.State, &in.CreatedAt, &in.ConsumedAt)
	return in, err
}

// EnqueueRunInput enqueues a steering/supplement input in state='queued' (unless set).
func (s *Store) EnqueueRunInput(ctx context.Context, userID string, in *botcontract.RunInput) error {
	if in == nil {
		return botcontract.ErrInvalidInput
	}
	return s.MutateTx(ctx, userID, func(t *Tx) error {
		in.UserID = userID
		if in.ID == "" {
			in.ID = newID("ri")
		}
		if in.State == "" {
			in.State = "queued"
		}
		if in.CreatedAt == "" {
			in.CreatedAt = nowISO()
		}
		_, err := t.conn.ExecContext(ctx,
			`INSERT INTO run_inputs (`+runInputCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			in.ID, in.RunID, in.SessionID, in.SubjectKey, in.UserID, in.Kind, in.Text, in.Disposition, in.State, in.CreatedAt, in.ConsumedAt)
		return err
	})
}

// ConsumeRunInputs atomically transitions all queued run_inputs for (userID, sessionID)
// to consumed and returns them in created_at order. Second concurrent call sees none.
func (s *Store) ConsumeRunInputs(ctx context.Context, userID, sessionID string) ([]botcontract.RunInput, error) {
	out := []botcontract.RunInput{}
	err := s.MutateTx(ctx, userID, func(t *Tx) error {
		rows, err := t.conn.QueryContext(ctx,
			`SELECT `+runInputCols+` FROM run_inputs WHERE user_id = ? AND session_id = ? AND state = 'queued' ORDER BY created_at ASC, rowid ASC`,
			userID, sessionID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			in, err := scanRunInput(rows)
			if err != nil {
				return err
			}
			out = append(out, in)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		if len(out) == 0 {
			return nil
		}
		now := nowISO()
		if _, err := t.conn.ExecContext(ctx,
			`UPDATE run_inputs SET state='consumed', consumed_at=? WHERE user_id=? AND session_id=? AND state='queued'`,
			now, userID, sessionID); err != nil {
			return err
		}
		for i := range out {
			out[i].State = "consumed"
			out[i].ConsumedAt = now
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListRunInputs lists run_inputs for userID, optionally filtered by sessionID and state
// (empty strings mean no filter), ordered by created_at ascending.
func (s *Store) ListRunInputs(ctx context.Context, userID, sessionID, state string) ([]botcontract.RunInput, error) {
	query := `SELECT ` + runInputCols + ` FROM run_inputs WHERE user_id = ?`
	args := []any{userID}
	if sessionID != "" {
		query += ` AND session_id = ?`
		args = append(args, sessionID)
	}
	if state != "" {
		query += ` AND state = ?`
		args = append(args, state)
	}
	query += ` ORDER BY created_at ASC, rowid ASC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []botcontract.RunInput{}
	for rows.Next() {
		in, err := scanRunInput(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, rows.Err()
}
