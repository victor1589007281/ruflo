package sandbox

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anthropic/claude-go/pkg/metrics"
)

// SandboxConfig 是 ServiceConfig 的别名（对齐规划文档 NewSandboxService(cfg SandboxConfig, ...) 命名）。
type SandboxConfig = ServiceConfig

type ServiceOption func(*Service)

// WithLedger 注入租约账本（可选；账本写失败不影响执行主路径，但会记录诊断）。
func WithLedger(l Ledger) ServiceOption {
	return func(s *Service) { s.ledger = l }
}

// WithNetworkDefaults 指定实例级配置快照的默认网络禁网策略与全局 unsafe 回退许可。
func WithNetworkDefaults(networkDisabled bool, allowUnsafeFallback bool) ServiceOption {
	return func(s *Service) {
		s.netDisabledDefault = networkDisabled
		s.allowUnsafeFallbackDefault = allowUnsafeFallback
	}
}

// WithProbeTTL 覆盖 Probe 缓存 TTL（<=0 使用默认 20s）。
func WithProbeTTL(ttl time.Duration) ServiceOption {
	return func(s *Service) {
		if ttl > 0 {
			s.probeTTL = ttl
		}
	}
}

type cachedDriverProbe struct {
	probe ProbeResult
	caps  Capabilities
	at    time.Time
}

type sessionEntry struct {
	inst     *managedInstance
	lastUsed time.Time
}

// Service 是 SandboxService 的默认实现：实例级配置快照、能力硬过滤、TTL Probe 缓存、
// 会话内实例复用（仅 SessionReuse=true 的后端）与统一质量指标记账。
type Service struct {
	cfg                        ServiceConfig
	netDisabledDefault         bool
	allowUnsafeFallbackDefault bool

	drivers map[string]Driver
	order   []string

	ledger   Ledger
	probeTTL time.Duration

	mu        sync.Mutex
	probes    map[string]cachedDriverProbe
	sessions  map[string]*sessionEntry
	instances map[string]*managedInstance
}

// NewSandboxService 构造实例级 SandboxService；drivers 的切片顺序是未配置路由表时的默认顺序。
func NewSandboxService(cfg ServiceConfig, drivers []Driver, opts ...ServiceOption) (*Service, error) {
	s := &Service{
		cfg:       cloneServiceConfig(cfg),
		drivers:   make(map[string]Driver, len(drivers)),
		probes:    make(map[string]cachedDriverProbe),
		sessions:  make(map[string]*sessionEntry),
		instances: make(map[string]*managedInstance),
		probeTTL:  20 * time.Second,
	}
	if s.cfg.ProbeTTLSeconds > 0 {
		s.probeTTL = time.Duration(s.cfg.ProbeTTLSeconds) * time.Second
	}
	for _, opt := range opts {
		opt(s)
	}
	for _, d := range drivers {
		if d == nil {
			continue
		}
		name := d.Name()
		if _, exists := s.drivers[name]; !exists {
			s.order = append(s.order, name)
		}
		s.drivers[name] = d
	}
	if len(s.drivers) == 0 {
		return nil, fmt.Errorf("sandbox service requires at least one driver")
	}
	return s, nil
}

// ConfigSnapshot 返回本实例的配置快照副本（只读用途）。
func (s *Service) ConfigSnapshot() ServiceConfig {
	return cloneServiceConfig(s.cfg)
}

// Drivers 返回已注册 Driver 名称列表（稳定顺序）。
func (s *Service) Drivers() []string {
	return append([]string(nil), s.order...)
}

// InvalidateProbe 使指定（或全部）Driver 的 Probe 缓存失效。
func (s *Service) InvalidateProbe(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if name == "" {
		s.probes = make(map[string]cachedDriverProbe)
		return
	}
	delete(s.probes, name)
}

func (s *Service) getDriver(name string) Driver {
	if d := s.drivers[name]; d != nil {
		return d
	}
	if !strings.HasPrefix(name, "legacy:") {
		if d := s.drivers["legacy:"+name]; d != nil {
			return d
		}
	}
	return nil
}

func (s *Service) probeDriver(ctx context.Context, d Driver) (ProbeResult, Capabilities) {
	name := d.Name()
	s.mu.Lock()
	if cp, ok := s.probes[name]; ok && time.Since(cp.at) < s.probeTTL {
		s.mu.Unlock()
		return cp.probe, cp.caps
	}
	s.mu.Unlock()

	caps := d.Capabilities(ctx)
	p := d.Probe(ctx)
	if p.Runtime == "" {
		p.Runtime = name
	}
	s.mu.Lock()
	s.probes[name] = cachedDriverProbe{probe: p, caps: caps, at: time.Now()}
	s.mu.Unlock()
	return p, caps
}

func (s *Service) capsOf(ctx context.Context, d Driver) Capabilities {
	// 能力声明是静态/半静态的；Probe 缓存内一并缓存 Capabilities 快照。
	s.mu.Lock()
	if cp, ok := s.probes[d.Name()]; ok && time.Since(cp.at) < s.probeTTL {
		s.mu.Unlock()
		return cp.caps
	}
	s.mu.Unlock()
	return d.Capabilities(ctx)
}

// BucketKeyFor 计算池分桶键：信任域 + 工具镜像 + 有效网络策略（壳池绝不跨信任域混桶）。
func BucketKeyFor(acq AcquireSpec, cfgNetDisabled bool) string {
	return strings.Join([]string{
		acq.TrustDomain,
		acq.Image,
		NetworkPolicyLabel(cfgNetDisabled, acq.NetworkMode, acq.NetworkDisabled),
		acq.RuntimeClass,
	}, "|")
}

func sessionKeyFor(acq AcquireSpec, cfgNetDisabled bool) string {
	// 会话复用只在同一身份、同一信任域、同一镜像与网络策略间发生；PreferredDrivers 影响落点也纳入 key。
	return strings.Join([]string{
		acq.TenantID, acq.SessionID, acq.TrustDomain, acq.Image,
		NetworkPolicyLabel(cfgNetDisabled, acq.NetworkMode, acq.NetworkDisabled),
		strings.Join(acq.PreferredDrivers, ","),
		string(acq.MinIsolation),
	}, "\x00")
}

// Acquire 按能力硬过滤、Probe 可用性与安全回退规则获取实例。
func (s *Service) Acquire(ctx context.Context, raw AcquireSpec) (Instance, error) {
	acq := NormalizeAcquireSpec(raw, s.cfg)
	candidates := CandidateDriverNames(acq, s.cfg, s.order)
	registered := map[string]bool{}
	for _, n := range candidates {
		if d := s.getDriver(n); d != nil {
			registered[d.Name()] = true
		}
	}
	if len(registered) == 0 {
		err := fmt.Errorf("no registered sandbox driver matches candidates %v", candidates)
		return nil, err
	}

	// 按候选顺序保留真实注册名（保持调用方优先级）。
	orderedNames := make([]string, 0, len(candidates))
	for _, n := range candidates {
		if d := s.getDriver(n); d != nil {
			orderedNames = append(orderedNames, d.Name())
		}
	}

	bestRankSoFar := -2
	anyAttempted := false
	bestFallbackFrom := ""
	fallbackReason := ""
	var errs []string
	var lastErr error
	cfgGlobal := CurrentConfig()
	allowUnsafeGlobal := acq.AllowUnsafeFallback || s.cfg.AllowUnsafeFallback || s.allowUnsafeFallbackDefault || cfgGlobal.AllowUnsafeFallback

	for _, name := range orderedNames {
		d := s.drivers[name]
		caps := s.capsOf(ctx, d)
		rank := IsolationRank(caps.IsolationClass)
		// 隔离等级低于已尝试候选时，必须显式 AllowUnsafeFallback（或配置级显式许可且非 RequireIsolation）。
		if anyAttempted && rank < bestRankSoFar {
			if !(allowUnsafeGlobal && !acq.RequireIsolation) && !acq.AllowUnsafeFallback {
				errs = append(errs, fmt.Sprintf("%s skipped: cross-tier fallback from rank %d to %d requires allowUnsafeFallback", name, bestRankSoFar, rank))
				continue
			}
		}
		effAcq := acq
		effAcq.AllowUnsafeFallback = allowUnsafeGlobal
		if err := CheckCapability(effAcq, caps, s.netDisabledDefault); err != nil {
			lastErr = err
			if bestFallbackFrom == "" {
				bestFallbackFrom = name
				fallbackReason = "capability_missing"
			}
			errs = append(errs, name+": "+err.Error())
			if anyAttempted && rank > bestRankSoFar {
				bestRankSoFar = rank
			}
			continue
		}
		// 通过硬过滤后才计入已尝试等级（被硬过滤挡掉的不算已占用隔离下限）。
		if anyAttempted && rank < bestRankSoFar {
			// 上面跨级分支已经拦截未授权降级；若走到这里说明被授权，继续。
		}
		anyAttempted = true
		if rank > bestRankSoFar {
			bestRankSoFar = rank
		}

		p, _ := s.probeDriver(ctx, d)
		if !p.OK {
			lastErr = fmt.Errorf("%s unavailable: %s", name, p.Detail)
			if bestFallbackFrom == "" {
				bestFallbackFrom = name
				fallbackReason = "probe_unavailable"
			}
			errs = append(errs, lastErr.Error())
			continue
		}
		t0 := time.Now()
		inst, err := d.Acquire(ctx, DriverAcquireSpec{
			AcquireSpec: effAcq,
			DriverName:  name,
			BucketKey:   BucketKeyFor(effAcq, s.netDisabledDefault),
		})
		if err != nil || inst == nil {
			if err == nil {
				err = fmt.Errorf("driver returned nil instance")
			}
			lastErr = err
			if bestFallbackFrom == "" {
				bestFallbackFrom = name
				fallbackReason = string(acquireErrorKind(err))
			}
			errs = append(errs, name+": "+err.Error())
			continue
		}
		setupDur := time.Since(t0)
		fbFrom := bestFallbackFrom
		if bestFallbackFrom != "" {
			RecordSandboxMetric(metrics.MSandboxDegradedCount, 1, map[string]string{
				"runtime":       mname(name),
				"fallback_from": mname(fbFrom),
				"reason":        fallbackReason,
			})
		}
		lease := inst.Lease()
		if lease.Epoch == 0 {
			lease.Epoch = 1
		}
		if lease.TrustDomain == "" {
			lease.TrustDomain = effAcq.TrustDomain
		}
		if lease.ExpiresAt.IsZero() {
			lease.ExpiresAt = time.Now().Add(effAcq.LeaseTTL)
		}
		lease.Driver = name
		mi := &managedInstance{
			svc:          s,
			inner:        inst,
			driverName:   name,
			caps:         caps,
			acq:          effAcq,
			lease:        lease,
			setupDur:     setupDur,
			acquirePath:  firstNonEmpty(instStatusAcquirePath(inst), AcquireLegacy),
			fallbackFrom: fbFrom,
			isolation:    caps.IsolationClass,
		}
		mi.status = InstanceStatus{
			ID: inst.ID(), Driver: name, Phase: "Active", Lease: lease,
			AcquirePath: mi.acquirePath, FallbackFrom: fbFrom, TrustDomain: effAcq.TrustDomain,
			IsolationClass: caps.IsolationClass, CreatedAt: time.Now(), LastUsedAt: time.Now(),
		}
		s.mu.Lock()
		s.instances[inst.ID()] = mi
		s.mu.Unlock()
		if s.ledger != nil {
			_ = s.ledger.Put(ctx, LedgerRecord{
				LeaseID: lease.ID, SandboxID: lease.SandboxID, Driver: name, Epoch: lease.Epoch,
				TrustDomain: effAcq.TrustDomain, State: "active", CreatedAt: time.Now(), ExpiresAt: lease.ExpiresAt,
			})
		}
		return mi, nil
	}

	if len(errs) > 6 {
		errs = append(errs[:6], "...")
	}
	detail := strings.Join(errs, "; ")
	if detail == "" {
		detail = "no candidate driver passed capability filter"
	}
	if lastErr != nil {
		return nil, fmt.Errorf("sandbox acquire failed (%s): %w", detail, lastErr)
	}
	return nil, fmt.Errorf("sandbox acquire failed: %s", detail)
}

func instStatusAcquirePath(inst Instance) string {
	type statusGetter interface{ Status() InstanceStatus }
	if sg, ok := inst.(statusGetter); ok {
		return sg.Status().AcquirePath
	}
	return ""
}

// Get 凭实例 ID 与当前有效 lease 恢复本地句柄（校验 epoch 未过期且未释放）。
func (s *Service) Get(ctx context.Context, id string, lease Lease) (Instance, error) {
	s.mu.Lock()
	mi := s.instances[id]
	s.mu.Unlock()
	if mi == nil {
		return nil, fmt.Errorf("%w: %s", ErrInstanceNotFound, id)
	}
	if mi.released.Load() || mi.lease.Epoch != lease.Epoch {
		return nil, fmt.Errorf("%w: instance %s lease mismatch or released", ErrLeaseFenced, id)
	}
	if time.Now().After(mi.lease.ExpiresAt) {
		return nil, fmt.Errorf("%w: instance %s lease expired", ErrLeaseFenced, id)
	}
	return mi, nil
}

// AcquireSpecFromCommandSpec 把旧 CommandSpec 的隔离/网络/身份字段映射到 AcquireSpec。
func AcquireSpecFromCommandSpec(spec CommandSpec, cfg ServiceConfig) AcquireSpec {
	acq := AcquireSpec{
		TenantID:            spec.OwnerID,
		SessionID:           spec.SessionID,
		Purpose:             spec.Purpose,
		TrustDomain:         spec.TrustDomain,
		RequireIsolation:    spec.RequireIsolation,
		AllowUnsafeFallback: spec.AllowUnsafeFallback,
		NetworkMode:         spec.NetworkMode,
		NetworkDisabled:     spec.NetworkDisabled,
		Image:               spec.Image,
		Cwd:                 spec.Cwd,
		Labels:              map[string]string{"purpose": spec.Purpose},
		Resources: ResourceSpec{
			MemoryMB:       spec.Limits.MemoryMaxMB,
			PidsMax:        spec.Limits.PidsMax,
			Timeout:        spec.Limits.Timeout,
			OutputMaxBytes: spec.Limits.OutputMaxBytes,
		},
	}
	// 旧 CPUQuotaPercent 折算为 millicpu（100% = 1000m）。
	if spec.Limits.CPUQuotaPercent > 0 {
		acq.Resources.CPUMillis = int64(spec.Limits.CPUQuotaPercent) * 10
	}
	tvDriver := CurrentConfig().TeamVerification.Driver
	if spec.Purpose == "team-verification" && tvDriver != "" && tvDriver != "legacy" {
		acq.PreferredDrivers = []string{tvDriver}
	}
	return NormalizeAcquireSpec(acq, cfg)
}

// Run 一次性命令兼容入口：Acquire + Exec + Release（并保证释放耗时回填 ReleaseAckMs）。
func (s *Service) Run(ctx context.Context, spec CommandSpec) (*CommandResult, error) {
	acq := AcquireSpecFromCommandSpec(spec, s.cfg)
	return s.ExecSession(ctx, acq, spec)
}

// ExecSession 会话级执行入口：当后端 Capabilities.SessionReuse=true 且 InstanceReuse="lease"
// 且 SessionID 非空时，在会话缓存中复用同一实例多次 Exec；否则每次执行独立 Acquire+Release。
func (s *Service) ExecSession(ctx context.Context, rawAcq AcquireSpec, spec CommandSpec) (*CommandResult, error) {
	acq := NormalizeAcquireSpec(rawAcq, s.cfg)
	reuseSession := acq.SessionID != "" && acq.InstanceReuse != "per_command"
	key := sessionKeyFor(acq, s.netDisabledDefault)

	var mi *managedInstance
	if reuseSession {
		s.mu.Lock()
		s.sweepIdleLocked(time.Now())
		if ent := s.sessions[key]; ent != nil && !ent.inst.released.Load() {
			ent.lastUsed = time.Now()
			mi = ent.inst
		}
		s.mu.Unlock()
	}
	if mi != nil {
		return mi.Exec(ctx, spec)
	}

	got, err := s.Acquire(ctx, acq)
	if err != nil {
		res := resultForAcquireError(spec, err)
		recordRunMetrics(spec.normalized(), res)
		failRuntime := "unknown"
		if cands := CandidateDriverNames(acq, s.cfg, s.order); len(cands) > 0 {
			if d := s.getDriver(cands[0]); d != nil {
				failRuntime = mname(d.Name())
			} else {
				failRuntime = mname(cands[0])
			}
		}
		if res != nil {
			res.Runtime = failRuntime
		}
		RecordSandboxMetric(metrics.MSandboxAcquireCount, 1, map[string]string{
			"runtime": failRuntime, "acquire_path": "none", "result": "error",
		})
		return res, err
	}
	if managed, ok := got.(*managedInstance); ok {
		mi = managed
	}
	if mi != nil && reuseSession && mi.caps.SessionReuse {
		s.mu.Lock()
		if existing := s.sessions[key]; existing != nil && !existing.inst.released.Load() {
			existing.lastUsed = time.Now()
			existingInst := existing.inst
			s.mu.Unlock()
			_, _ = mi.releaseWithAck(context.Background())
			mi = existingInst
			return mi.Exec(ctx, spec)
		}
		s.sessions[key] = &sessionEntry{inst: mi, lastUsed: time.Now()}
		s.mu.Unlock()
		return mi.Exec(ctx, spec)
	}

	// 不支持会话复用的后端（或复用被关闭）：单次执行后立即释放。
	res, execErr := got.Exec(ctx, spec)
	t0 := time.Now()
	relErr := got.Release(context.Background())
	ackMs := float64(time.Since(t0).Microseconds()) / 1000.0
	if res != nil {
		res.ReleaseAckMs = ackMs
	}
	if execErr != nil {
		return res, execErr
	}
	if relErr != nil && res != nil && res.Err == nil {
		res.RuntimeDetail = firstNonEmpty(res.RuntimeDetail, "release warning: "+relErr.Error())
	}
	return res, nil
}

func mname(driverName string) string { return strings.TrimPrefix(driverName, "legacy:") }

// ReleaseIdleSession 主动释放某会话在会话缓存里的实例（会话结束钩子可调用）。
func (s *Service) ReleaseIdleSession(tenantID, sessionID string) {
	prefix := tenantID + "\x00" + sessionID + "\x00"
	var toRelease []*managedInstance
	s.mu.Lock()
	for k, ent := range s.sessions {
		if strings.HasPrefix(k, prefix) {
			toRelease = append(toRelease, ent.inst)
			delete(s.sessions, k)
		}
	}
	s.mu.Unlock()
	for _, mi := range toRelease {
		_, _ = mi.releaseWithAck(context.Background())
	}
}

func (s *Service) sweepIdleLocked(now time.Time) {
	var expired []*managedInstance
	for k, ent := range s.sessions {
		ttl := ent.inst.acq.MaxIdleTTL
		if ttl <= 0 {
			ttl = 60 * time.Second
		}
		if ent.inst.released.Load() || now.Sub(ent.lastUsed) > ttl || now.After(ent.inst.lease.ExpiresAt) {
			delete(s.sessions, k)
			if !ent.inst.released.Load() {
				expired = append(expired, ent.inst)
			}
		}
	}
	if len(expired) > 0 {
		// 异步释放在锁外进行，不阻塞当前 Acquire。
		go func(list []*managedInstance) {
			for _, mi := range list {
				_, _ = mi.releaseWithAck(context.Background())
			}
		}(expired)
	}
}

func resultForAcquireError(spec CommandSpec, err error) *CommandResult {
	fk := acquireErrorKind(err)
	res := &CommandResult{
		ID: spec.ID, Runtime: firstNonEmpty(spec.Runtime, "unavailable"), Purpose: spec.Purpose,
		Cwd: spec.Cwd, Args: append([]string(nil), spec.Args...), ExitCode: -1,
		FailureKind: fk, RuntimeDetail: err.Error(), Err: err,
	}
	return res
}

// Close 释放会话缓存中的所有空闲实例（测试与进程关闭清理用）。
func (s *Service) Close(ctx context.Context) error {
	s.mu.Lock()
	all := make([]*managedInstance, 0, len(s.instances))
	for _, mi := range s.instances {
		all = append(all, mi)
	}
	s.sessions = make(map[string]*sessionEntry)
	s.mu.Unlock()
	var firstErr error
	for _, mi := range all {
		if _, err := mi.releaseWithAck(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if s.ledger != nil {
		_ = s.ledger.Close()
	}
	return firstErr
}

// ProbeAll 返回当前所有注册 Driver 的探测结果（绕过 TTL 缓存强制刷新）。
func (s *Service) ProbeAll(ctx context.Context) []ProbeResult {
	out := make([]ProbeResult, 0, len(s.order))
	for _, name := range s.order {
		s.InvalidateProbe(name)
		p, _ := s.probeDriver(ctx, s.drivers[name])
		out = append(out, p)
	}
	return out
}

// CapabilitiesOf 返回指定 Driver 的当前 Capabilities。
func (s *Service) CapabilitiesOf(ctx context.Context, name string) (Capabilities, bool) {
	d := s.getDriver(name)
	if d == nil {
		return Capabilities{}, false
	}
	return d.Capabilities(ctx), true
}

// ── managedInstance：带 fence、指标与账本联动的实例包装 ──────────────────

type managedInstance struct {
	svc          *Service
	inner        Instance
	driverName   string
	caps         Capabilities
	acq          AcquireSpec
	lease        Lease
	setupDur     time.Duration
	acquirePath  string
	fallbackFrom string
	isolation    IsolationClass
	status       InstanceStatus

	released      atomic.Bool
	releaseMu     sync.Mutex
	lastReleaseMs float64
	execMu        sync.Mutex
	firstExecDone atomic.Bool
}

func (m *managedInstance) ID() string   { return m.inner.ID() }
func (m *managedInstance) Lease() Lease { return m.lease }

// Status 透传底层实例状态（含真实 AcquirePath 与动态 ContainerName），供池命中观测与 bench 使用。
func (m *managedInstance) Status() InstanceStatus {
	if sg, ok := m.inner.(interface{ Status() InstanceStatus }); ok {
		st := sg.Status()
		if st.AcquirePath == "" {
			st.AcquirePath = m.acquirePath
		}
		if st.Driver == "" {
			st.Driver = mname(m.driverName)
		}
		if st.ID == "" {
			st.ID = m.inner.ID()
		}
		return st
	}
	return InstanceStatus{
		ID: m.inner.ID(), Driver: mname(m.driverName), Lease: m.lease,
		AcquirePath: m.acquirePath, FallbackFrom: m.fallbackFrom,
		TrustDomain: m.acq.TrustDomain, IsolationClass: m.isolation,
	}
}

func (m *managedInstance) Exec(ctx context.Context, spec CommandSpec) (*CommandResult, error) {
	if m.released.Load() {
		res := &CommandResult{
			ID: spec.ID, Runtime: m.driverName, DriverName: m.driverName, Purpose: spec.Purpose,
			Cwd: spec.Cwd, Args: append([]string(nil), spec.Args...), ExitCode: -1,
			FailureKind: FailureLeaseFenced, IsolationClass: string(m.isolation), TrustDomain: m.acq.TrustDomain,
			Err: ErrLeaseFenced, RuntimeDetail: "instance lease already released (epoch fenced)",
		}
		res.Err = fmt.Errorf("%w: %v", ErrLeaseFenced, "instance lease already released")
		recordRunMetrics(spec.normalized(), res)
		return res, res.Err
	}
	m.execMu.Lock()
	defer m.execMu.Unlock()
	if m.released.Load() {
		res := &CommandResult{ID: spec.ID, Runtime: m.driverName, DriverName: m.driverName, ExitCode: -1,
			FailureKind: FailureLeaseFenced, Err: ErrLeaseFenced, RuntimeDetail: "fenced before exec"}
		recordRunMetrics(spec.normalized(), res)
		return res, ErrLeaseFenced
	}
	// 串行化同一实例上的命令，避免共享工作目录/env 状态串扰。
	specFirst := m.firstExecDone.CompareAndSwap(false, true)
	execSpec := spec.normalized()
	// 让底层 runner 拿到的 NetworkDisabled 与 CheckCapability / 指标 network_mode 的有效禁网判定一致，
	// 避免全局默认禁网时因旧 bool 字段为 false 导致实际容器未禁网。
	execSpec.NetworkDisabled = EffectiveNetworkDisabled(m.svc.netDisabledDefault, execSpec.NetworkMode, execSpec.NetworkDisabled)
	if m.acq.Purpose != "" && spec.Purpose == "" {
		execSpec.Purpose = m.acq.Purpose
	}
	recordActiveMetric(execSpec, mname(m.driverName), 1)
	defer recordActiveMetric(execSpec, mname(m.driverName), -1)
	execStart := time.Now()
	res, err := m.inner.Exec(ctx, execSpec)
	execWall := time.Since(execStart)
	if res == nil {
		if err == nil {
			err = fmt.Errorf("driver %s Exec returned nil result without error", m.driverName)
		}
		res = &CommandResult{ID: execSpec.ID, ExitCode: -1, FailureKind: FailureSetup, Err: err, RuntimeDetail: err.Error()}
	}
	if res.ID == "" {
		res.ID = execSpec.ID
	}
	if res.Purpose == "" {
		res.Purpose = firstNonEmpty(execSpec.Purpose, "command")
	}
	if res.Runtime == "" {
		res.Runtime = m.driverName
	}
	res.DriverName = m.driverName
	if res.TrustDomain == "" {
		res.TrustDomain = m.acq.TrustDomain
	}
	if res.IsolationClass == "" {
		res.IsolationClass = string(m.isolation)
	}
	if res.AcquirePath == "" {
		res.AcquirePath = m.acquirePath
	}
	if res.FallbackFrom == "" {
		res.FallbackFrom = m.fallbackFrom
	}
	if res.Duration <= 0 {
		res.Duration = execWall
	}
	if res.Err == nil && err != nil {
		res.Err = err
	}
	if specFirst && res.SetupDuration <= 0 {
		// 实例首次执行才把领取耗时并入 setup（后续会话内 Exec 不再重复计领取耗时）。
		res.SetupDuration = m.setupDur
	} else if !specFirst {
		res.SetupDuration = 0
	}
	// 基础设施/启动失败而非命令非零退出时，把 ExitCode 从默认 0 修正为 -1，避免失败显示退出码 0。
	if res.ExitCode == 0 && res.FailureKind != FailureNone && res.FailureKind != FailureProcessFailed {
		res.ExitCode = -1
	}
	if err == nil && res.Err != nil {
		err = res.Err
	}
	if specFirst {
		RecordSandboxMetric(metrics.MSandboxAcquireCount, 1, map[string]string{
			"runtime": mname(res.Runtime), "acquire_path": res.AcquirePath, "result": "ok",
		})
	}
	recordServiceRunMetrics(execSpec, res, m.acq, m.caps, m.svc.netDisabledDefault)
	return res, err
}

func (m *managedInstance) ReadFile(ctx context.Context, path string, w io.Writer) error {
	if m.released.Load() {
		return ErrLeaseFenced
	}
	if w == nil {
		return fmt.Errorf("writer must not be nil")
	}
	return m.inner.ReadFile(ctx, path, w)
}

func (m *managedInstance) WriteFile(ctx context.Context, path string, r io.Reader) error {
	if m.released.Load() {
		return ErrLeaseFenced
	}
	if r == nil {
		return fmt.Errorf("reader must not be nil")
	}
	return m.inner.WriteFile(ctx, path, r)
}

func (m *managedInstance) Release(ctx context.Context) error {
	_, err := m.releaseWithAck(ctx)
	return err
}

func (m *managedInstance) releaseWithAck(ctx context.Context) (float64, error) {
	m.releaseMu.Lock()
	defer m.releaseMu.Unlock()
	if m.released.Load() {
		return m.lastReleaseMs, nil
	}
	// 先置 fence 位：此后新到的 Exec 立即被挡在门外。
	m.released.Store(true)
	t0 := time.Now()
	relCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		relCtx, cancel = context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
	}
	err := m.inner.Release(relCtx)
	ackMs := float64(time.Since(t0).Microseconds()) / 1000.0
	m.lastReleaseMs = ackMs

	labels := map[string]string{
		"runtime": mname(m.driverName), "driver": m.driverName, "acquire_path": m.acquirePath,
		"isolation_class": string(m.isolation), "outcome": "ok",
	}
	if err != nil {
		labels["outcome"] = "error"
		RecordSandboxMetric(metrics.MSandboxCleanupFailedCount, 1, labels)
	}
	RecordSandboxMetric(metrics.MSandboxReleaseAckMs, ackMs, labels)

	m.svc.mu.Lock()
	delete(m.svc.instances, m.inner.ID())
	for k, ent := range m.svc.sessions {
		if ent.inst == m {
			delete(m.svc.sessions, k)
		}
	}
	m.svc.mu.Unlock()

	if m.svc.ledger != nil {
		st := "release_ack"
		detail := ""
		if err != nil {
			st = "failed"
			detail = err.Error()
		}
		_ = m.svc.ledger.UpdateState(context.Background(), m.lease.ID, m.lease.Epoch, st, detail)
	}
	return ackMs, err
}

// ── 进程级默认服务（实例级原子替换，不调用 Configure 重建） ─────────────────

var defaultServiceHolder struct {
	sync.RWMutex
	svc SandboxService
}

// SetDefaultService 原子设置/替换进程级默认 SandboxService（不影响在途 managedInstance 持有的句柄）。
func SetDefaultService(svc SandboxService) {
	defaultServiceHolder.Lock()
	defaultServiceHolder.svc = svc
	defaultServiceHolder.Unlock()
}

// DefaultService 返回当前默认 SandboxService（未装配时返回 nil）。
func DefaultService() SandboxService {
	defaultServiceHolder.RLock()
	defer defaultServiceHolder.RUnlock()
	return defaultServiceHolder.svc
}

// RunThroughService 供 Team 验证、hooks、Coder verify 等入口按灰度开关调用：
// service 非 nil 时走统一契约；为 nil 时回退旧 DefaultManager().Run 兼容行为。
func RunThroughService(ctx context.Context, spec CommandSpec, service SandboxService, preferredDrivers []string, trustDomain string) (*CommandResult, error) {
	if service == nil {
		service = DefaultService()
	}
	if service == nil {
		return DefaultManager().Run(ctx, spec)
	}
	if trustDomain != "" && spec.TrustDomain == "" {
		spec.TrustDomain = trustDomain
	}
	acq := AcquireSpecFromCommandSpec(spec, CurrentConfig().Service)
	if len(preferredDrivers) > 0 {
		acq.PreferredDrivers = preferredDrivers
	}
	if s, ok := service.(*Service); ok {
		return s.ExecSession(ctx, acq, spec)
	}
	return service.Run(ctx, spec)
}

// RunViaDefaultService 供 Bash 在 ToolContext.Sandbox 为 nil 但全局服务已开启时调用（不静默裸跑）。
func RunViaDefaultService(ctx context.Context, spec CommandSpec) (*CommandResult, error) {
	return RunThroughService(ctx, spec, DefaultService(), nil, "")
}

// SortedDriverNames 辅助：按名字排序返回驱动列表快照。
func (s *Service) SortedDriverNames() []string {
	names := append([]string(nil), s.order...)
	sort.Strings(names)
	return names
}
