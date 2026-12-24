package k8sshell

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
)

// Acquire 获取绑定单一租约的动态 worker 实例。
// PoolAuto：优先领取桶内 idle_clean 预热壳（动态 PUT 加 worker 容器，AcquirePath=pool-hit），
// 无可用预热壳且未达 MaxShells 时现场新建壳 Pod（AcquirePath=shell-provision），达到 MaxShells 返回 ErrPoolExhausted。
// PoolRequireWarm：只领 idle_clean 壳，绝不现场建壳。PoolOnDemandOnly：跳过池直接现场建壳。
func (d *Driver) Acquire(ctx context.Context, spec sandbox.DriverAcquireSpec) (sandbox.Instance, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("k8sshell: driver closed")
	}
	d.mu.Unlock()

	acq := sandbox.NormalizeAcquireSpec(spec.AcquireSpec, sandbox.ServiceConfig{})
	switch acq.PoolMode {
	case sandbox.PoolAuto, sandbox.PoolRequireWarm, sandbox.PoolOnDemandOnly:
	default:
		acq.PoolMode = sandbox.PoolAuto
	}
	image, err := d.resolveImage(acq.Image)
	if err != nil {
		return nil, err
	}
	netDisabled := sandbox.EffectiveNetworkDisabled(d.cfg.NetworkDisabled, acq.NetworkMode, acq.NetworkDisabled)
	bk := spec.BucketKey
	if bk == "" {
		bk = sandbox.BucketKeyFor(acq, d.cfg.NetworkDisabled)
	}
	b, bPts := d.getOrCreateBucket(bk, acq)
	emitMetricPoints(bPts)
	// 后台池维护触发信号（低频 tick 之外快速补位）。
	notifyNonBlocking(d.notifyCh)

	if acq.PoolMode != sandbox.PoolOnDemandOnly {
		for attempt := 0; attempt < 3; attempt++ {
			sh, instID := d.claimIdleShell(acq.TrustDomain, image, netDisabled)
			if sh == nil {
				break
			}
			inst, berr := d.bindOnShell(ctx, sh, instID, acq, sandbox.AcquirePoolHit, image)
			if berr == nil {
				return inst, nil
			}
			// 领取后绑定失败（壳不健康/动态 PUT 失败/协议握手失败）：退役该壳，绝不把坏壳留回 idle_clean。
			_ = d.retireShell(context.WithoutCancel(ctx), sh)
			d.notifyRecycleCapacity()
			if acq.PoolMode == sandbox.PoolRequireWarm {
				return nil, fmt.Errorf("k8sshell require-warm pool shell bind failed: %w", berr)
			}
		}
		if acq.PoolMode == sandbox.PoolRequireWarm {
			return nil, fmt.Errorf("%w: require-warm has no available idle_clean shell in bucket pool %s", sandbox.ErrPoolExhausted, b.short)
		}
	}

	instanceID := "ksh_" + randHex(8)
	tryProvisionBind := func() (sandbox.Instance, error) {
		sh, err := d.provisionNewShell(ctx, b, acq, instanceID, image, netDisabled, false)
		if err != nil {
			return nil, err
		}
		inst, berr := d.bindOnShell(ctx, sh, instanceID, acq, sandbox.AcquireShellProvision, image)
		if berr != nil {
			_ = d.retireShell(context.WithoutCancel(ctx), sh)
			d.notifyRecycleCapacity()
			return nil, berr
		}
		return inst, nil
	}
	inst, err := tryProvisionBind()
	if err != nil && acq.PoolMode == sandbox.PoolAuto && errors.Is(err, sandbox.ErrPoolExhausted) {
		inst, err = d.waitReclaimAndProvision(ctx, acq, image, netDisabled, tryProvisionBind)
	}
	if err != nil {
		return nil, err
	}
	return inst, nil
}

// poolCapacityReclaimWait 是 PoolAuto 在桶满且桶内存在槽位回收/整壳退役/壳预热在途时的最大腾位等待。
// 若桶内全是 active 硬占用（无任何在途释放或预热），立即返回 ErrPoolExhausted 不空等。
const poolCapacityReclaimWait = 10 * time.Second

// waitReclaimAndProvision 处理连续命令 Release→Acquire 的常见竞态：上一个租约刚 Release 时其壳仍处于
// cleaning_slot（异步归档日志+移除 worker）或 retiring（DeletePod 在途尚未从 b.shells 摘除），瞬间空转 3 次
// claimIdleShell 会误判池满。此处仅在有在途回收时以 200ms 间隔退避重试池领取与新壳供给，直到容量释放或超时。
func (d *Driver) waitReclaimAndProvision(ctx context.Context, acq sandbox.AcquireSpec, image string, netDisabled bool, tryProvisionBind func() (sandbox.Instance, error)) (sandbox.Instance, error) {
	deadline := time.Now().Add(poolCapacityReclaimWait)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	for {
		d.mu.Lock()
		inFlight := false
		for _, b := range d.buckets {
			for _, sh := range b.shells {
				if sh.deleted {
					continue
				}
				if sh.trustDomain != acq.TrustDomain || sh.image != image || sh.networkDisabled != netDisabled {
					continue
				}
				if sh.state == ShellCleaningSlot || sh.state == ShellPreparing || sh.retiring || sh.state == ShellRetiring {
					inFlight = true
					break
				}
			}
			if inFlight {
				break
			}
		}
		d.mu.Unlock()
		if !inFlight || time.Now().After(deadline) {
			return nil, fmt.Errorf("%w: bucket capacity exhausted without in-flight reclaim", sandbox.ErrPoolExhausted)
		}
		if err := sleepCtx(ctx, 200*time.Millisecond); err != nil {
			return nil, err
		}
		if sh, instID := d.claimIdleShell(acq.TrustDomain, image, netDisabled); sh != nil {
			inst, berr := d.bindOnShell(ctx, sh, instID, acq, sandbox.AcquirePoolHit, image)
			if berr == nil {
				return inst, nil
			}
			_ = d.retireShell(context.WithoutCancel(ctx), sh)
			d.notifyRecycleCapacity()
			continue
		}
		inst, err := tryProvisionBind()
		if err == nil {
			return inst, nil
		}
		if !errors.Is(err, sandbox.ErrPoolExhausted) {
			return nil, err
		}
	}
}

// claimIdleShell 原子预占一个兼容的 idle_clean 壳为 active（防并发重复领取）。
// 匹配条件硬性包含 trustDomain + image + networkDisabled：壳绝不跨信任域/镜像/网络策略串用。
func (d *Driver) claimIdleShell(trustDomain, image string, netDisabled bool) (*shell, string) {
	d.mu.Lock()
	var chosen *shell
	// 先按注册桶遍历（map 无序但只挑完全匹配的空闲壳，安全等价）；信任域硬校验不依赖桶 key。
	for _, b := range d.buckets {
		for _, sh := range b.shells {
			if sh.deleted || sh.retiring || sh.state != ShellIdleClean {
				continue
			}
			if sh.trustDomain != trustDomain || sh.image != image || sh.networkDisabled != netDisabled {
				continue
			}
			chosen = sh
			break
		}
		if chosen != nil {
			break
		}
	}
	if chosen == nil {
		d.mu.Unlock()
		return nil, ""
	}
	instanceID := "ksh_" + randHex(8)
	chosen.state = ShellActive
	chosen.idleSince = time.Time{}
	chosen.currentInstanceID = instanceID
	b := d.buckets[chosen.bucketKey]
	pts := d.poolGaugePointsLocked(b)
	d.mu.Unlock()
	emitMetricPoints(pts)
	return chosen, instanceID
}

func (d *Driver) allocContainerName() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.allocContainerNameLocked()
}

func (d *Driver) reserveShellLocked(b *bucket, sh *shell) {
	sh.state = ShellPreparing
	b.shells[sh.name] = sh
	d.tokens[sh.name] = sh.token
}

// provisionNewShell 创建壳 Pod（受桶 MaxShells 上限约束，先占位再发 API 防并发超限），
// 等壳 Pod Running + PodInitialized=True 后：forPool=true 进入 idle_clean，否则置 active 准备绑定。
func (d *Driver) provisionNewShell(ctx context.Context, b *bucket, acq sandbox.AcquireSpec, instanceID, image string, netDisabled bool, forPool bool) (*shell, error) {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, fmt.Errorf("k8sshell: driver closed")
	}
	if len(b.shells) >= d.poolCfg.maxShells {
		count := len(b.shells)
		maxS := d.poolCfg.maxShells
		d.mu.Unlock()
		return nil, fmt.Errorf("%w: bucket pool %s live shells %d reached MaxShells %d", sandbox.ErrPoolExhausted, b.short, count, maxS)
	}
	if d.poolCfg.maxShellsPerNode > 0 && !d.nodeCapacityAvailableLocked() {
		d.mu.Unlock()
		return nil, fmt.Errorf("%w: MaxShellsPerNode=%d already reached on observed nodes", sandbox.ErrPoolExhausted, d.poolCfg.maxShellsPerNode)
	}
	shName := "cg-shell-" + randHex(5)
	curInst := ""
	if !forPool {
		curInst = instanceID
	}
	sh := &shell{
		name:              shName,
		bucketKey:         b.key,
		trustDomain:       acq.TrustDomain,
		image:             image,
		networkDisabled:   netDisabled,
		createdAt:         time.Now(),
		shellIDLabel:      shortHash(shName, 10),
		npName:            "cg-shell-np-" + shortHash(shName, 8),
		token:             randHex(16), // 32 hex 高强度随机 token，仅存内存
		currentInstanceID: curInst,
	}
	d.reserveShellLocked(b, sh)
	pts := d.poolGaugePointsLocked(b)
	d.mu.Unlock()
	emitMetricPoints(pts)

	if netDisabled {
		// 禁网请求下若 NP 创建失败（如 403 Forbidden），绝不静默放网启动无隔离壳。
		np, nerr := d.api.CreateNetworkPolicy(ctx, d.namespace, d.buildShellNetworkPolicy(sh))
		_ = np
		if nerr != nil && !isStatusCode(nerr, 409) {
			d.discardPreparingShell(sh)
			return nil, fmt.Errorf("k8sshell admission/setup failed to create NetworkPolicy for network=none: %w", nerr)
		}
	}

	podSpec := d.buildShellPod(sh, acq, b.short)
	if _, cerr := d.api.CreatePod(ctx, d.namespace, podSpec); cerr != nil {
		if sh.npName != "" {
			_ = d.api.DeleteNetworkPolicy(context.WithoutCancel(ctx), d.namespace, sh.npName)
		}
		d.discardPreparingShell(sh)
		return nil, fmt.Errorf("k8sshell create shell pod failed: %w", cerr)
	}

	pod, werr := d.waitPodDynamicReady(ctx, sh.name, d.cfg.StartupTimeout)
	if werr != nil {
		_ = d.retireShell(context.WithoutCancel(ctx), sh)
		return nil, fmt.Errorf("k8sshell shell pod not ready: %w", werr)
	}

	d.mu.Lock()
	if sh.deleted || sh.state == ShellRetiring {
		d.mu.Unlock()
		_ = d.retireShell(context.WithoutCancel(ctx), sh)
		return nil, fmt.Errorf("k8sshell shell %s was retired during provisioning", sh.name)
	}
	sh.hostIP = pod.Status.HostIP
	if forPool {
		sh.state = ShellIdleClean
		sh.idleSince = time.Now()
	} else {
		sh.state = ShellActive
	}
	pts = d.poolGaugePointsLocked(b)
	d.mu.Unlock()
	emitMetricPoints(pts)
	return sh, nil
}

func (d *Driver) discardPreparingShell(sh *shell) {
	d.mu.Lock()
	b := d.buckets[sh.bucketKey]
	if b != nil {
		if cur := b.shells[sh.name]; cur == sh {
			delete(b.shells, sh.name)
		}
	}
	delete(d.tokens, sh.name)
	sh.deleted = true
	var pts []metricPoint
	if b != nil {
		pts = d.poolGaugePointsLocked(b)
	}
	d.mu.Unlock()
	emitMetricPoints(pts)
}

// nodeCapacityAvailableLocked 按已观测 HostIP 统计非退役壳数做 MaxShellsPerNode 粗过滤
// （叠加 topologySpreadConstraints 按 kubernetes.io/hostname 打散，避免热点节点堆积）。
func (d *Driver) nodeCapacityAvailableLocked() bool {
	perNode := map[string]int{}
	for _, b := range d.buckets {
		for _, sh := range b.shells {
			if sh.deleted || sh.state == ShellRetiring || sh.hostIP == "" {
				continue
			}
			perNode[sh.hostIP]++
		}
	}
	if len(perNode) == 0 {
		return true
	}
	for _, n := range perNode {
		if n < d.poolCfg.maxShellsPerNode {
			return true
		}
	}
	return false
}

// bindOnShell 在已占有的壳上动态添加 worker 容器 → 等 Running → Dial+Ping → SetLease → 建 Instance。
// 调用前 sh 必须已处于 active 且绑定给 instanceID（或 idle 后立即转入 active）。
func (d *Driver) bindOnShell(ctx context.Context, sh *shell, instanceID string, acq sandbox.AcquireSpec, acquirePath, image string) (*Instance, error) {
	// 1) 前置 GetPod 确认 Running + PodInitialized=True + DeletionTimestamp==nil
	if _, err := d.waitPodDynamicReady(ctx, sh.name, d.cfg.StartupTimeout); err != nil {
		return nil, err
	}

	cname := d.allocContainerName()
	ctr := d.buildWorkerContainer(cname, image, sh.token, acq.Resources)
	putDone, err := d.dynamicAddWorker(ctx, sh.name, ctr)
	if err != nil {
		return nil, fmt.Errorf("k8sshell dynamic add container failed: %w", err)
	}

	// 2) 轮询等 containerStatuses 中该容器 Running（发 sandbox_shell_container_ready_ms）
	deadline := time.Now().Add(d.cfg.StartupTimeout)
	var podIP string
	runningSeen := false
	for {
		pod, gerr := d.api.GetPod(ctx, d.namespace, sh.name)
		if gerr != nil && !isStatusCode(gerr, 404) {
			return nil, fmt.Errorf("get pod during worker ready failed: %w", gerr)
		}
		if pod != nil {
			if pod.Metadata.DeletionTimestamp != nil {
				return nil, fmt.Errorf("pod %s terminating during worker startup", sh.name)
			}
			if cs := findContainerStatus(pod, cname); cs != nil && cs.State.Running != nil {
				if !runningSeen {
					runningSeen = true
					d.readyMetric(msDuration(time.Since(putDone)))
				}
				if pod.Status.PodIP != "" {
					podIP = pod.Status.PodIP
					break
				}
			}
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("worker container %s not Running with PodIP within %s", cname, d.cfg.StartupTimeout)
		}
		if err := sleepCtx(ctx, d.pollInterval); err != nil {
			return nil, err
		}
	}

	// 3) 有界重试 Dial + Ping（Dial 单次尝试不内置重试，本层统一按间隔重试到 startupTimeout）
	client, err := d.dialSupervisor(ctx, podIP, sh.token)
	if err != nil {
		return nil, err
	}

	// 4) SetLease 绑定 leaseID / containerName / 单调递增 epoch
	d.mu.Lock()
	if sh.deleted || sh.state == ShellRetiring {
		d.mu.Unlock()
		_ = client.Close()
		return nil, fmt.Errorf("k8sshell shell %s retired before SetLease", sh.name)
	}
	sh.epoch++
	epoch := sh.epoch
	sh.client = client
	d.mu.Unlock()

	leaseID := "lsh_" + randHex(8)
	setCtx, cancelSet := context.WithTimeout(ctx, d.cfg.StartupTimeout)
	serr := client.SetLease(setCtx, cname, leaseID, epoch)
	cancelSet()
	if serr != nil {
		_ = client.Close()
		d.mu.Lock()
		if sh.client == client {
			sh.client = nil
		}
		d.mu.Unlock()
		return nil, fmt.Errorf("k8sshell SetLease failed: %w", serr)
	}

	now := time.Now()
	ttl := acq.LeaseTTL
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	lease := sandbox.Lease{
		ID:          leaseID,
		SandboxID:   instanceID,
		Epoch:       epoch,
		ExpiresAt:   now.Add(ttl),
		TrustDomain: acq.TrustDomain,
		Driver:      DriverName,
		SessionID:   acq.SessionID,
	}
	inst := &Instance{
		drv:            d,
		id:             instanceID,
		shell:          sh,
		containerName:  cname,
		image:          image,
		acquirePath:    acquirePath,
		trustDomain:    acq.TrustDomain,
		poolMode:       acq.PoolMode,
		client:         client,
		lease:          lease,
		defaultCwd:     defaultContainerCwd(d.cfg, acq.Cwd),
		defaultTimeout: defaultExecTimeout(d.cfg, acq.Resources.Timeout),
	}
	inst.status = sandbox.InstanceStatus{
		ID:             instanceID,
		Driver:         DriverName,
		Phase:          "Active",
		Lease:          lease,
		AcquirePath:    acquirePath,
		TrustDomain:    acq.TrustDomain,
		IsolationClass: sandbox.IsolationContainer,
		CreatedAt:      now,
		ReadyAt:        now,
		LastUsedAt:     now,
		ContainerName:  cname,
		Detail:         "worker ready",
	}

	d.mu.Lock()
	if sh.deleted || sh.state != ShellActive || sh.currentInstanceID != instanceID {
		if sh.client == client {
			sh.client = nil
		}
		d.mu.Unlock()
		_ = client.Close()
		return nil, fmt.Errorf("k8sshell shell %s reservation lost during bind", sh.name)
	}
	d.instances[instanceID] = inst
	d.mu.Unlock()

	notifyNonBlocking(d.notifyCh)
	return inst, nil
}

func (d *Driver) releaseClientOnly(sh *shell, c agentproto.Client) {
	d.mu.Lock()
	if sh.client == c {
		sh.client = nil
	}
	d.mu.Unlock()
	_ = c.Close()
}

func (d *Driver) dialSupervisor(ctx context.Context, podIP, token string) (agentproto.Client, error) {
	if podIP == "" {
		return nil, fmt.Errorf("k8sshell: pod has empty PodIP for supervisor dial")
	}
	addr := net.JoinHostPort(podIP, strconv.Itoa(d.cfg.Port))
	deadline := time.Now().Add(d.cfg.StartupTimeout)
	interval := d.pollInterval
	if interval <= 0 || interval > 100*time.Millisecond {
		interval = 100 * time.Millisecond
	}
	var lastErr error
	for {
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil, fmt.Errorf("k8sshell dial supervisor %s timed out: %v", addr, lastErr)
		}
		attemptTimeout := 2 * time.Second
		if rem < attemptTimeout {
			attemptTimeout = rem
		}
		dctx, cancel := context.WithTimeout(ctx, attemptTimeout)
		client, derr := d.dial(dctx, addr, token)
		cancel()
		if derr == nil && client != nil {
			pctx, pcancel := context.WithTimeout(ctx, minDuration(5*time.Second, attemptTimeout))
			t0 := time.Now()
			rtt, perr := client.Ping(pctx)
			pcancel()
			if perr == nil {
				if rtt > 0 {
					d.supervisorRTTMetric(msDuration(rtt))
				} else {
					d.supervisorRTTMetric(msDuration(time.Since(t0)))
				}
				return client, nil
			}
			lastErr = perr
			_ = client.Close()
		} else {
			if derr != nil {
				lastErr = derr
			} else {
				lastErr = fmt.Errorf("nil client from Dial")
			}
		}
		if err := sleepCtx(ctx, interval); err != nil {
			return nil, fmt.Errorf("k8sshell dial supervisor canceled: %w", err)
		}
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func defaultContainerCwd(cfg Config, acqCwd string) string {
	if acqCwd != "" {
		return acqCwd
	}
	if cfg.WorkspaceMode == sandbox.WorkspaceNone {
		return "/tmp"
	}
	return cfg.WorkspaceMountPath
}

func defaultExecTimeout(cfg Config, resTimeout time.Duration) time.Duration {
	if resTimeout > 0 {
		return resTimeout
	}
	return cfg.DefaultTimeout
}
