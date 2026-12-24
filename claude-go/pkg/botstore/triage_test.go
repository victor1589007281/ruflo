package botstore

import (
	"context"
	"errors"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestTriagingItemLifecycleAndQuestionClose(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	uid := "u_triage"

	it, created, err := s.CreateItem(ctx, uid, &botcontract.BotItem{
		Kind: "decision", Title: "灰度方案怎么选", Body: "背景", State: botcontract.ItemStateTriaging,
		RunID: "run_tri_1", SessionID: "sess_tri_1", Options: []botcontract.Option{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}},
	})
	if err != nil || !created || it.Version != 1 {
		t.Fatalf("CreateItem triaging failed: %+v err=%v", it, err)
	}
	boot, _, err := s.Bootstrap(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	for _, bi := range boot.Items {
		if bi.ID == it.ID {
			t.Fatal("triaging item must not appear in Bootstrap openItems")
		}
	}
	openItems, _ := s.ListItems(ctx, uid, []string{botcontract.ItemStateNeedsYou})
	if len(openItems) != 0 {
		t.Fatalf("triaging must not appear in needs_you list: %+v", openItems)
	}

	q := &botcontract.Question{ItemID: it.ID, RunID: "run_tri_1", SessionID: "sess_tri_1", Question: it.Title, State: botcontract.QuestionStateOpen}
	if err := s.CreateQuestion(ctx, uid, q); err != nil {
		t.Fatal(err)
	}

	// resolved 必须关闭 open question，并幂等
	upd, err := s.TransitionTriagingItem(ctx, uid, it.ID, 0, botcontract.ItemStateResolved, "已自动处理：重试成功", nil)
	if err != nil || upd.State != botcontract.ItemStateResolved || upd.Resolution == nil || upd.Resolution.Actor != "super-bot" {
		t.Fatalf("resolve transition failed: %+v err=%v", upd, err)
	}
	if _, qerr := s.OpenQuestionByRun(ctx, uid, "run_tri_1"); !errors.Is(qerr, botcontract.ErrNotFound) {
		t.Fatalf("open question must be closed after resolve, got %v", qerr)
	}
	again, err := s.TransitionTriagingItem(ctx, uid, it.ID, 0, botcontract.ItemStateResolved, "第二次不同文案", nil)
	if err != nil || again.Version != upd.Version || again.Resolution.Text != "已自动处理：重试成功" {
		t.Fatalf("idempotent resolve must not overwrite: %+v err=%v", again, err)
	}
	if _, err := s.TransitionTriagingItem(ctx, uid, it.ID, 0, botcontract.ItemStateNeedsYou, "回退", nil); !errors.Is(err, botcontract.ErrInvalidState) {
		t.Fatalf("resolved -> needs_you must fail ErrInvalidState, got %v", err)
	}

	// publish 路径：Body 追加建议、open question 保留
	it2 := &botcontract.BotItem{Kind: "decision", Title: "需要人拍", State: botcontract.ItemStateTriaging, RunID: "run_tri_2"}
	if _, _, err := s.CreateItem(ctx, uid, it2); err != nil {
		t.Fatal(err)
	}
	pub, err := s.TransitionTriagingItem(ctx, uid, it2.ID, 0, botcontract.ItemStateNeedsYou, "🐺 Super Bot 分析与建议：建议方案二", nil)
	if err != nil || pub.State != botcontract.ItemStateNeedsYou || pub.Version != 2 {
		t.Fatalf("publish failed: %+v err=%v", pub, err)
	}
	if pub.Body != "🐺 Super Bot 分析与建议：建议方案二" {
		t.Fatalf("publish body unexpected: %q", pub.Body)
	}
}
