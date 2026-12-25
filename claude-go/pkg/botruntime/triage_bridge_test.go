package botruntime

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	builtin "github.com/anthropic/claude-go/pkg/tool/builtin"
)

func TestWorkerDecisionAndReportEnterTriagingAndSweepFallback(t *testing.T) {
	st := openTestStore(t)
	fx := newFakeExecutor()
	ctx := context.Background()
	rt, err := New(st, fx, Config{MaxConcurrentRuns: 2, MaxTurnSlots: 4, Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()

	var decItemID string
	fx.setHook(func(c context.Context, hostRunID, sessionID, prompt string) (string, error) {
		if strings.Contains(prompt, "FIRST_TURN") {
			out, herr := rt.HandleBotTool(c, sessionID, builtin.BotToolRequestDecision, json.RawMessage(`{
				"question":"部署到哪个区？","options":[{"label":"华东"},{"label":"华北"}]
			}`))
			if herr != nil {
				return "", herr
			}
			start := strings.Index(out, "item_id=") + len("item_id=")
			end := strings.Index(out[start:], "）")
			if start < len("item_id=") || end <= 0 {
				return "", &testErr{out}
			}
			decItemID = out[start : start+end]
			// 额外汇报一次结果卡，验证 review 也先进 triaging
			rep, rerr := rt.HandleBotTool(c, sessionID, builtin.BotToolReportResult, json.RawMessage(`{
				"title":"阶段结果","summary":"已整理可选方案","verdict":"info"
			}`))
			if rerr != nil || !strings.Contains(rep, `"triage":true`) {
				return "", &testErr{"report out: " + rep}
			}
			return "已提交分诊", nil
		}
		return "done", nil
	})

	run1, _, err := rt.Dispatch(ctx, "u_tb", botcontract.DispatchRequest{Title: "测试分诊", Prompt: "FIRST_TURN"})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 5*time.Second, "run waiting_human and triage items ready", func() bool {
		if getRunState(st, "u_tb", run1.ID) != botcontract.RunStateWaitingHuman {
			return false
		}
		// run 进入 waiting_human 后 hook 仍会继续 ReportResult 第二张卡，须等两张 triaging 都落库。
		tris, err := st.ListTriagingItems(ctx, "u_tb")
		return err == nil && len(tris) == 2
	})
	_ = decItemID

	// Bootstrap 与 needs_you 都看不到分诊中的卡片
	boot, _, berr := st.Bootstrap(ctx, "u_tb")
	if berr != nil || len(boot.Items) != 0 {
		t.Fatalf("triaging items leaked into bootstrap openItems: %+v err=%v", boot, berr)
	}
	needs, _ := st.ListItems(ctx, "u_tb", []string{botcontract.ItemStateNeedsYou})
	if len(needs) != 0 {
		t.Fatalf("needs_you should be empty during triage, got %+v", needs)
	}
	tris, err := st.ListTriagingItems(ctx, "u_tb")
	if err != nil || len(tris) != 2 {
		t.Fatalf("expected 2 triaging items, got %d err=%v", len(tris), err)
	}
	for _, it := range tris {
		if it.State != botcontract.ItemStateTriaging {
			t.Fatalf("unexpected state %s", it.State)
		}
	}

	// 兜底超时清扫：把存活上限设为 1ms（卡片已创建数十毫秒），自动发布为 needs_you 并补齐 open question
	time.Sleep(5 * time.Millisecond)
	if n := rt.sweepTriagingOnce(ctx, time.Millisecond); n != 2 {
		t.Fatalf("sweepTriagingOnce published %d, want 2", n)
	}
	needsAfter, _ := st.ListItems(ctx, "u_tb", []string{botcontract.ItemStateNeedsYou})
	if len(needsAfter) != 2 {
		t.Fatalf("after sweep needs_you should have 2 items, got %d", len(needsAfter))
	}
	// 再次清扫幂等
	if n := rt.sweepTriagingOnce(ctx, triageStaleMaxAge); n != 0 {
		t.Fatalf("second sweep must be no-op, got %d", n)
	}
}

type testErr struct{ s string }

func (e *testErr) Error() string { return e.s }
