package k8sshell

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
)

func newTestDriver(t *testing.T, fk *fakeKube, fd *fakeDialer, mut func(*Config)) *Driver {
	t.Helper()
	// 默认关闭指标落盘，防止非指标用例写进程级全局 metrics collector 目录；指标用例自行开启到独立 TempDir。
	sandbox.Configure(sandbox.Config{
		StateDir:       t.TempDir(),
		MetricsEnabled: boolPtr(false),
	})
	t.Cleanup(sandbox.ResetConfigForTest)

	cfg := Config{
		API:             fk,
		Dial:            fd.dial,
		Namespace:       fk.ns,
		Image:           "registry.local/sbx-worker:1",
		SupervisorImage: "registry.local/sbx-sup:1",
		StartupTimeout:  4 * time.Second,
		DefaultTimeout:  3 * time.Second,
		Pool: sandbox.PoolSectionConfig{
			MinIdleShells:        0,
			MaxShells:            8,
			ReplenishConcurrency: 2,
		},
	}
	if mut != nil {
		mut(&cfg)
	}
	d, err := NewDriver(cfg)
	if err != nil {
		t.Fatalf("NewDriver: %v", err)
	}
	d.pollInterval = 5 * time.Millisecond
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if cerr := d.Close(ctx); cerr != nil {
			t.Errorf("Close driver: %v", cerr)
		}
	})
	return d
}

func poolAcquireSpec(td string) sandbox.DriverAcquireSpec {
	return sandbox.DriverAcquireSpec{
		AcquireSpec: sandbox.AcquireSpec{
			TrustDomain: td,
			PoolMode:    sandbox.PoolAuto,
		},
	}
}

func sumShellState(d *Driver, state string) int {
	sum := 0
	for _, c := range d.PoolSnapshot() {
		if c.State == state {
			sum += c.Count
		}
	}
	return sum
}

func waitUntil(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return cond()
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func mustExecOK(t *testing.T, ctx context.Context, inst sandbox.Instance, args ...string) *sandbox.CommandResult {
	t.Helper()
	res, err := inst.Exec(ctx, sandbox.CommandSpec{Args: args})
	if err != nil {
		t.Fatalf("Exec(%v) unexpected err: %v (kind=%s, detail=%s)", args, err, res.FailureKind, res.RuntimeDetail)
	}
	if res.FailureKind != sandbox.FailureNone || res.ExitCode != 0 || res.Err != nil {
		t.Fatalf("Exec(%v) not clean success: exit=%d kind=%s err=%v", args, res.ExitCode, res.FailureKind, res.Err)
	}
	return res
}

func testDriverAcquire(td, image string, mode sandbox.PoolMode) sandbox.DriverAcquireSpec {
	return sandbox.DriverAcquireSpec{
		AcquireSpec: sandbox.AcquireSpec{
			TrustDomain: td,
			Image:       image,
			PoolMode:    mode,
		},
	}
}

// collectAllTokens 汇总所有出现过的 token（用于泄露断言，只返回布尔不打印 token 本身）。
func containsToken(raw string, tokens []string) bool {
	for _, tk := range tokens {
		if len(tk) >= 16 && strings.Contains(raw, tk) {
			return true
		}
	}
	return false
}

type concurrentSet struct {
	mu    sync.Mutex
	items map[string]int
}

func newConcurrentSet() *concurrentSet {
	return &concurrentSet{items: make(map[string]int)}
}

func (s *concurrentSet) add(k string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items[k] > 0 {
		return false
	}
	s.items[k]++
	return true
}

func (s *concurrentSet) remove(k string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.items, k)
}

func (s *concurrentSet) size() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.items)
}

func isPoolExhausted(err error) bool {
	return errors.Is(err, sandbox.ErrPoolExhausted)
}

// instStatus 通过非接口内置的 Status() 扩展方法读取状态，与外层 instStatusAcquirePath 的读取方式一致。
func instStatus(inst sandbox.Instance) sandbox.InstanceStatus {
	s, ok := inst.(interface{ Status() sandbox.InstanceStatus })
	if !ok {
		panic("instance missing Status() sandbox.InstanceStatus extension method")
	}
	return s.Status()
}
