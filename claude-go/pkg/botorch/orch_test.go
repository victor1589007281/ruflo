package botorch

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

func openTestStore(t *testing.T) *botstore.Store {
	t.Helper()
	st, err := botstore.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatalf("open botstore: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

type fakeAdapter struct {
	kind    string
	obs     []botcontract.SubjectObservation
	err     error
	panicMe bool
}

func (f *fakeAdapter) Kind() string { return f.kind }
func (f *fakeAdapter) Observe(ctx context.Context, userID string) ([]botcontract.SubjectObservation, error) {
	if f.panicMe {
		panic("boom in adapter " + f.kind)
	}
	return f.obs, f.err
}
func (f *fakeAdapter) SteerOrSupplement(ctx context.Context, subjectKey, text string) (botcontract.ChatReceipt, error) {
	return botcontract.ChatReceipt{SubjectKey: subjectKey, Disposition: botcontract.DispNoop}, f.err
}
func (f *fakeAdapter) Detail(ctx context.Context, subjectKey string) (*botcontract.SubjectDetail, error) {
	return nil, f.err
}

func TestRegistryAdaptersAndKindDispatch(t *testing.T) {
	st := openTestStore(t)
	r := NewRegistry(Deps{Store: st})

	ads := r.Adapters()
	if len(ads) != 4 {
		t.Fatalf("expected 4 adapters, got %d", len(ads))
	}
	wantKinds := []string{botcontract.KindBot, botcontract.KindClaudeSession, botcontract.KindAgent, botcontract.KindWorkflow}
	for i, k := range wantKinds {
		if ads[i].Kind() != k {
			t.Fatalf("adapter[%d].Kind = %s, want %s", i, ads[i].Kind(), k)
		}
		a, err := r.AdapterFor(k)
		if err != nil || a.Kind() != k {
			t.Fatalf("AdapterFor(%s) got %v err=%v", k, a, err)
		}
	}

	_, err := r.AdapterFor("martian")
	if !errors.Is(err, botcontract.ErrInvalidInput) {
		t.Fatalf("unknown kind must wrap ErrInvalidInput, got %v", err)
	}
}

func TestBotAdapterObserve(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	host := newFakeHost()
	_ = st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "b1", Kind: "bot", Species: "fox", Name: "赤狐", Role: "诊断",
		Steer: true, Supplement: true,
	})
	_ = st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "b2", Kind: "bot", SessionID: "sess_b2", Name: "边牧",
	})
	_ = st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "s1", Kind: "claude_session", Name: "水獭", SessionID: "sess_cs",
	})
	// active run 让 b2 Busy=true
	_ = st.CreateRun(ctx, "u1", &botcontract.Run{ID: "run_b2", SubjectKey: "b2", SessionID: "sess_b2", State: botcontract.RunStateRunning})

	r := NewRegistry(Deps{Store: st, Host: host})
	botAd, err := r.AdapterFor("bot")
	if err != nil {
		t.Fatal(err)
	}
	got, err := botAd.Observe(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 bot observations, got %d: %+v", len(got), got)
	}
	if got[0].Key != "b1" || got[0].Host != "local" || got[0].Species != "fox" {
		t.Fatalf("unexpected b1 observation: %+v", got[0])
	}
	b2 := got[1]
	if b2.Host != "local" || b2.Species != botcontract.SpeciesDog || !b2.Busy {
		t.Fatalf("b2 defaults/busy mismatch: %+v", b2)
	}
	if len(r.ObserveAll(ctx, "u1")) != 3 {
		t.Fatalf("expected 3 total observations, got %d", len(r.ObserveAll(ctx, "u1")))
	}
}

func TestClaudeSessionAdapterOnlyRegisteredAndCapability(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	host := newFakeHost()
	// Host 里塞 100 个历史会话
	for i := 0; i < 100; i++ {
		host.addSpec(fmt.Sprintf("hist_%03d", i))
	}
	host.setBusy("hist_001", true)

	// 只登记 2 个 claude_session subject，其中 1 个 sessionID 在 Host.List 里
	_ = st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "cs_1", Kind: botcontract.KindClaudeSession, SessionID: "hist_001", Name: "水獭一号",
	})
	_ = st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "cs_2", Kind: botcontract.KindClaudeSession, SessionID: "remote_only_sess", Name: "远端水獭",
	})
	// 再加一个 bot subject 确认不会混入
	_ = st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "bot_1", Kind: botcontract.KindBot, SessionID: "hist_002",
	})

	// 本地执行器：steer=true, supplement=true
	localReg := NewRegistry(Deps{Store: st, Host: host, Exec: &fakeExec{}})
	csAd, _ := localReg.AdapterFor(botcontract.KindClaudeSession)
	obs, err := csAd.Observe(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if len(obs) != 2 {
		t.Fatalf("expected exactly 2 registered sessions (not 100 from Host.List), got %d", len(obs))
	}
	byKey := map[string]botcontract.SubjectObservation{}
	for _, o := range obs {
		byKey[o.Key] = o
	}
	if o := byKey["cs_1"]; !o.Busy || !o.Steer || !o.Supplement || o.Kind != botcontract.KindClaudeSession {
		t.Fatalf("cs_1 unexpected: %+v", o)
	}
	if o := byKey["cs_2"]; o.Busy || !o.Steer || !o.Supplement {
		t.Fatalf("cs_2 unexpected: %+v", o)
	}

	// WebappExecutor：steer=false, supplement=true（T09）
	webReg := NewRegistry(Deps{Store: st, Host: host, Exec: &sessionapi.WebappExecutor{}})
	csWeb, _ := webReg.AdapterFor(botcontract.KindClaudeSession)
	webObs, err := csWeb.Observe(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if len(webObs) != 2 {
		t.Fatalf("expected 2 web observations, got %d", len(webObs))
	}
	for _, o := range webObs {
		if o.Steer || !o.Supplement {
			t.Fatalf("WebappExecutor must report steer=false, supplement=true, got %+v", o)
		}
	}
}

func TestObserveAllIsolationAndDedupeAndExtra(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	_ = st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{Key: "real_bot", Kind: "bot", Species: "dog", Name: "真边牧"})

	extraCalled := false
	r := NewRegistry(Deps{
		Store: st,
		ObserveExtra: func(ctx context.Context, userID string) []botcontract.SubjectObservation {
			extraCalled = true
			return []botcontract.SubjectObservation{
				{Key: "ext_agent", Kind: botcontract.KindAgent, Name: "外部猫头鹰", Steer: false},
				{Key: "ext_agent", Kind: botcontract.KindAgent, Name: "外部猫头鹰v2"},
			}
		},
	})
	r.Register(&fakeAdapter{kind: "faulty_err", err: errors.New("adapter backend down")})
	r.Register(&fakeAdapter{kind: "faulty_panic", panicMe: true})
	r.Register(&fakeAdapter{kind: "extra_good", obs: []botcontract.SubjectObservation{
		{Key: "from_good", Kind: botcontract.KindWorkflow, Name: "章鱼"},
		{Key: "real_bot", Kind: botcontract.KindBot, Name: "边牧改名补充"},
	}})

	got := r.ObserveAll(ctx, "u1")
	if got == nil {
		t.Fatal("ObserveAll must never return nil slice")
	}
	if !extraCalled {
		t.Fatal("ObserveExtra must still run when other adapters fail/panic")
	}
	keys := map[string]int{}
	for _, o := range got {
		keys[o.Key]++
	}
	if keys["real_bot"] != 1 || keys["from_good"] != 1 || keys["ext_agent"] != 1 {
		t.Fatalf("unexpected dedupe result: keys=%v list=%+v", keys, got)
	}
	for _, o := range got {
		if o.Key == "ext_agent" && o.Name != "外部猫头鹰v2" {
			t.Fatalf("later observation should supplement/override earlier, got %+v", o)
		}
	}

	// ObserveExtra 自身 panic 也不拖垮内置观测
	r2 := NewRegistry(Deps{
		Store: st,
		ObserveExtra: func(ctx context.Context, userID string) []botcontract.SubjectObservation {
			panic("extra exploded")
		},
	})
	got2 := r2.ObserveAll(ctx, "u1")
	if len(got2) != 1 || got2[0].Key != "real_bot" {
		t.Fatalf("ObserveExtra panic should be isolated, got %+v", got2)
	}

	// 空用户也返回非 nil 空切片
	if gotNil := NewRegistry(Deps{}).ObserveAll(ctx, "nobody"); gotNil == nil {
		t.Fatal("ObserveAll must not return nil even without Store")
	}
}

func TestSteerRoutingRuntimeFallbackAndRunInputs(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	_ = st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "b_steer", Kind: "bot", SessionID: "sess_b", Steer: true, Supplement: true,
	})
	_ = st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "w_steer", Kind: botcontract.KindWorkflow, SessionID: "sess_w",
	})
	_ = st.CreateRun(ctx, "u1", &botcontract.Run{ID: "run_b_1", SubjectKey: "b_steer", SessionID: "sess_b", State: botcontract.RunStateRunning})

	rt := &fakeRuntime{}
	rWithRT := NewRegistry(Deps{Store: st, Runtime: rt, Exec: &fakeExec{injectOK: true}})
	rec, err := rWithRT.Steer(ctx, "u1", "b_steer", "先限流", "auto")
	if err != nil {
		t.Fatal(err)
	}
	if rt.steerCalls != 1 || rt.lastUserID != "u1" || rt.lastMode != "auto" || rt.lastText != "先限流" || rec.Disposition != botcontract.DispSupplementQueued {
		t.Fatalf("Steer should delegate bot to Runtime, calls=%d rec=%+v", rt.steerCalls, rec)
	}

	// Runtime == nil 且 Inject true → steered
	execOK := &fakeExec{injectOK: true, reserved: map[string]string{"sess_b": "host_run_99"}}
	rNoRT := NewRegistry(Deps{Store: st, Exec: execOK})
	rec2, err := rNoRT.Steer(ctx, "u1", "b_steer", "继续压测", "steer")
	if err != nil || rec2.Disposition != botcontract.DispSteered {
		t.Fatalf("expected steered on Inject=true, got %+v err=%v", rec2, err)
	}

	// Runtime == nil 且 Inject false → supplement_queued 并写 run_inputs
	execFalse := &fakeExec{injectOK: false, reserved: map[string]string{"sess_b": "host_run_99"}}
	rNoRTFalse := NewRegistry(Deps{Store: st, Exec: execFalse})
	rec3, err := rNoRTFalse.Steer(ctx, "u1", "b_steer", "再试一轮", "auto")
	if err != nil || rec3.Disposition != botcontract.DispSupplementQueued {
		t.Fatalf("expected supplement_queued on Inject=false, got %+v err=%v", rec3, err)
	}
	if !strings.Contains(rec3.Message, "下一轮生效") {
		t.Fatalf("supplement_queued message should mention next turn: %s", rec3.Message)
	}
	inputs, err := st.ListRunInputs(ctx, "u1", "sess_b", "queued")
	if err != nil || len(inputs) == 0 {
		t.Fatalf("expected queued run_inputs row, got %v err=%v", inputs, err)
	}

	// workflow：即便有 Runtime，也不 Inject，走 adapter 诚实排队
	execW := &fakeExec{injectOK: true, reserved: map[string]string{"sess_w": "host_w"}}
	rW := NewRegistry(Deps{Store: st, Runtime: rt, Exec: execW})
	recW, err := rW.Steer(ctx, "u1", "w_steer", "改一下参数", "steer")
	if err != nil || recW.Disposition != botcontract.DispSupplementQueued || len(execW.injectCalls) != 0 {
		t.Fatalf("workflow steer must not Inject and must queue supplement: rec=%+v err=%v injects=%v", recW, err, execW.injectCalls)
	}
}

func TestDetailAggregation(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	_ = st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "sub_d", Kind: botcontract.KindClaudeSession, Name: "水獭", SessionID: "sess_d",
		Steer: false, Supplement: true,
	})

	// 25 条 run（RecentRuns 应取最多 20）
	for i := 0; i < 25; i++ {
		_ = st.CreateRun(ctx, "u1", &botcontract.Run{
			ID: fmt.Sprintf("r_%02d", i), SubjectKey: "sub_d", State: botcontract.RunStateCompleted,
		})
	}
	_ = st.CreateRun(ctx, "u1", &botcontract.Run{ID: "r_other", SubjectKey: "other_sub", State: botcontract.RunStateRunning})

	// items: needs_you、snoozed 应进 OpenItems；resolved 与其他 subject 的不进
	_, _, _ = st.CreateItem(ctx, "u1", &botcontract.BotItem{ID: "it_1", SubjectKey: "sub_d", Kind: "decision", Title: "拍板A", State: botcontract.ItemStateNeedsYou})
	_, _, _ = st.CreateItem(ctx, "u1", &botcontract.BotItem{ID: "it_2", SubjectKey: "sub_d", Kind: "review", Title: "延后审阅", State: botcontract.ItemStateSnoozed})
	_, _, _ = st.CreateItem(ctx, "u1", &botcontract.BotItem{ID: "it_3", SubjectKey: "sub_d", Kind: "review", Title: "已解决", State: botcontract.ItemStateResolved})
	_, _, _ = st.CreateItem(ctx, "u1", &botcontract.BotItem{ID: "it_4", SubjectKey: "other_sub", Kind: "decision", Title: "别人的事", State: botcontract.ItemStateNeedsYou})

	// 事件：通过 MutateTx 写入 40 条带 subjectKey 的事件 + 一些无关事件
	for i := 0; i < 40; i++ {
		_ = st.MutateTx(ctx, "u1", func(tx *botstore.Tx) error {
			_, err := tx.Event("custom.event", "sub_d", map[string]any{"subjectKey": "sub_d", "idx": i})
			return err
		})
	}
	_ = st.MutateTx(ctx, "u1", func(tx *botstore.Tx) error {
		_, err := tx.Event("custom.other", "other_sub", map[string]any{"subjectKey": "other_sub"})
		return err
	})

	r := NewRegistry(Deps{Store: st})
	d, err := r.Detail(ctx, "u1", "sub_d")
	if err != nil {
		t.Fatal(err)
	}
	if d.Subject.Key != "sub_d" {
		t.Fatalf("unexpected subject %+v", d.Subject)
	}
	if len(d.RecentRuns) != 20 {
		t.Fatalf("RecentRuns len = %d, want 20", len(d.RecentRuns))
	}
	for _, run := range d.RecentRuns {
		if run.SubjectKey != "sub_d" {
			t.Fatalf("RecentRuns contains other subject run: %+v", run)
		}
	}
	if len(d.OpenItems) != 2 {
		t.Fatalf("OpenItems len = %d, want 2: %+v", len(d.OpenItems), d.OpenItems)
	}
	for _, it := range d.OpenItems {
		if it.SubjectKey != "sub_d" || (it.State != botcontract.ItemStateNeedsYou && it.State != botcontract.ItemStateSnoozed) {
			t.Fatalf("unexpected open item: %+v", it)
		}
	}
	if d.RecentEvents == nil || len(d.RecentEvents) != 30 {
		t.Fatalf("RecentEvents must be non-nil and capped at 30, got len=%d nil=%v", len(d.RecentEvents), d.RecentEvents == nil)
	}
	wantCap := map[string]bool{"steer": false, "supplement": true, "cancel": true, "attach": true}
	for k, v := range wantCap {
		if d.Capabilities[k] != v {
			t.Fatalf("capability %s = %v, want %v (full=%v)", k, d.Capabilities[k], v, d.Capabilities)
		}
	}
	if len(d.Capabilities) != len(wantCap) {
		t.Fatalf("unexpected capability keys: %v", d.Capabilities)
	}

	// adapter.Detail 经 recordUser 能直接找到 userID
	csAd, _ := r.AdapterFor(botcontract.KindClaudeSession)
	_, err = csAd.Detail(ctx, "sub_d")
	if err != nil {
		t.Fatalf("adapter.Detail after Registry.Detail should resolve userID: %v", err)
	}

	// 不存在的 subject 返回 ErrNotFound，无 panic
	_, err = r.Detail(ctx, "u1", "does_not_exist")
	if !errors.Is(err, botcontract.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestAgentWorkflowObserveFromRunsAndExtra(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	_ = st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{Key: "ag_1", Kind: botcontract.KindAgent, Species: "owl", Name: "猫头鹰"})
	_ = st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{Key: "wf_1", Kind: botcontract.KindWorkflow, Name: "发布流", Steer: true, Supplement: false})
	_ = st.CreateRun(ctx, "u1", &botcontract.Run{ID: "run_wf", SubjectKey: "wf_1", State: botcontract.RunStateQueued})

	r := NewRegistry(Deps{
		Store: st,
		ObserveExtra: func(ctx context.Context, userID string) []botcontract.SubjectObservation {
			return []botcontract.SubjectObservation{
				{Key: "ext_wf", Kind: botcontract.KindWorkflow, Name: "外部工作流"},
			}
		},
	})

	all := r.ObserveAll(ctx, "u1")
	byKey := map[string]botcontract.SubjectObservation{}
	for _, o := range all {
		byKey[o.Key] = o
	}
	if o := byKey["wf_1"]; !o.Busy || o.Steer || !o.Supplement {
		t.Fatalf("workflow with queued run must be Busy, steer=false, supplement=true: %+v", o)
	}
	if o := byKey["ext_wf"]; o.Kind != botcontract.KindWorkflow || o.Name != "外部工作流" {
		t.Fatalf("extra workflow missing or wrong kind: %+v", o)
	}
	if o := byKey["ag_1"]; o.Kind != botcontract.KindAgent || o.Busy {
		t.Fatalf("agent without active run should be not busy: %+v", o)
	}
}
