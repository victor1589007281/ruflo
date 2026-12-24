package botapi

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
)

func TestTriageItemActionPublishResolveAndResumeRules(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	ctx := context.Background()
	uid := "u_triage_api"

	// 1. worker decision 在 triaging：先建 open question，publish 后变 needs_you 且不 resume。
	worker := createTestItem(t, tEnv.st, uid, botcontract.BotItem{
		Kind: "decision", Title: "扩容几个实例", State: botcontract.ItemStateTriaging,
		RunID: "run_wh_1", SessionID: "sess_wh_1", Options: []botcontract.Option{{ID: "two", Label: "扩 2 个"}},
	})
	_ = tEnv.st.CreateQuestion(ctx, uid, &botcontract.Question{
		ItemID: worker.ID, RunID: "run_wh_1", Question: worker.Title, State: botcontract.QuestionStateOpen,
	})
	if err := tEnv.st.MutateTx(ctx, uid, func(tx *botstore.Tx) error {
		return tx.UpsertRun(&botcontract.Run{
			ID: "run_wh_1", UserID: uid, SubjectKey: "subj_t1", SessionID: "sess_wh_1", State: botcontract.RunStateWaitingHuman,
		})
	}); err != nil {
		t.Fatal(err)
	}

	pubRes := decodeResp[botcontract.ActionResponse](t, doSigned(t, tEnv.srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "tr-pub-1", Kind: "triage_item", ItemID: worker.ID, Mode: "publish", Text: "分析：扩 2 个足够，建议直接批准扩 2 个",
	}))
	if !pubRes.OK || len(pubRes.Items) != 1 || pubRes.Items[0].State != botcontract.ItemStateNeedsYou {
		t.Fatalf("publish failed: %+v", pubRes)
	}
	if !strings.Contains(pubRes.Items[0].Body, "🐺 Super Bot 分析与建议") {
		t.Fatalf("publish body missing suggestion: %q", pubRes.Items[0].Body)
	}
	// 幂等再 publish 一次同目标状态：Body 不重复追加
	pub2 := decodeResp[botcontract.ActionResponse](t, doSigned(t, tEnv.srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "tr-pub-2", Kind: "triage_item", ItemID: worker.ID, Mode: "publish", Text: "另一条分析",
	}))
	if !pub2.OK || strings.Contains(pub2.Items[0].Body, "另一条分析") {
		t.Fatalf("idempotent publish leaked second text: %+v", pub2)
	}

	// 2. review 型 triaging 卡片 resolve（run 非 waiting_human）：收口但绝不 resume。
	rev := createTestItem(t, tEnv.st, uid, botcontract.BotItem{
		Kind: "review", Title: "日报已生成", State: botcontract.ItemStateTriaging, RunID: "run_done_1",
	})
	resResolve := decodeResp[botcontract.ActionResponse](t, doSigned(t, tEnv.srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "tr-res-1", Kind: "triage_item", ItemID: rev.ID, Mode: "resolve", Text: "已自动阅读并归档日报摘要",
	}))
	if !resResolve.OK || resResolve.Items[0].State != botcontract.ItemStateResolved {
		t.Fatalf("review resolve failed: %+v", resResolve)
	}
	time.Sleep(120 * time.Millisecond)
	tEnv.rt.mu.Lock()
	resumeCalls := tEnv.rt.resumeCalls
	tEnv.rt.mu.Unlock()
	if resumeCalls != 0 {
		t.Fatalf("review resolve must not resume runs, resumeCalls=%d", resumeCalls)
	}

	// 3. 非法 mode / 非 triaging 状态报错
	bad := decodeResp[botcontract.ActionResponse](t, doSigned(t, tEnv.srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "tr-bad-1", Kind: "triage_item", ItemID: rev.ID, Mode: "weird",
	}))
	if bad.OK {
		t.Fatal("invalid mode must fail")
	}

	// 4. waiting_human run 对应的 worker triaging 卡 resolve：自动唤醒一次 worker。
	w2 := createTestItem(t, tEnv.st, uid, botcontract.BotItem{
		Kind: "decision", Title: "继续等待参数", State: botcontract.ItemStateTriaging,
		RunID: "run_wh_1", SessionID: "sess_wh_1",
	})
	w2res := decodeResp[botcontract.ActionResponse](t, doSigned(t, tEnv.srv, "POST", "/api/bot/actions", uid, botcontract.ActionRequest{
		ActionID: "tr-res-2", Kind: "triage_item", ItemID: w2.ID, Mode: "resolve", Text: "Super Bot 已按建议参数自动填好，请继续收尾",
	}))
	if !w2res.OK || w2res.Items[0].State != botcontract.ItemStateResolved {
		t.Fatalf("worker resolve failed: %+v", w2res)
	}
	time.Sleep(200 * time.Millisecond)
	tEnv.rt.mu.Lock()
	resumeCalls = tEnv.rt.resumeCalls
	tEnv.rt.mu.Unlock()
	if resumeCalls != 1 {
		t.Fatalf("waiting_human worker resolve should resume exactly once, resumeCalls=%d", resumeCalls)
	}
}
