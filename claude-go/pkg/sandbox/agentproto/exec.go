package agentproto

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Exec 失败归因字符串（ExecExit.FailureKind / ExecEvent.FailureKind），与 pkg/sandbox FailureKind 取值对齐。
const (
	FailureKindTimeout       = "sandbox_timeout"
	FailureKindOutputLimit   = "sandbox_output_limit"
	FailureKindOOM           = "sandbox_oom"
	FailureKindProcessFailed = "process_failed"
	FailureKindSetupFailed   = "sandbox_setup_failed"
	// FailureKindCanceled 表示外部取消（ctx 取消、TypeCancel、租约切换清理或断连清理），
	// 注意 k8sshell 层只应把 sandbox_timeout 映射为 sandbox.FailureTimeout。
	FailureKindCanceled = "canceled"

	defaultOutputMaxBytes = 4 << 20 // 默认 4MiB
)

const (
	reasonCancel      = "cancel"
	reasonOutputLimit = "output_limit"
)

var errOutputLimitReached = errors.New("agentproto: output limit reached")

type runningExec struct {
	id        string
	leaseID   string
	epoch     uint64
	cmd       *exec.Cmd
	cancel    context.CancelFunc
	startDone chan struct{} // cmd.Start() 返回后关闭，之后读取 cmd.Process 才无竞争

	mu     sync.Mutex
	reason string // "", "cancel", "output_limit"
}

func (r *runningExec) trigger(reason string) {
	r.mu.Lock()
	if r.reason != reasonOutputLimit {
		if reason == reasonOutputLimit || r.reason == "" {
			r.reason = reason
		}
	}
	r.mu.Unlock()

	if r.cancel != nil {
		r.cancel()
	}
	// 等待 cmd.Start() 完成（仅毫秒级），避免与 Start 内对 cmd.Process 的写发生数据竞争。
	if r.startDone != nil {
		<-r.startDone
	}
	// 同步直接 SIGKILL 进程组，孙进程一并清理。
	killProcessGroup(r.cmd)
}

func (r *runningExec) currentReason() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reason
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	// Setpgid=true 时子进程 pgid == pid；负 pid 表示整组发 SIGKILL，孙进程一并清理。
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}

// mergedEnv 过滤父环境 SBX_TOKEN 防止 supervisor 凭证泄漏给子进程，并以 extra 覆盖同名父变量。
func mergedEnv(extra []string, cwd string) []string {
	m := make(map[string]string, len(extra)+32)
	order := make([]string, 0, len(extra)+32)
	put := func(kv string) bool {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return false
		}
		if _, exists := m[k]; !exists {
			order = append(order, k)
		}
		m[k] = v
		return true
	}
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "SBX_TOKEN" {
			continue
		}
		put(kv)
	}
	for _, kv := range extra {
		put(kv)
	}
	// SBX_TOKEN 为 supervisor 专用凭证名，绝不向子进程暴露（即使 req.Env 误传）。
	if _, ok := m["SBX_TOKEN"]; ok {
		delete(m, "SBX_TOKEN")
		for i, k := range order {
			if k == "SBX_TOKEN" {
				order = append(order[:i], order[i+1:]...)
				break
			}
		}
	}
	if cwd != "" {
		if _, exists := m["PWD"]; !exists {
			order = append(order, "PWD")
		}
		m["PWD"] = cwd
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+m[k])
	}
	return out
}

type outputSink struct {
	sc      *serverConn
	reqID   string
	limit   int64
	onLimit func()

	mu      sync.Mutex
	total   int64
	limited bool
}

type streamWriter struct {
	sink      *outputSink
	frameType string
}

// Write 由 os/exec 的 stdout/stderr 拷贝 goroutine 并发调用：
// 共享 sink.mu 串行扣减字节预算并写帧（内部再经 conn 写锁），stdout/stderr 合计严格不超过 limit。
func (w *streamWriter) Write(p []byte) (int, error) {
	s := w.sink
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limited {
		return 0, errOutputLimitReached
	}
	send := p
	over := false
	if s.limit > 0 && s.total+int64(len(p)) > s.limit {
		rem := s.limit - s.total
		if rem < 0 {
			rem = 0
		}
		send = p[:int(rem)]
		over = true
	}
	for off := 0; off < len(send); off += maxChunkBytes {
		end := off + maxChunkBytes
		if end > len(send) {
			end = len(send)
		}
		chunk := make([]byte, end-off)
		copy(chunk, send[off:end])
		if err := s.sc.writeFrame(&Frame{Type: w.frameType, RequestID: s.reqID, Data: chunk}); err != nil {
			return 0, err
		}
	}
	s.total += int64(len(send))
	if over {
		s.limited = true
		// 触发超限 kill：立即杀进程组并取消 ctx，终止帧仍由 runExec 统一发一次。
		s.onLimit()
		return len(send), errOutputLimitReached
	}
	return len(p), nil
}

func (sc *serverConn) startExec(f *Frame) {
	reqID := f.RequestID
	if reqID == "" && f.Exec != nil {
		reqID = f.Exec.RequestID
	}
	if reqID == "" {
		reqID = newID()
	}
	if f.Exec == nil || len(f.Exec.Command) == 0 || f.Exec.Command[0] == "" {
		_ = sc.writeFrame(&Frame{Type: TypeError, RequestID: reqID, Code: ErrCodeEmptyCommand, Message: "empty command"})
		return
	}
	if sc.connCtx.Err() != nil {
		return
	}
	req := *f.Exec
	req.RequestID = reqID

	sc.leaseMu.Lock()
	curEpoch, curLeaseID := sc.epoch, sc.leaseID
	epochBound := sc.epoch > 0
	sc.leaseMu.Unlock()
	if req.Epoch > 0 && epochBound {
		if req.Epoch != curEpoch || (req.LeaseID != "" && curLeaseID != "" && req.LeaseID != curLeaseID) {
			_ = sc.writeFrame(&Frame{Type: TypeError, RequestID: reqID, Code: ErrCodeLeaseFenced, Message: "exec lease mismatch"})
			return
		}
	}

	// 进程级有界 LRU 去重：重复 RequestID 直接拒绝，绝不重复执行命令（去重条目在请求被接受时记入）。
	if !sc.st.dedup.addIfAbsent(reqID) {
		_ = sc.writeFrame(&Frame{Type: TypeError, RequestID: reqID, Code: ErrCodeDuplicateRequest, Message: "duplicate request_id"})
		return
	}

	var runCtx context.Context
	var cancel context.CancelFunc
	if req.TimeoutMs > 0 {
		runCtx, cancel = context.WithTimeout(sc.connCtx, time.Duration(req.TimeoutMs)*time.Millisecond)
	} else {
		runCtx, cancel = context.WithCancel(sc.connCtx)
	}
	if len(req.Command) == 0 {
		cancel()
		_ = sc.writeFrame(&Frame{Type: TypeError, RequestID: reqID, Code: ErrCodeSpawnFailed, Message: "empty command"})
		return
	}
	wrap := protectChildOOMScoreAdj(req.Command)
	cmd := exec.CommandContext(runCtx, wrap[0], wrap[1:]...)
	if req.Cwd != "" {
		cmd.Dir = req.Cwd
	}
	cmd.Env = mergedEnv(req.Env, req.Cwd)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		killProcessGroup(cmd)
		return nil
	}
	cmd.WaitDelay = 2 * time.Second
	if len(req.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(req.Stdin)
	}

	re := &runningExec{
		id:        reqID,
		leaseID:   req.LeaseID,
		epoch:     req.Epoch,
		cmd:       cmd,
		cancel:    cancel,
		startDone: make(chan struct{}),
	}
	limit := req.OutputMaxBytes
	if limit <= 0 {
		limit = defaultOutputMaxBytes
	}
	sink := &outputSink{
		sc:      sc,
		reqID:   reqID,
		limit:   limit,
		onLimit: func() { re.trigger(reasonOutputLimit) },
	}
	cmd.Stdout = &streamWriter{sink: sink, frameType: TypeStdout}
	cmd.Stderr = &streamWriter{sink: sink, frameType: TypeStderr}

	sc.execMu.Lock()
	if _, exists := sc.running[reqID]; exists {
		sc.execMu.Unlock()
		cancel()
		_ = sc.writeFrame(&Frame{Type: TypeError, RequestID: reqID, Code: ErrCodeDuplicateRequest, Message: "duplicate request_id"})
		return
	}
	sc.running[reqID] = re
	sc.execWG.Add(1)
	sc.execMu.Unlock()

	go sc.runExec(re, runCtx)
}

func (sc *serverConn) runExec(re *runningExec, runCtx context.Context) {
	defer sc.execWG.Done()
	defer func() {
		re.cancel()
		sc.execMu.Lock()
		delete(sc.running, re.id)
		sc.execMu.Unlock()
	}()

	oomBefore, oomOKBefore := readCgroupOOMKillCount()
	err := re.cmd.Start()
	close(re.startDone) // 建立 happens-before：之后 trigger 读取 cmd.Process 安全
	if err != nil {
		// 子进程未启动成功：回唯一终止帧 TypeError(spawn_failed)，不再发 TypeExit。
		_ = sc.writeFrame(&Frame{
			Type:      TypeError,
			RequestID: re.id,
			Code:      ErrCodeSpawnFailed,
			Message:   redactSecret(err.Error(), sc.st.cfg.Token),
		})
		return
	}
	start := time.Now()
	_ = re.cmd.Wait()
	durationMs := time.Since(start).Milliseconds()

	exitCode := -1
	if re.cmd.ProcessState != nil {
		exitCode = re.cmd.ProcessState.ExitCode()
	}
	reason := re.currentReason()
	var failureKind string
	switch {
	case reason == reasonOutputLimit:
		failureKind = FailureKindOutputLimit
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		failureKind = FailureKindTimeout
	case runCtx.Err() != nil || reason == reasonCancel:
		failureKind = FailureKindCanceled
	case exitCode != 0:
		failureKind = FailureKindProcessFailed
		// 容器 cgroup 发生内核 OOM kill（memory.events oom_kill 计数增加）时归因 sandbox_oom，
		// 供上层 k8sshell 将整壳退役而不误当普通业务非零退出回池。无 cgroup 文件时保持原判定。
		if oomOKBefore {
			if oomAfter, ok := readCgroupOOMKillCount(); ok && oomAfter > oomBefore {
				failureKind = FailureKindOOM
			}
		}
	default:
		failureKind = ""
	}
	_ = sc.writeFrame(&Frame{
		Type:      TypeExit,
		RequestID: re.id,
		Exit:      &ExecExit{ExitCode: exitCode, FailureKind: failureKind, DurationMs: durationMs},
	})
}
