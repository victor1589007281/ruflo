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
