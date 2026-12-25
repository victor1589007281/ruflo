package botruntime

import (
	"context"
	"sync"
	"time"
)

const runLeaseDuration = 10 * time.Minute

// acquireL1 获取业务并发槽（L1 semaphore）。
func (r *Runtime) acquireL1(ctx context.Context, timeout time.Duration) bool {
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case r.l1Sem <- struct{}{}:
		r.activeRuns.Add(1)
		return true
	case <-wctx.Done():
		return false
	}
}

// releaseL1 释放业务并发槽（L1 semaphore）。只能与成功的 acquireL1 配对一次。
func (r *Runtime) releaseL1() {
	r.activeRuns.Add(-1)
	<-r.l1Sem
}

// touchRunLease 原子更新 runs.lease_until（TTL 10min），只走 botstore.TouchRunLease 单列 UPDATE，
// 绝不先 GetRun 再 UpsertRun 整行回写（避免覆盖并发写入的 ResultCard / Reply）。
func (r *Runtime) touchRunLease(userID, runID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = r.st.TouchRunLease(ctx, userID, runID, time.Now().UTC().Add(runLeaseDuration))
}

func (r *Runtime) leaseRenewIntervalOrDefault() time.Duration {
	if r.leaseRenewInterval > 0 {
		return r.leaseRenewInterval
	}
	return 2 * time.Minute
}

// startLeaseRenewal 启动周期 lease 续期 goroutine（默认每 2min 续一次，TTL 仍 10min），
// 返回幂等 stop 函数：调用后停止 ticker、终止 goroutine 并等待其退出（不泄漏、停止后不再写库）。
func (r *Runtime) startLeaseRenewal(userID, runID string) func() {
	done := make(chan struct{})
	stopped := make(chan struct{})
	var once sync.Once

	var bgDone <-chan struct{}
	if r.bgCtx != nil {
		bgDone = r.bgCtx.Done()
	}

	go func() {
		defer close(stopped)
		t := time.NewTicker(r.leaseRenewIntervalOrDefault())
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-bgDone:
				return
			case <-t.C:
				r.touchRunLease(userID, runID)
			}
		}
	}()

	return func() {
		once.Do(func() {
			close(done)
			<-stopped
		})
	}
}
