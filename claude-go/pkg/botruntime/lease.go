package botruntime

import (
	"context"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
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

// touchRunLease 设置 runs.lease_until（在 turn 刚进入 running 且尚未有并发桥接写入时调用一次）。
// 先在外层读取最新行，避免用旧快照覆盖 ResultCard / Reply / 并发状态变更。
func (r *Runtime) touchRunLease(userID, runID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cur, err := r.st.GetRun(ctx, userID, runID)
	if err != nil || cur == nil || cur.State != botcontract.RunStateRunning {
		return
	}
	cur.LeaseUntil = time.Now().UTC().Add(runLeaseDuration).Format(time.RFC3339Nano)
	cur.UpdatedAt = nowStr()
	_ = r.st.MutateTx(ctx, userID, func(tx *botstore.Tx) error {
		return tx.UpsertRun(cur)
	})
}
