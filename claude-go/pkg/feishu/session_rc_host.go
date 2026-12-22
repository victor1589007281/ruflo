package feishu

import (
	"net/http"
	"sync"

	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// 本文件只做 feishu 与 sessionapi 之间的接口桥接（不含任何 RC 实现类型）：
//   - sessionHost 实现可选接口 sessionapi.RCHost，委托给 SessionManager 注册的 RCHost；
//   - RC 外部互斥钩子（SetWorkerExternalGuard）防止 RC 轨道与 :w: 多 worker 轨道交叉写。
//
// 用按 *SessionManager 隔离的注册表而不是改 SessionManager 结构体字段，避免多个
// 并行工作包同时改动 session.go 的结构体定义。所有读取都发生在请求期（惰性），
// 因此装配层在 NewBot 之后（botRef 就位后）调用 SetRCHost 也完全来得及。

var sessionManagerRCState sync.Map // map[*SessionManager]*rcHostHolder

type rcHostHolder struct {
	mu          sync.RWMutex
	rcHost      sessionapi.RCHost
	workerGuard func(sessionID string) error
}

func rcHolderFor(sm *SessionManager) *rcHostHolder {
	if v, ok := sessionManagerRCState.Load(sm); ok {
		return v.(*rcHostHolder)
	}
	v, _ := sessionManagerRCState.LoadOrStore(sm, &rcHostHolder{})
	return v.(*rcHostHolder)
}

// SetRCHost 注册/替换该 SessionManager 的 Remote Control 控制器（实现 sessionapi.RCHost）。
// 传 nil 等价于卸载（此后 /api/sessions/{id}/rc/* 返回 404 "RC 未启用"）。
func (sm *SessionManager) SetRCHost(h sessionapi.RCHost) {
	if sm == nil {
		return
	}
	hd := rcHolderFor(sm)
	hd.mu.Lock()
	hd.rcHost = h
	hd.mu.Unlock()
}

// GetRCHost 返回当前注册的 RC 控制器（可为 nil）。
func (sm *SessionManager) GetRCHost() sessionapi.RCHost {
	if sm == nil {
		return nil
	}
	hd := rcHolderFor(sm)
	hd.mu.RLock()
	defer hd.mu.RUnlock()
	return hd.rcHost
}

// HandleRC 实现 sessionapi.RCHost。
func (h *sessionHost) HandleRC(w http.ResponseWriter, r *http.Request, sessionID string, sub []string) {
	if h == nil || h.sm == nil {
		http.Error(w, "RC 未启用", http.StatusNotFound)
		return
	}
	rc := h.sm.GetRCHost()
	if rc == nil {
		http.Error(w, "RC 未启用", http.StatusNotFound)
		return
	}
	rc.HandleRC(w, r, sessionID, sub)
}

// SetWorkerExternalGuard 设置 /api/sessions/{id}/workers/messages 的外部互斥钩子。
// 钩子返回非 nil error 时 SubmitWorkerMessage 直接失败（workers.go 将其映射为 409，
// 约定 RC 互斥时 error 文本包含 "rc_mode_exclusive" 以便调用方判别）。传 nil 清除。
func (sm *SessionManager) SetWorkerExternalGuard(fn func(sessionID string) error) {
	if sm == nil {
		return
	}
	hd := rcHolderFor(sm)
	hd.mu.Lock()
	hd.workerGuard = fn
	hd.mu.Unlock()
}

func (sm *SessionManager) workerExternalGuardErr(sessionID string) error {
	if sm == nil {
		return nil
	}
	hd := rcHolderFor(sm)
	hd.mu.RLock()
	fn := hd.workerGuard
	hd.mu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(sessionID)
}
