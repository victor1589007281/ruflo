//go:build linux

package microvm

import (
	"context"
	_ "embed"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

//go:embed guestinit/main.go
var guestInitSource string

const (
	alpineKernelURL    = "https://dl-cdn.alpinelinux.org/alpine/v3.20/releases/x86_64/netboot/vmlinuz-virt"
	alpineInitramfsURL = "https://dl-cdn.alpinelinux.org/alpine/v3.20/releases/x86_64/netboot/initramfs-virt"
)

// flockContext 使用非阻塞 flock + 轮询实现可随 ctx 取消的文件锁。
func flockContext(ctx context.Context, lockPath string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			var once bool
			return func() {
				if !once {
					once = true
					_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
					_ = f.Close()
				}
			}, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func fileValidELF(path string, minSize int64) bool {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() < minSize || fi.Mode()&0o111 == 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [4]byte
	_, err = io.ReadFull(f, hdr[:])
	return err == nil && hdr[0] == 0x7f && hdr[1] == 'E' && hdr[2] == 'L' && hdr[3] == 'F'
}

func bzImageValid(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() < 1024*1024 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	buf := make([]byte, 0x206)
	if _, err := io.ReadFull(f, buf); err != nil {
		return false
	}
	return string(buf[0x202:0x206]) == "HdrS"
}

func initramfsValid(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() < 512*1024 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [6]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return false
	}
	return (hdr[0] == 0x1f && hdr[1] == 0x8b) || string(hdr[:]) == "070701"
}

// ensureAssetsCached 提供带互斥的单飞构建（避免 sync.Once 失败后无法重试）。
func (d *Driver) ensureAssetsCached(ctx context.Context) error {
	for {
		d.assetsMu.Lock()
		if d.assetsReady {
			d.assetsMu.Unlock()
			return nil
		}
		if d.assetsBuilding {
			ch := d.assetsWait
			d.assetsMu.Unlock()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ch:
				continue
			}
		}
		d.assetsBuilding = true
		d.assetsWait = make(chan struct{})
		d.assetsMu.Unlock()

		err := d.buildAssets(ctx)

		d.assetsMu.Lock()
		d.assetsBuilding = false
		if err == nil {
			d.assetsReady = true
		}
		close(d.assetsWait)
		d.assetsMu.Unlock()
		return err
	}
}

func (d *Driver) buildAssets(ctx context.Context) error {
	if err := os.MkdirAll(d.cfg.Dir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(d.cfg.Kernel), 0o755); err != nil {
		return err
	}
	if err := downloadIfNeeded(ctx, alpineKernelURL, d.cfg.Kernel, d.cfg.Dir, bzImageValid); err != nil {
		return fmt.Errorf("kernel ensure: %w", err)
	}
	if err := downloadIfNeeded(ctx, alpineInitramfsURL, d.cfg.BaseInitramfs, d.cfg.Dir, initramfsValid); err != nil {
		return fmt.Errorf("initramfs ensure: %w", err)
	}
	if err := d.ensureSupervisor(ctx); err != nil {
		return fmt.Errorf("supervisor ensure: %w", err)
	}
	if err := d.ensureGuestInit(ctx); err != nil {
		return fmt.Errorf("guest init ensure: %w", err)
	}
	tok, err := d.ensureToken(ctx)
	if err != nil {
		return fmt.Errorf("token ensure: %w", err)
	}
	d.setToken(tok)
	if _, err := os.Stat(d.cfg.QEMU); err != nil {
		return fmt.Errorf("qemu binary not found at %q: %w", d.cfg.QEMU, err)
	}
	return nil
}

func downloadIfNeeded(ctx context.Context, url, dst, lockRoot string, valid func(string) bool) error {
	if valid(dst) {
		return nil
	}
	lockName := filepath.Join(lockRoot, "assets", ".dl-"+shortHash(dst, 12)+".lock")
	unlock, err := flockContext(ctx, lockName)
	if err != nil {
		return err
	}
	defer unlock()
	if valid(dst) {
		return nil
	}
	tr := &http.Transport{Proxy: nil} // 显式禁用环境代理（环境代理 127.0.0.1:* 不通）
	client := &http.Client{Transport: tr, Timeout: 5 * time.Minute}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s status %d", url, resp.StatusCode)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".tmp-" + randHex(6)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, cpErr := io.Copy(f, io.LimitReader(resp.Body, 512*1024*1024))
	syncErr := f.Sync()
	closeErr := f.Close()
	if cpErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write download tmp: copy=%v sync=%v close=%v", cpErr, syncErr, closeErr)
	}
	if !valid(tmp) {
		_ = os.Remove(tmp)
		return fmt.Errorf("downloaded file %s failed format/size validation", url)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (d *Driver) ensureSupervisor(ctx context.Context) error {
	if fileValidELF(d.cfg.SupervisorBin, 1024*1024) {
		return nil
	}
	// 尝试在仓库源码树中编译 ./cmd/sandbox-supervisor（绝不修改其源码）。
	modRoot := findClaudeGoRoot()
	if modRoot == "" {
		return errors.New("sandbox-supervisor binary missing and claude-go source root not found; set CLAUDE_GO_MICROVM_SUPERVISOR")
	}
	dst := d.cfg.SupervisorBin
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	unlock, err := flockContext(ctx, filepath.Join(d.cfg.Dir, "bin", ".sup-build.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	if fileValidELF(dst, 1024*1024) {
		return nil
	}
	var lastOut string
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		tmp := dst + ".tmp-" + randHex(4)
		cmd := exec.CommandContext(ctx, findBin("go", "/usr/bin/go"), "build", "-mod=readonly", "-o", tmp, "./cmd/sandbox-supervisor")
		cmd.Dir = modRoot
		cmd.Env = append(filteredHostEnv(), "CGO_ENABLED=0")
		out, err := cmd.CombinedOutput()
		if err == nil {
			if rerr := os.Rename(tmp, dst); rerr != nil {
				_ = os.Remove(tmp)
				return rerr
			}
			return os.Chmod(dst, 0o755)
		}
		lastErr, lastOut = err, string(out)
		_ = os.Remove(tmp)
		if attempt < 2 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Second): // 另一 agent 可能正在编辑 supervisor 源码，等待后重试
			}
		}
	}
	return fmt.Errorf("build sandbox-supervisor failed: %v: %s", lastErr, lastOut)
}

func (d *Driver) ensureGuestInit(ctx context.Context) error {
	dst := filepath.Join(d.cfg.Dir, "bin", "sbx-guest-init")
	srcHash := sha256Hex([]byte(guestInitSource))
	if fileValidELF(dst, 256*1024) {
		if b, err := os.ReadFile(dst + ".sha256"); err == nil && strings.TrimSpace(string(b)) == srcHash {
			return nil
		}
	}
	unlock, err := flockContext(ctx, filepath.Join(d.cfg.Dir, "bin", ".init-build.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	if b, err := os.ReadFile(dst + ".sha256"); err == nil && strings.TrimSpace(string(b)) == srcHash && fileValidELF(dst, 256*1024) {
		return nil
	}
	tmpDir, err := os.MkdirTemp(d.cfg.Dir, ".init-build-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	if err := os.WriteFile(filepath.Join(tmpDir, "go.mod"), []byte("module sbxguestinit\n\ngo 1.21\n"), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmpDir, "main.go"), []byte(guestInitSource), 0o644); err != nil {
		return err
	}
	outBin := filepath.Join(tmpDir, "sbx-guest-init")
	cmd := exec.CommandContext(ctx, findBin("go", "/usr/bin/go"), "build", "-mod=mod", "-trimpath", "-ldflags=-s -w", "-o", outBin, ".")
	cmd.Dir = tmpDir
	cmd.Env = append(filteredHostEnv(), "CGO_ENABLED=0", "GOPROXY=off", "GOFLAGS=-mod=mod")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("go build guest-init: %w: %s", err, string(out))
	}
	if !fileValidELF(outBin, 256*1024) {
		return errors.New("compiled guest-init is not a valid ELF binary")
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	binTmp := dst + ".tmp-" + randHex(4)
	if err := copyFile(outBin, binTmp, 0o755); err != nil {
		return err
	}
	if err := os.Rename(binTmp, dst); err != nil {
		_ = os.Remove(binTmp)
		return err
	}
	sumTmp := dst + ".sha256.tmp-" + randHex(4)
	if err := os.WriteFile(sumTmp, []byte(srcHash+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(sumTmp, dst+".sha256")
}

func (d *Driver) ensureToken(ctx context.Context) (string, error) {
	p := filepath.Join(d.cfg.Dir, "assets", "token")
	readTok := func() string {
		b, err := os.ReadFile(p)
		if err != nil {
			return ""
		}
		t := strings.TrimSpace(string(b))
		if len(t) < 16 || strings.ContainsAny(t, " \t\n") {
			return ""
		}
		return t
	}
	if t := readTok(); t != "" {
		return t, nil
	}
	unlock, err := flockContext(ctx, filepath.Join(d.cfg.Dir, "assets", ".token.lock"))
	if err != nil {
		return "", err
	}
	defer unlock()
	if t := readTok(); t != "" {
		return t, nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(raw)
	tmp := p + ".tmp-" + randHex(4)
	if err := os.WriteFile(tmp, []byte(tok), 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	return tok, nil
}

func findClaudeGoRoot() string {
	if env := os.Getenv("CLAUDE_GO_SRC_ROOT"); env != "" {
		if isClaudeGoRoot(env) {
			return env
		}
	}
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for i := 0; i < 10; i++ {
		if isClaudeGoRoot(dir) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

func isClaudeGoRoot(dir string) bool {
	b, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return false
	}
	return strings.Contains(string(b), "module github.com/anthropic/claude-go")
}

func filteredHostEnv() []string {
	out := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HTTP_PROXY=") || strings.HasPrefix(kv, "http_proxy=") ||
			strings.HasPrefix(kv, "HTTPS_PROXY=") || strings.HasPrefix(kv, "https_proxy=") {
			continue
		}
		out = append(out, kv)
	}
	return out
}
