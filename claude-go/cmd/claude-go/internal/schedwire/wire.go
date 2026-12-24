// Package schedwire 把统一调度内核 pkg/schedule 装配到 control 进程的 :18080 HTTP mux 上：
//   - 与 botapi.MountLazy 共享同一套惰性 bot 初始化（EnsureStack 回调保证 botRef/rt 就绪）；
//   - /api/schedules 与 /api/schedules/ 挂在同一 mux，外层包与 botapi 相同 canonical 的 HMAC 中间件；
//   - schedule.Service 单例惰性构造，tick 循环通过 Start(ctx) 只启动一次，生命周期跟随 ctx 退出。
package schedwire

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/cmd/claude-go/internal/schedhmac"
	"github.com/anthropic/claude-go/pkg/schedule"
)

// Options 配置统一调度接线参数。
type Options struct {
	DBPath           string
	LegacyCronPath   string
	DefaultTimezone  string
	HMACSecret       string
	EnsureStack      func() error // 惰性初始化 bot store / runtime；返回 nil 后才构造 schedule.Service
	Executor         schedule.Executor
	BuiltinSync      schedule.BuiltinSyncRunner
	CommandWhitelist []string
	TickInterval     time.Duration
}

// Wire 持有共享的 schedule.Service 与惰性 HTTP handler。
type Wire struct {
	opts Options

	mu      sync.Mutex
	svc     *schedule.Service
	handler http.Handler
}

// New 创建接线器（此时尚不打开 SQLite 文件）。
func New(opts Options) *Wire {
	if strings.TrimSpace(opts.DefaultTimezone) == "" {
		opts.DefaultTimezone = "Asia/Shanghai"
	}
	return &Wire{opts: opts}
}

// Ensure 惰性初始化 bot stack 与 schedule.Service，并发安全且失败可重试（不缓存失败）。
func (w *Wire) Ensure() (*schedule.Service, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.svc != nil {
		return w.svc, nil
	}
	if len(strings.TrimSpace(w.opts.HMACSecret)) < 32 {
		return nil, errors.New("schedule: BOT_HMAC_SECRET 未配置或长度不足 32 字节")
	}
	if strings.TrimSpace(w.opts.DBPath) == "" {
		return nil, errors.New("schedule: DBPath 为空")
	}
	if w.opts.EnsureStack != nil {
		if err := w.opts.EnsureStack(); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(w.opts.DBPath), 0o755); err != nil {
		return nil, err
	}
	cfg := schedule.Config{
		DBPath:            w.opts.DBPath,
		DefaultTimezone:   w.opts.DefaultTimezone,
		LegacyCronPath:    w.opts.LegacyCronPath,
		Executor:          w.opts.Executor,
		BuiltinSyncRunner: w.opts.BuiltinSync,
		CommandWhitelist:  w.opts.CommandWhitelist,
	}
	if w.opts.TickInterval > 0 {
		cfg.TickInterval = w.opts.TickInterval
	}
	svc, err := schedule.NewService(cfg)
	if err != nil {
		return nil, err
	}
	if w.opts.Executor != nil {
		svc.SetExecutor(w.opts.Executor)
	}
	if w.opts.BuiltinSync != nil {
		svc.SetBuiltinSyncRunner(w.opts.BuiltinSync)
	}
	// Start 内部由 startOnce 守护且非阻塞，随进程生命周期运行（Close 时会取消内部 ctx）。
	svc.Start(context.Background())
	w.svc = svc
	return svc, nil
}

// Start 后台启动调度循环：若 Ensure 首次因 bot 尚未就绪失败，每 5s 重试直到 ctx 结束。
func (w *Wire) Start(ctx context.Context) {
	go func() {
		for {
			svc, err := w.Ensure()
			if err == nil {
				svc.Start(ctx)
				<-ctx.Done()
				_ = w.Close()
				return
			}
			log.Printf("[Schedule] 等待统一调度器初始化条件就绪: %v", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
	}()
}

// Close 关闭底层 SQLite 连接（幂等）。
func (w *Wire) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.svc == nil {
		return nil
	}
	svc := w.svc
	w.svc = nil
	w.handler = nil
	svc.Close()
	return nil
}

// Handler 返回挂在 mux 上的 HMAC 保护 handler；首次请求时惰性 Ensure 再委托给 schedule handler。
func (w *Wire) Handler() http.Handler {
	return schedhmac.Middleware(w.opts.HMACSecret, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if _, err := w.Ensure(); err != nil {
			rw.Header().Set("Content-Type", "application/json; charset=utf-8")
			rw.WriteHeader(http.StatusServiceUnavailable)
			_, _ = rw.Write([]byte(`{"ok":false,"error":"schedule_init_failed"}`))
			return
		}
		w.mu.Lock()
		h := w.handler
		if h == nil && w.svc != nil {
			h = schedule.NewHTTPHandler(w.svc)
			w.handler = h
		}
		w.mu.Unlock()
		if h == nil {
			rw.Header().Set("Content-Type", "application/json; charset=utf-8")
			rw.WriteHeader(http.StatusServiceUnavailable)
			_, _ = rw.Write([]byte(`{"ok":false,"error":"schedule_not_ready"}`))
			return
		}
		h.ServeHTTP(rw, r)
	}))
}
