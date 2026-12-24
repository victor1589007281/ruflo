package drivers

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/sandbox"
)

type stubDriver struct {
	name   string
	withSt bool
}

func (s *stubDriver) Name() string { return s.name }
func (s *stubDriver) Probe(ctx context.Context) sandbox.ProbeResult {
	return sandbox.ProbeResult{Runtime: s.name, OK: true}
}
func (s *stubDriver) Capabilities(ctx context.Context) sandbox.Capabilities {
	return sandbox.Capabilities{
		IsolationClass: sandbox.IsolationContainer,
		NetworkModes:   []string{"none", "allow", "inherit"},
		CanMemory:      true,
	}
}
func (s *stubDriver) Acquire(ctx context.Context, spec sandbox.DriverAcquireSpec) (sandbox.Instance, error) {
	if s.withSt {
		return &stubInstance{id: "stub-inst-1", status: sandbox.InstanceStatus{
			ID: "stub-inst-1", Driver: s.name, Phase: "Active", AcquirePath: "pool-hit",
			ContainerName: "w-0123456789",
		}}, nil
	}
	return &stubInstance{id: "stub-inst-1"}, nil
}
func (s *stubDriver) Inspect(ctx context.Context, id string) (sandbox.InstanceStatus, error) {
	return sandbox.InstanceStatus{}, errors.New("not found")
}
func (s *stubDriver) Destroy(ctx context.Context, id, reason string) error { return nil }

type stubInstance struct {
	id     string
	status sandbox.InstanceStatus
}

func (i *stubInstance) ID() string           { return i.id }
func (i *stubInstance) Lease() sandbox.Lease { return sandbox.Lease{ID: "lease-1", Driver: "stub"} }
func (i *stubInstance) Status() sandbox.InstanceStatus {
	if i.status.ID != "" {
		return i.status
	}
	return sandbox.InstanceStatus{ID: i.id, Driver: "stub", AcquirePath: "shell-provision"}
}
func (i *stubInstance) Exec(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error) {
	return &sandbox.CommandResult{ExitCode: 0, Runtime: "stub"}, nil
}
func (i *stubInstance) ReadFile(ctx context.Context, path string, w io.Writer) error  { return nil }
func (i *stubInstance) WriteFile(ctx context.Context, path string, r io.Reader) error { return nil }
func (i *stubInstance) Release(ctx context.Context) error                             { return nil }

func TestBuildOverrideFilteringAndIdempotentClose(t *testing.T) {
	tmp := t.TempDir()
	ledgerPath := filepath.Join(tmp, "ledger.db")
	cfg := sandbox.ServiceConfig{
		Drivers: map[string]sandbox.DriverConfig{
			"k8s-dynamic-shell": {Enabled: false},
			"k8s-pod":           {Enabled: false}, // override 优先于 Enabled=false
		},
		Ledger: sandbox.LedgerConfig{Path: ledgerPath},
	}
	b, err := Build(cfg, nil,
		WithoutLegacyDrivers(),
		WithDriver(&stubDriver{name: "k8s-pod"}),
		WithDriver(&stubDriver{name: "custom-test-driver"}),
	)
	if err != nil {
		t.Fatalf("Build failed: %v", err)
	}
	names := b.Service.Drivers()
	joined := strings.Join(names, ",")
	if strings.Contains(joined, "k8s-dynamic-shell") {
		t.Fatalf("disabled k8s-dynamic-shell must not be registered: %v", names)
	}
	if !strings.Contains(joined, "k8s-pod") || !strings.Contains(joined, "custom-test-driver") {
		t.Fatalf("override drivers missing: %v", names)
	}
	if _, err := os.Stat(ledgerPath); err != nil {
		t.Fatalf("ledger sqlite file not created at %s: %v", ledgerPath, err)
	}
	ctx := context.Background()
	if err := b.Close(ctx); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := b.Close(ctx); err != nil {
		t.Fatalf("second Close must be idempotent: %v", err)
	}
	// ManagedService().Close(ctx) 同样走 bundle.once，不得 panic 或重复关 SQLite 出错。
	ms := b.ManagedService()
	if c, ok := ms.(interface{ Close(context.Context) error }); ok {
		if err := c.Close(ctx); err != nil {
			t.Fatalf("ManagedService Close after Bundle.Close: %v", err)
		}
	}
}

func TestBuildRejectsEmptyDriverSetAndMissingSupervisorImage(t *testing.T) {
	if _, err := Build(sandbox.ServiceConfig{}, nil, WithoutLegacyDrivers()); err == nil {
		t.Fatal("expected error when no drivers enabled or injected")
	}

	// 写最小 kubeconfig 让 k8sclient.New 可本地构造 HTTP client（不会真正连集群）。
	kcfg := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	yaml := "apiVersion: v1\nkind: Config\nclusters:\n- cluster: {server: \"https://127.0.0.1:1\"}\n  name: c\ncontexts:\n- context: {cluster: c, user: u}\n  name: testctx\ncurrent-context: testctx\nusers:\n- name: u\n  user: {}\n"
	if err := os.WriteFile(kcfg, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Build(sandbox.ServiceConfig{
		Drivers: map[string]sandbox.DriverConfig{
			"k8s-dynamic-shell": {Enabled: true, Context: "testctx", Kubeconfig: kcfg, SupervisorImage: ""},
		},
	}, nil, WithoutLegacyDrivers())
	if err == nil || !strings.Contains(err.Error(), "supervisorImage") {
		t.Fatalf("expected missing supervisorImage error, got %v", err)
	}
}

func TestManagedInstanceStatusPassthrough(t *testing.T) {
	cfg := sandbox.ServiceConfig{
		Drivers:      map[string]sandbox.DriverConfig{"k8s-pod": {Enabled: false}},
		DefaultOrder: []string{"k8s-pod"},
		Ledger:       sandbox.LedgerConfig{Path: filepath.Join(t.TempDir(), "ledger.db")},
	}
	b, err := Build(cfg, nil, WithoutLegacyDrivers(), WithDriver(&stubDriver{name: "k8s-pod", withSt: true}))
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}
	defer b.Close(context.Background())

	inst, err := b.Service.Acquire(context.Background(), sandbox.AcquireSpec{
		PreferredDrivers: []string{"k8s-pod"},
		NetworkMode:      sandbox.NetworkAllowed,
	})
	if err != nil {
		t.Fatalf("Acquire failed: %v", err)
	}
	defer inst.Release(context.Background())
	sg, ok := inst.(interface{ Status() sandbox.InstanceStatus })
	if !ok {
		t.Fatal("managedInstance must expose Status()")
	}
	ist := sg.Status()
	if ist.AcquirePath != "pool-hit" || ist.ContainerName != "w-0123456789" || ist.Driver != "k8s-pod" {
		t.Fatalf("Status() did not pass through inner InstanceStatus: %+v", ist)
	}
}
