package k8sshell

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
)

type poolSettings struct {
	minIdle              int
	maxShells            int
	maxShellsPerNode     int
	replenishConcurrency int
	maxAge               time.Duration // <=0 表示不按龄退池
	maxIdle              time.Duration // <=0 表示不按空闲时长退池
}

type bucket struct {
	key             string // 完整桶 key（信任域|镜像|网络策略|RuntimeClass 或外层传入 BucketKey）
	short           string // sha256 前 8 hex，作为指标 label 与 Pod label（低基数）
	trustDomain     string
	image           string // 桶默认 worker 镜像（空表示取 cfg.Image）
	networkDisabled bool
	runtimeClass    string
	shells          map[string]*shell // key: 壳 Pod 名；仅在 DeletePod 确认成功后移除（删除失败保留 retiring 供重试）
}

// shell 字段除注明 immutable 外均由 Driver.mu 保护。
type shell struct {
	// immutable（创建后不再修改）：
	name            string
	bucketKey       string
	trustDomain     string
	image           string
	networkDisabled bool
	createdAt       time.Time
	shellIDLabel    string
	npName          string
	token           string // 仅内存与 worker env SBX_TOKEN 使用；绝不写 label/annotation/日志/Detail
	hostIP          string // 壳 Ready 时记录一次（guarded by Driver.mu）

	// guarded by Driver.mu:
	state             string
	epoch             uint64
	client            agentproto.Client
	currentInstanceID string
	idleSince         time.Time
	retiring          bool
	deleted           bool
	retireWait        chan struct{}
	lastRetireErr     error
}

// Driver 是 k8s-dynamic-shell 后端驱动与 F9a 壳池管理器。
type Driver struct {
	cfg       Config
	api       ShellAPI
	dial      func(ctx context.Context, addr, token string) (agentproto.Client, error)
	namespace string
	poolCfg   poolSettings

	bgCtx    context.Context
	bgCancel context.CancelFunc

	reconcileMu sync.Mutex // 串行化 ReconcileOnce（后台 tick 与外部同步调用不重叠）

	mu                 sync.Mutex
	buckets            map[string]*bucket
	instances          map[string]*Instance
	tokens             map[string]string
	usedContainerNames map[string]bool
	closed             bool

	notifyCh               chan struct{}
	wg                     sync.WaitGroup
	pollInterval           time.Duration // 状态轮询间隔（默认 100ms，测试可调小）
	preRemoveStatusTimeout time.Duration // 移除前等 status 上报超时（默认 15s，测试可调小）
}

// NewDriver 构造 k8s-dynamic-shell Driver 并启动后台池水位维护循环（2s tick + Acquire 信号触发）。
// cfg.API == nil 时返回 error。Close(ctx) 停止后台循环与关闭空闲连接，不删除集群 Pod（交由 reaper 清理）。
func NewDriver(cfg Config) (*Driver, error) {
	if cfg.API == nil {
		return nil, errors.New("k8sshell: cfg.API must not be nil")
	}
	cfg = normalizeConfig(cfg)
	ns := cfg.Namespace
	if ns == "" {
		ns = cfg.API.Namespace()
	}
	if ns == "" {
		ns = "default"
	}
	dialFn := cfg.Dial
	if dialFn == nil {
		dialFn = agentproto.Dial
	}
	p := cfg.Pool
	ps := poolSettings{
		minIdle:              p.MinIdleShells,
		maxShells:            p.MaxShells,
		maxShellsPerNode:     p.MaxShellsPerNode,
		replenishConcurrency: p.ReplenishConcurrency,
	}
	if ps.minIdle < 0 {
		ps.minIdle = 0
	}
	if ps.maxShells <= 0 {
		ps.maxShells = 16
	}
	if ps.minIdle > ps.maxShells {
		ps.minIdle = ps.maxShells
	}
	if ps.replenishConcurrency <= 0 {
		ps.replenishConcurrency = 2
	}
	// MaxShellAgeSeconds / MaxIdleSeconds：>0 按配置秒数；==0 用默认（1800s / 600s）；<0 表示不限制。
	switch {
	case p.MaxShellAgeSeconds > 0:
		ps.maxAge = time.Duration(p.MaxShellAgeSeconds) * time.Second
	case p.MaxShellAgeSeconds == 0:
		ps.maxAge = 30 * time.Minute
	}
	switch {
	case p.MaxIdleSeconds > 0:
		ps.maxIdle = time.Duration(p.MaxIdleSeconds) * time.Second
	case p.MaxIdleSeconds == 0:
		ps.maxIdle = 10 * time.Minute
	}

	bgCtx, bgCancel := context.WithCancel(context.Background())
	d := &Driver{
		cfg:                    cfg,
		api:                    cfg.API,
		dial:                   dialFn,
		namespace:              ns,
		poolCfg:                ps,
		bgCtx:                  bgCtx,
		bgCancel:               bgCancel,
		buckets:                make(map[string]*bucket),
		instances:              make(map[string]*Instance),
		tokens:                 make(map[string]string),
		usedContainerNames:     make(map[string]bool),
		notifyCh:               make(chan struct{}, 1),
		pollInterval:           100 * time.Millisecond,
		preRemoveStatusTimeout: preRemoveStatusTimeout,
	}
	d.wg.Add(1)
	go d.runPoolLoop()
	return d, nil
}

func normalizeConfig(cfg Config) Config {
	cfg.Images = append([]string(nil), cfg.Images...)
	if cfg.Image == "" && len(cfg.Images) > 0 {
		cfg.Image = cfg.Images[0]
	}
	if cfg.SupervisorImage == "" {
		cfg.SupervisorImage = defaultSupImage
	}
	if cfg.Port <= 0 || cfg.Port > 65535 {
		cfg.Port = agentproto.DefaultPort // 17643
	}
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = 30 * time.Second
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = 30 * time.Second
	}
	if cfg.OutputMaxBytes <= 0 {
		cfg.OutputMaxBytes = 4 * 1024 * 1024
	}
	if cfg.PreviewMaxBytes <= 0 {
		cfg.PreviewMaxBytes = 192 * 1024
	}
	if cfg.LogMaxBytes <= 0 {
		cfg.LogMaxBytes = 16 * 1024 * 1024
	}
	if cfg.WorkspaceMode == "" {
		cfg.WorkspaceMode = sandbox.WorkspaceEmptyDir
	}
	if cfg.WorkspaceMode == sandbox.WorkspacePVC && cfg.PVCName == "" {
		cfg.WorkspaceMode = sandbox.WorkspaceEmptyDir
	}
	if cfg.WorkspaceMountPath == "" {
		cfg.WorkspaceMountPath = "/workspace"
	}
	if cfg.NodeSelector != nil {
		ns := make(map[string]string, len(cfg.NodeSelector))
		for k, v := range cfg.NodeSelector {
			ns[k] = v
		}
		cfg.NodeSelector = ns
	}
	return cfg
}

// Name 实现 sandbox.Driver。
func (d *Driver) Name() string { return DriverName }

// Capabilities 诚实声明能力：动态壳池按信任域隔离，会话内复用同一动态 worker 容器。
func (d *Driver) Capabilities(ctx context.Context) sandbox.Capabilities {
	wsModes := []string{sandbox.WorkspaceEmptyDir, sandbox.WorkspaceNone}
	if d.cfg.PVCName != "" {
		wsModes = append(wsModes, sandbox.WorkspacePVC)
	}
	var rcs []string
	if d.cfg.RuntimeClass != "" {
		rcs = []string{d.cfg.RuntimeClass}
	}
	return sandbox.Capabilities{
		IsolationClass:            sandbox.IsolationContainer,
		CleanInstancePool:         false,
		PooledShells:              true,
		ShellTrustScope:           "per-trust-domain",
		SessionReuse:              true,
		PersistentRootfsInSession: true,
		Pause:                     false,
		FileAPI:                   false,
		ExecTransport:             "agent-stream",
		WorkspaceModes:            wsModes,
		NetworkModes:              []string{"inherit", "none"},
		K8SDynamicContainers:      true,
		K8SDynamicVolumes:         false,
		K8SNetworkIsolatedPods:    true,
		K8SPerPodPIDLimit:         false,
		RuntimeClasses:            rcs,
		CanMemory:                 true,
		CanCPU:                    true,
		CanPids:                   false,
	}
}

// Close 停止后台维护循环、关闭空闲壳 client 连接；不删除集群中运行中的壳 Pod（由 reaper 负责）。
func (d *Driver) Close(ctx context.Context) error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	var idleClients []agentproto.Client
	for _, b := range d.buckets {
		for _, sh := range b.shells {
			if sh.client != nil && sh.state == ShellIdleClean {
				idleClients = append(idleClients, sh.client)
				sh.client = nil
			}
		}
	}
	d.mu.Unlock()

	d.bgCancel()
	for _, c := range idleClients {
		_ = c.Close()
	}
	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	if ctx == nil {
		<-done
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Inspect 返回实例当前状态快照（含 Phase、AcquirePath、ContainerName、ReleaseAckMs、SlotRecyclableMs）。
func (d *Driver) Inspect(ctx context.Context, id string) (sandbox.InstanceStatus, error) {
	d.mu.Lock()
	inst := d.instances[id]
	d.mu.Unlock()
	if inst == nil {
		return sandbox.InstanceStatus{}, fmt.Errorf("%w: %s", sandbox.ErrInstanceNotFound, id)
	}
	return inst.Status(), nil
}

// Destroy 强制回收/退役实例对应动态 worker 容器并销毁其所在壳 Pod（幂等：已 Terminated 直接返回 nil）。
func (d *Driver) Destroy(ctx context.Context, id string, reason string) error {
	d.mu.Lock()
	inst := d.instances[id]
	d.mu.Unlock()
	if inst == nil {
		return fmt.Errorf("%w: %s", sandbox.ErrInstanceNotFound, id)
	}

	inst.mu.Lock()
	if inst.status.Phase == "Terminated" {
		inst.mu.Unlock()
		return nil
	}
	inst.released = true
	inst.retireShell = true
	inst.status.Phase = "Retiring"
	inst.status.Detail = "destroy requested"
	client := inst.client
	sh := inst.shell
	inst.mu.Unlock()

	if client != nil {
		_ = client.Close()
	}
	inst.setShellStateCleanup(sh) // 若壳仍 active 且归本实例占用，推进 cleaning_slot gauge
	if err := d.retireShell(ctx, sh); err != nil {
		inst.mu.Lock()
		inst.status.Detail = "shell delete failed; kept in retiring for retry"
		inst.mu.Unlock()
		return err
	}
	inst.mu.Lock()
	inst.status.Phase = "Terminated"
	inst.status.Detail = truncateDetail(reason)
	inst.mu.Unlock()
	return nil
}

func (i *Instance) setShellStateCleanup(sh *shell) {
	if sh == nil {
		return
	}
	d := i.drv
	d.mu.Lock()
	if !sh.deleted && sh.currentInstanceID == i.id && sh.state == ShellActive {
		sh.state = ShellCleaningSlot
		if b := d.buckets[sh.bucketKey]; b != nil {
			pts := d.poolGaugePointsLocked(b)
			d.mu.Unlock()
			emitMetricPoints(pts)
			return
		}
	}
	d.mu.Unlock()
}

func (d *Driver) setInstancePhase(inst *Instance, phase, detail string) {
	inst.mu.Lock()
	inst.status.Phase = phase
	if detail != "" {
		inst.status.Detail = truncateDetail(detail)
	}
	inst.mu.Unlock()
}

func truncateDetail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 256 {
		return s[:256]
	}
	return s
}

// getOrCreateBucket 按 bucketKey 获取或创建桶（保存 trustDomain/image/networkDisabled 用于硬隔离校验）。
func (d *Driver) getOrCreateBucket(key string, acq sandbox.AcquireSpec) (*bucket, []metricPoint) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if b := d.buckets[key]; b != nil {
		return b, nil
	}
	image := acq.Image
	if image == "" {
		image = d.cfg.Image
	}
	b := &bucket{
		key:             key,
		short:           shortHash(key, 8),
		trustDomain:     acq.TrustDomain,
		image:           image,
		networkDisabled: sandbox.EffectiveNetworkDisabled(d.cfg.NetworkDisabled, acq.NetworkMode, acq.NetworkDisabled),
		runtimeClass:    acq.RuntimeClass,
		shells:          make(map[string]*shell),
	}
	d.buckets[key] = b
	return b, d.poolGaugePointsLocked(b)
}

func (d *Driver) allocContainerNameLocked() string {
	for {
		name := workerPrefix + randHex(5) // 10 hex chars，全局不复用
		if !d.usedContainerNames[name] {
			d.usedContainerNames[name] = true
			return name
		}
	}
}

func isPodDeletedErr(err error) bool {
	return err == nil || isStatusCode(err, 404)
}

func notifyNonBlocking(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
