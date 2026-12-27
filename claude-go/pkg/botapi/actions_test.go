package botapi

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestNewFailClosed(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	if _, err := New(Deps{Store: tEnv.st, Secret: "short"}); err == nil {
		t.Fatal("short secret must fail")
	}
	if _, err := New(Deps{Store: nil, Secret: testSecret}); err == nil {
		t.Fatal("nil store must fail")
	}
}

func TestConfirmTokenOneTimeBindingAndCrossUser(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	ctx := context.Background()
	uid := "u_confirm"
	srv := tEnv.srv

	irrev := createTestItem(t, tEnv.st, uid, botcontract.BotItem{
		Title:        "生产删除不可逆操作",
		Irreversible: true,
		State:        botcontract.ItemStateNeedsYou,
		Options:      []botcontract.Option{{ID: "yes", Label: "执行", Style: "danger"}},
		SessionID:    "sess_1",
	})

	// 1. 无 confirmToken -> 要求确认且不执行
	res1 := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "act-cf-1", Kind: "approve_item", ItemID: irrev.ID, OptionID: "yes",
	}))
	if !res1.OK || !res1.RequiresConfirm || res1.ConfirmToken == "" || res1.ExpiresAt == "" {
		t.Fatalf("expected RequiresConfirm with token: %+v", res1)
	}
	cur, _ := tEnv.st.GetItem(ctx, uid, irrev.ID)
	if cur.State != botcontract.ItemStateNeedsYou {
		t.Fatalf("item must NOT change before confirm, state=%s", cur.State)
	}

	// 2. 跨 user 使用同一明文 token（直接走 store 校验）必须拒绝
	if err := tEnv.st.ConsumeConfirmToken(ctx, "other_user", res1.ConfirmToken, computeActionHash(botcontract.ActionRequest{
		Kind: "approve_item", ItemID: irrev.ID, OptionID: "yes",
	})); err == nil {
		t.Fatal("cross-user token consume must fail")
	}

	// 3. 篡改动作参数（不同 optionId）使用同一 token -> actionHash 不匹配拒绝，且不消耗原凭证
	resWrongAct := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "act-cf-2", Kind: "approve_item", ItemID: irrev.ID, OptionID: "different", ConfirmToken: res1.ConfirmToken,
	}))
	if resWrongAct.OK {
		t.Fatalf("token with mismatched actionHash must fail: %+v", resWrongAct)
	}
	if len(resWrongAct.Results) == 0 || resWrongAct.Results[0].Code != "confirm_token_invalid" {
		t.Fatalf("expected confirm_token_invalid result, got %+v", resWrongAct)
	}

	// 4. 参数完全一致的确认 -> 成功执行并消费凭证（一次性）
	resOK := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "act-cf-3", Kind: "approve_item", ItemID: irrev.ID, OptionID: "yes", ConfirmToken: res1.ConfirmToken,
	}))
	if !resOK.OK || resOK.RequiresConfirm {
		t.Fatalf("valid confirm should succeed: %+v", resOK)
	}
	curAfter, _ := tEnv.st.GetItem(ctx, uid, irrev.ID)
	if curAfter.State != botcontract.ItemStateResolved {
		t.Fatalf("item should be resolved after confirm, got %s", curAfter.State)
	}

	// 5. 同一 confirmToken 用新的 ActionID 再次使用 -> 重放拒绝（凭证已 used）
	resReplay := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "act-cf-4", Kind: "approve_item", ItemID: irrev.ID, OptionID: "yes", ConfirmToken: res1.ConfirmToken,
	}))
	if resReplay.OK || len(resReplay.Results) == 0 || resReplay.Results[0].Code != "confirm_token_invalid" {
		t.Fatalf("second use of confirm token must fail with confirm_token_invalid: %+v", resReplay)
	}
}

func TestApproveBatchFiltersIrreversibleAndActionIDIdempotency(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	srv := tEnv.srv
	ctx := context.Background()
	uid := "u_batch"

	rev1 := createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "可逆1", State: botcontract.ItemStateNeedsYou, Options: []botcontract.Option{{ID: "ok", Label: "好", Style: "primary"}}})
	rev2 := createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "可逆2", State: botcontract.ItemStateNeedsYou})
	irr := createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "不可逆", Irreversible: true, State: botcontract.ItemStateNeedsYou})

	res := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "batch-1", Kind: "approve_batch", ItemIDs: []string{rev1.ID, rev2.ID, irr.ID},
	}))
	if !res.OK {
		t.Fatalf("batch with partial success should OK=true: %+v", res)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expect 2 resolved items, got %d", len(res.Items))
	}
	irrFound := false
	for _, r := range res.Results {
		if r.ItemID == irr.ID {
			irrFound = true
			if r.OK || r.Code != "irreversible_requires_confirm" {
				t.Fatalf("irreversible result wrong: %+v", r)
			}
		}
	}
	if !irrFound {
		t.Fatal("irreversible item must appear in Results")
	}
	irrAfter, _ := tEnv.st.GetItem(ctx, uid, irr.ID)
	if irrAfter.State != botcontract.ItemStateNeedsYou {
		t.Fatalf("irreversible item state changed in batch! %s", irrAfter.State)
	}
	rev1After, _ := tEnv.st.GetItem(ctx, uid, rev1.ID)
	if rev1After.State != botcontract.ItemStateResolved || rev1After.Resolution == nil || rev1After.Resolution.OptionID != "ok" {
		t.Fatalf("rev1 default option wrong: %+v", rev1After)
	}

	// ActionID 幂等：同一 ActionID 重复发送 nudge 只执行一次
	rcRes1 := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "nudge-idem-1", Kind: "nudge", SubjectKey: "sub_1",
	}))
	_ = rcRes1
	rcRes2 := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "nudge-idem-1", Kind: "nudge", SubjectKey: "sub_1",
	}))
	if !rcRes2.OK {
		t.Fatalf("nudge cached response not OK: %+v", rcRes2)
	}
	_, nudgeCalls, _, _ := tEnv.rt.counts()
	if nudgeCalls != 1 {
		t.Fatalf("idempotent nudge should call runtime once, got %d", nudgeCalls)
	}
}

func TestFailedActionIsRetriedNotReplayedFromCache(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	srv := tEnv.srv
	ctx := context.Background()
	uid := "u_retry"

	// A transient runtime failure with a stable actionId must not poison retries.
	tEnv.rt.nudgeErr = errors.New("rc: workers_active")
	first := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "nudge-retry-1", Kind: "nudge", SubjectKey: "sub_1",
	}))
	if first.OK || first.Message != "rc: workers_active" {
		t.Fatalf("first call should surface transient failure: %+v", first)
	}

	// Retrying with the same actionId after the cause is gone must dispatch again.
	tEnv.rt.nudgeErr = nil
	second := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "nudge-retry-1", Kind: "nudge", SubjectKey: "sub_1",
	}))
	if !second.OK {
		t.Fatalf("retry should succeed: %+v", second)
	}
	_, nudgeCalls, _, _ := tEnv.rt.counts()
	if nudgeCalls != 2 {
		t.Fatalf("failed action must not be replayed from cache, nudge calls = %d", nudgeCalls)
	}

	// After success, idempotent replay returns the cached successful response.
	third := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "nudge-retry-1", Kind: "nudge", SubjectKey: "sub_1",
	}))
	if !third.OK {
		t.Fatalf("cached success replay failed: %+v", third)
	}
	_, nudgeCalls, _, _ = tEnv.rt.counts()
	if nudgeCalls != 2 {
		t.Fatalf("successful action should be cached, nudge calls = %d", nudgeCalls)
	}

	// Legacy poisoned receipt already stored in bot.db is ignored and replaced.
	if err := tEnv.st.SaveActionResult(ctx, uid, "nudge-legacy-fail", "nudge", &botcontract.ActionResponse{OK: false, Message: "legacy cached failure"}); err != nil {
		t.Fatal(err)
	}
	recovered := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "nudge-legacy-fail", Kind: "nudge", SubjectKey: "sub_1",
	}))
	if !recovered.OK {
		t.Fatalf("legacy failed receipt should not block retry: %+v", recovered)
	}
	stored, err := tEnv.st.FindActionResult(ctx, uid, "nudge-legacy-fail")
	if err != nil || !stored.OK {
		t.Fatalf("legacy failed receipt should be replaced by success: %+v err=%v", stored, err)
	}
	_, nudgeCalls, _, _ = tEnv.rt.counts()
	if nudgeCalls != 3 {
		t.Fatalf("legacy failed receipt should trigger a real dispatch, nudge calls = %d", nudgeCalls)
	}
}

func TestCASConflictAndOtherActionKinds(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	srv := tEnv.srv
	ctx := context.Background()
	uid := "u_cas"

	it := createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "待办", State: botcontract.ItemStateNeedsYou, Options: []botcontract.Option{{ID: "a", Label: "方案A"}}})
	wrongVer := int64(99)
	resCas := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		Kind: "approve_item", ItemID: it.ID, Version: &wrongVer,
	}))
	if resCas.OK || len(resCas.Results) == 0 || resCas.Results[0].Code != "version_conflict" {
		t.Fatalf("expected version_conflict: %+v", resCas)
	}

	// answer_text
	resText := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		Kind: "answer_text", ItemID: it.ID, Text: "就按方案 B 改",
	}))
	if !resText.OK {
		t.Fatalf("answer_text failed: %+v", resText)
	}
	gotText, _ := tEnv.st.GetItem(ctx, uid, it.ID)
	if gotText.Resolution == nil || gotText.Resolution.Text != "就按方案 B 改" {
		t.Fatalf("resolution text missing: %+v", gotText.Resolution)
	}

	// reject_item
	itRej := createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "拒绝目标", State: botcontract.ItemStateNeedsYou})
	resRej := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		Kind: "reject_item", ItemID: itRej.ID, Text: "先不做了",
	}))
	if !resRej.OK || resRej.Items[0].State != botcontract.ItemStateResolved {
		t.Fatalf("reject_item failed: %+v", resRej)
	}

	// snooze_item & snooze_batch
	resSnz := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		Kind: "snooze_item", ItemID: itRej.ID, SnoozeMinutes: 10, // 已 resolved -> invalid_state
	}))
	if resSnz.OK || resSnz.Results[0].Code != "invalid_state" {
		t.Fatalf("snooze resolved item should fail invalid_state: %+v", resSnz)
	}
	itSnz := createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "待延后", State: botcontract.ItemStateNeedsYou})
	resSnzOK := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		Kind: "snooze_item", ItemID: itSnz.ID, SnoozeMinutes: 15,
	}))
	if !resSnzOK.OK || resSnzOK.Items[0].State != botcontract.ItemStateSnoozed || resSnzOK.Items[0].SnoozeUntil == "" {
		t.Fatalf("snooze_item failed: %+v", resSnzOK)
	}

	// supersede_item
	resSup := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		Kind: "supersede_item", ItemID: itSnz.ID,
	}))
	if !resSup.OK || resSup.Items[0].State != botcontract.ItemStateSupersede {
		t.Fatalf("supersede_item failed: %+v", resSup)
	}

	// set_focus
	tBool := true
	resFoc := decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		Kind: "set_focus", FocusActive: &tBool, FocusMinutes: 25,
	}))
	if !resFoc.OK {
		t.Fatalf("set_focus failed: %+v", resFoc)
	}
	fs, _ := tEnv.st.GetFocus(ctx, uid)
	if !fs.Active || fs.Until == "" {
		t.Fatalf("focus should be active with until: %+v", fs)
	}
	fBool := false
	_ = decodeResp[botcontract.ActionResponse](t, doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		Kind: "set_focus", FocusActive: &fBool,
	}))
	fs2, _ := tEnv.st.GetFocus(ctx, uid)
	if fs2.Active {
		t.Fatalf("focus should be inactive: %+v", fs2)
	}

	// 非法 kind 返回 200 OK=false
	recUnknown := doSigned(t, srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{Kind: "hack_all"})
	if recUnknown.Code != http.StatusOK {
		t.Fatalf("unsupported kind should be HTTP 200, got %d", recUnknown.Code)
	}
	resUnknown := decodeResp[botcontract.ActionResponse](t, recUnknown)
	if resUnknown.OK {
		t.Fatalf("unsupported kind should OK=false: %+v", resUnknown)
	}

	// 非法 JSON -> 400
	recBad := doSigned(t, srv, "POST", "/api/bot/actions", uid, []byte("{bad json"))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid JSON want 400, got %d", recBad.Code)
	}

	// 等待异步 ResumeForItem 完成（approve_item / answer_text 带 sessionID 才触发）
	_ = time.Second
}
