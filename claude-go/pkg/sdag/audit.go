package sdag

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	defaultAuditPageLimit = 100
	maxAuditPageLimit     = 500
)

var _ AuditSink = (*sqliteAuditStore)(nil)

type sqliteAuditStore struct {
	db *sql.DB
}

// NewSQLiteAuditStore opens (creating if needed) the read-only SQLite audit
// projection database at path. Pure-Go modernc.org/sqlite with WAL and a 5s
// busy_timeout; a single connection serializes writes.
func NewSQLiteAuditStore(path string) (AuditSink, error) {
	if path == "" {
		path = ":memory:"
	}
	dsn := path
	if path != ":memory:" && !strings.HasPrefix(dsn, "file:") {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("sdag audit: create db dir: %w", err)
			}
		}
	} else if path == ":memory:" {
		dsn = "file::memory:"
	}
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	dsn = dsn + sep + "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sdag audit: open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sdag audit: ping sqlite: %w", err)
	}
	if err := migrateAuditSchema(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &sqliteAuditStore{db: db}, nil
}

func migrateAuditSchema(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS sdag_attempts (
			id TEXT PRIMARY KEY,
			run_id TEXT NOT NULL,
			node_id TEXT NOT NULL DEFAULT '',
			iteration INTEGER NOT NULL DEFAULT 0,
			attempt INTEGER NOT NULL DEFAULT 0,
			turn_key TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT '',
			rendered_prompt TEXT NOT NULL DEFAULT '',
			output_text TEXT NOT NULL DEFAULT '',
			gate_results_json TEXT NOT NULL DEFAULT '[]',
			tokens INTEGER NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL DEFAULT '',
			finished_at TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sdag_attempts_run ON sdag_attempts(run_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sdag_attempts_run_node ON sdag_attempts(run_id, node_id)`,

		`CREATE TABLE IF NOT EXISTS sdag_events_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id TEXT NOT NULL UNIQUE,
			run_id TEXT NOT NULL,
			type TEXT NOT NULL DEFAULT '',
			node_id TEXT NOT NULL DEFAULT '',
			from_status TEXT NOT NULL DEFAULT '',
			to_status TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL DEFAULT '',
			payload_json TEXT NOT NULL DEFAULT '{}',
			created_at TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sdag_events_log_run_id ON sdag_events_log(run_id, id)`,

		`CREATE TABLE IF NOT EXISTS sdag_decisions (
			decision_id TEXT PRIMARY KEY,
			run_id TEXT NOT NULL,
			node_id TEXT NOT NULL DEFAULT '',
			reason TEXT NOT NULL DEFAULT '',
			question TEXT NOT NULL DEFAULT '',
			options_json TEXT NOT NULL DEFAULT '[]',
			status TEXT NOT NULL DEFAULT '',
			selected_option TEXT NOT NULL DEFAULT '',
			answer_note TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL DEFAULT '',
			answered_at TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sdag_decisions_run ON sdag_decisions(run_id)`,
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("sdag audit: migrate schema: %w", err)
		}
	}
	return nil
}

func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func newAttemptID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("att-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func auditLimit(limit int) int {
	if limit <= 0 {
		return defaultAuditPageLimit
	}
	if limit > maxAuditPageLimit {
		return maxAuditPageLimit
	}
	return limit
}

func (s *sqliteAuditStore) AppendAttempt(rec AttemptRecord) error {
	if rec.ID == "" {
		rec.ID = newAttemptID()
	}
	if rec.GateResultsJSON == "" {
		rec.GateResultsJSON = "[]"
	}
	if rec.CreatedAt == "" {
		rec.CreatedAt = nowRFC3339()
	}
	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO sdag_attempts
		 (id, run_id, node_id, iteration, attempt, turn_key, session_id, status, rendered_prompt, output_text, gate_results_json, tokens, error, created_at, finished_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.ID, rec.RunID, rec.NodeID, rec.Iteration, rec.Attempt, rec.TurnKey, rec.SessionID,
		rec.Status, rec.RenderedPrompt, rec.OutputText, rec.GateResultsJSON, rec.Tokens, rec.Error,
		rec.CreatedAt, rec.FinishedAt,
	)
	return err
}

func (s *sqliteAuditStore) UpdateAttemptStatus(id, status, outputText, gateResultsJSON string, tokens int64, errStr, finishedAt string) error {
	if gateResultsJSON == "" {
		gateResultsJSON = "[]"
	}
	_, err := s.db.Exec(
		`UPDATE sdag_attempts
		 SET status = ?, output_text = ?, gate_results_json = ?, tokens = ?, error = ?, finished_at = ?
		 WHERE id = ?`,
		status, outputText, gateResultsJSON, tokens, errStr, finishedAt, id,
	)
	return err
}

func (s *sqliteAuditStore) LogEvent(rec EventLogRecord) error {
	if rec.CreatedAt == "" {
		rec.CreatedAt = nowRFC3339()
	}
	_, err := s.db.Exec(
		`INSERT OR IGNORE INTO sdag_events_log
		 (event_id, run_id, type, node_id, from_status, to_status, summary, payload_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		rec.EventID, rec.RunID, rec.Type, rec.NodeID, rec.FromStatus, rec.ToStatus,
		rec.Summary, rec.PayloadJSON, rec.CreatedAt,
	)
	return err
}

func (s *sqliteAuditStore) UpsertDecision(rec DecisionRecord) error {
	if rec.OptionsJSON == "" {
		rec.OptionsJSON = "[]"
	}
	now := nowRFC3339()
	createdAt := rec.CreatedAt
	if createdAt == "" {
		createdAt = now
	}
	_, err := s.db.Exec(
		`INSERT INTO sdag_decisions
		 (decision_id, run_id, node_id, reason, question, options_json, status, selected_option, answer_note, created_at, updated_at, answered_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(decision_id) DO UPDATE SET
		   run_id = excluded.run_id,
		   node_id = excluded.node_id,
		   reason = excluded.reason,
		   question = excluded.question,
		   options_json = excluded.options_json,
		   status = excluded.status,
		   selected_option = excluded.selected_option,
		   answer_note = excluded.answer_note,
		   updated_at = excluded.updated_at,
		   answered_at = excluded.answered_at`,
		rec.ID, rec.RunID, rec.NodeID, rec.Reason, rec.Question, rec.OptionsJSON, rec.Status,
		rec.SelectedOption, rec.AnswerNote, createdAt, now, rec.AnsweredAt,
	)
	return err
}

func (s *sqliteAuditStore) ListEvents(runID string, limit int, beforeID int64) ([]EventLogRecord, error) {
	q := `SELECT id, event_id, run_id, type, COALESCE(node_id,''), COALESCE(from_status,''), COALESCE(to_status,''), COALESCE(summary,''), COALESCE(payload_json,''), COALESCE(created_at,'')
	      FROM sdag_events_log WHERE run_id = ?`
	args := []any{runID}
	if beforeID > 0 {
		q += ` AND id < ?`
		args = append(args, beforeID)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, auditLimit(limit))

	rows, err := s.db.QueryContext(context.Background(), q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]EventLogRecord, 0)
	for rows.Next() {
		var r EventLogRecord
		if err := rows.Scan(&r.ID, &r.EventID, &r.RunID, &r.Type, &r.NodeID, &r.FromStatus, &r.ToStatus, &r.Summary, &r.PayloadJSON, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

const attemptSelectCols = `id, run_id, COALESCE(node_id,''), iteration, attempt, COALESCE(turn_key,''), COALESCE(session_id,''), COALESCE(status,''), COALESCE(rendered_prompt,''), COALESCE(output_text,''), COALESCE(gate_results_json,'[]'), tokens, COALESCE(error,''), COALESCE(created_at,''), COALESCE(finished_at,'')`

func scanAttempt(sc interface{ Scan(...any) error }) (AttemptRecord, error) {
	var r AttemptRecord
	err := sc.Scan(&r.ID, &r.RunID, &r.NodeID, &r.Iteration, &r.Attempt, &r.TurnKey, &r.SessionID,
		&r.Status, &r.RenderedPrompt, &r.OutputText, &r.GateResultsJSON, &r.Tokens, &r.Error, &r.CreatedAt, &r.FinishedAt)
	return r, err
}

func (s *sqliteAuditStore) ListAttempts(runID, nodeID string, limit int) ([]AttemptRecord, error) {
	q := `SELECT ` + attemptSelectCols + ` FROM sdag_attempts WHERE run_id = ?`
	args := []any{runID}
	if nodeID != "" {
		q += ` AND node_id = ?`
		args = append(args, nodeID)
	}
	q += ` ORDER BY rowid DESC LIMIT ?`
	args = append(args, auditLimit(limit))

	rows, err := s.db.QueryContext(context.Background(), q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]AttemptRecord, 0)
	for rows.Next() {
		r, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *sqliteAuditStore) ListDecisions(runID string) ([]DecisionRecord, error) {
	rows, err := s.db.Query(
		`SELECT decision_id, run_id, COALESCE(node_id,''), COALESCE(reason,''), COALESCE(question,''), COALESCE(options_json,'[]'), COALESCE(status,''), COALESCE(selected_option,''), COALESCE(answer_note,''), COALESCE(created_at,''), COALESCE(answered_at,'')
		 FROM sdag_decisions WHERE run_id = ? ORDER BY created_at ASC, rowid ASC`,
		runID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]DecisionRecord, 0)
	for rows.Next() {
		var r DecisionRecord
		if err := rows.Scan(&r.ID, &r.RunID, &r.NodeID, &r.Reason, &r.Question, &r.OptionsJSON, &r.Status, &r.SelectedOption, &r.AnswerNote, &r.CreatedAt, &r.AnsweredAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *sqliteAuditStore) Close() error {
	return s.db.Close()
}
