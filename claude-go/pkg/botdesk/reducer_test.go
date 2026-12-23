package botdesk

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestRedPriorityNeedsYouOverRunning(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	runs := []botcontract.Run{
		{ID: "r1", SubjectKey: "s1", State: botcontract.RunStateRunning},
	}
	items := []botcontract.BotItem{
		{ID: "i1", SubjectKey: "s1", Kind: "decision", State: botcontract.ItemStateNeedsYou, Title: "先限流还是扩容？"},
		{ID: "i2", SubjectKey: "s1", Kind: "review", State: botcontract.ItemStateNeedsYou, Title: "审阅压测报告"},
	}
	obs := botcontract.SubjectObservation{
		Key: "s1", Kind: "bot", Species: "bee", Name: "蜜蜂", Busy: true, LastText: "压测中", RunID: "r1",
	}
	sub := ReduceSubject(obs, runs, items, 42, now)
	if sub.State != botcontract.SubjectNeedsYou {
		t.Fatalf("state = %q, want needs_you", sub.State)
	}
	if sub.Bubble != "先限流还是扩容？" {
		t.Fatalf("bubble = %q", sub.Bubble)
	}
	if sub.UpdatedSeq != 42 {
		t.Fatalf("UpdatedSeq = %d, want 42", sub.UpdatedSeq)
	}
	if sub.UpdatedAt != now.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("UpdatedAt = %q", sub.UpdatedAt)
	}

	// snoozed / resolved / superseded 不算 open items。
	closed := []botcontract.BotItem{
		{ID: "c1", Kind: "decision", State: botcontract.ItemStateSnoozed, Title: "已延后"},
		{ID: "c2", Kind: "decision", State: botcontract.ItemStateResolved, Title: "已解决"},
	}
	sub = ReduceSubject(obs, runs, closed, 1, now)
	if sub.State != botcontract.SubjectRunning || sub.Bubble != "压测中" {
		t.Fatalf("closed items leaked into open state: %+v", sub)
	}
}

func TestRedOnlyReviewItem(t *testing.T) {
	now := time.Now()
	sub := ReduceSubject(
		botcontract.SubjectObservation{Key: "s1"},
		nil,
		[]botcontract.BotItem{{Kind: "review", State: botcontract.ItemStateNeedsYou, Title: "支付链路修复"}},
		0, now,
	)
	if sub.State != botcontract.SubjectReview || sub.Bubble != "审阅：支付链路修复" {
		t.Fatalf("got state=%q bubble=%q", sub.State, sub.Bubble)
	}
	if sub.Kind != "bot" || sub.Species != "dog" {
		t.Fatalf("default kind/species wrong: %q %q", sub.Kind, sub.Species)
	}
}

func TestRedWaitingHumanWithoutItem(t *testing.T) {
	now := time.Now()
	runs := []botcontract.Run{{ID: "r1", SubjectKey: "s1", State: botcontract.RunStateWaitingHuman}}
	sub := ReduceSubject(botcontract.SubjectObservation{Key: "s1"}, runs, nil, 0, now)
	if sub.State != botcontract.SubjectNeedsYou || sub.Bubble != "等待人工拍板" {
		t.Fatalf("waiting_human fallback failed: %+v", sub)
	}

	// waiting_human 优先于 review item（严格顺序 ② 在 ③ 前）。
	sub = ReduceSubject(botcontract.SubjectObservation{Key: "s1"}, runs,
		[]botcontract.BotItem{{Kind: "review", State: botcontract.ItemStateNeedsYou, Title: "报告"}}, 0, now)
	if sub.State != botcontract.SubjectNeedsYou {
		t.Fatalf("waiting_human should beat review: %q", sub.State)
	}
}

func TestRedFailedAndAmbiguousLatestRunBlocked(t *testing.T) {
	now := time.Now()
	oldCompleted := botcontract.Run{
		ID: "r_old", SubjectKey: "s1", State: botcontract.RunStateCompleted,
		CreatedAt: now.Add(-time.Hour).Format(time.RFC3339Nano), UpdatedAt: now.Add(-time.Hour).Format(time.RFC3339Nano),
	}
	failed := botcontract.Run{
		ID: "r_fail", SubjectKey: "s1", State: botcontract.RunStateFailed, Error: "模型超时",
		CreatedAt: now.Add(-time.Minute).Format(time.RFC3339Nano), UpdatedAt: now.Format(time.RFC3339Nano),
	}
	// 即使失败 run 在前、completed 老 run 在后乱序传入，仍按 CreatedAt 取最新。
	sub := ReduceSubject(botcontract.SubjectObservation{Key: "s1"},
		[]botcontract.Run{failed, oldCompleted}, nil, 0, now)
	if sub.State != botcontract.SubjectBlocked || sub.Bubble != "模型超时" {
		t.Fatalf("failed latest run should block: %+v", sub)
	}

	// ambiguous → blocked；error 为空 → 默认 bubble。
	amb := failed
	amb.State = botcontract.RunStateAmbiguous
	amb.Error = ""
	sub = ReduceSubject(botcontract.SubjectObservation{Key: "s1"}, []botcontract.Run{amb}, nil, 0, now)
	if sub.State != botcontract.SubjectBlocked || sub.Bubble != "执行受阻，点击查看" {
		t.Fatalf("ambiguous should block: %+v", sub)
	}

	// 非最新老 run failed，最新 run running → running。
	runningNew := botcontract.Run{
		ID: "r_run", SubjectKey: "s1", State: botcontract.RunStateRunning,
		CreatedAt: now.Add(time.Second).Format(time.RFC3339Nano), UpdatedAt: now.Add(time.Second).Format(time.RFC3339Nano),
	}
	sub = ReduceSubject(botcontract.SubjectObservation{Key: "s1"},
		[]botcontract.Run{failed, runningNew}, nil, 0, now)
	if sub.State != botcontract.SubjectRunning {
		t.Fatalf("old failed run should not block newer running run: %q", sub.State)
	}
}

func TestRedRunningBeatsQueuedAndProgressHonesty(t *testing.T) {
	now := time.Now()
	runs := []botcontract.Run{
		{ID: "q1", SubjectKey: "s1", State: botcontract.RunStateQueued, CreatedAt: now.Add(time.Minute).Format(time.RFC3339Nano)},
		{ID: "r1", SubjectKey: "s1", State: botcontract.RunStateRunning, CreatedAt: now.Format(time.RFC3339Nano)},
	}
	sub := ReduceSubject(botcontract.SubjectObservation{Key: "s1"}, runs, nil, 0, now)
	if sub.State != botcontract.SubjectRunning || sub.Bubble != "执行中…" {
		t.Fatalf("running should beat queued: %+v", sub)
	}
	if sub.Progress != nil {
		t.Fatalf("progress must stay nil when not provided (no fake 0.5): %v", *sub.Progress)
	}

	p := 0.37
	sub = ReduceSubject(botcontract.SubjectObservation{Key: "s1", Progress: &p}, runs, nil, 0, now)
	if sub.Progress == nil || *sub.Progress != 0.37 {
		t.Fatalf("explicit progress not preserved: %v", sub.Progress)
	}

	// 只有 queued run（obs.Busy=false）→ queued。
	sub = ReduceSubject(botcontract.SubjectObservation{Key: "s1"},
		[]botcontract.Run{{ID: "q1", SubjectKey: "s1", State: botcontract.RunStateQueued}}, nil, 0, now)
	if sub.State != botcontract.SubjectQueued || sub.Bubble != "排队等待槽位…" {
		t.Fatalf("queued state wrong: %+v", sub)
	}
}

func TestRedDoneThenIdleAfter15Minutes(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	r5 := botcontract.Run{
		ID: "r_done", SubjectKey: "s1", State: botcontract.RunStateCompleted, Reply: "压测通过，p99=39ms",
		CreatedAt:  now.Add(-6 * time.Minute).Format(time.RFC3339Nano),
		FinishedAt: now.Add(-5 * time.Minute).Format(time.RFC3339Nano),
		UpdatedAt:  now.Add(-5 * time.Minute).Format(time.RFC3339Nano),
	}
	sub := ReduceSubject(botcontract.SubjectObservation{Key: "s1"}, []botcontract.Run{r5}, nil, 0, now)
	if sub.State != botcontract.SubjectDone || sub.Bubble != "刚完成：压测通过，p99=39ms" {
		t.Fatalf("5min completed should be done: %+v", sub)
	}
	if sub.RunID != "r_done" {
		t.Fatalf("RunID = %q, want r_done", sub.RunID)
	}

	// 20 分钟前完成 → idle。
	r20 := r5
	r20.FinishedAt = now.Add(-20 * time.Minute).Format(time.RFC3339Nano)
	r20.UpdatedAt = r20.FinishedAt
	sub = ReduceSubject(botcontract.SubjectObservation{Key: "s1"}, []botcontract.Run{r20}, nil, 0, now)
	if sub.State != botcontract.SubjectIdle || sub.Bubble != "空闲 · 点击派活" {
		t.Fatalf("20min completed should fall back to idle: %+v", sub)
	}

	// idle 优先用 obs.LastText。
	sub = ReduceSubject(botcontract.SubjectObservation{Key: "s1", LastText: "上一轮已完成，随时待命"}, []botcontract.Run{r20}, nil, 0, now)
	if sub.Bubble != "上一轮已完成，随时待命" {
		t.Fatalf("idle bubble should use LastText: %q", sub.Bubble)
	}

	// finishedAt 为空时回退 updatedAt。
	rUpd := r5
	rUpd.FinishedAt = ""
	sub = ReduceSubject(botcontract.SubjectObservation{Key: "s1"}, []botcontract.Run{rUpd}, nil, 0, now)
	if sub.State != botcontract.SubjectDone {
		t.Fatalf("finishedAt empty should fall back to updatedAt: %q", sub.State)
	}
}

func TestRedChineseRuneTruncation(t *testing.T) {
	now := time.Now()
	longTitle := strings.Repeat("请", 60) // 60 个中文字符（180 字节）
	sub := ReduceSubject(botcontract.SubjectObservation{Key: "s1"}, nil,
		[]botcontract.BotItem{{Kind: "decision", State: botcontract.ItemStateNeedsYou, Title: longTitle}}, 0, now)
	if n := utf8.RuneCountInString(sub.Bubble); n != 40 {
		t.Fatalf("needs_you bubble runes = %d, want 40", n)
	}
	if sub.Bubble != string([]rune(longTitle)[:40]) {
		t.Fatalf("needs_you bubble mismatch")
	}

	longErr := strings.Repeat("错", 80)
	r := botcontract.Run{
		ID: "r1", State: botcontract.RunStateFailed, Error: longErr,
		CreatedAt: now.Add(-time.Minute).Format(time.RFC3339Nano),
	}
	sub = ReduceSubject(botcontract.SubjectObservation{Key: "s1"}, []botcontract.Run{r}, nil, 0, now)
	if n := utf8.RuneCountInString(sub.Bubble); n != 50 {
		t.Fatalf("blocked bubble runes = %d, want 50", n)
	}

	longReply := strings.Repeat("果", 45)
	r2 := botcontract.Run{
		ID: "r2", State: botcontract.RunStateCompleted, Reply: longReply,
		CreatedAt: now.Add(-time.Minute).Format(time.RFC3339Nano),
		FinishedAt: now.Add(-time.Minute).Format(time.RFC3339Nano),
	}
	sub = ReduceSubject(botcontract.SubjectObservation{Key: "s1"}, []botcontract.Run{r2}, nil, 0, now)
	if !strings.HasPrefix(sub.Bubble, "刚完成：") {
		t.Fatalf("done bubble prefix: %q", sub.Bubble)
	}
	if got := strings.TrimPrefix(sub.Bubble, "刚完成："); utf8.RuneCountInString(got) != 30 {
		t.Fatalf("done summary runes = %d, want 30", utf8.RuneCountInString(got))
	}
}

func TestRedSpeciesKindDefaultsAndValidState(t *testing.T) {
	cases := map[string]string{
		"workflow":       botcontract.SpeciesOctopus,
		"agent":          botcontract.SpeciesOwl,
		"claude_session": botcontract.SpeciesOtter,
		"bot":            botcontract.SpeciesDog,
		"":               botcontract.SpeciesDog,
	}
	for kind, wantSpecies := range cases {
		sub := ReduceSubject(botcontract.SubjectObservation{Kind: kind}, nil, nil, 0, time.Now())
		if sub.Species != wantSpecies {
			t.Errorf("kind %q default species = %q, want %q", kind, sub.Species, wantSpecies)
		}
		wantKind := kind
		if wantKind == "" {
			wantKind = "bot"
		}
		if sub.Kind != wantKind {
			t.Errorf("kind = %q, want %q", sub.Kind, wantKind)
		}
	}

	valid := []string{"needs_you", "blocked", "review", "running", "queued", "done", "idle"}
	for _, s := range valid {
		if !ValidSubjectState(s) {
			t.Errorf("expected valid state %q", s)
		}
	}
	for _, s := range []string{"", "waiting_human", "completed", "needsYou", "failed"} {
		if ValidSubjectState(s) {
			t.Errorf("expected invalid subject state %q", s)
		}
	}
}

func TestRedSortSubjectsAndMergeBySeq(t *testing.T) {
	list := []botcontract.Subject{
		{Key: "k6", Name: "b", State: botcontract.SubjectIdle},
		{Key: "k3", Name: "z", State: botcontract.SubjectReview},
		{Key: "k1", Name: "c", State: botcontract.SubjectNeedsYou},
		{Key: "k2", Name: "a", State: botcontract.SubjectNeedsYou},
		{Key: "k4", Name: "m", State: botcontract.SubjectBlocked},
		{Key: "k5", Name: "x", State: botcontract.SubjectRunning},
	}
	SortSubjects(list)
	wantOrder := []string{"k2", "k1", "k4", "k3", "k5", "k6"}
	for i, k := range wantOrder {
		if list[i].Key != k {
			t.Fatalf("SortSubjects[%d] = %s, want %s (full: %+v)", i, list[i].Key, k, list)
		}
	}

	cur := []botcontract.Subject{
		{Key: "a", State: botcontract.SubjectIdle, UpdatedSeq: 10},
		{Key: "b", State: botcontract.SubjectRunning, UpdatedSeq: 5},
	}
	incoming := []botcontract.Subject{
		{Key: "a", State: botcontract.SubjectDone, UpdatedSeq: 8},  // 过期，忽略
		{Key: "b", State: botcontract.SubjectDone, UpdatedSeq: 6},  // 更新，接受
		{Key: "c", State: botcontract.SubjectIdle, UpdatedSeq: 11}, // 新 key，加入
	}
	out, ok := MergeBySeq(cur, incoming, 10)
	if !ok {
		t.Fatal("partial fresh merge should return ok=true")
	}
	byKey := map[string]botcontract.Subject{}
	for _, s := range out {
		byKey[s.Key] = s
	}
	if byKey["a"].State != botcontract.SubjectIdle || byKey["a"].UpdatedSeq != 10 {
		t.Fatalf("stale row overwrote cur: %+v", byKey["a"])
	}
	if byKey["b"].UpdatedSeq != 6 || byKey["c"].UpdatedSeq != 11 {
		t.Fatalf("fresh rows not applied: %+v", out)
	}

	// 全部过期 → ok=false，保留 cur。
	allStale := []botcontract.Subject{
		{Key: "a", State: botcontract.SubjectDone, UpdatedSeq: 1},
		{Key: "b", State: botcontract.SubjectDone, UpdatedSeq: 2},
	}
	out, ok = MergeBySeq(cur, allStale, 10)
	if ok {
		t.Fatal("all-stale snapshot should return ok=false")
	}
	for _, s := range out {
		if s.State == botcontract.SubjectDone {
			t.Fatalf("all-stale merge modified cur: %+v", out)
		}
	}

	// 空 incoming 属于正常空变更，ok=true，不覆盖 cur。
	out, ok = MergeBySeq(cur, nil, 10)
	if !ok || len(out) != 2 {
		t.Fatalf("empty incoming should be ok and keep cur: ok=%v len=%d", ok, len(out))
	}
}
