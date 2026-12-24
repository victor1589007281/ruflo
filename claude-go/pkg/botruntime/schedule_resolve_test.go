package botruntime

import (
	"context"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestResolveScheduleUserIDMultiUserDiscipline(t *testing.T) {
	rt, st := newTestRuntimeWithCfg(t, Config{})
	ctx := context.Background()

	// 模拟线上真实库：另一个 user_id 字典序更小但只有 1 个验收卡片；主用户字典序更大但有 3 个角色。
	seedRoleSubject(t, st, "6cfb-user", "subj_other_only", "验收工蜂", botcontract.KindBot, "bot_sess_other")
	seedRoleSubject(t, st, "9913-user", "subj_role_q", "AI 运行质量官", botcontract.KindBot, "")
	seedRoleSubject(t, st, "9913-user", "subj_role_a", "根因诊断官", botcontract.KindBot, "")
	seedRoleSubject(t, st, "9913-user", "subj_role_b", "研发守门员", botcontract.KindBot, "")
	rt.noteUser("6cfb-user")
	rt.noteUser("9913-user")

	if got := rt.resolveScheduleUserID(ctx, "", "subj_role_q"); got != "9913-user" {
		t.Fatalf("subjectKey 属主解析应为 9913-user，得到 %s", got)
	}
	if got := rt.resolveScheduleUserID(ctx, "", ""); got != "9913-user" {
		t.Fatalf("无 subjectKey 时应按 subjects 数量选主属主 9913-user（而非 known[0] 6cfb-user），得到 %s", got)
	}
	if got := rt.resolveScheduleUserID(ctx, "explicit-user", "subj_role_q"); got != "explicit-user" {
		t.Fatalf("显式 UserID hint 应优先，得到 %s", got)
	}
}

func TestResolveScheduledRoleSubjectKeyByRoleNameAndMerged(t *testing.T) {
	rt, st := newTestRuntimeWithCfg(t, Config{})
	ctx := context.Background()
	uid := "u_resolve"
	seedRoleSubject(t, st, uid, "subj_wsc_main", "AI 运行质量官", botcontract.KindBot, "")
	seedRoleSubject(t, st, uid, "subj_sched_quality", "AI 运行质量日报", botcontract.KindBot, "")
	seedRoleSubject(t, st, uid, "subj_other", "记忆策展人", botcontract.KindBot, "")

	if err := rt.upsertRoleMeta(ctx, roleMetaRow{
		UserID: uid, SubjectKey: "subj_wsc_main", ExecutorType: "claude_native",
	}); err != nil {
		t.Fatal(err)
	}

	// SubjectKey 为空 -> 按精确角色名命中
	if got, err := rt.resolveScheduledRoleSubjectKey(ctx, uid, "", "AI 运行质量官"); err != nil || got != "subj_wsc_main" {
		t.Fatalf("按角色名解析失败: got=%s err=%v", got, err)
	}
	// BFF 迁移 title 带“日报”后缀且 subjectKey 为空 -> 复用 matchMainRole 去后缀打分
	if got, err := rt.resolveScheduledRoleSubjectKey(ctx, uid, "", "AI 运行质量日报"); err != nil || got != "subj_wsc_main" {
		t.Fatalf("按带日报后缀名称解析失败: got=%s err=%v", got, err)
	}

	// 模拟角色迁移合并后：subj_sched_quality 归档并 merged_into 主角色
	if err := rt.upsertRoleMeta(ctx, roleMetaRow{
		UserID: uid, SubjectKey: "subj_sched_quality", ExecutorType: "claude_native",
		MergedInto: "subj_wsc_main", IsScheduleDerived: true, Archived: true,
	}); err != nil {
		t.Fatal(err)
	}
	if got, err := rt.resolveScheduledRoleSubjectKey(ctx, uid, "subj_sched_quality", "AI 运行质量日报"); err != nil || got != "subj_wsc_main" {
		t.Fatalf("已合并 subj_sched_* 应重定向到主角色: got=%s err=%v", got, err)
	}

	if got, err := rt.resolveScheduledRoleSubjectKey(ctx, uid, "", "完全不存在的角色XYZ"); err == nil {
		t.Fatalf("无法匹配的角色名应报错，实际返回 %s", got)
	}
}

func TestResolveScheduledExplicitSubjectKeyNeverCollapses(t *testing.T) {
	rt, st := newTestRuntimeWithCfg(t, Config{})
	ctx := context.Background()
	uid := "u_fixed"
	// 只有 Agent 方向落了 subjects 行；数据库/AI 两个方向只有预留 subj_sched_* key，没有 subjects 行。
	seedRoleSubject(t, st, uid, "subj_sched_agent", "行研官日报 · Agent", botcontract.KindWorkflow, "")
	seedRoleSubject(t, st, uid, "subj_wsc_session", "AI 运行质量官", botcontract.KindClaudeSession, "1bdd9e65-4fb7-40ba-8b59-009c99dc6e07")
	if err := rt.upsertRoleMeta(ctx, roleMetaRow{
		UserID: uid, SubjectKey: "subj_sched_old_merged", MergedInto: "subj_sched_agent", IsScheduleDerived: true, Archived: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 尚未落 subjects 行的显式 subj_sched_*：直接返回该固定 key，绝不因同名 roleName 塌缩到 subj_sched_agent。
	for _, key := range []string{"subj_sched_db", "subj_sched_ai"} {
		got, err := rt.resolveScheduledRoleSubjectKey(ctx, uid, key, "行研官")
		if err != nil || got != key {
			t.Fatalf("显式固定 key %s 应原样返回，得到 got=%s err=%v", key, got, err)
		}
	}
	// 2. 已落库派生 key 原样返回；已合并派生 key 沿 merged_into 跳转；环保护不挂死。
	if got, err := rt.resolveScheduledRoleSubjectKey(ctx, uid, "subj_sched_agent", "行研官"); err != nil || got != "subj_sched_agent" {
		t.Fatalf("已存在派生 key 应原样返回: got=%s err=%v", got, err)
	}
	if got, err := rt.resolveScheduledRoleSubjectKey(ctx, uid, "subj_sched_old_merged", ""); err != nil || got != "subj_sched_agent" {
		t.Fatalf("已合并派生 key 应跳转到 merged_into: got=%s err=%v", got, err)
	}
	if err := rt.upsertRoleMeta(ctx, roleMetaRow{UserID: uid, SubjectKey: "subj_sched_agent", MergedInto: "subj_sched_loop"}); err != nil {
		t.Fatal(err)
	}
	if err := rt.upsertRoleMeta(ctx, roleMetaRow{UserID: uid, SubjectKey: "subj_sched_loop", MergedInto: "subj_sched_agent"}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.resolveScheduledRoleSubjectKey(ctx, uid, "subj_sched_loop", ""); err != nil {
		t.Fatalf("merged_into 环不应报错/死循环: %v", err)
	}

	// 3. 只有 SubjectKey 为空时才回退 roleName（且只匹配非派生主角色）。
	seedRoleSubject(t, st, uid, "subj_main_quality", "AI 运行质量官", botcontract.KindBot, "")
	if got, err := rt.resolveScheduledRoleSubjectKey(ctx, uid, "", "AI 运行质量日报"); err != nil || got != "subj_main_quality" {
		t.Fatalf("空 subjectKey 按 roleName 解析失败: got=%s err=%v", got, err)
	}

	// 4. KindClaudeSession 投影卡保持 KindClaudeSession 与 SessionID；普通 workflow 转 KindBot 且保留原名。
	_, sid, name, _ := scheduledDispatchSubjectMeta(rt, ctx, uid, "subj_wsc_session", ScheduledTaskInput{RoleName: "别的名字"}, "claude_native")
	if sid != "1bdd9e65-4fb7-40ba-8b59-009c99dc6e07" || name != "AI 运行质量官" {
		t.Fatalf("claude_session 卡应保留 sessionID 与原名称: sid=%s name=%s", sid, name)
	}
	kind, _, wfName, _ := scheduledDispatchSubjectMeta(rt, ctx, uid, "subj_sched_agent", ScheduledTaskInput{RoleName: "行研官"}, "claude_native")
	if kind != botcontract.KindBot || wfName != "行研官日报 · Agent" {
		t.Fatalf("workflow 定时角色应以 KindBot 执行并保留原名: kind=%s name=%s", kind, wfName)
	}
}
