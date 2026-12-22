package remotecontrol

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"
)

// lock.go — 会话单写者 flock（<StateDir>/<sid>.lock）。
// 绝不 unlink .lock 文件：unlink 后另一个进程会锁住新建 inode，导致双写者。

type lockHandle struct {
	fd   int
	path string

	mu         sync.Mutex
	closed     bool
	lastInfoAt time.Time
}

// lockAcquire 以 LOCK_EX|LOCK_NB 获取 flock，持有 fd 直到 release。
// 已被其他实例持有时返回包装 ErrConflict 的错误。
func lockAcquire(path string) (*lockHandle, error) {
	fd, err := syscall.Open(path, syscall.O_CREAT|syscall.O_RDWR|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("%w: open lock file: %v", ErrConflict, err)
	}
	_ = syscall.Fchmod(fd, 0o600)
	if err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = syscall.Close(fd)
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, fmt.Errorf("%w: session lock is held by another instance", ErrConflict)
		}
		return nil, fmt.Errorf("%w: flock failed: %v", ErrConflict, err)
	}
	return &lockHandle{fd: fd, path: path}, nil
}

// lockWriteLockInfo 把 LockInfo 写进已持有的 lock fd（不关闭 fd、不 unlink 文件）。
func (h *lockHandle) lockWriteLockInfo(info LockInfo, force bool) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.fd < 0 {
		return
	}
	now := time.Now()
	if !force && !h.lastInfoAt.IsZero() && now.Sub(h.lastInfoAt) < 20*time.Second {
		return
	}
	b, err := json.Marshal(info)
	if err != nil {
		return
	}
	b = append(b, '\n')
	if err := syscall.Ftruncate(h.fd, 0); err != nil {
		return
	}
	if _, err := syscall.Pwrite(h.fd, b, 0); err != nil {
		return
	}
	_ = syscall.Fsync(h.fd)
	h.lastInfoAt = now
}

func (h *lockHandle) lockRelease() {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	if h.fd >= 0 {
		_ = syscall.Flock(h.fd, syscall.LOCK_UN)
		_ = syscall.Close(h.fd)
		h.fd = -1
	}
}

func lockFileMode0600(path string) {
	_ = os.Chmod(path, 0o600)
}
