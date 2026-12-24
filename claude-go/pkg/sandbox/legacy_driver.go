package sandbox

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"
)

// LegacyRunnerDriver 把现有 native-cgroupv2 / docker / k8s / process-unsafe Runner 包装为 Driver，
// 使所有后端纳入同一 SandboxService 契约与同一套质量指标口径（不改动旧 Runner 行为）。
type LegacyRunnerDriver struct {
	Runner Runner
	caps   Capabilities
}

// NewLegacyRunnerDriver 构造包装器；caps 必须如实反映该 Runner 实际执行的隔离与资源约束。
func NewLegacyRunnerDriver(r Runner, caps Capabilities) *LegacyRunnerDriver {
	return &LegacyRunnerDriver{Runner: r, caps: caps}
}

func (d *LegacyRunnerDriver) Name() string { return "legacy:" + d.Runner.Name() }

func (d *LegacyRunnerDriver) Probe(ctx context.Context) ProbeResult {
	p := d.Runner.Probe(ctx)
	if p.Runtime == "" {
		p.Runtime = d.Runner.Name()
	}
	return p
}

func (d *LegacyRunnerDriver) Capabilities(ctx context.Context) Capabilities {
	return d.caps
}

func (d *LegacyRunnerDriver) Acquire(ctx context.Context, spec DriverAcquireSpec) (Instance, error) {
	if spec.DriverName == "" {
		spec.DriverName = d.Name()
	}
	lease := Lease{
		ID:          newID(),
		SandboxID:   d.Runner.Name() + "-" + newID(),
		Epoch:       1,
		ExpiresAt:   time.Now().Add(spec.LeaseTTL),
		TrustDomain: spec.TrustDomain,
		Driver:      d.Name(),
		SessionID:   spec.SessionID,
	}
	return &legacyInstance{
		runner:     d.Runner,
		driverName: d.Name(),
		caps:       d.caps,
		spec:       spec,
		lease:      lease,
		instanceID: lease.SandboxID,
		isolation:  d.caps.IsolationClass,
		createdAt:  time.Now(),
	}, nil
}

func (d *LegacyRunnerDriver) Inspect(ctx context.Context, id string) (InstanceStatus, error) {
	return InstanceStatus{}, fmt.Errorf("%w: legacy driver %s has no server-side instance registry for %s", ErrInstanceNotFound, d.Name(), id)
}

func (d *LegacyRunnerDriver) Destroy(ctx context.Context, id string, reason string) error {
	return nil
}

type legacyInstance struct {
	runner     Runner
	driverName string
	caps       Capabilities
	spec       DriverAcquireSpec
	lease      Lease
	instanceID string
	isolation  IsolationClass
	createdAt  time.Time

	mu       sync.Mutex
	released bool
}

func (li *legacyInstance) ID() string   { return li.instanceID }
func (li *legacyInstance) Lease() Lease { return li.lease }

// Status 供 managedInstance 读取实际领取路径与网络隔离等级。
func (li *legacyInstance) Status() InstanceStatus {
	return InstanceStatus{
		ID: li.instanceID, Driver: li.driverName, Phase: "Active", Lease: li.lease,
		AcquirePath: AcquireLegacy, TrustDomain: li.spec.TrustDomain, IsolationClass: li.isolation,
		CreatedAt: li.createdAt, LastUsedAt: time.Now(),
	}
}

func (li *legacyInstance) Exec(ctx context.Context, spec CommandSpec) (*CommandResult, error) {
	li.mu.Lock()
	rel := li.released
	li.mu.Unlock()
	if rel {
		return &CommandResult{
			ID: spec.ID, Runtime: li.runner.Name(), DriverName: li.driverName, ExitCode: -1,
			FailureKind: FailureLeaseFenced, Err: ErrLeaseFenced,
			IsolationClass: string(li.isolation), TrustDomain: li.spec.TrustDomain,
		}, ErrLeaseFenced
	}
	// 直接调底层 Runner.Run（不经 Manager.Run，避免重复记录 run 指标；由外层 Service 统一记一次）。
	res, err := li.runner.Run(ctx, spec)
	if res != nil {
		res.DriverName = li.runner.Name()
		res.IsolationClass = string(li.isolation)
		if res.TrustDomain == "" {
			res.TrustDomain = li.spec.TrustDomain
		}
	}
	return res, err
}

func (li *legacyInstance) ReadFile(ctx context.Context, path string, w io.Writer) error {
	return fmt.Errorf("%w: legacy runner %s has no sandbox file API", ErrCapabilityMissing, li.runner.Name())
}

func (li *legacyInstance) WriteFile(ctx context.Context, path string, r io.Reader) error {
	return fmt.Errorf("%w: legacy runner %s has no sandbox file API", ErrCapabilityMissing, li.runner.Name())
}

func (li *legacyInstance) Release(ctx context.Context) error {
	li.mu.Lock()
	if li.released {
		li.mu.Unlock()
		return nil
	}
	li.released = true
	li.mu.Unlock()

	// 旧 Runner 的一次性清理发生在每次 Run 内部（docker rm -f / cgroup 清理 / 本地进程回收），
	// Release 仅做本地 fence；同步释放完成即代表可再次使用，如实上报 release-sync 口径。
	start := time.Now()
	RecordSandboxMetric("sandbox_slot_recyclable_ms", 0, map[string]string{
		"runtime": li.runner.Name(), "driver": li.driverName,
		"basis": "release-sync", "outcome": "ok", "acquire_path": AcquireLegacy,
	})
	_ = start
	return nil
}

// NewDefaultLegacyDrivers 用 Manager 内部的四个 Runner 构造 LegacyRunnerDriver 集合。
// 能力声明严格对齐源码实际执行逻辑（例如 native-cgroupv2 不做网络命名空间隔离，NetworkModes 只含 inherit）。
func NewDefaultLegacyDrivers(m *Manager) []Driver {
	if m == nil {
		m = DefaultManager()
	}
	return []Driver{
		NewLegacyRunnerDriver(m.native, Capabilities{
			IsolationClass: IsolationCgroup, ExecTransport: "local",
			WorkspaceModes: []string{WorkspaceLocal, WorkspaceNone}, NetworkModes: []string{"inherit"},
			SessionReuse: false, CanMemory: true, CanCPU: true, CanPids: true,
		}),
		NewLegacyRunnerDriver(m.docker, Capabilities{
			IsolationClass: IsolationContainer, ExecTransport: "docker-cli",
			WorkspaceModes: []string{WorkspaceLocal, WorkspaceNone}, NetworkModes: []string{"inherit", "none"},
			SessionReuse: false, CanMemory: true, CanCPU: true, CanPids: true,
		}),
		NewLegacyRunnerDriver(m.k8s, Capabilities{
			IsolationClass: IsolationContainer, ExecTransport: "k8s-job-logs",
			WorkspaceModes: []string{WorkspaceEmptyDir, WorkspacePVC, WorkspaceNone}, NetworkModes: []string{"inherit", "none"},
			SessionReuse: false, CanMemory: true, CanCPU: true, CanPids: false,
		}),
		NewLegacyRunnerDriver(m.process, Capabilities{
			IsolationClass: IsolationProcess, ExecTransport: "local",
			WorkspaceModes: []string{WorkspaceLocal, WorkspaceNone}, NetworkModes: []string{"inherit"},
			SessionReuse: false, CanMemory: false, CanCPU: false, CanPids: false,
		}),
	}
}
