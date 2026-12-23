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
