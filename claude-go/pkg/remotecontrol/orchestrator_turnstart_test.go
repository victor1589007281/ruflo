package remotecontrol

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/feishu"
)

// orchTSRunner 模拟 WP6 非 SessionManager 型 Runner（claude-cli / detached proxy）：
// 在真正向子进程投递用户输入前调用 ctx 里的 RCReserveHook 报告回合开始。
type orchTSRunner struct {
	mu    sync.Mutex
	emit  func(string, map[string]any)
	calls int
}

func (r *orchTSRunner) Start(ctx context.Context) error { return nil }
func (r *orchTSRunner) RunTurn(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
	if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
		fn("rc-run-" + item.ItemID)
	}
	r.mu.Lock()
	r.calls++
	r.mu.Unlock()
	if r.emit != nil {
		r.emit("text_delta", map[string]any{"turnId": item.TurnID, "text": "hello"})
	}
	return TurnRunResult{Reply: "hello world", NumTurns: 1, Status: "completed"}, nil
}
func (r *orchTSRunner) Interrupt(ctx context.Context, mode string) error { return nil }
func (r *orchTSRunner) Inject(messageID, text string) bool               { return false }
func (r *orchTSRunner) SetPermissionMode(mode string) error              { return nil }
func (r *orchTSRunner) Dispose(ctx context.Context, kill bool) error     { return nil }
func (r *orchTSRunner) Health() RunnerInfo {
	return RunnerInfo{Kind: "claude-cli", Mode: "inprocess", Alive: true}
}

func TestOrchestratorWP6StyleRunnerEmitsTurnStartBeforeDelta(t *testing.T) {
	sid := "sess_orch_ts_claude"
	store := wp3NewFakeStore(sid)
	bus := newWP3FakeBus()
	eng, err := NewTurnController(sid, TurnDeps{
		SessionID: sid, Store: store, Bus: bus, Broker: newWP3StubBroker(),
		Logf: func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("NewTurnController: %v", err)
	}
	controller := eng.(*TurnController)
	stub := &orchTSRunner{emit: func(msgType string, fields map[string]any) { controller.emitRunnerFrame(msgType, fields) }}
	controller.SetRunnerForTest(stub)
	t.Cleanup(func() { controller.Dispose(context.Background(), true); bus.Close() })

	if err := controller.Ensure(context.Background(), SessionConfig{Executor: ExecutorClaudeCLI, RunnerMode: RunnerModeInProcess, Model: "kimi:k3.2-flash", PermMode: "default"}); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if _, err := controller.PostMessage(context.Background(), "hi", "", nil, nil); err != nil {
		t.Fatalf("PostMessage: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		st := controller.Snapshot()
		if !st.Busy && st.Phase == PhaseIdle && len(st.Outbox) == 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	bus.mu.Lock()
	var types []string
	var turnStartModel string
	for _, f := range bus.frames {
		msg := f.Msg
		typ, _ := msg["type"].(string)
		types = append(types, typ)
		if typ == MsgTurnStart {
			turnStartModel, _ = msg["model"].(string)
		}
	}
	bus.mu.Unlock()

	tsCount, deltaIdx, tsIdx := 0, -1, -1
	for i, ty := range types {
		switch ty {
		case MsgTurnStart:
			tsCount++
			tsIdx = i
		case "text_delta":
			if deltaIdx == -1 {
				deltaIdx = i
			}
		}
	}
	if tsCount != 1 {
		t.Fatalf("expected exactly 1 turn_start, got %d in %v", tsCount, types)
	}
	if deltaIdx < 0 || tsIdx < 0 || tsIdx > deltaIdx {
		t.Fatalf("turn_start must precede text_delta: %v", types)
	}
	if turnStartModel != "kimi:k3.2-flash" {
		t.Fatalf("turn_start model = %q, want kimi:k3.2-flash", turnStartModel)
	}
}
