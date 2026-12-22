package admission

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func TestRequestGrantAndRelease(t *testing.T) {
	c := NewController(DefaultConfig())
	l, err := c.Request(context.Background(), Request{SessionID: "s1", WorkerID: "w1"})
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	if l == nil || l.ID == "" {
		t.Fatalf("lease 为空")
	}
	if got := c.Snapshot().Active; got != 1 {
		t.Fatalf("active=%d, 期望 1", got)
	}
	l.Release()
	if got := c.Snapshot().Active; got != 0 {
		t.Fatalf("释放后 active=%d, 期望 0", got)
	}
	// 幂等
	l.Release()
	if got := c.Snapshot().Active; got != 0 {
		t.Fatalf("二次释放后 active=%d, 期望 0", got)
	}
}

func TestQueueFIFOAndPump(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxActive = 1
	c := NewController(cfg)
	first, err := c.Request(context.Background(), Request{SessionID: "s", WorkerID: "w1"})
	if err != nil {
		t.Fatalf("第一个授予: %v", err)
	}
	var wg sync.WaitGroup
	got := make([]string, 2)
	for i, w := range []string{"w2", "w3"} {
		wg.Add(1)
		go func(i int, w string) {
			defer wg.Done()
			l, err := c.Request(context.Background(), Request{SessionID: "s", WorkerID: w})
			if err != nil {
				t.Errorf("排队者 %s: %v", w, err)
				return
			}
			got[i] = l.WorkerID
			l.Release()
		}(i, w)
	}
	// 等两个都进队列
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c.Snapshot().Queued == 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if q := c.Snapshot().Queued; q != 2 {
		t.Fatalf("queued=%d, 期望 2", q)
	}
	first.Release() // 释放 → w2 先授予 (FIFO)
	wg.Wait()
	if got[0] != "w2" || got[1] != "w3" {
		t.Fatalf("FIFO 顺序错: got=%v", got)
	}
}

func TestQueueFullReject(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxActive = 1
	cfg.MaxQueued = 1
	c := NewController(cfg)
	l, _ := c.Request(context.Background(), Request{SessionID: "s", WorkerID: "w1"})
	defer l.Release()
	// w2 排队会阻塞, 必须放 goroutine (Request 的语义就是"等到授予")
	w2Done := make(chan struct{})
	go func() {
		defer close(w2Done)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if _, err := c.Request(ctx, Request{SessionID: "s", WorkerID: "w2"}); err != nil {
			t.Errorf("w2 应能排队: %v", err)
		}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c.Snapshot().Queued == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := c.Request(context.Background(), Request{SessionID: "s", WorkerID: "w3"}); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("w3 应 ErrQueueFull, got %v", err)
	}
}

func TestQueueCancel(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxActive = 1
	c := NewController(cfg)
	l, _ := c.Request(context.Background(), Request{SessionID: "s", WorkerID: "w1"})
	defer l.Release()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := c.Request(ctx, Request{SessionID: "s", WorkerID: "w2"})
		errCh <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c.Snapshot().Queued == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("取消应返回 ctx.Err, got %v", err)
	}
	if q := c.Snapshot().Queued; q != 0 {
		t.Fatalf("取消后 queued=%d, 期望 0", q)
	}
}

func TestApplyShrinkNoRecallExpandPumps(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxActive = 1
	c := NewController(cfg)
	l1, _ := c.Request(context.Background(), Request{SessionID: "s", WorkerID: "w1"})
	defer l1.Release()
	// 缩到 0: 已授予不回溯
	if _, err := c.Apply(Config{Enabled: true, MaxActive: 0, MaxQueued: 10}, "test"); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if a := c.Snapshot().Active; a != 1 {
		t.Fatalf("缩容后 active=%d, 期望 1 (不回溯)", a)
	}
	// 扩容到 2: 等待者被 pump
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		l2, err := c.Request(context.Background(), Request{SessionID: "s", WorkerID: "w2"})
		if err != nil {
			t.Errorf("扩容后请求: %v", err)
			return
		}
		l2.Release()
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c.Snapshot().Queued == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := c.Apply(Config{Enabled: true, MaxActive: 2, MaxQueued: 10}, "test"); err != nil {
		t.Fatalf("Apply 扩容: %v", err)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("扩容后等待者未被唤醒")
	}
}

func TestInheritedNoSlot(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxActive = 1
	c := NewController(cfg)
	parent, _ := c.Request(context.Background(), Request{SessionID: "s", WorkerID: "w1"})
	defer parent.Release()
	// 继承请求直通不占槽
	child, err := c.Request(context.Background(), Request{SessionID: "s", WorkerID: "w1-child", Inherited: true})
	if err != nil {
		t.Fatalf("继承请求: %v", err)
	}
	defer child.Release()
	if child.Inherited != true {
		t.Fatalf("Inherited 标记丢失")
	}
	if a := c.Snapshot().Active; a != 1 {
		t.Fatalf("继承占槽了: active=%d, 期望 1", a)
	}
}

func TestDisabledPassthrough(t *testing.T) {
	c := NewController(Config{Enabled: false})
	for i := 0; i < 30; i++ {
		l, err := c.Request(context.Background(), Request{SessionID: "s", WorkerID: "w"})
		if err != nil {
			t.Fatalf("关闭时应直通: %v", err)
		}
		l.Release()
	}
	if a := c.Snapshot().Active; a != 0 {
		t.Fatalf("关闭时 active=%d, 期望 0 (不占槽)", a)
	}
}

func TestCancelByWorker(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxActive = 1
	c := NewController(cfg)
	l, _ := c.Request(context.Background(), Request{SessionID: "s1", WorkerID: "w1"})
	c.Cancel("s1", "w1")
	if a := c.Snapshot().Active; a != 0 {
		t.Fatalf("Cancel 后 active=%d, 期望 0", a)
	}
	l.Release() // 幂等, 不应双减或 panic
	if a := c.Snapshot().Active; a != 0 {
		t.Fatalf("Cancel+Release 后 active=%d, 期望 0", a)
	}
}

func TestWithLeaseContext(t *testing.T) {
	l := &Lease{ID: "x", WorkerID: "w"}
	ctx := WithLease(context.Background(), l)
	if got := LeaseFromContext(ctx); got != l {
		t.Fatalf("LeaseFromContext 取回失败: %v", got)
	}
	if got := LeaseFromContext(context.Background()); got != nil {
		t.Fatalf("空 ctx 应返回 nil, got %v", got)
	}
}
