package botdesk

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
)

func projOpenStore(t *testing.T) *botstore.Store {
	t.Helper()
	st, err := botstore.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatalf("botstore.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func projFindByKey(list []botcontract.Subject, key string) (botcontract.Subject, bool) {
	for _, s := range list {
		if s.Key == key {
			return s, true
		}
	}
	return botcontract.Subject{}, false
}

func TestProjSeqOnlyChangesWhenContentChanges(t *testing.T) {
	st := projOpenStore(t)
	ctx := context.Background()
	const userID = "u_proj_seq"

	obs := botcontract.SubjectObservation{
		Key: "bot_bee_1", Kind: "bot", Species: "bee", Name: "蜜蜂", Role: "压测",
		SessionID: "sess_bee_1", Busy: true, Steer: true, Supplement: true, LastText: "压测进行中",
	}
	now := time.Now().UTC()
	run := &botcontract.Run{
		ID: "run_bee_1", SubjectKey: "bot_bee_1", SessionID: "sess_bee_1",
		State: botcontract.RunStateRunning, CreatedAt: now.Add(-time.Minute).Format(time.RFC3339Nano),
		UpdatedAt: now.Add(-time.Minute).Format(time.RFC3339Nano), StartedAt: now.Add(-time.Minute).Format(time.RFC3339Nano),
	}
	if err := st.CreateRun(ctx, userID, run); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	p := NewProjector(st, func(context.Context, string) []botcontract.SubjectObservation {
		return []botcontract.SubjectObservation{obs}
	})

	first, err := p.Project(ctx, userID)
	if err != nil {
		t.Fatalf("first Project: %v", err)
	}
	s1, ok := projFindByKey(first, "bot_bee_1")
	if !ok {
		t.Fatalf("subject bot_bee_1 missing in %+v", first)
	}
	if s1.State != botcontract.SubjectRunning || s1.Bubble != "压测进行中" {
		t.Fatalf("unexpected initial projection: %+v", s1)
	}

	// 内容完全不变，连续投影多次：UpdatedSeq 与 UpdatedAt 都必须保持第一次的值。
	for i := 0; i < 3; i++ {
		time.Sleep(5 * time.Millisecond)
		next, err := p.Project(ctx, userID)
		if err != nil {
			t.Fatalf("subsequent Project #%d: %v", i, err)
		}
		sn, ok := projFindByKey(next, "bot_bee_1")
		if !ok {
			t.Fatal("subject disappeared on repeat Project")
		}
		if sn.UpdatedSeq != s1.UpdatedSeq {
			t.Fatalf("UpdatedSeq changed on no-op Project: got %d want %d", sn.UpdatedSeq, s1.UpdatedSeq)
		}
		if sn.UpdatedAt != s1.UpdatedAt {
			t.Fatalf("UpdatedAt changed on no-op Project: got %q want %q", sn.UpdatedAt, s1.UpdatedAt)
		}
	}

	// 内容变化（bubble 改变）→ UpdatedSeq 应前进。
	obs.LastText = "压测完成一半"
	changed, err := p.Project(ctx, userID)
	if err != nil {
		t.Fatalf("Project after change: %v", err)
	}
	sc, _ := projFindByKey(changed, "bot_bee_1")
	if sc.Bubble != "压测完成一半" {
		t.Fatalf("bubble did not update: %q", sc.Bubble)
	}
	if sc.UpdatedSeq <= s1.UpdatedSeq {
		t.Fatalf("UpdatedSeq should advance after change: got %d prev %d", sc.UpdatedSeq, s1.UpdatedSeq)
	}
}

func TestProjUnobservedRegisteredKeepsSessionAndIdentity(t *testing.T) {
	st := projOpenStore(t)
	ctx := context.Background()
	const userID = "u_proj_keep"

	spec := botcontract.Subject{
		Key: "bot_owl_keep", Kind: "bot", Species: "owl", Name: "猫头鹰", Role: "代码审阅",
		Host: "本机", Color: "#6366f1", SessionID: "sess_keep_owl", RunID: "run_keep_old",
		Steer: true, Supplement: true,
	}
	if err := st.UpsertSubjectSpec(ctx, userID, spec); err != nil {
		t.Fatalf("UpsertSubjectSpec: %v", err)
	}
	r := &botcontract.Run{
		ID: "run_keep_1", SubjectKey: "bot_owl_keep", SessionID: "sess_keep_owl",
		State: botcontract.RunStateQueued,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := st.CreateRun(ctx, userID, r); err != nil {
		t.Fatalf("CreateRun: %v", err)
	}

	// observeFn 只返回另一个 subject，完全不观测 bot_owl_keep（模拟刚 Dispatch 尚未被 adapter 观测）。
	p := NewProjector(st, func(context.Context, string) []botcontract.SubjectObservation {
		return []botcontract.SubjectObservation{
			{Key: "bot_other", Kind: "bot", Species: "fox", Name: "赤狐"},
		}
	})

	out, err := p.Project(ctx, userID)
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	sub, ok := projFindByKey(out, "bot_owl_keep")
	if !ok {
		t.Fatalf("registered unobserved subject was dropped: %+v", out)
	}
	if sub.SessionID != "sess_keep_owl" {
		t.Fatalf("SessionID cleared on unobserved subject: got %q", sub.SessionID)
	}
	if sub.Name != "猫头鹰" || sub.Species != "owl" || sub.Role != "代码审阅" {
		t.Fatalf("identity fields lost on unobserved subject: %+v", sub)
	}
	// 它有 queued run → queued 状态（不是空白 idle）。
	if sub.State != botcontract.SubjectQueued {
		t.Fatalf("queued run for unobserved subject should project queued, got %q (bubble %q)", sub.State, sub.Bubble)
	}

	// observeFn panic 不应让 Project 崩溃，已注册 subject 仍保留。
	pPanic := NewProjector(st, func(context.Context, string) []botcontract.SubjectObservation {
		panic("boom in adapter")
	})
	out2, err := pPanic.Project(ctx, userID)
	if err != nil {
		t.Fatalf("Project after observe panic: %v", err)
	}
	sub2, ok := projFindByKey(out2, "bot_owl_keep")
	if !ok || sub2.SessionID != "sess_keep_owl" {
		t.Fatalf("registered subject lost after observe panic: %+v", out2)
	}
}

func TestProjNilObserveAndItemsIsolation(t *testing.T) {
	st := projOpenStore(t)
	ctx := context.Background()
	const userID = "u_proj_items"

	obs := []botcontract.SubjectObservation{
		{Key: "s_a", Kind: "bot", Name: "A"},
		{Key: "s_b", Kind: "bot", Name: "B"},
	}
	p := NewProjector(st, func(context.Context, string) []botcontract.SubjectObservation { return obs })
	if _, err := p.Project(ctx, userID); err != nil {
		t.Fatalf("seed Project: %v", err)
	}

	for _, it := range []*botcontract.BotItem{
		{Kind: "decision", State: botcontract.ItemStateNeedsYou, SubjectKey: "s_a", Title: "A 的决策"},
		{Kind: "review", State: botcontract.ItemStateNeedsYou, SubjectKey: "s_b", Title: "B 的审阅"},
	} {
		if _, _, err := st.CreateItem(ctx, userID, it); err != nil {
			t.Fatalf("CreateItem: %v", err)
		}
	}

	out, err := p.Project(ctx, userID)
	if err != nil {
		t.Fatalf("Project: %v", err)
	}
	a, _ := projFindByKey(out, "s_a")
	b, _ := projFindByKey(out, "s_b")
	if a.State != botcontract.SubjectNeedsYou || a.Bubble != "A 的决策" {
		t.Fatalf("subject A state wrong: %+v", a)
	}
	if b.State != botcontract.SubjectReview || b.Bubble != "审阅：B 的审阅" {
		t.Fatalf("subject B items leaked or wrong: %+v", b)
	}

	// nil observeFn 安全跳过。
	pNil := NewProjector(st, nil)
	outNil, err := pNil.Project(ctx, userID)
	if err != nil || len(outNil) != 2 {
		t.Fatalf("nil observeFn Project failed: len=%d err=%v", len(outNil), err)
	}
}
