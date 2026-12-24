//go:build linux

package microvm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
)

const (
	stIdleClean = "idle_clean"
	stPreparing = "preparing"
	stActive    = "active"
	stCleaning  = "cleaning_slot"
	stRetiring  = "retiring"
)

type poolKey struct {
	bucket     string
	netRestrict bool
}

type Driver struct {
	cfg Config

	mu         sync.Mutex
	closed     bool
	closeOnce  sync.Once
	closeCh    chan struct{}
	closeDone  chan struct{}
	closeCtx   context.Context
	closeCancel context.CancelFunc
	changes    chan struct{} // cap 1，槽位转 idle_clean 时唤醒等待者

	slots   map[string]*slot
	insts   map[string]*Instance
	ports   map[int]bool
	extraSocks map[string]bool
	runRoot string
	token   string
	tokenMu sync.Mutex
	epoch   atomic.Uint64

	wg sync.WaitGroup

	// 资产/模板单飞状态
	assetsMu       sync.Mutex
	assetsBuilding bool
	assetsWait     chan struct{}
	assetsReady    bool

	tplMu      sync.Mutex
	tplBuilding bool
	tplCh      chan struct{}
	tplInfo    *templateInfo
	tplFP      string

	lastGaugeMu sync.Mutex
	lastGauge   [5]int
	gaugeInit   bool

	debugMu       sync.Mutex
	lastSerialTail string
}

func NewDriver(cfg Config) (*Driver, error) {
	nc, err := cfg.normalized()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(nc.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("microvm create Dir: %w", err)
	}
	if err := os.MkdirAll(nc.RunDir, 0o700); err != nil {
		return nil, fmt.Errorf("microvm create RunDir: %w", err)
	}
	baseCtx, cancel := context.WithCancel(context.Background())
	d := &Driver{
		cfg:         nc,
		closeCh:     make(chan struct{}),
		closeDone:   make(chan struct{}),
		closeCtx:    baseCtx,
		closeCancel: cancel,
		changes:     make(chan struct{}, 1),
		slots:       make(map[string]*slot),
		insts:       make(map[string]*Instance),
		ports:       make(map[int]bool),
		extraSocks:  make(map[string]bool),
	}
	d.epoch.Store(uint64(time.Now().UnixNano()))
	d.runRoot = filepath.Join(nc.RunDir, fmt.Sprintf("drv-%d-%s", os.Getpid(), randHex(4)))
	if err := os.MkdirAll(d.runRoot, 0o700); err != nil {
		cancel()
		return nil, err
	}
	_ = os.WriteFile(filepath.Join(d.runRoot, ".owner-pid"), []byte(strconv.Itoa(os.Getpid())), 0o600)
	d.cleanStaleRunDirs()

	// 后台低频上报池五态精确计数（无变化也每 5s 保活一次，Close 时清零）。
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-d.closeCh:
				return
			case <-t.C:
				d.emitPoolGauges()
			}
		}
	}()
	return d, nil
}

func (d *Driver) cleanStaleRunDirs() {
	ents, err := os.ReadDir(d.cfg.RunDir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "drv-") {
			continue
		}
		sub := filepath.Join(d.cfg.RunDir, e.Name())
		b, rerr := os.ReadFile(filepath.Join(sub, ".owner-pid"))
		if rerr != nil {
			continue
		}
		pid, perr := strconv.Atoi(strings.TrimSpace(string(b)))
		if perr != nil || pid <= 0 || pid == os.Getpid() {
			continue
		}
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			_ = os.RemoveAll(sub)
		}
	}
}

func (d *Driver) Name() string { return DriverName }

func (d *Driver) Capabilities(ctx context.Context) sandbox.Capabilities {
	return sandbox.Capabilities{
		IsolationClass:    sandbox.IsolationMicroVM,
		CleanInstancePool: true,
		PooledShells:      false, // 每次领取绑定独立完整 microVM（非共享壳内动态容器）
		SessionReuse:      true,  // 同一租约内多次 Exec 复用同一 microVM，Release 后 loadvm 全量重置
		PersistentRootfsInSession: true,
		Pause:             false,
		FileAPI:           false,
		ExecTransport:     "agent-stream",
		WorkspaceModes:    []string{sandbox.WorkspaceEmptyDir, sandbox.WorkspaceNone},
		NetworkModes:      []string{"none", "inherit"}, // none=slirp restrict=on（仅 hostfwd）；inherit/allow=restrict=off
		CanMemory:         true,
		CanCPU:            true,
		CanPids:           true,
	}
}

func (d *Driver) Probe(ctx context.Context) sandbox.ProbeResult {
	t0 := time.Now()
	pr := sandbox.ProbeResult{Runtime: DriverName, CanMemory: true, CanCPU: true, CanPids: true}
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		pr.Detail = "kvm not accessible (/dev/kvm): " + err.Error()
		pr.Latency = time.Since(t0)
		return pr
	}
	_ = f.Close()
	fi, err := os.Stat(d.cfg.QEMU)
	if err != nil || fi.IsDir() || fi.Mode()&0o111 == 0 {
		pr.Detail = fmt.Sprintf("qemu binary not executable at %s", d.cfg.QEMU)
		pr.Latency = time.Since(t0)
		return pr
	}
	pr.OK = true
	pr.Detail = "kvm + qemu-system-x86_64 available"
	pr.Latency = time.Since(t0)
	return pr
}

func (d *Driver) Inspect(ctx context.Context, id string) (sandbox.InstanceStatus, error) {
	d.mu.Lock()
	inst := d.insts[id]
	var s *slot
	if inst == nil {
		for _, cand := range d.slots {
			if cand.id == id {
				s = cand
				break
			}
		}
	}
	d.mu.Unlock()
	if inst != nil {
		inst.mu.Lock()
		defer inst.mu.Unlock()
		return inst.status, nil
	}
	if s != nil {
		d.mu.Lock()
		st := d.slotStatusLocked(s)
		d.mu.Unlock()
		return st, nil
	}
	return sandbox.InstanceStatus{ID: id, Driver: DriverName, Phase: "Terminated", IsolationClass: sandbox.IsolationMicroVM},
		fmt.Errorf("%w: %s", sandbox.ErrInstanceNotFound, id)
}

func (d *Driver) Destroy(ctx context.Context, id string, reason string) error {
	d.mu.Lock()
	inst := d.insts[id]
	d.mu.Unlock()
	if inst != nil {
		return inst.Release(ctx)
	}
	// 找不到对应活跃实例：幂等成功（与契约一致，重复 Destroy 不报错）。
	return nil
}

// Close 关闭所有池 VM 与活跃 VM，等待后台回收协程退出，清理实例盘与 socket，绝不遗留孤儿 QEMU。
func (d *Driver) Close(ctx context.Context) error {
	d.closeOnce.Do(func() {
		d.mu.Lock()
		d.closed = true
		close(d.closeCh)
		d.closeCancel()
		type victim struct {
			proc *qemuProc
			qmp  *qmpClient
			cl   agentproto.Client
			sock string
		}
		victims := make([]victim, 0, len(d.slots))
		for _, s := range d.slots {
			s.state = stRetiring
			v := victim{proc: s.proc, qmp: s.qmp, cl: s.client, sock: s.sock}
			s.client = nil
			s.inst = nil
			victims = append(victims, v)
		}
		d.slots = make(map[string]*slot)
		for _, in := range d.insts {
			in.mu.Lock()
			in.released = true
			in.client = nil
			in.status.Phase = "Terminated"
			in.mu.Unlock()
		}
		d.insts = make(map[string]*Instance)
		socks := make([]string, 0, len(d.extraSocks))
		for sp := range d.extraSocks {
			socks = append(socks, sp)
		}
		d.mu.Unlock()

		for _, v := range victims {
			if v.cl != nil {
				_ = v.cl.Close()
			}
			if v.qmp != nil {
				v.qmp.Close()
			}
			if v.proc != nil {
				select {
				case <-v.proc.done:
				default:
					// 进程组强杀 + Wait 回收（秒级内完成，无孤儿残留）
					_ = syscall.Kill(-v.proc.cmd.Process.Pid, syscall.SIGKILL)
					_ = v.proc.cmd.Process.Kill()
				}
			}
		}
		for _, v := range victims {
			if v.proc != nil {
				select {
				case <-v.proc.done:
				case <-time.After(5 * time.Second):
				}
			}
			if v.sock != "" {
				_ = os.Remove(v.sock)
			}
		}
		for _, sp := range socks {
			_ = os.Remove(sp)
		}

		waitDone := make(chan struct{})
		go func() { d.wg.Wait(); close(waitDone) }()
		select {
		case <-waitDone:
		case <-time.After(10 * time.Second):
		}
		if err := os.RemoveAll(d.runRoot); err != nil {
			emitCleanupFailed("remove_run_dir")
		}
		d.emitPoolGaugesZero()
		close(d.closeDone)
	})
	select {
	case <-d.closeDone:
	case <-ctx.Done():
	}
	return nil
}
