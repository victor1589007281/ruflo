package remotecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/tool"
	"net/http/httptest"
)

// turn_test.go — TurnController 状态机离线测试（wp3 前缀假 Store/Bus/Runner/Broker/Host）。

// ---------------------------------------------------------------------------
// 测试替身（全部 wp3 前缀）
// ---------------------------------------------------------------------------

type wp3FakeStore struct {
	mu         sync.Mutex
	st         *PersistedState
	meta       *RunnerMeta
	updateErr  error
	updateCnt  int
	sessionDir string
}

func wp3NewFakeStore(sid string) *wp3FakeStore {
	return &wp3FakeStore{st: DefaultPersistedState(sid), sessionDir: "/tmp/wp3-fake"}
}

func (s *wp3FakeStore) Load() (*PersistedState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st == nil {
		return nil, nil
	}
	return ClonePersistedState(s.st), nil
}

func (s *wp3FakeStore) Save(st *PersistedState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st = ClonePersistedState(st)
	return nil
}

func (s *wp3FakeStore) Update(fn func(*PersistedState)) (*PersistedState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.updateErr != nil {
		return nil, s.updateErr
	}
	cp := ClonePersistedState(s.st)
	if cp == nil {
		cp = DefaultPersistedState(s.SessionID())
	}
	fn(cp)
	s.st = cp
	s.updateCnt++
	return ClonePersistedState(cp), nil
}

func (s *wp3FakeStore) AppendNDJSON(f Frame) error { return nil }
func (s *wp3FakeStore) ReadNDJSONTail(maxBytes int64) ([]Frame, int, error) {
	return nil, 0, nil
}
func (s *wp3FakeStore) TruncateNDJSONIfNeeded(maxBytes int64, keepSeq uint64) (bool, error) {
	return false, nil
}
func (s *wp3FakeStore) Dir() string { return s.sessionDir }
func (s *wp3FakeStore) SessionID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st == nil {
		return "wp3"
	}
	return s.st.SessionID
}
func (s *wp3FakeStore) BridgeToken() (string, error) {
	return "wp3-test-token", nil
}
func (s *wp3FakeStore) RunnerMeta() (*RunnerMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.meta == nil {
		return nil, nil
	}
	cp := *s.meta
	return &cp, nil
}
func (s *wp3FakeStore) SaveRunnerMeta(m *RunnerMeta) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m == nil {
		s.meta = nil
		return nil
	}
	cp := *m
	s.meta = &cp
	return nil
}
func (s *wp3FakeStore) DeleteRunnerMeta() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.meta = nil
	return nil
}
func (s *wp3FakeStore) LockPath() string        { return s.sessionDir + "/lock" }
func (s *wp3FakeStore) BridgeTokenPath() string { return s.sessionDir + "/bridge.token" }
func (s *wp3FakeStore) StatePath() string       { return s.sessionDir + "/state.json" }
func (s *wp3FakeStore) RunnerMetaPath() string  { return s.sessionDir + "/runner.json" }

type wp3FakeBus struct {
	mu        sync.Mutex
	seq       uint64
	frames    []Frame
	subs      map[int]chan Frame
	nextSubID int
	closed    bool
	onPublish func(msgType string)
}

func newWP3FakeBus() *wp3FakeBus {
	return &wp3FakeBus{subs: make(map[int]chan Frame)}
}

func (b *wp3FakeBus) setOnPublish(fn func(string)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.onPublish = fn
}

func (b *wp3FakeBus) Publish(msgType string, fields map[string]any) (Frame, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return Frame{}, errors.New("bus closed")
	}
	b.seq++
	msg := map[string]any{"type": msgType}
	for k, v := range fields {
		msg[k] = v
	}
	f := Frame{Seq: b.seq, Type: msgType, Msg: msg, At: time.Now()}
	b.frames = append(b.frames, f)
	for _, ch := range b.subs {
		select {
		case ch <- f:
		default:
		}
	}
	hook := b.onPublish
	b.mu.Unlock()

	if hook != nil {
		hook(msgType)
	}
	return f, nil
}

func (b *wp3FakeBus) PublishSynthetic(msgType string, fields map[string]any) Frame {
	return Frame{Type: msgType, Msg: fields, Synthetic: true}
}

func (b *wp3FakeBus) Seq() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seq
}

func (b *wp3FakeBus) Subscribe(after *uint64, bufSize int) (<-chan Frame, func()) {
	if bufSize <= 0 {
		bufSize = 64
	}
	ch := make(chan Frame, bufSize)
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		close(ch)
		return ch, func() {}
	}
	if after != nil {
		for _, f := range b.frames {
			if f.Seq > *after {
				select {
				case ch <- f:
				default:
				}
			}
		}
	}
	id := b.nextSubID
	b.nextSubID++
	b.subs[id] = ch
	b.mu.Unlock()
	var once sync.Once
	cancel := func() {
		once.Do(func() {
			b.mu.Lock()
			if c, ok := b.subs[id]; ok {
				delete(b.subs, id)
				close(c)
			}
			b.mu.Unlock()
		})
	}
	return ch, cancel
}

func (b *wp3FakeBus) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil
	}
	b.closed = true
	for id, ch := range b.subs {
		close(ch)
		delete(b.subs, id)
	}
	return nil
}

func (b *wp3FakeBus) allFrames() []Frame {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]Frame(nil), b.frames...)
}

func (b *wp3FakeBus) types() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]string, 0, len(b.frames))
	for _, f := range b.frames {
		out = append(out, f.Type)
	}
	return out
}

func (b *wp3FakeBus) countType(msgType string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, f := range b.frames {
		if f.Type == msgType {
			n++
		}
	}
	return n
}

func (b *wp3FakeBus) findLast(msgType string) (Frame, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := len(b.frames) - 1; i >= 0; i-- {
		if b.frames[i].Type == msgType {
			return b.frames[i], true
		}
	}
	return Frame{}, false
}

type wp3StubBroker struct {
	mu            sync.Mutex
	preAuth       tool.ConfirmationChecker
	allowRules    [][]AllowRule
	cancelCalls   []string
	cancelFlags   []bool
	cancelOrderAt time.Time
	onCancel      func()
}

func newWP3StubBroker() *wp3StubBroker { return &wp3StubBroker{} }

func (b *wp3StubBroker) Approve(ctx context.Context, req tool.ApprovalRequest) (tool.ApprovalDecision, error) {
	return tool.ApprovalDecision{Allow: true}, nil
}
func (b *wp3StubBroker) Ask(ctx context.Context, req tool.AskRequest) (tool.AskDecision, error) {
	return tool.AskDecision{}, nil
}
func (b *wp3StubBroker) ResolvePermission(string, bool, string, json.RawMessage, bool) error {
	return nil
}
func (b *wp3StubBroker) ResolveQuestion(string, json.RawMessage, bool, string) error { return nil }
func (b *wp3StubBroker) CancelAll(reason string, interrupted bool) {
	b.mu.Lock()
	b.cancelCalls = append(b.cancelCalls, reason)
	b.cancelFlags = append(b.cancelFlags, interrupted)
	cb := b.onCancel
	b.mu.Unlock()
	if cb != nil {
		cb()
	}
}
func (b *wp3StubBroker) CancelSubagentPending(string, string) {}
func (b *wp3StubBroker) Pending() ([]PendingItem, []PendingItem) {
	return nil, nil
}
func (b *wp3StubBroker) PreAuthChecker() tool.ConfirmationChecker {
	return b.preAuth
}
func (b *wp3StubBroker) MatchAllowRule(string, json.RawMessage) bool { return false }
func (b *wp3StubBroker) SyncAllowRules(rules []AllowRule) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.allowRules = append(b.allowRules, append([]AllowRule(nil), rules...))
}
func (b *wp3StubBroker) BridgeApprove(ctx context.Context, req tool.ApprovalRequest, slice time.Duration) (BridgeVerdict, error) {
	return BridgeVerdict{}, nil
}
func (b *wp3StubBroker) BridgeAsk(ctx context.Context, req tool.AskRequest, slice time.Duration) (BridgeVerdict, error) {
	return BridgeVerdict{}, nil
}
func (b *wp3StubBroker) Close() {}

type wp3StubRunner struct {
	mu            sync.Mutex
	startCalls    int
	startErr      error
	runFn         func(ctx context.Context, item OutboxItem) (TurnRunResult, error)
	injectFn      func(messageID, text string) bool
	interrupts    []string
	permModes     []string
	disposedKills []bool
	ranItems      []OutboxItem
	closedCh      chan struct{}
}

func newWP3StubRunner() *wp3StubRunner {
	r := &wp3StubRunner{}
	r.runFn = func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		return TurnRunResult{Reply: "reply:" + item.Text, NumTurns: 1, Status: "completed"}, nil
	}
	return r
}

func (r *wp3StubRunner) setRunFn(fn func(ctx context.Context, item OutboxItem) (TurnRunResult, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runFn = fn
}

func (r *wp3StubRunner) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.startCalls++
	return r.startErr
}

func (r *wp3StubRunner) RunTurn(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
	r.mu.Lock()
	r.ranItems = append(r.ranItems, item)
	fn := r.runFn
	r.mu.Unlock()
	return fn(ctx, item)
}

func (r *wp3StubRunner) Interrupt(ctx context.Context, mode string) error {
	r.mu.Lock()
	r.interrupts = append(r.interrupts, mode)
	r.mu.Unlock()
	return nil
}

func (r *wp3StubRunner) Inject(messageID, text string) bool {
	r.mu.Lock()
	fn := r.injectFn
	r.mu.Unlock()
	if fn == nil {
		return false
	}
	return fn(messageID, text)
}

func (r *wp3StubRunner) SetPermissionMode(mode string) error {
	r.mu.Lock()
	r.permModes = append(r.permModes, mode)
	r.mu.Unlock()
	return nil
}

func (r *wp3StubRunner) Dispose(ctx context.Context, kill bool) error {
	r.mu.Lock()
	r.disposedKills = append(r.disposedKills, kill)
	r.mu.Unlock()
	return nil
}

func (r *wp3StubRunner) Health() RunnerInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	alive := true
	if len(r.disposedKills) > 0 {
		alive = false
	}
	return RunnerInfo{Kind: "native", Mode: "inprocess", Alive: alive}
}

func (r *wp3StubRunner) ranSnapshot() []OutboxItem {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]OutboxItem(nil), r.ranItems...)
}

func (r *wp3StubRunner) lastDisposeKill() (bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.disposedKills) == 0 {
		return false, false
	}
	return r.disposedKills[len(r.disposedKills)-1], true
}

// wp3FakeHost 实现 sessionapi.Host 与 CreateIfAbsentResultHost。
type wp3FakeHost struct {
	mu          sync.Mutex
	specs       map[string]sessionapi.Spec
	ensureCalls int
	busy        map[string]bool
}

func newWP3FakeHost() *wp3FakeHost {
	return &wp3FakeHost{specs: make(map[string]sessionapi.Spec), busy: make(map[string]bool)}
}

func (h *wp3FakeHost) Ensure(sp sessionapi.Spec) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ensureCalls++
	h.specs[sp.ID] = sp
	return nil
}
func (h *wp3FakeHost) CreateIfAbsent(sp sessionapi.Spec, hash string) error {
	_, err := h.CreateIfAbsentWithResult(sp, hash)
	return err
}
func (h *wp3FakeHost) CreateIfAbsentWithResult(sp sessionapi.Spec, hash string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if cur, ok := h.specs[sp.ID]; ok {
		if hash == "" || sessionapi.SpecHash(cur) != hash {
			return false, sessionapi.ErrTemplateMismatch
		}
		return false, nil
	}
	h.specs[sp.ID] = sp
	return true, nil
}
func (h *wp3FakeHost) List() []sessionapi.Spec {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]sessionapi.Spec, 0, len(h.specs))
	for _, sp := range h.specs {
		out = append(out, sp)
	}
	return out
}
func (h *wp3FakeHost) Get(id string) (sessionapi.Spec, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if sp, ok := h.specs[id]; ok {
		return sp, nil
	}
	return sessionapi.Spec{}, sessionapi.ErrNotFound
}
func (h *wp3FakeHost) Delete(id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.specs, id)
	return nil
}
func (h *wp3FakeHost) Clear(id string) error { return nil }
func (h *wp3FakeHost) Busy(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.busy[id]
}
func (h *wp3FakeHost) Reserve(id string) (string, error) {
	if h.Busy(id) {
		return "", sessionapi.ErrBusy
	}
	return "run-fake", nil
}
func (h *wp3FakeHost) Run(ctx context.Context, id, text string) (string, error) { return "", nil }
func (h *wp3FakeHost) Tokens(runID string) (*sessionapi.Usage, error)           { return nil, nil }

type wp3FakeSteerSM struct {
	mu        sync.Mutex
	running   bool
	leftovers []feishu.SteerLeftover
	reclaimN  int
}

func (s *wp3FakeSteerSM) EngineRunning(string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}
func (s *wp3FakeSteerSM) InjectSteerWithID(string, string, string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}
func (s *wp3FakeSteerSM) ReclaimSteer(string) []feishu.SteerLeftover {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reclaimN > 0 && len(s.leftovers) > 0 {
		s.reclaimN--
	}
	out := append([]feishu.SteerLeftover(nil), s.leftovers...)
	s.leftovers = nil
	return out
}

// ---------------------------------------------------------------------------
// 公共辅助
// ---------------------------------------------------------------------------

func wp3WaitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	if cond() {
		return
	}
	t.Fatalf("timeout waiting for: %s", desc)
}

func wp3StrPtr(s string) *string { return &s }

func wp3NewController(t *testing.T, sid string, mutDeps func(*TurnDeps)) (*TurnController, *wp3FakeStore, *wp3FakeBus, *wp3StubRunner) {
	t.Helper()
	store := wp3NewFakeStore(sid)
	bus := newWP3FakeBus()
	stub := newWP3StubRunner()
	broker := newWP3StubBroker()
	deps := TurnDeps{
		SessionID: sid,
		Store:     store,
		Bus:       bus,
		Broker:    broker,
		Logf:      func(string, ...any) {},
	}
	if mutDeps != nil {
		mutDeps(&deps)
	}
	eng, err := NewTurnController(sid, deps)
	if err != nil {
		t.Fatalf("NewTurnController: %v", err)
	}
	tc := eng.(*TurnController)
	tc.SetRunnerForTest(stub)
	t.Cleanup(func() {
		tc.Dispose(context.Background(), false)
		bus.Close()
	})
	return tc, store, bus, stub
}

func wp3RunViaReserveHook(ctx context.Context, runID string, res TurnRunResult) (TurnRunResult, error) {
	if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
		fn(runID)
	}
	return res, nil
}

// ---------------------------------------------------------------------------
// 测试用例
// ---------------------------------------------------------------------------

func TestWP3TurnEngineFactoryRegistered(t *testing.T) {
	store := wp3NewFakeStore("sess_factory_wp3")
	bus := newWP3FakeBus()
	eng, err := buildTurnEngine("sess_factory_wp3", TurnDeps{Store: store, Bus: bus, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatalf("buildTurnEngine: %v", err)
	}
	tc, ok := eng.(*TurnController)
	if !ok {
		t.Fatalf("expected *TurnController, got %T", eng)
	}
	defer tc.Dispose(context.Background(), true)

	// 默认 native + inprocess 走 native-inprocess 真实工厂（Start 成功，不触网）。
	if err := tc.Ensure(context.Background(), SessionConfig{}); err != nil {
		t.Fatalf("Ensure native-inprocess: %v", err)
	}
	if info := tc.currentRunner().Health(); info.Kind != ExecutorNative || info.Mode != RunnerModeInProcess || !info.Alive {
		t.Fatalf("unexpected native runner health: %+v", info)
	}
}

func TestWP3TurnEnsureUnregisteredFactoryErrorAndEnsureBusyConflict(t *testing.T) {
	// WP6 合入后 native-detached 已是合法注册工厂；临时摘除它以测试“未注册工厂”分支并在结束后恢复。
	hooksMu.Lock()
	savedFactory, hadFactory := runnerFactories["native-detached"]
	delete(runnerFactories, "native-detached")
	hooksMu.Unlock()
	t.Cleanup(func() {
		if hadFactory {
			hooksMu.Lock()
			runnerFactories["native-detached"] = savedFactory
			hooksMu.Unlock()
		}
	})
	store := wp3NewFakeStore("sess_unreg_wp3")
	eng, err := NewTurnController("sess_unreg_wp3", TurnDeps{Store: store, Bus: newWP3FakeBus(), Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	tc := eng.(*TurnController)
	defer tc.Dispose(context.Background(), true)
	err = tc.Ensure(context.Background(), SessionConfig{RunnerMode: RunnerModeDetached, Executor: ExecutorNative})
	if err == nil || !strings.Contains(err.Error(), "RunnerFactory") {
		t.Fatalf("expected explicit unregistered factory error, got %v", err)
	}
}

func TestWP3TurnPostMessagePersistBeforePublishAndGoldenFields(t *testing.T) {
	tc, store, bus, stub := wp3NewController(t, "sess_happy_wp3", nil)
	if _, err := tc.UpdateConfig(context.Background(), ConfigPatch{Model: wp3StrPtr("kimi:k3.2-flash")}); err != nil {
		t.Fatal(err)
	}
	stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		res, err := wp3RunViaReserveHook(ctx, "run-happy-1", TurnRunResult{Reply: "Hello 世界", NumTurns: 2, Status: "completed"})
		if err != nil {
			return TurnRunResult{}, err
		}
		tc.emitRunnerFrame(MsgTextDelta, map[string]any{"text": "Hello "})
		if snap := tc.Snapshot(); !strings.Contains(snap.StreamingText, "Hello ") {
			t.Errorf("mid-turn Snapshot StreamingText = %q", snap.StreamingText)
		}
		tc.emitRunnerFrame(MsgToolStart, map[string]any{"toolUseId": "tu1", "name": "Bash", "input": map[string]any{"command": "echo"}})
		tc.emitRunnerFrame(MsgToolDone, map[string]any{"toolUseId": "tu1", "isError": false, "content": "ok"})
		return res, nil
	})

	// persist-before-publish 断言钩子：帧可见时持久状态必须已经就位。
	bus.setOnPublish(func(msgType string) {
		st, err := store.Load()
		if err != nil || st == nil {
			t.Errorf("load on publish %s: %v", msgType, err)
			return
		}
		switch msgType {
		case MsgTurnStart:
			if !st.Busy || st.Phase != PhaseRunning || st.Turn == nil || st.Turn.RunID != "run-happy-1" {
				t.Errorf("turn_start published before state persisted: busy=%v phase=%s turn=%+v", st.Busy, st.Phase, st.Turn)
			}
		case MsgAssistantMessage, MsgTurnDone:
			if st.Busy || st.Turn != nil || st.Phase != PhaseIdle || len(st.Outbox) != 0 {
				t.Errorf("%s published before final state persisted: busy=%v phase=%s outbox=%d", msgType, st.Busy, st.Phase, len(st.Outbox))
			}
		}
	})

	res, err := tc.PostMessage(context.Background(), "你好呀", "tk-1", nil, []AllowRule{{ToolName: "Bash", Pattern: "echo", Prefix: true}})
	if err != nil {
		t.Fatalf("PostMessage: %v", err)
	}
	if res.ItemID == "" || res.TurnID == "" || !res.Queued || res.Position < 1 {
		t.Fatalf("unexpected PostMessageResult: %+v", res)
	}

	wp3WaitFor(t, 5*time.Second, "turn_done completed", func() bool { return bus.countType(MsgTurnDone) >= 1 })
	typesSeq := bus.types()
	idx := func(mt string) int {
		for i, s := range typesSeq {
			if s == mt {
				return i
			}
		}
		return -1
	}
	if !(idx(MsgTurnQueued) >= 0 && idx(MsgTurnStart) > idx(MsgTurnQueued) && idx(MsgAssistantMessage) > idx(MsgTurnStart) && idx(MsgTurnDone) > idx(MsgAssistantMessage)) {
		t.Fatalf("frame order wrong: %v", typesSeq)
	}

	ts, _ := bus.findLast(MsgTurnStart)
	if ts.Msg["turnId"] != res.TurnID || ts.Msg["model"] != "kimi:k3.2-flash" {
		t.Fatalf("turn_start fields wrong: %+v", ts.Msg)
	}
	if sa, ok := ts.Msg["startedAt"].(string); !ok || sa == "" {
		t.Fatalf("turn_start.startedAt missing: %+v", ts.Msg)
	} else if _, err := time.Parse(time.RFC3339, sa); err != nil {
		t.Fatalf("turn_start.startedAt not RFC3339: %q (%v)", sa, err)
	}

	am, _ := bus.findLast(MsgAssistantMessage)
	if am.Msg["text"] != "Hello 世界" || am.Msg["turnId"] != res.TurnID {
		t.Fatalf("assistant_message fields wrong: %+v", am.Msg)
	}
	contentArr, ok := am.Msg["content"].([]map[string]any)
	if !ok || len(contentArr) != 1 || contentArr[0]["type"] != "text" || contentArr[0]["text"] != "Hello 世界" {
		t.Fatalf("assistant_message.content shape wrong: %+v", am.Msg["content"])
	}

	td, _ := bus.findLast(MsgTurnDone)
	if td.Msg["status"] != "completed" || td.Msg["numTurns"] != 2 || td.Msg["text"] != "Hello 世界" {
		t.Fatalf("turn_done fields wrong: %+v", td.Msg)
	}
	st, _ := store.Load()
	if st.TurnKeys["tk-1"].Status != "done" {
		t.Fatalf("TurnKeys status not updated: %+v", st.TurnKeys["tk-1"])
	}
	if len(st.AllowRules) != 1 || st.AllowRules[0].ToolName != "Bash" {
		t.Fatalf("preApprove rules not persisted: %+v", st.AllowRules)
	}

	// 完成后重复提交相同 turnKey：幂等命中原 item，不再入队/跑回合。
	res2, err := tc.PostMessage(context.Background(), "你好呀（重复）", "tk-1", nil, nil)
	if err != nil || !res2.Idempotent || res2.ItemID != res.ItemID || res2.TurnID != res.TurnID || res2.Queued {
		t.Fatalf("idempotent post result wrong: %+v err=%v", res2, err)
	}
	time.Sleep(50 * time.Millisecond)
	if len(stub.ranSnapshot()) != 1 || bus.countType(MsgTurnQueued) != 1 {
		t.Fatalf("idempotent repeat triggered extra execution: ran=%d queued=%d", len(stub.ranSnapshot()), bus.countType(MsgTurnQueued))
	}
}

func TestWP3TurnTurnKeyPrune(t *testing.T) {
	store := wp3NewFakeStore("sess_prune_wp3")
	now := time.Now()
	_, _ = store.Update(func(s *PersistedState) {
		s.TurnKeys["expired"] = TurnKeyRecord{TurnKey: "expired", ItemID: "old", TurnID: "old", Status: "done", UpdatedAt: now.Add(-25 * time.Hour)}
		for i := 0; i < turnMaxTurnKeys; i++ {
			k := fmt.Sprintf("k%03d", i)
			s.TurnKeys[k] = TurnKeyRecord{TurnKey: k, ItemID: k, TurnID: k, Status: "done", UpdatedAt: now.Add(time.Duration(i) * time.Second)}
		}
	})
	bus := newWP3FakeBus()
	eng, err := NewTurnController("sess_prune_wp3", TurnDeps{Store: store, Bus: bus, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	tc := eng.(*TurnController)
	defer tc.Dispose(context.Background(), true)
	tc.SetRunnerForTest(newWP3StubRunner())

	// 先置 Interrupted 让泵暂停，避免刚入队就被跑掉影响计数。
	if err := tc.DismissInterrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	res, err := tc.PostMessage(context.Background(), "new msg", "brand-new-key", nil, nil)
	if err != nil || res.ItemID == "" {
		t.Fatalf("PostMessage: %+v %v", res, err)
	}
	st, _ := store.Load()
	if _, ok := st.TurnKeys["expired"]; ok {
		t.Fatal("expired TurnKey (>24h) not pruned")
	}
	if _, ok := st.TurnKeys["brand-new-key"]; !ok {
		t.Fatal("new TurnKey missing")
	}
	if len(st.TurnKeys) > turnMaxTurnKeys {
		t.Fatalf("TurnKeys size = %d, want <= %d", len(st.TurnKeys), turnMaxTurnKeys)
	}
}

func TestWP3TurnBusyBackoffRetryWithoutDuplicateTurnStart(t *testing.T) {
	tc, store, bus, stub := wp3NewController(t, "sess_busy_wp3", nil)
	var attempts int
	stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		attempts++
		if attempts <= 2 {
			// 模拟 ReserveAndRunStream 在占位冲突时不触发 reserve hook，直接返回 ErrSessionBusy。
			return TurnRunResult{}, feishu.ErrSessionBusy
		}
		return wp3RunViaReserveHook(ctx, "run-ok", TurnRunResult{Reply: "终于成功", NumTurns: 1, Status: "completed"})
	})

	start := time.Now()
	if _, err := tc.PostMessage(context.Background(), "排队消息", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	// 第一次 busy 后退避期间检查 Outbox 项仍为 queued、phase 非 failed、未发 turn_start。
	wp3WaitFor(t, 2*time.Second, "first attempt done and queued", func() bool {
		st, _ := store.Load()
		return len(st.Outbox) == 1 && st.Outbox[0].Status == "queued" && bus.countType(MsgTurnDone) == 0
	})
	wp3WaitFor(t, 5*time.Second, "eventual completion after busy retries", func() bool {
		return bus.countType(MsgTurnDone) == 1
	})
	elapsed := time.Since(start)
	// 200ms + 400ms = 至少 600ms 退避。
	if elapsed < 550*time.Millisecond {
		t.Fatalf("busy backoff too short: %v (want >=~600ms)", elapsed)
	}
	if bus.countType(MsgTurnStart) != 1 {
		t.Fatalf("turn_start count = %d, want 1 (only on real reservation)", bus.countType(MsgTurnStart))
	}
	if bus.countType(MsgError) != 0 || bus.countType(MsgAssistantMessage) != 1 {
		t.Fatalf("unexpected error/assistant frames during busy retry: %v", bus.types())
	}
	td, _ := bus.findLast(MsgTurnDone)
	if td.Msg["status"] != "completed" || td.Msg["text"] != "终于成功" {
		t.Fatalf("final turn_done wrong: %+v", td.Msg)
	}

	if turnBusyBackoff(0) != 200*time.Millisecond || turnBusyBackoff(1) != 400*time.Millisecond || turnBusyBackoff(10) != 2*time.Second {
		t.Fatalf("turnBusyBackoff sequence wrong: %v %v %v", turnBusyBackoff(0), turnBusyBackoff(1), turnBusyBackoff(10))
	}
}

func TestWP3TurnInterruptStopProducesInterruptedAndAckThenResume(t *testing.T) {
	tc, store, bus, stub := wp3NewController(t, "sess_intr_wp3", nil)
	broker := tc.deps.Broker.(*wp3StubBroker)

	stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		_, _ = wp3RunViaReserveHook(ctx, "run-"+item.ItemID, TurnRunResult{})
		if item.Text == "跑一个长任务" {
			tc.emitRunnerFrame(MsgToolStart, map[string]any{"toolUseId": "tu1", "name": "Bash", "input": map[string]any{}})
			<-ctx.Done()
			return TurnRunResult{Reply: "", NumTurns: 1, Status: "cancelled", ErrText: "interrupted by user"}, nil
		}
		return TurnRunResult{Reply: "续跑完成:" + item.Text, NumTurns: 1, Status: "completed"}, nil
	})
	// 验证 Interrupt 顺序：先 Broker.CancelAll 再打断回合。
	var orderMu sync.Mutex
	var order []string
	broker.onCancel = func() {
		orderMu.Lock()
		order = append(order, "broker_cancel")
		orderMu.Unlock()
	}

	if _, err := tc.PostMessage(context.Background(), "跑一个长任务", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	wp3WaitFor(t, 3*time.Second, "turn_start before interrupt", func() bool { return bus.countType(MsgTurnStart) == 1 })

	if err := tc.Interrupt(context.Background(), "stop", "", ""); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	orderMu.Lock()
	if len(order) == 0 || order[0] != "broker_cancel" {
		t.Fatalf("Broker.CancelAll not called first: %v", order)
	}
	orderMu.Unlock()
	if len(broker.cancelFlags) == 0 || broker.cancelFlags[0] != true {
		t.Fatalf("Broker.CancelAll interrupted flag = %v, want true", broker.cancelFlags)
	}

	wp3WaitFor(t, 5*time.Second, "interrupted + turn_done + ack frames", func() bool {
		return bus.countType(MsgInterrupted) == 1 && bus.countType(MsgTurnDone) == 1 && bus.countType(MsgTurnInterruptAck) >= 1
	})
	st, _ := store.Load()
	if st.Interrupted == nil || st.Busy || st.Phase != PhaseInterrupted {
		t.Fatalf("persisted state after interrupt wrong: %+v", st)
	}
	if st.Interrupted.LastUserText != "跑一个长任务" || len(st.Interrupted.Inflight) != 1 || st.Interrupted.Inflight[0] != "Bash" {
		t.Fatalf("interrupted info content wrong: %+v", st.Interrupted)
	}

	infF, _ := bus.findLast(MsgInterrupted)
	if infF.Msg["turnId"] != st.Interrupted.TurnID || infF.Msg["lastUserText"] != "跑一个长任务" {
		t.Fatalf("interrupted frame fields wrong: %+v", infF.Msg)
	}
	if _, ok := infF.Msg["inflight"].([]string); !ok {
		t.Fatalf("interrupted.inflight type = %T, want []string", infF.Msg["inflight"])
	}
	td, _ := bus.findLast(MsgTurnDone)
	if td.Msg["status"] != "cancelled" || td.Msg["cancelled"] != true || td.Msg["numTurns"].(int) < 1 {
		t.Fatalf("turn_done cancelled fields wrong: %+v", td.Msg)
	}
	ack, _ := bus.findLast(MsgTurnInterruptAck)
	if ack.Msg["mode"] != "stop" || ack.Msg["turnId"] != st.Interrupted.TurnID {
		t.Fatalf("turn_interrupt_ack fields wrong: %+v", ack.Msg)
	}
	stub.mu.Lock()
	if len(stub.interrupts) == 0 || stub.interrupts[0] != "stop" {
		t.Fatalf("runner.Interrupt not called with stop: %v", stub.interrupts)
	}
	stub.mu.Unlock()

	// INTERRUPTED 暂停泵，不自动重放后续；resume 后以新回合启动并广播 resumed。
	if _, err := tc.Resume(context.Background(), "接着干"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	wp3WaitFor(t, 5*time.Second, "second turn after resume completes", func() bool {
		return bus.countType(MsgTurnDone) >= 2 && bus.countType(MsgResumed) == 1
	})
	st2, _ := store.Load()
	if st2.Interrupted != nil {
		t.Fatal("Interrupted not cleared after Resume")
	}
	ran := stub.ranSnapshot()
	if len(ran) != 2 || ran[1].Text != "接着干" || ran[1].TurnID == ran[0].TurnID {
		t.Fatalf("resume should start a new turn with instruction, ran=%+v", ran)
	}
	if len(broker.allowRules) == 0 {
		t.Fatal("Resume did not SyncAllowRules")
	}

	wp3WaitFor(t, 2*time.Second, "turn fully idle after finalize defer", func() bool { return !tc.isTurnRunning() })
	if err := tc.Interrupt(context.Background(), "stop", "", ""); err != nil {
		t.Fatalf("idle Interrupt: %v", err)
	}
	if bus.countType(MsgTurnInterruptAck) < 2 {
		t.Fatalf("idle Interrupt should publish turn_interrupt_ack: %v", bus.types())
	}
}

func TestWP3TurnDismissInterruptAndNewMessageClearsInterrupt(t *testing.T) {
	tc, store, bus, _ := wp3NewController(t, "sess_dismiss_wp3", nil)
	_, _ = store.Update(func(s *PersistedState) {
		s.Phase = PhaseInterrupted
		s.Interrupted = &InterruptedInfo{Reason: "server_restart", TurnID: "old_t", LastUserText: "之前"}
	})
	if err := tc.DismissInterrupt(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, _ := store.Load()
	if st.Interrupted != nil || st.Phase != PhaseIdle || bus.countType(MsgInterruptDismissed) != 1 {
		t.Fatalf("DismissInterrupt failed: st=%+v frames=%v", st.Interrupted, bus.types())
	}

	// 中断状态直接 PostMessage 视为显式继续：清 Interrupted、发 interrupt_dismissed 并恢复 pump。
	_, _ = store.Update(func(s *PersistedState) {
		s.Phase = PhaseInterrupted
		s.Interrupted = &InterruptedInfo{Reason: "user_interrupt", TurnID: "old_t2"}
	})
	if _, err := tc.PostMessage(context.Background(), "新指令", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	wp3WaitFor(t, 3*time.Second, "post message after interrupt completes", func() bool { return bus.countType(MsgTurnDone) >= 1 })
	if bus.countType(MsgInterruptDismissed) != 2 {
		t.Fatalf("PostMessage should emit interrupt_dismissed when clearing Interrupted: %v", bus.types())
	}
	st, _ = store.Load()
	if st.Interrupted != nil {
		t.Fatal("PostMessage did not clear Interrupted")
	}
}

func TestWP3TurnInterruptAndSendQueueHeadDedup(t *testing.T) {
	tc, store, bus, stub := wp3NewController(t, "sess_ias_wp3", nil)
	stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		_, _ = wp3RunViaReserveHook(ctx, "run-"+item.ItemID, TurnRunResult{})
		if item.Text == "第一条" {
			<-ctx.Done()
			return TurnRunResult{Status: "cancelled", NumTurns: 1}, nil
		}
		return TurnRunResult{Reply: "done:" + item.Text, NumTurns: 1, Status: "completed"}, nil
	})

	if _, err := tc.PostMessage(context.Background(), "第一条", "k1", nil, nil); err != nil {
		t.Fatal(err)
	}
	wp3WaitFor(t, 3*time.Second, "first item running", func() bool { return bus.countType(MsgTurnStart) == 1 })
	if _, err := tc.PostMessage(context.Background(), "第二条", "k2", nil, nil); err != nil {
		t.Fatal(err)
	}

	// 文本等于已排队的「第二条」：去重移动到队首（不复制）并打断当前回合。
	if err := tc.Interrupt(context.Background(), "interrupt-and-send", "第二条", ""); err != nil {
		t.Fatal(err)
	}
	wp3WaitFor(t, 5*time.Second, "all queued items drained in new order", func() bool {
		st, _ := store.Load()
		return len(st.Outbox) == 0 && bus.countType(MsgTurnDone) == 2
	})
	ran := stub.ranSnapshot()
	var texts []string
	for _, it := range ran {
		texts = append(texts, it.Text)
	}
	if strings.Join(texts, "|") != "第一条|第二条" {
		t.Fatalf("dedup move failed, ran = %v", texts)
	}
	st, _ := store.Load()
	if st.Interrupted != nil {
		t.Fatal("interrupt-and-send must NOT leave session in Interrupted state")
	}
	ack, _ := bus.findLast(MsgTurnInterruptAck)
	if ack.Msg["mode"] != "interrupt-and-send" {
		t.Fatalf("expected interrupt-and-send ack, got %+v", ack.Msg)
	}
}

func TestWP3TurnInjectSteerAndReclaimLeftovers(t *testing.T) {
	tc, store, bus, stub := wp3NewController(t, "sess_steer_wp3", nil)
	fakeSM := &wp3FakeSteerSM{running: false}
	tc.steerSM = fakeSM

	// 无 runner 且引擎未 Running：Inject 返回 false、不发 inject_accepted。
	ok, msgID, err := tc.Inject(context.Background(), "现在打断我", "")
	if err != nil || ok || msgID == "" || bus.countType(MsgInjectAccepted) != 0 {
		t.Fatalf("idle Inject: ok=%v msgID=%q err=%v frames=%v", ok, msgID, err, bus.types())
	}

	// runner 支持注入：成功返回 true 并发 inject_accepted。
	stub.mu.Lock()
	stub.injectFn = func(string, string) bool { return true }
	stub.mu.Unlock()
	ok, msgID2, err := tc.Inject(context.Background(), "steer 文本", "m-custom")
	if err != nil || !ok || msgID2 != "m-custom" {
		t.Fatalf("Inject with runner: ok=%v msgID=%q err=%v", ok, msgID2, err)
	}
	f, _ := bus.findLast(MsgInjectAccepted)
	if f.Msg["messageId"] != "m-custom" || f.Msg["mode"] != "steer" {
		t.Fatalf("inject_accepted fields wrong: %+v", f.Msg)
	}

	// 空文本拒绝。
	if _, _, err := tc.Inject(context.Background(), "   ", ""); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("empty inject text should return ErrInvalidInput, got %v", err)
	}

	// 回合结束时未消费的 steer leftover 回收入 outbox（按 messageId 去重、不丢消息，由后续回合执行）。
	fakeSM.mu.Lock()
	fakeSM.leftovers = []feishu.SteerLeftover{
		{MessageID: "m-left-1", Text: "未消费的插话"},
		{MessageID: "m-left-1", Text: "未消费的插话（重复）"},
	}
	fakeSM.mu.Unlock()
	if _, err := tc.PostMessage(context.Background(), "主消息", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	wp3WaitFor(t, 5*time.Second, "main turn and leftover turn both run", func() bool {
		ran := stub.ranSnapshot()
		return len(ran) == 2
	})
	wp3WaitFor(t, 3*time.Second, "outbox drained after leftover", func() bool {
		st, _ := store.Load()
		return len(st.Outbox) == 0
	})
	ran := stub.ranSnapshot()
	if len(ran) != 2 || ran[1].MessageID != "m-left-1" || ran[1].Text != "未消费的插话" {
		t.Fatalf("leftover not requeued cleanly: %+v", ran)
	}
}

func TestWP3TurnUpdateConfigPendingAndBoundaryApply(t *testing.T) {
	tc, store, bus, stub := wp3NewController(t, "sess_cfg_wp3", nil)

	// 非法枚举值
	if _, err := tc.UpdateConfig(context.Background(), ConfigPatch{PermMode: wp3StrPtr("bogus-mode")}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad permMode err = %v", err)
	}
	if _, err := tc.UpdateConfig(context.Background(), ConfigPatch{RunnerMode: wp3StrPtr("weird")}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad runnerMode err = %v", err)
	}
	if _, err := tc.UpdateConfig(context.Background(), ConfigPatch{Executor: wp3StrPtr("gpt")}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("bad executor err = %v", err)
	}

	// 空闲立即生效
	res, err := tc.UpdateConfig(context.Background(), ConfigPatch{PermMode: wp3StrPtr("plan"), ClearAllowRules: true})
	if err != nil || !res.Applied || res.Pending || res.Config.PermMode != "plan" {
		t.Fatalf("idle UpdateConfig: %+v err=%v", res, err)
	}
	wp3WaitFor(t, 2*time.Second, "config_applied published", func() bool { return bus.countType(MsgConfigApplied) >= 1 })

	// 忙时记 PendingConfig；runnerMode/executor 忙时变更拒绝
	gate := make(chan struct{})
	stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		res, _ := wp3RunViaReserveHook(ctx, "run-cfg", TurnRunResult{})
		<-gate
		return res, nil
	})
	if _, err := tc.PostMessage(context.Background(), "busy turn", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	wp3WaitFor(t, 3*time.Second, "busy turn running", func() bool { return bus.countType(MsgTurnStart) >= 1 })

	if _, err := tc.UpdateConfig(context.Background(), ConfigPatch{RunnerMode: wp3StrPtr(RunnerModeDetached)}); !errors.Is(err, ErrConflict) {
		t.Fatalf("busy RunnerMode change err = %v, want ErrConflict", err)
	}

	beforeApplied := bus.countType(MsgConfigApplied)
	res2, err := tc.UpdateConfig(context.Background(), ConfigPatch{Model: wp3StrPtr("model-next")})
	if err != nil || res2.Applied || !res2.Pending || res2.Config.Model != "model-next" {
		t.Fatalf("busy UpdateConfig: %+v err=%v", res2, err)
	}
	st, _ := store.Load()
	if st.PendingConfig == nil || st.PendingConfig.Model != "model-next" || st.Config.Model == "model-next" {
		t.Fatalf("PendingConfig persisted wrong: %+v", st)
	}
	if bus.countType(MsgConfigApplied) != beforeApplied {
		t.Fatal("config_applied must not be broadcast until boundary apply")
	}

	bus.setOnPublish(func(msgType string) {
		if msgType == MsgConfigApplied {
			s, _ := store.Load()
			if s.PendingConfig != nil || s.Config.Model != "model-next" {
				t.Errorf("config_applied published before PendingConfig persisted applied")
			}
		}
	})
	close(gate)
	wp3WaitFor(t, 5*time.Second, "turn done and pending config applied", func() bool {
		s, _ := store.Load()
		return s.PendingConfig == nil && s.Config.Model == "model-next" && bus.countType(MsgConfigApplied) > beforeApplied
	})
	if _, err := tc.UpdateConfig(context.Background(), ConfigPatch{}); err != nil {
		t.Fatalf("no-op UpdateConfig: %v", err)
	}
}

func TestWP3TurnWorkersMutexAndHandoffAndBindOwner(t *testing.T) {
	var activeWorkers int
	var wmu sync.Mutex
	tc, store, bus, stub := wp3NewController(t, "sess_owner_wp3", func(d *TurnDeps) {
		d.WorkersActive = func(string) int {
			wmu.Lock()
			defer wmu.Unlock()
			return activeWorkers
		}
	})
	host := newWP3FakeHost()
	tc.deps.Host = host

	// 1. workers_active 互斥：PostMessage 返回 ErrWorkersActive。
	wmu.Lock()
	activeWorkers = 2
	wmu.Unlock()
	if _, err := tc.PostMessage(context.Background(), "hi", "", nil, nil); !errors.Is(err, ErrWorkersActive) {
		t.Fatalf("expected ErrWorkersActive, got %v", err)
	}
	wmu.Lock()
	activeWorkers = 0
	wmu.Unlock()

	// 2. BindOwner 首次绑定、二次冲突返回 ErrNotFound、admin 空 key 只读。
	st, err := tc.BindOwner("app-x", "user:1001")
	if err != nil || st.OwnerKey != "user:1001" || st.OwnerApp != "app-x" {
		t.Fatalf("BindOwner first: %+v err=%v", st, err)
	}
	sp, gerr := host.Get("sess_owner_wp3")
	if gerr != nil || sp.OwnerID != "user:1001" || sp.App != "app-x" {
		t.Fatalf("Spec owner not written: %+v err=%v", sp, gerr)
	}
	// Spec.OwnerID 不改变 SpecHash？App 参与 hash，这里检查 CreateIfAbsent 幂等。
	if _, err := tc.BindOwner("app-x", "user:1002"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("owner mismatch should return ErrNotFound, got %v", err)
	}
	if st, err := tc.BindOwner("", ""); err != nil || st.OwnerKey != "user:1001" {
		t.Fatalf("admin read-only BindOwner failed: %+v %v", st, err)
	}
	if host.ensureCalls != 0 {
		t.Fatalf("BindOwner must not call Host.Ensure on live/new sessions unnecessarily: %d", host.ensureCalls)
	}

	// 3. Handoff：未开始排队项移出、ownerTrack 改 local、不写 Interrupted；之后写请求返回 ErrHandoffInProgress。
	// 暂停泵：构造一条 Interrupted（或直接测试前注入后再 Handoff）
	_, _ = store.Update(func(s *PersistedState) {
		s.Phase = PhaseInterrupted
		s.Interrupted = &InterruptedInfo{Reason: "server_restart", TurnID: "t_prev", LastUserText: "中断前"}
	})
	res, err := tc.PostMessage(context.Background(), "排队后交接", "hk-1", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// PostMessage 清了 Interrupted，再设置一个 Interrupted 以验证 Handoff 不新增 interrupted 也不乱改。
	_, _ = store.Update(func(s *PersistedState) {
		s.Interrupted = &InterruptedInfo{Reason: "server_restart", TurnID: "t_prev2"}
	})
	_ = res

	moved, _, err := tc.Handoff(context.Background(), "local", true)
	if err != nil {
		t.Fatalf("Handoff: %v", err)
	}
	if len(moved) != 1 || moved[0].Text != "排队后交接" {
		t.Fatalf("Handoff moved items wrong: %+v", moved)
	}
	st, _ = store.Load()
	if st.OwnerTrack != "local" || len(st.Outbox) != 0 || st.Busy {
		t.Fatalf("state after Handoff wrong: %+v", st)
	}
	if st.Interrupted == nil || st.Interrupted.TurnID != "t_prev2" {
		t.Fatalf("Handoff must not synthesize/alter Interrupted: %+v", st.Interrupted)
	}
	time.Sleep(30 * time.Millisecond)
	if len(stub.ranSnapshot()) != 0 {
		t.Fatalf("handed-off queued item must not run locally: %+v", stub.ranSnapshot())
	}
	if _, err := tc.PostMessage(context.Background(), "x", "", nil, nil); !errors.Is(err, ErrHandoffInProgress) {
		t.Fatalf("PostMessage after Handoff err = %v, want ErrHandoffInProgress", err)
	}
	if _, _, err := tc.Inject(context.Background(), "x", ""); !errors.Is(err, ErrHandoffInProgress) {
		t.Fatalf("Inject after Handoff err = %v, want ErrHandoffInProgress", err)
	}
	_ = bus
}

func TestWP3TurnWorkerExternalGuardRefcountSharedPerSM(t *testing.T) {
	sm := &feishu.SessionManager{}
	sid1, sid2 := "sess_guard_a_wp3", "sess_guard_b_wp3"
	tc1, _, _, _ := wp3NewController(t, sid1, func(d *TurnDeps) { d.SM = sm })
	// tc1 新建时 OwnerTrack == claude_go，NewTurnController 已 retain 一次。
	tc2, _, _, _ := wp3NewController(t, sid2, func(d *TurnDeps) { d.SM = sm })

	req := httptest.NewRequest("POST", "/api/sessions/"+sid1+"/workers/messages", nil)
	_, err := sm.SubmitWorkerMessage(req, sid1, sessionapi.WorkerIncoming{Text: "hi"})
	if err == nil || !strings.Contains(err.Error(), "rc_mode_exclusive") {
		t.Fatalf("expected rc_mode_exclusive while session owned by RC, got %v", err)
	}
	// 另一个未受管会话不受 guard 拦截。
	if _, err := sm.SubmitWorkerMessage(req, "other_unmanaged_sess", sessionapi.WorkerIncoming{Text: "hi"}); err != nil && strings.Contains(err.Error(), "rc_mode_exclusive") {
		t.Fatalf("guard leaked to other session: %v", err)
	}

	// tc1 Dispose 释放自己的 guard，tc2 的 guard 仍在。
	tc1.Dispose(context.Background(), false)
	if _, err := sm.SubmitWorkerMessage(req, sid1, sessionapi.WorkerIncoming{Text: "hi"}); err != nil && strings.Contains(err.Error(), "rc_mode_exclusive") {
		t.Fatalf("guard for sid1 should be released after tc1 Dispose: %v", err)
	}
	if _, err := sm.SubmitWorkerMessage(req, sid2, sessionapi.WorkerIncoming{Text: "hi"}); err == nil || !strings.Contains(err.Error(), "rc_mode_exclusive") {
		t.Fatalf("guard for sid2 should still be installed: %v", err)
	}
	// 重复 Dispose 幂等。
	tc1.Dispose(context.Background(), false)
	tc2.Dispose(context.Background(), false)
	turnWorkerGuards.Lock()
	_, stillThere := turnWorkerGuards.bySM[sm]
	turnWorkerGuards.Unlock()
	if stillThere {
		t.Fatal("turnWorkerGuards registry leaked empty SM entry after all released")
	}
}

func TestWP3TurnAdmissionLeaseLifecycleAndBusyReleaseBeforeRetry(t *testing.T) {
	tc, _, bus, stub := wp3NewController(t, "sess_adm_wp3", nil)
	var mu sync.Mutex
	acquired, released := 0, 0
	tc.admissionHook = func(ctx context.Context) (func(), error) {
		mu.Lock()
		acquired++
		mu.Unlock()
		var once sync.Once
		return func() {
			once.Do(func() {
				mu.Lock()
				released++
				mu.Unlock()
			})
		}, nil
	}
	attempts := 0
	stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		mu.Lock()
		attempts++
		n := attempts
		// 前一次若发生 busy，租约必须在重试进入前已释放（acquired - released == 0）。
		if acquired-released != 1 {
			mu.Unlock()
			t.Errorf("expected exactly 1 outstanding admission lease during RunTurn, got acquired=%d released=%d", acquired, released)
		}
		mu.Unlock()
		if n == 1 {
			// 第一次模拟未触发 reserve hook 直接 ErrSessionBusy：退避前必须释放 admission 租约。
			return TurnRunResult{}, feishu.ErrSessionBusy
		}
		return wp3RunViaReserveHook(ctx, "run-adm", TurnRunResult{Reply: "ok", NumTurns: 1, Status: "completed"})
	})
	if _, err := tc.PostMessage(context.Background(), "正常任务", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	wp3WaitFor(t, 3*time.Second, "admission turn completes after busy retry", func() bool { return bus.countType(MsgTurnDone) == 1 })
	mu.Lock()
	if acquired != 2 || released != 2 {
		t.Fatalf("admission lease not paired across retry: acquired=%d released=%d", acquired, released)
	}
	mu.Unlock()
	if bus.countType(MsgTurnStart) != 1 {
		t.Fatalf("turn_start should only emit once after busy retry, got %d", bus.countType(MsgTurnStart))
	}
}

func TestWP3TurnAttachAdoptsRunningTurnWithoutDuplicateTurnStart(t *testing.T) {
	sid := "sess_adopt_wp3"
	origItem := OutboxItem{ItemID: "it_adopt_1", TurnID: "turn_adopt_1", Text: "重启前的问题", Status: "running", EnqueuedAt: time.Now()}
	store := wp3NewFakeStore(sid)
	_, _ = store.Update(func(s *PersistedState) {
		s.Busy = true
		s.Phase = PhaseRunning
		s.Outbox = []OutboxItem{origItem}
		s.Turn = &TurnInfo{ID: origItem.TurnID, RunID: "run_before", StartedAt: time.Now().Add(-time.Minute), LastUserText: origItem.Text}
	})
	bus := newWP3FakeBus()
	eng, err := NewTurnController(sid, TurnDeps{Store: store, Bus: bus, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	tc := eng.(*TurnController)
	defer tc.Dispose(context.Background(), false)

	stub := newWP3StubRunner()
	var ranCount int
	var ranMu sync.Mutex
	stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		ranMu.Lock()
		ranCount++
		ranMu.Unlock()
		if item.TurnID != "turn_adopt_1" {
			t.Errorf("adopted item TurnID = %s", item.TurnID)
		}
		return TurnRunResult{Reply: "接着流式跑完了", NumTurns: 1, Status: "completed"}, nil
	})
	tc.SetRunnerForTest(stub)

	// 构造 outbox 已清、仅剩 resumeTurn 的退化场景下也能收养成功（这里先给匹配 running 项）。
	tc.SetAttachMeta(&RunnerMeta{Pid: 12345, RunnerID: "r_adopt", Kind: "native"}, &origItem)
	if err := tc.Ensure(context.Background(), SessionConfig{}); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	wp3WaitFor(t, 5*time.Second, "adopted turn emits turn_done", func() bool { return bus.countType(MsgTurnDone) == 1 })
	ranMu.Lock()
	if ranCount != 1 {
		t.Errorf("attached RunTurn called %d times, want 1", ranCount)
	}
	ranMu.Unlock()
	if bus.countType(MsgTurnStart) != 0 {
		t.Fatalf("adopt must not re-emit turn_start, got %d", bus.countType(MsgTurnStart))
	}
	td, _ := bus.findLast(MsgTurnDone)
	if td.Msg["turnId"] != "turn_adopt_1" || td.Msg["status"] != "completed" || td.Msg["text"] != "接着流式跑完了" {
		t.Fatalf("adopt turn_done fields wrong: %+v", td.Msg)
	}
	st, _ := store.Load()
	if st.Busy || st.Turn != nil || st.Phase != PhaseIdle || len(st.Outbox) != 0 {
		t.Fatalf("state not cleaned after adopt finalize: %+v", st)
	}

	// 第二档补充：outbox 里找不到匹配项时直接用 *resumeTurn 跑收养观察。
	store2 := wp3NewFakeStore(sid + "_2")
	_, _ = store2.Update(func(s *PersistedState) { s.Busy = true; s.Phase = PhaseRunning })
	bus2 := newWP3FakeBus()
	eng2, err := NewTurnController(sid+"_2", TurnDeps{Store: store2, Bus: bus2, Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	tc2 := eng2.(*TurnController)
	defer tc2.Dispose(context.Background(), false)
	stub2 := newWP3StubRunner()
	tc2.SetRunnerForTest(stub2)
	rt := OutboxItem{ItemID: "it_orphan", TurnID: "turn_orphan", Text: "孤儿在跑回合"}
	tc2.SetAttachMeta(&RunnerMeta{Pid: 999, RunnerID: "r2"}, &rt)
	if err := tc2.Ensure(context.Background(), SessionConfig{}); err != nil {
		t.Fatalf("Ensure 2: %v", err)
	}
	wp3WaitFor(t, 5*time.Second, "orphan resumeTurn adopt done", func() bool { return bus2.countType(MsgTurnDone) == 1 })
	td2, _ := bus2.findLast(MsgTurnDone)
	if td2.Msg["turnId"] != "turn_orphan" || bus2.countType(MsgTurnStart) != 0 {
		t.Fatalf("orphan adopt result wrong: %+v", td2.Msg)
	}
	if s2, _ := store2.Load(); s2.Busy {
		t.Fatal("Busy stuck true after orphan adopt")
	}
}

func TestWP3TurnDisposeKillFlagPassthroughAndSnapshotFallback(t *testing.T) {
	tc, _, _, stub := wp3NewController(t, "sess_disp_wp3", nil)
	stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		<-ctx.Done()
		return TurnRunResult{}, ctx.Err()
	})
	if _, err := tc.PostMessage(context.Background(), "to be killed", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	tc.Dispose(context.Background(), true)
	if kill, ok := stub.lastDisposeKill(); !ok || !kill {
		t.Fatalf("Dispose(killRunner=true) not passed to runner.Dispose: kill=%v ok=%v", kill, ok)
	}
	if _, err := tc.PostMessage(context.Background(), "after dispose", "", nil, nil); err == nil {
		t.Fatal("PostMessage after Dispose should fail")
	}

	// Dispose(killRunner=false) 绝不杀 detached runner（透传 false）且不写 Interrupted 覆盖重启档②判定。
	store2 := wp3NewFakeStore("sess_disp_false_wp3")
	store2.st.Busy = true
	store2.st.Phase = PhaseRunning
	bus2 := newWP3FakeBus()
	eng2, _ := NewTurnController("sess_disp_false_wp3", TurnDeps{Store: store2, Bus: bus2, Logf: func(string, ...any) {}})
	tc2 := eng2.(*TurnController)
	stub2 := newWP3StubRunner()
	tc2.SetRunnerForTest(stub2)
	tc2.Dispose(context.Background(), false)
	if kill, ok := stub2.lastDisposeKill(); !ok || kill {
		t.Fatalf("Dispose(killRunner=false) should pass kill=false: kill=%v ok=%v", kill, ok)
	}
	if st, _ := store2.Load(); !st.Busy || st.Phase != PhaseRunning {
		t.Fatalf("Dispose(false) should leave busy=true for RestoreAll tier2: %+v", st)
	}
}

func TestWP3TurnConcurrentPostAndIdempotencyRaceFree(t *testing.T) {
	tc, _, bus, _ := wp3NewController(t, "sess_race_wp3", nil)
	const N = 12
	var wg sync.WaitGroup
	errs := make(chan error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := fmt.Sprintf("race-key-%d", i%4) // 4 个唯一 key 重复提交
			_, err := tc.PostMessage(context.Background(), fmt.Sprintf("msg-%d", i%4), key, nil, nil)
			if err != nil {
				errs <- err
			}
			_ = tc.Snapshot()
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent PostMessage error: %v", err)
	}
	wp3WaitFor(t, 8*time.Second, "exactly 4 unique turns executed", func() bool {
		return bus.countType(MsgTurnDone) == 4
	})
	if got := bus.countType(MsgTurnQueued); got != 4 {
		t.Fatalf("turn_queued count = %d, want 4 (turnKey dedup)", got)
	}
}
