package sessionworker

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/admission"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// fakeRuntime 假执行体: RunStream 按脚本走, 记录 steer 注入。
type fakeRuntime struct {
	mu        sync.Mutex
	injected  []InjectedLeftover // 在跑的 turn 收到的 steer
	runCh     chan string        // 每轮 RunStream 的文本 (测试同步用)
	blockCh   chan struct{}      // 非 nil 时 RunStream 阻塞等放行 (close 放行)
	leftovers []InjectedLeftover // ReclaimLeftovers 返回的残余
	running   bool
	closed    bool
}

func newFakeRuntime() *fakeRuntime {
	return &fakeRuntime{runCh: make(chan string, 16)}
}

func (f *fakeRuntime) RunStream(ctx context.Context, text string, emit func(sessionapi.Event)) (string, error) {
	f.mu.Lock()
	f.running = true
	block := f.blockCh
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.running = false
		f.mu.Unlock()
	}()
	f.runCh <- text
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	default:
	}
	emit(sessionapi.Event{Kind: sessionapi.EventDelta, Text: "reply:" + text})
	return "reply:" + text, nil
}

func (f *fakeRuntime) Inject(messageID, text string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.injected = append(f.injected, InjectedLeftover{MessageID: messageID, Text: text})
	return true
}

func (f *fakeRuntime) RemoveInjected(messageID string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, im := range f.injected {
		if im.MessageID == messageID {
			f.injected = append(f.injected[:i], f.injected[i+1:]...)
			return true
		}
	}
	return false
}

func (f *fakeRuntime) ReclaimLeftovers() []InjectedLeftover {
	f.mu.Lock()
	defer f.mu.Unlock()
	left := f.leftovers
	f.leftovers = nil
	return left
}

func (f *fakeRuntime) Running() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running
}

func (f *fakeRuntime) WorktreePath() string { return "" }
func (f *fakeRuntime) Summary() string      { return "fake" }
func (f *fakeRuntime) Close() {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
}

// fakeFactory 每个 worker 发一个独立 fakeRuntime; blockAll=true 时所有 turn 卡死等放行。
type fakeFactory struct {
	mu       sync.Mutex
	rts      map[string]*fakeRuntime
	built    []WorkerMeta
	blockAll bool
}

func newFakeFactory(blockAll bool) *fakeFactory {
	return &fakeFactory{rts: map[string]*fakeRuntime{}, blockAll: blockAll}
}

func (ff *fakeFactory) NewRuntime(ctx context.Context, meta WorkerMeta) (Runtime, error) {
	rt := newFakeRuntime()
	if ff.blockAll {
		rt.blockCh = make(chan struct{})
	}
	ff.mu.Lock()
	ff.rts[meta.WorkerID] = rt
	ff.built = append(ff.built, meta)
	ff.mu.Unlock()
	return rt, nil
}

func (ff *fakeFactory) get(workerID string) *fakeRuntime {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	return ff.rts[workerID]
}

func newTestRouter(t *testing.T, admitCfg admission.Config, maxWorkers int, blockAll bool) (*Router, *fakeFactory) {
	t.Helper()
	admit := admission.NewController(admitCfg)
	factory := newFakeFactory(blockAll)
	cfg := DefaultConfig()
	cfg.MaxWorkersPerSession = maxWorkers
	r := NewRouter(cfg, admit, factory, nil, nil, nil)
	t.Cleanup(r.Stop)
	return r, factory
}

func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等 %s 超时", what)
}

// waitRuntime 轮询等 worker 的 runtime 建好 (loop 是异步的)。
func waitRuntime(r *Router, sessionID, workerID string) *fakeRuntime {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s, ok := r.getSession(sessionID); ok {
			if w, ok := s.workers[workerID]; ok {
				w.mu.Lock()
				rt := w.runtime
				w.mu.Unlock()
				if fr, ok := rt.(*fakeRuntime); ok {
					return fr
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	return nil
}

func touchedOf(r *Router, sessionID, workerID string) []string {
	if s, ok := r.getSession(sessionID); ok {
		if w, ok := s.workers[workerID]; ok {
			return w.TouchedFiles()
		}
	}
	return nil
}

func entryOf(r *Router, sessionID, messageID string) (LedgerEntry, bool) {
	s, ok := r.getSession(sessionID)
	if !ok {
		return LedgerEntry{}, false
	}
	e, ok := s.ledger.Get(messageID)
	if !ok {
		return LedgerEntry{}, false
	}
	return *e, true
}

// TestSubmitNewWorker 第一条消息 → 新 worker + inbox, loop 消费开 turn。
func TestSubmitNewWorker(t *testing.T) {
	r, _ := newTestRouter(t, admission.DefaultConfig(), 8, false)

	res, err := r.Submit(context.Background(), "s1", IncomingMessage{Text: "帮我看看 pkg/engine/engine.go 的注入逻辑"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if res.Mode != ModeNewWorker {
		t.Fatalf("首条应 new_worker, got %s", res.Mode)
	}

	rt := waitRuntime(r, "s1", res.WorkerID)
	if rt == nil {
		t.Fatalf("worker %s 没建 runtime", res.WorkerID)
	}
	select {
	case got := <-rt.runCh:
		if !strings.Contains(got, "engine.go") {
			t.Fatalf("turn 文本不对: %s", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("turn 没开跑")
	}

	waitFor(t, "turn 结束回 idle", 2*time.Second, func() bool {
		infos := r.ListWorkers("s1")
		return len(infos) == 1 && infos[0].State == StateIdle && infos[0].Turns == 1
	})
}

// TestExplicitWorkerRouting 显式 workerId → 指定 worker; replyTo 亲和。
func TestExplicitWorkerRouting(t *testing.T) {
	r, _ := newTestRouter(t, admission.DefaultConfig(), 8, false)
	ctx := context.Background()

	res1, err := r.Submit(ctx, "s1", IncomingMessage{Text: "任务一"})
	if err != nil {
		t.Fatal(err)
	}
	<-waitRuntime(r, "s1", res1.WorkerID).runCh
	waitFor(t, "w1 回 idle", 2*time.Second, func() bool {
		infos := r.ListWorkers("s1")
		return len(infos) == 1 && infos[0].State == StateIdle
	})

	res2, err := r.Submit(ctx, "s1", IncomingMessage{Text: "补充", WorkerID: res1.WorkerID})
	if err != nil {
		t.Fatal(err)
	}
	if res2.WorkerID != res1.WorkerID {
		t.Fatalf("显式路由失效: %s != %s", res2.WorkerID, res1.WorkerID)
	}

	res3, err := r.Submit(ctx, "s1", IncomingMessage{Text: "跟一下", ReplyTo: res1.MessageID})
	if err != nil {
		t.Fatal(err)
	}
	if res3.WorkerID != res1.WorkerID {
		t.Fatalf("replyTo 亲和失效: %s != %s", res3.WorkerID, res1.WorkerID)
	}

	if _, err := r.Submit(ctx, "s1", IncomingMessage{Text: "x", WorkerID: "w99"}); err == nil {
		t.Fatal("指向不存在 worker 应报错")
	}
}

// TestFileAffinityRouting 文件指纹亲和: 消息路径命中 worker 触及过的文件。
func TestFileAffinityRouting(t *testing.T) {
	r, _ := newTestRouter(t, admission.DefaultConfig(), 8, false)
	ctx := context.Background()

	res1, err := r.Submit(ctx, "s1", IncomingMessage{Text: "改 pkg/engine/engine.go"})
	if err != nil {
		t.Fatal(err)
	}
	rt := waitRuntime(r, "s1", res1.WorkerID)
	<-rt.runCh

	// 直接种 touched (真实链路是 tool_start 的 input 路径, 这里省掉工具层)
	s, _ := r.getSession("s1")
	s.workers[res1.WorkerID].noteTouched("edit pkg/engine/engine.go")

	res2, err := r.Submit(ctx, "s1", IncomingMessage{Text: "pkg/engine/engine.go 里再加个日志"})
	if err != nil {
		t.Fatal(err)
	}
	if res2.WorkerID != res1.WorkerID {
		t.Fatalf("文件亲和失效: %s != %s", res2.WorkerID, res1.WorkerID)
	}
	if len(touchedOf(r, "s1", res1.WorkerID)) == 0 {
		t.Fatal("touched 为空")
	}
}

// TestSteerAndReclaim 在跑的 turn 收到 steer; turn 结束未消费的按序塞回 inbox 头。
func TestSteerAndReclaim(t *testing.T) {
	r, _ := newTestRouter(t, admission.DefaultConfig(), 8, true) // blockAll
	ctx := context.Background()

	res1, err := r.Submit(ctx, "s1", IncomingMessage{Text: "长任务"})
	if err != nil {
		t.Fatal(err)
	}
	rt := waitRuntime(r, "s1", res1.WorkerID)
	<-rt.runCh

	waitFor(t, "worker running", 2*time.Second, func() bool {
		infos := r.ListWorkers("s1")
		return len(infos) == 1 && infos[0].State == StateRunning
	})

	res2, err := r.Submit(ctx, "s1", IncomingMessage{Text: "顺便把边界也处理了", WorkerID: res1.WorkerID})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Mode != ModeSteer {
		t.Fatalf("在跑 worker 的补充应 steer, got %s", res2.Mode)
	}
	rt.mu.Lock()
	if len(rt.injected) != 1 || rt.injected[0].MessageID != res2.MessageID {
		t.Fatalf("steer 没到 runtime: %+v", rt.injected)
	}
	rt.mu.Unlock()

	// 未消费 → turn 结束回收 → 塞回 inbox 头 → loop 立刻重跑。
	// 注意: inbox 态可能转瞬被下一轮消费, 稳态断言用 counter + done。
	rt.mu.Lock()
	rt.leftovers = []InjectedLeftover{{MessageID: res2.MessageID, Text: "顺便把边界也处理了"}}
	close(rt.blockCh)
	rt.blockCh = nil
	rt.mu.Unlock()

	waitFor(t, "回收消息被重跑", 3*time.Second, func() bool {
		e, ok := entryOf(r, "s1", res2.MessageID)
		return ok && e.State == MsgDone
	})
	waitFor(t, "counter 记录回收", 2*time.Second, func() bool {
		return r.WorkersSnapshot().Counter.SteerReclaimed == 1
	})
}

// TestSteerConsumed 已被消费的 steer 不回收入 inbox。
func TestSteerConsumed(t *testing.T) {
	r, _ := newTestRouter(t, admission.DefaultConfig(), 8, true)
	ctx := context.Background()

	res1, err := r.Submit(ctx, "s1", IncomingMessage{Text: "长任务"})
	if err != nil {
		t.Fatal(err)
	}
	rt := waitRuntime(r, "s1", res1.WorkerID)
	<-rt.runCh
	waitFor(t, "running", 2*time.Second, func() bool {
		infos := r.ListWorkers("s1")
		return len(infos) == 1 && infos[0].State == StateRunning
	})

	res2, err := r.Submit(ctx, "s1", IncomingMessage{Text: "补充", WorkerID: res1.WorkerID})
	if err != nil {
		t.Fatal(err)
	}
	// 空 leftovers = 全被消费
	rt.mu.Lock()
	rt.leftovers = nil
	close(rt.blockCh)
	rt.blockCh = nil
	rt.mu.Unlock()

	waitFor(t, "turn 结束", 3*time.Second, func() bool {
		e, ok := entryOf(r, "s1", res1.MessageID)
		return ok && e.State == MsgDone
	})
	e, _ := entryOf(r, "s1", res2.MessageID)
	if e.State == MsgInbox {
		t.Fatal("已消费 steer 不应回收入 inbox")
	}
	if r.WorkersSnapshot().Counter.SteerReclaimed != 0 {
		t.Fatal("无回收, counter 应为 0")
	}
}

// TestCancelMessage 消费前取消: inbox 里的消息摘掉。
func TestCancelMessage(t *testing.T) {
	// blockAll: w1 首条 turn 卡死不放行 —— worker 单线程, 它在跑时 inbox 里的
	// msg-2 绝不会被消费, cancel 的判定才是确定性的 (否则要和 loop 抢速度)。
	r, _ := newTestRouter(t, admission.DefaultConfig(), 8, true)
	ctx := context.Background()

	res1, err := r.Submit(ctx, "s1", IncomingMessage{Text: "任务一"})
	if err != nil {
		t.Fatal(err)
	}
	rt := waitRuntime(r, "s1", res1.WorkerID)
	<-rt.runCh
	waitFor(t, "w1 running", 2*time.Second, func() bool {
		infos := r.ListWorkers("s1")
		return len(infos) == 1 && infos[0].State == StateRunning
	})

	res2, err := r.Submit(ctx, "s1", IncomingMessage{Text: "排队一", WorkerID: res1.WorkerID})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.CancelMessage("s1", res2.MessageID); err != nil {
		t.Fatalf("CancelMessage: %v", err)
	}
	e, ok := entryOf(r, "s1", res2.MessageID)
	if !ok || e.State != MsgCancelled {
		t.Fatalf("状态应为 cancelled, got %+v", e)
	}
}

// TestCancelWorker 停 worker: turn 取消 + 队列消息 cancelled。
func TestCancelWorker(t *testing.T) {
	r, _ := newTestRouter(t, admission.DefaultConfig(), 8, true)
	ctx := context.Background()

	res1, err := r.Submit(ctx, "s1", IncomingMessage{Text: "长任务"})
	if err != nil {
		t.Fatal(err)
	}
	rt := waitRuntime(r, "s1", res1.WorkerID)
	<-rt.runCh
	waitFor(t, "running", 2*time.Second, func() bool {
		infos := r.ListWorkers("s1")
		return len(infos) == 1 && infos[0].State == StateRunning
	})

	// 在跑 worker 的后续消息 = steer; 设成"未消费" → 停 worker 后应标 cancelled
	res2, err := r.Submit(ctx, "s1", IncomingMessage{Text: "排队一", WorkerID: res1.WorkerID})
	if err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	rt.leftovers = []InjectedLeftover{{MessageID: res2.MessageID, Text: "排队一"}}
	rt.mu.Unlock()

	if err := r.CancelWorker("s1", res1.WorkerID); err != nil {
		t.Fatalf("CancelWorker: %v", err)
	}

	waitFor(t, "worker stopped", 2*time.Second, func() bool {
		infos := r.ListWorkers("s1")
		return len(infos) == 1 && infos[0].State == StateStopped
	})
	waitFor(t, "未消费 steer 标 cancelled", 2*time.Second, func() bool {
		e, ok := entryOf(r, "s1", res2.MessageID)
		return ok && e.State == MsgCancelled
	})
}

// TestMaxWorkersPerSession 单会话 worker 上限: 超额消息排队到最闲 worker。
func TestMaxWorkersPerSession(t *testing.T) {
	r, _ := newTestRouter(t, admission.DefaultConfig(), 1, false)
	ctx := context.Background()

	res1, err := r.Submit(ctx, "s1", IncomingMessage{Text: "任务一: 完全不相关的领域 A"})
	if err != nil {
		t.Fatal(err)
	}
	rt := waitRuntime(r, "s1", res1.WorkerID)
	<-rt.runCh

	res2, err := r.Submit(ctx, "s1", IncomingMessage{Text: "任务二: 完全不同的领域 B"})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Mode != ModeQueued {
		t.Fatalf("超额应 queued, got %s", res2.Mode)
	}
	if res2.WorkerID != res1.WorkerID {
		t.Fatal("queued 应落到同一 worker")
	}
}

// TestSnapshotTotals 监控面汇总。
func TestSnapshotTotals(t *testing.T) {
	r, _ := newTestRouter(t, admission.DefaultConfig(), 8, false)
	ctx := context.Background()
	if _, err := r.Submit(ctx, "s1", IncomingMessage{Text: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Submit(ctx, "s2", IncomingMessage{Text: "b"}); err != nil {
		t.Fatal(err)
	}
	snap := r.WorkersSnapshot()
	if snap.Totals.Workers != 2 || snap.Totals.Sessions != 2 {
		t.Fatalf("汇总错: %+v", snap.Totals)
	}
	if snap.Counter.WorkersSpawned != 2 || snap.Counter.MessagesTotal != 2 {
		t.Fatalf("计数错: %+v", snap.Counter)
	}
}

// TestStreamSnapshotGap after 超过最新 seq → gap + worker 快照。
func TestStreamSnapshotGap(t *testing.T) {
	r, _ := newTestRouter(t, admission.DefaultConfig(), 8, false)
	ctx := context.Background()
	if _, err := r.Submit(ctx, "s1", IncomingMessage{Text: "a"}); err != nil {
		t.Fatal(err)
	}
	s, _ := r.getSession("s1")
	latest := s.mux.LatestSeq()

	_, _, _, gap, workers := r.StreamSnapshot("s1", latest+100)
	if !gap {
		t.Fatal("after 超前应 gap")
	}
	if len(workers) == 0 {
		t.Fatal("gap 时应带 worker 快照")
	}

	// after=0 无 gap, 能取到全部历史
	events, _, _, gap2, _ := r.StreamSnapshot("s1", 0)
	if gap2 || len(events) == 0 {
		t.Fatalf("after=0 应无 gap 且有事件: gap=%v n=%d", gap2, len(events))
	}
}

// gateFactory NewRuntime 卡在 gate 上 → worker 永驻 waiting_resource (不占 steer 语义)。
type gateFactory struct {
	mu    sync.Mutex
	rts   map[string]*fakeRuntime
	built []WorkerMeta
	gate  chan struct{}
}

func newGateFactory() *gateFactory {
	return &gateFactory{rts: map[string]*fakeRuntime{}, gate: make(chan struct{})}
}

func (gf *gateFactory) NewRuntime(ctx context.Context, meta WorkerMeta) (Runtime, error) {
	select {
	case <-gf.gate:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	rt := newFakeRuntime()
	gf.mu.Lock()
	gf.rts[meta.WorkerID] = rt
	gf.built = append(gf.built, meta)
	gf.mu.Unlock()
	return rt, nil
}

// TestReassignMessage 消费前改派到别的 worker。
// 用 gateFactory 把 worker 卡在 waiting_resource → 消息稳进 inbox, 不用阻塞 runtime。
func TestReassignMessage(t *testing.T) {
	admit := admission.NewController(admission.DefaultConfig())
	factory := newGateFactory()
	r := NewRouter(DefaultConfig(), admit, factory, nil, nil, nil)
	t.Cleanup(r.Stop)
	ctx := context.Background()

	res1, err := r.Submit(ctx, "s1", IncomingMessage{Text: "任务一"})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "w1 waiting_resource", 2*time.Second, func() bool {
		infos := r.ListWorkers("s1")
		return len(infos) == 1 && infos[0].State == StateWaitingResource
	})

	// 排队给 w1 (waiting_resource 态 → inbox, 不是 steer)
	res2, err := r.Submit(ctx, "s1", IncomingMessage{Text: "本来给 w1", WorkerID: res1.WorkerID})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Mode != ModeNewTurn {
		t.Fatalf("等槽 worker 的补充应 new_turn, got %s", res2.Mode)
	}
	// 不相关主题 → 新 worker w2
	resN, err := r.Submit(ctx, "s1", IncomingMessage{Text: "全新主题 B"})
	if err != nil {
		t.Fatal(err)
	}
	if resN.WorkerID == res1.WorkerID {
		t.Fatal("不相关主题应开新 worker")
	}
	// 等 w2 的 loop 把首条 msg 取出、卡在 NewRuntime —— 此后 w2 inbox 只剩
	// "改派来"的那一条, 数量断言才确定性 (否则取决于 loop 跑到哪一步)。
	waitFor(t, "w2 waiting_resource", 2*time.Second, func() bool {
		for _, wi := range r.ListWorkers("s1") {
			if wi.WorkerID == resN.WorkerID && wi.State == StateWaitingResource {
				return true
			}
		}
		return false
	})
	if err := r.ReassignMessage("s1", res2.MessageID, resN.WorkerID); err != nil {
		t.Fatalf("ReassignMessage: %v", err)
	}
	e, _ := entryOf(r, "s1", res2.MessageID)
	if e.WorkerID != resN.WorkerID || e.State != MsgInbox {
		t.Fatalf("改派后应落到目标 worker inbox: %+v", e)
	}
	infos := r.ListWorkers("s1")
	if infos[0].InboxLen != 0 {
		t.Fatalf("w1 inbox 应已清空: %+v", infos[0])
	}
	if infos[1].InboxLen != 1 { // 首条已取出在跑 (卡在 NewRuntime), 只剩改派来的
		t.Fatalf("w2 inbox 应有 1 条: %+v", infos[1])
	}
}
