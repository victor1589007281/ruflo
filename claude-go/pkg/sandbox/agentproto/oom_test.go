package agentproto

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseOOMKillCount(t *testing.T) {
	v, ok := parseOOMKillCount("low 0\nhigh 12\nmax 3\noom_kill 42\noom 5\n")
	if !ok || v != 42 {
		t.Fatalf("got (%d, %v), want (42, true)", v, ok)
	}
	if _, ok := parseOOMKillCount("high 1\n"); ok {
		t.Fatal("missing oom_kill field must return ok=false")
	}
	if _, ok := parseOOMKillCount("oom_kill bad\n"); ok {
		t.Fatal("non-numeric oom_kill must return ok=false")
	}
}

func TestExecReportsOOMWhenCgroupOOMKillIncreases(t *testing.T) {
	dir := t.TempDir()
	events := filepath.Join(dir, "memory.events")
	if err := os.WriteFile(events, []byte("high 0\noom_kill 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := cgroupMemoryEventsPath
	cgroupMemoryEventsPath = events
	defer func() { cgroupMemoryEventsPath = old }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	go func() {
		_ = Serve(sctx, ln, ServerConfig{Token: "tok-oom", Role: "supervisor"})
	}()

	cli, err := Dial(sctx, ln.Addr().String(), "tok-oom")
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	// 子进程启动后把模拟 cgroup 文件的 oom_kill 从 3 改成 4 并以退出码 137 退出。
	instr := fmt.Sprintf("echo 'high 0\noom_kill 4\n' > %s; exit 137", events)
	ch, err := cli.Exec(sctx, ExecRequest{
		RequestID: "req-oom-1", Command: []string{"sh", "-c", instr}, TimeoutMs: 4000,
	})
	if err != nil {
		t.Fatal(err)
	}
	var last *ExecEvent
	for ev := range ch {
		cp := ev
		last = &cp
	}
	if last == nil || last.Type != ExecEventExit {
		t.Fatalf("expected terminal exit event, got %+v", last)
	}
	if last.FailureKind != FailureKindOOM {
		t.Fatalf("failureKind = %q, want %q (exit=%d)", last.FailureKind, FailureKindOOM, last.ExitCode)
	}
}

func TestExecNormalNonZeroExitStaysProcessFailedWithoutOOMDelta(t *testing.T) {
	events := filepath.Join(t.TempDir(), "memory.events")
	if err := os.WriteFile(events, []byte("oom_kill 7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := cgroupMemoryEventsPath
	cgroupMemoryEventsPath = events
	defer func() { cgroupMemoryEventsPath = old }()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	go func() {
		_ = Serve(sctx, ln, ServerConfig{Token: "tok-oom2", Role: "supervisor"})
	}()
	cli, err := Dial(sctx, ln.Addr().String(), "tok-oom2")
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	ch, err := cli.Exec(sctx, ExecRequest{
		RequestID: "req-fail-1", Command: []string{"sh", "-c", "exit 42"}, TimeoutMs: 3000,
	})
	if err != nil {
		t.Fatal(err)
	}
	var last *ExecEvent
	for ev := range ch {
		cp := ev
		last = &cp
	}
	if last == nil || last.FailureKind != FailureKindProcessFailed || last.ExitCode != 42 {
		t.Fatalf("got %+v, want exit 42 process_failed", last)
	}
}

func TestExecWrapsChildWithOOMScoreAdj1000(t *testing.T) {
	if !childOOMScoreAdjSupported() {
		t.Skip("child oom_score_adj write not supported in this environment")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer scancel()
	go func() {
		_ = Serve(sctx, ln, ServerConfig{Token: "tok-adj", Role: "supervisor"})
	}()
	cli, err := Dial(sctx, ln.Addr().String(), "tok-adj")
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	ch, err := cli.Exec(sctx, ExecRequest{RequestID: "req-adj-1", Command: []string{"cat", "/proc/self/oom_score_adj"}, TimeoutMs: 4000})
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	var last *ExecEvent
	for ev := range ch {
		out.Write(ev.Data)
		cp := ev
		last = &cp
	}
	if last == nil || last.Type != ExecEventExit || last.ExitCode != 0 {
		t.Fatalf("expected exit 0, got %+v", last)
	}
	if strings.TrimSpace(out.String()) != "1000" {
		t.Fatalf("child oom_score_adj = %q, want 1000", strings.TrimSpace(out.String()))
	}
}
