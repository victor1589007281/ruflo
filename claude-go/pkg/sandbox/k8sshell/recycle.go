package k8sshell

import (
	"context"
	"os"
	"path/filepath"
	"time"
)

const (
	// preRemoveStatusTimeout 是移除动态容器前等待其出现在 status.containerStatuses 的最长轮询时间（K8s 422 防线）。
	preRemoveStatusTimeout = 15 * time.Second
	// defaultSlotCleanTimeout 是移除 PUT 后等待旧容器终止（status 变 Terminated 或被清理）的最长轮询时间。
	defaultSlotCleanTimeout = 30 * time.Second
)

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

// archiveSlotLogs 在移除 worker 容器之前归档日志：
// 主路径归档本会话所有 Exec 流已收到的 stdout/stderr 缓冲（不依赖容器删除后还能拉 /log），
// 并尽力在容器仍存在时用 PodLog 抓 supervisor/容器日志尾部补充（失败如 404 忽略）。
// 返回归档是否持久成功；写盘失败返回 false（槽位绝不标 clean，转整壳 Retiring）。
func (d *Driver) archiveSlotLogs(ctx context.Context, inst *Instance) bool {
	shName := inst.shell.name
	cname := inst.containerName
	limit := d.cfg.LogMaxBytes
	if limit <= 0 {
		limit = 16 * 1024 * 1024
	}

	data := inst.sessionLogSnapshot()
	// 容器仍在 spec/status 或刚移除时先尝试抓日志尾部（必须在移除前抓，移除后 404 直接忽略）。
	logCtx, cancelLog := context.WithTimeout(ctx, 10*time.Second)
	podLog, lerr := d.api.PodLog(logCtx, d.namespace, shName, cname, nil)
	cancelLog()
	if lerr == nil && podLog != "" {
		extra := []byte("\n--- container PodLog ---\n" + podLog)
		data, _ = appendCapped(data, extra, limit)
	}
	if int64(len(data)) > limit {
		data = data[:limit]
	}

	if d.cfg.StateDir != "" {
		dir := filepath.Join(d.cfg.StateDir, "sandbox-logs", shName)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return false
		}
		path := filepath.Join(dir, cname+".log")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return false
		}
		return true
	}
	// 未配置 StateDir：仅归档到实例内存（不伪造落盘成功）。
	inst.logMu.Lock()
	inst.archivedMem = string(data)
	inst.logMu.Unlock()
	return true
}

// recycleSlot 在后台执行 Release 之后的槽位清尾，确认槽位可回收（或整壳退役回收）后发出 sandbox_slot_recyclable_ms。
// 语义：ms 从 Release 请求起点 t0 计到槽位确认可回收（outcome=ok）或整壳退役销毁完成回收（outcome=retired/timeout）。
func (d *Driver) recycleSlot(_ context.Context, inst *Instance, t0 time.Time, retireHint bool) {
	repTimeout := d.preRemoveStatusTimeout
	if repTimeout <= 0 {
		repTimeout = preRemoveStatusTimeout
	}
	overall := d.cfg.StartupTimeout + defaultSlotCleanTimeout + repTimeout + 30*time.Second
	ctx, cancel := context.WithTimeout(context.Background(), overall)
	defer cancel()

	sh := inst.shell
	cname := inst.containerName
	retireAndReport := func(outcome, detail string) {
		_ = d.retireShell(ctx, sh)
		ms := msDuration(time.Since(t0))
		d.slotRecyclableMetric(ms, outcome)
		inst.mu.Lock()
		inst.status.Phase = "Retiring"
		inst.status.SlotRecyclableMs = ms
		inst.status.Detail = truncateDetail(detail)
		inst.mu.Unlock()
		d.notifyRecycleCapacity()
	}

	// 1) 先归档日志（归档成功之前槽位绝不回池，也绝不删 worker 容器导致 PodLog 永久丢失）。
	if ok := d.archiveSlotLogs(ctx, inst); !ok {
		d.cleanupFailedMetric("volume_cleanup")
		retireAndReport("retired", "log archive failed; shell retired")
		return
	}

	// 2) 超时/OOM/输出超限/lease_fenced/PoolOnDemandOnly 等：槽位直接随整壳退役，绝不回 idle_clean。
	if retireHint {
		retireAndReport("retired", "slot marked non-reusable; shell retired and cleaned")
		return
	}

	// 3) 移除前确认目标容器已出现在 status.containerStatuses（K8s allowRemoved && hasStatus 规则，防 422）。
	repDeadline := time.Now().Add(repTimeout)
	statusReported := false
	for {
		pod, err := d.api.GetPod(ctx, d.namespace, sh.name)
		if err == nil && pod != nil {
			if pod.Metadata.DeletionTimestamp != nil || pod.Status.Phase == "Failed" || pod.Status.Phase == "Succeeded" {
				break
			}
			if findContainerStatus(pod, cname) != nil {
				statusReported = true
				break
			}
		} else if err != nil && isStatusCode(err, 404) {
			break
		}
		if time.Now().After(repDeadline) || ctx.Err() != nil {
			break
		}
		_ = sleepCtx(ctx, d.pollInterval)
	}
	if !statusReported {
		// 状态始终未上报：不强删（避免 422），直接退役整壳销毁。
		retireAndReport("retired", "container status never reported before removal; shell retired")
		return
	}

	// 4) 动态 PUT 移除 worker（不触碰 initContainers 与 keeper；409 由 k8sclient.UpdatePodDynamic 单层重试）。
	if err := d.dynamicRemoveWorker(ctx, sh.name, cname); err != nil {
		retireAndReport("retired", "dynamic remove failed; shell retired after log archive")
		return
	}

	// 5) 确认 spec.containers 已无该容器，且旧容器已确认终止（state.terminated 终态或 status 已消失）。
	// 不能等 status 从 containerStatuses 消失：kubelet 对从 spec 移除的死容器默认保留最多 maxRemovedContainers(10)
	// 个名字的运行时容器与 status（且 GC/deletor 按 (uid,name) 至少留 1 个），壳存活期内 status 通常永不消失，
	// 但进程在 Terminated 时已全部退出（独立 PID namespace 销毁、监听端口释放），且下轮 worker 恒用全新随机名。
	cleanTimeout := minDuration(defaultSlotCleanTimeout, maxDuration(d.cfg.StartupTimeout, time.Second))
	cleanDeadline := time.Now().Add(cleanTimeout)
	cleaned := false
	for {
		pod, err := d.api.GetPod(ctx, d.namespace, sh.name)
		if err != nil || pod == nil {
			if err != nil && isStatusCode(err, 404) {
				break // 壳 Pod 已不存在，无需回 idle
			}
			break
		}
		if pod.Metadata.DeletionTimestamp != nil || (pod.Status.Phase != "Running" && pod.Status.Phase != "Pending") {
			break
		}
		if removedContainerCleaned(pod, cname) {
			cleaned = true
			break
		}
		if time.Now().After(cleanDeadline) || ctx.Err() != nil {
			break
		}
		_ = sleepCtx(ctx, d.pollInterval)
	}

	if !cleaned {
		// 超时或壳异常：绝不带着残留旧 status 当 idle_clean 发出；退役整壳销毁，指标 outcome=timeout。
		d.cleanupFailedMetric("terminate_timeout")
		retireAndReport("timeout", "old container status cleanup timed out; shell retired instead of idle reuse")
		return
	}

	// 6) 清尾完成：超龄或已被并发标记退役则退役整壳，否则槽位回 idle_clean 可被同桶新租约领取。
	now := time.Now()
	tooOld := d.poolCfg.maxAge > 0 && now.Sub(sh.createdAt) > d.poolCfg.maxAge
	d.mu.Lock()
	if sh.deleted {
		d.mu.Unlock()
		ms := msDuration(time.Since(t0))
		inst.mu.Lock()
		inst.status.Phase = "Retiring"
		inst.status.SlotRecyclableMs = ms
		inst.status.Detail = "shell already retired; slot recycled"
		inst.mu.Unlock()
		d.slotRecyclableMetric(ms, "retired")
		return
	}
	if tooOld || sh.state == ShellRetiring {
		d.mu.Unlock()
		retireAndReport("retired", "clean slot recycled with shell retirement (age or policy)")
		return
	}
	sh.state = ShellIdleClean
	sh.idleSince = now
	sh.currentInstanceID = ""
	sh.client = nil
	var pts []metricPoint
	if b := d.buckets[sh.bucketKey]; b != nil {
		pts = d.poolGaugePointsLocked(b)
	}
	d.mu.Unlock()
	emitMetricPoints(pts)

	ms := msDuration(time.Since(t0))
	inst.mu.Lock()
	inst.status.Phase = "IdleClean"
	inst.status.SlotRecyclableMs = ms
	inst.status.Detail = "slot recycled, logs archived; shell idle_clean"
	inst.mu.Unlock()
	d.slotRecyclableMetric(ms, "ok")
	d.notifyRecycleCapacity()
}

// retireShell 同步执行整壳退役：状态置 retiring（保留在桶内直到 DeletePod 成功）→ DeletePod + DeleteNetworkPolicy。
// 并发幂等：同一壳同时只有一个删除在飞，其余调用等待该次删除完成；若删除失败则保留 retiring 计数并返回错误供 reaper/重试接管。
func (d *Driver) retireShell(ctx context.Context, sh *shell) error {
	if sh == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		d.mu.Lock()
		if sh.deleted {
			err := sh.lastRetireErr
			d.mu.Unlock()
			return err
		}
		if sh.retiring {
			waitCh := sh.retireWait
			d.mu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		sh.retiring = true
		sh.retireWait = make(chan struct{})
		waitCh := sh.retireWait
		sh.state = ShellRetiring
		var pts []metricPoint
		if b := d.buckets[sh.bucketKey]; b != nil {
			pts = d.poolGaugePointsLocked(b)
		}
		d.mu.Unlock()
		emitMetricPoints(pts)

		grace := int64(5)
		err := d.api.DeletePod(ctx, d.namespace, sh.name, &grace)
		deletedOK := isPodDeletedErr(err)

		npCtx, npCancel := context.WithTimeout(context.Background(), 10*time.Second)
		if sh.npName != "" {
			npErr := d.api.DeleteNetworkPolicy(npCtx, d.namespace, sh.npName)
			if npErr != nil && !isStatusCode(npErr, 404) {
				// NP 删除失败不阻断壳 Pod 删除结果，但记入诊断计数。
				d.cleanupFailedMetric("delete_failed")
			}
		}
		npCancel()

		d.mu.Lock()
		sh.retiring = false
		sh.lastRetireErr = err
		if deletedOK {
			sh.deleted = true
			sh.lastRetireErr = nil
			if b := d.buckets[sh.bucketKey]; b != nil {
				if cur := b.shells[sh.name]; cur == sh {
					delete(b.shells, sh.name)
				}
				if sh.client != nil {
					_ = sh.client.Close()
					sh.client = nil
				}
				pts = d.poolGaugePointsLocked(b)
			} else {
				pts = nil
			}
			delete(d.tokens, sh.name)
		} else {
			if b := d.buckets[sh.bucketKey]; b != nil {
				pts = d.poolGaugePointsLocked(b)
			}
		}
		close(waitCh)
		d.mu.Unlock()

		emitMetricPoints(pts)
		if !deletedOK {
			d.cleanupFailedMetric("delete_failed")
			return err
		}
		return nil
	}
}
