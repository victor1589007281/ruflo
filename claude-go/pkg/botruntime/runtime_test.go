package botruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
)

// 编译期契约签名校验（零签名偏差）。
var (
	_ builtin.BotBridgeHandler                                                                                                    = (*Runtime)(nil)
	_ func(*botstore.Store, sessionapi.SessionExecutor, Config) (*Runtime, error)                                                 = New
	_ func(*Runtime, context.Context)                                                                                             = (*Runtime).Start
	_ func(*Runtime)                                                                                                              = (*Runtime).Stop
	_ func(*Runtime) error                                                                                                        = (*Runtime).Close
	_ func(*Runtime, context.Context, string, botcontract.DispatchRequest) (*botcontract.Run, botcontract.Subject, error)         = (*Runtime).Dispatch
	_ func(*Runtime, context.Context, string, string, string, string) (botcontract.ChatReceipt, error)                            = (*Runtime).SteerOrSupplement
	_ func(*Runtime, context.Context, string, string) (*botcontract.Run, error)                                                   = (*Runtime).ResumeForItem
	_ func(*Runtime, context.Context, string, string, []string) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) = (*Runtime).RunSuperBotTurn
	_ func(*Runtime) int                                                                                                          = (*Runtime).ActiveRunCount
	_ func(*Runtime) int                                                                                                          = (*Runtime).ActiveLeaseCount
	_ func(*Runtime, context.Context, string, string, json.RawMessage) (string, error)                                            = (*Runtime).HandleBotTool
	_ func(*Runtime, context.Context, string, string, int64, string) error                                                        = (*Runtime).WriteReplyFenced
)

type fakeRunCall struct {
	hostRunID string
	sessionID string
	prompt    string
}

type fakeExecutor struct {
	mu               sync.Mutex
	specs            map[string]sessionapi.Spec
	reserved         map[string]string // sessionID -> hostRunID
	reservedHost     map[string]string // hostRunID -> sessionID
	lookup           map[string]sessionapi.Run
	activeNow        int
	maxActive        int
	perSessionActive map[string]int
	maxPerSession    map[string]int
	releaseCalls     int
	createIfAbsentN  int
	ensureN          int
	injectCalls      int
	injectOK         bool
	injectErr        error
	injectedTexts    []string
	runs             []fakeRunCall
	hook             func(ctx context.Context, hostRunID, sessionID, prompt string) (string, error)
}

func newFakeExecutor() *fakeExecutor {
	return &fakeExecutor{
		specs:            make(map[string]sessionapi.Spec),
		reserved:         make(map[string]string),
		reservedHost:     make(map[string]string),
		lookup:           make(map[string]sessionapi.Run),
		perSessionActive: make(map[string]int),
		maxPerSession:    make(map[string]int),
	}
}

func (f *fakeExecutor) Get(ctx context.Context, id string) (sessionapi.Spec, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sp, ok := f.specs[id]
	if !ok {
		return sessionapi.Spec{}, fmt.Errorf("session %s not found", id)
	}
	return sp, nil
}

func (f *fakeExecutor) Ensure(ctx context.Context, spec sessionapi.Spec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.specs[spec.ID] = spec
	f.ensureN++
	return nil
}

func (f *fakeExecutor) CreateIfAbsent(ctx context.Context, spec sessionapi.Spec, expectedHash string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createIfAbsentN++
	if cur, ok := f.specs[spec.ID]; ok {
		if sessionapi.SpecHash(cur) != expectedHash {
			return fmt.Errorf("%w: %s", sessionapi.ErrTemplateMismatch, spec.ID)
		}
		return nil
	}
	f.specs[spec.ID] = spec
	return nil
}

func (f *fakeExecutor) Reserve(ctx context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cur := f.reserved[id]; cur != "" {
		return "", sessionapi.ErrBusy
	}
	hostRunID := fmt.Sprintf("host_%d", len(f.reservedHost)+1+len(f.runs))
	f.reserved[id] = hostRunID
	f.reservedHost[hostRunID] = id
	return hostRunID, nil
}

func (f *fakeExecutor) Release(ctx context.Context, id, runID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reserved[id] == runID {
		delete(f.reserved, id)
	}
	delete(f.reservedHost, runID)
	f.releaseCalls++
	return nil
}

func (f *fakeExecutor) ReservedRunID(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reserved[id]
}

func (f *fakeExecutor) Inject(ctx context.Context, runID, text string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.injectCalls++
	if f.injectErr != nil {
		return false, f.injectErr
	}
	if !f.injectOK {
		return false, nil
	}
	if _, ok := f.reservedHost[runID]; !ok {
		return false, nil
	}
	f.injectedTexts = append(f.injectedTexts, text)
	return true, nil
}

func (f *fakeExecutor) Tokens(ctx context.Context, runID string) (*sessionapi.Usage, error) {
	return &sessionapi.Usage{In: 12, Out: 34}, nil
}

func (f *fakeExecutor) Run(ctx context.Context, runID, id, text string, obs sessionapi.RunObserver) (string, error) {
	f.mu.Lock()
	f.activeNow++
	if f.activeNow > f.maxActive {
		f.maxActive = f.activeNow
	}
	f.perSessionActive[id]++
	if f.perSessionActive[id] > f.maxPerSession[id] {
		f.maxPerSession[id] = f.perSessionActive[id]
	}
	f.runs = append(f.runs, fakeRunCall{hostRunID: runID, sessionID: id, prompt: text})
	hook := f.hook
	f.mu.Unlock()

	defer func() {
		f.mu.Lock()
		f.activeNow--
		f.perSessionActive[id]--
		f.mu.Unlock()
	}()

	if hook != nil {
		return hook(ctx, runID, id, text)
	}
	return "默认完成回复", nil
}

func (f *fakeExecutor) LookupRun(sessionID, runID string) (sessionapi.Run, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.lookup[runID]
	return r, ok
}

func (f *fakeExecutor) setHook(h func(ctx context.Context, hostRunID, sessionID, prompt string) (string, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hook = h
}

func (f *fakeExecutor) stats() (maxActive, releaseCalls, createIfAbsentN int, maxPerSess map[string]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int, len(f.maxPerSession))
	for k, v := range f.maxPerSession {
		out[k] = v
	}
	return f.maxActive, f.releaseCalls, f.createIfAbsentN, out
}

func (f *fakeExecutor) runCallsFor(sessionID string) []fakeRunCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []fakeRunCall
	for _, c := range f.runs {
		if c.sessionID == sessionID {
			out = append(out, c)
		}
	}
	return out
}

func openTestStore(t *testing.T) *botstore.Store {
	t.Helper()
	st, err := botstore.Open(fmt.Sprintf("%s/bot.db", t.TempDir()))
	if err != nil {
		t.Fatalf("botstore.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func waitCond(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if cond() {
		return
	}
	t.Fatalf("等待超时（%s，%s）", timeout, desc)
}

func getRunState(st *botstore.Store, userID, runID string) string {
	r, err := st.GetRun(context.Background(), userID, runID)
	if err != nil || r == nil {
		return "?"
	}
	return r.State
}

func TestRuntimeDefaultsAndBridgeRegistration(t *testing.T) {
	st := openTestStore(t)
	fx := newFakeExecutor()
	rt, err := New(st, fx, Config{Cwd: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer rt.Stop()

	if rt.cfg.MaxConcurrentRuns != 2 || rt.cfg.MaxTurnSlots != 2 || rt.cfg.MaxQueuedTurns != 100 {
		t.Fatalf("默认并发配置不符: %+v", rt.cfg)
	}
	if rt.cfg.ModelAlias != botcontract.DefaultModelAlias {
		t.Fatalf("默认 ModelAlias 不符: %q", rt.cfg.ModelAlias)
	}

	// 校验 New 内部已把自身注册为 builtin 的全局桥接处理器：
	// 通过 RegisterBaseToolsWithStore 注册 bot 工具并经 Tool.Call 直接路由回 rt.HandleBotTool。
	_, sub, derr := rt.Dispatch(context.Background(), "u_reg", botcontract.DispatchRequest{
		SubjectKey: "subj_for_bridge_test", Title: "桥接测试同事", Prompt: "打个招呼",
	})
	if derr != nil {
		t.Fatal(derr)
	}
	waitCond(t, 3*time.Second, "桥接测试 worker 跑完", func() bool {
		calls := fx.runCallsFor(sub.SessionID)
		return len(calls) > 0 && !rt.isSessionBusy(sub.SessionID)
	})

	reg := tool.NewRegistry()
	builtin.RegisterBaseToolsWithStore(reg, nil, nil)
	tl, ok := reg.Get(builtin.BotToolListSubjects)
	if !ok {
		t.Fatal("builtin registry 缺少 bot_list_subjects")
	}
	res, callErr := tl.Call(context.Background(), json.RawMessage(`{}`), &tool.ToolContext{SessionID: sub.SessionID})
	if callErr != nil || res == nil || res.IsError || !strings.Contains(res.Content, "subj_for_bridge_test") {
		t.Fatalf("经 builtin Tool.Call 路由到 HandleBotTool 失败: err=%v res=%+v", callErr, res)
	}
}

func TestT14ConcurrencyDecisionAndResume(t *testing.T) {
	st := openTestStore(t)
	fx := newFakeExecutor()
	ctx := context.Background()
	rt, err := New(st, fx, Config{MaxConcurrentRuns: 2, MaxTurnSlots: 2, MaxQueuedTurns: 100, Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()

	// ---- 第一阶段：5 个 worker 并发派活，严格验证 L1<=2、L2 lease<=2、exec 并发 Run<=2 ----
	arrived := make(chan string, 16)
	releaseCh := make(chan struct{})
	fx.setHook(func(c context.Context, hostRunID, sessionID, prompt string) (string, error) {
		arrived <- sessionID
		select {
		case <-releaseCh:
			return "并发批任务完成:" + sessionID, nil
		case <-c.Done():
			return "", c.Err()
		}
	})

	runIDs := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		run, sub, derr := rt.Dispatch(ctx, "u_conc", botcontract.DispatchRequest{
			SubjectKey: fmt.Sprintf("conc_sub_%d", i),
			Title:      fmt.Sprintf("并发任务%d", i),
			Prompt:     fmt.Sprintf("执行并发任务 %d", i),
			Species:    botcontract.SpeciesDog,
		})
		if derr != nil {
			t.Fatalf("Dispatch %d: %v", i, derr)
		}
		runIDs = append(runIDs, run.ID)
		_ = sub
	}

	// 等到恰好 2 个 run 进入 exec.Run，其余 3 个在闸外排队。
	var firstTwo []string
	deadline := time.After(3 * time.Second)
	for len(firstTwo) < 2 {
		select {
		case s := <-arrived:
			firstTwo = append(firstTwo, s)
		case <-deadline:
			t.Fatalf("前 2 个 worker 未及时进入执行，仅到达 %d", len(firstTwo))
		}
	}
	// 给潜在的第 3 个执行留一个时间窗，验证不会被放进 exec.Run。
	select {
	case s := <-arrived:
		t.Fatalf("L1/L2 并发闸失守：不应提前放进第 3 个执行（session=%s）", s)
	case <-time.After(150 * time.Millisecond):
	}
	if n := rt.ActiveRunCount(); n != 2 {
		t.Fatalf("ActiveRunCount 期望 2，实际 %d", n)
	}
	if n := rt.ActiveLeaseCount(); n != 2 {
		t.Fatalf("ActiveLeaseCount 期望 2，实际 %d", n)
	}
	close(releaseCh)

	waitCond(t, 8*time.Second, "5 个并发 run 全部 completed", func() bool {
		for _, id := range runIDs {
			if getRunState(st, "u_conc", id) != botcontract.RunStateCompleted {
				return false
			}
		}
		return true
	})
	maxActive, releaseCalls, _, _ := fx.stats()
	if maxActive > 2 {
		t.Fatalf("fake exec 观测到并发 Run=%d，超过上限 2", maxActive)
	}
	waitCond(t, 2*time.Second, "L1/L2 计数归零", func() bool {
		return rt.ActiveRunCount() == 0 && rt.ActiveLeaseCount() == 0
	})
	if releaseCalls != 5 {
		t.Fatalf("exec.Release 调用次数期望 5，实际 %d", releaseCalls)
	}

	// ---- 第二阶段：bot_request_decision → waiting_human → AnswerQuestionForItem → ResumeForItem ----
	var decisionItemID string
	fx.setHook(func(c context.Context, hostRunID, sessionID, prompt string) (string, error) {
		if strings.Contains(prompt, "是否需要拍板") || strings.Contains(prompt, "评审新架构") {
			out, herr := rt.HandleBotTool(c, sessionID, builtin.BotToolRequestDecision, json.RawMessage(`{
				"question":"选择灰度发布还是全量发布？",
				"options":[{"label":"灰度发布"},{"label":"全量发布","style":"primary"}],
				"context":"影响 5% 或全部用户",
				"tier":"P1"
			}`))
			if herr != nil {
				return "", herr
			}
			if !strings.Contains(out, "已提交人工拍板（item_id=") || !strings.Contains(out, "立即结束本轮回复") {
				return "", fmt.Errorf("bot_request_decision 返回文案不符: %s", out)
			}
			// 从返回中提取 item_id 供断言使用。
			start := strings.Index(out, "item_id=") + len("item_id=")
			end := strings.Index(out[start:], "）")
			if start >= len("item_id=") && end > 0 {
				decisionItemID = out[start : start+end]
			}
			return "正在等待人工拍板，本轮先到这里。", nil
		}
		// 恢复轮：验证 prompt 包含拍板结果，并调用 bot_report_result 汇报。
		if !strings.Contains(prompt, "【人工拍板结果】") || !strings.Contains(prompt, "灰度发布") || !strings.Contains(prompt, "请按此决定继续执行") {
			return "", fmt.Errorf("恢复轮 prompt 缺少拍板结果上下文: %s", prompt)
		}
		repOut, rerr := rt.HandleBotTool(c, sessionID, builtin.BotToolReportResult, json.RawMessage(`{
			"title":"灰度发布已完成",
			"summary":"已按人工决定完成 5% 灰度发布",
			"verdict":"pass"
		}`))
		if rerr != nil || !strings.Contains(repOut, `"ok":true`) {
			return "", fmt.Errorf("bot_report_result 调用失败: %v %s", rerr, repOut)
		}
		return "已按灰度发布方案执行完毕。", nil
	})

	run1, sub1, err := rt.Dispatch(ctx, "u_dec", botcontract.DispatchRequest{
		Title:  "架构评审与发布",
		Prompt: "评审新架构并判断是否需要拍板",
	})
	if err != nil {
		t.Fatal(err)
	}
	sessID := sub1.SessionID

	waitCond(t, 5*time.Second, "run1 进入 waiting_human", func() bool {
		return getRunState(st, "u_dec", run1.ID) == botcontract.RunStateWaitingHuman
	})
	// worker 挂起后必须已释放 lease、host 占位与 L1 槽。
	waitCond(t, 3*time.Second, "挂起后释放 lease/L1/占位", func() bool {
		return rt.ActiveRunCount() == 0 && rt.ActiveLeaseCount() == 0 && fx.ReservedRunID(sessID) == ""
	})

	if decisionItemID == "" {
		items, lerr := st.ListItems(ctx, "u_dec", []string{botcontract.ItemStateNeedsYou})
		if lerr == nil && len(items) > 0 {
			decisionItemID = items[0].ID
		}
	}
	if decisionItemID == "" {
		t.Fatal("未找到 bot_request_decision 生成的拍板卡片")
	}
	it, err := st.GetItem(ctx, "u_dec", decisionItemID)
	if err != nil {
		t.Fatal(err)
	}
	if it.Kind != "decision" || it.State != botcontract.ItemStateTriaging || it.SessionID != sessID || it.RunID != run1.ID {
		t.Fatalf("decision item 分诊前置字段不符（应先进 triaging）: %+v", it)
	}
	if len(it.Options) != 2 || it.Options[0].ID != "opt1" {
		t.Fatalf("options 自动生成 ID 不符: %+v", it.Options)
	}
	// 拍板问题落库为 open，并关联 item / run。
	oq, qerr := st.OpenQuestionByRun(ctx, "u_dec", run1.ID)
	if qerr != nil || oq == nil || oq.State != botcontract.QuestionStateOpen || oq.ItemID != decisionItemID {
		t.Fatalf("open question 未找到或不匹配: q=%+v err=%v", oq, qerr)
	}

	// 分诊中不允许用户答题；由 Super Bot 分诊发布为 needs_you 后才可拍板。
	if _, _, perr := st.AnswerQuestionForItem(ctx, "u_dec", decisionItemID, "opt1", "先小流量验证", 0, "tester"); perr == nil {
		t.Fatal("triaging 状态下不应允许直接 AnswerQuestionForItem")
	}
	if itemsOpen, _ := st.ListItems(ctx, "u_dec", []string{botcontract.ItemStateNeedsYou}); len(itemsOpen) != 0 {
		t.Fatal("triaging 分诊卡不应出现在 needs_you 列表中")
	}
	it, err = st.TransitionTriagingItem(ctx, "u_dec", decisionItemID, it.Version, botcontract.ItemStateNeedsYou, "Super Bot 分析：倾向灰度发布", nil)
	if err != nil || it.State != botcontract.ItemStateNeedsYou {
		t.Fatalf("triage publish 转 needs_you 失败: %+v err=%v", it, err)
	}
	if !strings.Contains(it.Body, "Super Bot 分析") {
		t.Fatalf("发布后 Body 未附 Super Bot 建议: %q", it.Body)
	}
	_, answeredItem, aerr := st.AnswerQuestionForItem(ctx, "u_dec", decisionItemID, "opt1", "先小流量验证", it.Version, "tester")
	if aerr != nil {
		t.Fatalf("AnswerQuestionForItem: %v", aerr)
	}
	if answeredItem.State != botcontract.ItemStateResolved {
		t.Fatalf("答题后 item 应为 resolved，实际 %s", answeredItem.State)
	}

	resRun, rerr := rt.ResumeForItem(ctx, "u_dec", decisionItemID)
	if rerr != nil || resRun == nil {
		t.Fatalf("ResumeForItem: run=%v err=%v", resRun, rerr)
	}
	if resRun.SessionID != sessID {
		t.Fatalf("ResumeForItem 必须复用同一 sessionID：期望 %s，实际 %s", sessID, resRun.SessionID)
	}
	if resRun.ID == run1.ID || resRun.ParentRunID != run1.ID {
		t.Fatalf("ResumeForItem 应新建关联 runs 行：new=%+v old=%s", resRun, run1.ID)
	}

	waitCond(t, 5*time.Second, "恢复轮 run completed", func() bool {
		return getRunState(st, "u_dec", resRun.ID) == botcontract.RunStateCompleted
	})
	finalRun, err := st.GetRun(ctx, "u_dec", resRun.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(finalRun.Reply, "灰度发布") {
		t.Fatalf("恢复轮 reply 不符: %q", finalRun.Reply)
	}
	if finalRun.ResultCard == nil || finalRun.ResultCard.Title != "灰度发布已完成" {
		t.Fatalf("ResultCard 未写入 run: %+v", finalRun.ResultCard)
	}

	// 校验 review 卡片已生成且配置正确。
	allItems, lerr := st.ListItems(ctx, "u_dec", nil)
	if lerr != nil {
		t.Fatal(lerr)
	}
	foundReview := false
	for _, it := range allItems {
		if it.Kind == "review" && it.RunID == resRun.ID {
			foundReview = true
			if it.State != botcontract.ItemStateTriaging || it.DedupeKey != "review:"+resRun.ID || len(it.Options) != 2 {
				t.Fatalf("review item 字段不符: %+v", it)
			}
		}
	}
	if !foundReview {
		t.Fatal("bot_report_result 未生成 review 卡片")
	}

	// 同一会话绝不并发执行多个 turn。
	_, _, _, maxPerSess := fx.stats()
	if maxPerSess[sessID] > 1 {
		t.Fatalf("同一 session %s 出现并发 turn: %d", sessID, maxPerSess[sessID])
	}
	// 原 waiting_human run 已被收口为 completed（或保留 completed）。
	oldRun, _ := st.GetRun(ctx, "u_dec", run1.ID)
	if oldRun == nil || oldRun.State != botcontract.RunStateCompleted {
		t.Fatalf("原 waiting_human run 未收口 completed: %+v", oldRun)
	}

	// ResumeForItem 对纯外部无 session 卡片的安全兜底：返回 (nil, nil) 不 panic。
	plain := &botcontract.BotItem{ID: "it_plain", Kind: "decision", Title: "纯外部卡片", State: botcontract.ItemStateNeedsYou}
	if _, _, cerr := st.CreateItem(ctx, "u_dec", plain); cerr != nil {
		t.Fatal(cerr)
	}
	gotNilRun, nilErr := rt.ResumeForItem(ctx, "u_dec", plain.ID)
	if nilErr != nil || gotNilRun != nil {
		t.Fatalf("纯外部无 session 卡片应返回 (nil, nil)，实际 run=%v err=%v", gotNilRun, nilErr)
	}
}

func TestT09SteerOrSupplementDispositions(t *testing.T) {
	st := openTestStore(t)
	fx := newFakeExecutor()
	ctx := context.Background()
	rt, err := New(st, fx, Config{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()

	// 不存在的 subject → ErrNotFound。
	if _, err := rt.SteerOrSupplement(ctx, "u_t09", "missing_subject", "hi", "auto"); !errors.Is(err, botcontract.ErrNotFound) {
		t.Fatalf("不存在 subject 期望 ErrNotFound，实际 %v", err)
	}

	blockCh := make(chan struct{})
	startedCh := make(chan string, 4)
	fx.setHook(func(c context.Context, hostRunID, sessionID, prompt string) (string, error) {
		startedCh <- prompt
		if strings.Contains(prompt, "基础任务") {
			select {
			case <-blockCh:
			case <-c.Done():
				return "", c.Err()
			}
		}
		return "本轮输出: " + prompt, nil
	})

	run1, sub, err := rt.Dispatch(ctx, "u_t09", botcontract.DispatchRequest{
		SubjectKey: "subj_t09",
		Title:      "基础任务",
		Prompt:     "基础任务：先做着",
	})
	if err != nil {
		t.Fatal(err)
	}
	sessID := sub.SessionID

	<-startedCh
	// 确保 host 侧 ReservedRunID 已就绪（Reserve 在 Run 之前）。
	waitCond(t, 2*time.Second, "ReservedRunID 非空", func() bool {
		return fx.ReservedRunID(sessID) != ""
	})

	// 1) busy + Inject=false → supplement_queued + 「下一轮生效」+ 落 run_inputs(kind=supplement, state=queued)。
	fx.mu.Lock()
	fx.injectOK = false
	fx.mu.Unlock()
	rc1, err := rt.SteerOrSupplement(ctx, "u_t09", sub.Key, "补充：先别改接口", "auto")
	if err != nil {
		t.Fatal(err)
	}
	if rc1.Disposition != botcontract.DispSupplementQueued || !strings.Contains(rc1.Message, "下一轮生效") {
		t.Fatalf("Inject=false 期望 supplement_queued 且含下一轮生效，实际 %+v", rc1)
	}
	inputs, lerr := st.ListRunInputs(ctx, "u_t09", sessID, "queued")
	if lerr != nil {
		t.Fatal(lerr)
	}
	foundSupp := false
	for _, in := range inputs {
		if in.Kind == "supplement" && in.State == "queued" && strings.Contains(in.Text, "先别改接口") {
			foundSupp = true
		}
	}
	if !foundSupp {
		t.Fatalf("run_inputs 未落 queued supplement: %+v", inputs)
	}

	// 2) busy + Inject=true → steered，且不额外制造 queued supplement。
	fx.mu.Lock()
	fx.injectOK = true
	fx.mu.Unlock()
	rc2, err := rt.SteerOrSupplement(ctx, "u_t09", sub.Key, "插话：优先看日志", "steer")
	if err != nil {
		t.Fatal(err)
	}
	if rc2.Disposition != botcontract.DispSteered {
		t.Fatalf("Inject=true 期望 steered，实际 %+v", rc2)
	}
	fx.mu.Lock()
	injCount := len(fx.injectedTexts)
	fx.mu.Unlock()
	if injCount != 1 {
		t.Fatalf("Inject 文本未到达 executor，injected=%d", injCount)
	}

	// 释放第一轮，让它 completed。
	close(blockCh)
	waitCond(t, 5*time.Second, "第一轮 completed", func() bool {
		return getRunState(st, "u_t09", run1.ID) == botcontract.RunStateCompleted
	})
	waitCond(t, 2*time.Second, "会话空闲（占位已释放）", func() bool {
		return !rt.isSessionBusy(sessID) && fx.ReservedRunID(sessID) == ""
	})

	// 3) mode=supplement（即使空闲）也只入队，不起新轮。
	beforeCalls := len(fx.runCallsFor(sessID))
	rc3, err := rt.SteerOrSupplement(ctx, "u_t09", sub.Key, "离线补充：记得补测试", "supplement")
	if err != nil || rc3.Disposition != botcontract.DispSupplementQueued {
		t.Fatalf("mode=supplement 期望 supplement_queued，实际 %+v err=%v", rc3, err)
	}
	time.Sleep(100 * time.Millisecond)
	if len(fx.runCallsFor(sessID)) != beforeCalls {
		t.Fatal("mode=supplement 不应立即触发新 turn")
	}

	// 4) 空闲 + mode=auto → started_new_turn，复用原 sessionID，并消费此前 queued 的补充。
	rc4, err := rt.SteerOrSupplement(ctx, "u_t09", sub.Key, "继续推进收尾", "auto")
	if err != nil {
		t.Fatal(err)
	}
	if rc4.Disposition != botcontract.DispStartedNewTurn || rc4.RunID == "" || rc4.RunID == run1.ID {
		t.Fatalf("空闲 auto 期望 started_new_turn 新 runID，实际 %+v", rc4)
	}
	waitCond(t, 5*time.Second, "新轮 completed", func() bool {
		return getRunState(st, "u_t09", rc4.RunID) == botcontract.RunStateCompleted
	})
	calls := fx.runCallsFor(sessID)
	lastCall := calls[len(calls)-1]
	if !strings.Contains(lastCall.prompt, "继续推进收尾") {
		t.Fatalf("新轮 prompt 缺少用户催办原文: %q", lastCall.prompt)
	}
	if !strings.Contains(lastCall.prompt, "先别改接口") || !strings.Contains(lastCall.prompt, "记得补测试") {
		t.Fatalf("新轮未消费 queued 的补充要求: %q", lastCall.prompt)
	}
	// 所有 turn 均在原 sessionID 上执行。
	for _, c := range calls {
		if c.sessionID != sessID {
			t.Fatalf("会话漂移: 期望 %s，实际 %s", sessID, c.sessionID)
		}
	}
}

func TestWriteReplyFenced(t *testing.T) {
	st := openTestStore(t)
	fx := newFakeExecutor()
	ctx := context.Background()
	rt, err := New(st, fx, Config{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()

	run, _, err := rt.Dispatch(ctx, "u_fence", botcontract.DispatchRequest{Title: "fencing", Prompt: "干活"})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 3*time.Second, "run completed", func() bool {
		return getRunState(st, "u_fence", run.ID) == botcontract.RunStateCompleted
	})
	cur, err := st.GetRun(ctx, "u_fence", run.ID)
	if err != nil {
		t.Fatal(err)
	}
	origReply := cur.Reply

	// 旧 token（小于当前 fence_token）必须被拒绝并包装 ErrForbidden。
	err = rt.WriteReplyFenced(ctx, "u_fence", run.ID, cur.FenceToken-1, "旧持有者迟到的写回")
	if err == nil || !errors.Is(err, botcontract.ErrForbidden) {
		t.Fatalf("旧 fence_token 写回应返回 ErrForbidden，实际 %v", err)
	}
	// 把 fence_token 提升模拟新 owner 接管后再测一次旧 token。
	cur.FenceToken += 5
	if uerr := st.MutateTx(ctx, "u_fence", func(tx *botstore.Tx) error { return tx.UpsertRun(cur) }); uerr != nil {
		t.Fatal(uerr)
	}
	if err := rt.WriteReplyFenced(ctx, "u_fence", run.ID, 1, "旧 token 1"); !errors.Is(err, botcontract.ErrForbidden) {
		t.Fatalf("token=1 过期后应拒绝，实际 %v", err)
	}
	// 正确 token 成功写入。
	if err := rt.WriteReplyFenced(ctx, "u_fence", run.ID, cur.FenceToken, "新持有者合法写回"); err != nil {
		t.Fatalf("正确 fence_token 写回失败: %v", err)
	}
	after, _ := st.GetRun(ctx, "u_fence", run.ID)
	if after.Reply != "新持有者合法写回" {
		t.Fatalf("正确 token 写回未生效: %q", after.Reply)
	}
	_ = origReply
}

func TestSnoozeSweeperWakesDueItems(t *testing.T) {
	st := openTestStore(t)
	fx := newFakeExecutor()
	ctx := context.Background()
	rt, err := New(st, fx, Config{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()
	rt.noteUser("u_snooze")

	// 已到期卡片（snooze_until 为过去时间）与未到期卡片各一张。
	due := &botcontract.BotItem{
		ID: "it_snooze_due", Kind: "decision", Title: "到期卡片", State: botcontract.ItemStateNeedsYou, Tier: botcontract.TierP2,
	}
	if _, _, err := st.CreateItem(ctx, "u_snooze", due); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SnoozeItem(ctx, "u_snooze", due.ID, 0, time.Now().Add(-2*time.Second)); err != nil {
		t.Fatalf("SnoozeItem 过去时间: %v", err)
	}

	future := &botcontract.BotItem{
		ID: "it_snooze_future", Kind: "decision", Title: "未到期卡片", State: botcontract.ItemStateNeedsYou, Tier: botcontract.TierP2,
	}
	if _, _, err := st.CreateItem(ctx, "u_snooze", future); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SnoozeItem(ctx, "u_snooze", future.ID, 0, time.Now().Add(1*time.Hour)); err != nil {
		t.Fatalf("SnoozeItem 未来时间: %v", err)
	}

	rt.Start(ctx)
	rt.Start(ctx) // 幂等验证：重复调用不 panic、不重复起循环。

	waitCond(t, 3*time.Second, "snooze 到期卡片在 1.5s 左右被唤醒为 needs_you", func() bool {
		it, err := st.GetItem(ctx, "u_snooze", due.ID)
		return err == nil && it.State == botcontract.ItemStateNeedsYou && it.SnoozeUntil == ""
	})
	fit, _ := st.GetItem(ctx, "u_snooze", future.ID)
	if fit == nil || fit.State != botcontract.ItemStateSnoozed {
		t.Fatalf("未到期卡片不应被唤醒: %+v", fit)
	}
}

func TestRunSuperBotTurnAndBridgeTools(t *testing.T) {
	st := openTestStore(t)
	fx := newFakeExecutor()
	ctx := context.Background()
	rt, err := New(st, fx, Config{MaxConcurrentRuns: 1, MaxTurnSlots: 2, Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()

	// 预先造一位同事供 bot_dispatch / bot_nudge_subject / bot_list_subjects 查询。
	fx.setHook(func(c context.Context, hostRunID, sessionID, prompt string) (string, error) {
		return "worker 正常回复", nil
	})
	_, workerSub, err := rt.Dispatch(ctx, "u_sb", botcontract.DispatchRequest{
		SubjectKey: "subj_worker_1", Title: "预置同事", Prompt: "预置后台任务", Species: botcontract.SpeciesOwl,
	})
	if err != nil {
		t.Fatal(err)
	}

	fx.setHook(func(c context.Context, hostRunID, sessionID, prompt string) (string, error) {
		// 预置 worker 若与下面的 setHook 竞争，不应执行 Super Bot 专属脚本。
		if sessionID != botcontract.SuperBotSessionID {
			return "worker 正常回复", nil
		}
		// 1) bot_list_subjects
		lsOut, lerr := rt.HandleBotTool(c, sessionID, builtin.BotToolListSubjects, json.RawMessage(`{}`))
		if lerr != nil || !strings.Contains(lsOut, "subj_worker_1") {
			return "", fmt.Errorf("bot_list_subjects 失败: %v %s", lerr, lsOut)
		}
		// 2) bot_request_decision（Super Bot 模式：只建卡片，不把 run 挂起）
		dOut, derr := rt.HandleBotTool(c, sessionID, builtin.BotToolRequestDecision, json.RawMessage(`{
			"question":"需要我给 A 项目加派一位同事吗？",
			"options":[{"label":"加派"},{"label":"暂不加派"}]
		}`))
		if derr != nil || !strings.Contains(dOut, "已创建待拍板卡片") {
			return "", fmt.Errorf("Super Bot decision 失败: %v %s", derr, dOut)
		}
		// 3) bot_nudge_subject → 收集 receipt（worker 空闲则 started_new_turn）
		nOut, nerr := rt.HandleBotTool(c, sessionID, builtin.BotToolNudgeSubject, json.RawMessage(`{
			"subjectKey":"subj_worker_1","text":"汇报一下进度","mode":"supplement"
		}`))
		if nerr != nil || !strings.Contains(nOut, botcontract.DispSupplementQueued) {
			return "", fmt.Errorf("bot_nudge_subject 失败: %v %s", nerr, nOut)
		}
		// 4) bot_focus 开关切换
		fOut, ferr := rt.HandleBotTool(c, sessionID, builtin.BotToolFocus, json.RawMessage(`{"active":true,"minutes":25}`))
		if ferr != nil || !strings.Contains(fOut, `"active":true`) {
			return "", fmt.Errorf("bot_focus 失败: %v %s", ferr, fOut)
		}
		return "我已为你准备了一张拍板卡，并催了一下同事。", nil
	})

	reply, items, receipts, err := rt.RunSuperBotTurn(ctx, "u_sb", "帮我看看 A 项目要不要加人", []string{"subj_worker_1"})
	if err != nil {
		t.Fatalf("RunSuperBotTurn: %v", err)
	}
	if !strings.Contains(reply, "拍板卡") {
		t.Fatalf("Super Bot reply 不符: %q", reply)
	}
	if len(items) != 1 || items[0].Kind != "decision" {
		t.Fatalf("RunSuperBotTurn 应收集到 1 张 decision 卡片，实际 %+v", items)
	}
	if len(receipts) != 1 || receipts[0].Disposition != botcontract.DispSupplementQueued {
		t.Fatalf("RunSuperBotTurn 应收集到 1 条 nudge receipt，实际 %+v", receipts)
	}
	// Super Bot 不占 worker L1 槽（预置 worker 若刚收尾，给短暂的并发收尾窗口）。
	waitCond(t, 2*time.Second, "Super Bot 结束后 L1/L2 计数归零", func() bool {
		return rt.ActiveRunCount() == 0 && rt.ActiveLeaseCount() == 0
	})
	// Spec 检查。
	sp, gerr := fx.Get(ctx, botcontract.SuperBotSessionID)
	if gerr != nil || sp.Name != "Super Bot·头狼" || sp.ToolProfile != "chat" || sp.AllowedTools == nil || len(*sp.AllowedTools) != len(superBotAllowedTools) {
		t.Fatalf("Super Bot Spec 不符: %+v err=%v", sp, gerr)
	}
	// 中枢 run 本身应为 completed 而非 waiting_human。
	sbRuns, lerr := st.ListRuns(ctx, "u_sb", botcontract.SuperBotSubjectKey, nil, 10)
	if lerr != nil || len(sbRuns) == 0 || sbRuns[0].State != botcontract.RunStateCompleted {
		t.Fatalf("Super Bot run 应为 completed: %+v err=%v", sbRuns, lerr)
	}

	// bot_list_items / bot_snooze_item 直接验证。
	liOut, liErr := rt.HandleBotTool(ctx, botcontract.SuperBotSessionID, builtin.BotToolListItems, json.RawMessage(`{"states":["needs_you"]}`))
	if liErr != nil || !strings.Contains(liOut, items[0].ID) {
		t.Fatalf("bot_list_items 未包含 decision 卡片: %v %s", liErr, liOut)
	}
	snOut, snErr := rt.HandleBotTool(ctx, botcontract.SuperBotSessionID, builtin.BotToolSnoozeItem, json.RawMessage(fmt.Sprintf(`{"itemId":%q,"minutes":15}`, items[0].ID)))
	if snErr != nil || !strings.Contains(snOut, botcontract.ItemStateSnoozed) {
		t.Fatalf("bot_snooze_item 失败: %v %s", snErr, snOut)
	}
	_ = workerSub

	// 通过 builtin tool.Registry 注册后经由 Tool.Call 路由到 HandleBotTool 全链路验证。
	reg := tool.NewRegistry()
	builtin.RegisterBaseToolsWithStore(reg, nil, nil)
	for _, name := range []string{
		builtin.BotToolRequestDecision, builtin.BotToolReportResult, builtin.BotToolDispatch,
		builtin.BotToolListSubjects, builtin.BotToolListItems, builtin.BotToolNudgeSubject,
		builtin.BotToolSnoozeItem, builtin.BotToolFocus,
	} {
		if _, ok := reg.Get(name); !ok {
			t.Fatalf("RegisterBaseToolsWithStore 未注册 %s", name)
		}
	}
}

func TestFailClassificationAmbiguousNeverResends(t *testing.T) {
	ctx := context.Background()

	// 1) 网络不确定错误 + RunStateReader 查不到确定终态 → ambiguous，绝不自动重发。
	st1 := openTestStore(t)
	fx1 := newFakeExecutor()
	fx1.setHook(func(c context.Context, hostRunID, sessionID, prompt string) (string, error) {
		return "", errors.New("Post https://example.internal/v1/messages: connection reset by peer")
	})
	rt1, err := New(st1, fx1, Config{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt1.Stop()

	run1, _, err := rt1.Dispatch(ctx, "u_fail", botcontract.DispatchRequest{Title: "网络抖动", Prompt: "调用远端接口"})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 5*time.Second, "run1 进入 ambiguous", func() bool {
		return getRunState(st1, "u_fail", run1.ID) == botcontract.RunStateAmbiguous
	})
	// 等待若干秒确认没有自动重发。
	time.Sleep(300 * time.Millisecond)
	calls := fx1.runCallsFor(run1.SessionID)
	if len(calls) != 1 {
		t.Fatalf("ambiguous 后绝不允许自动重发，实际 Run 调用次数 %d", len(calls))
	}

	// 2) deadline exceeded → failed（而非 ambiguous）。
	st2 := openTestStore(t)
	fx2 := newFakeExecutor()
	fx2.setHook(func(c context.Context, hostRunID, sessionID, prompt string) (string, error) {
		return "", context.DeadlineExceeded
	})
	rt2, err := New(st2, fx2, Config{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt2.Stop()
	run2, _, err := rt2.Dispatch(ctx, "u_fail", botcontract.DispatchRequest{Title: "超时", Prompt: "会超时的任务"})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 5*time.Second, "run2 进入 failed", func() bool {
		return getRunState(st2, "u_fail", run2.ID) == botcontract.RunStateFailed
	})
	r2Final, _ := st2.GetRun(ctx, "u_fail", run2.ID)
	if r2Final == nil || r2Final.FinishedAt == "" {
		t.Fatalf("failed run 应记录 FinishedAt: %+v", r2Final)
	}

	// 3) 网络错误但 RunStateReader 查到远端已 completed → 恢复 completed 与 reply。
	st3 := openTestStore(t)
	fx3 := newFakeExecutor()
	fx3.setHook(func(c context.Context, hostRunID, sessionID, prompt string) (string, error) {
		fx3.mu.Lock()
		fx3.lookup[hostRunID] = sessionapi.Run{Status: sessionapi.RunCompleted, Reply: "远端其实已完成"}
		fx3.mu.Unlock()
		return "", errors.New("unexpected EOF")
	})
	rt3, err := New(st3, fx3, Config{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt3.Stop()
	run3, _, err := rt3.Dispatch(ctx, "u_fail", botcontract.DispatchRequest{Title: "断连恢复", Prompt: "远端已完成的活"})
	if err != nil {
		t.Fatal(err)
	}
	waitCond(t, 5*time.Second, "run3 恢复 completed", func() bool {
		return getRunState(st3, "u_fail", run3.ID) == botcontract.RunStateCompleted
	})
	r3Final, _ := st3.GetRun(ctx, "u_fail", run3.ID)
	if r3Final == nil || r3Final.Reply != "远端其实已完成" {
		t.Fatalf("LookupRun 找回的 reply 未写回: %+v", r3Final)
	}
}

func TestExternalClaudeSessionReusesSessionWithoutCreate(t *testing.T) {
	st := openTestStore(t)
	fx := newFakeExecutor()
	ctx := context.Background()
	rt, err := New(st, fx, Config{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()

	run, sub, err := rt.Dispatch(ctx, "u_ext", botcontract.DispatchRequest{
		SubjectKind: botcontract.KindClaudeSession,
		SessionID:   "external_claude_sess_1",
		Title:       "外部会话催办",
		Prompt:      "在外部会话上执行",
	})
	if err != nil {
		t.Fatal(err)
	}
	if sub.SessionID != "external_claude_sess_1" || run.SessionID != "external_claude_sess_1" {
		t.Fatalf("外部 claude_session 必须复用 req.SessionID: run=%+v sub=%+v", run, sub)
	}
	waitCond(t, 3*time.Second, "外部会话 run completed", func() bool {
		return getRunState(st, "u_ext", run.ID) == botcontract.RunStateCompleted
	})
	_, _, createN1, _ := fx.stats()
	if createN1 != 0 {
		t.Fatalf("外部 claude_session 不应调用 CreateIfAbsent，实际 %d 次", createN1)
	}
	// 默认 model alias 与 AllowedTools 校验
	calls := fx.runCallsFor("external_claude_sess_1")
	if len(calls) != 1 {
		t.Fatalf("外部会话 Run 调用次数期望 1，实际 %d", len(calls))
	}
}
