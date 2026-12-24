//go:build linux

// Package microvm 实现基于 QEMU + KVM 硬件虚拟化的 microVM 沙箱 Driver（本地 savevm/loadvm 快照温池）。
package microvm

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"net"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
)

// DriverName 后端与指标 runtime 名称。
const DriverName = "microvm"

const (
	supervisorPort = 17643
	defaultSnapTag = "sbx-clean-v1"
	templateVer    = "microvm-tpl-v1"
	guestInitPath  = "/usr/local/bin/sbx-guest-init"
	defaultMemMB   = 768
	defaultCPUs    = 2
	defaultDiskMB  = 64
)

// Config 是 microvm Driver 配置。
type Config struct {
	Dir             string // 持久资产/模板根目录（默认 ~/.claude-go/microvm，或 env CLAUDE_GO_MICROVM_DIR）
	Kernel          string // bzImage 路径（默认 <Dir>/vmlinuz-virt，env CLAUDE_GO_MICROVM_KERNEL）
	BaseInitramfs   string // Alpine 官方 initramfs 底座路径（env CLAUDE_GO_MICROVM_INITRAMFS）
	QEMU            string // qemu-system-x86_64 路径（env CLAUDE_GO_MICROVM_QEMU）
	QemuImg         string // qemu-img 路径
	SupervisorBin   string // 静态 sandbox-supervisor 路径（env CLAUDE_GO_MICROVM_SUPERVISOR）
	RunDir          string // 实例运行目录（默认 <Dir>/run，存放临时 qcow2 拷贝、socket、串口日志）
	Machine         string // 默认 "microvm"
	MemoryMB        int    // 默认 768
	CPUs            int    // 默认 2
	TemplateDiskMB  int    // 默认 64（savevm 内部快照盘）
	SnapshotTag     string // 默认 sbx-clean-v1
	DefaultTimeout  time.Duration
	StartupTimeout  time.Duration // 单次 QEMU 启动/恢复/握手超时，默认 30s
	OutputMaxBytes  int64
	PreviewMaxBytes int
	LogMaxBytes     int64
	NetworkDisabled bool
	Pool            sandbox.PoolSectionConfig
	Dial            func(ctx context.Context, addr, token string) (agentproto.Client, error) // 测试注入
}

func (c Config) normalized() (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "/tmp"
	}
	if c.Dir == "" {
		c.Dir = os.Getenv("CLAUDE_GO_MICROVM_DIR")
	}
	if c.Dir == "" {
		c.Dir = filepath.Join(home, ".claude-go", "microvm")
	}
	if c.Kernel == "" {
		c.Kernel = os.Getenv("CLAUDE_GO_MICROVM_KERNEL")
	}
	if c.Kernel == "" {
		c.Kernel = filepath.Join(c.Dir, "vmlinuz-virt")
	}
	if c.BaseInitramfs == "" {
		c.BaseInitramfs = os.Getenv("CLAUDE_GO_MICROVM_INITRAMFS")
	}
	if c.BaseInitramfs == "" {
		c.BaseInitramfs = filepath.Join(c.Dir, "initramfs-virt")
	}
	if c.QEMU == "" {
		c.QEMU = os.Getenv("CLAUDE_GO_MICROVM_QEMU")
	}
	if c.QEMU == "" {
		c.QEMU = findBin("qemu-system-x86_64", "/usr/bin/qemu-system-x86_64")
	}
	if c.QemuImg == "" {
		c.QemuImg = findBin("qemu-img", "/usr/bin/qemu-img")
	}
	if c.SupervisorBin == "" {
		c.SupervisorBin = os.Getenv("CLAUDE_GO_MICROVM_SUPERVISOR")
	}
	if c.SupervisorBin == "" {
		c.SupervisorBin = filepath.Join(c.Dir, "bin", "sandbox-supervisor")
	}
	if c.RunDir == "" {
		c.RunDir = filepath.Join(c.Dir, "run")
	}
	if c.Machine == "" {
		c.Machine = "microvm"
	}
	if c.MemoryMB <= 0 {
		c.MemoryMB = defaultMemMB
	}
	if c.CPUs <= 0 {
		c.CPUs = defaultCPUs
	}
	if c.TemplateDiskMB <= 0 {
		c.TemplateDiskMB = defaultDiskMB
	}
	if c.SnapshotTag == "" {
		c.SnapshotTag = defaultSnapTag
	}
	if c.DefaultTimeout <= 0 {
		c.DefaultTimeout = 30 * time.Second
	}
	if c.StartupTimeout <= 0 {
		c.StartupTimeout = 30 * time.Second
	}
	if c.OutputMaxBytes <= 0 {
		c.OutputMaxBytes = 4 * 1024 * 1024
	}
	if c.PreviewMaxBytes <= 0 {
		c.PreviewMaxBytes = 128 * 1024
	}
	if c.LogMaxBytes <= 0 {
		c.LogMaxBytes = 16 * 1024 * 1024
	}
	if c.Pool.MinIdleShells < 0 {
		c.Pool.MinIdleShells = 0
	}
	if c.Pool.MaxShells <= 0 {
		c.Pool.MaxShells = 4
	}
	if c.Pool.MaxShells < c.Pool.MinIdleShells {
		c.Pool.MaxShells = c.Pool.MinIdleShells
	}
	if c.Dial == nil {
		c.Dial = agentproto.Dial
	}
	return c, nil
}

func findBin(name, fallback string) string {
	if p, err := exec.LookPath(name); err == nil && p != "" {
		return p
	}
	return fallback
}

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err == nil {
		return hex.EncodeToString(b)
	}
	sum := sha256.Sum256([]byte(time.Now().UTC().Format(time.RFC3339Nano)))
	return hex.EncodeToString(sum[:nBytes])
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func shortHash(s string, n int) string {
	h := sha256Hex([]byte(s))
	if n > len(h) {
		n = len(h)
	}
	return h[:n]
}

func freeHostPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}
