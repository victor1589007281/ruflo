package botapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestChatFastPathNeverCallsLLM(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	srv := tEnv.srv
	ctx := context.Background()
	uid := "u_fp"

	// 预置 subjects 与 open items
	seedSubject(t, tEnv.st, uid, "sub_otter", "阿獭", botcontract.SpeciesOtter, "会话排查搭档")
	seedSubject(t, tEnv.st, uid, "sub_bee", "小蜜蜂", botcontract.SpeciesBee, "性能压测")
	createTestItem(t, tEnv.st, uid, botcontract.BotItem{
		Title: "上线方案拍板", State: botcontract.ItemStateNeedsYou, SubjectKey: "sub_otter",
		Options: []botcontract.Option{{ID: "opt_a", Label: "全量上线"}, {ID: "opt_b", Label: "灰度10%"}},
	})

	cases := []struct {
		text       string
		ctxKeys    []string
		wantFast   string
		wantSubstr string
	}{
		{"派只蜜蜂压测50k", nil, "dispatch", "已派出蜜蜂"},
		{"派猫头鹰审一下代码", nil, "dispatch", "已派出猫头鹰"},
		{"催一下水獭", nil, "nudge", "下一轮生效"},
		{"催一下不存在物种河马", nil, "nudge", "想让我催哪位同事"},
		{"批准", []string{"sub_otter"}, "approve_option", "已拍板"},
		// 上面已经拍掉了一个，再建一个新项测 选2
		{"开始专注", nil, "focus", "专注"},
		{"专注", nil, "focus", "专注"},
		{"结束专注", nil, "focus", "专注"},
	}

	for _, tc := range cases {
		rec := doSigned(t, srv, "POST", "/api/bot/chat", uid, botcontract.ChatRequest{Text: tc.text, ContextKeys: tc.ctxKeys})
		if rec.Code != http.StatusOK {
			t.Fatalf("chat %q status=%d body=%s", tc.text, rec.Code, rec.Body.String())
		}
		res := decodeResp[botcontract.ChatResponse](t, rec)
		if !res.OK {
			t.Fatalf("chat %q OK=false: %+v", tc.text, res)
		}
		if res.FastPath != tc.wantFast {
			t.Fatalf("chat %q fastPath=%q, want %q", tc.text, res.FastPath, tc.wantFast)
		}
		if res.Reply == nil || !strings.Contains(res.Reply.Text, tc.wantSubstr) {
			t.Fatalf("chat %q reply=%+v, want substring %q", tc.text, res.Reply, tc.wantSubstr)
		}
		if res.UserMessage == nil || res.UserMessage.Role != "user" || res.UserMessage.ID == "" {
			t.Fatalf("chat %q userMessage missing: %+v", tc.text, res.UserMessage)
		}
	}

	// 再补一个「选2」「延后30分」「这条不用管」「批准全部」：先各建一个上下文隔离的 item 或保证唯一 open
	// 先把所有 open items 清掉再逐项测：
	open, _ := tEnv.st.ListItems(ctx, uid, []string{botcontract.ItemStateNeedsYou})
	for _, it := range open {
		_, _ = tEnv.st.UpdateItemState(ctx, uid, it.ID, 0, botcontract.ItemStateResolved, nil)
	}

	itOpt := createTestItem(t, tEnv.st, uid, botcontract.BotItem{
		Title: "选哪个方案", State: botcontract.ItemStateNeedsYou, SubjectKey: "sub_bee",
		Options: []botcontract.Option{{ID: "1", Label: "方案一"}, {ID: "2", Label: "方案二"}},
	})
	resSel := decodeResp[botcontract.ChatResponse](t, doSigned(t, srv, "POST", "/api/bot/chat", uid, botcontract.ChatRequest{Text: "选2"}))
	if resSel.FastPath != "approve_option" || !strings.Contains(resSel.Reply.Text, "方案二") {
		t.Fatalf("选2 拍板方案二失败: %+v", resSel)
	}
	gotOpt, _ := tEnv.st.GetItem(ctx, uid, itOpt.ID)
	if gotOpt.Resolution == nil || gotOpt.Resolution.OptionID != "2" {
		t.Fatalf("选2 optionID 错误: %+v", gotOpt.Resolution)
	}

	itSnz := createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "稍后看", State: botcontract.ItemStateNeedsYou})
	resSnz := decodeResp[botcontract.ChatResponse](t, doSigned(t, srv, "POST", "/api/bot/chat", uid, botcontract.ChatRequest{Text: "延后30分"}))
	if resSnz.FastPath != "snooze" || !strings.Contains(resSnz.Reply.Text, "已延后 30 分钟") {
		t.Fatalf("延后30分 失败: %+v", resSnz.Reply)
	}
	_ = itSnz

	itSup := createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "不用管", State: botcontract.ItemStateNeedsYou})
	resSup := decodeResp[botcontract.ChatResponse](t, doSigned(t, srv, "POST", "/api/bot/chat", uid, botcontract.ChatRequest{Text: "这条不用管"}))
	if resSup.FastPath != "supersede" || resSup.Reply.Text != "已忽略该项" {
		t.Fatalf("这条不用管 失败: %+v", resSup.Reply)
	}
	_ = itSup

	createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "可逆A", State: botcontract.ItemStateNeedsYou, Irreversible: false})
	createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "不可逆B", State: botcontract.ItemStateNeedsYou, Irreversible: true})
	resAll := decodeResp[botcontract.ChatResponse](t, doSigned(t, srv, "POST", "/api/bot/chat", uid, botcontract.ChatRequest{Text: "批准全部"}))
	if resAll.FastPath != "approve_all" || !strings.Contains(resAll.Reply.Text, "已通过 1 项") {
		t.Fatalf("批准全部 失败: %+v", resAll.Reply)
	}

	// 关键验收断言：fake RuntimePort 的 RunSuperBotTurn 一次都没被调用（0 LLM）
	_, _, _, turnCalls := tEnv.rt.counts()
	if turnCalls != 0 {
		t.Fatalf("fast-path must NEVER call RunSuperBotTurn, got %d calls", turnCalls)
	}

	// chat 记录确实落库（用户消息 + 回复消息）
	msgs, err := tEnv.st.ListChat(ctx, uid, 200, 0)
	if err != nil {
		t.Fatalf("ListChat: %v", err)
	}
	if len(msgs) < 20 {
		t.Fatalf("expected persisted user+assistant messages, got %d", len(msgs))
	}
}

func TestChatFastPathApproveOptionAmbiguousDoesNotGuess(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	uid := "u_amb"
	createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "事项1", State: botcontract.ItemStateNeedsYou})
	createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "事项2", State: botcontract.ItemStateNeedsYou})

	res := decodeResp[botcontract.ChatResponse](t, doSigned(t, tEnv.srv, "POST", "/api/bot/chat", uid, botcontract.ChatRequest{Text: "批准"}))
	if res.FastPath != "approve_option" || res.Reply == nil || !strings.Contains(res.Reply.Text, "多个待拍板") {
		t.Fatalf("ambiguous approve should ask for clarification: %+v", res)
	}
	_, _, _, turnCalls := tEnv.rt.counts()
	if turnCalls != 0 {
		t.Fatal("clarification must not call LLM")
	}
}

func TestChatLLMFallbackAndFailureModes(t *testing.T) {
	tEnv := newTestEnv(t, nil)
	srv := tEnv.srv
	ctx := context.Background()
	uid := "u_llm"

	// 1. LLM 正常返回（含新建 needs_you item）
	created := createTestItem(t, tEnv.st, uid, botcontract.BotItem{Title: "需要拍板的新事项", State: botcontract.ItemStateNeedsYou})
	tEnv.rt.mu.Lock()
	tEnv.rt.turnReply = "我已经为你生成了一个决策卡片，请拍板"
	tEnv.rt.turnItems = []botcontract.BotItem{created}
	tEnv.rt.turnReceipts = []botcontract.ChatReceipt{{Disposition: botcontract.DispApplied, Message: "已建卡"}}
	tEnv.rt.mu.Unlock()

	res := decodeResp[botcontract.ChatResponse](t, doSigned(t, srv, "POST", "/api/bot/chat", uid, botcontract.ChatRequest{
		Text: "帮我分析一下最近为什么支付延迟这么高，并给个改进方案", ContextKeys: []string{"sub_1"},
	}))
	if !res.OK || res.FastPath != "" || res.Reply == nil || res.Reply.Text != tEnv.rt.turnReply {
		t.Fatalf("LLM turn response wrong: %+v", res)
	}
	if len(res.Reply.Items) != 1 || res.Reply.Items[0].ID != created.ID {
		t.Fatalf("reply items should hydrate created item: %+v", res.Reply.Items)
	}
	_, _, _, turnCalls := tEnv.rt.counts()
	if turnCalls != 1 {
		t.Fatalf("RunSuperBotTurn should be called once, got %d", turnCalls)
	}

	// 2. LLM 超时失败且无产出 -> HTTP 504，user 消息保留且落 ⚠️ 警示气泡
	tEnv.rt.mu.Lock()
	tEnv.rt.turnReply = ""
	tEnv.rt.turnItems = nil
	tEnv.rt.turnReceipts = nil
	tEnv.rt.turnErr = context.DeadlineExceeded
	tEnv.rt.mu.Unlock()

	recTimeout := doSigned(t, srv, "POST", "/api/bot/chat", uid, botcontract.ChatRequest{Text: "再深入分析一下另一个复杂问题 xyz"})
	if recTimeout.Code != http.StatusGatewayTimeout {
		t.Fatalf("expected 504, got %d body=%s", recTimeout.Code, recTimeout.Body.String())
	}
	bodyTimeout := decodeResp[map[string]any](t, recTimeout)
	if bodyTimeout["ok"] != false {
		t.Fatalf("timeout body must be ok:false, got %+v", bodyTimeout)
	}
	if _, ok := bodyTimeout["partialText"]; !ok {
		t.Fatalf("timeout body must carry partialText key: %+v", bodyTimeout)
	}
	if _, ok := bodyTimeout["receipts"]; !ok {
		t.Fatalf("timeout body must carry receipts key: %+v", bodyTimeout)
	}
	msgs, _ := tEnv.st.ListChat(ctx, uid, 50, 0)
	userCount := 0
	warnCount := 0
	for _, m := range msgs {
		if m.Role == "user" && m.Text == "再深入分析一下另一个复杂问题 xyz" {
			userCount++
		}
		if m.Role == "assistant" && strings.HasPrefix(m.Text, "⚠️") {
			warnCount++
		}
	}
	if userCount != 1 {
		t.Fatalf("user message must be persisted even on 504, found %d", userCount)
	}
	if warnCount < 1 {
		t.Fatalf("expected warning bubble persisted on failure, msgs=%+v", msgs)
	}

	// 3. 部分产出 + 超时 err -> HTTP 504 ok:false + partialText + ⚠️ 前缀部分输出消息（不伪装 200 成功）
	tEnv.rt.mu.Lock()
	tEnv.rt.turnErr = context.DeadlineExceeded
	tEnv.rt.turnItems = []botcontract.BotItem{created}
	tEnv.rt.turnReply = "中断前已确认支付网关连接池耗尽"
	tEnv.rt.mu.Unlock()
	recPartial := doSigned(t, srv, "POST", "/api/bot/chat", uid, botcontract.ChatRequest{Text: "继续刚才的分析但模型会超时"})
	if recPartial.Code != http.StatusGatewayTimeout {
		t.Fatalf("partial+timeout want 504, got %d body=%s", recPartial.Code, recPartial.Body.String())
	}
	bodyPartial := decodeResp[map[string]any](t, recPartial)
	if bodyPartial["ok"] != false || bodyPartial["partialText"] != "中断前已确认支付网关连接池耗尽" {
		t.Fatalf("partial timeout body wrong: %+v", bodyPartial)
	}
	msgs, _ = tEnv.st.ListChat(ctx, uid, 50, 0)
	foundPartialBubble := false
	for _, m := range msgs {
		if m.Role == "assistant" && m.Text == partialWarningPrefix+"中断前已确认支付网关连接池耗尽" {
			foundPartialBubble = true
		}
	}
	if !foundPartialBubble {
		t.Fatalf("expected exact warning partial bubble in chat, got %+v", msgs)
	}

	// 4. 空文本 / 非法 JSON -> 400
	if rec := doSigned(t, srv, "POST", "/api/bot/chat", uid, botcontract.ChatRequest{Text: "   "}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty text want 400, got %d", rec.Code)
	}
	if rec := doSigned(t, srv, "POST", "/api/bot/chat", uid, []byte("{invalid")); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad json want 400, got %d", rec.Code)
	}
}
