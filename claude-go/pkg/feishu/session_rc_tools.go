package feishu

import (
	"sync"

	"github.com/anthropic/claude-go/pkg/tool"
)

// sessionRCToolsHook 由 remote-control 装配层注入：在每次主会话构建工具注册表时
// 追加 rc_session_* 工具组。嵌套 agent / stage 调用 (opts.chatID == "") 不触发，
// 避免子代理预算与副作用扩散。回调幂等：同一注册表重复注册同名工具由 Registry 覆盖处理。
var (
	sessionRCToolsHookMu sync.RWMutex
	sessionRCToolsHookFn func(sm *SessionManager, chatID string, reg *tool.Registry)
)

// SetSessionRCToolsHook 设置主会话 RC 工具扩展钩子（传 nil 清除）。
func SetSessionRCToolsHook(fn func(sm *SessionManager, chatID string, reg *tool.Registry)) {
	sessionRCToolsHookMu.Lock()
	sessionRCToolsHookFn = fn
	sessionRCToolsHookMu.Unlock()
}

func getSessionRCToolsHook() func(sm *SessionManager, chatID string, reg *tool.Registry) {
	sessionRCToolsHookMu.RLock()
	defer sessionRCToolsHookMu.RUnlock()
	return sessionRCToolsHookFn
}
