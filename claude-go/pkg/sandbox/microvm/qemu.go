//go:build linux

package microvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
)

type qemuProc struct {
	cmd     *exec.Cmd
	done    chan struct{}
	waitErr error
}

func startQEMUProcess(cfg Config, disk, initramfs string, port int, netRestrict bool, sock, serial, logPath string) (*qemuProc, error) {
	netdev := fmt.Sprintf("user,id=n0,hostfwd=tcp:127.0.0.1:%d-:%d", port, supervisorPort)
	if netRestrict {
		netdev = fmt.Sprintf("user,id=n0,restrict=on,hostfwd=tcp:127.0.0.1:%d-:%d", port, supervisorPort)
	}
	blkDev := "virtio-blk-device,drive=d0"
	netDev := "virtio-net-device,netdev=n0"
	if cfg.Machine != "microvm" {
		blkDev = "virtio-blk-pci,drive=d0"
		netDev = "virtio-net-pci,netdev=n0"
	}
	args := []string{
		"-nodefaults", "-no-user-config",
		"-machine", cfg.Machine, "-accel", "kvm", "-cpu", "host",
		"-m", fmt.Sprint(cfg.MemoryMB), "-smp", fmt.Sprint(cfg.CPUs),
		"-kernel", cfg.Kernel, "-initrd", initramfs,
		"-append", "console=ttyS0 panic=-1",
		"-drive", "file=" + disk + ",if=none,id=d0,format=qcow2,cache=writeback",
		"-device", blkDev,
		"-netdev", netdev, "-device", netDev,
		"-qmp", "unix:" + sock + ",server=on,wait=off",
		"-display", "none", "-serial", "file:" + serial,
		"-monitor", "none", "-no-reboot",
	}
	cmd := exec.Command(cfg.QEMU, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err == nil {
		cmd.Stdout = lf
		cmd.Stderr = lf
	} else {
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
	}
	if err := cmd.Start(); err != nil {
		if lf != nil {
			lf.Close()
		}
		return nil, err
	}
	if lf != nil {
		_ = lf.Close() // 子进程已持有文件描述符副本
	}
	p := &qemuProc{cmd: cmd, done: make(chan struct{})}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// stopQEMU 优雅关闭失败时强杀进程组并等待回收，绝不留下孤儿 QEMU。
func stopQEMU(p *qemuProc, q *qmpClient) {
	if p == nil {
		return
	}
	select {
	case <-p.done:
		return
	default:
	}
	if q != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		_, _ = q.Exec(ctx, "quit", nil)
		cancel()
		select {
		case <-p.done:
			return
		case <-time.After(2 * time.Second):
		}
	}
	_ = syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	_ = p.cmd.Process.Kill()
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
	}
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".copying-" + randHex(4)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, cpErr := io.Copy(out, in) // Linux 上底层自动使用 copy_file_range
	chErr := out.Chmod(mode)
	closeErr := out.Close()
	if cpErr != nil || chErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		return errors.New(fmt.Sprintf("copy %s -> %s failed: copy=%v chmod=%v close=%v", src, dst, cpErr, chErr, closeErr))
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
