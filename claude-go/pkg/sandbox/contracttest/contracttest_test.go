package contracttest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
)

// stubRunner 是不产生任何真实子进程的 sandbox.Runner 桩实现。
type stubRunner struct{ name string }

func (r *stubRunner) Name() string { return r.name }
func (r *stubRunner) Probe(ctx context.Context) sandbox.ProbeResult {
	return sandbox.ProbeResult{Runtime: r.name, OK: true}
}
func (r *stubRunner) Run(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error) {
	return &sandbox.CommandResult{ID: spec.ID, Runtime: r.name, ExitCode: 0, StdoutPreview: "stub"}, nil
}

func TestContractSuiteWithLegacyRunnerDriver(t *testing.T) {
	RunDriverContractTests(t, func(t *testing.T) sandbox.Driver {
		return sandbox.NewLegacyRunnerDriver(&stubRunner{name: "stub-legacy"}, sandbox.Capabilities{
			IsolationClass: sandbox.IsolationCgroup,
			NetworkModes:   []string{"inherit", "none"},
		})
	})
}

func TestContractSuiteWithFakeDriver(t *testing.T) {
	RunDriverContractTests(t, func(t *testing.T) sandbox.Driver {
		return NewFakeDriver()
	})
	RunDriverContractTests(t, func(t *testing.T) sandbox.Driver {
		return &FakeDriver{} // 零值也可用
	})
}

func TestFakeDriverProgrammableBehavior(t *testing.T) {
	ctx := context.Background()
	f := NewFakeDriver()
	f.DriverName = "fake-k8s"
	f.AcquirePath = sandbox.AcquirePoolHit
	f.AcquireErr = errors.New("pool exhausted")

	if _, err := f.Acquire(ctx, sandbox.DriverAcquireSpec{}); err == nil {
		t.Fatal("expected injected AcquireErr")
	}
	if f.AcquireCount() != 1 || f.ReleaseCount() != 0 {
		t.Fatalf("unexpected counts after failed acquire: acq=%d rel=%d", f.AcquireCount(), f.ReleaseCount())
	}

	f.AcquireErr = nil
	execCalled := false
	f.ExecFunc = func(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error) {
		execCalled = true
		return &sandbox.CommandResult{ExitCode: 0, StdoutPreview: "custom"}, nil
	}
	inst, err := f.Acquire(ctx, sandbox.DriverAcquireSpec{AcquireSpec: sandbox.AcquireSpec{LeaseTTL: time.Minute}})
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	st, ok := inst.(interface{ Status() sandbox.InstanceStatus })
	if !ok {
		t.Fatal("FakeInstance must expose Status()")
	}
	if st.Status().AcquirePath != sandbox.AcquirePoolHit {
		t.Fatalf("expected configurable AcquirePath pool-hit, got %q", st.Status().AcquirePath)
	}
	if got, err := f.Inspect(ctx, inst.ID()); err != nil || got.ID != inst.ID() {
		t.Fatalf("Inspect known instance failed: %+v err=%v", got, err)
	}
	if _, err := inst.Exec(ctx, sandbox.CommandSpec{Args: []string{"true"}}); err != nil || !execCalled {
		t.Fatalf("ExecFunc not invoked: err=%v execCalled=%v", err, execCalled)
	}
	if err := inst.Release(ctx); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	if f.ExecCount() != 1 || f.ReleaseCount() != 1 {
		t.Fatalf("expected exec=1 release=1, got exec=%d release=%d", f.ExecCount(), f.ReleaseCount())
	}
}
