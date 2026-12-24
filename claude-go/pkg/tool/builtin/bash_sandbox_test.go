package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/tool"
)

type fakeToolSandbox struct {
	calls int
	specs []sandbox.CommandSpec
	res   *sandbox.CommandResult
	err   error
}

func (f *fakeToolSandbox) RunSandbox(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error) {
	f.calls++
	f.specs = append(f.specs, spec)
	return f.res, f.err
}

type stubBashSandboxService struct {
	runCalls int
	lastSpec sandbox.CommandSpec
	res      *sandbox.CommandResult
	err      error
}

func (s *stubBashSandboxService) Acquire(ctx context.Context, spec sandbox.AcquireSpec) (sandbox.Instance, error) {
	return nil, errors.New("not implemented in stub")
}

func (s *stubBashSandboxService) Get(ctx context.Context, id string, lease sandbox.Lease) (sandbox.Instance, error) {
	return nil, errors.New("not implemented in stub")
}

func (s *stubBashSandboxService) Run(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error) {
	s.runCalls++
	s.lastSpec = spec
	return s.res, s.err
}

func TestBashSandboxInjectedProcessFailedExit42(t *testing.T) {
	fake := &fakeToolSandbox{
		res: &sandbox.CommandResult{
			ExitCode:        42,
			FailureKind:     sandbox.FailureProcessFailed,
			CombinedPreview: "partial output",
			StdoutPreview:   "partial",
			StderrPreview:   "boom",
			Err:             errors.New("exit status 42"),
		},
		err: errors.New("exit status 42"),
	}
	cwd := t.TempDir()
	res, err := NewBashTool().Call(context.Background(), json.RawMessage(`{"command":"exit 42"}`), &tool.ToolContext{
		Cwd:     cwd,
		Sandbox: fake,
	})
	if err != nil {
		t.Fatalf("Call returned unexpected err: %v", err)
	}
	if fake.calls != 1 {
		t.Fatalf("expected injected ToolSandbox called once, got %d", fake.calls)
	}
	if !strings.Contains(res.Content, "Exit code: 42") || !strings.Contains(res.Content, "partial output") {
		t.Fatalf("expected exit code branch output, got %q", res.Content)
	}
	if strings.Contains(res.Content, "命令执行失败") {
		t.Fatalf("non-zero process exit was swallowed into infra failure: %q", res.Content)
	}
	if !res.IsError || res.Receipt == nil || !res.Receipt.IsError {
		t.Fatalf("expected IsError on result and receipt, got %+v", res)
	}
	if res.Receipt.ExitCode == nil || *res.Receipt.ExitCode != 42 {
		t.Fatalf("expected receipt exit code 42, got %+v", res.Receipt.ExitCode)
	}
	spec := fake.specs[0]
	if len(spec.Args) != 3 || spec.Args[0] != "bash" || spec.Args[1] != "-c" || spec.Args[2] != "exit 42" {
		t.Fatalf("unexpected spec.Args: %v", spec.Args)
	}
	if spec.Cwd != cwd {
		t.Fatalf("expected Cwd %q, got %q", cwd, spec.Cwd)
	}
	if spec.Limits.Timeout != 30*time.Second || spec.Limits.OutputMaxBytes != 4*1024*1024 || spec.Limits.PreviewMaxBytes != 192*1024 || spec.Limits.LogMaxBytes != 16*1024*1024 {
		t.Fatalf("limits not aligned with legacy RunProcessGuarded: %+v", spec.Limits)
	}
}

func TestBashSandboxTimeoutAndOutputLimitBranches(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		fake := &fakeToolSandbox{
			res: &sandbox.CommandResult{
				ExitCode:        -1,
				FailureKind:     sandbox.FailureTimeout,
				CombinedPreview: "halfway",
			},
			err: errors.New("sandbox_timeout after 30s"),
		}
		res, err := NewBashTool().Call(context.Background(), json.RawMessage(`{"command":"sleep 60","block_until_ms":1500}`), &tool.ToolContext{Sandbox: fake})
		if err != nil {
			t.Fatalf("Call err: %v", err)
		}
		if !strings.Contains(res.Content, "Command timed out after") || !strings.Contains(res.Content, "halfway") || !res.IsError {
			t.Fatalf("unexpected timeout result: %+v", res)
		}
		if res.Receipt == nil || !res.Receipt.IsError {
			t.Fatalf("expected error receipt on timeout, got %+v", res.Receipt)
		}
	})

	t.Run("output_limit", func(t *testing.T) {
		fake := &fakeToolSandbox{
			res: &sandbox.CommandResult{
				ExitCode:        -1,
				FailureKind:     sandbox.FailureOutputLimit,
				LogDir:          "/tmp/fake-sbx-logs",
				CombinedPreview: "flood",
			},
			err: errors.New("sandbox_output_limit: output exceeded 4194304 bytes"),
		}
		res, err := NewBashTool().Call(context.Background(), json.RawMessage(`{"command":"yes"}`), &tool.ToolContext{Sandbox: fake})
		if err != nil {
			t.Fatalf("Call err: %v", err)
		}
		if !strings.Contains(res.Content, "Command stopped: sandbox_output_limit") || !strings.Contains(res.Content, "Logs: /tmp/fake-sbx-logs") || !res.IsError {
			t.Fatalf("unexpected output-limit result: %+v", res)
		}
	})

	t.Run("infra_setup_failure_not_fake_success", func(t *testing.T) {
		fake := &fakeToolSandbox{
			res: &sandbox.CommandResult{
				ExitCode:      0,
				FailureKind:   sandbox.FailureSetup,
				RuntimeDetail: "pipe failed",
			},
			err: errors.New("pipe failed"),
		}
		res, err := NewBashTool().Call(context.Background(), json.RawMessage(`{"command":"echo hi"}`), &tool.ToolContext{Sandbox: fake})
		if err != nil {
			t.Fatalf("Call err: %v", err)
		}
		if !strings.Contains(res.Content, "命令执行失败") || !res.IsError {
			t.Fatalf("expected infrastructure failure branch, got %+v", res)
		}
	})
}

func TestBashSandboxLegacyFallbackAndSwitchPaths(t *testing.T) {
	prev := sandbox.DefaultService()
	defer sandbox.SetDefaultService(prev)

	t.Run("switch_off_uses_legacy_path_not_service", func(t *testing.T) {
		t.Setenv("CLAUDE_GO_SANDBOX_SERVICE_ENABLED", "0")
		t.Setenv("CLAUDE_GO_SANDBOX_BASH_VIA_SERVICE", "0")
		stub := &stubBashSandboxService{res: &sandbox.CommandResult{ExitCode: 0, CombinedPreview: "should-not-run"}}
		sandbox.SetDefaultService(stub)

		res, err := NewBashTool().Call(context.Background(), json.RawMessage(`{"command":"printf legacy-ok"}`), &tool.ToolContext{Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("Call err: %v", err)
		}
		if stub.runCalls != 0 {
			t.Fatalf("default SandboxService was called while switch off: %d", stub.runCalls)
		}
		if res.IsError || !strings.Contains(res.Content, "Exit code: 0") || !strings.Contains(res.Content, "legacy-ok") {
			t.Fatalf("legacy path output changed: %+v", res)
		}
	})

	t.Run("switch_on_without_injected_uses_default_service", func(t *testing.T) {
		t.Setenv("CLAUDE_GO_SANDBOX_SERVICE_ENABLED", "1")
		t.Setenv("CLAUDE_GO_SANDBOX_BASH_VIA_SERVICE", "1")
		stub := &stubBashSandboxService{res: &sandbox.CommandResult{ExitCode: 0, CombinedPreview: "via-default-service", StdoutPreview: "via-default-service"}}
		sandbox.SetDefaultService(stub)

		res, err := NewBashTool().Call(context.Background(), json.RawMessage(`{"command":"echo hi"}`), &tool.ToolContext{Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("Call err: %v", err)
		}
		if stub.runCalls != 1 || !strings.Contains(res.Content, "via-default-service") {
			t.Fatalf("expected RunThroughService default path, calls=%d res=%+v", stub.runCalls, res)
		}
	})
}

func TestBashReceiptFields(t *testing.T) {
	r := &sandbox.CommandResult{
		ExitCode:        3,
		FailureKind:     sandbox.FailureProcessFailed,
		StdoutPreview:   "OUT",
		StderrPreview:   "ERR",
		CombinedPreview: "OUT\nERR",
		Err:             errors.New("exit status 3"),
	}
	rc := bashReceipt(r)
	if rc == nil || rc.Tool != "Bash" || rc.ExitCode == nil || *rc.ExitCode != 3 || rc.Stdout != "OUT" || rc.Stderr != "ERR" || !rc.IsError {
		t.Fatalf("unexpected receipt: %+v", rc)
	}

	okRc := bashReceipt(&sandbox.CommandResult{ExitCode: 0, StdoutPreview: "ok"})
	if okRc.IsError || okRc.ExitCode == nil || *okRc.ExitCode != 0 || okRc.Stdout != "ok" {
		t.Fatalf("unexpected success receipt: %+v", okRc)
	}

	nilRc := bashReceipt(nil)
	if nilRc == nil || !nilRc.IsError || nilRc.Tool != "Bash" {
		t.Fatalf("expected non-nil error receipt for nil result, got %+v", nilRc)
	}

	// 通过 Call 验证回执取截断前 StdoutPreview/StderrPreview 而非 CombinedPreview。
	fake := &fakeToolSandbox{
		res: &sandbox.CommandResult{
			ExitCode:        5,
			FailureKind:     sandbox.FailureProcessFailed,
			StdoutPreview:   "raw-stdout",
			StderrPreview:   "raw-stderr",
			CombinedPreview: "merged-preview",
		},
		err: errors.New("exit status 5"),
	}
	res, err := NewBashTool().Call(context.Background(), json.RawMessage(`{"command":"exit 5"}`), &tool.ToolContext{Sandbox: fake})
	if err != nil {
		t.Fatalf("Call err: %v", err)
	}
	if res.Receipt == nil || res.Receipt.Stdout != "raw-stdout" || res.Receipt.Stderr != "raw-stderr" {
		t.Fatalf("receipt did not use StdoutPreview/StderrPreview: %+v", res.Receipt)
	}
}
