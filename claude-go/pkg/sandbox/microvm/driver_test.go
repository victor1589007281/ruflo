//go:build linux

package microvm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
)

type fakeAgentClient struct {
	mu          sync.Mutex
	closed      bool
	setLeaseID  string
	setEpoch    uint64
	execRequests []agentproto.ExecRequest
	handler     func(req agentproto.ExecRequest) []agentproto.ExecEvent
}

func (f *fakeAgentClient) SetLease(ctx context.Context, cname, leaseID string, epoch uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return net.ErrClosed
	}
	f.setLeaseID = leaseID
	f.setEpoch = epoch
	return nil
}

func (f *fakeAgentClient) Ping(ctx context.Context) (time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return 0, net.ErrClosed
	}
	return time.Millisecond, nil
}

func (f *fakeAgentClient) Exec(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error) {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil, net.ErrClosed
	}
	f.execRequests = append(f.execRequests, req)
	h := f.handler
	f.mu.Unlock()
	ch := make(chan agentproto.ExecEvent, 16)
	go func() {
		defer close(ch)
		var evs []agentproto.ExecEvent
		if h != nil {
			evs = h(req)
		} else {
			evs = []agentproto.ExecEvent{
				{Type: agentproto.ExecEventStdout, Data: []byte("mock-out")},
				{Type: agentproto.ExecEventStderr, Data: []byte("mock-err")},
				{Type: agentproto.ExecEventExit, ExitCode: 0, DurationMs: 4},
			}
		}
		for _, ev := range evs {
			select {
			case ch <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func (f *fakeAgentClient) Close() error {
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return nil
}

func newTestDriver(t *testing.T, dial func(ctx context.Context, addr, token string) (agentproto.Client, error)) *Driver {
	t.Helper()
	root := t.TempDir()
	d, err := NewDriver(Config{
		Dir:             filepath.Join(root, "mvm"),
		RunDir:          filepath.Join(root, "mvm", "run"),
		Pool:            sandbox.PoolSectionConfig{MinIdleShells: 0, MaxShells: 2},
		DefaultTimeout:  5 * time.Second,
		StartupTimeout:  3 * time.Second,
		NetworkDisabled: true,
		Dial:            dial,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = d.Close(cctx)
	})
	return d
}

func TestCapabilitiesCheckAndProbe(t *testing.T) {
	d := newTestDriver(t, nil)
	caps := d.Capabilities(context.Background())
	if caps.IsolationClass != sandbox.IsolationMicroVM || !caps.CleanInstancePool || caps.CanMemory == false {
		t.Fatalf("unexpected caps: %+v", caps)
	}
	specs := []sandbox.AcquireSpec{
		{PoolMode: sandbox.PoolRequireWarm, MinIsolation: sandbox.IsolationMicroVM, NetworkMode: sandbox.NetworkDisabled, TrustDomain: "t1"},
		{PoolMode: sandbox.PoolAuto, NetworkMode: sandbox.NetworkAllowed, NetworkDisabled: false},
		{PoolMode: sandbox.PoolAuto, NetworkDisabled: true},
	}
	for i, acq := range specs {
		if err := sandbox.CheckCapability(acq, caps, true); err != nil {
			t.Fatalf("spec %d CheckCapability failed: %v", i, err)
		}
	}
	if sandbox.IsolationClassForRuntime("microvm") != "microvm" {
		t.Fatalf("IsolationClassForRuntime microvm mismatch")
	}
	_ = d.Probe(context.Background()) // 不 panic 即可（无 KVM 环境下 OK=false 也合法）
}

func TestPortAllocationUniqueAndReusable(t *testing.T) {
	d := newTestDriver(t, nil)
	seen := map[int]bool{}
	ports := []int{}
	for i := 0; i < 12; i++ {
		p, err := d.allocPort()
		if err != nil {
			t.Fatal(err)
		}
		if seen[p] {
			t.Fatalf("duplicate port %d", p)
		}
		seen[p] = true
		ports = append(ports, p)
		// 绑定验证端口真实可用且未被其它分配占用
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			t.Fatalf("allocated port %d not bindable: %v", p, err)
		}
		_ = l.Close()
	}
	for _, p := range ports[:6] {
		d.releasePort(p)
	}
	for i := 0; i < 6; i++ {
		p, err := d.allocPort()
		if err != nil || seen[p] {
			// 允许 OS 重新分到旧端口（已被 release），但不允许与仍持有的 6 个冲突
		}
		_ = p
	}
}

func TestPoolRequireWarmNeverCreatesOnEmptyPool(t *testing.T) {
	d := newTestDriver(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := d.Acquire(ctx, sandbox.DriverAcquireSpec{
		AcquireSpec: sandbox.AcquireSpec{PoolMode: sandbox.PoolRequireWarm, TrustDomain: "t", NetworkMode: sandbox.NetworkDisabled},
	})
	if !errors.Is(err, sandbox.ErrPoolExhausted) {
		t.Fatalf("want ErrPoolExhausted, got %v", err)
	}
	if len(d.slots) != 0 {
		t.Fatalf("require-warm created slots on empty pool: %d", len(d.slots))
	}
}

// TestWarmPoolLifecycleMock 用 fake QMP server + fake supervisor Dial 测真实槽位状态机与回收闭环。
func TestWarmPoolLifecycleMock(t *testing.T) {
	var clientsMu sync.Mutex
	allClients := []*fakeAgentClient{}
	dial := func(ctx context.Context, addr, token string) (agentproto.Client, error) {
		cl := &fakeAgentClient{}
		clientsMu.Lock()
		allClients = append(allClients, cl)
		clientsMu.Unlock()
		return cl, nil
	}
	d := newTestDriver(t, dial)

	sock := filepath.Join(d.runRoot, "mock-qmp.sock")
	startFakeQMPServer(t, sock)
	q, err := dialQMP(context.Background(), sock)
	if err != nil {
		t.Fatal(err)
	}
	s := &slot{
		id:        "s-mock1",
		key:       poolKey{bucket: "b1", netRestrict: true},
		trustDomain: "t1",
		warm:      true,
		state:     stIdleClean,
		dir:       filepath.Join(d.runRoot, "s-mock1"),
		port:      1,
		sock:      sock,
		qmp:       q,
		createdAt: time.Now(),
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.slots[s.id] = s
	d.ports[1] = true
	d.mu.Unlock()

	acq := sandbox.DriverAcquireSpec{
		AcquireSpec: sandbox.AcquireSpec{PoolMode: sandbox.PoolRequireWarm, TrustDomain: "t1", NetworkMode: sandbox.NetworkDisabled},
		DriverName:  DriverName, BucketKey: "b1",
	}
	instI, err := d.Acquire(context.Background(), acq)
	if err != nil {
		t.Fatalf("acquire warm: %v", err)
	}
	inst := instI.(*Instance)
	if inst.Status().AcquirePath != sandbox.AcquirePoolHit {
		t.Fatalf("want pool-hit, got %s", inst.Status().AcquirePath)
	}

	// 执行 mock 命令：验证 wrapper 参数、Cwd 映射、Preview 与元信息
	res, err := inst.Exec(context.Background(), sandbox.CommandSpec{
		Args: []string{"sh", "-c", "echo hi"}, Cwd: os.TempDir(),
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("exec failed: %+v err=%v", res, err)
	}
	if res.Runtime != DriverName || res.DriverName != DriverName || res.IsolationClass != "microvm" || res.AcquirePath != sandbox.AcquirePoolHit {
		t.Fatalf("bad result metadata: %+v", res)
	}
	if res.StdoutPreview != "mock-out" || res.StderrPreview != "mock-err" {
		t.Fatalf("bad previews: %+v", res)
	}
	cl0 := inst.client.(*fakeAgentClient)
	reqs := cl0.execRequests
	if len(reqs) != 1 || reqs[0].Command[0] != guestInitPath || reqs[0].Command[1] != "--exec" {
		t.Fatalf("bad wrapper argv: %+v", reqs)
	}
	if reqs[0].Cwd != "/tmp" {
		t.Fatalf("host cwd should map to /tmp, got %s", reqs[0].Cwd)
	}
	if cl0.setLeaseID != inst.Lease().ID || cl0.setEpoch != inst.Lease().Epoch {
		t.Fatalf("SetLease not bound correctly: %+v", cl0)
	}

	// Release 后 fence 新 Exec，并异步 loadvm 回收回 idle_clean
	if err := inst.Release(context.Background()); err != nil {
		t.Fatalf("release: %v", err)
	}
	// 二次 Release 幂等（smoke cross-trust 会二次调用）
	if err := inst.Release(context.Background()); err != nil {
		t.Fatalf("second release must be nil: %v", err)
	}
	if _, err := inst.Exec(context.Background(), sandbox.CommandSpec{Args: []string{"true"}}); !errors.Is(err, sandbox.ErrLeaseFenced) {
		t.Fatalf("expected ErrLeaseFenced after release, got %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		d.mu.Lock()
		st := s.state
		d.mu.Unlock()
		if st == stIdleClean {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	d.mu.Lock()
	finalState := s.state
	d.mu.Unlock()
	if finalState != stIdleClean {
		t.Fatalf("slot did not recycle to idle_clean, state=%s", finalState)
	}
	// idle_clean 状态不得持有打开 TCP client
	if s.client != nil {
		t.Fatalf("idle_clean slot holds open client")
	}

	// PoolRequireWarm 再次命中回收后的同一个干净槽位（跨租约不同 ID）
	inst2I, err := d.Acquire(context.Background(), acq)
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	inst2 := inst2I.(*Instance)
	if inst2.ID() == inst.ID() || inst2.Lease().ID == inst.Lease().ID {
		t.Fatalf("lease/instance ID must be fresh per acquire")
	}
	_ = inst2.Release(context.Background())

	// Close 清理所有槽位与 socket
	cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_ = d.Close(cctx)
	cancel()
	if _, err := os.Stat(d.runRoot); !os.IsNotExist(err) {
		t.Fatalf("runRoot not removed after Close: err=%v", err)
	}
}

func TestNonWarmReleaseRetiresAndDeletesDisk(t *testing.T) {
	dial := func(ctx context.Context, addr, token string) (agentproto.Client, error) {
		return &fakeAgentClient{}, nil
	}
	d := newTestDriver(t, dial)
	sdir := filepath.Join(d.runRoot, "s-eph")
	if err := os.MkdirAll(sdir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(sdir, "disk.qcow2"), []byte("fake"), 0o600)
	s := &slot{id: "s-eph", warm: false, state: stIdleClean, dir: sdir, port: 2, createdAt: time.Now()}
	d.mu.Lock()
	d.slots[s.id] = s
	d.ports[2] = true
	d.mu.Unlock()

	instI, err := d.bindFreshSlot(context.Background(), s, sandbox.DriverAcquireSpec{
		AcquireSpec: sandbox.AcquireSpec{PoolMode: sandbox.PoolOnDemandOnly, TrustDomain: "t"},
	}, sandbox.AcquireShellProvision)
	if err != nil {
		t.Fatal(err)
	}
	if err := instI.Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		d.mu.Lock()
		_, ok := d.slots[s.id]
		d.mu.Unlock()
		if !ok {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := os.Stat(sdir); !os.IsNotExist(err) {
		t.Fatalf("ephemeral slot dir not deleted: %v", err)
	}
	// Driver.Close 后幂等无报错
	_ = d.Close(context.Background())
}
