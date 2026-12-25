package botruntime

import (
	"context"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
)

// Start 启动后台任务（幂等）：snooze 到期唤醒（1s 一跳，测试友好）与孤儿 run 对账。
func (r *Runtime) Start(ctx context.Context) {
	r.startOnce.Do(func() {
		r.bgWg.Add(1)
		go func() {
			defer r.bgWg.Done()
			t := time.NewTicker(1 * time.Second)
			defer t.Stop()
			lastReconcile := time.Time{}
			lastTriageSweep := time.Time{}

			// 启动时先跑一次唤醒与对账。
			r.sweepSnoozedOnce(r.bgCtx)
			r.reconcileOrphansOnce(r.bgCtx)
			lastReconcile = time.Now()

			for {
				select {
				case <-r.bgCtx.Done():
					return
				case <-t.C:
					r.sweepSnoozedOnce(r.bgCtx)
					if time.Since(lastReconcile) >= 5*time.Second {
						r.reconcileOrphansOnce(r.bgCtx)
						lastReconcile = time.Now()
					}
					if time.Since(lastTriageSweep) >= 15*time.Second {
						r.sweepTriagingOnce(r.bgCtx, triageStaleMaxAge)
						lastTriageSweep = time.Now()
					}
				}
			}
		}()

		if ctx != nil && ctx.Done() != nil {
			r.bgWg.Add(1)
			go func() {
				defer r.bgWg.Done()
				select {
				case <-ctx.Done():
					r.Stop()
				case <-r.bgCtx.Done():
				}
			}()
		}
	})
}

// reconcileOrphansOnce 回收 state=running 但 lease_until < now 且会话不 busy 的孤儿 run：
// 标记 failed 并 bump fence_token（使迟到写回携带旧 token 被 fencing 拒绝）。
func (r *Runtime) reconcileOrphansOnce(ctx context.Context) int {
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now()

	// 顺带清理超过 1 小时的历史取消意图记录，避免 runCancelIntents 长期累积。
	r.runCancelIntents.Range(func(k, v any) bool {
		if intent, ok := v.(runCancelIntent); ok && now.Sub(intent.at) > time.Hour {
			r.runCancelIntents.CompareAndDelete(k, v)
		}
		return true
	})

	// 收集可能持有 running run 的用户。
	userSet := map[string]bool{}
	for _, uid := range r.knownUserIDs() {
		userSet[uid] = true
	}
	if active, err := r.st.ListActiveRuns(ctx, ""); err == nil {
		for _, run := range active {
			if run.UserID != "" {
				userSet[run.UserID] = true
				r.noteUser(run.UserID)
			}
		}
	}

	var users []string
	for u := range userSet {
		users = append(users, u)
	}

	reclaimed := 0
	for _, uid := range users {
		runs, err := r.st.ListRuns(ctx, uid, "", []string{botcontract.RunStateRunning}, 200)
		if err != nil {
			continue
		}
		for _, run := range runs {
			leaseExpired := false
			if run.LeaseUntil != "" {
				if until, perr := time.Parse(time.RFC3339Nano, run.LeaseUntil); perr == nil {
					leaseExpired = now.After(until)
				} else if until, perr := time.Parse(time.RFC3339, run.LeaseUntil); perr == nil {
					leaseExpired = now.After(until)
				}
			} else if started, perr := time.Parse(time.RFC3339Nano, run.StartedAt); perr == nil {
				// 无 lease_until 的历史 run 仅在超过 30 分钟才判孤儿。
				leaseExpired = now.Sub(started) > 30*time.Minute
			}
			if !leaseExpired {
				continue
			}
			// 会话仍忙（本地有活跃 turn 或 executor 仍有占位）则不是孤儿。
			if r.isSessionBusy(run.SessionID) {
				continue
			}
			// G19：RC 会话的孤儿候选（已过 lease_until 且本地不 busy）还需确认远端不忙；
			// 远端忙或探测不确定（超时/错误/未配置 token）时 fail-safe 跳过回收。本地非 RC 会话行为不变。
			if r.isRCSession(run.SessionID) {
				busy, ok := r.probeRemoteBusy(ctx, run.SessionID)
				if !ok || busy {
					continue
				}
			}
			cur, err := r.st.GetRun(ctx, uid, run.ID)
			if err != nil || cur == nil || cur.State != botcontract.RunStateRunning {
				continue
			}
			// CAS 标记 failed（UpdateRunState 自动写 FinishedAt），再 bump fence_token。
			// 所有外层 Store 读取都必须在 MutateTx 之外完成（SQLite 单连接事务内禁调 Store）。
			ok, err := r.st.UpdateRunState(ctx, uid, run.ID, botcontract.RunStateRunning, botcontract.RunStateFailed, cur.Reply, "孤儿 run 回收：lease 已过期且会话无活跃执行")
			if err == nil && ok {
				if fresh, gerr := r.st.GetRun(ctx, uid, run.ID); gerr == nil && fresh != nil {
					fresh.FenceToken++
					fresh.UpdatedAt = nowStr()
					_ = r.st.MutateTx(ctx, uid, func(tx *botstore.Tx) error {
						return tx.UpsertRun(fresh)
					})
				}
				reclaimed++
			}
		}
	}
	return reclaimed
}
