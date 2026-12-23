package botattention

import (
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestTierForItem(t *testing.T) {
	cases := []struct {
		it   botcontract.BotItem
		want string
	}{
		{botcontract.BotItem{Tier: "P0", Kind: "review"}, "P0"},
		{botcontract.BotItem{Tier: "P3", Kind: "decision"}, "P3"},
		{botcontract.BotItem{Tier: "BOGUS", Kind: "review"}, "P2"},
		{botcontract.BotItem{Kind: "review"}, "P2"},
		{botcontract.BotItem{Kind: "decision"}, "P1"},
		{botcontract.BotItem{Kind: "question"}, "P1"},
		{botcontract.BotItem{Kind: "other"}, "P2"},
	}
	for _, tc := range cases {
		if got := TierForItem(tc.it); got != tc.want {
			t.Fatalf("TierForItem(%+v) = %s, want %s", tc.it, got, tc.want)
		}
	}
}

func TestShouldInterrupt(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	activeUntilFuture := botcontract.FocusState{Active: true, Until: now.Add(20 * time.Minute).Format(time.RFC3339Nano)}
	activeNoUntil := botcontract.FocusState{Active: true}
	expired := botcontract.FocusState{Active: true, Until: now.Add(-time.Minute).Format(time.RFC3339Nano)}
	inactive := botcontract.FocusState{Active: false, Until: now.Add(time.Hour).Format(time.RFC3339Nano)}

	if !ShouldInterrupt("P0", activeUntilFuture, now) || !ShouldInterrupt("P0", activeNoUntil, now) {
		t.Fatal("P0 must always interrupt")
	}
	for _, tier := range []string{"P1", "P2", "P3"} {
		if ShouldInterrupt(tier, activeUntilFuture, now) {
			t.Fatalf("%s must be suppressed during active focus", tier)
		}
		if ShouldInterrupt(tier, activeNoUntil, now) {
			t.Fatalf("%s must be suppressed when focus has no Until", tier)
		}
		if !ShouldInterrupt(tier, expired, now) {
			t.Fatalf("%s must interrupt after focus expired", tier)
		}
		if !ShouldInterrupt(tier, inactive, now) {
			t.Fatalf("%s must interrupt when focus inactive", tier)
		}
	}
}

func TestSortByAttention(t *testing.T) {
	items := []botcontract.BotItem{
		{ID: "3", Kind: "review", CreatedAt: "2026-01-01T00:00:00Z"},
		{ID: "1", Tier: "P0", Kind: "decision", CreatedAt: "2026-01-03T00:00:00Z"},
		{ID: "2", Tier: "P0", Kind: "decision", CreatedAt: "2026-01-02T00:00:00Z"},
		{ID: "4", Kind: "decision", CreatedAt: "2026-01-01T00:00:00Z"},
	}
	got := SortByAttention(items)
	wantOrder := []string{"2", "1", "4", "3"}
	for i, id := range wantOrder {
		if got[i].ID != id {
			t.Fatalf("position %d = %s, want %s (got %+v)", i, got[i].ID, id, got)
		}
	}
	if items[0].ID != "3" {
		t.Fatal("input slice must not be mutated")
	}
}

func TestBuildDigest(t *testing.T) {
	now := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	items := []botcontract.BotItem{
		{ID: "a", Kind: "decision", Title: "紧急扩容决策", State: "needs_you", Tier: "P0"},
		{ID: "b", Kind: "question", Title: "支付重试策略选择", State: "needs_you"},
		{ID: "c", Kind: "review", Title: "架构图解 v3 审阅", State: "needs_you"},
		{ID: "d", Kind: "review", Title: "已完成的审阅", State: "resolved"},
	}
	subs := []botcontract.Subject{
		{Key: "s1", Name: "赤狐", State: "blocked", Bubble: "连接池耗尽"},
		{Key: "s2", Name: "蜜蜂", State: "running"},
		{Key: "s3", Name: "松鼠", State: "idle"},
	}
	md := BuildDigest(items, subs, now)
	for _, want := range []string{"超级同事晨报", "待拍板 **2** 项", "待审阅 **1** 项", "受阻同事 **1** 位", "执行中同事 **1** 位", "P0", "P1", "紧急扩容决策", "支付重试策略选择", "架构图解 v3 审阅", "赤狐"} {
		if !strings.Contains(md, want) {
			t.Fatalf("digest missing %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "已完成的审阅") {
		t.Fatalf("digest should not include resolved item:\n%s", md)
	}

	empty := BuildDigest(nil, nil, now)
	if !strings.Contains(empty, "待拍板 **0** 项") || !strings.Contains(empty, "井然有序") {
		t.Fatalf("unexpected empty digest:\n%s", empty)
	}

	// 防超长：30 条同组事项最多列 10 条标题 + 1 条省略提示。
	many := make([]botcontract.BotItem, 30)
	for i := range many {
		many[i] = botcontract.BotItem{Kind: "review", Title: strings.Repeat("x", 3), State: "needs_you", Tier: "P2"}
	}
	capped := BuildDigest(many, nil, now)
	if strings.Count(capped, "- **xxx**") != 10 {
		t.Fatalf("expected at most 10 review lines, got %d", strings.Count(capped, "- **xxx**"))
	}
}
