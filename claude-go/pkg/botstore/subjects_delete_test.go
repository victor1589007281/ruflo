package botstore

import (
	"context"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestDeleteSubjectsScopingAndEvents(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	const u1, u2 = "u_del_1", "u_del_2"

	seed := func(uid, key string) {
		t.Helper()
		if err := st.UpsertSubjectSpec(ctx, uid, botcontract.Subject{Key: key, Kind: "claude_session", Name: key}); err != nil {
			t.Fatalf("seed %s/%s: %v", uid, key, err)
		}
	}
	for _, uid := range []string{u1, u2} {
		seed(uid, "shared_key")
		seed(uid, "live_sess_a")
		seed(uid, "live_sess_b")
	}

	// 空切片 / 全空字符串：直接返回 nil 且不产生事件。
	beforeSeq, err := st.LatestSeq(ctx, u1)
	if err != nil {
		t.Fatal(err)
	}
	for _, keys := range [][]string{nil, {}, {""}} {
		if err := st.DeleteSubjects(ctx, u1, keys); err != nil {
			t.Fatalf("DeleteSubjects empty input: %v", err)
		}
	}
	if after, _ := st.LatestSeq(ctx, u1); after != beforeSeq {
		t.Fatalf("empty DeleteSubjects must not emit events: before=%d after=%d", beforeSeq, after)
	}

	// 删除 u1 的两个 key（含重复/不存在/空串），u2 同名 key 不受影响。
	if err := st.DeleteSubjects(ctx, u1, []string{"live_sess_a", "live_sess_b", "missing_key", "", "live_sess_a"}); err != nil {
		t.Fatalf("DeleteSubjects: %v", err)
	}
	subs1, err := st.ListSubjects(ctx, u1)
	if err != nil {
		t.Fatal(err)
	}
	if len(subs1) != 1 || subs1[0].Key != "shared_key" {
		t.Fatalf("u1 subjects wrong after delete: %+v", subs1)
	}
	subs2, err := st.ListSubjects(ctx, u2)
	if err != nil {
		t.Fatal(err)
	}
	if len(subs2) != 3 {
		t.Fatalf("other user subjects must be untouched, got %+v", subs2)
	}

	// 恰好产生 1 条属于 u1 的 bot.resync 事件，u2 无事件。
	evs1, err := st.EventsAfter(ctx, u1, beforeSeq, 100)
	if err != nil {
		t.Fatal(err)
	}
	var resyncCount int
	for _, ev := range evs1 {
		if ev.Type == botcontract.EventResync {
			resyncCount++
			if ev.UserID != u1 {
				t.Fatalf("resync event user mismatch: %+v", ev)
			}
		}
	}
	if resyncCount != 1 {
		t.Fatalf("expected 1 bot.resync event for u1, got %d (%+v)", resyncCount, evs1)
	}
	evs2, _ := st.EventsAfter(ctx, u2, beforeSeq, 100)
	for _, ev := range evs2 {
		if ev.Type == botcontract.EventResync {
			t.Fatalf("u2 must not receive u1's delete resync event: %+v", ev)
		}
	}

	// 再次删除已不存在的 key：不产生新事件。
	midSeq, _ := st.LatestSeq(ctx, u1)
	if err := st.DeleteSubjects(ctx, u1, []string{"live_sess_a"}); err != nil {
		t.Fatalf("repeat DeleteSubjects: %v", err)
	}
	if after, _ := st.LatestSeq(ctx, u1); after != midSeq {
		t.Fatalf("no-op delete must not emit resync: before=%d after=%d", midSeq, after)
	}
}

func TestDeleteSubjectsCleansTerminalRunsAndOrphans(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	const u1, u2 = "u_del_r1", "u_del_r2"

	seedSub := func(uid, key string) {
		t.Helper()
		if err := st.UpsertSubjectSpec(ctx, uid, botcontract.Subject{Key: key, Kind: "bot", Name: key}); err != nil {
			t.Fatalf("seed sub: %v", err)
		}
	}
	seedRun := func(uid, id, subKey, state string) {
		t.Helper()
		if err := st.CreateRun(ctx, uid, &botcontract.Run{ID: id, SubjectKey: subKey, SessionID: "s_" + id, State: state}); err != nil {
			t.Fatalf("seed run %s: %v", id, err)
		}
	}

	seedSub(u1, "k1")
	seedSub(u2, "k1")
	seedRun(u1, "r_done", "k1", botcontract.RunStateCompleted)
	seedRun(u1, "r_fail", "k1", botcontract.RunStateFailed)
	seedRun(u1, "r_run", "k1", botcontract.RunStateRunning)
	seedRun(u2, "r_other_user", "k1", botcontract.RunStateCompleted)
	if err := st.EnqueueRunInput(ctx, u1, &botcontract.RunInput{RunID: "r_done", SessionID: "s_r_done", SubjectKey: "k1", Kind: "text", Text: "hi"}); err != nil {
		t.Fatalf("enqueue input: %v", err)
	}

	if err := st.DeleteSubjects(ctx, u1, []string{"k1"}); err != nil {
		t.Fatalf("DeleteSubjects: %v", err)
	}
	for _, id := range []string{"r_done", "r_fail"} {
		if r, err := st.GetRun(ctx, u1, id); err == nil && r != nil {
			t.Fatalf("terminal run %s must be deleted, got %+v", id, r)
		}
	}
	if r, err := st.GetRun(ctx, u1, "r_run"); err != nil || r == nil || r.State != botcontract.RunStateRunning {
		t.Fatalf("non-terminal run must be preserved for runtime cancel: %+v err=%v", r, err)
	}
	if inputs, err := st.ListRunInputs(ctx, u1, "s_r_done", ""); err != nil || len(inputs) != 0 {
		t.Fatalf("run_inputs of deleted terminal runs must be deleted: %+v err=%v", inputs, err)
	}
	if r, err := st.GetRun(ctx, u2, "r_other_user"); err != nil || r == nil {
		t.Fatalf("other user's run must never be touched: %+v err=%v", r, err)
	}

	// 历史孤儿场景：subject 行已不在，但终态 run 残留 —— 再调一次同一接口也应清掉并广播 resync。
	beforeSeq, _ := st.LatestSeq(ctx, u1)
	seedRun(u1, "r_orphan_after", "k1", botcontract.RunStateCancelled)
	if err := st.DeleteSubjects(ctx, u1, []string{"k1"}); err != nil {
		t.Fatalf("DeleteSubjects orphan pass: %v", err)
	}
	if r, err := st.GetRun(ctx, u1, "r_orphan_after"); err == nil && r != nil {
		t.Fatalf("orphan terminal run must be deleted even when subject already gone: %+v", r)
	}
	evs, _ := st.EventsAfter(ctx, u1, beforeSeq, 50)
	resyncs := 0
	for _, ev := range evs {
		if ev.Type == botcontract.EventResync {
			resyncs++
		}
	}
	if resyncs != 1 {
		t.Fatalf("expected 1 resync for orphan run cleanup, got %d", resyncs)
	}

	// 再次重复删除：无行变动，不产生事件。
	midSeq, _ := st.LatestSeq(ctx, u1)
	if err := st.DeleteSubjects(ctx, u1, []string{"k1"}); err != nil {
		t.Fatal(err)
	}
	if after, _ := st.LatestSeq(ctx, u1); after != midSeq {
		t.Fatalf("repeat delete after cleanup must not emit resync: before=%d after=%d", midSeq, after)
	}
}
