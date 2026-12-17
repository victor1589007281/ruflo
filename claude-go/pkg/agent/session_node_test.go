package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/graph"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

type fakeSessionExecutor struct {
	mu sync.Mutex

	specs map[string]sessionapi.Spec

	getCalls     int
	ensureCalls  int
	createCalls  int
	reserveErr   []error
	reserveCalls int
	runFn        func(ctx context.Context, runID, id, text string, obs sessionapi.RunObserver) (string, error)
	runCalls     int
	runTexts     []string
	tokens       *sessionapi.Usage
	tokensErr    error
	releaseErr   error
	releaseCalls int
	injectOK     bool
	injectErr    error
	lastCreated  sessionapi.Spec
	lastHash     string
}

func newFakeSessionExecutor() *fakeSessionExecutor {
	return &fakeSessionExecutor{specs: map[string]sessionapi.Spec{}, injectOK: true}
}

func (f *fakeSessionExecutor) Get(_ context.Context, id string) (sessionapi.Spec, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls++
	if s, ok := f.specs[id]; ok {
		return s, nil
	}
	return sessionapi.Spec{}, sessionapi.ErrNotFound
}

func (f *fakeSessionExecutor) Ensure(_ context.Context, spec sessionapi.Spec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureCalls++
	f.specs[spec.ID] = spec
	return nil
}

func (f *fakeSessionExecutor) CreateIfAbsent(_ context.Context, spec sessionapi.Spec, expectedHash string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	if existing, ok := f.specs[spec.ID]; ok {
		if sessionapi.SpecHash(existing) != expectedHash {
			return sessionapi.ErrTemplateMismatch
		}
		return nil
	}
	f.specs[spec.ID] = spec
	f.lastCreated = spec
	f.lastHash = expectedHash
	return nil
}

func (f *fakeSessionExecutor) Reserve(_ context.Context, id string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reserveCalls++
	if len(f.reserveErr) > 0 {
		err := f.reserveErr[0]
		f.reserveErr = f.reserveErr[1:]
		if err != nil {
			return "", err
		}
	}
	if _, ok := f.specs[id]; !ok {
		return "", sessionapi.ErrNotFound
	}
	return "run-" + id, nil
}

func (f *fakeSessionExecutor) Run(ctx context.Context, runID, id, text string, obs sessionapi.RunObserver) (string, error) {
	f.mu.Lock()
	f.runCalls++
	f.runTexts = append(f.runTexts, text)
	fn := f.runFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, runID, id, text, obs)
	}
	return "ok:" + text, nil
}

func (f *fakeSessionExecutor) Tokens(_ context.Context, _ string) (*sessionapi.Usage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokens, f.tokensErr
}

func (f *fakeSessionExecutor) Inject(_ context.Context, _, _ string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.injectOK, f.injectErr
}

func (f *fakeSessionExecutor) Release(_ context.Context, _, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releaseCalls++
	return f.releaseErr
}

func (f *fakeSessionExecutor) ReservedRunID(id string) string { return "" }

type sessionEvent struct {
	typ  string
	data map[string]any
}

func collectEvents() (func(string, map[string]any), *[]sessionEvent) {
	var events []sessionEvent
	return func(typ string, data map[string]any) {
		events = append(events, sessionEvent{typ: typ, data: data})
	}, &events
}

func findSessionEvent(events []sessionEvent, typ string) []sessionEvent {
	var out []sessionEvent
	for _, ev := range events {
		if ev.typ == typ {
			out = append(out, ev)
		}
	}
	return out
}

func sessionTestNode(sb *graph.SessionBinding, suspend *graph.SuspendSpec) graph.NodeSpec {
	return graph.NodeSpec{
		ID:      "verify",
		Kind:    graph.NodeKindAgent,
		Agent:   graph.AgentSpec{Role: "reviewer", Prompt: "核对 {objective}", Session: sb},
		Suspend: suspend,
	}
}

func sessionTestInput(runID string, emit func(string, map[string]any)) graph.NodeInput {
	return graph.NodeInput{
		Objective: "检查变更",
		RunID:     runID,
		Params:    map[string]string{},
		Emit:      emit,
	}
}

func TestSessionNode_ResolveAndSuccess(t *testing.T) {
	f := newFakeSessionExecutor()
	f.tokens = &sessionapi.Usage{In: 10, Out: 5}
	r, err := NewSessionNodeRunner(f)
	if err != nil {
		t.Fatal(err)
	}
	emit, events := collectEvents()
	node := sessionTestNode(&graph.SessionBinding{ID: "fixed-1", OnMissing: "fail"}, nil)
	res := r.RunNode(context.Background(), node, sessionTestInput("runA", emit))
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "session_not_found:fixed-1") {
		t.Fatalf("missing session expected failed not_found, got %+v", res)
	}
	if f.ensureCalls != 0 {
		t.Fatalf("on_missing=fail 不应调用 Ensure/Create: ensure=%d create=%d", f.ensureCalls, f.createCalls)
	}

	f.specs["fixed-1"] = sessionapi.Spec{ID: "fixed-1"}
	res = r.RunNode(context.Background(), node, sessionTestInput("runB", emit))
	if res.Status != graph.NodeStatusCompleted || !strings.Contains(res.Output, "核对 检查变更") {
		t.Fatalf("正常路径结果 = %+v", res)
	}
	if res.Tokens != 15 || res.TokensUnknown {
		t.Fatalf("tokens = %d unknown=%v, want 15/false", res.Tokens, res.TokensUnknown)
	}
	if f.releaseCalls != 1 {
		t.Fatalf("Release 调用 = %d, want 1", f.releaseCalls)
	}
	if len(findSessionEvent(*events, "node.session.attached")) != 1 || len(findSessionEvent(*events, "node.session.send_intent")) != 1 {
		t.Fatalf("缺少 attached/send_intent 事件: %+v", *events)
	}
}

func TestSessionNode_EphemeralAndCreateTemplate(t *testing.T) {
	f := newFakeSessionExecutor()
	r, _ := NewSessionNodeRunner(f)
	emit, _ := collectEvents()
	node := sessionTestNode(&graph.SessionBinding{
		Ephemeral: "run:{runId}", Template: "dev.coder", OnMissing: "create", Scope: "run",
	}, nil)
	res := r.RunNode(context.Background(), node, sessionTestInput("very-long-run-id-abc", emit))
	if res.Status != graph.NodeStatusCompleted {
		t.Fatalf("ephemeral/create 失败: %+v", res)
	}
	if f.createCalls != 1 {
		t.Fatalf("CreateIfAbsent 调用 = %d, want 1", f.createCalls)
	}
	if !strings.HasPrefix(f.lastCreated.ID, "ses-") || len(f.lastCreated.ID) != 20 {
		t.Fatalf("ephemeral id = %q, want ses-+16hex", f.lastCreated.ID)
	}
	if f.lastCreated.App != sessionInternalApp {
		t.Fatalf("App = %q, want %q", f.lastCreated.App, sessionInternalApp)
	}
	if f.lastHash != sessionapi.SpecHash(f.lastCreated) {
		t.Fatalf("CreateIfAbsent hash 不一致")
	}

	// 同一 run 的第二次执行应复用已创建的会话，不重复创建。
	res2 := r.RunNode(context.Background(), node, sessionTestInput("very-long-run-id-abc", emit))
	if res2.Status != graph.NodeStatusCompleted || f.createCalls != 1 {
		t.Fatalf("复用失败 res=%+v createCalls=%d", res2, f.createCalls)
	}
}

func TestSessionNode_ScopeChangeAndFallback(t *testing.T) {
	f := newFakeSessionExecutor()
	r, _ := NewSessionNodeRunner(f)
	emit, events := collectEvents()
	in := sessionTestInput("runChange", emit)
	in.Params["change_key"] = "PR-42"
	f.specs["unused"] = sessionapi.Spec{ID: "unused"}
	// 先通过 template create 让 change 实例被创建。
	node := sessionTestNode(&graph.SessionBinding{Template: "verify.reviewer", Scope: "change", OnMissing: "create"}, nil)
	res := r.RunNode(context.Background(), node, in)
	if res.Status != graph.NodeStatusCompleted {
		t.Fatalf("change scope 失败: %+v", res)
	}
	if !strings.HasPrefix(f.lastCreated.ID, "verify-reviewer-") {
		t.Fatalf("change id = %q, want verify-reviewer-<hash>", f.lastCreated.ID)
	}

	// 缺 changeKey → 回退 global 固定 id + scope_fallback 事件。
	f2 := newFakeSessionExecutor()
	r2, _ := NewSessionNodeRunner(f2)
	emit2, events2 := collectEvents()
	in2 := sessionTestInput("runFallback", emit2)
	node2 := sessionTestNode(&graph.SessionBinding{Template: "verify.reviewer", Scope: "change", OnMissing: "create"}, nil)
	res2 := r2.RunNode(context.Background(), node2, in2)
	if res2.Status != graph.NodeStatusCompleted {
		t.Fatalf("fallback 失败: %+v", res2)
	}
	if f2.lastCreated.ID != "verify-reviewer" {
		t.Fatalf("fallback id = %q, want verify-reviewer", f2.lastCreated.ID)
	}
	if len(findSessionEvent(*events2, "node.session.scope_fallback")) != 1 {
		t.Fatalf("缺少 scope_fallback 事件: %+v", *events2)
	}
	_ = events
}

func TestSessionNode_TemplateMismatchFailClosed(t *testing.T) {
	f := newFakeSessionExecutor()
	f.specs["verify-reviewer"] = sessionapi.Spec{ID: "verify-reviewer", Cwd: "/wrong"}
	r, _ := NewSessionNodeRunner(f)
	emit, _ := collectEvents()
	node := sessionTestNode(&graph.SessionBinding{Template: "verify.reviewer", Scope: "change", OnMissing: "create"}, nil)
	res := r.RunNode(context.Background(), node, sessionTestInput("runMismatch", emit))
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "template_mismatch") {
		t.Fatalf("漂移应 fail closed, got %+v", res)
	}
	if f.createCalls != 0 || f.runCalls != 0 {
		t.Fatalf("漂移后不应创建/运行: create=%d run=%d", f.createCalls, f.runCalls)
	}
	if got := f.specs["verify-reviewer"].Cwd; got != "/wrong" {
		t.Fatalf("既有规格被改动: %q", got)
	}
}

func TestSessionNode_BusyFailFastAndRetryExhausted(t *testing.T) {
	f := newFakeSessionExecutor()
	f.specs["busy-1"] = sessionapi.Spec{ID: "busy-1"}
	f.reserveErr = []error{sessionapi.ErrBusy, sessionapi.ErrBusy, sessionapi.ErrBusy, sessionapi.ErrBusy, sessionapi.ErrBusy}
	r, _ := NewSessionNodeRunner(f)
	emit, events := collectEvents()

	nodeFast := sessionTestNode(&graph.SessionBinding{ID: "busy-1", Wait: "fail_fast"}, &graph.SuspendSpec{MaxRevives: 3})
	res := r.RunNode(context.Background(), nodeFast, sessionTestInput("runBusyFast", emit))
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "busy") {
		t.Fatalf("fail_fast busy = %+v", res)
	}

	nodeRetry := sessionTestNode(&graph.SessionBinding{ID: "busy-1", Wait: "retry_or_fail", MaxBusyRetries: 3},
		&graph.SuspendSpec{MaxRevives: 9, MaxWaitSec: 60})
	ran := 0
	for i := 0; i < 4; i++ {
		in := sessionTestInput("runBusyRetry", emit)
		if i > 0 {
			in.Revive = &graph.Revival{Count: i}
		}
		res = r.RunNode(context.Background(), nodeRetry, in)
		if res.Status == graph.NodeStatusSuspended {
			ran++
			if res.ReviveAfter <= 0 {
				t.Fatalf("busy suspended 必须 ReviveAfter>0: %+v", res)
			}
			continue
		}
		break
	}
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "busy_exhausted") {
		t.Fatalf("耗尽应为 busy_exhausted failed, got %+v", res)
	}
	if res.ReviveAfter != 0 {
		t.Fatalf("busy_exhausted ReviveAfter = %v, want 0", res.ReviveAfter)
	}
	if ran != 3 {
		t.Fatalf("busy suspended 次数 = %d, want 3", ran)
	}
	if f.runCalls != 0 {
		t.Fatalf("busy 路径不应调用 Run: %d", f.runCalls)
	}
	if len(findSessionEvent(*events, "node.session.busy")) != 3 {
		t.Fatalf("busy 事件数 = %d, want 3", len(findSessionEvent(*events, "node.session.busy")))
	}
}

func sessionJournalEvents(t *testing.T, j graph.Journal, typ string) []graph.Event {
	t.Helper()
	evs, err := j.ReadAll()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	out := make([]graph.Event, 0, len(evs))
	for _, ev := range evs {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

func assertSessionBusyEngineJournal(t *testing.T, j graph.Journal, waits []time.Duration, runnerClamped bool, terminal string) {
	t.Helper()
	suspended := sessionJournalEvents(t, j, graph.EvNodeSuspended)
	if len(suspended) != len(waits) {
		t.Fatalf("node.suspended 数量 = %d, want %d: %+v", len(suspended), len(waits), suspended)
	}
	for i, ev := range suspended {
		final, ok := ev.Data["final"].(bool)
		if !ok || final {
			t.Errorf("node.suspended[%d] final = %v (ok=%v), want explicit false", i, ev.Data["final"], ok)
		}
		if got, ok := ev.Data["revive_after_ms"].(int64); !ok || got != waits[i].Milliseconds() {
			t.Errorf("node.suspended[%d] revive_after_ms = %v, want %d", i, ev.Data["revive_after_ms"], waits[i].Milliseconds())
		}
		// runner 可能已先把 ReviveAfter 夹到 MaxWaitSec；引擎看到的若已不超过
		// 自己的上限，就不再标 clamped。runner 的夹紧标志在 node.session.busy 断言。
		if got, ok := ev.Data["clamped"].(bool); !ok || got {
			t.Errorf("node.suspended[%d] engine clamped = %v, want false", i, ev.Data["clamped"])
		}
	}
	revived := sessionJournalEvents(t, j, graph.EvNodeRevived)
	if len(revived) != len(waits) {
		t.Fatalf("node.revived 数量 = %d, want %d: %+v", len(revived), len(waits), revived)
	}
	for i, ev := range revived {
		if got, ok := ev.Data["revive"].(int); !ok || got != i+1 {
			t.Errorf("node.revived[%d] revive = %v, want %d", i, ev.Data["revive"], i+1)
		}
		if got, ok := ev.Data["after_ms"].(int64); !ok || got != waits[i].Milliseconds() {
			t.Errorf("node.revived[%d] after_ms = %v, want %d", i, ev.Data["after_ms"], waits[i].Milliseconds())
		}
		if got, ok := ev.Data["clamped"].(bool); !ok || got {
			t.Errorf("node.revived[%d] engine clamped = %v, want false", i, ev.Data["clamped"])
		}
	}
	busy := sessionJournalEvents(t, j, "node.session.busy")
	if len(busy) != len(waits) {
		t.Fatalf("node.session.busy 数量 = %d, want %d", len(busy), len(waits))
	}
	for i, ev := range busy {
		if got, ok := ev.Data["backoff_ms"].(int64); !ok || got != waits[i].Milliseconds() {
			t.Errorf("node.session.busy[%d] backoff_ms = %v, want %d", i, ev.Data["backoff_ms"], waits[i].Milliseconds())
		}
		if got, ok := ev.Data["clamped"].(bool); !ok || got != runnerClamped {
			t.Errorf("node.session.busy[%d] runner clamped = %v, want %v", i, ev.Data["clamped"], runnerClamped)
		}
	}
	completed := sessionJournalEvents(t, j, graph.EvNodeCompleted)
	failed := sessionJournalEvents(t, j, graph.EvNodeFailed)
	finished := sessionJournalEvents(t, j, graph.EvRunFinished)
	if len(finished) != 1 || finished[0].Data["status"] != terminal {
		t.Errorf("run.finished = %+v, want status=%s", finished, terminal)
	}
	switch terminal {
	case graph.RunStatusCompleted:
		if len(completed) != 1 || len(failed) != 0 {
			t.Errorf("成功终局事件: completed=%d failed=%d, want 1/0", len(completed), len(failed))
		}
	case graph.RunStatusFailed:
		if len(completed) != 0 || len(failed) != 1 {
			t.Fatalf("失败终局事件: completed=%d failed=%d, want 0/1", len(completed), len(failed))
		}
		if errText, _ := failed[0].Data["error"].(string); !strings.Contains(errText, "busy_exhausted") {
			t.Errorf("node.failed error = %q, want busy_exhausted", errText)
		}
	default:
		t.Fatalf("未知终局 %q", terminal)
	}
}

func TestSessionNode_BusyGraphEngine(t *testing.T) {
	tests := []struct {
		name         string
		reserveErr   []error
		maxWaitSec   int
		wantStatus   string
		wantWaits    []time.Duration
		wantClamped  bool
		wantRunCalls int
	}{
		{
			name:         "前两次 busy 后成功",
			reserveErr:   []error{sessionapi.ErrBusy, sessionapi.ErrBusy},
			maxWaitSec:   4,
			wantStatus:   graph.RunStatusCompleted,
			wantWaits:    []time.Duration{2 * time.Second, 4 * time.Second},
			wantRunCalls: 1,
		},
		{
			name:         "持续 busy 耗尽且单次等待夹紧",
			reserveErr:   []error{sessionapi.ErrBusy, sessionapi.ErrBusy, sessionapi.ErrBusy},
			maxWaitSec:   1,
			wantStatus:   graph.RunStatusFailed,
			wantWaits:    []time.Duration{time.Second, time.Second},
			wantClamped:  true,
			wantRunCalls: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeSessionExecutor()
			f.specs["busy-engine"] = sessionapi.Spec{ID: "busy-engine"}
			f.reserveErr = append([]error(nil), tt.reserveErr...)
			f.tokens = &sessionapi.Usage{In: 1, Out: 2}
			r, err := NewSessionNodeRunner(f)
			if err != nil {
				t.Fatal(err)
			}
			node := sessionTestNode(&graph.SessionBinding{
				ID: "busy-engine", Wait: "retry_or_fail", MaxBusyRetries: 2,
			}, &graph.SuspendSpec{MaxRevives: 2, MaxWaitSec: tt.maxWaitSec})
			spec := graph.GraphSpec{Name: "session-busy-engine", Nodes: []graph.NodeSpec{node}}
			j := graph.NewMemoryJournal()
			e := &graph.Engine{Runner: r, Journal: j, MaxParallel: 1}
			res, err := e.Run(context.Background(), spec, graph.RunOpts{RunID: "run-busy-engine", Objective: "检查变更"})
			if err != nil {
				t.Fatalf("graph.Engine.Run: %v", err)
			}
			if res.Status != tt.wantStatus {
				t.Fatalf("run status = %q, want %q; result=%+v", res.Status, tt.wantStatus, res)
			}
			if len(res.Suspended) != 0 {
				t.Fatalf("成功或 busy_exhausted 后不应留下终局挂起: %+v", res.Suspended)
			}
			if f.reserveCalls != 3 || f.runCalls != tt.wantRunCalls {
				t.Fatalf("executor calls: Reserve=%d Run=%d, want 3/%d", f.reserveCalls, f.runCalls, tt.wantRunCalls)
			}
			got := res.Nodes["verify"]
			switch tt.wantStatus {
			case graph.RunStatusCompleted:
				if got.Status != graph.NodeStatusCompleted {
					t.Fatalf("node result = %+v, want completed", got)
				}
			case graph.RunStatusFailed:
				if got.Status != graph.NodeStatusFailed || !strings.Contains(got.Err, "busy_exhausted") {
					t.Fatalf("node result = %+v, want failed busy_exhausted", got)
				}
			}
			assertSessionBusyEngineJournal(t, j, tt.wantWaits, tt.wantClamped, tt.wantStatus)
		})
	}
}

func TestSessionNode_BusyBackoffCap(t *testing.T) {
	want := []time.Duration{
		2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second,
		30 * time.Second, 30 * time.Second, 30 * time.Second,
	}
	for k, expected := range want {
		if got := sessionBusyBackoff(k); got != expected {
			t.Errorf("sessionBusyBackoff(%d) = %v, want %v", k, got, expected)
		}
	}
}

func TestSessionNode_DecisionSuspendResumeRoundsAndExpiry(t *testing.T) {
	f := newFakeSessionExecutor()
	f.specs["dec-1"] = sessionapi.Spec{ID: "dec-1"}
	f.runFn = func(_ context.Context, _, _, text string, _ sessionapi.RunObserver) (string, error) {
		return "需要确认\n```json\n{\"decision_requested\":{\"prompt\":\"是否继续?\",\"request_id\":\"req-1\",\"round\":2,\"deadline_sec\":60}}\n```", nil
	}
	r, _ := NewSessionNodeRunner(f)
	r.now = func() time.Time { return time.Unix(1000, 0) }
	emit, events := collectEvents()
	node := sessionTestNode(&graph.SessionBinding{ID: "dec-1", Decision: "suspend", MaxDecisionRounds: 5},
		&graph.SuspendSpec{MaxRevives: 3})

	res := r.RunNode(context.Background(), node, sessionTestInput("runDec", emit))
	if res.Status != graph.NodeStatusSuspended || res.Pending == nil {
		t.Fatalf("decision suspend = %+v", res)
	}
	if res.Pending.Kind != "decision" || res.Pending.Prompt != "是否继续?" || res.Pending.Round != 2 ||
		res.Pending.RequestID != "req-1" || res.Pending.DeadlineAt == 0 {
		t.Fatalf("Pending = %+v", res.Pending)
	}
	if len(findSessionEvent(*events, "node.session.suspended")) != 1 {
		t.Fatalf("缺少 node.session.suspended")
	}

	// 超出轮次上限 → decision_exhausted。
	in := sessionTestInput("runDec", emit)
	in.Revive = &graph.Revival{Pending: &graph.PendingState{Kind: "decision", Round: 5}, Response: "继续"}
	res = r.RunNode(context.Background(), node, in)
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "decision_exhausted") {
		t.Fatalf("轮次超限应 failed decision_exhausted, got %+v", res)
	}

	// 截止时间已过且无答复 → decision_expired。
	in = sessionTestInput("runDec", emit)
	in.Revive = &graph.Revival{Pending: &graph.PendingState{Kind: "decision", Round: 2, DeadlineAt: 999000}}
	res = r.RunNode(context.Background(), node, in)
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "decision_expired") {
		t.Fatalf("过期应 failed decision_expired, got %+v", res)
	}

	// 带答复 resume：把答复作为新消息发进同一会话。
	f.runFn = func(_ context.Context, _, _, text string, _ sessionapi.RunObserver) (string, error) {
		return "已按答复继续", nil
	}
	f.runTexts = nil
	in = sessionTestInput("runDec", emit)
	in.Revive = &graph.Revival{Pending: &graph.PendingState{Kind: "decision", Round: 2}, Response: "同意继续"}
	res = r.RunNode(context.Background(), node, in)
	if res.Status != graph.NodeStatusCompleted || res.Output != "已按答复继续" {
		t.Fatalf("resume 结果 = %+v", res)
	}
	if len(f.runTexts) != 1 || f.runTexts[0] != "同意继续" {
		t.Fatalf("resume 发送文本 = %v", f.runTexts)
	}
}

func TestSessionNode_InjectAttributionTokensUnknownLeakAmbiguous(t *testing.T) {
	f := newFakeSessionExecutor()
	f.specs["misc-1"] = sessionapi.Spec{ID: "misc-1"}
	f.runFn = func(_ context.Context, _, _, _ string, obs sessionapi.RunObserver) (string, error) {
		if obs != nil {
			obs.OnInject("插话内容")
		}
		return "完成", nil
	}
	r, _ := NewSessionNodeRunner(f)
	emit, events := collectEvents()
	node := sessionTestNode(&graph.SessionBinding{ID: "misc-1"}, nil)
	res := r.RunNode(context.Background(), node, sessionTestInput("runMisc", emit))
	if res.Status != graph.NodeStatusCompleted {
		t.Fatalf("misc run = %+v", res)
	}
	if !res.TokensUnknown || res.Tokens != 0 {
		t.Fatalf("nil usage 应 TokensUnknown=true, got %+v", res)
	}
	if len(findSessionEvent(*events, "node.inject")) != 1 {
		t.Fatalf("OnInject 未产生 node.inject: %+v", *events)
	}
	if len(findSessionEvent(*events, "node.session.tokens_unknown")) != 1 {
		t.Fatalf("缺少 tokens_unknown 事件: %+v", *events)
	}

	// Inject 被拒绝 → node.inject_rejected。
	f.injectOK = false
	ok, err := r.Inject(context.Background(), node, sessionTestInput("runMisc", emit), "run-x", "插话")
	if ok || err != nil {
		t.Fatalf("Inject(fake false) = %v,%v", ok, err)
	}
	// 这里 fake 返回 (false,nil)，wrapper 会将 accepted=false 判为 rejected 事件。
	if len(findSessionEvent(*events, "node.inject_rejected")) != 1 {
		t.Fatalf("缺少 node.inject_rejected: %+v", *events)
	}

	// Release 失败 → reservation_leak 事件 + Err 提示。
	f.releaseErr = sessionapi.ErrReservationLeak
	emit2, events2 := collectEvents()
	res = r.RunNode(context.Background(), node, sessionTestInput("runLeak", emit2))
	if res.Status != graph.NodeStatusCompleted || !strings.Contains(res.Err, "reservation_leak") {
		t.Fatalf("release leak 结果 = %+v", res)
	}
	if len(findSessionEvent(*events2, "node.session.reservation_leak")) != 1 {
		t.Fatalf("缺少 reservation_leak 事件: %+v", *events2)
	}
	f.releaseErr = nil

	// ambiguous_send：首次 Run 超时，第二次同 run/node 被拦截，不产生第二次 send_intent。
	t.Cleanup(func() { ClearSessionAmbiguous("runAmbig") })
	f.runFn = func(_ context.Context, _, _, _ string, _ sessionapi.RunObserver) (string, error) {
		return "", errors.New("timeout waiting for session run")
	}
	f.runCalls = 0
	emit3, events3 := collectEvents()
	res = r.RunNode(context.Background(), node, sessionTestInput("runAmbig", emit3))
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "ambiguous_send") {
		t.Fatalf("ambiguous 应为 failed ambiguous_send, got %+v", res)
	}
	before := f.runCalls
	res = r.RunNode(context.Background(), node, sessionTestInput("runAmbig", emit3))
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "ambiguous_send") {
		t.Fatalf("第二次应被拦截, got %+v", res)
	}
	if f.runCalls != before {
		t.Fatalf("ambiguous 后仍重发: runCalls %d -> %d", before, f.runCalls)
	}
	if len(findSessionEvent(*events3, "node.session.send_intent")) != 1 {
		t.Fatalf("send_intent 数量 = %d, want 1", len(findSessionEvent(*events3, "node.session.send_intent")))
	}
	if len(findSessionEvent(*events3, "node.session.ambiguous_send")) != 1 {
		t.Fatalf("缺少 ambiguous_send 事件")
	}
}

func TestSessionNode_AmbiguousEmptyRunIDStaysRunnerLocal(t *testing.T) {
	f := newFakeSessionExecutor()
	f.specs["empty-run-ambiguity"] = sessionapi.Spec{ID: "empty-run-ambiguity"}
	f.runFn = func(_ context.Context, _, _, _ string, _ sessionapi.RunObserver) (string, error) {
		return "", errors.New("timeout waiting for session run")
	}
	r1, _ := NewSessionNodeRunner(f)
	node := sessionTestNode(&graph.SessionBinding{ID: "empty-run-ambiguity"}, nil)
	in := sessionTestInput("", nil)

	res := r1.RunNode(context.Background(), node, in)
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "ambiguous_send") {
		t.Fatalf("首次超时应为 ambiguous_send: %+v", res)
	}
	emptyKey := sessionAmbiguousKey("", node.ID)
	if v, ok := globalAmbiguousSessionSends.Load(emptyKey); ok {
		t.Fatalf("空 RunID 不应写进程级状态: key=%q value=%v", emptyKey, v)
	}

	// 同一 runner 内仍要防重发，证明空 RunID 并非放弃 ambiguous 防护。
	before := f.runCalls
	res = r1.RunNode(context.Background(), node, in)
	if !strings.Contains(res.Err, "ambiguous_send") || f.runCalls != before {
		t.Fatalf("同 runner 局部防护丢失: res=%+v runCalls %d -> %d", res, before, f.runCalls)
	}

	// 模拟旧版本遗留的退化 key：新 runner 既不得继承 r1 的局部状态，也不得读取
	// 这个进程级空 RunID 条目。
	globalAmbiguousSessionSends.Store(emptyKey, "legacy empty-run pollution")
	t.Cleanup(func() { globalAmbiguousSessionSends.Delete(emptyKey) })
	ClearSessionAmbiguous("") // 空 RunID 清理必须是 no-op，不能误删其他命名空间。
	if _, ok := globalAmbiguousSessionSends.Load(emptyKey); !ok {
		t.Fatal("空 RunID 的全局清理不应删除遗留 key")
	}
	f.runFn = func(_ context.Context, _, _, _ string, _ sessionapi.RunObserver) (string, error) {
		return "fresh run ok", nil
	}
	r2, _ := NewSessionNodeRunner(f)
	res = r2.RunNode(context.Background(), node, in)
	if res.Status != graph.NodeStatusCompleted || res.Output != "fresh run ok" {
		t.Fatalf("空 RunID 状态跨 runner 污染: %+v", res)
	}
}

func TestSessionNode_AmbiguousExplicitClearAllowsRetry(t *testing.T) {
	const graphRunID = "run-explicit-ambiguity-clear"
	f := newFakeSessionExecutor()
	f.specs["clear-ambiguity"] = sessionapi.Spec{ID: "clear-ambiguity"}
	f.runFn = func(_ context.Context, _, _, _ string, _ sessionapi.RunObserver) (string, error) {
		return "", errors.New("timeout waiting for session run")
	}
	r1, _ := NewSessionNodeRunner(f)
	t.Cleanup(func() { r1.ClearAmbiguous(graphRunID) })
	node := sessionTestNode(&graph.SessionBinding{ID: "clear-ambiguity"}, nil)
	in := sessionTestInput(graphRunID, nil)

	res := r1.RunNode(context.Background(), node, in)
	if !strings.Contains(res.Err, "ambiguous_send") {
		t.Fatalf("首次超时应为 ambiguous_send: %+v", res)
	}
	if reason := commitUnresolvedAmbiguous(in, node); !strings.Contains(reason, "session ambiguous_send") {
		t.Fatalf("commit 在清理前应被全局 ambiguous 阻断: %q", reason)
	}

	// 新 runner 没有 r1 的局部 map，仍必须被进程级条目阻断。
	r2, _ := NewSessionNodeRunner(f)
	before := f.runCalls
	res = r2.RunNode(context.Background(), node, in)
	if !strings.Contains(res.Err, "ambiguous_send") || f.runCalls != before {
		t.Fatalf("跨 runner 防护丢失: res=%+v runCalls %d -> %d", res, before, f.runCalls)
	}

	f.runFn = func(_ context.Context, _, _, _ string, _ sessionapi.RunObserver) (string, error) {
		return "resolved", nil
	}
	r1.ClearAmbiguous(graphRunID, node.ID)
	if _, ok := globalAmbiguousSessionSends.Load(sessionAmbiguousKey(graphRunID, node.ID)); ok {
		t.Fatal("显式清理后进程级条目仍存在")
	}
	if reason := commitUnresolvedAmbiguous(in, node); reason != "" {
		t.Fatalf("显式清理后 commit 仍被阻断: %q", reason)
	}
	res = r1.RunNode(context.Background(), node, in)
	if res.Status != graph.NodeStatusCompleted || res.Output != "resolved" {
		t.Fatalf("显式清理后原 runner 仍被局部状态阻断: %+v", res)
	}
	if f.runCalls != before+1 {
		t.Fatalf("清理后应恰好新执行一次: runCalls=%d want=%d", f.runCalls, before+1)
	}
}

func TestSessionNode_ClassifyRunErrorPrioritizesTerminalError(t *testing.T) {
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	deadlineCtx, deadlineCancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer deadlineCancel()

	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want string
	}{
		{name: "业务失败优先于 canceled ctx", ctx: cancelledCtx, err: errors.New("run failed: approval rejected"), want: "failed"},
		{name: "普通业务错误优先于 deadline ctx", ctx: deadlineCtx, err: errors.New("approval rejected by policy"), want: "failed"},
		{name: "显式终态优先于网络子串", ctx: deadlineCtx, err: errors.New("run failed: tool reported connection refused"), want: "failed"},
		{name: "validation 终态优先于 timeout 子串", ctx: deadlineCtx, err: errors.New("validation failed: timeout is invalid"), want: "failed"},
		{name: "直接 canceled 错误", ctx: deadlineCtx, err: context.Canceled, want: "cancelled"},
		{name: "webapp 显式终态取消", ctx: deadlineCtx, err: fmt.Errorf("%w: turn_id=t1", sessionapi.ErrRunCancelled), want: "cancelled"},
		{name: "直接 deadline 错误", ctx: cancelledCtx, err: context.DeadlineExceeded, want: "ambiguous"},
		{name: "传输错误仍是 ambiguous", ctx: cancelledCtx, err: errors.New("connection reset by peer"), want: "ambiguous"},
		{name: "普通终态错误", ctx: context.Background(), err: errors.New("hook denied completion"), want: "failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifySessionRunError(tt.ctx, tt.err); got != tt.want {
				t.Fatalf("classifySessionRunError(%v) = %q, want %q", tt.err, got, tt.want)
			}
		})
	}
}

func TestSessionNode_DeadlineContextDoesNotPoisonBusinessFailureRetry(t *testing.T) {
	const graphRunID = "run-business-failure-retry"
	f := newFakeSessionExecutor()
	f.specs["business-failure"] = sessionapi.Spec{ID: "business-failure"}
	f.runFn = func(_ context.Context, _, _, _ string, _ sessionapi.RunObserver) (string, error) {
		return "", errors.New("approval rejected by policy")
	}
	r, _ := NewSessionNodeRunner(f)
	node := sessionTestNode(&graph.SessionBinding{ID: "business-failure"}, nil)
	in := sessionTestInput(graphRunID, nil)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	res := r.RunNode(ctx, node, in)
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "session_run_failed") || strings.Contains(res.Err, "ambiguous_send") {
		t.Fatalf("明确业务失败不应被 deadline ctx 改写: %+v", res)
	}
	if _, ok := globalAmbiguousSessionSends.Load(sessionAmbiguousKey(graphRunID, node.ID)); ok {
		t.Fatal("明确业务失败不应留下进程级 ambiguous 条目")
	}

	f.runFn = func(_ context.Context, _, _, _ string, _ sessionapi.RunObserver) (string, error) {
		return "retry completed", nil
	}
	res = r.RunNode(context.Background(), node, in)
	if res.Status != graph.NodeStatusCompleted || res.Output != "retry completed" || f.runCalls != 2 {
		t.Fatalf("业务失败后的显式重试不应被阻断: res=%+v runCalls=%d", res, f.runCalls)
	}
}

func TestSessionNode_NilExecutorAndInvalidID(t *testing.T) {
	if _, err := NewSessionNodeRunner(nil); err == nil {
		t.Fatal("nil executor 构造器应报错")
	}
	var r *sessionNodeRunner
	res := r.RunNode(context.Background(), sessionTestNode(&graph.SessionBinding{ID: "x"}, nil), graph.NodeInput{})
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "session_executor_unavailable") {
		t.Fatalf("nil runner 应明确 failed: %+v", res)
	}

	f := newFakeSessionExecutor()
	r2, _ := NewSessionNodeRunner(f)
	node := sessionTestNode(&graph.SessionBinding{ID: "../bad id"}, nil)
	res = r2.RunNode(context.Background(), node, graph.NodeInput{})
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "invalid_session_id") {
		t.Fatalf("非法 id 应为 invalid_session_id: %+v", res)
	}
	if f.getCalls != 0 || f.reserveCalls != 0 {
		t.Fatalf("非法 id 不应调用 Get/Reserve")
	}
}

func TestSessionNode_StageRunnerNilExecutorClearFailure(t *testing.T) {
	prev := DefaultSessionExecutor()
	SetDefaultSessionExecutor(nil)
	t.Cleanup(func() { SetDefaultSessionExecutor(prev) })
	sr := &stageNodeRunner{objective: "x", deps: map[string][]string{}}
	node := graph.NodeSpec{ID: "verify", Kind: graph.NodeKindAgent,
		Agent: graph.AgentSpec{Role: "reviewer", Session: &graph.SessionBinding{ID: "x"}}}
	res := sr.RunNode(context.Background(), node, graph.NodeInput{})
	if res.Status != graph.NodeStatusFailed || !strings.Contains(res.Err, "session_executor_unavailable") {
		t.Fatalf("stageNodeRunner nil executor 应明确 failed: %+v", res)
	}
}

// runStateFakeExecutor 在 fakeSessionExecutor 上增加可选对账能力 RunStateReader。
type runStateFakeExecutor struct {
	*fakeSessionExecutor
	archive map[string]sessionapi.Run // runID → 归档
}

func (f *runStateFakeExecutor) LookupRun(sessionID, runID string) (sessionapi.Run, bool) {
	r, ok := f.archive[runID]
	if !ok || r.SessionID != sessionID {
		return sessionapi.Run{}, false
	}
	return r, true
}

func TestSessionNode_AmbiguousReconcileFromRunArchive(t *testing.T) {
	const sid = "recon-completed"
	const graphRunID = "run-recon-completed"
	f := &runStateFakeExecutor{
		fakeSessionExecutor: func() *fakeSessionExecutor {
			x := newFakeSessionExecutor()
			x.specs[sid] = sessionapi.Spec{ID: sid}
			return x
		}(),
		archive: map[string]sessionapi.Run{},
	}
	timeout := func(context.Context, string, string, string, sessionapi.RunObserver) (string, error) {
		return "", errors.New("timeout waiting for session run")
	}
	f.runFn = timeout
	node := sessionTestNode(&graph.SessionBinding{ID: sid}, nil)
	in := sessionTestInput(graphRunID, nil)
	r, _ := NewSessionNodeRunner(f)
	t.Cleanup(func() { r.ClearAmbiguous(graphRunID) })

	res := r.RunNode(context.Background(), node, in)
	if !strings.Contains(res.Err, "ambiguous_send") {
		t.Fatalf("首次超时应为 ambiguous_send: %+v", res)
	}
	runID := "run-" + sid // fakeSessionExecutor.Reserve 的固定分配
	f.archive[runID] = sessionapi.Run{ID: runID, SessionID: sid, Status: sessionapi.RunCompleted, Reply: "已完成的回复"}

	emit, events := collectEvents()
	in2 := sessionTestInput(graphRunID, emit)
	before := f.runCalls
	res = r.RunNode(context.Background(), node, in2)
	if res.Status != graph.NodeStatusCompleted || res.Output != "已完成的回复" {
		t.Fatalf("归档 completed 对账应直接返回结果且不重发: %+v", res)
	}
	if f.runCalls != before {
		t.Fatalf("对账完成后不应再次发送: runCalls %d -> %d", before, f.runCalls)
	}
	if len(findSessionEvent(*events, "node.session.ambiguous_reconciled")) != 1 {
		t.Fatalf("缺少 ambiguous_reconciled 事件: %+v", *events)
	}
	if _, ok := globalAmbiguousSessionSends.Load(sessionAmbiguousKey(graphRunID, node.ID)); ok {
		t.Fatal("对账完成后全局 ambiguous 条目应被清理")
	}
}

func TestSessionNode_AmbiguousReconcileFailedAllowsNewAttempt(t *testing.T) {
	const sid = "recon-failed"
	const graphRunID = "run-recon-failed"
	f := &runStateFakeExecutor{
		fakeSessionExecutor: func() *fakeSessionExecutor {
			x := newFakeSessionExecutor()
			x.specs[sid] = sessionapi.Spec{ID: sid}
			return x
		}(),
		archive: map[string]sessionapi.Run{},
	}
	f.runFn = func(context.Context, string, string, string, sessionapi.RunObserver) (string, error) {
		return "", errors.New("timeout waiting for session run")
	}
	node := sessionTestNode(&graph.SessionBinding{ID: sid}, nil)
	in := sessionTestInput(graphRunID, nil)
	r, _ := NewSessionNodeRunner(f)
	t.Cleanup(func() { r.ClearAmbiguous(graphRunID) })

	if res := r.RunNode(context.Background(), node, in); !strings.Contains(res.Err, "ambiguous_send") {
		t.Fatalf("首次超时应为 ambiguous_send: %+v", res)
	}
	runID := "run-" + sid
	f.archive[runID] = sessionapi.Run{ID: runID, SessionID: sid, Status: sessionapi.RunFailed, Error: "previous failed"}
	f.runFn = func(context.Context, string, string, string, sessionapi.RunObserver) (string, error) {
		return "新一次成功", nil
	}
	emit, events := collectEvents()
	res := r.RunNode(context.Background(), node, sessionTestInput(graphRunID, emit))
	if res.Status != graph.NodeStatusCompleted || res.Output != "新一次成功" {
		t.Fatalf("归档 failed 对账后应允许新的发送尝试: %+v", res)
	}
	if f.runCalls != 2 {
		t.Fatalf("应在对账后重发一次, runCalls=%d", f.runCalls)
	}
	if len(findSessionEvent(*events, "node.session.ambiguous_reconciled")) != 1 {
		t.Fatalf("缺少 ambiguous_reconciled 事件: %+v", *events)
	}
}

func TestSessionNode_AmbiguousReconcileRunningStaysBlocked(t *testing.T) {
	const sid = "recon-running"
	const graphRunID = "run-recon-running"
	f := &runStateFakeExecutor{
		fakeSessionExecutor: func() *fakeSessionExecutor {
			x := newFakeSessionExecutor()
			x.specs[sid] = sessionapi.Spec{ID: sid}
			return x
		}(),
		archive: map[string]sessionapi.Run{},
	}
	f.runFn = func(context.Context, string, string, string, sessionapi.RunObserver) (string, error) {
		return "", errors.New("timeout waiting for session run")
	}
	node := sessionTestNode(&graph.SessionBinding{ID: sid}, nil)
	in := sessionTestInput(graphRunID, nil)
	r, _ := NewSessionNodeRunner(f)
	t.Cleanup(func() { r.ClearAmbiguous(graphRunID) })

	if res := r.RunNode(context.Background(), node, in); !strings.Contains(res.Err, "ambiguous_send") {
		t.Fatalf("首次超时应为 ambiguous_send: %+v", res)
	}
	runID := "run-" + sid
	f.archive[runID] = sessionapi.Run{ID: runID, SessionID: sid, Status: sessionapi.RunRunning}
	before := f.runCalls
	res := r.RunNode(context.Background(), node, in)
	if !strings.Contains(res.Err, "ambiguous_send") || f.runCalls != before {
		t.Fatalf("归档仍 running 时必须保持禁止重发: res=%+v runCalls=%d", res, before)
	}
	if _, ok := globalAmbiguousSessionSends.Load(sessionAmbiguousKey(graphRunID, node.ID)); !ok {
		t.Fatal("未对账条目不应被清理")
	}
}

func TestSessionNode_AmbiguousRegistryOverflowFailsClosed(t *testing.T) {
	const prefix = "overflow-fill-"
	cleanup := func() {
		globalAmbiguousSessionSends.Range(func(k, _ any) bool {
			if ks, _ := k.(string); strings.HasPrefix(ks, prefix) {
				globalAmbiguousSessionSends.Delete(k)
			}
			return true
		})
		refreshAmbiguousOverflow()
	}
	t.Cleanup(cleanup)
	for i := 0; globalAmbiguousCount() < maxGlobalAmbiguousSessionSends; i++ {
		globalAmbiguousSessionSends.Store(fmt.Sprintf("%s%d\\x00node", prefix, i), "fill")
	}
	f := newFakeSessionExecutor()
	const sid = "overflow-session"
	f.specs[sid] = sessionapi.Spec{ID: sid}
	f.runFn = func(context.Context, string, string, string, sessionapi.RunObserver) (string, error) {
		return "", errors.New("timeout waiting for session run")
	}
	r, _ := NewSessionNodeRunner(f)
	t.Cleanup(func() { r.ClearAmbiguous("run-overflow") })
	res := r.RunNode(context.Background(), sessionTestNode(&graph.SessionBinding{ID: sid}, nil), sessionTestInput("run-overflow", nil))
	if !strings.Contains(res.Err, "ambiguous_send") {
		t.Fatalf("满表时应 fail-closed ambiguous_send: %+v", res)
	}
	if !ambiguousRegistryBlocked() {
		t.Fatal("达到上限后应设置 registry overflow")
	}
	// 满表状态下即使另一个全新 run 也必须 fail-closed。
	before := f.runCalls
	res2 := r.RunNode(context.Background(), sessionTestNode(&graph.SessionBinding{ID: sid}, nil), sessionTestInput("run-overflow-other", nil))
	if !strings.Contains(res2.Err, "registry_overflow") || f.runCalls != before {
		t.Fatalf("overflow 应阻断所有会话发送: res=%+v runCalls=%d", res2, before)
	}
	cleanup()
	if ambiguousRegistryBlocked() {
		t.Fatal("清理后 overflow 标记应解除")
	}
}

func TestSessionNode_WithExecutorSharesLockAndState(t *testing.T) {
	f := newFakeSessionExecutor()
	r, err := NewSessionNodeRunner(f)
	if err != nil {
		t.Fatal(err)
	}
	f2 := newFakeSessionExecutor()
	view := r.withExecutor(f2)
	if view.exec != f2 || r.exec != f {
		t.Fatal("withExecutor 应只替换 exec 字段")
	}
	if view.mu != r.mu {
		t.Fatal("withExecutor 派生视图必须与原 runner 共享同一把锁")
	}
	const graphRunID = "run-with-executor-shared-state"
	t.Cleanup(func() { r.ClearAmbiguous(graphRunID) })
	view.markAmbiguous(graphRunID, sessionAmbiguousKey(graphRunID, "verify"), "ambiguous", "sid", "rid", "verify", 1)
	r.mu.Lock()
	_, ok := r.ambiguous[sessionAmbiguousKey(graphRunID, "verify")]
	r.mu.Unlock()
	if !ok {
		t.Fatal("派生视图写入的 ambiguous 状态应落在原 runner 共享的 map 中")
	}
}

type turnKeyFakeExecutor struct {
	*fakeSessionExecutor
	mu   sync.Mutex
	keys []string
}

func (f *turnKeyFakeExecutor) RunWithTurnKey(ctx context.Context, runID, turnKey, id, text string, obs sessionapi.RunObserver) (string, error) {
	f.mu.Lock()
	f.keys = append(f.keys, turnKey)
	f.mu.Unlock()
	return f.fakeSessionExecutor.Run(ctx, runID, id, text, obs)
}

func TestSessionNode_PassesStableTurnKeyToTurnKeyedExecutor(t *testing.T) {
	const sid = "turnkey-stable"
	f := &turnKeyFakeExecutor{fakeSessionExecutor: newFakeSessionExecutor()}
	f.specs[sid] = sessionapi.Spec{ID: sid}
	r, err := NewSessionNodeRunner(f)
	if err != nil {
		t.Fatal(err)
	}
	node := sessionTestNode(&graph.SessionBinding{ID: sid}, nil)
	res := r.RunNode(context.Background(), node, sessionTestInput("graph-run-stable", nil))
	if res.Status != graph.NodeStatusCompleted {
		t.Fatalf("RunNode failed: %+v", res)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.keys) != 1 || f.keys[0] != "graph-run-stable:verify:1" {
		t.Fatalf("turnKey = %v, want [graph-run-stable:verify:1]", f.keys)
	}
}
