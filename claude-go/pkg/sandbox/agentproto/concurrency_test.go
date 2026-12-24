package agentproto

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// processGoneOrZombie 判断进程已停止执行：要么已被回收（ESRCH），要么处于 zombie/dead 状态
// （孙进程被 reparent 后等待 PID 1 回收期间短暂处于 Z 状态，已不可能再执行任何指令）。
func processGoneOrZombie(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return errors.Is(err, syscall.ESRCH)
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	s := string(data)
	idx := strings.LastIndex(s, ") ")
	if idx >= 0 && idx+3 < len(s) {
		st := s[idx+2]
		return st == 'Z' || st == 'X'
	}
	return false
}

func readPIDsFromFile(t *testing.T, path string, count int, timeout time.Duration) []int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(path); err == nil {
			fields := strings.Fields(string(data))
			if len(fields) >= count {
				pids := make([]int, count)
				ok := true
				for i := 0; i < count; i++ {
					p, err := strconv.Atoi(fields[i])
					if err != nil || p <= 0 {
						ok = false
						break
					}
					pids[i] = p
				}
				if ok {
					return pids
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d PIDs in %s", count, path)
	return nil
}

func TestProcessGroupKillOnCancel(t *testing.T) {
	addr := startTestServer(t, ServerConfig{})
	c := dialTestClient(t, addr, "")
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pids")

	script := fmt.Sprintf(`sleep 30 & p1=$!; sleep 30 & p2=$!; echo "$$ $p1 $p2" > '%s'; wait`, pidFile)
	execCtx, cancelExec := context.WithCancel(context.Background())
	defer cancelExec()
	ch, err := c.Exec(execCtx, ExecRequest{Command: []string{"/bin/sh", "-c", script}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	// 直接子 sh 与两个 sleep 30 孙进程都在同一进程组。
	pids := readPIDsFromFile(t, pidFile, 3, 3*time.Second)

	cancelExec()
	// ctx 取消后客户端流 channel 会被关闭，不阻塞。
	deadline := time.Now().Add(time.Second)
	for ch != nil && time.Now().Before(deadline) {
		select {
		case _, ok := <-ch:
			if !ok {
				ch = nil
			}
		case <-time.After(20 * time.Millisecond):
		}
	}

	waitDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDeadline) {
		allGone := true
		for _, pid := range pids {
			if !processGoneOrZombie(pid) {
				allGone = false
				break
			}
		}
		if allGone {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	for _, pid := range pids {
		if !processGoneOrZombie(pid) {
			t.Errorf("process group member pid=%d still running after cancel", pid)
		}
	}
}

func TestDuplicateRequestIDDedup(t *testing.T) {
	addr := startTestServer(t, ServerConfig{Token: "dedup-tok"})
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatalf("raw dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReader(conn)
	fw := &frameWriter{w: conn}

	if err := fw.write(&Frame{Type: TypeHello, Version: ProtocolVersion, Role: "client", Token: "dedup-tok"}, 0); err != nil {
		t.Fatal(err)
	}
	f, err := readFrame(br, 0)
	if err != nil || f.Type != TypeHelloAck {
		t.Fatalf("handshake ack got frame=%+v err=%v", f, err)
	}

	dir := t.TempDir()
	sideFile := filepath.Join(dir, "side-effect")
	script := fmt.Sprintf("echo x >> '%s'; sleep 0.3", sideFile)
	reqID := "req-dedup-fixed-001"
	sendStart := func() {
		if err := fw.write(&Frame{
			Type:      TypeExecStart,
			RequestID: reqID,
			Exec:      &ExecRequest{RequestID: reqID, Command: []string{"/bin/sh", "-c", script}},
		}, 0); err != nil {
			t.Fatalf("write exec_start: %v", err)
		}
	}
	sendStart()
	time.Sleep(50 * time.Millisecond) // 第一条 exec 仍在运行
	sendStart()

	gotDup := false
	exitCount := 0
	var exitCode = -1
	for !gotDup || exitCount == 0 {
		f, err := readFrame(br, 0)
		if err != nil {
			t.Fatalf("read frame: %v (gotDup=%v exitCount=%d)", err, gotDup, exitCount)
		}
		if f.RequestID != reqID {
			continue
		}
		switch f.Type {
		case TypeError:
			if f.Code == ErrCodeDuplicateRequest {
				gotDup = true
			} else {
				t.Fatalf("unexpected error frame: code=%q", f.Code)
			}
		case TypeExit:
			exitCount++
			if f.Exit != nil {
				exitCode = f.Exit.ExitCode
			}
		}
	}
	if exitCount != 1 || exitCode != 0 {
		t.Fatalf("first request exitCount=%d exitCode=%d, want 1 and 0", exitCount, exitCode)
	}

	// 再确认后续窗口内没有多出来的第二个终止帧（exec 未被二次执行）。
	_ = conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	for {
		f, err := readFrame(br, 0)
		if err != nil {
			break // 超时无额外帧即符合预期
		}
		if f.Type == TypeExit || f.Type == TypeError {
			t.Fatalf("unexpected extra terminal frame: %+v", f)
		}
	}
	_ = conn.SetReadDeadline(time.Time{})

	data, err := os.ReadFile(sideFile)
	if err != nil {
		t.Fatalf("read side-effect file: %v", err)
	}
	if lines := strings.Count(strings.TrimSpace(string(data)), "x"); lines != 1 {
		t.Fatalf("side effect ran %d times, want exactly once (content=%q)", lines, data)
	}
}

func TestConcurrentMultiplexing(t *testing.T) {
	addr := startTestServer(t, ServerConfig{})
	c := dialTestClient(t, addr, "")
	ctx := testCtx(t)

	if err := c.SetLease(ctx, "cont-mux", "lease-mux", 7); err != nil {
		t.Fatalf("SetLease: %v", err)
	}

	const nExec = 20
	const nLines = 30
	errs := make(chan error, nExec+1)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 12; i++ {
			rtt, err := c.Ping(ctx)
			if err != nil || rtt <= 0 {
				errs <- fmt.Errorf("concurrent Ping #%d failed: rtt=%v err=%v", i, rtt, err)
				return
			}
		}
	}()

	for i := 0; i < nExec; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			// 纯 POSIX sh 循环产生带流唯一标记的有序行。
			script := fmt.Sprintf(`j=1; while [ $j -le %d ]; do echo "S%02d-L$j"; j=$((j+1)); done`, nLines, i)
			ch, err := c.Exec(ctx, ExecRequest{Command: []string{"/bin/sh", "-c", script}})
			if err != nil {
				errs <- fmt.Errorf("exec %d failed: %w", i, err)
				return
			}
			evs, terms, stdout, stderr := collectStream(ch)
			if terms != 1 || len(stderr) != 0 {
				errs <- fmt.Errorf("stream %d: terminals=%d stderr=%q", i, terms, stderr)
				return
			}
			var last *ExecEvent
			for k := range evs {
				if evs[k].Type == ExecEventExit {
					e := evs[k]
					last = &e
				} else if last != nil {
					errs <- fmt.Errorf("stream %d received event after Exit", i)
					return
				}
			}
			if last == nil || last.ExitCode != 0 || last.FailureKind != "" {
				errs <- fmt.Errorf("stream %d bad exit: %+v", i, last)
				return
			}
			lines := strings.Split(strings.TrimSuffix(string(stdout), "\n"), "\n")
			if len(lines) != nLines {
				errs <- fmt.Errorf("stream %d got %d lines, want %d", i, len(lines), nLines)
				return
			}
			for j, ln := range lines {
				want := fmt.Sprintf("S%02d-L%d", i, j+1)
				if ln != want {
					errs <- fmt.Errorf("stream %d line %d = %q, want %q (cross-stream mix or loss?)", i, j, ln, want)
					return
				}
			}
			errs <- nil
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}

func TestConnCloseKillsChildren(t *testing.T) {
	addr := startTestServer(t, ServerConfig{})
	c, err := Dial(testCtx(t), addr, "")
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	dir := t.TempDir()
	shFile := filepath.Join(dir, "sh.pid")
	gcFile := filepath.Join(dir, "gc.pid")

	script := fmt.Sprintf(`sleep 20 & echo $! > '%s'; echo $$ > '%s'; wait`, gcFile, shFile)
	_, err = c.Exec(context.Background(), ExecRequest{Command: []string{"/bin/sh", "-c", script}})
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	pids := readPIDsFromFile(t, gcFile, 1, 3*time.Second)
	shPids := readPIDsFromFile(t, shFile, 1, 3*time.Second)
	shPid, gcPid := shPids[0], pids[0]

	// 客户端在 sleep 20 中途直接断开连接（不发送 TypeCancel）。
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		// 直接子进程由服务端 cmd.Wait() 回收，必须彻底 ESRCH。
		directGone := errors.Is(syscall.Kill(shPid, 0), syscall.ESRCH)
		if directGone && processGoneOrZombie(gcPid) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("processes not cleaned up after client Close: shPid=%d killErr=%v, gcPid=%d gone=%v",
		shPid, syscall.Kill(shPid, 0), gcPid, processGoneOrZombie(gcPid))
}

func TestServeReadyFileAndLeaseSwitchCancelsOldExec(t *testing.T) {
	dir := t.TempDir()
	readyFile := filepath.Join(dir, "ready")
	addr := startTestServer(t, ServerConfig{ReadyFile: readyFile, Role: "custom-role"})
	var data []byte
	var err error
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		data, err = os.ReadFile(readyFile)
		if err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || string(data) != "ready" {
		t.Fatalf("ready file content=%q err=%v", data, err)
	}

	ctx := testCtx(t)
	c := dialTestClient(t, addr, "")
	if err := c.SetLease(ctx, "c", "lease-1", 1); err != nil {
		t.Fatalf("SetLease lease-1: %v", err)
	}
	// 旧 lease 的进程 sleeping，切换到新 leaseID 后应被自动清理并以 canceled 收尾。
	pidFile := filepath.Join(dir, "old.pid")
	ch, err := c.Exec(ctx, ExecRequest{Command: []string{"/bin/sh", "-c", fmt.Sprintf("echo $$ > '%s'; exec sleep 20", pidFile)}})
	if err != nil {
		t.Fatalf("Exec old lease: %v", err)
	}
	pids := readPIDsFromFile(t, pidFile, 1, 2*time.Second)

	if err := c.SetLease(ctx, "c", "lease-2", 2); err != nil {
		t.Fatalf("SetLease switch to lease-2: %v", err)
	}
	_, terms, _, _ := collectStream(ch)
	if terms != 1 {
		t.Fatalf("old lease exec terminals=%d, want 1", terms)
	}
	if err := syscall.Kill(pids[0], 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("old lease process pid=%d still present after lease switch, kill0=%v", pids[0], err)
	}
}
