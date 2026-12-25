package botapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

const chatTurnTTL = 24 * time.Hour

const botChatTurnsDDL = `
CREATE TABLE IF NOT EXISTS bot_chat_turns (
    turn_id TEXT PRIMARY KEY,
    user_id TEXT NOT NULL DEFAULT '',
    run_id TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL DEFAULT 'queued',
    error TEXT NOT NULL DEFAULT '',
    partial INTEGER NOT NULL DEFAULT 0,
    reply TEXT NOT NULL DEFAULT '',
    partial_text TEXT NOT NULL DEFAULT '',
    user_seq INTEGER NOT NULL DEFAULT 0,
    max_seq INTEGER NOT NULL DEFAULT 0,
    started_at INTEGER NOT NULL DEFAULT 0,
    finished_at INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_bot_chat_turns_updated_at ON bot_chat_turns(updated_at);
`

type chatTurnRecord struct {
	TurnID      string
	UserID      string
	RunID       string
	State       string
	Error       string
	Partial     bool
	Reply       string
	PartialText string
	UserSeq     int64
	MaxSeq      int64
	StartedAt   int64
	FinishedAt  int64
	UpdatedAt   int64
}

func (s *Server) sideDBConn(ctx context.Context) (*sql.DB, error) {
	s.sideDBMu.Lock()
	defer s.sideDBMu.Unlock()
	if s.sideDB != nil {
		return s.sideDB, nil
	}
	dsn := s.store.Path() + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(1)
	cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := db.ExecContext(cctx, botChatTurnsDDL); err != nil {
		_ = db.Close()
		return nil, err
	}
	s.sideDB = db
	return db, nil
}

// ensureChatTurnsSchema 建表（幂等）并仅在进程首次调用时把遗留 running/queued 标记为 server_restart 失败。
func (s *Server) ensureChatTurnsSchema() error {
	// 先确认 sideDB 可打开且 DDL 已执行。
	db, err := s.sideDBConn(context.Background())
	if err != nil {
		return err
	}
	s.chatTurnDBMu.Lock()
	defer s.chatTurnDBMu.Unlock()
	if _, err := db.ExecContext(context.Background(), botChatTurnsDDL); err != nil {
		return err
	}
	s.chatTurnsInitOnce.Do(func() {
		now := time.Now().Unix()
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := db.ExecContext(cctx,
			`UPDATE bot_chat_turns SET state='failed', error='server_restart', finished_at=?, updated_at=? WHERE state IN ('queued','running')`,
			now, now); err != nil {
			s.chatTurnsInitErr = err
			log.Printf("[botapi] bot_chat_turns restart reconcile failed: %v", err)
		}
		_, _ = db.ExecContext(cctx, `DELETE FROM bot_chat_turns WHERE updated_at < ?`, now-int64(chatTurnTTL/time.Second))
	})
	return nil
}

func chatTurnIsExpired(rec chatTurnRecord, nowSec int64) bool {
	base := rec.UpdatedAt
	if base <= 0 {
		base = rec.StartedAt
	}
	if base <= 0 {
		return false
	}
	return nowSec-base > int64(chatTurnTTL/time.Second)
}

// saveChatTurn 先写 SQLite（背景超时 ctx，绝不因 HTTP ctx 取消而丢终态），再更新内存 map。
// 调用方保证：仅在消息（assistant reply / ⚠️ 消息 / 卡片）全部落库完成后才把 state 写成 completed/failed。
func (s *Server) saveChatTurn(rec chatTurnRecord) {
	nowSec := time.Now().Unix()
	if rec.UpdatedAt <= 0 {
		rec.UpdatedAt = nowSec
	}
	if rec.State == "" {
		rec.State = "running"
	}
	db, err := s.sideDBConn(context.Background())
	s.chatTurnDBMu.Lock()
	defer s.chatTurnDBMu.Unlock()
	if err == nil {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err = db.ExecContext(cctx, `INSERT INTO bot_chat_turns (
  turn_id, user_id, run_id, state, error, partial, reply, partial_text, user_seq, max_seq, started_at, finished_at, updated_at
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(turn_id) DO UPDATE SET
  run_id=excluded.run_id, state=excluded.state, error=excluded.error, partial=excluded.partial,
  reply=excluded.reply, partial_text=excluded.partial_text, user_seq=excluded.user_seq, max_seq=excluded.max_seq,
  started_at=excluded.started_at, finished_at=excluded.finished_at, updated_at=excluded.updated_at`,
			rec.TurnID, rec.UserID, rec.RunID, rec.State, rec.Error, boolInt(rec.Partial), rec.Reply, rec.PartialText,
			rec.UserSeq, rec.MaxSeq, rec.StartedAt, rec.FinishedAt, rec.UpdatedAt)
		if err == nil && time.Since(s.chatTurnsLastGC) > 5*time.Minute {
			s.chatTurnsLastGC = time.Now()
			_, _ = db.ExecContext(cctx, `DELETE FROM bot_chat_turns WHERE updated_at < ?`, nowSec-int64(chatTurnTTL/time.Second))
		}
		cancel()
	}
	if err != nil {
		log.Printf("[botapi] persist bot_chat_turns %s failed: %v", rec.TurnID, err)
	}

	s.chatTurnsMu.Lock()
	if s.chatTurns == nil {
		s.chatTurns = make(map[string]chatTurnRecord)
	}
	// 内存 map 里保留 updatedAt 单调递增的最新记录，避免乱序覆盖。
	if prev, ok := s.chatTurns[rec.TurnID]; ok && prev.UpdatedAt > rec.UpdatedAt {
		s.chatTurnsMu.Unlock()
		return
	}
	s.chatTurns[rec.TurnID] = rec
	for k, v := range s.chatTurns {
		if chatTurnIsExpired(v, nowSec) {
			delete(s.chatTurns, k)
		}
	}
	s.chatTurnsMu.Unlock()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// getChatTurn 仅按 turnId 查询（不按 HMAC 用户过滤：外层已过 HMAC 鉴权，BFF 可能换用不同 X-Bot-User）。
func (s *Server) getChatTurn(turnID string) (chatTurnRecord, bool) {
	turnID = strings.TrimSpace(turnID)
	if turnID == "" {
		return chatTurnRecord{}, false
	}
	nowSec := time.Now().Unix()
	s.chatTurnsMu.Lock()
	rec, ok := s.chatTurns[turnID]
	s.chatTurnsMu.Unlock()
	if ok && !chatTurnIsExpired(rec, nowSec) {
		return rec, true
	}

	if err := s.ensureChatTurnsSchema(); err != nil {
		return chatTurnRecord{}, false
	}
	s.sideDBMu.Lock()
	db := s.sideDB
	s.sideDBMu.Unlock()
	if db == nil {
		return chatTurnRecord{}, false
	}
	qctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var r chatTurnRecord
	var partialInt int
	err := db.QueryRowContext(qctx, `SELECT turn_id, user_id, run_id, state, error, partial, reply, partial_text, user_seq, max_seq, started_at, finished_at, updated_at
FROM bot_chat_turns WHERE turn_id = ?`, turnID).Scan(
		&r.TurnID, &r.UserID, &r.RunID, &r.State, &r.Error, &partialInt, &r.Reply, &r.PartialText,
		&r.UserSeq, &r.MaxSeq, &r.StartedAt, &r.FinishedAt, &r.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return chatTurnRecord{}, false
	}
	r.Partial = partialInt != 0
	if chatTurnIsExpired(r, nowSec) {
		return chatTurnRecord{}, false
	}
	s.chatTurnsMu.Lock()
	s.chatTurns[r.TurnID] = r
	s.chatTurnsMu.Unlock()
	return r, true
}

func (s *Server) handleChatTurn(w http.ResponseWriter, r *http.Request) {
	turnID := r.PathValue("turnId")
	rec, ok := s.getChatTurn(turnID)
	if !ok {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"ok": false, "error": "not_found"})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok":          true,
		"turnId":      rec.TurnID,
		"runId":       rec.RunID,
		"state":       rec.State,
		"error":       rec.Error,
		"partial":     rec.Partial,
		"reply":       rec.Reply,
		"partialText": rec.PartialText,
		"userSeq":     rec.UserSeq,
		"maxSeq":      rec.MaxSeq,
		"startedAt":   rec.StartedAt,
		"finishedAt":  rec.FinishedAt,
	})
}

func (s *Server) findRunForReport(ctx context.Context, uid, runID string) *botcontract.Run {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil
	}
	if cur, err := s.store.GetRun(ctx, uid, runID); err == nil && cur != nil {
		return cur
	}
	// BFF 可能以不同 X-Bot-User 拉报告：回退按 runId 查归属 user_id 后再走完整 GetRun 解码。
	if db, err := s.sideDBConn(ctx); err == nil {
		var ownerUID string
		if err := db.QueryRowContext(ctx, `SELECT user_id FROM runs WHERE id = ? LIMIT 1`, runID).Scan(&ownerUID); err == nil && ownerUID != "" {
			if cur, err := s.store.GetRun(ctx, ownerUID, runID); err == nil && cur != nil {
				return cur
			}
		}
	}
	return nil
}

func parseUnixSec(ts string) int64 {
	ts = strings.TrimSpace(ts)
	if ts == "" {
		return 0
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, ts); err == nil {
			return t.Unix()
		}
	}
	return 0
}

func (s *Server) handleRunReport(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	uid := userIDFromCtx(ctx)
	runID := r.PathValue("runId")
	cur := s.findRunForReport(ctx, uid, runID)
	if cur == nil {
		writeJSONStatus(w, http.StatusNotFound, map[string]any{"ok": false, "error": "not_found"})
		return
	}

	cleanReply := botcontract.ParseReportMarkdown(cur.Reply)
	markdown := strings.TrimSpace(cleanReply.Markdown)
	if markdown == "" {
		markdown = strings.TrimSpace(cur.Reply)
	}
	summary := cleanReply.Summary
	verdict := botcontract.ReportKind(cur.Reply)
	artifacts := []string{}
	if cur.ResultCard != nil {
		if rm := strings.TrimSpace(cur.ResultCard.ReportMarkdown); rm != "" {
			// 幂等清洗：BFF 或 ResultCard 再套一层契约 JSON 时也能稳定拿到纯 Markdown。
			parts := botcontract.ParseReportMarkdown(rm)
			if strings.TrimSpace(parts.Markdown) != "" {
				markdown = strings.TrimSpace(parts.Markdown)
			} else {
				markdown = rm
			}
		}
		if s := strings.TrimSpace(cur.ResultCard.Summary); s != "" {
			summary = s
		}
		if v := strings.TrimSpace(cur.ResultCard.Verdict); v != "" {
			verdict = v
		}
		artifacts = append(artifacts, cur.ResultCard.Artifacts...)
	}
	if verdict == "" {
		switch cur.State {
		case botcontract.RunStateCompleted:
			verdict = "ready"
		case botcontract.RunStateFailed, botcontract.RunStateCancelled:
			verdict = "fail"
		default:
			verdict = "info"
		}
	}
	if summary == "" {
		summary = truncateRunes(markdown, 300)
	}
	summary = truncateRunes(summary, 4000)
	startedAt := parseUnixSec(cur.StartedAt)
	if startedAt == 0 {
		startedAt = parseUnixSec(cur.CreatedAt)
	}
	finishedAt := parseUnixSec(cur.FinishedAt)

	writeJSONStatus(w, http.StatusOK, map[string]any{
		"ok":           true,
		"runId":        cur.ID,
		"subjectKey":   cur.SubjectKey,
		"sessionId":    cur.SessionID,
		"verdict":      verdict,
		"summary":      summary,
		"markdown":     markdown,
		"artifacts":    artifacts,
		"inputTokens":  cur.InputTokens,
		"outputTokens": cur.OutputTokens,
		"startedAt":    startedAt,
		"finishedAt":   finishedAt,
	})
}

// listMessagesAfter 增量拉取 seq > afterSeq 的消息（按 seq 升序，适合前端轮询追新）。
func (s *Server) listMessagesAfter(ctx context.Context, uid string, afterSeq, beforeSeq int64, limit int) ([]botcontract.ChatMessage, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	db, err := s.sideDBConn(ctx)
	if err != nil {
		return nil, err
	}
	query := `SELECT id FROM chat_messages WHERE user_id = ? AND seq > ?`
	args := []any{uid, afterSeq}
	if beforeSeq > 0 {
		query += ` AND seq < ?`
		args = append(args, beforeSeq)
	}
	query += ` ORDER BY seq ASC LIMIT ?`
	args = append(args, limit)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, limit)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	msgs := make([]botcontract.ChatMessage, 0, len(ids))
	for _, id := range ids {
		m, err := s.store.GetChat(ctx, uid, id)
		if err == nil && m != nil {
			msgs = append(msgs, *m)
		}
	}
	return msgs, nil
}

func (s *Server) handleListRoles(w http.ResponseWriter, r *http.Request) {
	uid := userIDFromCtx(r.Context())
	lister, ok := s.rt.(interface {
		ListRoles(context.Context, string) ([]botcontract.RoleDTO, error)
	})
	if !ok || s.rt == nil {
		writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true, "roles": []botcontract.RoleDTO{}})
		return
	}
	roles, err := lister.ListRoles(r.Context(), uid)
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if roles == nil {
		roles = []botcontract.RoleDTO{}
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true, "roles": roles})
}

func (s *Server) handlePatchRoleConfig(w http.ResponseWriter, r *http.Request) {
	uid := userIDFromCtx(r.Context())
	subjectKey := strings.TrimSpace(r.PathValue("subjectKey"))
	if subjectKey == "" {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "subjectKey 不能为空"})
		return
	}
	updater, ok := s.rt.(interface {
		UpdateRoleConfig(context.Context, string, string, botcontract.RoleConfigPatch) (*botcontract.RoleDTO, error)
	})
	if !ok || s.rt == nil {
		writeJSONStatus(w, http.StatusOK, map[string]any{"ok": false, "error": "当前运行时不支持更新角色配置"})
		return
	}
	var patch botcontract.RoleConfigPatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效 JSON body"})
		return
	}
	dto, err := updater.UpdateRoleConfig(r.Context(), uid, subjectKey, patch)
	if err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true, "role": dto})
}

func (s *Server) handleBindNativeRole(w http.ResponseWriter, r *http.Request) {
	uid := userIDFromCtx(r.Context())
	binder, ok := s.rt.(interface {
		BindNativeRole(context.Context, string, botcontract.RoleBindNativeRequest) (*botcontract.RoleBindNativeResponse, error)
	})
	if !ok || s.rt == nil {
		writeJSONStatus(w, http.StatusOK, map[string]any{"ok": false, "error": "当前运行时不支持绑定固定 native 角色"})
		return
	}
	var req botcontract.RoleBindNativeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无效 JSON body"})
		return
	}
	out, err := binder.BindNativeRole(r.Context(), uid, req)
	if err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if out.MergedKeys == nil {
		out.MergedKeys = []string{}
	}
	writeJSONStatus(w, http.StatusOK, out)
}

func (s *Server) handleRoleMigrationPreview(w http.ResponseWriter, r *http.Request) {
	uid := userIDFromCtx(r.Context())
	previewer, ok := s.rt.(interface {
		PreviewRoleMigration(context.Context, string) (*botcontract.RoleMigrationPreview, error)
	})
	if !ok || s.rt == nil {
		writeJSONStatus(w, http.StatusOK, map[string]any{"ok": true, "items": []botcontract.RoleMigrationItem{}, "mergePlan": []botcontract.RoleMergePlanItem{}})
		return
	}
	p, err := previewer.PreviewRoleMigration(r.Context(), uid)
	if err != nil {
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if p == nil {
		p = &botcontract.RoleMigrationPreview{OK: true}
	}
	p.OK = true
	if p.Items == nil {
		p.Items = []botcontract.RoleMigrationItem{}
	}
	if p.MergePlan == nil {
		p.MergePlan = []botcontract.RoleMergePlanItem{}
	}
	writeJSONStatus(w, http.StatusOK, p)
}

func (s *Server) handleRoleMigrate(w http.ResponseWriter, r *http.Request) {
	uid := userIDFromCtx(r.Context())
	var req botcontract.RoleMigrateRequest
	if err := decodeJSONBody(r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON: " + err.Error()})
		return
	}
	migrator, ok := s.rt.(interface {
		MigrateRoles(context.Context, string, botcontract.RoleMigrateRequest) (*botcontract.RoleMigrateResponse, error)
	})
	if !ok || s.rt == nil {
		writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "role_migration_unavailable"})
		return
	}
	res, err := migrator.MigrateRoles(r.Context(), uid, req)
	if res == nil {
		res = &botcontract.RoleMigrateResponse{OK: err == nil}
	}
	if res.Migrated == nil {
		res.Migrated = []botcontract.RoleMigratedItem{}
	}
	if res.Errors == nil {
		res.Errors = []botcontract.RoleMigrateError{}
	}
	if err != nil || !res.OK {
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		writeJSONStatus(w, http.StatusInternalServerError, map[string]any{
			"ok":         false,
			"error":      msg,
			"migrated":   res.Migrated,
			"errors":     res.Errors,
			"backupPath": res.BackupPath,
		})
		return
	}
	writeJSONStatus(w, http.StatusOK, res)
}
