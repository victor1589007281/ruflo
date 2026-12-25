package botruntime

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
)

func TestBindNativeRoleMergesDerivedIntoNativeWithoutModelTurns(t *testing.T) {
	rt, st := newTestRuntimeWithCfg(t, Config{})
	uid := "u_bind_native"
	ctx := context.Background()
	t.Setenv("BOT_ROLE_BACKUP_DIR", t.TempDir())

	targetKey := "subj_wsc_1bdd9e65-test"
	targetSID := "1bdd9e65-1111-4222-8333-444444444444"
	srcKey := "subj_sched_de83722e1d794222ad48066c"
	srcSID := "5f677461-2222-4222-8333-555555555555"

	seedRoleSubject(t, st, uid, targetKey, "AI 运行质量官", botcontract.KindClaudeSession, targetSID)
	seedRoleSubject(t, st, uid, srcKey, "AI 运行质量日报", botcontract.KindBot, srcSID)

	// 目标原先是外部 webapp 会话投影（role='webapp 会话', host='webapp'）。
	if err := st.UpsertSubjectSpec(ctx, uid, botcontract.Subject{Key: targetKey, Role: "webapp 会话", Host: "webapp"}); err != nil {
		t.Fatalf("patch target role/host: %v", err)
	}
	if err := rt.upsertRoleMeta(ctx, roleMetaRow{
		UserID: uid, SubjectKey: srcKey, ExecutorType: "claude_native",
		SessionID: srcSID, PermMode: "bypass", IsScheduleDerived: true,
	}); err != nil {
		t.Fatalf("seed source roleMeta: %v", err)
	}

	// 源派生角色有一笔历史日报 run，绝不能因合并而丢失。
	histRun := &botcontract.Run{
		ID: "run_hist_bind_native", UserID: uid, SubjectKey: srcKey, SessionID: srcSID,
		State: botcontract.RunStateCompleted, Prompt: "历史日报", Reply: "## 历史日报报告\n内容完整",
		CreatedAt: nowStr(), UpdatedAt: nowStr(), FinishedAt: nowStr(),
	}
	if err := st.CreateRun(ctx, uid, histRun); err != nil {
		t.Fatalf("CreateRun hist: %v", err)
	}

	resp, err := rt.BindNativeRole(ctx, uid, botcontract.RoleBindNativeRequest{
		SubjectKey:       targetKey,
		Name:             "AI 运行质量官",
		Role:             "AI 运行质量官",
		SessionID:        targetSID,
		Cwd:              "/home/victor/base/git/gitee/webapp-service",
		ModelAlias:       "opencode:deepseek-v4.1-flash",
		PermMode:         "bypass",
		TimeoutSec:       1800,
		MergeSubjectKeys: []string{srcKey, srcKey, targetKey, " "},
	})
	if err != nil {
		t.Fatalf("BindNativeRole: %v", err)
	}
	if !resp.OK {
		t.Fatalf("expected ok=true: %+v", resp)
	}
	if resp.BackupPath == "" {
		t.Fatal("expected backupPath non-empty")
	}
	if fi, serr := os.Stat(resp.BackupPath); serr != nil || fi.Size() == 0 {
		t.Fatalf("backup file invalid: %v", serr)
	}
	if len(resp.MergedKeys) != 1 || resp.MergedKeys[0] != srcKey {
		t.Fatalf("unexpected mergedKeys: %+v", resp.MergedKeys)
	}

	dto := resp.Target
	if dto.ExecutorType != "claude_native" || dto.SessionID != targetSID {
		t.Fatalf("target executor/session wrong: %+v", dto)
	}
	if dto.Cwd != "/home/victor/base/git/gitee/webapp-service" || dto.ModelAlias != "opencode:deepseek-v4.1-flash" || dto.PermMode != "bypass" {
		t.Fatalf("target cwd/model/perm wrong: %+v", dto)
	}
	if dto.IsScheduleDerived || dto.Archived || dto.MergedInto != "" {
		t.Fatalf("target derived/archived flags wrong: %+v", dto)
	}
	if len(dto.LegacySubjectKeys) != 1 || dto.LegacySubjectKeys[0] != srcKey {
		t.Fatalf("legacy subject keys wrong: %+v", dto.LegacySubjectKeys)
	}
	foundSrcSess := false
	for _, s := range dto.LegacySessionIDs {
		if s == srcSID {
			foundSrcSess = true
		}
	}
	if !foundSrcSess {
		t.Fatalf("expected legacy session %s in %+v", srcSID, dto.LegacySessionIDs)
	}

	sub, ok, err := rt.findSubject(ctx, uid, targetKey)
	if err != nil || !ok {
		t.Fatalf("target subject not found: %v", err)
	}
	if sub.Kind != botcontract.KindBot || sub.Name != "AI 运行质量官" || sub.Role != "AI 运行质量官" || sub.SessionID != targetSID {
		t.Fatalf("target subject fields wrong: %+v", sub)
	}
	if sub.Host == "webapp" {
		t.Fatalf("target subject host must not stay webapp: %+v", sub)
	}

	// 源角色 meta 归档并重定向，但 subjects 行与历史 runs 保留。
	sm, err := rt.loadRoleMeta(ctx, uid, srcKey)
	if err != nil || sm == nil {
		t.Fatalf("source meta missing: %v", err)
	}
	if sm.MergedInto != targetKey || !sm.Archived || sm.SessionID != srcSID {
		t.Fatalf("source meta wrong: %+v", sm)
	}
	if _, ok, _ := rt.findSubject(ctx, uid, srcKey); !ok {
		t.Fatal("source subjects row must be kept (no DeleteSubjects)")
	}
	gotRuns, err := st.ListRuns(ctx, uid, srcKey, nil, 10)
	if err != nil || len(gotRuns) != 1 {
		t.Fatalf("source historical runs must be kept: len=%d err=%v", len(gotRuns), err)
	}

	// 绑定过程绝不新建模型回合 run（除预置历史 run 外 runs 总数为 1）。
	allRuns, err := st.ListRuns(ctx, uid, "", nil, 50)
	if err != nil || len(allRuns) != 1 {
		t.Fatalf("BindNativeRole must not run any model turn: runs=%d err=%v", len(allRuns), err)
	}

	// 投影过滤：源派生卡从桌面/subjects 列表隐藏，目标保留。
	subs, _ := st.ListSubjects(ctx, uid)
	vis := rt.FilterMergedSubjects(ctx, uid, subs)
	for _, s := range vis {
		if s.Key == srcKey {
			t.Fatal("merged source subject must be filtered from projection")
		}
	}
	hasTarget := false
	for _, s := range vis {
		if s.Key == targetKey {
			hasTarget = true
		}
	}
	if !hasTarget {
		t.Fatal("target subject missing in projection")
	}

	// 调度解析旧派生 key 与合并后固定 key 都落到主角色。
	resolvedSrc, err := rt.resolveScheduledRoleSubjectKey(ctx, uid, srcKey, "AI 运行质量日报")
	if err != nil || resolvedSrc != targetKey {
		t.Fatalf("schedule key redirect failed: got %s err=%v", resolvedSrc, err)
	}
	resolvedMain, err := rt.resolveScheduledRoleSubjectKey(ctx, uid, targetKey, "AI 运行质量官")
	if err != nil || resolvedMain != targetKey {
		t.Fatalf("schedule main key resolve failed: got %s err=%v", resolvedMain, err)
	}

	// GetColleagueReports 对主角色与旧 key 都能查到合并前的历史报告。
	for _, qkey := range []string{targetKey, srcKey} {
		raw, _ := json.Marshal(map[string]any{"subjectKey": qkey, "limit": 5})
		out, err := rt.GetColleagueReports(ctx, uid, raw)
		if err != nil {
			t.Fatalf("GetColleagueReports(%s): %v", qkey, err)
		}
		reps, _ := out["reports"].([]map[string]any)
		if len(reps) != 1 || out["subjectKey"] != targetKey {
			t.Fatalf("expected 1 merged report under canonical %s for query %s, got %#v", targetKey, qkey, out)
		}
	}

	// UpdateRoleConfig 支持修改 Cwd 并持久化。
	newCwd := "/home/victor/base/git/gitee/webapp-service/subdir"
	upd, err := rt.UpdateRoleConfig(ctx, uid, targetKey, botcontract.RoleConfigPatch{Cwd: &newCwd})
	if err != nil || upd.Cwd != newCwd {
		t.Fatalf("UpdateRoleConfig Cwd failed: %+v err=%v", upd, err)
	}
}

func TestRoleMetaCwdColumnMigrationFromLegacyTable(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "legacy.db")

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// 建旧版 19 列（无 cwd）表并插入一行。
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
INSERT INTO bot_role_meta (user_id, subject_key, executor_type, session_id, perm_mode) VALUES ('u', 'subj_x', 'claude_native', 'sid-x', 'bypass');`)
	if err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	_ = raw.Close()

	st, err := botstore.Open(dbPath)
	if err != nil {
		t.Fatalf("botstore.Open: %v", err)
	}
	defer st.Close()
	rt, err := New(st, newFakeExecutor(), Config{Cwd: dir})
	if err != nil {
		t.Fatalf("New runtime: %v", err)
	}
	defer rt.Close()

	ctx := context.Background()
	m, err := rt.loadRoleMeta(ctx, "u", "subj_x")
	if err != nil || m == nil {
		t.Fatalf("load legacy roleMeta after ALTER: %v", err)
	}
	if m.Cwd != "" || m.SessionID != "sid-x" {
		t.Fatalf("legacy meta fields wrong: %+v", m)
	}
	m.Cwd = "/home/victor/work"
	if err := rt.upsertRoleMeta(ctx, *m); err != nil {
		t.Fatalf("upsert migrated roleMeta: %v", err)
	}
	m2, err := rt.loadRoleMeta(ctx, "u", "subj_x")
	if err != nil || m2 == nil || m2.Cwd != "/home/victor/work" {
		t.Fatalf("reloaded Cwd wrong: %+v err=%v", m2, err)
	}
}
