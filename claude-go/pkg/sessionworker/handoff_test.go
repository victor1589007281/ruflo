package sessionworker

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/admission"
)

func waitWorkerIdle(t *testing.T, r *Router, sessionID, workerID string) {
	t.Helper()
	waitFor(t, "worker idle", 3*time.Second, func() bool {
		s, ok := r.getSession(sessionID)
		if !ok {
			return false
		}
		w, ok := s.workers[workerID]
		if !ok {
			return false
		}
		return w.State() == StateIdle && w.handoffActive() == false
	})
}

func TestHandoffSessionIdleStopsWorkersAndRemovesSession(t *testing.T) {
	r, ff := newTestRouter(t, admission.DefaultConfig(), 8, false)
	ctx := context.Background()

	res, err := r.Submit(ctx, "s-handoff", IncomingMessage{Text: "first"})
	if err != nil {
		t.Fatal(err)
	}
	rt := waitRuntime(r, "s-handoff", res.WorkerID)
	<-rt.runCh
	waitWorkerIdle(t, r, "s-handoff", res.WorkerID)
	stateBefore, _ := r.getSession("s-handoff")

	var preparedIDs []string
	prepareCalls := 0
	ids, err := r.HandoffSession("s-handoff", func(workerIDs []string) error {
		prepareCalls++
		preparedIDs = append([]string(nil), workerIDs...)
		return nil
	})
	if err != nil {
		t.Fatalf("HandoffSession: %v", err)
	}
	if prepareCalls != 1 {
		t.Fatalf("prepare 调用次数=%d, want 1", prepareCalls)
	}
	if len(ids) != 1 || ids[0] != res.WorkerID {
		t.Fatalf("返回 workerIDs=%v, want [%s]", ids, res.WorkerID)
	}
	if len(preparedIDs) != 1 || preparedIDs[0] != res.WorkerID {
		t.Fatalf("prepare 收到 workerIDs=%v, want [%s]", preparedIDs, res.WorkerID)
	}
	if w := stateBefore.workers[res.WorkerID]; w == nil || !w.Stopped() {
		t.Fatal("handoff 后 worker 未停止")
	}
	if !stateBefore.closed {
		t.Fatal("handoff 后会话状态未关闭")
	}
	if _, ok := r.getSession("s-handoff"); ok {
		t.Fatal("handoff 后会话仍在 router 内存中")
	}

	// 交接后同一 sessionID 可以重新提交，得到全新会话状态。
	res2, err := r.Submit(ctx, "s-handoff", IncomingMessage{Text: "after handoff"})
	if err != nil {
		t.Fatalf("handoff 后重新提交失败: %v", err)
	}
	rt2 := waitRuntime(r, "s-handoff", res2.WorkerID)
	if rt2 == rt {
		t.Fatal("handoff 后重新提交应创建新 runtime")
	}
	<-rt2.runCh
	waitWorkerIdle(t, r, "s-handoff", res2.WorkerID)

	// 多次维护：新 worker 列表也可交接。
	ids2, err := r.HandoffSession("s-handoff", nil)
	if err != nil || len(ids2) != 1 {
		t.Fatalf("第二次 handoff 异常: ids=%v err=%v", ids2, err)
	}
	if ff.get(ids2[0]) == nil {
		t.Fatalf("fakeFactory 未记录 worker %s", ids2[0])
	}
}

func TestHandoffSessionUnknownReturnsNil(t *testing.T) {
	r, _ := newTestRouter(t, admission.DefaultConfig(), 8, false)
	called := false
	ids, err := r.HandoffSession("missing-session", func([]string) error {
		called = true
		return errors.New("should not run")
	})
	if err != nil || ids != nil {
		t.Fatalf("未知会话应返回 nil,nil: ids=%v err=%v", ids, err)
	}
	if called {
		t.Fatal("未知会话不应调用 prepare")
	}
}

func TestHandoffSessionBusyActiveTurnRejects(t *testing.T) {
	r, _ := newTestRouter(t, admission.DefaultConfig(), 8, true) // blockAll
	ctx := context.Background()
	res, err := r.Submit(ctx, "s-busy", IncomingMessage{Text: "long task"})
	if err != nil {
		t.Fatal(err)
	}
	rt := waitRuntime(r, "s-busy", res.WorkerID)
	<-rt.runCh
	waitFor(t, "worker running", 2*time.Second, func() bool {
		infos := r.ListWorkers("s-busy")
		return len(infos) == 1 && infos[0].State == StateRunning
	})

	prepareCalled := false
	ids, err := r.HandoffSession("s-busy", func([]string) error {
		prepareCalled = true
		return nil
	})
	if !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("活跃 turn 交接应返回 ErrSessionBusy, got ids=%v err=%v", ids, err)
	}
	if prepareCalled {
		t.Fatal("忙碌时不应调用 prepare")
	}
	if ids != nil {
		t.Fatalf("忙碌时应返回 nil workerIDs: %v", ids)
	}
	s, ok := r.getSession("s-busy")
	if !ok || s.closed {
		t.Fatal("忙碌拒绝后会话不应被关闭或移除")
	}
	if infos := r.ListWorkers("s-busy"); len(infos) != 1 || infos[0].State != StateRunning {
		t.Fatalf("忙碌拒绝后 worker 状态不应变化: %+v", infos)
	}

	// 放行 turn，清理 goroutine。
	rt.mu.Lock()
	block := rt.blockCh
	if block != nil {
		close(block)
		rt.blockCh = nil
	}
	rt.mu.Unlock()
	waitWorkerIdle(t, r, "s-busy", res.WorkerID)
}

func TestHandoffSessionBusyQueuedInboxRejects(t *testing.T) {
	r, _ := newTestRouter(t, admission.DefaultConfig(), 8, true)
	ctx := context.Background()
	res, err := r.Submit(ctx, "s-queue", IncomingMessage{Text: "long task"})
	if err != nil {
		t.Fatal(err)
	}
	rt := waitRuntime(r, "s-queue", res.WorkerID)
	<-rt.runCh
	waitFor(t, "worker running", 2*time.Second, func() bool {
		infos := r.ListWorkers("s-queue")
		return len(infos) == 1 && infos[0].State == StateRunning
	})
	// 同为在跑 worker 投递并强制排队 (inbox)，而不走 steer。
	queued, err := r.Submit(ctx, "s-queue", IncomingMessage{
		Text: "queued next", WorkerID: res.WorkerID, Delivery: "queue",
	})
	if err != nil {
		t.Fatal(err)
	}
	if queued.Mode != ModeNextTurn {
		t.Fatalf("queue delivery mode=%s, want next_turn", queued.Mode)
	}

	ids, err := r.HandoffSession("s-queue", nil)
	if !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("存在排队 inbox 时交接应 ErrSessionBusy, got ids=%v err=%v", ids, err)
	}
	if _, ok := r.getSession("s-queue"); !ok {
		t.Fatal("拒绝后会话不应被移除")
	}
	if e, ok := entryOf(r, "s-queue", queued.MessageID); !ok || (e.State != MsgInbox && e.State != MsgSteered) {
		t.Fatalf("排队消息状态异常: ok=%v entry=%+v", ok, e)
	}

	rt.mu.Lock()
	block := rt.blockCh
	if block != nil {
		close(block)
		rt.blockCh = nil
	}
	rt.mu.Unlock()
	waitFor(t, "queued turn 完成", 4*time.Second, func() bool {
		e, ok := entryOf(r, "s-queue", queued.MessageID)
		return ok && e.State == MsgDone
	})
}

func TestHandoffSessionPrepareErrorAbortsWithoutMutation(t *testing.T) {
	r, _ := newTestRouter(t, admission.DefaultConfig(), 8, false)
	ctx := context.Background()
	res, err := r.Submit(ctx, "s-prep", IncomingMessage{Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	rt := waitRuntime(r, "s-prep", res.WorkerID)
	<-rt.runCh
	waitWorkerIdle(t, r, "s-prep", res.WorkerID)

	boom := errors.New("transcript merge failed")
	ids, err := r.HandoffSession("s-prep", func(workerIDs []string) error {
		if len(workerIDs) != 1 || workerIDs[0] != res.WorkerID {
			t.Fatalf("prepare workerIDs=%v", workerIDs)
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("prepare 错误应原样返回, got ids=%v err=%v", ids, err)
	}
	if ids != nil {
		t.Fatalf("prepare 失败应返回 nil ids: %v", ids)
	}
	s, ok := r.getSession("s-prep")
	if !ok || s.closed {
		t.Fatal("prepare 失败不应移除/关闭会话")
	}
	if _, ok := entryOf(r, "s-prep", res.MessageID); !ok {
		t.Fatal("prepare 失败不应删除消息账本")
	}
	if w := s.workers[res.WorkerID]; w == nil || w.Stopped() {
		t.Fatal("prepare 失败不应停止 worker")
	}
	// 失败后可成功重试
	ids2, err := r.HandoffSession("s-prep", nil)
	if err != nil {
		t.Fatalf("重试 handoff 失败: %v", err)
	}
	if len(ids2) != 1 || !strings.HasPrefix(ids2[0], "w") {
		t.Fatalf("重试返回异常: %v", ids2)
	}
}
