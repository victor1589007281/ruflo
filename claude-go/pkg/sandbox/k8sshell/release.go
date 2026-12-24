package k8sshell

import (
	"context"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
)

// Release 幂等：同步完成本地 fence + supervisor epoch fence + Close 连接 + 下发槽位回收请求（release_ack），
// 真正的槽位清尾（日志归档、移除动态容器、确认 containerStatuses 清理）在后台完成后发 sandbox_slot_recyclable_ms。
func (i *Instance) Release(ctx context.Context) error {
	i.releaseOnce.Do(func() {
		i.releaseErr = i.doRelease(ctx)
	})
	return i.releaseErr
}

func (i *Instance) doRelease(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	t0 := time.Now()
	d := i.drv

	i.mu.Lock()
	if i.released {
		i.mu.Unlock()
		return nil
	}
	i.released = true
	client := i.client
	i.client = nil
	sh := i.shell
	cname := i.containerName
	leaseID := i.lease.ID
	leaseEpoch := i.lease.Epoch
	retireHint := i.retireShell || i.poolMode == sandbox.PoolOnDemandOnly
	i.status.Phase = "CleaningSlot"
	i.mu.Unlock()

	// 状态迁移 active → cleaning_slot 并 bump 壳 epoch（旧 epoch 一律失效）。
	d.mu.Lock()
	var pts []metricPoint
	fenceEpoch := leaseEpoch + 1
	if sh != nil {
		if !sh.deleted {
			if sh.currentInstanceID == i.id {
				if sh.state == ShellActive {
					sh.state = ShellCleaningSlot
				}
				sh.epoch++
			}
		}
		fenceEpoch = sh.epoch
		if b := d.buckets[sh.bucketKey]; b != nil {
			pts = d.poolGaugePointsLocked(b)
		}
	}
	d.mu.Unlock()
	emitMetricPoints(pts)

	// supervisor epoch fence（best effort，短超时，不受调用方 ctx 取消影响）再 Close。
	if client != nil {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		_ = client.SetLease(fctx, cname, leaseID, fenceEpoch)
		cancel()
		_ = client.Close()
		d.mu.Lock()
		if sh != nil && sh.client == client {
			sh.client = nil
		}
		d.mu.Unlock()
	}

	ackMs := msDuration(time.Since(t0))
	i.mu.Lock()
	i.status.ReleaseAckMs = ackMs
	i.mu.Unlock()

	d.spawnRecycle(func() {
		d.recycleSlot(context.WithoutCancel(ctx), i, t0, retireHint)
	})
	// 通知池维护：若 MinIdleShells 预热缺口或 MaxIdle 清理需要，尽快调谐。
	notifyNonBlocking(d.notifyCh)
	return nil
}
