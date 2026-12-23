package botdesk

import (
	"context"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestProjectCleansStaleLiveSessionRows(t *testing.T) {
	st := projOpenStore(t)
	ctx := context.Background()
	const uid = "u_proj_live_clean"

	// 预置两个历史残留的 live_sess_ 行，以及一个正常的已注册未观测 bot 行。
	if _, err := st.UpsertSubjects(ctx, uid, []botcontract.Subject{
		{Key: "live_sess_stale1", Kind: botcontract.KindClaudeSession, SessionID: "stale1", State: botcontract.SubjectRunning},
		{Key: "live_sess_stale2", Kind: botcontract.KindClaudeSession, SessionID: "stale2", State: botcontract.SubjectIdle},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertSubjectSpec(ctx, uid, botcontract.Subject{
		Key: "bot_registered_keep", Kind: botcontract.KindBot, SessionID: "bot_sess_keep",
	}); err != nil {
		t.Fatal(err)
	}
	// 其他 user 的 live_sess_ 不能被动到。
	if _, err := st.UpsertSubjects(ctx, "u_other_live", []botcontract.Subject{
		{Key: "live_sess_stale1", Kind: botcontract.KindClaudeSession, SessionID: "stale1"},
	}); err != nil {
		t.Fatal(err)
	}

	p := NewProjector(st, func(context.Context, string) []botcontract.SubjectObservation {
		return []botcontract.SubjectObservation{{
			Key: "live_sess_running1", Kind: botcontract.KindClaudeSession, SessionID: "running1",
			Busy: true, LastText: "运行中", Steer: true, Supplement: true,
		}}
	})
	out, err := p.Project(ctx, uid)
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	if _, ok := projFindByKey(out, "live_sess_running1"); !ok {
		t.Fatalf("observed live session missing: %+v", out)
	}
	if _, ok := projFindByKey(out, "bot_registered_keep"); !ok {
		t.Fatalf("non-live unobserved registered subject must still be kept: %+v", out)
	}
	for _, k := range []string{"live_sess_stale1", "live_sess_stale2"} {
		if _, ok := projFindByKey(out, k); ok {
			t.Fatalf("stale %s still in Project output: %+v", k, out)
		}
	}

	// 返回结果与数据库一致（ListSubjects 自然不含已删行）。
	persisted, err := st.ListSubjects(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if len(persisted) != len(out) {
		t.Fatalf("persisted count %d != Project output count %d", len(persisted), len(out))
	}
	for _, sub := range persisted {
		if sub.Key == "live_sess_stale1" || sub.Key == "live_sess_stale2" {
			t.Fatalf("stale row still persisted: %+v", persisted)
		}
	}

	otherSubs, _ := st.ListSubjects(ctx, "u_other_live")
	if len(otherSubs) != 1 || otherSubs[0].Key != "live_sess_stale1" {
		t.Fatalf("other user's live_sess_ row must not be deleted: %+v", otherSubs)
	}

	// 再次跑一轮（仍在观测 running1、stale 已删）：结果稳定。
	out2, err := p.Project(ctx, uid)
	if err != nil {
		t.Fatalf("second Project: %v", err)
	}
	if len(out2) != 2 {
		t.Fatalf("expected 2 subjects on steady state, got %+v", out2)
	}
}
