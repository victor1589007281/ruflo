package sessionworker

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/admission"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/workspace"
)

// deliveryFactory 为每个 worker 建独立 runtime, 首个 turn 阻塞直到 close(block), 后续 turn 直接返回。
type deliveryRuntime struct {
	mu       sync.Mutex
	runs     []string
	block    chan struct{}
	injected []string
	done     chan string
}

func (r *deliveryRuntime) RunStream(ctx context.Context, text string, emit func(sessionapi.Event)) (string, error) {
	r.mu.Lock()
	r.runs = append(r.runs, text)
	n := len(r.runs)
	block := r.block
	r.mu.Unlock()
	if n == 1 && block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	emit(sessionapi.Event{Kind: sessionapi.EventDelta, Text: "ok:" + text})
	r.done <- text
	return "ok:" + text, nil
}

func (r *deliveryRuntime) Inject(id, text string) bool {
	r.mu.Lock()
	r.injected = append(r.injected, id)
	r.mu.Unlock()
	return true
}
func (r *deliveryRuntime) RemoveInjected(id string) bool        { return false }
func (r *deliveryRuntime) ReclaimLeftovers() []InjectedLeftover { return nil }
func (r *deliveryRuntime) Running() bool                        { return true }
func (r *deliveryRuntime) WorktreePath() string                 { return "" }
func (r *deliveryRuntime) Summary() string                      { return "" }
func (r *deliveryRuntime) Close()                               {}

type deliveryFactory struct {
	mu  sync.Mutex
	rts map[string]*deliveryRuntime
}

func (f *deliveryFactory) NewRuntime(ctx context.Context, meta WorkerMeta) (Runtime, error) {
	rt := &deliveryRuntime{block: make(chan struct{}), done: make(chan string, 16)}
	f.mu.Lock()
	f.rts[meta.WorkerID] = rt
	f.mu.Unlock()
	return rt, nil
}

func TestRouterDeliveryQueueRunsOwnTurnOnSameWorker(t *testing.T) {
	admit := admission.NewController(admission.DefaultConfig())
	factory := &deliveryFactory{rts: map[string]*deliveryRuntime{}}
	cfg := DefaultConfig()
	cfg.Worktree = false
	r := NewRouter(cfg, admit, factory, nil, nil, nil)
	t.Cleanup(r.Stop)
	ctx := context.Background()

	s1, err := r.Submit(ctx, "s-queue", IncomingMessage{ID: "m1", Text: "慢任务 T1"})
	if err != nil || s1.Mode != ModeNewWorker || s1.WorkerID != "w1" {
		t.Fatalf("T1 submission = %+v, err=%v", s1, err)
	}
	// 等 w1 进入首轮 RunStream
	factory.mu.Lock()
	var rt *deliveryRuntime
	factory.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		factory.mu.Lock()
		rt = factory.rts["w1"]
		factory.mu.Unlock()
		if rt != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if rt == nil {
		t.Fatal("w1 runtime 未创建")
	}
	select {
	case <-rt.done: // 不会到这 (首轮阻塞)
	case <-time.After(30 * time.Millisecond):
	}

	// 默认行为 (空 Delivery): 运行中 worker 走 steer
	sSteer, err := r.Submit(ctx, "s-queue", IncomingMessage{ID: "m-steer", Text: "插话", WorkerID: "w1"})
	if err != nil || sSteer.Mode != ModeSteer || sSteer.WorkerID != "w1" {
		t.Fatalf("默认 steer 行为被改变: %+v err=%v", sSteer, err)
	}

	// queue 偏好: 粘住同一 w1, 但返回 next_turn 且不 steer 注入
	s2, err := r.Submit(ctx, "s-queue", IncomingMessage{ID: "m2", Text: "T1 的后续追问", WorkerID: "w1", Delivery: "queue"})
	if err != nil || s2.WorkerID != "w1" || s2.Mode != ModeNextTurn {
		t.Fatalf("queue 投递结果不符预期: %+v err=%v", s2, err)
	}
	rt.mu.Lock()
	injectedCount := len(rt.injected)
	rt.mu.Unlock()
	if injectedCount != 1 { // 只有上面 m-steer 那一条
		t.Fatalf("delivery=queue 不应 steer 注入, injected=%v", rt.injected)
	}

	// 放行 T1 后, m2 应在同一 worker 上独立开跑第二轮
	close(rt.block)
	var got []string
	timeout := time.After(3 * time.Second)
	for len(got) < 2 {
		select {
		case txt := <-rt.done:
			got = append(got, txt)
		case <-timeout:
			t.Fatalf("等待两轮完成超时, 已收到 %v", got)
		}
	}
	if got[0] != "慢任务 T1" || got[1] != "T1 的后续追问" {
		t.Fatalf("轮次顺序异常: %v", got)
	}
	// 相关追问完成时应有各自 turn_ended 事件 (messageId 各自独立)。
	// RunStream 的 done 信号先于 worker.finish() 写 EvTurnEnded，-race 下必须等事件真正落盘再断言。
	endDeadline := time.Now().Add(2 * time.Second)
	ended := map[string]bool{}
	for {
		events, _, _, _, _ := r.StreamSnapshot("s-queue", 0)
		ended = map[string]bool{}
		for _, ev := range events {
			if ev.Kind == EvTurnEnded {
				ended[ev.MessageID] = true
			}
		}
		if ended["m1"] && ended["m2"] {
			break
		}
		if time.Now().After(endDeadline) {
			t.Fatalf("缺少独立 turn_ended 事件: %+v", ended)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRouterNonGitCwdWorktreeFallbackStillSpawnsWorkers(t *testing.T) {
	admit := admission.NewController(admission.DefaultConfig())
	factory := &deliveryFactory{rts: map[string]*deliveryRuntime{}}
	cfg := DefaultConfig()
	cfg.Worktree = true
	cfg.MaxWorkersPerSession = 6
	nonGitDir := t.TempDir()
	r := NewRouter(cfg, admit, factory, workspace.NewManager(), nil,
		func(sessionID string) (string, bool) { return nonGitDir, true })
	t.Cleanup(r.Stop)
	ctx := context.Background()

	a, err := r.Submit(ctx, "s-nonGit", IncomingMessage{ID: "a", Text: "任务甲"})
	if err != nil {
		t.Fatalf("worker1 创建失败: %v", err)
	}
	b, err := r.Submit(ctx, "s-nonGit", IncomingMessage{ID: "b", Text: "完全无关的任务乙"})
	if err != nil || b.WorkerID == a.WorkerID || b.Mode != ModeNewWorker {
		t.Fatalf("非 git cwd 下第二个 worker 应并行创建 (worktree 回落共享目录): a=%+v b=%+v err=%v", a, b, err)
	}
}
