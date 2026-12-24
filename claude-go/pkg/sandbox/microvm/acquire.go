//go:build linux

package microvm

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
)

func (d *Driver) setToken(tok string) {
	d.tokenMu.Lock()
	d.token = tok
	d.tokenMu.Unlock()
}

func (d *Driver) getToken(ctx context.Context) (string, error) {
	d.tokenMu.Lock()
	t := d.token
	d.tokenMu.Unlock()
	if t != "" {
		return t, nil
	}
	tok, err := d.ensureToken(ctx)
	if err != nil {
		return "", err
	}
	d.setToken(tok)
	return tok, nil
}

func (d *Driver) poolKeyFor(spec sandbox.DriverAcquireSpec, netRestrict bool) poolKey {
	b := spec.BucketKey
	if b == "" {
		td := spec.TrustDomain
		if td == "" {
			td = sandbox.TrustDomainInternal
		}
		nl := "allow"
		if netRestrict {
			nl = "none"
		}
		b = td + "|" + spec.Image + "|" + nl + "|" + spec.RuntimeClass
	}
	return poolKey{bucket: b, netRestrict: netRestrict}
}

func (d *Driver) countWarmLocked(key poolKey) int {
	n := 0
	for _, s := range d.slots {
		if s.warm && s.key == key && s.state != stRetiring {
			n++
		}
	}
	return n
}

func (d *Driver) totalSlotsLocked() int {
	n := 0
	for _, s := range d.slots {
		if s.state != stRetiring {
			n++
		}
	}
	return n
}

func (d *Driver) hardCap() int {
	hc := d.cfg.Pool.MaxShells * 4
	if hc < 32 {
		hc = 32
	}
	return hc
}

func (d *Driver) newLeaseAndInstanceLocked(s *slot, spec sandbox.DriverAcquireSpec, acquirePath string) *Instance {
	td := spec.TrustDomain
	if td == "" {
		td = sandbox.TrustDomainInternal
	}
	ttl := spec.LeaseTTL
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	now := time.Now()
	epoch := d.epoch.Add(1)
	lease := sandbox.Lease{
		ID:          "lease-" + randHex(8),
		SandboxID:   s.id,
		Epoch:       epoch,
		ExpiresAt:   now.Add(ttl),
		TrustDomain: td,
		Driver:      DriverName,
		SessionID:   spec.SessionID,
	}
	iid := "mvm-" + randHex(8)
	cname := "mvm-vm-" + s.id
	inst := &Instance{
		drv:            d,
		slot:           s,
		id:             iid,
		lease:          lease,
		trustDomain:    td,
		acquirePath:    acquirePath,
		defaultTimeout: d.cfg.DefaultTimeout,
	}
	inst.status = sandbox.InstanceStatus{
		ID:             iid,
		Driver:         DriverName,
		Phase:          "Active",
		Lease:          lease,
		AcquirePath:    acquirePath,
		TrustDomain:    td,
		IsolationClass: sandbox.IsolationMicroVM,
		CreatedAt:      s.createdAt,
		ReadyAt:        now,
		LastUsedAt:     now,
		ContainerName:  cname,
	}
	s.state = stActive
	s.lease = lease
	s.acquirePath = acquirePath
	s.inst = inst
	d.insts[iid] = inst
	return inst
}

func (d *Driver) openLeaseClient(ctx context.Context, port int, lease sandbox.Lease) (agentproto.Client, error) {
	tok, err := d.getToken(ctx)
	if err != nil {
		return nil, err
	}
	dctx, dcancel := d.mergeCtx(ctx, 5*time.Second)
	defer dcancel()
	cl, err := d.cfg.Dial(dctx, fmt.Sprintf("127.0.0.1:%d", port), tok)
	if err != nil {
		return nil, fmt.Errorf("dial supervisor: %w", err)
	}
	lctx, lcancel := context.WithTimeout(dctx, 3*time.Second)
	defer lcancel()
	if err := cl.SetLease(lctx, "", lease.ID, lease.Epoch); err != nil {
		_ = cl.Close()
		return nil, fmt.Errorf("set lease: %w", err)
	}
	if rtt, err := cl.Ping(lctx); err == nil {
		emitSupervisorRTT(rtt)
	} else {
		_ = cl.Close()
		return nil, fmt.Errorf("ping after lease: %w", err)
	}
	return cl, nil
}

func (d *Driver) attachClient(inst *Instance, cl agentproto.Client) {
	inst.mu.Lock()
	inst.client = cl
	inst.mu.Unlock()
	d.mu.Lock()
	if inst.slot != nil && d.slots[inst.slot.id] == inst.slot && inst.slot.state == stActive {
		inst.slot.client = cl
	}
	d.mu.Unlock()
}

// detachAndMarkBroken 清理失败租约绑定的实例与槽位连接，并将温槽转后台 loadvm 干净重置。
func (d *Driver) detachAndMarkBroken(inst *Instance) {
	d.mu.Lock()
	s := inst.slot
	if d.insts[inst.id] == inst {
		delete(d.insts, inst.id)
	}
	inst.mu.Lock()
	inst.released = true
	cl := inst.client
	inst.client = nil
	inst.status.Phase = "CleaningSlot"
	inst.mu.Unlock()
	inst.releaseOnce.Do(func() {}) // 后续 Release 幂等直接返回
	if s != nil && d.slots[s.id] == s && s.state == stActive {
		s.client = nil
		s.inst = nil
		tf := time.Now()
		s.lastReleaseAt = tf
		if s.warm && !d.closed {
			s.state = stCleaning
			d.wg.Add(1)
			d.mu.Unlock()
			if cl != nil {
				_ = cl.Close()
			}
			d.emitPoolGauges()
			go d.recycleWarmSlot(s, tf)
			return
		}
		s.state = stRetiring
		if !d.closed {
			d.wg.Add(1)
			d.mu.Unlock()
			if cl != nil {
				_ = cl.Close()
			}
			d.emitPoolGauges()
			go func() { defer d.wg.Done(); d.retireSlot(s, tf, true) }()
			return
		}
	}
	d.mu.Unlock()
	if cl != nil {
		_ = cl.Close()
	}
}

func (d *Driver) claimIdleWarm(ctx context.Context, key poolKey, spec sandbox.DriverAcquireSpec) (*Instance, error) {
	d.mu.Lock()
	var chosen *slot
	for _, s := range d.slots {
		if s.warm && s.state == stIdleClean && s.key == key {
			chosen = s
			break
		}
	}
	if chosen == nil {
		d.mu.Unlock()
		return nil, nil
	}
	inst := d.newLeaseAndInstanceLocked(chosen, spec, sandbox.AcquirePoolHit)
	d.mu.Unlock()
	d.emitPoolGauges()

	tClaim := time.Now()
	cl, err := d.openLeaseClient(ctx, chosen.port, inst.lease)
	if err != nil {
		d.detachAndMarkBroken(inst)
		return nil, err
	}
	inst.claimMs = msFloat(time.Since(tClaim))
	d.attachClient(inst, cl)
	return inst, nil
}

func (d *Driver) bindFreshSlot(ctx context.Context, s *slot, spec sandbox.DriverAcquireSpec, acquirePath string) (*Instance, error) {
	d.mu.Lock()
	if d.closed || d.slots[s.id] != s {
		d.mu.Unlock()
		return nil, errors.New("microvm driver closed during bind")
	}
	inst := d.newLeaseAndInstanceLocked(s, spec, acquirePath)
	d.mu.Unlock()
	d.emitPoolGauges()

	cl, err := d.openLeaseClient(ctx, s.port, inst.lease)
	if err != nil {
		d.detachAndMarkBroken(inst)
		return nil, err
	}
	d.attachClient(inst, cl)
	return inst, nil
}

func (d *Driver) topUpMinIdle(key poolKey, trustDomain, purpose string) {
	minIdle := d.cfg.Pool.MinIdleShells
	if minIdle <= 0 || d.isClosed() {
		return
	}
	d.mu.Lock()
	have := d.countWarmLocked(key)
	deficit := minIdle - have
	if maxAdd := d.cfg.Pool.MaxShells - have; deficit > maxAdd {
		deficit = maxAdd
	}
	if deficit > 2 {
		deficit = 2 // 每轮最多补 2 台，避免惊群
	}
	if deficit <= 0 || d.closed {
		d.mu.Unlock()
		return
	}
	d.wg.Add(deficit)
	d.mu.Unlock()

	for i := 0; i < deficit; i++ {
		go func() {
			defer d.wg.Done()
			ctx, cancel := context.WithTimeout(d.closeCtx, 45*time.Second)
			defer cancel()
			s, err := d.prepareFreshSlot(ctx, key, true, trustDomain, purpose, "restore")
			if err != nil {
				return
			}
			d.mu.Lock()
			if d.closed || s.state != stPreparing {
				d.mu.Unlock()
				return
			}
			s.state = stIdleClean
			s.readyAt = time.Now()
			d.mu.Unlock()
			d.notifyChange()
			d.emitPoolGauges()
		}()
	}
}

// Acquire 实现 sandbox.Driver 领取契约。
func (d *Driver) Acquire(ctx context.Context, rawSpec sandbox.DriverAcquireSpec) (sandbox.Instance, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if d.isClosed() {
		return nil, errors.New("microvm driver closed")
	}
	spec := rawSpec
	if spec.PoolMode == "" {
		spec.PoolMode = sandbox.PoolAuto
	}
	if spec.TrustDomain == "" {
		spec.TrustDomain = sandbox.TrustDomainInternal
	}
	netRestrict := sandbox.EffectiveNetworkDisabled(d.cfg.NetworkDisabled, spec.NetworkMode, spec.NetworkDisabled)
	key := d.poolKeyFor(spec, netRestrict)
	purpose := spec.Purpose

	switch spec.PoolMode {
	case sandbox.PoolOnDemandOnly:
		t0 := time.Now()
		var lastErr error
		for attempt := 0; attempt < 2; attempt++ {
			s, err := d.prepareFreshSlot(ctx, key, false, spec.TrustDomain, purpose, "cold")
			if err != nil {
				lastErr = err
				if ctx.Err() != nil || d.isClosed() {
					return nil, err
				}
				continue
			}
			inst, err := d.bindFreshSlot(ctx, s, spec, sandbox.AcquireShellProvision)
			if err != nil {
				lastErr = err
				if ctx.Err() != nil || d.isClosed() {
					return nil, err
				}
				continue
			}
			emitPoolAcquireMetric(msFloat(time.Since(t0)), "pool_acquire_empty", purpose)
			return inst, nil
		}
		return nil, fmt.Errorf("microvm on-demand cold boot failed: %w", lastErr)

	case sandbox.PoolRequireWarm:
		// 绝不现场新建：只领取池内干净 idle_clean 实例，直到 ctx 截止。
		for {
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("%w: require-warm acquire timed out: %v", sandbox.ErrPoolExhausted, err)
			}
			inst, err := d.claimIdleWarm(ctx, key, spec)
			if err != nil {
				if ctx.Err() != nil {
					return nil, err
				}
				continue
			}
			if inst != nil {
				emitPoolAcquireMetric(inst.claimMs, "hit", purpose)
				return inst, nil
			}
			t := time.NewTimer(200 * time.Millisecond)
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, fmt.Errorf("%w: require-warm acquire canceled: %v", sandbox.ErrPoolExhausted, ctx.Err())
			case <-d.closeCh:
				t.Stop()
				return nil, errors.New("microvm driver closed")
			case <-d.changes:
				t.Stop()
			case <-t.C:
			}
		}

	default: // PoolAuto
		t0 := time.Now()
		// 1) 立即尝试温池命中。
		inst, err := d.claimIdleWarm(ctx, key, spec)
		if err != nil {
			// 温槽连接异常已自动转后台重置，继续尝试其它 idle 或新建。
		}
		if inst != nil {
			emitPoolAcquireMetric(inst.claimMs, "hit", purpose)
			return inst, nil
		}

		// 2) 桶内温槽未满：现场新建温槽并本地快照恢复（loadvm）。
		d.mu.Lock()
		warmHave := d.countWarmLocked(key)
		totalHave := d.totalSlotsLocked()
		closed := d.closed
		d.mu.Unlock()
		if !closed && warmHave < d.cfg.Pool.MaxShells && totalHave < d.hardCap() {
			var lastErr error
			for attempt := 0; attempt < 2; attempt++ {
				s, perr := d.prepareFreshSlot(ctx, key, true, spec.TrustDomain, purpose, "restore")
				if perr != nil {
					lastErr = perr
					if ctx.Err() != nil || d.isClosed() {
						return nil, perr
					}
					continue
				}
				inst, berr := d.bindFreshSlot(ctx, s, spec, sandbox.AcquireRestoreLocal)
				if berr != nil {
					lastErr = berr
					if ctx.Err() != nil || d.isClosed() {
						return nil, berr
					}
					continue
				}
				emitPoolAcquireMetric(msFloat(time.Since(t0)), "pool_acquire_empty", purpose)
				d.topUpMinIdle(key, spec.TrustDomain, purpose)
				return inst, nil
			}
			return nil, fmt.Errorf("microvm warm slot provision failed: %w", lastErr)
		}

		// 3) 桶内温槽已满：等待正在 clean 的槽位恢复 idle_clean（温池复用）。
		// 若长时间无槽位释放且总实例数未超硬上限，允许一次性 overflow 恢复 VM（Release 即退役，不进温池）。
		overflowAfter := 5 * time.Second
		loopDeadline := time.NewTimer(overflowAfter)
		defer loopDeadline.Stop()
		for {
			if err := ctx.Err(); err != nil {
				return nil, fmt.Errorf("%w: pool exhausted: %v", sandbox.ErrPoolExhausted, err)
			}
			inst, _ := d.claimIdleWarm(ctx, key, spec)
			if inst != nil {
				emitPoolAcquireMetric(inst.claimMs, "hit", purpose)
				return inst, nil
			}
			t := time.NewTimer(100 * time.Millisecond)
			overflowReady := false
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, fmt.Errorf("%w: pool acquire canceled: %v", sandbox.ErrPoolExhausted, ctx.Err())
			case <-d.closeCh:
				t.Stop()
				return nil, errors.New("microvm driver closed")
			case <-d.changes:
				t.Stop()
			case <-loopDeadline.C:
				overflowReady = true
				t.Stop()
			case <-t.C:
			}
			if overflowReady {
				d.mu.Lock()
				allowOverflow := !d.closed && d.totalSlotsLocked() < d.hardCap()
				d.mu.Unlock()
				if allowOverflow {
					s, perr := d.prepareFreshSlot(ctx, key, false, spec.TrustDomain, purpose, "restore")
					if perr != nil {
						return nil, perr
					}
					inst, berr := d.bindFreshSlot(ctx, s, spec, sandbox.AcquireRestoreLocal)
					if berr != nil {
						return nil, berr
					}
					emitPoolAcquireMetric(msFloat(time.Since(t0)), "pool_acquire_empty", purpose)
					return inst, nil
				}
				// 仍满则继续等温槽回收。
				loopDeadline.Reset(overflowAfter)
			}
		}
	}
}
