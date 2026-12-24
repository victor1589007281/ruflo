package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type stubRunner struct {
	name string
	runs atomic.Int32
}

func (r *stubRunner) Name() string { return r.name }
func (r *stubRunner) Probe(ctx context.Context) ProbeResult {
	return ProbeResult{Runtime: r.name, OK: true}
}
func (r *stubRunner) Run(ctx context.Context, spec CommandSpec) (*CommandResult, error) {
	r.runs.Add(1)
	spec = spec.normalized()
	return &CommandResult{
		ID: spec.ID, Runtime: r.name, Purpose: spec.Purpose, ExitCode: 0,
		Duration: 5 * time.Millisecond,
	}, nil
}

func buildTestService(t *testing.T, dir string, cfg ServiceConfig) (*Service, *stubRunner, *stubRunner) {
	t.Helper()
	ResetConfigForTest()
	t.Cleanup(ResetConfigForTest)
	on := true
	Configure(Config{StateDir: dir, MetricsEnabled: &on, NetworkDisabled: &on})
	proc := &stubRunner{name: "process-unsafe"}
	docker := &stubRunner{name: "docker"}
	procD := NewLegacyRunnerDriver(proc, Capabilities{
		IsolationClass: IsolationProcess, NetworkModes: []string{"inherit"}, ExecTransport: "local",
	})
	dockerD := NewLegacyRunnerDriver(docker, Capabilities{
		IsolationClass: IsolationContainer, NetworkModes: []string{"inherit", "none"}, ExecTransport: "docker-cli",
	})
	svc, err := NewSandboxService(cfg, []Driver{procD, dockerD}, WithNetworkDefaults(true, false))
	if err != nil {
		t.Fatal(err)
	}
	return svc, proc, docker
}

func TestServiceDoesNotSilentlyDowngradeIsolation(t *testing.T) {
	dir := t.TempDir()
	svc, proc, docker := buildTestService(t, dir, ServiceConfig{
		Enabled:      true,
		DefaultOrder: []string{"legacy:docker", "legacy:process-unsafe"},
	})
	// RequireIsolation=true + 禁网有效 → docker 因 NetworkDisabled 支持 none 会成功。
	// 构造 docker 不可用但禁网允许的场景来验证跨级降级被拒绝：
	// 用 RequireIsolation=true 且显式 PreferredDrivers=[process-unsafe] → process 是 cgroup 以下，直接硬过滤拒绝。
	_, err := svc.Acquire(context.Background(), AcquireSpec{
		Purpose: "test", RequireIsolation: true, PreferredDrivers: []string{"legacy:process-unsafe"},
	})
	if err == nil {
		t.Fatal("expected ErrCapabilityMissing for RequireIsolation on process-unsafe")
	}
	if proc.runs.Load() != 0 {
		t.Fatalf("process runner ran despite RequireIsolation: %d", proc.runs.Load())
	}
	_ = docker
}

func TestServiceRecordsRunOnceAndJSONLSchema(t *testing.T) {
	dir := t.TempDir()
	svc, _, docker := buildTestService(t, dir, ServiceConfig{
		Enabled: true, DefaultOrder: []string{"docker"},
	})
	res, err := svc.Run(context.Background(), CommandSpec{
		Args: []string{"echo", "hi"}, Purpose: "unit-test", AllowUnsafeFallback: false,
	})
	if err != nil || res.Failed() {
		t.Fatalf("unexpected run failure: res=%+v err=%v", res, err)
	}
	if docker.runs.Load() != 1 {
		t.Fatalf("expected 1 underlying run, got %d", docker.runs.Load())
	}
	b, err := os.ReadFile(filepath.Join(dir, "metrics", "sandbox.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	runCount := 0
	seenLabels := false
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("bad JSONL line %q: %v", line, err)
		}
		if ev["module"] != "sandbox" || ev["ts"] == nil || ev["name"] == nil || ev["value"] == nil {
			t.Fatalf("missing required JSONL keys in %v", ev)
		}
		if ev["name"] == "sandbox_run_count" {
			runCount++
			labels := ev["labels"].(map[string]any)
			if labels["isolation_class"] != "container" || labels["acquire_path"] != "legacy" || labels["network_mode"] != "none" {
				t.Fatalf("unexpected quality labels: %v", labels)
			}
			seenLabels = true
		}
	}
	if runCount != 1 || !seenLabels {
		t.Fatalf("expected exactly 1 sandbox_run_count with labels, got count=%d seen=%v", runCount, seenLabels)
	}
}

type fakeReusableInstance struct {
	id   string
	exec atomic.Int32
	rel  atomic.Int32
}

func (f *fakeReusableInstance) ID() string { return f.id }
func (f *fakeReusableInstance) Lease() Lease {
	return Lease{ID: f.id + "-lease", SandboxID: f.id, Epoch: 1, ExpiresAt: time.Now().Add(time.Hour)}
}
func (f *fakeReusableInstance) Exec(ctx context.Context, spec CommandSpec) (*CommandResult, error) {
	f.exec.Add(1)
	return &CommandResult{ID: spec.ID, Runtime: "fake-shell", ExitCode: 0}, nil
}
func (f *fakeReusableInstance) ReadFile(ctx context.Context, path string, w io.Writer) error {
	return errors.New("unsupported")
}
func (f *fakeReusableInstance) WriteFile(ctx context.Context, path string, r io.Reader) error {
	return errors.New("unsupported")
}
func (f *fakeReusableInstance) Release(ctx context.Context) error {
	f.rel.Add(1)
	return nil
}

type fakeReuseDriver struct {
	last *fakeReusableInstance
	acq  atomic.Int32
}

func (d *fakeReuseDriver) Name() string { return "fake-reuse" }
func (d *fakeReuseDriver) Probe(ctx context.Context) ProbeResult {
	return ProbeResult{Runtime: "fake-reuse", OK: true}
}
func (d *fakeReuseDriver) Capabilities(ctx context.Context) Capabilities {
	return Capabilities{IsolationClass: IsolationContainer, SessionReuse: true, NetworkModes: []string{"inherit", "none"}}
}
func (d *fakeReuseDriver) Acquire(ctx context.Context, spec DriverAcquireSpec) (Instance, error) {
	d.acq.Add(1)
	inst := &fakeReusableInstance{id: "inst-1"}
	d.last = inst
	return inst, nil
}
func (d *fakeReuseDriver) Inspect(ctx context.Context, id string) (InstanceStatus, error) {
	return InstanceStatus{}, errors.New("none")
}
func (d *fakeReuseDriver) Destroy(ctx context.Context, id string, reason string) error { return nil }

func TestServiceExecSessionReuse(t *testing.T) {
	ResetConfigForTest()
	t.Cleanup(ResetConfigForTest)
	on := true
	Configure(Config{StateDir: t.TempDir(), MetricsEnabled: &on})
	d := &fakeReuseDriver{}
	svc, err := NewSandboxService(ServiceConfig{Enabled: true, DefaultOrder: []string{"fake-reuse"}}, []Driver{d})
	if err != nil {
		t.Fatal(err)
	}
	acq := AcquireSpec{SessionID: "sess-1", InstanceReuse: "lease"}
	for i := 0; i < 3; i++ {
		res, err := svc.ExecSession(context.Background(), acq, CommandSpec{Args: []string{"true"}})
		if err != nil || res.Failed() {
			t.Fatalf("exec %d failed: %+v %v", i, res, err)
		}
		if i > 0 && res.SetupDuration != 0 {
			t.Fatalf("reused instance reported setup duration on exec %d: %v", i, res.SetupDuration)
		}
	}
	if d.acq.Load() != 1 || d.last.exec.Load() != 3 {
		t.Fatalf("expected 1 acquire and 3 execs, got acquire=%d exec=%d", d.acq.Load(), d.last.exec.Load())
	}
	svc.ReleaseIdleSession("", "sess-1")
	if d.last.rel.Load() != 1 {
		t.Fatalf("expected 1 release after idle session close, got %d", d.last.rel.Load())
	}
}
