package remotecontrol

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/feishu"
)

// wp5FakeRunner 是可控的假 Runner：绝不访问真实 LLM / 外部网络 / claude 二进制。
type wp5FakeRunner struct {
	mu      sync.Mutex
	ctrl    *TurnController
	runCh   chan OutboxItem
	blockCh chan struct{}
	reply   string

	injectOK       bool
	runCalls       int
	disposeKills   []bool
	interruptModes []string
	permModes      []string
}

func wp5NewFakeRunner() *wp5FakeRunner {
	return &wp5FakeRunner{
		runCh:    make(chan OutboxItem, 64),
		reply:    "wp5-fake-reply",
		injectOK: true,
	}
}

func (r *wp5FakeRunner) Start(ctx context.Context) error { return nil }

func (r *wp5FakeRunner) RunTurn(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
	if hook := feishu.RCReserveHookFromContext(ctx); hook != nil {
		hook("wp5-run-" + item.ItemID)
	}
	r.mu.Lock()
	r.runCalls++
	block := r.blockCh
	reply := r.reply
	ctrl := r.ctrl
	r.mu.Unlock()

	if r.runCh != nil {
		select {
		case r.runCh <- item:
		default:
		}
	}
	if ctrl != nil {
		ctrl.emitRunnerFrame("text_delta", map[string]any{"text": reply})
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return TurnRunResult{Status: "cancelled", NumTurns: 1, ErrText: ctx.Err().Error()}, ctx.Err()
		}
	}
	return TurnRunResult{Reply: reply, NumTurns: 1, Status: "completed"}, nil
}

func (r *wp5FakeRunner) Interrupt(ctx context.Context, mode string) error {
	r.mu.Lock()
	r.interruptModes = append(r.interruptModes, mode)
	r.mu.Unlock()
	return nil
}

func (r *wp5FakeRunner) Inject(messageID, text string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.injectOK
}

func (r *wp5FakeRunner) SetPermissionMode(mode string) error {
	r.mu.Lock()
	r.permModes = append(r.permModes, mode)
	r.mu.Unlock()
	return nil
}

func (r *wp5FakeRunner) Dispose(ctx context.Context, kill bool) error {
	r.mu.Lock()
	r.disposeKills = append(r.disposeKills, kill)
	r.mu.Unlock()
	return nil
}

func (r *wp5FakeRunner) Health() RunnerInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	return RunnerInfo{Kind: "native", Mode: "inprocess", Alive: true}
}

func (r *wp5FakeRunner) snapshot() (runs int, kills []bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runCalls, append([]bool(nil), r.disposeKills...)
}

// wp5NewCustomManager 创建真实 Manager（真实 StateStore/SessionBus/Broker/TurnController），
// 通过 testOnTurnEngine 注入 fakeRunner（默认新建 wp5NewFakeRunner），绝不污染全局工厂表。
func wp5NewCustomManager(t *testing.T, dir string, secret string, mutateDeps func(*ManagerDeps), fake *wp5FakeRunner, extra func(m *Manager)) *Manager {
	t.Helper()
	if dir == "" {
		dir = t.TempDir()
	}
	deps := ManagerDeps{
		StateDir:   dir,
		Secret:     secret,
		Apps:       wp5Apps(),
		InstanceID: "wp5-test-instance",
		Config:     wp5RemoteControlSection(),
	}
	if mutateDeps != nil {
		mutateDeps(&deps)
	}
	m, err := NewManager(deps)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		m.Shutdown(ctx)
	})
	if fake != nil {
		m.testOnTurnEngine = func(sid string, te TurnEngine) {
			if tc, ok := te.(*TurnController); ok {
				fake.ctrl = tc
				tc.SetRunnerForTest(fake)
			}
		}
	} else {
		m.testOnTurnEngine = func(sid string, te TurnEngine) {
			if tc, ok := te.(*TurnController); ok {
				r := wp5NewFakeRunner()
				r.ctrl = tc
				tc.SetRunnerForTest(r)
			}
		}
	}
	if extra != nil {
		extra(m)
	}
	return m
}

func wp5RemoteControlSection() feishu.RemoteControlSection {
	return feishu.RemoteControlSection{PermTimeoutMs: 30000}
}

func wp5WaitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("timeout waiting for: %s", desc)
	}
}

// wp5StubTE 是一个轻量纯内存 TurnEngine（记录 SetAttachMeta/Ensure/Dispose 顺序），
// 实现 SetAttachMeta 以便测试档① attach 注入流程。
type wp5StubTE struct {
	mu    sync.Mutex
	store Store
	bus   Bus
	sid   string

	attachMeta      *RunnerMeta
	resumeTurn      *OutboxItem
	order           []string
	disposeKills    []bool
	cfg             SessionConfig
	interruptReason string
}

func wp5NewStubTE(sid string, deps TurnDeps) *wp5StubTE {
	return &wp5StubTE{sid: sid, store: deps.Store, bus: deps.Bus}
}

func (s *wp5StubTE) SetAttachMeta(meta *RunnerMeta, resumeTurn *OutboxItem) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order = append(s.order, "SetAttachMeta")
	if meta != nil {
		cp := *meta
		s.attachMeta = &cp
	}
	if resumeTurn != nil {
		cp := *resumeTurn
		s.resumeTurn = &cp
	}
}

func (s *wp5StubTE) Ensure(ctx context.Context, cfg SessionConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.order = append(s.order, "Ensure")
	s.cfg = cfg
	return nil
}

func (s *wp5StubTE) PostMessage(ctx context.Context, text, turnKey string, attachments []Attachment, preApprove []AllowRule) (*PostMessageResult, error) {
	return &PostMessageResult{ItemID: "stub-it", TurnID: "stub-turn", Queued: false}, nil
}

func (s *wp5StubTE) Inject(ctx context.Context, text, messageID string) (bool, string, error) {
	return false, messageID, nil
}

func (s *wp5StubTE) Interrupt(ctx context.Context, mode, text, turnKey string) error { return nil }

func (s *wp5StubTE) UpdateConfig(ctx context.Context, patch ConfigPatch) (*ConfigResult, error) {
	return &ConfigResult{Applied: true}, nil
}

func (s *wp5StubTE) DismissInterrupt(ctx context.Context) error { return nil }

func (s *wp5StubTE) Resume(ctx context.Context, instruction string) (*PostMessageResult, error) {
	return &PostMessageResult{ItemID: "stub-resume", TurnID: "stub-turn"}, nil
}

func (s *wp5StubTE) Handoff(ctx context.Context, to string, drainOutbox bool) ([]OutboxItem, bool, error) {
	_, err := s.store.Update(func(st *PersistedState) { st.OwnerTrack = to })
	return []OutboxItem{}, true, err
}

func (s *wp5StubTE) Snapshot() *PersistedState {
	st, err := s.store.Load()
	if err != nil || st == nil {
		return DefaultPersistedState(s.sid)
	}
	return st
}

func (s *wp5StubTE) Subscribe(after *uint64, bufSize int) (<-chan Frame, func()) {
	return s.bus.Subscribe(after, bufSize)
}

func (s *wp5StubTE) BindOwner(ownerApp, ownerKey string) (*PersistedState, error) {
	if ownerKey == "" {
		return s.Snapshot(), nil
	}
	st, err := s.store.Update(func(s *PersistedState) {
		if s.OwnerKey == "" {
			s.OwnerKey = ownerKey
			s.OwnerApp = ownerApp
		}
	})
	return st, err
}

func (s *wp5StubTE) Dispose(ctx context.Context, killRunner bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.disposeKills = append(s.disposeKills, killRunner)
	s.order = append(s.order, "Dispose")
}
