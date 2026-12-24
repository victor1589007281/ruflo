package k8sshell

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
)

const poolLoopTickInterval = 2 * time.Second

// runPoolLoop 后台水位维护循环：2s tick + Acquire/Release 触发信号唤醒；Close 取消 bgCtx 即退出。
func (d *Driver) runPoolLoop() {
	defer d.wg.Done()
	t := time.NewTicker(poolLoopTickInterval)
	defer t.Stop()
	for {
		select {
		case <-d.bgCtx.Done():
			return
		case <-t.C:
			d.reconcileBackground()
		case <-d.notifyCh:
			// 轻量去抖：信号到达先直接跑一轮（ReconcileOnce 内部串行锁防重入）。
			d.reconcileBackground()
		}
	}
}

func (d *Driver) reconcileBackground() {
	defer func() {
		// 后台循环绝不 panic 退出；异常忽略留待下一 tick。
		_ = recover()
	}()
	ctx, cancel := context.WithTimeout(d.bgCtx, d.cfg.StartupTimeout+60*time.Second)
	defer cancel()
	_ = d.ReconcileOnce(ctx)
}

// ReconcileOnce 同步执行一轮壳池调和：
//  1. 退役超龄（MaxShellAgeSeconds）或超空闲（MaxIdleSeconds）的 idle_clean 壳，并重试删除仍处于 retiring 的残留壳；
//  2. MinIdleShells > 0 时按桶补充预热壳（并发上限 ReplenishConcurrency、桶总量上限 MaxShells），
//     并同步等待本轮新建预热壳达到 Ready（Running + PodInitialized=True）进入 idle_clean 后才返回。
//
// 测试可直接调用 ReconcileOnce(ctx) 确定性预热，无需 sleep。
func (d *Driver) ReconcileOnce(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	d.reconcileMu.Lock()
	defer d.reconcileMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.mu.Unlock()

	// 1) 退役到期 idle 壳 / 重试 retiring 壳删除。
	type retireItem struct {
		sh   *shell
		retr bool // 已在 retiring 只需重试删除
	}
	var retires []retireItem
	now := time.Now()
	d.mu.Lock()
	for _, b := range d.buckets {
		for _, sh := range b.shells {
			if sh.deleted {
				continue
			}
			if sh.state == ShellRetiring {
				retires = append(retires, retireItem{sh: sh, retr: true})
				continue
			}
			if sh.state != ShellIdleClean {
				continue
			}
			ageExpired := d.poolCfg.maxAge > 0 && now.Sub(sh.createdAt) > d.poolCfg.maxAge
			idleExpired := d.poolCfg.maxIdle > 0 && !sh.idleSince.IsZero() && now.Sub(sh.idleSince) > d.poolCfg.maxIdle
			if ageExpired || idleExpired {
				retires = append(retires, retireItem{sh: sh})
			}
		}
	}
	d.mu.Unlock()

	for _, item := range retires {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// retireShell 内部并发去重；已处于 retiring 的壳只有在无在飞删除时才需重新触发。
		if item.retr {
			d.mu.Lock()
			inFlight := item.sh.retiring || item.sh.deleted
			d.mu.Unlock()
			if inFlight {
				continue
			}
		}
		_ = d.retireShell(ctx, item.sh)
	}

	if d.poolCfg.minIdle <= 0 {
		return nil
	}

	// 2) 预热补充：确保默认桶存在，并对每个 (trustDomain, image, networkDisabled) 组合选唯一代表桶补水位
	// （claimIdleShell 按 (trustDomain,image,networkDisabled) 全池匹配，因此即使壳建在默认桶也能被显式桶 Acquire 命中）。
	_, _ = d.getOrCreateBucket(sandbox.BucketKeyFor(sandbox.AcquireSpec{
		TrustDomain:     sandbox.TrustDomainInternal,
		Image:           d.cfg.Image,
		RuntimeClass:    d.cfg.RuntimeClass,
		NetworkDisabled: d.cfg.NetworkDisabled,
	}, d.cfg.NetworkDisabled), sandbox.AcquireSpec{
		TrustDomain:     sandbox.TrustDomainInternal,
		Image:           d.cfg.Image,
		RuntimeClass:    d.cfg.RuntimeClass,
		NetworkDisabled: d.cfg.NetworkDisabled,
	})

	d.mu.Lock()
	keys := make([]string, 0, len(d.buckets))
	for k := range d.buckets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	seenGroup := map[string]bool{}
	var targets []*bucket
	for _, k := range keys {
		b := d.buckets[k]
		gk := bucketGroupKey(b.trustDomain, b.image, b.networkDisabled)
		if seenGroup[gk] {
			continue
		}
		seenGroup[gk] = true
		targets = append(targets, b)
	}
	d.mu.Unlock()

	var firstErr error
	var errMu sync.Mutex
	for _, b := range targets {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		need, ok := d.idleShortfall(b)
		if !ok || need <= 0 {
			continue
		}
		conc := d.poolCfg.replenishConcurrency
		if conc > need {
			conc = need
		}
		if conc <= 0 {
			conc = 1
		}
		sem := make(chan struct{}, conc)
		var wg sync.WaitGroup
		for i := 0; i < need; i++ {
			if ctx.Err() != nil {
				break
			}
			sem <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				acq := sandbox.AcquireSpec{
					TrustDomain:  b.trustDomain,
					Image:        b.image,
					RuntimeClass: b.runtimeClass,
					PoolMode:     sandbox.PoolAuto,
				}
				if b.networkDisabled {
					acq.NetworkMode = sandbox.NetworkDisabled
				} else {
					acq.NetworkMode = sandbox.NetworkAllowed
				}
				sh, err := d.provisionNewShell(ctx, b, acq, "", b.image, b.networkDisabled, true)
				if err != nil {
					// 因并发冷建抢占导致 MaxShells 不足属于正常水位竞争，不算调和错误。
					if !errors.Is(err, sandbox.ErrPoolExhausted) && ctx.Err() == nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = err
						}
						errMu.Unlock()
					}
					return
				}
				_ = sh
			}()
		}
		wg.Wait()
		if errMu.Lock(); firstErr != nil {
			errMu.Unlock()
			return firstErr
		}
		errMu.Unlock()
	}
	return ctx.Err()
}

func (d *Driver) idleShortfall(b *bucket) (int, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	idle := 0
	for _, sh := range b.shells {
		if sh.deleted {
			continue
		}
		if sh.state == ShellIdleClean || (sh.state == ShellPreparing && sh.currentInstanceID == "") {
			idle++
		}
	}
	need := d.poolCfg.minIdle - idle
	room := d.poolCfg.maxShells - len(b.shells)
	if room < need {
		need = room
	}
	return need, true
}

func bucketGroupKey(td, img string, netDis bool) string {
	b := "0"
	if netDis {
		b = "1"
	}
	return td + "\x00" + img + "\x00" + b
}

func (d *Driver) notifyRecycleCapacity() {
	notifyNonBlocking(d.notifyCh)
}

func (d *Driver) spawnRecycle(fn func()) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		// Driver 已 Close 时同步跑完清尾，避免游离后台 goroutine 泄漏。
		fn()
		return
	}
	d.wg.Add(1)
	d.mu.Unlock()
	go func() {
		defer d.wg.Done()
		defer func() { _ = recover() }()
		fn()
	}()
}

// PoolSnapshot 返回全部壳桶各状态精确壳数（稳定排序，供 CLI 查询与测试断言）。
func (d *Driver) PoolSnapshot() []PoolStateCount {
	d.mu.Lock()
	defer d.mu.Unlock()
	keys := make([]string, 0, len(d.buckets))
	for k := range d.buckets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]PoolStateCount, 0, len(keys)*len(allShellStates))
	for _, k := range keys {
		b := d.buckets[k]
		counts := map[string]int{}
		for _, sh := range b.shells {
			counts[sh.state]++
		}
		for _, st := range allShellStates {
			out = append(out, PoolStateCount{
				Bucket:      b.short,
				TrustDomain: b.trustDomain,
				State:       st,
				Count:       counts[st],
			})
		}
	}
	return out
}
