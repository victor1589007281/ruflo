// Package contracttest 提供 sandbox.Driver 后端无关的契约测试套件与可编程内存 fake。
// 本包只依赖根 pkg/sandbox 与标准库，绝不 import 任何具体子 driver 包。
package contracttest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
)

// RunDriverContractTests 对 factory 产出的 Driver 验证所有后端都必须满足的通用契约不变量。
// 套件本身不直接执行任何真实外部命令（命令执行只发生在工厂产出的 driver/instance 内部，
// 因此测试 fake driver 也必须能在本套件下通过）。
func RunDriverContractTests(t *testing.T, factory func(t *testing.T) sandbox.Driver) {
	t.Helper()

	mustDriver := func(t *testing.T) sandbox.Driver {
		t.Helper()
		d := factory(t)
		if d == nil {
			t.Fatal("factory returned nil Driver")
		}
		return d
	}

	t.Run("NameNonEmptyAndStable", func(t *testing.T) {
		d := mustDriver(t)
		n1, n2 := d.Name(), d.Name()
		if n1 == "" {
			t.Fatal("Driver.Name() must not be empty")
		}
		if n1 != n2 {
			t.Fatalf("Driver.Name() not stable: %q vs %q", n1, n2)
		}
	})

	t.Run("CapabilitiesIsolationClassNonEmpty", func(t *testing.T) {
		d := mustDriver(t)
		caps := d.Capabilities(context.Background())
		if caps.IsolationClass == "" {
			t.Fatal("Capabilities().IsolationClass must not be empty")
		}
	})

	t.Run("ProbeNoPanicAndRuntimeNonEmpty", func(t *testing.T) {
		d := mustDriver(t)
		p := probeNoPanic(t, d)
		if p.Runtime == "" {
			t.Fatal("Probe().Runtime must not be empty")
		}
	})

	t.Run("AcquireLeaseReleaseIdempotent", func(t *testing.T) {
		d := mustDriver(t)
		inst := acquireOK(t, d)
		id1, id2 := inst.ID(), inst.ID()
		if id1 == "" || id1 != id2 {
			t.Fatalf("Instance.ID() must be non-empty and stable, got %q vs %q", id1, id2)
		}
		l1, l2 := inst.Lease(), inst.Lease()
		if l1.ID == "" && l1.SandboxID == "" {
			t.Fatalf("Lease() must identify lease or sandbox: %+v", l1)
		}
		if l1.ID != l2.ID || l1.SandboxID != l2.SandboxID || l1.Epoch != l2.Epoch {
			t.Fatalf("Lease() changed across consecutive calls: %+v vs %+v", l1, l2)
		}
		if err := inst.Release(context.Background()); err != nil {
			t.Fatalf("first Release(ctx) failed: %v", err)
		}
		// 契约要求 Release 幂等：重复调用不 panic 且不返回错误。
		if err := inst.Release(context.Background()); err != nil {
			t.Fatalf("repeated Release(ctx) must be idempotent without error, got: %v", err)
		}
	})

	t.Run("ExecAfterReleaseLeaseFenced", func(t *testing.T) {
		d := mustDriver(t)
		inst := acquireOK(t, d)
		if err := inst.Release(context.Background()); err != nil {
			t.Fatalf("Release failed before fence check: %v", err)
		}
		res, err := inst.Exec(context.Background(), sandbox.CommandSpec{Args: []string{"true"}, Purpose: "contract-test"})
		// 契约要求已释放租约被 fence：FailureKind 为 sandbox_lease_fenced 或错误包装 ErrLeaseFenced，
		// 满足其一即可（兼容不同后端的错误返回习惯）。
		kindFenced := res != nil && res.FailureKind == sandbox.FailureLeaseFenced
		errFenced := errors.Is(err, sandbox.ErrLeaseFenced)
		if !kindFenced && !errFenced {
			t.Fatalf("Exec after Release must be lease-fenced (FailureKind=%q err=%v), want FailureLeaseFenced or ErrLeaseFenced", failureKindOf(res), err)
		}
	})

	t.Run("ConcurrentCapabilitiesProbeInspectRaceFree", func(t *testing.T) {
		d := mustDriver(t)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						t.Errorf("concurrent read op panicked (goroutine %d): %v", g, r)
					}
				}()
				for i := 0; i < 10; i++ {
					caps := d.Capabilities(ctx)
					if caps.IsolationClass == "" {
						t.Errorf("empty IsolationClass under concurrency")
					}
					_ = d.Probe(ctx)
					// Inspect 对不存在或 legacy 无注册表的实例允许返回错误，但不允许 panic 或数据竞争。
					_, _ = d.Inspect(ctx, fmt.Sprintf("contract-nonexistent-%d-%d", g, i))
				}
			}(g)
		}
		wg.Wait()
	})
}

func failureKindOf(res *sandbox.CommandResult) sandbox.FailureKind {
	if res == nil {
		return sandbox.FailureNone
	}
	return res.FailureKind
}

func probeNoPanic(t *testing.T, d sandbox.Driver) (p sandbox.ProbeResult) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("Probe panicked: %v", r)
		}
	}()
	return d.Probe(context.Background())
}

func acquireOK(t *testing.T, d sandbox.Driver) sandbox.Instance {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	inst, err := d.Acquire(ctx, sandbox.DriverAcquireSpec{
		AcquireSpec: sandbox.AcquireSpec{
			TrustDomain: sandbox.TrustDomainTeam,
			Purpose:     "contract-test",
			LeaseTTL:    5 * time.Minute,
		},
		DriverName: d.Name(),
	})
	if err != nil || inst == nil {
		t.Fatalf("Acquire failed for contract driver %s: inst=%v err=%v", d.Name(), inst, err)
	}
	return inst
}

// FakeDriver 是可编程的内存 Driver fake，供契约自测、集成测试与上层路由单测复用。
// 所有计数与内部实例表均有锁保护，零值可直接使用（字段缺省时取合理默认）。
type FakeDriver struct {
	DriverName  string
	Caps        sandbox.Capabilities
	ProbeRes    sandbox.ProbeResult
	ExecFunc    func(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error)
	AcquireFunc func(ctx context.Context, spec sandbox.DriverAcquireSpec) (sandbox.Instance, error)
	AcquireErr  error
	AcquirePath string
	InspectErr  error

	mu           sync.Mutex
	acquireCalls int
	execCalls    int
	releaseCalls int
	probeCalls   int
	lastAcquire  sandbox.DriverAcquireSpec
	lastExec     sandbox.CommandSpec
	instances    map[string]*FakeInstance
}

var _ sandbox.Driver = (*FakeDriver)(nil)

// NewFakeDriver 构造带默认容器隔离能力与可用 Probe 的 FakeDriver。
func NewFakeDriver() *FakeDriver {
	return &FakeDriver{
		DriverName:  "fake",
		Caps:        sandbox.Capabilities{IsolationClass: sandbox.IsolationContainer, NetworkModes: []string{"inherit", "none"}},
		ProbeRes:    sandbox.ProbeResult{OK: true},
		AcquirePath: sandbox.AcquireNewPod,
	}
}

func (d *FakeDriver) Name() string {
	if d.DriverName != "" {
		return d.DriverName
	}
	return "fake"
}

func (d *FakeDriver) Capabilities(ctx context.Context) sandbox.Capabilities {
	caps := d.Caps
	if caps.IsolationClass == "" {
		caps.IsolationClass = sandbox.IsolationContainer
	}
	return caps
}

func (d *FakeDriver) Probe(ctx context.Context) sandbox.ProbeResult {
	d.mu.Lock()
	d.probeCalls++
	d.mu.Unlock()
	p := d.ProbeRes
	if p == (sandbox.ProbeResult{}) {
		p.OK = true
	}
	if p.Runtime == "" {
		p.Runtime = d.Name()
	}
	return p
}

func (d *FakeDriver) Acquire(ctx context.Context, spec sandbox.DriverAcquireSpec) (sandbox.Instance, error) {
	d.mu.Lock()
	d.acquireCalls++
	seq := d.acquireCalls
	d.lastAcquire = spec
	acqErr := d.AcquireErr
	acqFn := d.AcquireFunc
	if d.instances == nil {
		d.instances = make(map[string]*FakeInstance)
	}
	d.mu.Unlock()

	if acqErr != nil {
		return nil, acqErr
	}
	if acqFn != nil {
		return acqFn(ctx, spec)
	}

	ttl := spec.LeaseTTL
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	now := time.Now()
	id := fmt.Sprintf("%s-inst-%d", d.Name(), seq)
	lease := sandbox.Lease{
		ID:          fmt.Sprintf("%s-lease-%d", d.Name(), seq),
		SandboxID:   id,
		Epoch:       1,
		ExpiresAt:   now.Add(ttl),
		TrustDomain: spec.TrustDomain,
		Driver:      d.Name(),
		SessionID:   spec.SessionID,
	}
	if lease.TrustDomain == "" {
		lease.TrustDomain = sandbox.TrustDomainTeam
	}
	acqPath := d.AcquirePath
	if acqPath == "" {
		acqPath = sandbox.AcquireNewPod
	}
	inst := &FakeInstance{
		InstanceID:  id,
		LeaseData:   lease,
		AcquirePath: acqPath,
		driver:      d,
		createdAt:   now,
	}
	d.mu.Lock()
	if d.instances == nil {
		d.instances = make(map[string]*FakeInstance)
	}
	d.instances[id] = inst
	d.mu.Unlock()
	return inst, nil
}

// Inspect 返回已知实例状态或 ErrInstanceNotFound；InspectErr 非空时原样注入失败。
func (d *FakeDriver) Inspect(ctx context.Context, id string) (sandbox.InstanceStatus, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.InspectErr != nil {
		return sandbox.InstanceStatus{}, d.InspectErr
	}
	if inst, ok := d.instances[id]; ok {
		return inst.Status(), nil
	}
	return sandbox.InstanceStatus{}, fmt.Errorf("%w: %s", sandbox.ErrInstanceNotFound, id)
}

func (d *FakeDriver) Destroy(ctx context.Context, id string, reason string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.instances, id)
	return nil
}

// 计数与最近调用读取方法（并发安全）。

func (d *FakeDriver) AcquireCount() int { d.mu.Lock(); defer d.mu.Unlock(); return d.acquireCalls }
func (d *FakeDriver) ExecCount() int    { d.mu.Lock(); defer d.mu.Unlock(); return d.execCalls }
func (d *FakeDriver) ReleaseCount() int { d.mu.Lock(); defer d.mu.Unlock(); return d.releaseCalls }
func (d *FakeDriver) ProbeCount() int   { d.mu.Lock(); defer d.mu.Unlock(); return d.probeCalls }

func (d *FakeDriver) LastAcquireSpec() sandbox.DriverAcquireSpec {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastAcquire
}

func (d *FakeDriver) LastExecSpec() sandbox.CommandSpec {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastExec
}

// FakeInstance 是内存 Instance fake，实现 sandbox.Instance 与 Status() sandbox.InstanceStatus。
type FakeInstance struct {
	InstanceID  string
	LeaseData   sandbox.Lease
	AcquirePath string
	ExecFunc    func(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error)
	ReleaseErr  error

	driver      *FakeDriver
	createdAt   time.Time
	mu          sync.Mutex
	released    bool
	execCalls   int
	releaseCall int
}

var _ sandbox.Instance = (*FakeInstance)(nil)

// NewFakeInstance 构造独立可用的 FakeInstance（不依赖 FakeDriver 也可单独使用）。
func NewFakeInstance(id string) *FakeInstance {
	now := time.Now()
	return &FakeInstance{
		InstanceID:  id,
		AcquirePath: sandbox.AcquireLegacy,
		createdAt:   now,
		LeaseData: sandbox.Lease{
			ID: id + "-lease", SandboxID: id, Epoch: 1,
			ExpiresAt: now.Add(10 * time.Minute), Driver: "fake",
		},
	}
}

func (in *FakeInstance) ID() string {
	if in.InstanceID != "" {
		return in.InstanceID
	}
	return "fake-instance"
}

func (in *FakeInstance) Lease() sandbox.Lease {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.LeaseData
}

func (in *FakeInstance) Status() sandbox.InstanceStatus {
	in.mu.Lock()
	rel := in.released
	lease := in.LeaseData
	path := in.AcquirePath
	created := in.createdAt
	in.mu.Unlock()
	phase := "Active"
	if rel {
		phase = "Terminated"
	}
	if created.IsZero() {
		created = time.Now()
	}
	return sandbox.InstanceStatus{
		ID: in.ID(), Driver: lease.Driver, Phase: phase, Lease: lease,
		AcquirePath: path, TrustDomain: lease.TrustDomain,
		CreatedAt: created, LastUsedAt: time.Now(),
	}
}

func (in *FakeInstance) Exec(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error) {
	in.mu.Lock()
	if in.released {
		in.mu.Unlock()
		return &sandbox.CommandResult{
			ID: spec.ID, Runtime: "fake", ExitCode: -1,
			FailureKind: sandbox.FailureLeaseFenced, Err: sandbox.ErrLeaseFenced,
			RuntimeDetail: "instance released",
		}, sandbox.ErrLeaseFenced
	}
	in.execCalls++
	execFn := in.ExecFunc
	d := in.driver
	in.mu.Unlock()

	if d != nil {
		d.mu.Lock()
		d.execCalls++
		d.lastExec = spec
		if execFn == nil {
			execFn = d.ExecFunc
		}
		d.mu.Unlock()
	}
	if execFn != nil {
		return execFn(ctx, spec)
	}
	return &sandbox.CommandResult{
		ID: spec.ID, Runtime: "fake", ExitCode: 0,
		StdoutPreview: "fake-ok", CombinedPreview: "fake-ok",
	}, nil
}

func (in *FakeInstance) ReadFile(ctx context.Context, path string, w io.Writer) error {
	if w == nil {
		return fmt.Errorf("writer must not be nil")
	}
	return nil
}

func (in *FakeInstance) WriteFile(ctx context.Context, path string, r io.Reader) error {
	if r == nil {
		return fmt.Errorf("reader must not be nil")
	}
	return nil
}

func (in *FakeInstance) Release(ctx context.Context) error {
	in.mu.Lock()
	if in.released {
		in.mu.Unlock()
		return nil
	}
	in.released = true
	in.releaseCall++
	relErr := in.ReleaseErr
	d := in.driver
	in.mu.Unlock()

	if d != nil {
		d.mu.Lock()
		d.releaseCalls++
		d.mu.Unlock()
	}
	return relErr
}
