//go:build linux

package microvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/anthropic/claude-go/pkg/metrics"
	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
)

type slot struct {
	id          string
	key         poolKey
	trustDomain string
	purpose     string
	warm        bool // true=温池槽位（Release 后 loadvm 干净重置回 idle_clean）；false=一次性 VM（Release 即退役销毁）
	state       string

	dir        string
	diskPath   string
	initramfs  string
	port       int
	sock       string
	serialPath string

	proc   *qemuProc
	qmp    *qmpClient
	client agentproto.Client // 仅 active 状态非 nil；idle_clean 保持 0 打开 TCP 连接

	lease            sandbox.Lease
	acquirePath      string
	createdAt        time.Time
	readyAt          time.Time
	lastReleaseAt    time.Time
	lastRecyclableMs float64
	inst *Instance
}

func (d *Driver) slotStatusLocked(s *slot) sandbox.InstanceStatus {
	return sandbox.InstanceStatus{
		ID:             "slot-" + s.id,
		Driver:         DriverName,
		Phase:          phaseForState(s.state),
		Lease:          s.lease,
		AcquirePath:    s.acquirePath,
		TrustDomain:    s.trustDomain,
		IsolationClass: sandbox.IsolationMicroVM,
		CreatedAt:      s.createdAt,
		ReadyAt:        s.readyAt,
		ReleaseAckMs:   0,
		SlotRecyclableMs: s.lastRecyclableMs,
		ContainerName:  "mvm-vm-" + s.id,
	}
}

func (d *Driver) notifyChange() {
	select {
	case d.changes <- struct{}{}:
	default:
	}
}

func (d *Driver) allocPort() (int, error) {
	for i := 0; i < 50; i++ {
		p, err := freeHostPort()
		if err != nil {
			return 0, err
		}
		d.mu.Lock()
		if d.closed {
			d.mu.Unlock()
			return 0, errors.New("microvm driver closed")
		}
		if !d.ports[p] {
			d.ports[p] = true
			d.mu.Unlock()
			return p, nil
		}
		d.mu.Unlock()
	}
	return 0, errors.New("failed to allocate unique host port")
}

func (d *Driver) releasePort(p int) {
	d.mu.Lock()
	delete(d.ports, p)
	d.mu.Unlock()
}

// emitPoolGauges 全局汇总五态精确计数（标签 pool=default），避免多桶互相覆盖。
func (d *Driver) emitPoolGauges() {
	d.mu.Lock()
	counts := map[string]int{}
	for _, st := range allPoolStates {
		counts[st] = 0
	}
	for _, s := range d.slots {
		if _, ok := counts[s.state]; ok {
			counts[s.state]++
		}
	}
	d.mu.Unlock()
	emitPoolCounts(counts)
}

func (d *Driver) emitPoolGaugesZero() {
	counts := map[string]int{}
	for _, st := range allPoolStates {
		counts[st] = 0
	}
	emitPoolCounts(counts)
}

func emitPoolCounts(counts map[string]int) {
	for _, st := range allPoolStates {
		sandbox.RecordSandboxMetric(metrics.MSandboxPoolShells, float64(counts[st]), map[string]string{
			"runtime": DriverName, "pool": poolLabelDefault, "state": st,
		})
	}
}

func (d *Driver) mergeCtx(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	out, cancel := context.WithTimeout(ctx, timeout)
	stop := context.AfterFunc(d.closeCtx, cancel)
	return out, func() { stop(); cancel() }
}

func (d *Driver) waitSupervisor(ctx context.Context, port int, token string) (agentproto.Client, error) {
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	var lastErr error
	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("supervisor not ready: %w (last=%v)", err, lastErr)
		}
		dctx, dcancel := context.WithTimeout(ctx, 800*time.Millisecond)
		cl, err := d.cfg.Dial(dctx, addr, token)
		dcancel()
		if err == nil {
			pctx, pcancel := context.WithTimeout(ctx, 1500*time.Millisecond)
			rtt, perr := cl.Ping(pctx)
			pcancel()
			if perr == nil {
				emitSupervisorRTT(rtt)
				return cl, nil
			}
			lastErr = perr
			_ = cl.Close()
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("supervisor not ready: %w (last=%v)", ctx.Err(), lastErr)
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// qmpLoadVMRestore 执行 stop -> loadvm -> cont 并等 supervisor 握手 Ping 就绪。
// 返回纯 loadvm 恢复耗时（自发起 loadvm 到 Ping 可服务）。
func (d *Driver) qmpLoadVMRestore(ctx context.Context, s *slot, purpose string, emitMetric bool) (float64, error) {
	q := s.qmp
	if q == nil {
		return 0, errors.New("qmp client nil")
	}
	stopCtx, stopCancel := context.WithTimeout(ctx, 8*time.Second)
	_, err := q.Exec(stopCtx, "stop", nil)
	stopCancel()
	if err != nil {
		return 0, fmt.Errorf("qmp stop: %w", err)
	}
	tL := time.Now()
	lvCtx, lvCancel := context.WithTimeout(ctx, 15*time.Second)
	err = q.humanMon(lvCtx, "loadvm "+d.cfg.SnapshotTag)
	lvCancel()
	if err != nil {
		return 0, fmt.Errorf("loadvm: %w", err)
	}
	ctCtx, ctCancel := context.WithTimeout(ctx, 8*time.Second)
	_, err = q.Exec(ctCtx, "cont", nil)
	ctCancel()
	if err != nil {
		return 0, fmt.Errorf("qmp cont: %w", err)
	}
	tok, terr := d.getToken(ctx)
	if terr != nil {
		return 0, terr
	}
	cl, err := d.waitSupervisor(ctx, s.port, tok)
	if err != nil {
		return 0, err
	}
	restoreMs := msFloat(time.Since(tL))
	_ = cl.Close()
	// 给 guest TCP 栈留出关闭连接的时间，确保 slot idle 时 0 打开连接。
	select {
	case <-ctx.Done():
	case <-time.After(60 * time.Millisecond):
	}
	if emitMetric {
		emitRestoreMetric(restoreMs, "restore_local", purpose)
	}
	return restoreMs, nil
}

// prepareFreshSlot 新建 QEMU + 独立盘拷贝的槽位。mode="restore" 从本地快照 loadvm 恢复；mode="cold" 完整冷启动。
// 成功后槽位处于 stPreparing（由调用方决定转 active 或 idle_clean）。
func (d *Driver) prepareFreshSlot(ctx context.Context, key poolKey, warm bool, trustDomain, purpose, mode string) (*slot, error) {
	tpl, err := d.ensureTemplate(ctx, purpose)
	if err != nil {
		return nil, err
	}
	s := &slot{
		id:          "s-" + randHex(5),
		key:         key,
		trustDomain: trustDomain,
		purpose:     purpose,
		warm:        warm,
		state:       stPreparing,
		createdAt:   time.Now(),
	}
	s.dir = d.runRoot + "/" + s.id
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	s.diskPath = s.dir + "/disk.qcow2"
	s.serialPath = s.dir + "/serial.log"
	s.sock = s.dir + "/qmp.sock"
	if len(s.sock) > 100 {
		s.sock = "/tmp/sbx-mvm-" + randHex(8) + ".sock"
		d.mu.Lock()
		d.extraSocks[s.sock] = true
		d.mu.Unlock()
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		_ = os.RemoveAll(s.dir)
		return nil, errors.New("microvm driver closed")
	}
	d.slots[s.id] = s
	d.mu.Unlock()
	d.emitPoolGauges()

	cleanupFail := func(err error) (*slot, error) {
		d.retireSlot(s, time.Now(), false)
		return nil, err
	}

	if err := copyFile(tpl.DiskPath, s.diskPath, 0o600); err != nil {
		return cleanupFail(fmt.Errorf("copy template disk: %w", err))
	}
	port, err := d.allocPort()
	if err != nil {
		return cleanupFail(err)
	}
	s.port = port
	tBoot := time.Now()
	proc, err := startQEMUProcess(d.cfg, s.diskPath, tpl.Initramfs, port, key.netRestrict, s.sock, s.serialPath, s.dir+"/qemu.log")
	if err != nil {
		return cleanupFail(fmt.Errorf("start qemu: %w", err))
	}
	d.mu.Lock()
	s.proc = proc
	d.mu.Unlock()

	bctx, bcancel := d.mergeCtx(ctx, d.cfg.StartupTimeout)
	qmp, err := dialQMP(bctx, s.sock)
	bcancel()
	if err != nil {
		d.dumpDebugTail(s.serialPath)
		return cleanupFail(err)
	}
	d.mu.Lock()
	s.qmp = qmp
	d.mu.Unlock()

	wctx, wcancel := d.mergeCtx(ctx, d.cfg.StartupTimeout)
	defer wcancel()
	if mode == "cold" {
		tok, terr := d.getToken(ctx)
		if terr != nil {
			return cleanupFail(terr)
		}
		cl, err := d.waitSupervisor(wctx, port, tok)
		if err != nil {
			d.dumpDebugTail(s.serialPath)
			return cleanupFail(err)
		}
		emitColdBootMetric(msFloat(time.Since(tBoot)), purpose)
		_ = cl.Close()
		time.Sleep(50 * time.Millisecond)
	} else {
		tok, terr := d.getToken(ctx)
		if terr != nil {
			return cleanupFail(terr)
		}
		_ = tok
		if _, err := d.qmpLoadVMRestore(wctx, s, purpose, true); err != nil {
			d.dumpDebugTail(s.serialPath)
			return cleanupFail(err)
		}
	}
	d.mu.Lock()
	s.initramfs = tpl.Initramfs
	s.readyAt = time.Now()
	d.mu.Unlock()
	return s, nil
}

// recycleWarmSlot 后台将温池槽位通过 loadvm 恢复到干净快照并转 idle_clean。
func (d *Driver) recycleWarmSlot(s *slot, tFence time.Time) {
	defer d.wg.Done()
	ctx, cancel := d.mergeCtx(context.Background(), 25*time.Second)
	defer cancel()

	if err := d.doWarmRestore(ctx, s); err != nil {
		if d.isClosed() {
			return // Close 统一清理进程和目录
		}
		// 恢复失败：替换全新 QEMU 进程与模板盘再恢复一次，仍失败则退役销毁（清理动作本身不失败不算 cleanup_failed）。
		if err2 := d.recoverWarmSlot(ctx, s); err2 != nil {
			if !d.isClosed() {
				d.retireSlot(s, tFence, true)
			}
			return
		}
	}
	d.mu.Lock()
	if d.closed || s.state != stCleaning {
		d.mu.Unlock()
		return
	}
	s.state = stIdleClean
	s.client = nil
	s.lastRecyclableMs = msFloat(time.Since(tFence))
	s.readyAt = time.Now()
	d.mu.Unlock()
	emitSlotRecyclable(s.lastRecyclableMs, "ok")
	d.notifyChange()
	d.emitPoolGauges()
}

func (d *Driver) doWarmRestore(ctx context.Context, s *slot) error {
	d.mu.Lock()
	q := s.qmp
	d.mu.Unlock()
	if q == nil {
		return errors.New("slot qmp nil")
	}
	_, err := d.qmpLoadVMRestore(ctx, s, s.purpose, true)
	return err
}

func (d *Driver) recoverWarmSlot(ctx context.Context, s *slot) error {
	tpl, err := d.ensureTemplate(ctx, s.purpose)
	if err != nil {
		return err
	}
	d.mu.Lock()
	if d.closed || s.state != stCleaning {
		d.mu.Unlock()
		return errors.New("slot no longer recycling")
	}
	oldProc, oldQMP := s.proc, s.qmp
	s.proc, s.qmp = nil, nil
	d.mu.Unlock()
	stopQEMU(oldProc, oldQMP)
	if oldQMP != nil {
		oldQMP.Close()
	}
	// 重新复制干净模板盘（覆盖可能有写入的实例盘）
	if err := copyFile(tpl.DiskPath, s.diskPath, 0o600); err != nil {
		return err
	}
	proc, err := startQEMUProcess(d.cfg, s.diskPath, tpl.Initramfs, s.port, s.key.netRestrict, s.sock, s.serialPath, s.dir+"/qemu.log")
	if err != nil {
		return err
	}
	d.mu.Lock()
	if d.closed || s.state != stCleaning {
		d.mu.Unlock()
		stopQEMU(proc, nil)
		return errors.New("driver closed during recover")
	}
	s.proc = proc
	d.mu.Unlock()
	bctx, bcancel := d.mergeCtx(ctx, 15*time.Second)
	qmp, err := dialQMP(bctx, s.sock)
	bcancel()
	if err != nil {
		return err
	}
	d.mu.Lock()
	s.qmp = qmp
	d.mu.Unlock()
	_, err = d.qmpLoadVMRestore(ctx, s, s.purpose, true)
	return err
}

func (d *Driver) isClosed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.closed
}

// retireSlot 幂等退役并彻底销毁槽位 VM 与实例盘。返回 true 表示本调用执行了清理。
func (d *Driver) retireSlot(s *slot, tFence time.Time, emitMetric bool) {
	d.mu.Lock()
	if _, ok := d.slots[s.id]; !ok {
		d.mu.Unlock()
		return
	}
	delete(d.slots, s.id)
	s.state = stRetiring
	proc, qmp, cl, sock, dir, port := s.proc, s.qmp, s.client, s.sock, s.dir, s.port
	s.client = nil
	s.proc = nil
	s.qmp = nil
	d.mu.Unlock()

	if cl != nil {
		_ = cl.Close()
	}
	stopQEMU(proc, qmp)
	if qmp != nil {
		qmp.Close()
	}
	// 确认进程已退出（stopQEMU 已等 <-done，这里兜底再查一次）
	if proc != nil {
		select {
		case <-proc.done:
		default:
			_ = syscall.Kill(-proc.cmd.Process.Pid, syscall.SIGKILL)
			_ = proc.cmd.Process.Kill()
		}
	}
	rmErr := os.RemoveAll(dir)
	if sock != "" && len(sock) > 0 {
		// 若 socket 在 dir 内已随 RemoveAll 删除；外部 /tmp socket 单独删。
		_ = os.Remove(sock)
	}
	d.releasePort(port)
	if rmErr != nil {
		emitCleanupFailed("remove_instance_disk")
	}
	if emitMetric {
		emitSlotRecyclable(msFloat(time.Since(tFence)), "retired")
	}
	d.emitPoolGauges()
	d.notifyChange()
}
