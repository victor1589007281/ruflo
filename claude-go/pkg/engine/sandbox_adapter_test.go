package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/types"
)

type stubEngineSandboxService struct {
	runCalls int
	lastSpec sandbox.CommandSpec
	res      *sandbox.CommandResult
	err      error
}

func (s *stubEngineSandboxService) Acquire(ctx context.Context, spec sandbox.AcquireSpec) (sandbox.Instance, error) {
	return nil, errors.New("not implemented in stub")
}

func (s *stubEngineSandboxService) Get(ctx context.Context, id string, lease sandbox.Lease) (sandbox.Instance, error) {
	return nil, errors.New("not implemented in stub")
}

func (s *stubEngineSandboxService) Run(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error) {
	s.runCalls++
	s.lastSpec = spec
	return s.res, s.err
}

func TestToolSandboxGatingAndToolContextInjection(t *testing.T) {
	prevDefault := sandbox.DefaultService()
	defer func() {
		sandbox.SetDefaultService(prevDefault)
		sandbox.ResetConfigForTest()
	}()
	sandbox.SetDefaultService(nil)

	stub := &stubEngineSandboxService{res: &sandbox.CommandResult{ExitCode: 0}}
	e := &QueryEngine{Config: &Config{Sandbox: stub, Cwd: t.TempDir()}}
	ctx := context.Background()

	// 1. 开关全关：即使注入了 service，tctx.Sandbox 也必须为 nil。
	t.Setenv("CLAUDE_GO_SANDBOX_SERVICE_ENABLED", "0")
	t.Setenv("CLAUDE_GO_SANDBOX_BASH_VIA_SERVICE", "1")
	if ts := e.toolSandbox(ctx); ts != nil {
		t.Fatalf("expected nil toolSandbox when ServiceEnabled is off, got %T", ts)
	}
	if tc := e.newToolContext(ctx, nil, "m1", RunOverrides{}, types.PermissionModeDefault); tc.Sandbox != nil {
		t.Fatalf("expected newToolContext Sandbox nil when switch off")
	}

	// 2. 总开关开但 Bash 子开关关：仍为 nil。
	t.Setenv("CLAUDE_GO_SANDBOX_SERVICE_ENABLED", "1")
	t.Setenv("CLAUDE_GO_SANDBOX_BASH_VIA_SERVICE", "0")
	if ts := e.toolSandbox(ctx); ts != nil {
		t.Fatalf("expected nil toolSandbox when bash via_service off, got %T", ts)
	}

	// 3. 双开关开启且 Config 注入 service：toolSandbox 与 newToolContext 都非 nil。
	t.Setenv("CLAUDE_GO_SANDBOX_BASH_VIA_SERVICE", "1")
	if ts := e.toolSandbox(ctx); ts == nil {
		t.Fatal("expected non-nil toolSandbox when switches on and service injected")
	}
	if tc := e.newToolContext(ctx, nil, "m1", RunOverrides{}, types.PermissionModeDefault); tc.Sandbox == nil {
		t.Fatal("expected newToolContext Sandbox non-nil when switches on")
	}

	// 4. 基于配置文件（非环境变量）开启灰度。
	t.Setenv("CLAUDE_GO_SANDBOX_SERVICE_ENABLED", "")
	t.Setenv("CLAUDE_GO_SANDBOX_BASH_VIA_SERVICE", "")
	sandbox.Configure(sandbox.Config{
		Service: sandbox.ServiceConfig{Enabled: true},
		Bash:    sandbox.ViaServiceConfig{ViaService: true},
	})
	if ts := e.toolSandbox(ctx); ts == nil {
		t.Fatal("expected config-driven bash via_service switch to enable toolSandbox")
	}
	sandbox.ResetConfigForTest()

	// 5. 开关开但未在 Config 注入、DefaultService 为 nil → nil；DefaultService 有值 → 非 nil 且回落到它。
	t.Setenv("CLAUDE_GO_SANDBOX_SERVICE_ENABLED", "1")
	t.Setenv("CLAUDE_GO_SANDBOX_BASH_VIA_SERVICE", "1")
	eNoCfg := &QueryEngine{Config: &Config{}}
	if ts := eNoCfg.toolSandbox(ctx); ts != nil {
		t.Fatalf("expected nil toolSandbox without injected/default service, got %T", ts)
	}
	sandbox.SetDefaultService(stub)
	defTS := eNoCfg.toolSandbox(ctx)
	if defTS == nil {
		t.Fatal("expected fallback to DefaultService when Config.Sandbox is nil")
	}
	if _, err := defTS.RunSandbox(ctx, sandbox.CommandSpec{Args: []string{"bash", "-c", "true"}}); err != nil {
		t.Fatalf("adapter RunSandbox err: %v", err)
	}
	if stub.runCalls != 1 {
		t.Fatalf("expected fallback adapter to call DefaultService.Run, got %d calls", stub.runCalls)
	}
}

func TestSandboxToolAdapterFillsIdentityFields(t *testing.T) {
	stub := &stubEngineSandboxService{res: &sandbox.CommandResult{ExitCode: 0}}
	e := &QueryEngine{Config: &Config{SessionID: "cfg-session", OwnerID: "cfg-owner"}}
	ad := &sandboxToolAdapter{svc: stub, engine: e}

	ctx := types.WithSession(types.WithOwner(context.Background(), "ctx-owner"), "ctx-session")
	res, err := ad.RunSandbox(ctx, sandbox.CommandSpec{Args: []string{"bash", "-c", "echo hi"}})
	if err != nil || res == nil || res.ExitCode != 0 {
		t.Fatalf("RunSandbox returned (%+v, %v)", res, err)
	}
	got := stub.lastSpec
	if got.TrustDomain != sandbox.TrustDomainTeam {
		t.Fatalf("expected default TrustDomain team-trusted, got %q", got.TrustDomain)
	}
	if got.Purpose != "tool-bash" {
		t.Fatalf("expected default Purpose tool-bash, got %q", got.Purpose)
	}
	if got.SessionID != "ctx-session" {
		t.Fatalf("expected ctx session id, got %q", got.SessionID)
	}
	if got.OwnerID != "ctx-owner" {
		t.Fatalf("expected ctx owner id, got %q", got.OwnerID)
	}

	// 显式传入的字段不被覆盖。
	_, err = ad.RunSandbox(ctx, sandbox.CommandSpec{
		Args:        []string{"bash", "-c", "true"},
		TrustDomain: sandbox.TrustDomainInternal,
		Purpose:     "custom-purpose",
		SessionID:   "explicit-session",
		OwnerID:     "explicit-owner",
	})
	if err != nil {
		t.Fatalf("second RunSandbox err: %v", err)
	}
	got = stub.lastSpec
	if got.TrustDomain != sandbox.TrustDomainInternal || got.Purpose != "custom-purpose" || got.SessionID != "explicit-session" || got.OwnerID != "explicit-owner" {
		t.Fatalf("explicit spec identity fields were overwritten: %+v", got)
	}
}
