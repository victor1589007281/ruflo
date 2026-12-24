package k8sshell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

// Instance 绑定单一租约的实例：内部持有动态 worker 容器名、当前 lease/epoch 与 supervisor 连接。
// 会话内多次 Exec 复用同一动态 worker 容器（Capabilities.SessionReuse=true），Release 后立即 fence 新 Exec。
type Instance struct {
	drv            *Driver
	id             string
	shell          *shell
	containerName  string
	image          string
	acquirePath    string
	trustDomain    string
	poolMode       sandbox.PoolMode
	lease          sandbox.Lease
	defaultCwd     string
	defaultTimeout time.Duration

	mu          sync.Mutex
	client      agentproto.Client
	released    bool
	retireShell bool // 超时/OOM/输出超限/lease_fenced/流断开等脏状态标记：Release 时退役整壳，绝不回 idle_clean
	status      sandbox.InstanceStatus

	execMu sync.Mutex // 同一会话串行执行命令

	logMu       sync.Mutex
	logBuf      []byte
	archivedMem string // cfg.StateDir 为空时的内存归档

	releaseOnce sync.Once
	releaseErr  error
}

func (i *Instance) ID() string           { return i.id }
func (i *Instance) Lease() sandbox.Lease { return i.lease }

// Status 导出方法供外层 Service 的 instStatusAcquirePath 读取真实 AcquirePath（pool-hit / shell-provision）。
func (i *Instance) Status() sandbox.InstanceStatus {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.status
}

// ReadFile / WriteFile：本后端 FileAPI=false（用户文件读写通过 Exec 命令完成，supervisor 协议不含专用文件 RPC），
// 诚实返回 ErrCapabilityMissing，不伪造文件能力。
func (i *Instance) ReadFile(ctx context.Context, path string, w io.Writer) error {
	return fmt.Errorf("%w: k8s-dynamic-shell FileAPI is not supported; use Exec", sandbox.ErrCapabilityMissing)
}

func (i *Instance) WriteFile(ctx context.Context, path string, r io.Reader) error {
	return fmt.Errorf("%w: k8s-dynamic-shell FileAPI is not supported; use Exec", sandbox.ErrCapabilityMissing)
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
		IsolationClass: string(sandbox.IsolationContainer),
		Err:            err,
		RuntimeDetail:  "lease fenced before exec",
	}
	return res, err
}

// Exec 在动态 worker 容器内执行 argv 命令，消费 supervisor 事件流。
func (i *Instance) Exec(ctx context.Context, spec sandbox.CommandSpec) (*sandbox.CommandResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	i.mu.Lock()
	if i.released || i.status.Phase != "Active" || i.client == nil {
		i.mu.Unlock()
		return i.makeFencedResult(spec)
	}
	client := i.client
	cname := i.containerName
	lease := i.lease
	i.mu.Unlock()

	// 会话内串行执行，等待 execMu 后再查一次 fence，杜绝 Release 后穿透到底层 client.Exec。
	i.execMu.Lock()
	defer i.execMu.Unlock()
	i.mu.Lock()
	stillValid := !i.released && i.status.Phase == "Active" && i.client == client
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
		IsolationClass: string(sandbox.IsolationContainer),
		ExitCode:       -1,
	}
	if i.drv.cfg.StateDir != "" {
		base.LogDir = filepath.Join(i.drv.cfg.StateDir, "sandbox-logs", i.shell.name)
	}
	if len(spec.Args) == 0 {
		err := errors.New("k8sshell: empty command args")
		base.FailureKind = sandbox.FailureSetup
		base.Err = err
		base.RuntimeDetail = err.Error()
		return base, err
	}

	timeout := spec.Limits.Timeout
	if timeout <= 0 {
		timeout = i.defaultTimeout
	}
	outputMax := spec.Limits.OutputMaxBytes
	if outputMax <= 0 {
		outputMax = i.drv.cfg.OutputMaxBytes
	}
	previewMax := spec.Limits.PreviewMaxBytes
	if previewMax <= 0 {
		previewMax = i.drv.cfg.PreviewMaxBytes
	}
	cwd := i.effectiveCwd(spec.Cwd)

	req := agentproto.ExecRequest{
		RequestID:      "req-" + randHex(8),
		ContainerName:  cname,
		LeaseID:        lease.ID,
		Epoch:          lease.Epoch,
		Command:        append([]string(nil), spec.Args...),
		Cwd:            cwd,
		Env:            envPairs(spec.Env),
		Stdin:          spec.Stdin,
		TimeoutMs:      timeout.Milliseconds(),
		OutputMaxBytes: outputMax,
	}
	base.Cwd = cwd

	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	wallStart := time.Now()
	ch, err := client.Exec(execCtx, req)
	if err != nil || ch == nil {
		detail := "exec start failed"
		fk := sandbox.FailureSetup
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			fk = sandbox.FailureTimeout
			detail = "exec start timed out"
		} else if err != nil && errors.Is(err, sandbox.ErrLeaseFenced) {
			fk = sandbox.FailureLeaseFenced
			detail = "exec fenced by supervisor"
		} else if err != nil {
			detail = truncateDetail("exec start: " + err.Error())
		}
		_ = client.Close()
		i.markUnreusableAndDetachClient(client)
		base.FailureKind = fk
		if err != nil {
			base.Err = err
		} else {
			base.Err = errors.New("exec returned nil event channel")
		}
		if fk == sandbox.FailureTimeout {
			base.Err = fmt.Errorf("%w: %s", context.DeadlineExceeded, detail)
		} else if fk == sandbox.FailureLeaseFenced {
			base.Err = fmt.Errorf("%w: %s", sandbox.ErrLeaseFenced, detail)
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
					// 容器 cgroup 若开启 memory.oom.group=1（容器级 OOM 组杀），OOM 会连坐杀掉同 cgroup 的
					// supervisor(PID 1)，容器以 OOMKilled 重启并断开 exec 流；通过 K8s 容器终态如实归因 OOM。
					if i.detectWorkerOOMKilled(cname, wallStart) {
						fk = sandbox.FailureOOM
						exitCode = 137
						streamErr = errors.New("sandbox process OOM killed")
						detailMsg = "worker container OOMKilled (container cgroup OOM group kill)"
					}
				}
				_ = client.Close()
				i.markUnreusableAndDetachClient(client)
				break loop
			}
			switch ev.Type {
			case agentproto.ExecEventStdout:
				var tr bool
				stdoutBuf, tr = appendCapped(stdoutBuf, ev.Data, outputMax)
				outTruncated = outTruncated || tr
				i.appendLog(ev.Data)
			case agentproto.ExecEventStderr:
				var tr bool
				stderrBuf, tr = appendCapped(stderrBuf, ev.Data, outputMax)
				outTruncated = outTruncated || tr
				i.appendLog(ev.Data)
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
				_ = client.Close()
				i.markUnreusableAndDetachClient(client)
				break loop
			}
		case <-execCtx.Done():
			// execCtx 超时/取消：主动 Close 连接让 supervisor 终止子进程组，并标记槽位不可安全复用。
			fk, exitCode, streamErr, detailMsg = i.classifyCtxDone(execCtx, timeout)
			_ = client.Close()
			i.markUnreusableAndDetachClient(client)
			break loop
		}
	}

	wallMs := msDuration(time.Since(wallStart))
	if !gotExit && streamErr == nil {
		streamErr = errors.New("command did not exit cleanly")
	}
	if fk == sandbox.FailureTimeout {
		// supervisor 侧报告超时也主动断开该连接并退役该壳。
		_ = client.Close()
		i.markUnreusableAndDetachClient(client)
	}

	if gotExit {
		switch fk {
		case sandbox.FailureTimeout, sandbox.FailureOOM, sandbox.FailureOutputLimit, sandbox.FailureLeaseFenced:
			i.markRetireShell()
			_ = client.Close()
			i.mu.Lock()
			if i.client == client {
				// client 已 Close；清掉引用但保留 fence 状态逻辑
				i.client = nil
			}
			i.mu.Unlock()
			d := i.drv
			d.mu.Lock()
			if i.shell.client == client {
				i.shell.client = nil
			}
			d.mu.Unlock()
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
				streamErr = errors.New("sandbox process OOM killed")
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
		// 只写 res.ExecOverheadMs 字段，由外层 recordServiceRunMetrics 统一发指标，避免双计。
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
	base.Err = streamErr // 成功（fk==FailureNone 且 gotExit）时 streamErr==nil
	// SetupDuration 保持 0，交给外层 Service 用它精确实测的 Acquire 耗时统一填充并发 sandbox_setup_ms。
	return base, base.Err
}

func (i *Instance) classifyCtxDone(execCtx context.Context, timeout time.Duration) (sandbox.FailureKind, int, error, string) {
	if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
		return sandbox.FailureTimeout, -1, fmt.Errorf("sandbox command timed out after %s", timeout), "exec deadline exceeded"
	}
	return sandbox.FailureRuntime, -1, fmt.Errorf("exec context canceled: %w", execCtx.Err()), "exec context canceled"
}

func (i *Instance) markRetireShell() {
	i.mu.Lock()
	i.retireShell = true
	i.mu.Unlock()
}

// detectWorkerOOMKilled 在 exec 流意外断开后核查 worker 容器终态是否为本次执行窗口内的 OOMKilled。
// kubelet PLEG 上报终态存在亚秒级延迟，最多轮询约 2.4s（独立超时 context，不受 execCtx 状态影响）。
func (i *Instance) detectWorkerOOMKilled(cname string, wallStart time.Time) bool {
	if cname == "" || i.drv == nil || i.drv.api == nil {
		return false
	}
	qctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	minFinish := wallStart.Add(-5 * time.Second)
	for attempt := 0; attempt < 8; attempt++ {
		pod, err := i.drv.api.GetPod(qctx, i.drv.namespace, i.shell.name)
		if err == nil && pod != nil {
			for _, cs := range pod.Status.ContainerStatuses {
				if cs.Name != cname {
					continue
				}
				for _, st := range []k8sclient.ContainerState{cs.State, cs.LastTerminationState} {
					t := st.Terminated
					if t != nil && t.Reason == "OOMKilled" {
						if t.FinishedAt.IsZero() || !t.FinishedAt.Before(minFinish) {
							return true
						}
					}
				}
			}
		}
		if attempt < 7 {
			select {
			case <-qctx.Done():
				return false
			case <-time.After(300 * time.Millisecond):
			}
		}
	}
	return false
}

func (i *Instance) markUnreusableAndDetachClient(client agentproto.Client) {
	i.mu.Lock()
	i.retireShell = true
	if i.client == client {
		i.client = nil
	}
	i.mu.Unlock()
	d := i.drv
	d.mu.Lock()
	if i.shell != nil && i.shell.client == client {
		i.shell.client = nil
	}
	d.mu.Unlock()
}

func (i *Instance) effectiveCwd(specCwd string) string {
	if specCwd == "" {
		return i.defaultCwd
	}
	// 外层 CommandSpec.normalized() 在 Cwd 为空时会填控制面本机 os.Getwd()，该路径在容器内通常不存在；
	// 若 spec.Cwd 恰为本机 cwd 且不在工作区挂载下，回落到容器内默认 cwd。
	if hostWD, err := os.Getwd(); err == nil && specCwd == hostWD {
		wsMount := i.drv.cfg.WorkspaceMountPath
		if wsMount == "" || (specCwd != wsMount && !strings.HasPrefix(specCwd, wsMount+"/")) {
			return i.defaultCwd
		}
	}
	return specCwd
}

func (i *Instance) appendLog(data []byte) {
	if len(data) == 0 {
		return
	}
	limit := i.drv.cfg.LogMaxBytes
	if limit <= 0 {
		limit = 16 * 1024 * 1024
	}
	i.logMu.Lock()
	defer i.logMu.Unlock()
	rem := limit - int64(len(i.logBuf))
	if rem <= 0 {
		return
	}
	if int64(len(data)) > rem {
		data = data[:rem]
	}
	i.logBuf = append(i.logBuf, data...)
}

func (i *Instance) sessionLogSnapshot() []byte {
	i.logMu.Lock()
	defer i.logMu.Unlock()
	out := make([]byte, len(i.logBuf))
	copy(out, i.logBuf)
	return out
}
