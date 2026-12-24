package k8sshell

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

func TestThreeLeasesSameShellDistinctWorkerNamesAndArchive(t *testing.T) {
	fk := newFakeKube()
	fd := newFakeDialer()
	stateDir := t.TempDir()
	fd.execFn = func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error) {
		ch := make(chan agentproto.ExecEvent, 2)
		ch <- agentproto.ExecEvent{Type: agentproto.ExecEventStdout, Data: []byte("marker-cmd:" + strings.Join(req.Command, " ") + "\n")}
		ch <- agentproto.ExecEvent{Type: agentproto.ExecEventExit, ExitCode: 0, DurationMs: 3}
		close(ch)
		return ch, nil
	}
	d := newTestDriver(t, fk, fd, func(c *Config) {
		c.StateDir = stateDir
		c.Pool.MaxShells = 4
	})
	ctx := context.Background()

	seenCNames := map[string]bool{}
	var firstShellName string
	for round := 0; round < 3; round++ {
		marker := fmt.Sprintf("lease-round-%d-output", round)
		fd.execFn = func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error) {
			ch := make(chan agentproto.ExecEvent, 2)
			ch <- agentproto.ExecEvent{Type: agentproto.ExecEventStdout, Data: []byte(marker)}
			ch <- agentproto.ExecEvent{Type: agentproto.ExecEventExit, ExitCode: 0, DurationMs: 2}
			close(ch)
			return ch, nil
		}
		inst, err := d.Acquire(ctx, poolAcquireSpec("td-seq"))
		if err != nil {
			t.Fatalf("round %d Acquire: %v", round, err)
		}
		sh := inst.(*Instance).shell
		if round == 0 {
			firstShellName = sh.name
		} else {
			if sh.name != firstShellName {
				t.Fatalf("round %d expected to reuse shell %s, got %s", round, firstShellName, sh.name)
			}
			if instStatus(inst).AcquirePath != sandbox.AcquirePoolHit {
				t.Fatalf("round %d expected pool-hit on recycled shell, got %s", round, instStatus(inst).AcquirePath)
			}
		}
		cn := instStatus(inst).ContainerName
		if seenCNames[cn] {
			t.Fatalf("worker container name reused across leases: %s", cn)
		}
		seenCNames[cn] = true

		mustExecOK(t, ctx, inst, "printf", marker)
		if err := inst.Release(ctx); err != nil {
			t.Fatalf("round %d Release: %v", round, err)
		}
		// Release 幂等
		if err := inst.Release(ctx); err != nil {
			t.Fatalf("second Release should be idempotent nil, got %v", err)
		}
		if !waitUntil(4*time.Second, func() bool { return instStatus(inst).SlotRecyclableMs > 0 }) {
			t.Fatalf("round %d slot did not finish recycling, status=%+v", round, instStatus(inst))
		}
		if instStatus(inst).Phase != "IdleClean" {
			t.Fatalf("clean slot expected IdleClean, got %+v", instStatus(inst))
		}
		if instStatus(inst).ReleaseAckMs <= 0 || instStatus(inst).SlotRecyclableMs < instStatus(inst).ReleaseAckMs {
			t.Fatalf("recycle ms should be >= release ack ms: %+v", instStatus(inst))
		}
		// 日志归档文件必须在盘且含本会话输出
		logPath := filepath.Join(stateDir, "sandbox-logs", firstShellName, cn+".log")
		content, rerr := os.ReadFile(logPath)
		if rerr != nil {
			t.Fatalf("archived log missing %s: %v", logPath, rerr)
		}
		if !strings.Contains(string(content), marker) {
			t.Fatalf("archived log %s missing session marker %q; content=%q instLog=%q", logPath, marker, string(content), inst.(*Instance).sessionLogSnapshot())
		}
	}
	if len(seenCNames) != 3 {
		t.Fatalf("expected 3 distinct container names, got %v", seenCNames)
	}
	if fk.createPodCalls != 1 {
		t.Fatalf("expected 1 shell Pod total across 3 sequential leases, got %d", fk.createPodCalls)
	}
	fk.mu.Lock()
	defer fk.mu.Unlock()
	if fk.podLogBeforeRemoveCount != 3 {
		t.Fatalf("PodLog must be fetched before worker removal for all 3 leases, got %d", fk.podLogBeforeRemoveCount)
	}
	for _, op := range fk.dynamicOps {
		for _, rm := range op.removed {
			if !strings.HasPrefix(rm, workerPrefix) || !rmInSet(seenCNames, rm) {
				t.Fatalf("removed unexpected container %q (keeper must never be removed)", rm)
			}
			if !op.removeHadStatus[rm] {
				t.Fatalf("removed %s without status.containerStatuses present", rm)
			}
		}
	}
}

func rmInSet(set map[string]bool, k string) bool { return set[k] }

func TestSessionReuseAndReleaseFence(t *testing.T) {
	fk := newFakeKube()
	fd := newFakeDialer()
	d := newTestDriver(t, fk, fd, nil)
	ctx := context.Background()

	inst, err := d.Acquire(ctx, poolAcquireSpec("td-sess"))
	if err != nil {
		t.Fatal(err)
	}
	cname := instStatus(inst).ContainerName
	fd.mu.Lock()
	var agentClient *fakeAgentClient
	for addr, list := range fd.byAddr {
		_ = addr
		if len(list) > 0 {
			agentClient = list[0]
		}
	}
	fd.mu.Unlock()
	if agentClient == nil {
		t.Fatal("no agent client dialed")
	}

	for i := 0; i < 3; i++ {
		mustExecOK(t, ctx, inst, "echo", fmt.Sprint(i))
	}
	if instStatus(inst).ContainerName != cname {
		t.Fatal("session Exec must reuse same dynamic worker container")
	}
	if got := agentClient.execCalls.Load(); got != 3 {
		t.Fatalf("expected 3 underlying Exec calls, got %d", got)
	}
	// 会话内多次 Exec 只做过 1 次 add worker 动态 PUT
	fk.mu.Lock()
	dynOps := len(fk.dynamicOps)
	fk.mu.Unlock()
	if dynOps != 1 {
		t.Fatalf("expected only 1 dynamic PUT op during session execs, got %d", dynOps)
	}

	// SetLease 绑定与 Release fence 调用 epoch 单调递增
	agentClient.mu.Lock()
	leaseCalls := append([]setLeaseCall(nil), agentClient.setLeaseCalls...)
	agentClient.mu.Unlock()
	if len(leaseCalls) != 1 || leaseCalls[0].containerName != cname || leaseCalls[0].leaseID != inst.Lease().ID {
		t.Fatalf("SetLease bind call mismatch: %+v", leaseCalls)
	}

	if err := inst.Release(ctx); err != nil {
		t.Fatal(err)
	}
	execAfterRelease, errAfter := inst.Exec(ctx, sandbox.CommandSpec{Args: []string{"echo", "after-release"}})
	if errAfter == nil || !errors.Is(errAfter, sandbox.ErrLeaseFenced) {
		t.Fatalf("Exec after Release must fail with ErrLeaseFenced, got %v", errAfter)
	}
	if execAfterRelease.FailureKind != sandbox.FailureLeaseFenced {
		t.Fatalf("Exec after Release FailureKind=%s want %s", execAfterRelease.FailureKind, sandbox.FailureLeaseFenced)
	}
	if got := agentClient.execCalls.Load(); got != 3 {
		t.Fatalf("fenced Exec must NOT reach underlying client.Exec (got total %d)", got)
	}
	if instStatus(inst).Phase != "CleaningSlot" && instStatus(inst).Phase != "IdleClean" {
		t.Fatalf("unexpected post-Release phase: %s", instStatus(inst).Phase)
	}

	// supervisor 主动返回 lease_fenced 错误码时也映射 FailureLeaseFenced 且壳退役不回池
	inst2, err := d.Acquire(ctx, poolAcquireSpec("td-sess"))
	if err != nil {
		t.Fatal(err)
	}
	inst2i := inst2.(*Instance)
	sh2Name := inst2i.shell.name
	inst2i.client.(*fakeAgentClient).execFn = func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error) {
		ch := make(chan agentproto.ExecEvent, 1)
		ch <- agentproto.ExecEvent{Type: agentproto.ExecEventError, Code: "lease_fenced", Message: "epoch fenced by server"}
		close(ch)
		return ch, nil
	}
	r2, err2 := inst2.Exec(ctx, sandbox.CommandSpec{Args: []string{"id"}})
	if err2 == nil || !errors.Is(err2, sandbox.ErrLeaseFenced) || r2.FailureKind != sandbox.FailureLeaseFenced {
		t.Fatalf("server lease_fenced must map FailureLeaseFenced+ErrLeaseFenced, got res=%+v err=%v", r2, err2)
	}
	_ = inst2.Release(ctx)
	if !waitUntil(4*time.Second, func() bool {
		_, gerr := fk.GetPod(ctx, fk.ns, sh2Name)
		return gerr != nil && isStatusCode(gerr, 404)
	}) {
		t.Fatalf("lease_fenced shell %s must be retired/deleted, not reused", sh2Name)
	}
}

func TestExit42PassthroughAndOutputTruncation(t *testing.T) {
	fk := newFakeKube()
	fd := newFakeDialer()
	fd.execFn = func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error) {
		ch := make(chan agentproto.ExecEvent, 3)
		ch <- agentproto.ExecEvent{Type: agentproto.ExecEventStdout, Data: []byte("partial-stdout")}
		ch <- agentproto.ExecEvent{Type: agentproto.ExecEventStderr, Data: []byte("stderr-boom")}
		ch <- agentproto.ExecEvent{Type: agentproto.ExecEventExit, ExitCode: 42, FailureKind: "process_failed", DurationMs: 7}
		close(ch)
		return ch, nil
	}
	d := newTestDriver(t, fk, fd, nil)
	ctx := context.Background()

	inst, err := d.Acquire(ctx, poolAcquireSpec("td-exit42"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := inst.Exec(ctx, sandbox.CommandSpec{Args: []string{"/bin/sh", "-c", "exit 42"}})
	if err == nil {
		t.Fatal("exit 42 must return non-nil err")
	}
	if res.ExitCode != 42 || res.FailureKind != sandbox.FailureProcessFailed || res.Err == nil {
		t.Fatalf("exit 42 must be passed through: exit=%d kind=%s err=%v", res.ExitCode, res.FailureKind, res.Err)
	}
	if res.StdoutPreview != "partial-stdout" || res.StderrPreview != "stderr-boom" {
		t.Fatalf("stdout/stderr preview mismatch: %+v", res)
	}
	if res.SetupDuration != 0 {
		t.Fatalf("Driver must leave SetupDuration=0 for outer Service, got %v", res.SetupDuration)
	}

	// 普通业务进程非零退出不退役壳：Release 后槽位仍正常回 idle_clean
	shName := inst.(*Instance).shell.name
	_ = inst.Release(ctx)
	if !waitUntil(4*time.Second, func() bool { return instStatus(inst).Phase == "IdleClean" }) {
		t.Fatalf("process_failed exit 42 shell should recycle to IdleClean, got %+v (shell %s)", instStatus(inst), shName)
	}

	// 本地 OutputMaxBytes 截断标记
	inst2, err := d.Acquire(ctx, poolAcquireSpec("td-trunc"))
	if err != nil {
		t.Fatal(err)
	}
	inst2i := inst2.(*Instance)
	inst2i.client.(*fakeAgentClient).execFn = func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error) {
		ch := make(chan agentproto.ExecEvent, 2)
		ch <- agentproto.ExecEvent{Type: agentproto.ExecEventStdout, Data: []byte(strings.Repeat("x", 4096))}
		ch <- agentproto.ExecEvent{Type: agentproto.ExecEventExit, ExitCode: 0, DurationMs: 1}
		close(ch)
		return ch, nil
	}
	spec := sandbox.CommandSpec{Args: []string{"cat", "big"}}
	spec.Limits.OutputMaxBytes = 128
	rTrunc, errT := inst2.Exec(ctx, spec)
	if errT != nil || !rTrunc.OutputTruncated {
		t.Fatalf("expected OutputTruncated=true with nil err, got truncated=%v err=%v", rTrunc.OutputTruncated, errT)
	}
	if int64(len(rTrunc.StdoutPreview)) > 128 {
		t.Fatalf("StdoutPreview exceeds OutputMaxBytes cap: %d", len(rTrunc.StdoutPreview))
	}
	_ = inst2.Release(ctx)
}

func TestTimeoutOOMOutputLimitRetireShellNotIdle(t *testing.T) {
	cases := []struct {
		name   string
		limits time.Duration
		execFn func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error)
		wantFK sandbox.FailureKind
	}{
		{
			name:   "timeout_hang",
			limits: 80 * time.Millisecond,
			execFn: func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error) {
				ch := make(chan agentproto.ExecEvent) // 永不返回事件，靠 Driver execCtx 超时
				go func() {
					<-ctx.Done()
					close(ch)
				}()
				return ch, nil
			},
			wantFK: sandbox.FailureTimeout,
		},
		{
			name: "supervisor_output_limit",
			execFn: func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error) {
				ch := make(chan agentproto.ExecEvent, 1)
				ch <- agentproto.ExecEvent{Type: agentproto.ExecEventExit, ExitCode: -1, FailureKind: "sandbox_output_limit", DurationMs: 5}
				close(ch)
				return ch, nil
			},
			wantFK: sandbox.FailureOutputLimit,
		},
		{
			name: "supervisor_oom",
			execFn: func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error) {
				ch := make(chan agentproto.ExecEvent, 1)
				ch <- agentproto.ExecEvent{Type: agentproto.ExecEventExit, ExitCode: 137, FailureKind: "sandbox_oom", DurationMs: 5}
				close(ch)
				return ch, nil
			},
			wantFK: sandbox.FailureOOM,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fk := newFakeKube()
			fd := newFakeDialer()
			fd.execFn = tc.execFn
			d := newTestDriver(t, fk, fd, nil)
			ctx := context.Background()

			inst, err := d.Acquire(ctx, poolAcquireSpec("td-dirty"))
			if err != nil {
				t.Fatal(err)
			}
			shName := inst.(*Instance).shell.name
			cname := instStatus(inst).ContainerName
			spec := sandbox.CommandSpec{Args: []string{"run", "cmd"}}
			spec.Limits.Timeout = tc.limits
			res, err := inst.Exec(ctx, spec)
			if err == nil || res.FailureKind != tc.wantFK {
				t.Fatalf("expected %s with non-nil err, got kind=%s err=%v", tc.wantFK, res.FailureKind, err)
			}
			_ = inst.Release(ctx)
			// 槽位回收后该壳必须被 DeletePod 退役，绝不回 idle_clean
			if !waitUntil(5*time.Second, func() bool {
				_, gerr := fk.GetPod(ctx, fk.ns, shName)
				return gerr != nil && isStatusCode(gerr, 404)
			}) {
				t.Fatalf("dirty shell %s was not retired after %s (status=%+v)", shName, tc.wantFK, instStatus(inst))
			}
			// 预热新壳（MinIdleShells=0）不能复用旧壳名/旧容器名
			instNext, err := d.Acquire(ctx, poolAcquireSpec("td-dirty"))
			if err != nil {
				t.Fatal(err)
			}
			if instNext.(*Instance).shell.name == shName || instStatus(instNext).ContainerName == cname {
				t.Fatal("dirty shell or container name must never be reused")
			}
			if sumShellState(d, ShellIdleClean) != 0 {
				t.Fatalf("no idle_clean shell should exist before new lease recycle, snapshot=%+v", d.PoolSnapshot())
			}
			_ = instNext.Release(ctx)
		})
	}
}

func TestRemoveStatusNeverClearsTimesOutAndDeleteFailureRetry(t *testing.T) {
	fk := newFakeKube()
	fd := newFakeDialer()
	// remove PUT 后 status 迟迟不消失 -> cleanTimeout（min(30s, max(StartupTimeout,1s)) = 1s）超时退役
	fk.removeStatusClearPolls = 100000
	d := newTestDriver(t, fk, fd, func(c *Config) {
		c.StartupTimeout = 500 * time.Millisecond
	})
	ctx := context.Background()

	inst, err := d.Acquire(ctx, poolAcquireSpec("td-stuck"))
	if err != nil {
		t.Fatal(err)
	}
	sh := inst.(*Instance).shell
	shName := sh.name
	_ = inst.Release(ctx)
	if !waitUntil(5*time.Second, func() bool {
		_, gerr := fk.GetPod(ctx, fk.ns, shName)
		return gerr != nil && isStatusCode(gerr, 404)
	}) {
		t.Fatalf("shell with stuck container status must be retired, status=%+v", instStatus(inst))
	}
	if sumShellState(d, ShellIdleClean) != 0 {
		t.Fatal("timed-out cleanup must never put shell back into idle_clean")
	}

	// 下一壳模拟 DeletePod 失败：壳保留在桶内 retiring 状态且可从 retires 重试删除
	fk.mu.Lock()
	fk.failDeletePodErr = &k8sclient.StatusError{Code: 500, Reason: "InternalError", Message: "injected delete failure"}
	fk.mu.Unlock()
	inst2, err := d.Acquire(ctx, poolAcquireSpec("td-del"))
	if err != nil {
		t.Fatal(err)
	}
	sh2 := inst2.(*Instance).shell
	if err := d.Destroy(ctx, inst2.ID(), "force destroy"); err == nil {
		t.Fatal("Destroy must surface DeletePod failure")
	}
	d.mu.Lock()
	_, stillInBucket := d.buckets[sh2.bucketKey].shells[sh2.name]
	d.mu.Unlock()
	if !stillInBucket {
		t.Fatal("failed-delete shell must remain in bucket for retry (not silently dropped)")
	}
	d.mu.Lock()
	st2 := sh2.state
	d.mu.Unlock()
	if st2 != ShellRetiring {
		t.Fatalf("failed-delete shell state must be %s, got %s", ShellRetiring, st2)
	}
	// 故障恢复后 ReconcileOnce 重试删除 retiring 壳成功
	fk.mu.Lock()
	fk.failDeletePodErr = nil
	fk.mu.Unlock()
	if err := d.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(2*time.Second, func() bool {
		_, gerr := fk.GetPod(ctx, fk.ns, sh2.name)
		return gerr != nil && isStatusCode(gerr, 404)
	}) {
		t.Fatal("ReconcileOnce should retry and delete previously failed retiring shell")
	}
}

func TestPreRemoveWithoutStatusNeverForceRemoves(t *testing.T) {
	// 构造 worker 已 Running 但随后 status 从 containerStatuses 丢失（始终无上报记录）的壳：
	// recycleSlot 在 preRemoveStatusTimeout 内确认不到 status 时必须不强删容器，直接退役整壳。
	fk := newFakeKube()
	fd := newFakeDialer()
	d := newTestDriver(t, fk, fd, nil)
	ctx := context.Background()
	inst, err := d.Acquire(ctx, poolAcquireSpec("td-nostatus"))
	if err != nil {
		t.Fatal(err)
	}
	shName := inst.(*Instance).shell.name
	cname := instStatus(inst).ContainerName

	fk.mu.Lock()
	st := fk.pods[fk.ns+"/"+shName]
	out := st.pod.Status.ContainerStatuses[:0]
	for _, cs := range st.pod.Status.ContainerStatuses {
		if cs.Name != cname {
			out = append(out, cs)
		}
	}
	st.pod.Status.ContainerStatuses = out
	delete(st.workerReadyPoll, cname)
	putsBefore := fk.updateWrapperCalls
	fk.mu.Unlock()

	d.mu.Lock()
	d.preRemoveStatusTimeout = 80 * time.Millisecond
	d.mu.Unlock()

	if err := inst.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(4*time.Second, func() bool {
		_, gerr := fk.GetPod(ctx, fk.ns, shName)
		return gerr != nil && isStatusCode(gerr, 404)
	}) {
		t.Fatalf("shell with missing worker status should be retired whole, status=%+v", instStatus(inst))
	}
	if got := fk.updateWrapperCalls; got != putsBefore {
		t.Fatalf("must NOT issue dynamic remove PUT when worker status was never reported (puts before=%d after=%d)", putsBefore, got)
	}
	// 本地硬防线：非 w- 容器名（如 sbx-keeper）绝不动态移除
	if err := d.dynamicRemoveWorker(ctx, shName, keeperName); err == nil {
		t.Fatal("dynamicRemoveWorker must refuse non-worker container locally")
	}
}
