package agentproto

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startTestServer(t *testing.T, cfg ServerConfig) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln, cfg) }()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Serve returned %v, want nil after ctx cancel", err)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("Serve did not return within 5s after ctx cancel")
		}
	})
	return ln.Addr().String()
}

func dialTestClient(t *testing.T, addr, token string) Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, addr, token)
	if err != nil {
		t.Fatalf("Dial(%q) failed: %v", addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func testCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// collectStream 读取直到 channel 关闭，返回所有事件、终止事件数、stdout 与 stderr 文本。
func collectStream(ch <-chan ExecEvent) (events []ExecEvent, terminals int, stdout, stderr []byte) {
	for ev := range ch {
		events = append(events, ev)
		switch ev.Type {
		case ExecEventStdout:
			stdout = append(stdout, ev.Data...)
		case ExecEventStderr:
			stderr = append(stderr, ev.Data...)
		case ExecEventExit, ExecEventError:
			terminals++
		}
	}
	return
}

func TestHandshakeTokenAuth(t *testing.T) {
	const goodToken = "correct-token-for-test"
	const badToken = "bad-token-should-not-leak-xyz"
	addr := startTestServer(t, ServerConfig{Token: goodToken})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, err := Dial(ctx, addr, goodToken)
	if err != nil {
		t.Fatalf("valid token handshake failed: %v", err)
	}
	_ = c.Close()

	c2, err := Dial(ctx, addr, badToken)
	if err == nil {
		if c2 != nil {
			_ = c2.Close()
		}
		t.Fatal("wrong token handshake unexpectedly succeeded")
	}
	if c2 != nil {
		t.Fatal("expected nil client on failed handshake")
	}
	var ae *Error
	if !errors.As(err, &ae) {
		t.Fatalf("expected *Error, got %T: %v", err, err)
	}
	if ae.Code != ErrCodeUnauthorized {
		t.Fatalf("error code = %q, want %q", ae.Code, ErrCodeUnauthorized)
	}
	if strings.Contains(err.Error(), badToken) || strings.Contains(ae.Message, badToken) {
		t.Fatal("error message leaked token")
	}

	// 空 token 对配置了 token 的服务端同样应拒绝。
	if _, err := Dial(ctx, addr, ""); ErrorCode(err) != ErrCodeUnauthorized {
		t.Fatalf("empty token against protected server: got err %v", err)
	}
}

func TestPingAndCloseSemantics(t *testing.T) {
	addr := startTestServer(t, ServerConfig{})
	c := dialTestClient(t, addr, "")

	rtt, err := c.Ping(testCtx(t))
	if err != nil {
		t.Fatalf("Ping failed: %v", err)
	}
	if rtt <= 0 {
		t.Fatalf("Ping rtt = %v, want > 0", rtt)
	}

	if err := c.Close(); err != nil {
		t.Fatalf("first Close returned %v", err)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("second (idempotent) Close returned %v", err)
	}

	ctx := testCtx(t)
	if _, err := c.Ping(ctx); err == nil {
		t.Fatal("Ping after Close returned nil error")
	}
	if _, err := c.Exec(ctx, ExecRequest{Command: []string{"/bin/true"}}); err == nil {
		t.Fatal("Exec after Close returned nil error")
	}
	if err := c.SetLease(ctx, "c", "l", 1); err == nil {
		t.Fatal("SetLease after Close returned nil error")
	}
}

func TestSetLeaseFencing(t *testing.T) {
	addr := startTestServer(t, ServerConfig{})
	c := dialTestClient(t, addr, "")
	ctx := testCtx(t)

	if err := c.SetLease(ctx, "cont-a", "L2", 2); err != nil {
		t.Fatalf("SetLease epoch=2 failed: %v", err)
	}
	err := c.SetLease(ctx, "cont-a", "L1", 1)
	if err == nil || ErrorCode(err) != ErrCodeLeaseFenced {
		t.Fatalf("stale SetLease epoch=1 err = %v, want code lease_fenced", err)
	}
	// epoch 相同但不同 leaseID 也视为 stale。
	if err := c.SetLease(ctx, "cont-a", "L-other", 2); ErrorCode(err) != ErrCodeLeaseFenced {
		t.Fatalf("same-epoch different leaseID SetLease err = %v, want lease_fenced", err)
	}

	// 当前租约未被覆盖：默认填充最近成功 lease 的 Exec 仍成功。
	ch, err := c.Exec(ctx, ExecRequest{Command: []string{"/bin/echo", "lease-ok"}})
	if err != nil {
		t.Fatalf("Exec after rejected SetLease failed to start: %v", err)
	}
	_, terms, stdout, _ := collectStream(ch)
	if terms != 1 || string(stdout) != "lease-ok\n" {
		t.Fatalf("expected one clean exit with lease-ok output, terms=%d stdout=%q", terms, stdout)
	}
	// 显式 epoch=2 / lease=L2 也成功。
	ch2, err := c.Exec(ctx, ExecRequest{Command: []string{"/bin/echo", "explicit"}, LeaseID: "L2", Epoch: 2})
	if err != nil {
		t.Fatalf("explicit L2 exec failed: %v", err)
	}
	_, _, out2, _ := collectStream(ch2)
	if string(out2) != "explicit\n" {
		t.Fatalf("explicit exec stdout = %q", out2)
	}

	// 旧 epoch 的 Exec 被服务端 fence 拒绝且不启动子进程。
	marker := filepath.Join(t.TempDir(), "should-not-exist")
	ch3, err := c.Exec(ctx, ExecRequest{Command: []string{"/usr/bin/touch", marker}, LeaseID: "L1", Epoch: 1})
	if err != nil {
		t.Fatalf("stale exec RPC failed before reaching server: %v", err)
	}
	evs, terms3, _, _ := collectStream(ch3)
	if terms3 != 1 || len(evs) != 1 || evs[0].Type != ExecEventError || evs[0].Code != ErrCodeLeaseFenced {
		t.Fatalf("expected single lease_fenced error event, got %+v (terms=%d)", evs, terms3)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("fenced exec must not run child process; marker stat err=%v", err)
	}
}

func TestExecStdoutStderrExit42(t *testing.T) {
	addr := startTestServer(t, ServerConfig{})
	c := dialTestClient(t, addr, "")
	ch, err := c.Exec(testCtx(t), ExecRequest{Command: []string{"/bin/sh", "-c", "echo hello-out; echo hello-err >&2; exit 42"}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	evs, terminals, stdout, stderr := collectStream(ch)
	if !strings.Contains(string(stdout), "hello-out") {
		t.Fatalf("stdout missing hello-out: %q", stdout)
	}
	if !strings.Contains(string(stderr), "hello-err") {
		t.Fatalf("stderr missing hello-err: %q", stderr)
	}
	if terminals != 1 || len(evs) == 0 {
		t.Fatalf("expected exactly 1 terminal event, got terminals=%d events=%d", terminals, len(evs))
	}
	last := evs[len(evs)-1]
	if last.Type != ExecEventExit {
		t.Fatalf("last event type = %s, want ExecEventExit", last.Type)
	}
	if last.ExitCode != 42 || last.FailureKind != FailureKindProcessFailed {
		t.Fatalf("exit=%d failureKind=%q, want exit=42 failureKind=%q", last.ExitCode, last.FailureKind, FailureKindProcessFailed)
	}
	if last.DurationMs < 0 {
		t.Fatalf("negative DurationMs %d", last.DurationMs)
	}
}

func TestExecCwdEnvAndTokenIsolation(t *testing.T) {
	addr := startTestServer(t, ServerConfig{})
	c := dialTestClient(t, addr, "")

	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		resolved = dir
	}
	const secret = "supersecret-dummy-token-456"
	t.Setenv("SBX_TOKEN", secret)
	t.Setenv("PARENT_ONLY", "old-value")

	script := "pwd -P; echo $FOO; echo $PARENT_ONLY; echo ${SBX_TOKEN:-unset}"
	ch, err := c.Exec(testCtx(t), ExecRequest{
		Command: []string{"/bin/sh", "-c", script},
		Cwd:     dir,
		Env:     []string{"FOO=bar", "PARENT_ONLY=new-value"},
	})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	_, terminals, stdout, _ := collectStream(ch)
	if terminals != 1 {
		t.Fatalf("terminals = %d, want 1", terminals)
	}
	got := string(stdout)
	if strings.Contains(got, secret) {
		t.Fatal("SBX_TOKEN leaked into child environment output")
	}
	lines := strings.Split(strings.TrimSpace(got), "\n")
	want := []string{resolved, "bar", "new-value", "unset"}
	if len(lines) != len(want) {
		t.Fatalf("unexpected output lines: %q", lines)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("line %d = %q, want %q (full=%q)", i, lines[i], want[i], lines)
		}
	}
}

func TestExecTimeout(t *testing.T) {
	addr := startTestServer(t, ServerConfig{})
	c := dialTestClient(t, addr, "")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	start := time.Now()
	ch, err := c.Exec(ctx, ExecRequest{Command: []string{"sleep", "10"}, TimeoutMs: 200})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	var exitEv *ExecEvent
	var terminals int
	for ev := range ch {
		if ev.Type == ExecEventExit {
			e := ev
			exitEv = &e
			terminals++
		} else if ev.Type == ExecEventError {
			terminals++
		}
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("timeout exec took %v, want < 2s", elapsed)
	}
	if terminals != 1 || exitEv == nil {
		t.Fatalf("expected 1 terminal Exit event, terminals=%d exitEv=%v", terminals, exitEv)
	}
	if exitEv.FailureKind != FailureKindTimeout {
		t.Fatalf("FailureKind = %q, want %q", exitEv.FailureKind, FailureKindTimeout)
	}
	if exitEv.ExitCode == 0 {
		t.Fatal("expected non-zero exit code on timeout kill")
	}
}

func TestExecOutputLimit(t *testing.T) {
	addr := startTestServer(t, ServerConfig{})
	c := dialTestClient(t, addr, "")
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	start := time.Now()
	ch, err := c.Exec(ctx, ExecRequest{Command: []string{"head", "-c", "2000000", "/dev/zero"}, OutputMaxBytes: 65536})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	var totalBytes int64
	var failureKind string
	terminals := 0
	for ev := range ch {
		switch ev.Type {
		case ExecEventStdout, ExecEventStderr:
			totalBytes += int64(len(ev.Data))
		case ExecEventExit:
			terminals++
			failureKind = ev.FailureKind
		case ExecEventError:
			terminals++
		}
	}
	elapsed := time.Since(start)
	if elapsed > 3*time.Second {
		t.Fatalf("output limit test took %v, want < 3s", elapsed)
	}
	if totalBytes > 65536 || totalBytes == 0 {
		t.Fatalf("received total output bytes = %d, want 0 < n <= 65536", totalBytes)
	}
	if terminals != 1 || failureKind != FailureKindOutputLimit {
		t.Fatalf("terminals=%d failureKind=%q, want 1 and %q", terminals, failureKind, FailureKindOutputLimit)
	}
}

func TestEmptyCommandAndSpawnFailed(t *testing.T) {
	addr := startTestServer(t, ServerConfig{})
	c := dialTestClient(t, addr, "")
	ctx := testCtx(t)

	if ch, err := c.Exec(ctx, ExecRequest{Command: nil}); err == nil || ch != nil {
		t.Fatal("nil Command must return (nil, error) locally")
	}
	if ch, err := c.Exec(ctx, ExecRequest{Command: []string{""}}); err == nil || ch != nil {
		t.Fatal("empty Command[0] must return (nil, error) locally")
	}

	// cwd 不存在 -> Start 失败 -> 单个 spawn_failed Error 事件，无 Exit 事件。
	ch, err := c.Exec(ctx, ExecRequest{Command: []string{"/bin/true"}, Cwd: filepath.Join(t.TempDir(), "no-such-dir")})
	if err != nil {
		t.Fatalf("Exec RPC: %v", err)
	}
	evs, terms, _, _ := collectStream(ch)
	if terms != 1 || len(evs) != 1 || evs[0].Type != ExecEventError || evs[0].Code != ErrCodeSpawnFailed {
		t.Fatalf("expected 1 spawn_failed Error event, got %+v (terms=%d)", evs, terms)
	}
}
