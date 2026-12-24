package coder

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
)

type stubVerifySandboxService struct {
	runCalls int
	lastSpec sandbox.CommandSpec
	res      *sandbox.CommandResult
	err      error
}

func (s *stubVerifySandboxService) Acquire(ctx context.Context, spec sandbox.AcquireSpec) (sandbox.Instance, error) {
	return nil, errors.New("not implemented in stub")
}

func (s *stubVerifySandboxService) Get(ctx context.Context, id string, lease sandbox.Lease) (sandbox.Instance, error) {
	return nil, errors.New("not implemented in stub")
}

func (s *stubVerifySandboxService) Run(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error) {
	s.runCalls++
	s.lastSpec = spec
	return s.res, s.err
}

func TestCommandVerifierSandboxSwitchOffUsesLegacyPath(t *testing.T) {
	prevDefault := sandbox.DefaultService()
	defer func() {
		sandbox.SetDefaultService(prevDefault)
		sandbox.ResetConfigForTest()
	}()

	t.Setenv("CLAUDE_GO_SANDBOX_SERVICE_ENABLED", "0")
	t.Setenv("CLAUDE_GO_SANDBOX_CODER_VERIFY_VIA_SERVICE", "0")
	stub := &stubVerifySandboxService{res: &sandbox.CommandResult{ExitCode: 99}}
	sandbox.SetDefaultService(stub)

	passed, out, err := (CommandVerifier{Cmd: []string{"sh", "-c", "printf legacy-verify"}, Timeout: 5 * time.Second}).Verify(context.Background(), t.TempDir())
	if err != nil || !passed {
		t.Fatalf("legacy Verify failed: passed=%v out=%q err=%v", passed, out, err)
	}
	if !strings.Contains(out, "legacy-verify") {
		t.Fatalf("expected legacy command output, got %q", out)
	}
	if stub.runCalls != 0 {
		t.Fatalf("sandbox service was called while switch off: %d", stub.runCalls)
	}
}

func TestCommandVerifierViaSandboxResultAndEnvSemantics(t *testing.T) {
	prevDefault := sandbox.DefaultService()
	defer func() {
		sandbox.SetDefaultService(prevDefault)
		sandbox.ResetConfigForTest()
	}()

	t.Setenv("CLAUDE_GO_SANDBOX_SERVICE_ENABLED", "1")
	t.Setenv("CLAUDE_GO_SANDBOX_CODER_VERIFY_VIA_SERVICE", "1")

	t.Run("process_failed_nonzero_is_business_fail_not_err", func(t *testing.T) {
		stub := &stubVerifySandboxService{
			res: &sandbox.CommandResult{ExitCode: 42, FailureKind: sandbox.FailureProcessFailed, CombinedPreview: "FAIL: test_x", Err: errors.New("exit status 42")},
			err: errors.New("exit status 42"),
		}
		sandbox.SetDefaultService(stub)
		passed, out, err := (CommandVerifier{Cmd: []string{"go", "test", "./..."}, Timeout: 10 * time.Second}).Verify(context.Background(), "/workspace/x")
		if err != nil || passed {
			t.Fatalf("expected passed=false, err=nil, got passed=%v err=%v", passed, err)
		}
		if stub.runCalls != 1 || out != "FAIL: test_x" {
			t.Fatalf("expected service called once with output, calls=%d out=%q", stub.runCalls, out)
		}
		if stub.lastSpec.Purpose != "team-verification" || stub.lastSpec.Cwd != "/workspace/x" || stub.lastSpec.TrustDomain != sandbox.TrustDomainTeam {
			t.Fatalf("unexpected spec routing fields: %+v", stub.lastSpec)
		}
	})

	t.Run("timeout_is_passed_false_with_env_error", func(t *testing.T) {
		stub := &stubVerifySandboxService{
			res: &sandbox.CommandResult{ExitCode: -1, FailureKind: sandbox.FailureTimeout, CombinedPreview: "partial"},
			err: errors.New("sandbox_timeout after 10s"),
		}
		sandbox.SetDefaultService(stub)
		passed, out, err := (CommandVerifier{Cmd: []string{"go", "test"}, Timeout: 10 * time.Second}).Verify(context.Background(), t.TempDir())
		if passed {
			t.Fatalf("timeout must not pass, out=%q", out)
		}
		if err == nil || !strings.Contains(err.Error(), "验证命令超时") {
			t.Fatalf("expected timeout error matching legacy semantics, got %v", err)
		}
	})

	t.Run("canceled_or_deadline_ctx_checked_first", func(t *testing.T) {
		// service 返回非零退出，但 cctx 已超时：必须先判超时而不是非零退出业务语义。
		stub := &stubVerifySandboxService{
			res: &sandbox.CommandResult{ExitCode: 137, FailureKind: sandbox.FailureProcessFailed, CombinedPreview: "killed"},
			err: errors.New("signal: killed"),
		}
		sandbox.SetDefaultService(stub)
		cctx, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
		defer cancel()
		time.Sleep(2 * time.Millisecond)
		passed, _, err := (CommandVerifier{Cmd: []string{"go", "test"}, Timeout: time.Second}).Verify(cctx, t.TempDir())
		if passed || err == nil || !strings.Contains(err.Error(), "超时") {
			t.Fatalf("expected ctx timeout precedence, got passed=%v err=%v", passed, err)
		}
	})

	t.Run("infra_failure_returns_err", func(t *testing.T) {
		stub := &stubVerifySandboxService{
			res: &sandbox.CommandResult{ExitCode: -1, FailureKind: sandbox.FailureRuntime, RuntimeDetail: "docker daemon down"},
			err: errors.New("docker daemon down"),
		}
		sandbox.SetDefaultService(stub)
		passed, _, err := (CommandVerifier{Cmd: []string{"go", "test"}, Timeout: time.Second}).Verify(context.Background(), t.TempDir())
		if passed || err == nil {
			t.Fatalf("expected infrastructure error, got passed=%v err=%v", passed, err)
		}
	})

	t.Run("success_passes_and_env_is_whitelisted", func(t *testing.T) {
		t.Setenv("SECRET_TEST_TOKEN", "fake-secret-should-not-leak")
		t.Setenv("GOCACHE", "/tmp/fake-gocache")
		stub := &stubVerifySandboxService{res: &sandbox.CommandResult{ExitCode: 0, FailureKind: sandbox.FailureNone, CombinedPreview: "ok"}}
		sandbox.SetDefaultService(stub)
		passed, _, err := (CommandVerifier{Cmd: []string{"go", "test"}, Timeout: time.Second}).Verify(context.Background(), t.TempDir())
		if err != nil || !passed {
			t.Fatalf("expected pass, got passed=%v err=%v", passed, err)
		}
		env := stub.lastSpec.Env
		if _, ok := env["SECRET_TEST_TOKEN"]; ok {
			t.Fatalf("SECRET_TEST_TOKEN leaked into sandbox Env: %v", env)
		}
		for k, v := range env {
			if strings.Contains(v, "fake-secret-should-not-leak") {
				t.Fatalf("secret value leaked under key %s", k)
			}
		}
		if env["GOFLAGS"] != "-mod=mod" || env["GOCACHE"] != "/tmp/fake-gocache" {
			t.Fatalf("expected whitelist env preserved and GOFLAGS set, got %v", env)
		}
	})

	t.Run("config_driven_switch", func(t *testing.T) {
		t.Setenv("CLAUDE_GO_SANDBOX_CODER_VERIFY_VIA_SERVICE", "")
		t.Setenv("CLAUDE_GO_SANDBOX_SERVICE_ENABLED", "")
		sandbox.Configure(sandbox.Config{
			Service:     sandbox.ServiceConfig{Enabled: true},
			CoderVerify: sandbox.ViaServiceConfig{ViaService: true},
		})
		defer sandbox.ResetConfigForTest()
		if !sandbox.CoderVerifyViaServiceEnabled() {
			t.Fatal("expected config-driven CoderVerifyViaServiceEnabled true")
		}
		stub := &stubVerifySandboxService{res: &sandbox.CommandResult{ExitCode: 0}}
		sandbox.SetDefaultService(stub)
		if _, _, err := (CommandVerifier{Cmd: []string{"true"}}).Verify(context.Background(), t.TempDir()); err != nil {
			t.Fatalf("Verify via config switch err: %v", err)
		}
		if stub.runCalls != 1 {
			t.Fatalf("expected config-driven switch to route through service, calls=%d", stub.runCalls)
		}
	})
}
