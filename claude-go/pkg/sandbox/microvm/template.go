//go:build linux

package microvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

type templateMeta struct {
	Fingerprint string  `json:"fingerprint"`
	SnapshotTag string  `json:"snapshotTag"`
	ColdBootMs  float64 `json:"coldBootMs"`
	CreatedAt   string  `json:"createdAt"`
}

type templateInfo struct {
	Dir         string
	DiskPath    string
	Initramfs   string
	Fingerprint string
	SnapshotTag string
}

func templateValid(dir, fp string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return false
	}
	var m templateMeta
	if json.Unmarshal(b, &m) != nil || m.Fingerprint != fp {
		return false
	}
	if fi, err := os.Stat(filepath.Join(dir, "disk.qcow2")); err != nil || fi.Size() < 64*1024 {
		return false
	}
	if fi, err := os.Stat(filepath.Join(dir, "initramfs.gz")); err != nil || fi.Size() < 1024*1024 {
		return false
	}
	return true
}

func (d *Driver) ensureTemplate(ctx context.Context, purpose string) (*templateInfo, error) {
	for {
		d.tplMu.Lock()
		if d.tplInfo != nil {
			info := d.tplInfo
			d.tplMu.Unlock()
			return info, nil
		}
		if d.tplBuilding {
			ch := d.tplCh
			d.tplMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-d.closeCh:
				return nil, errors.New("microvm driver closed")
			case <-ch:
				continue
			}
		}
		d.tplBuilding = true
		d.tplCh = make(chan struct{})
		d.tplMu.Unlock()

		info, err := d.buildOrLoadTemplate(ctx, purpose)

		d.tplMu.Lock()
		d.tplBuilding = false
		if err == nil {
			d.tplInfo = info
		}
		close(d.tplCh)
		d.tplMu.Unlock()
		return info, err
	}
}

func (d *Driver) templateFingerprint() (string, error) {
	d.tplMu.Lock()
	defer d.tplMu.Unlock()
	if d.tplFP != "" {
		return d.tplFP, nil
	}
	h := sha256Hasher()
	for _, p := range []string{d.cfg.Kernel, d.cfg.BaseInitramfs, d.cfg.SupervisorBin, filepath.Join(d.cfg.Dir, "bin", "sbx-guest-init")} {
		b, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		_, _ = h.Write([]byte(sha256Hex(b) + "\n"))
	}
	_, _ = h.Write([]byte(templateVer + "|" + d.cfg.Machine + "|" + strconv.Itoa(d.cfg.MemoryMB) + "|" +
		strconv.Itoa(d.cfg.CPUs) + "|" + strconv.Itoa(d.cfg.TemplateDiskMB) + "|" + d.cfg.SnapshotTag))
	d.tplFP = hexEncode(h.Sum(nil))[:16]
	return d.tplFP, nil
}

func (d *Driver) buildOrLoadTemplate(ctx context.Context, purpose string) (*templateInfo, error) {
	if err := d.ensureAssetsCached(ctx); err != nil {
		return nil, err
	}
	fp, err := d.templateFingerprint()
	if err != nil {
		return nil, err
	}
	tDir := filepath.Join(d.cfg.Dir, "templates")
	finalDir := filepath.Join(tDir, fp)
	mkInfo := func(dir string) *templateInfo {
		return &templateInfo{
			Dir:         dir,
			DiskPath:    filepath.Join(dir, "disk.qcow2"),
			Initramfs:   filepath.Join(dir, "initramfs.gz"),
			Fingerprint: fp,
			SnapshotTag: d.cfg.SnapshotTag,
		}
	}
	if templateValid(finalDir, fp) {
		return mkInfo(finalDir), nil
	}
	unlock, err := flockContext(ctx, filepath.Join(tDir, ".build-"+fp+".lock"))
	if err != nil {
		return nil, err
	}
	defer unlock()
	if templateValid(finalDir, fp) {
		return mkInfo(finalDir), nil
	}
	if err := os.MkdirAll(tDir, 0o755); err != nil {
		return nil, err
	}
	tmpDir, err := os.MkdirTemp(tDir, ".tmp-"+fp+"-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		return nil, err
	}

	baseRaw, err := os.ReadFile(d.cfg.BaseInitramfs)
	if err != nil {
		return nil, err
	}
	initBin, err := os.ReadFile(filepath.Join(d.cfg.Dir, "bin", "sbx-guest-init"))
	if err != nil {
		return nil, err
	}
	supBin, err := os.ReadFile(d.cfg.SupervisorBin)
	if err != nil {
		return nil, err
	}
	token, err := d.ensureToken(ctx)
	if err != nil {
		return nil, err
	}
	initramfsGz, err := buildGuestInitramfs(baseRaw, initBin, supBin, token)
	if err != nil {
		return nil, fmt.Errorf("build guest initramfs: %w", err)
	}
	// initramfs.gz 内含 0600 token 文件，权限必须 0600。
	initramfsPath := filepath.Join(tmpDir, "initramfs.gz")
	if err := os.WriteFile(initramfsPath, initramfsGz, 0o600); err != nil {
		return nil, err
	}
	if err := os.Chmod(initramfsPath, 0o600); err != nil {
		return nil, err
	}

	diskPath := filepath.Join(tmpDir, "disk.qcow2")
	out, err := exec.CommandContext(ctx, d.cfg.QemuImg, "create", "-f", "qcow2", diskPath, fmt.Sprint(d.cfg.TemplateDiskMB)+"M").CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("qemu-img create: %w: %s", err, string(out))
	}

	// 模板 VM 冷启动：加锁分配端口，启动 QEMU，等 supervisor 可服务后 savevm。
	port, err := d.allocPort()
	if err != nil {
		return nil, err
	}
	defer d.releasePort(port)
	sock := shortSocketPath(tmpDir, nil)
	serial := filepath.Join(tmpDir, "serial.log")
	qlog := filepath.Join(tmpDir, "qemu.log")
	tBoot := time.Now()
	proc, err := startQEMUProcess(d.cfg, diskPath, initramfsPath, port, true, sock, serial, qlog)
	if err != nil {
		return nil, fmt.Errorf("start template qemu: %w", err)
	}
	bctx, bcancel := context.WithTimeout(context.Background(), d.cfg.StartupTimeout)
	qmp, err := dialQMP(bctx, sock)
	bcancel()
	if err != nil {
		stopQEMU(proc, nil)
		d.dumpDebugTail(serial)
		return nil, err
	}
	defer qmp.Close()

	readyTimeout := time.Duration(d.cfg.StartupTimeout.Nanoseconds())
	ictx, icancel := context.WithTimeout(context.Background(), readyTimeout)
	cl, err := d.waitSupervisor(ictx, port, token)
	icancel()
	if err != nil {
		stopQEMU(proc, qmp)
		d.dumpDebugTail(serial)
		return nil, fmt.Errorf("template supervisor not ready: %w", err)
	}
	coldMs := msFloat(time.Since(tBoot))
	emitColdBootMetric(coldMs, purpose)
	cl.Close()
	time.Sleep(100 * time.Millisecond)

	// 确认模板内部无残留子进程后 stop -> savevm -> quit，使模板快照绝对干净。
	sctx, scancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer scancel()
	if _, err := qmp.Exec(sctx, "stop", nil); err != nil {
		stopQEMU(proc, qmp)
		return nil, fmt.Errorf("qmp stop before savevm: %w", err)
	}
	if err := qmp.humanMon(sctx, "savevm "+d.cfg.SnapshotTag); err != nil {
		stopQEMU(proc, qmp)
		return nil, fmt.Errorf("savevm: %w", err)
	}
	_, _ = qmp.Exec(sctx, "quit", nil)
	select {
	case <-proc.done:
	case <-time.After(10 * time.Second):
		stopQEMU(proc, qmp)
	}
	// 快照磁盘内部含 guest RAM 快照（含内存中的 token），必须 0600 且目录 0700。
	if err := os.Chmod(diskPath, 0o600); err != nil {
		return nil, err
	}
	meta := templateMeta{
		Fingerprint: fp, SnapshotTag: d.cfg.SnapshotTag, ColdBootMs: coldMs,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	}
	mb, _ := json.MarshalIndent(meta, "", "  ")
	if err := os.WriteFile(filepath.Join(tmpDir, "meta.json"), mb, 0o600); err != nil {
		return nil, err
	}
	// 若旧同名目录存在先清理再原子 rename。
	if _, err := os.Stat(finalDir); err == nil {
		_ = os.RemoveAll(finalDir)
	}
	if err := os.Rename(tmpDir, finalDir); err != nil {
		return nil, err
	}
	return mkInfo(finalDir), nil
}

func (d *Driver) dumpDebugTail(serialPath string) {
	// 串口日志不含 token（guest init 从不打印 token）。
	b, err := os.ReadFile(serialPath)
	if err != nil {
		return
	}
	const tail = 4096
	if len(b) > tail {
		b = b[len(b)-tail:]
	}
	// 存到 driver 内存环形调试字段供错误信息引用，不落 metrics。
	d.debugMu.Lock()
	d.lastSerialTail = string(b)
	d.debugMu.Unlock()
}
