package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
)

var (
	buildOnce sync.Once
	sharedBin string
	buildErr  error
	buildDir  string
)

func TestMain(m *testing.M) {
	code := m.Run()
	if buildDir != "" {
		_ = os.RemoveAll(buildDir)
	}
	os.Exit(code)
}

func supervisorBinary(t *testing.T) string {
	t.Helper()
	buildOnce.Do(func() {
		buildDir, buildErr = os.MkdirTemp("", "sandbox-supervisor-test-")
		if buildErr != nil {
			return
		}
		sharedBin = filepath.Join(buildDir, "sandbox-supervisor")
		cmd := exec.Command("go", "build", "-trimpath", "-o", sharedBin, ".")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off", "GOTOOLCHAIN=local")
		if out, err := cmd.CombinedOutput(); err != nil {
			buildErr = errors.New("go build failed: " + string(out) + ": " + err.Error())
		}
	})
	if buildErr != nil {
		t.Fatalf("build supervisor binary: %v", buildErr)
	}
	return sharedBin
}

func TestRelayStdoutStderrExitCode(t *testing.T) {
	bin := supervisorBinary(t)
	cmd := exec.Command(bin, "--mode=relay", "--", "/bin/sh", "-c", "echo out; echo err >&2; exit 42")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("expected exit error, got %v (stdout=%q stderr=%q)", err, stdout.String(), stderr.String())
	}
	if ee.ExitCode() != 42 {
		t.Fatalf("exit code = %d, want 42", ee.ExitCode())
	}
	if stdout.String() != "out\n" {
		t.Fatalf("stdout = %q, want %q", stdout.String(), "out\n")
	}
	if stderr.String() != "err\n" {
		t.Fatalf("stderr = %q, want %q", stderr.String(), "err\n")
	}
}

func TestRelayTimeoutAndCwd(t *testing.T) {
	bin := supervisorBinary(t)
	t.Run("timeout", func(t *testing.T) {
		start := time.Now()
		cmd := exec.Command(bin, "--mode=relay", "--timeout=1", "--", "/bin/sh", "-c", "sleep 10")
		err := cmd.Run()
		elapsed := time.Since(start)
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() == 0 {
			t.Fatalf("expected non-zero exit for timed-out relay, got %v", err)
		}
		if elapsed > 4*time.Second {
			t.Fatalf("timeout relay took too long: %v", elapsed)
		}
	})
	t.Run("cwd", func(t *testing.T) {
		dir := t.TempDir()
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			resolved = dir
		}
		cmd := exec.Command(bin, "--mode=relay", "--cwd", dir, "--", "/bin/sh", "-c", "pwd -P")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cwd relay failed: %v (%s)", err, out)
		}
		if strings.TrimSpace(string(out)) != resolved {
			t.Fatalf("pwd = %q, want %q", strings.TrimSpace(string(out)), resolved)
		}
	})
}

func TestSupervisorModeServeAndGracefulSignal(t *testing.T) {
	bin := supervisorBinary(t)
	readyFile := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command(bin, "--mode=supervisor", "--listen=127.0.0.1:0", "--ready-file="+readyFile)
	cmd.Env = append(os.Environ(), "SBX_TOKEN=sup-env-token-123")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	defer func() {
		_ = cmd.Process.Kill()
		select {
		case <-waitDone:
		case <-time.After(3 * time.Second):
		}
	}()

	lineCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdoutPipe)
		if sc.Scan() {
			lineCh <- sc.Text()
		}
	}()
	var line string
	select {
	case line = <-lineCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for listening line on stdout")
	}
	addr, ok := strings.CutPrefix(strings.TrimSpace(line), "listening on ")
	if !ok || addr == "" {
		t.Fatalf("unexpected stdout line %q", line)
	}
	if data, err := os.ReadFile(readyFile); err != nil || string(data) != "ready" {
		t.Fatalf("ready file not written correctly: data=%q err=%v", data, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cli, err := agentproto.Dial(ctx, addr, "sup-env-token-123")
	if err != nil {
		t.Fatalf("dial supervisor: %v (stderr=%s)", err, stderr.String())
	}
	ch, err := cli.Exec(ctx, agentproto.ExecRequest{Command: []string{"/bin/echo", "hi"}})
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	var got strings.Builder
	var exitCode = -1
	for ev := range ch {
		if ev.Type == agentproto.ExecEventStdout {
			got.Write(ev.Data)
		}
		if ev.Type == agentproto.ExecEventExit {
			exitCode = ev.ExitCode
		}
	}
	_ = cli.Close()
	if exitCode != 0 || got.String() != "hi\n" {
		t.Fatalf("exec got exit=%d stdout=%q", exitCode, got.String())
	}

	if _, err := agentproto.Dial(ctx, addr, "bad-token-999"); agentproto.ErrorCode(err) != agentproto.ErrCodeUnauthorized {
		t.Fatalf("expected unauthorized for wrong token, got %v", err)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("expected clean exit 0 on SIGTERM, got %v (stderr=%s)", err, stderr.String())
		}
	case <-time.After(4 * time.Second):
		t.Fatal("supervisor did not exit cleanly on SIGTERM within 4s")
	}
}
