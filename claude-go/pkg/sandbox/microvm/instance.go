//go:build linux

package microvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
)

// Instance 绑定单一租约的 microVM 句柄；同一租约内可多次 Exec（SessionReuse=true）。
// Release 后立即 fence 新 Exec，并在后台对温槽做 loadvm 全量干净快照恢复（内存+文件系统均回到快照点）。
type Instance struct {
	drv            *Driver
	slot           *slot
	id             string
	lease          sandbox.Lease
	trustDomain    string
	acquirePath    string
	defaultTimeout time.Duration
	claimMs        float64

	mu          sync.Mutex
	client      agentproto.Client
	released    bool
	status      sandbox.InstanceStatus
	execMu      sync.Mutex
	releaseOnce sync.Once
	releaseErr  error
}

func (i *Instance) ID() string           { return i.id }
func (i *Instance) Lease() sandbox.Lease { return i.lease }

func (i *Instance) Status() sandbox.InstanceStatus {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.status
}

func (i *Instance) ReadFile(ctx context.Context, path string, w io.Writer) error {
	return fmt.Errorf("%w: microvm FileAPI is not supported; use Exec", sandbox.ErrCapabilityMissing)
}

func (i *Instance) WriteFile(ctx context.Context, path string, r io.Reader) error {
	return fmt.Errorf("%w: microvm FileAPI is not supported; use Exec", sandbox.ErrCapabilityMissing)
}

func (i *Instance) makeFencedResult(spec sandbox.CommandSpec) (*sandbox.CommandResult, error) {
	err := fmt.Errorf("%w: instance %s lease released or fenced", sandbox.ErrLeaseFenced, i.id)
	res := &sandbox.CommandResult{
		ID:             spec.ID,
		Runtime:        DriverName,
		DriverName:     DriverName,
		Purpose:        spec.Purpose,
		Cwd:            spec.Cwd,
		Args:           append([]string(nil), spec.Args...),
		ExitCode:       -1,
		FailureKind:    sandbox.FailureLeaseFenced,
		AcquirePath:    i.acquirePath,
		TrustDomain:    i.trustDomain,
		IsolationClass: string(sandbox.IsolationMicroVM),
		Err:            err,
		RuntimeDetail:  "lease fenced before exec",
	}
	return res, err
}

// effectiveCwd 把宿主工作目录映射到 guest 可写 tmpfs 目录 /tmp；显式 guest 路径原样保留。
func effectiveCwd(cwd string) string {
	cwd = strings.TrimSpace(cwd)
	if cwd == "" {
		return "/tmp"
	}
	if strings.HasPrefix(cwd, "/tmp") || strings.HasPrefix(cwd, "/root") || strings.HasPrefix(cwd, "/var/tmp") {
		return cwd
	}
	if fi, err := os.Stat(cwd); err == nil && fi.IsDir() {
		// 宿主真实目录（如 spec.normalized 注入的宿主 cwd）映射为 guest /tmp
		return "/tmp"
	}
	return "/tmp"
}

func (i *Instance) getClient(ctx context.Context) (agentproto.Client, error) {
	i.mu.Lock()
	if i.released {
		i.mu.Unlock()
		return nil, sandbox.ErrLeaseFenced
	}
	cl := i.client
	i.mu.Unlock()
	if cl != nil {
		return cl, nil
	}
	cl, err := i.drv.openLeaseClient(ctx, i.slot.port, i.lease)
	if err != nil {
		return nil, err
	}
	i.mu.Lock()
	if i.released {
		i.mu.Unlock()
		_ = cl.Close()
		return nil, sandbox.ErrLeaseFenced
	}
	i.client = cl
	i.mu.Unlock()
	i.drv.mu.Lock()
	if i.slot != nil && i.drv.slots[i.slot.id] == i.slot && i.slot.state == stActive {
		i.slot.client = cl
	}
	i.drv.mu.Unlock()
	return cl, nil
}

func (i *Instance) invalidateClient(cl agentproto.Client) {
	i.mu.Lock()
	if i.client == cl {
		i.client = nil
	}
	i.mu.Unlock()
	_ = cl.Close()
	i.drv.mu.Lock()
	if i.slot != nil && i.slot.client == cl {
		i.slot.client = nil
	}
	i.drv.mu.Unlock()
}

// Exec 通过 guest 内 cgroup wrapper 执行命令：施加 memory.max / pids.max / cpu.max 后 exec 原 argv。
// 超时主要由 supervisor 的 TimeoutMs 硬超时触发（杀整个进程组并回传 sandbox_timeout 退出帧）。
func (i *Instance) Exec(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	i.mu.Lock()
	valid := !i.released && i.status.Phase == "Active"
	i.mu.Unlock()
	if !valid {
		return i.makeFencedResult(spec)
	}

	i.execMu.Lock()
	defer i.execMu.Unlock()

	i.mu.Lock()
	stillValid := !i.released && i.status.Phase == "Active"
	i.mu.Unlock()
	if !stillValid {
		return i.makeFencedResult(spec)
	}

	base := &sandbox.CommandResult{
		ID:             spec.ID,
		Runtime:        DriverName,
		DriverName:     DriverName,
		Purpose:        spec.Purpose,
		Args:           append([]string(nil), spec.Args...),
		AcquirePath:    i.acquirePath,
		TrustDomain:    i.trustDomain,
		IsolationClass: string(sandbox.IsolationMicroVM),
		ExitCode:       -1,
	}
	if len(spec.Args) == 0 {
		err := errors.New("microvm: empty command args")
		base.FailureKind = sandbox.FailureSetup
		base.Err = err
		base.RuntimeDetail = err.Error()
		return base, err
	}

	timeout := spec.Limits.Timeout
	if timeout <= 0 {
		timeout = i.defaultTimeout
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	outputMax := spec.Limits.OutputMaxBytes
	if outputMax <= 0 {
		outputMax = i.drv.cfg.OutputMaxBytes
	}
	previewMax := spec.Limits.PreviewMaxBytes
	if previewMax <= 0 {
		previewMax = i.drv.cfg.PreviewMaxBytes
	}

	memMB := spec.Limits.MemoryMaxMB
	maxSafeMem := i.drv.cfg.MemoryMB - 96 // 留出 guest 内核 + supervisor 余量，保证 cgroup OOM 先于整机 OOM
	if maxSafeMem < 64 {
		maxSafeMem = 64
	}
	if memMB <= 0 || memMB > maxSafeMem {
		memMB = maxSafeMem
	}
	pidsMax := spec.Limits.PidsMax
	if pidsMax <= 0 {
		pidsMax = 512
	}
	cpuPct := spec.Limits.CPUQuotaPercent
	if cpuPct < 0 {
		cpuPct = 0
	}
	cwd := effectiveCwd(spec.Cwd)
	wrapCmd := make([]string, 0, 8+len(spec.Args))
	wrapCmd = append(wrapCmd, guestInitPath, "--exec",
		strconv.FormatInt(int64(memMB)*1024*1024, 10),
		strconv.Itoa(pidsMax), strconv.Itoa(cpuPct), "--")
	wrapCmd = append(wrapCmd, spec.Args...)

	req := agentproto.ExecRequest{
		RequestID:      "req-" + randHex(8),
		ContainerName:  "mvm-vm-" + i.slot.id,
		LeaseID:        i.lease.ID,
		Epoch:          i.lease.Epoch,
		Command:        wrapCmd,
		Cwd:            cwd,
		Env:            envPairs(spec.Env),
		Stdin:          spec.Stdin,
		TimeoutMs:      timeout.Milliseconds(),
		OutputMaxBytes: outputMax,
	}
	base.Cwd = cwd

	client, err := i.getClient(ctx)
	if err != nil {
		base.FailureKind = sandbox.FailureSetup
		base.Err = err
		base.RuntimeDetail = truncateDetail("connect supervisor: " + err.Error())
		return base, err
	}

	// 多给 5s 宽限让 supervisor 自身的 TimeoutMs 先触发并回传标准 timeout 退出帧。
	execCtx, cancel := context.WithTimeout(ctx, timeout+5*time.Second)
	defer cancel()

	wallStart := time.Now()
	ch, err := client.Exec(execCtx, req)
	if err != nil || ch == nil {
		i.invalidateClient(client)
		fk := sandbox.FailureSetup
		detail := "exec start failed"
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			fk = sandbox.FailureTimeout
			detail = "exec start timed out"
		} else if err != nil && errors.Is(err, sandbox.ErrLeaseFenced) {
			fk = sandbox.FailureLeaseFenced
			detail = "exec fenced by supervisor"
		} else if err != nil {
			detail = truncateDetail("exec start: " + err.Error())
		}
		base.FailureKind = fk
		if err != nil {
			base.Err = err
		} else {
			base.Err = errors.New("exec returned nil event channel")
		}
		base.RuntimeDetail = detail
		base.Duration = time.Since(wallStart)
		return base, base.Err
	}

	var stdoutBuf, stderrBuf []byte
	var outTruncated bool
	gotExit := false
	exitCode := 0
	fk := sandbox.FailureNone
	var innerDurationMs int64
	var streamErr error
	detailMsg := ""

loop:
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				if execCtx.Err() != nil {
					fk, exitCode, streamErr, detailMsg = i.classifyCtxDone(execCtx, timeout)
				} else {
					fk = sandbox.FailureRuntime
					exitCode = -1
					streamErr = errors.New("exec event stream closed before exit event")
					detailMsg = "exec stream closed unexpectedly"
				}
				i.invalidateClient(client)
				break loop
			}
			switch ev.Type {
			case agentproto.ExecEventStdout:
				var tr bool
				stdoutBuf, tr = appendCapped(stdoutBuf, ev.Data, outputMax)
				outTruncated = outTruncated || tr
			case agentproto.ExecEventStderr:
				var tr bool
				stderrBuf, tr = appendCapped(stderrBuf, ev.Data, outputMax)
				outTruncated = outTruncated || tr
			case agentproto.ExecEventExit:
				gotExit = true
				exitCode = ev.ExitCode
				fk = mapExecFailureKind(ev.FailureKind, ev.ExitCode)
				innerDurationMs = ev.DurationMs
				break loop
			case agentproto.ExecEventError:
				exitCode = -1
				if ev.Code == "lease_fenced" {
					fk = sandbox.FailureLeaseFenced
					streamErr = fmt.Errorf("%w: supervisor lease_fenced", sandbox.ErrLeaseFenced)
					detailMsg = "lease_fenced"
				} else {
					if ev.FailureKind != "" && ev.FailureKind != "process_failed" {
						fk = mapExecFailureKind(ev.FailureKind, -1)
					} else {
						fk = sandbox.FailureSetup
					}
					msg := ev.Message
					if ev.Code != "" {
						msg = ev.Code + ": " + msg
					}
					streamErr = errors.New(truncateDetail("supervisor exec error: " + msg))
					detailMsg = truncateDetail("supervisor error code=" + ev.Code)
				}
				i.invalidateClient(client)
				break loop
			}
		case <-execCtx.Done():
			fk, exitCode, streamErr, detailMsg = i.classifyCtxDone(execCtx, timeout)
			i.invalidateClient(client)
			break loop
		}
	}

	wallMs := msFloat(time.Since(wallStart))
	if !gotExit && streamErr == nil {
		streamErr = errors.New("command did not exit cleanly")
	}
	if gotExit {
		switch fk {
		case sandbox.FailureTimeout, sandbox.FailureOOM, sandbox.FailureOutputLimit, sandbox.FailureLeaseFenced:
			// 超时/OOM/超限后连接交给后台 reset；实例下次 Exec 自动重连（Release 后 loadvm 全量重置）。
			i.invalidateClient(client)
		}
		if fk != sandbox.FailureNone && fk != sandbox.FailureProcessFailed && exitCode == 0 {
			exitCode = -1
		}
		if fk != sandbox.FailureNone && streamErr == nil {
			switch fk {
			case sandbox.FailureProcessFailed:
				streamErr = fmt.Errorf("process exited with code %d", exitCode)
			case sandbox.FailureTimeout:
				streamErr = errors.New("sandbox command timed out")
			case sandbox.FailureOutputLimit:
				streamErr = errors.New("sandbox output limit exceeded")
			case sandbox.FailureOOM:
				streamErr = errors.New("sandbox process OOM killed (cgroup memory.max)")
			default:
				streamErr = fmt.Errorf("sandbox command failed (%s)", fk)
			}
		}
	}

	dur := time.Since(wallStart)
	if gotExit && innerDurationMs > 0 {
		dur = time.Duration(innerDurationMs) * time.Millisecond
	}
	var overheadMs float64
	if gotExit && innerDurationMs >= 0 && wallMs > float64(innerDurationMs) {
		overheadMs = wallMs - float64(innerDurationMs)
	}

	i.mu.Lock()
	i.status.LastUsedAt = time.Now()
	i.mu.Unlock()

	base.ExitCode = exitCode
	base.FailureKind = fk
	base.Duration = dur
	base.StdoutPreview = string(headBytes(stdoutBuf, previewMax))
	base.StderrPreview = string(headBytes(stderrBuf, previewMax))
	base.CombinedPreview = combinedPreview(stdoutBuf, stderrBuf, previewMax)
	base.OutputTruncated = outTruncated
	base.ExecOverheadMs = overheadMs
	base.RuntimeDetail = detailMsg
	base.Err = streamErr
	return base, base.Err
}

func (i *Instance) classifyCtxDone(execCtx context.Context, timeout time.Duration) (sandbox.FailureKind, int, error, string) {
	if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		return sandbox.FailureTimeout, -1, fmt.Errorf("sandbox command timed out after %s", timeout), "exec deadline exceeded"
	}
	return sandbox.FailureRuntime, -1, fmt.Errorf("exec context canceled: %w", execCtx.Err()), "exec context canceled"
}

// Release 幂等返回 release_ack（fence 新 exec + 关闭连接并下发回收指令），后台异步 loadvm 干净重置或退役销毁。
func (i *Instance) Release(ctx context.Context) error {
	i.releaseOnce.Do(func() {
		i.mu.Lock()
		i.released = true
		cl := i.client
		i.client = nil
		i.mu.Unlock()
		tFence := time.Now()
		if cl != nil {
			_ = cl.Close()
		}

		s := i.slot
		d := i.drv
		d.mu.Lock()
		if d.insts[i.id] == i {
			delete(d.insts, i.id)
		}
		var doRecycle, doRetire bool
		if s != nil && d.slots[s.id] == s && s.state == stActive {
			s.client = nil
			s.inst = nil
			s.lastReleaseAt = tFence
			if s.warm && !d.closed {
				s.state = stCleaning
				doRecycle = true
				d.wg.Add(1)
			} else if !d.closed {
				s.state = stRetiring
				doRetire = true
				d.wg.Add(1)
			}
		}
		d.mu.Unlock()

		ackMs := msFloat(time.Since(tFence))
		i.mu.Lock()
		i.status.ReleaseAckMs = ackMs
		if doRetire {
			i.status.Phase = "Retiring"
		} else if doRecycle {
			i.status.Phase = "CleaningSlot"
		} else {
			i.status.Phase = "Terminated"
		}
		i.mu.Unlock()

		d.emitPoolGauges()
		if doRecycle {
			go d.recycleWarmSlot(s, tFence)
		} else if doRetire {
			go func() { defer d.wg.Done(); d.retireSlot(s, tFence, true) }()
		}
	})
	return i.releaseErr
}
