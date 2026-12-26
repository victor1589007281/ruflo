package botruntime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/budget"
)

// bot_role_meta 存放角色执行配置与迁移元数据（不改动 pkg/botstore 的 schema.sql）。
const botRoleMetaDDL = `
CREATE TABLE IF NOT EXISTS bot_role_meta (
    user_id TEXT NOT NULL,
    subject_key TEXT NOT NULL,
    executor_type TEXT NOT NULL DEFAULT '',
    agent_name TEXT NOT NULL DEFAULT '',
    model_alias TEXT NOT NULL DEFAULT '',
    max_turns INTEGER NOT NULL DEFAULT 0,
    max_tokens INTEGER NOT NULL DEFAULT 0,
    timeout_sec INTEGER NOT NULL DEFAULT 0,
    session_policy TEXT NOT NULL DEFAULT '',
    perm_mode TEXT NOT NULL DEFAULT '',
    tool_profile TEXT NOT NULL DEFAULT '',
    allowed_tools_json TEXT NOT NULL DEFAULT '',
    session_id TEXT NOT NULL DEFAULT '',
    legacy_session_ids_json TEXT NOT NULL DEFAULT '[]',
    legacy_subject_keys_json TEXT NOT NULL DEFAULT '[]',
    merged_into TEXT NOT NULL DEFAULT '',
    is_schedule_derived INTEGER NOT NULL DEFAULT 0,
    archived INTEGER NOT NULL DEFAULT 0,
    updated_at TEXT NOT NULL DEFAULT '',
    cwd TEXT NOT NULL DEFAULT '',
    budget_json TEXT NOT NULL DEFAULT '',
    max_turns_unlimited INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, subject_key)
);
CREATE INDEX IF NOT EXISTS idx_bot_role_meta_session ON bot_role_meta(session_id);
`

type roleMetaRow struct {
	UserID            string
	SubjectKey        string
	ExecutorType      string
	AgentName         string
	ModelAlias        string
	MaxTurns          int
	MaxTokens         int
	TimeoutSec        int
	SessionPolicy     string
	PermMode          string
	ToolProfile       string
	AllowedTools      []string
	SessionID         string
	LegacySessionIDs  []string
	LegacySubjectKeys []string
	MergedInto        string
	IsScheduleDerived bool
	Archived          bool
	UpdatedAt         string
	Cwd               string
	Budget            *budget.Contract
	MaxTurnsUnlimited bool
}

func (r *Runtime) sideDBConn(ctx context.Context) (*sql.DB, error) {
	r.sideDBMu.Lock()
	defer r.sideDBMu.Unlock()
	if r.sideDB != nil {
		return r.sideDB, nil
	}
	path := r.st.Path()
	dsn := path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(1)
	if ctx == nil {
		ctx = context.Background()
	}
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if _, err := db.ExecContext(cctx, botRoleMetaDDL); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(cctx, superBotConfigDDL); err != nil {
		_ = db.Close()
		return nil, err
	}
	// 旧库平滑升级：为已存在的 bot_role_meta 补 cwd / budget_json / max_turns_unlimited 列（重复列报错忽略）。
	for _, alter := range []string{
		`ALTER TABLE bot_role_meta ADD COLUMN cwd TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE bot_role_meta ADD COLUMN budget_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE bot_role_meta ADD COLUMN max_turns_unlimited INTEGER NOT NULL DEFAULT 0`,
	} {
		if _, err := db.ExecContext(cctx, alter); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
				_ = db.Close()
				return nil, err
			}
		}
	}
	r.sideDB = db
	return db, nil
}

func (m *roleMetaRow) allowedToolsJSON() string {
	if len(m.AllowedTools) == 0 {
		return ""
	}
	b, _ := json.Marshal(m.AllowedTools)
	return string(b)
}

func (m *roleMetaRow) legacySessionIDsJSON() string {
	if m.LegacySessionIDs == nil {
		return "[]"
	}
	b, _ := json.Marshal(m.LegacySessionIDs)
	return string(b)
}

func (m *roleMetaRow) legacySubjectKeysJSON() string {
	if m.LegacySubjectKeys == nil {
		return "[]"
	}
	b, _ := json.Marshal(m.LegacySubjectKeys)
	return string(b)
}

func (m *roleMetaRow) budgetJSON() string {
	if m.Budget == nil {
		return ""
	}
	b, err := json.Marshal(m.Budget)
	if err != nil {
		return ""
	}
	return string(b)
}

func scanRoleMetaRow(sc interface{ Scan(...any) error }) (roleMetaRow, error) {
	var m roleMetaRow
	var toolsJ, lsessJ, lsubjJ, budgetJ string
	var isSched, arch, mtu int
	err := sc.Scan(&m.UserID, &m.SubjectKey, &m.ExecutorType, &m.AgentName, &m.ModelAlias,
		&m.MaxTurns, &m.MaxTokens, &m.TimeoutSec, &m.SessionPolicy, &m.PermMode, &m.ToolProfile,
		&toolsJ, &m.SessionID, &lsessJ, &lsubjJ, &m.MergedInto, &isSched, &arch, &m.UpdatedAt, &m.Cwd,
		&budgetJ, &mtu)
	if err != nil {
		return m, err
	}
	if toolsJ != "" {
		_ = json.Unmarshal([]byte(toolsJ), &m.AllowedTools)
	}
	_ = json.Unmarshal([]byte(lsessJ), &m.LegacySessionIDs)
	_ = json.Unmarshal([]byte(lsubjJ), &m.LegacySubjectKeys)
	if strings.TrimSpace(budgetJ) != "" {
		var bc budget.Contract
		if err := json.Unmarshal([]byte(budgetJ), &bc); err == nil {
			m.Budget = &bc
		}
	}
	m.MaxTurnsUnlimited = mtu != 0
	m.IsScheduleDerived = isSched != 0
	m.Archived = arch != 0
	return m, nil
}

const roleMetaCols = `user_id, subject_key, executor_type, agent_name, model_alias, max_turns, max_tokens, timeout_sec, session_policy, perm_mode, tool_profile, allowed_tools_json, session_id, legacy_session_ids_json, legacy_subject_keys_json, merged_into, is_schedule_derived, archived, updated_at, cwd, budget_json, max_turns_unlimited`

func (r *Runtime) loadRoleMeta(ctx context.Context, userID, subjectKey string) (*roleMetaRow, error) {
	db, err := r.sideDBConn(ctx)
	if err != nil {
		return nil, err
	}
	m, err := scanRoleMetaRow(db.QueryRowContext(ctx,
		`SELECT `+roleMetaCols+` FROM bot_role_meta WHERE user_id = ? AND subject_key = ?`, userID, subjectKey))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

func (r *Runtime) listRoleMeta(ctx context.Context, userID string) (map[string]roleMetaRow, error) {
	db, err := r.sideDBConn(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT `+roleMetaCols+` FROM bot_role_meta WHERE user_id = ?`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]roleMetaRow)
	for rows.Next() {
		m, err := scanRoleMetaRow(rows)
		if err != nil {
			return nil, err
		}
		out[m.SubjectKey] = m
	}
	return out, rows.Err()
}

func (r *Runtime) upsertRoleMeta(ctx context.Context, m roleMetaRow) error {
	db, err := r.sideDBConn(ctx)
	if err != nil {
		return err
	}
	if m.UpdatedAt == "" {
		m.UpdatedAt = nowStr()
	}
	_, err = db.ExecContext(ctx, `INSERT INTO bot_role_meta (`+roleMetaCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(user_id, subject_key) DO UPDATE SET
  executor_type=excluded.executor_type,
  agent_name=excluded.agent_name,
  model_alias=excluded.model_alias,
  max_turns=excluded.max_turns,
  max_tokens=excluded.max_tokens,
  timeout_sec=excluded.timeout_sec,
  session_policy=excluded.session_policy,
  perm_mode=excluded.perm_mode,
  tool_profile=excluded.tool_profile,
  allowed_tools_json=excluded.allowed_tools_json,
  session_id=excluded.session_id,
  legacy_session_ids_json=excluded.legacy_session_ids_json,
  legacy_subject_keys_json=excluded.legacy_subject_keys_json,
  merged_into=excluded.merged_into,
  is_schedule_derived=excluded.is_schedule_derived,
  archived=excluded.archived,
  updated_at=excluded.updated_at,
  cwd=excluded.cwd,
  budget_json=excluded.budget_json,
  max_turns_unlimited=excluded.max_turns_unlimited`,
		m.UserID, m.SubjectKey, m.ExecutorType, m.AgentName, m.ModelAlias,
		m.MaxTurns, m.MaxTokens, m.TimeoutSec, m.SessionPolicy, m.PermMode, m.ToolProfile,
		m.allowedToolsJSON(), m.SessionID, m.legacySessionIDsJSON(), m.legacySubjectKeysJSON(),
		m.MergedInto, boolToInt(m.IsScheduleDerived), boolToInt(m.Archived), m.UpdatedAt, m.Cwd,
		m.budgetJSON(), boolToInt(m.MaxTurnsUnlimited))
	return err
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func appendUniqueStr(list []string, vals ...string) []string {
	seen := make(map[string]bool, len(list))
	for _, v := range list {
		seen[v] = true
	}
	for _, v := range vals {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		list = append(list, v)
	}
	if list == nil {
		list = []string{}
	}
	return list
}

// markNativeSession 标记 sessionID 为 native 会话（不当 bunny 并发会话处理），并写缓存。
func (r *Runtime) markNativeSession(sessionID string) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return
	}
	r.nativeSessions.Store(sid, struct{}{})
	r.nativeSessChecked.Store(sid, true)
	r.nonBunnySessions.Store(sid, struct{}{})
}

// isNativeSession 判断会话是否 native 轨道（含重启后从 bot_role_meta 惰性恢复）。
func (r *Runtime) isNativeSession(sessionID string) bool {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return false
	}
	if _, ok := r.nativeSessions.Load(sid); ok {
		return true
	}
	if v, ok := r.nativeSessChecked.Load(sid); ok {
		return v.(bool)
	}
	isNative := false
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if db, err := r.sideDBConn(ctx); err == nil {
		var et string
		err := db.QueryRowContext(ctx, `SELECT executor_type FROM bot_role_meta WHERE session_id = ? LIMIT 1`, sid).Scan(&et)
		if err == nil && (et == "claude_native" || et == "oneshot_agent") {
			isNative = true
		}
	}
	r.nativeSessChecked.Store(sid, isNative)
	if isNative {
		r.nativeSessions.Store(sid, struct{}{})
	}
	return isNative
}

// webappSessionIDFor 把本地 binding/spec sessionID 转成 webapp 实际 session_id（若有映射）。
func (r *Runtime) webappSessionIDFor(sessionID string) string {
	if m, ok := r.botWorkerExec.(interface{ SessionIDFor(string) string }); ok && m != nil {
		if s := m.SessionIDFor(sessionID); strings.TrimSpace(s) != "" {
			return s
		}
	}
	return sessionID
}

// findRunAnyUser 按 runID 跨用户查找 run（先从 runs 表查 owner user_id 再走 store.GetRun 完整解码）。
func (r *Runtime) findRunAnyUser(ctx context.Context, runID string, hintUserID string) (*botcontract.Run, error) {
	runID = strings.TrimSpace(runID)
	if runID == "" {
		return nil, botcontract.ErrNotFound
	}
	if strings.TrimSpace(hintUserID) != "" {
		if cur, err := r.st.GetRun(ctx, hintUserID, runID); err == nil && cur != nil {
			return cur, nil
		}
	}
	db, err := r.sideDBConn(ctx)
	if err != nil {
		return nil, err
	}
	var uid string
	if err := db.QueryRowContext(ctx, `SELECT user_id FROM runs WHERE id = ? LIMIT 1`, runID).Scan(&uid); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, botcontract.ErrNotFound
		}
		return nil, err
	}
	return r.st.GetRun(ctx, uid, runID)
}

func parseRunTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// querySubjectReportsRuns 返回 subject 在 [since, until] 内的 run（按时间倒序，limit 上限 50）。
func (r *Runtime) querySubjectReportsRuns(ctx context.Context, userID, subjectKey string, since, until time.Time, hasSince, hasUntil bool, limit int, extraSubjectKeys ...string) ([]botcontract.Run, error) {
	db, err := r.sideDBConn(ctx)
	if err != nil {
		return nil, err
	}
	keys := appendUniqueStr([]string{subjectKey}, extraSubjectKeys...)
	ph := make([]string, 0, len(keys))
	args := make([]any, 0, len(keys)+1)
	args = append(args, userID)
	for _, k := range keys {
		ph = append(ph, "?")
		args = append(args, k)
	}
	rows, err := db.QueryContext(ctx, `SELECT id, created_at, started_at FROM runs WHERE user_id = ? AND subject_key IN (`+strings.Join(ph, ",")+`) ORDER BY rowid DESC LIMIT 2000`, args...)
	if err != nil {
		return nil, err
	}
	type idTime struct {
		id string
		t  time.Time
	}
	var cands []idTime
	for rows.Next() {
		var id, ca, sa string
		if err := rows.Scan(&id, &ca, &sa); err != nil {
			rows.Close()
			return nil, err
		}
		t, ok := parseRunTime(ca)
		if !ok {
			t, ok = parseRunTime(sa)
		}
		if !ok {
			continue
		}
		if hasSince && t.Before(since) {
			continue
		}
		if hasUntil && t.After(until) {
			continue
		}
		cands = append(cands, idTime{id: id, t: t})
	}
	rows.Close()
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].t.After(cands[j].t) })
	if limit <= 0 {
		limit = 14
	}
	if limit > 50 {
		limit = 50
	}
	if len(cands) > limit {
		cands = cands[:limit]
	}
	out := make([]botcontract.Run, 0, len(cands))
	for _, c := range cands {
		if cur, err := r.st.GetRun(ctx, userID, c.id); err == nil && cur != nil {
			out = append(out, *cur)
		}
	}
	return out, nil
}

func runVerdict(cur *botcontract.Run) string {
	if cur == nil {
		return ""
	}
	if cur.ResultCard != nil && strings.TrimSpace(cur.ResultCard.Verdict) != "" {
		return cur.ResultCard.Verdict
	}
	if k := botcontract.ReportKind(cur.Reply); k != "" {
		return k
	}
	switch cur.State {
	case botcontract.RunStateCompleted:
		return "ready"
	case botcontract.RunStateFailed, botcontract.RunStateCancelled:
		return "fail"
	default:
		return ""
	}
}

var errScheduleTimeout = errors.New("scheduled run timeout")

func formatTimeoutErr(sec int) string {
	return fmt.Sprintf("执行超时（超过 %d 秒未完成）", sec)
}
