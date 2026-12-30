package feishu

import "sync"

// Goal v1 integration hooks kept package-level to avoid an import cycle
// between pkg/feishu and pkg/goal.

var (
	goalHookMu          sync.RWMutex
	clearSessionHookFn  func(chatID string)
	goalWorkerPinFn     func(sessionID string) (workerID string, active bool)
	goalWorkerRemovedFn func(sessionID, workerID string)
	goalUserMessageFn   func(sessionID string)
)

// SetClearSessionHook registers a callback invoked at the very start of
// ClearSession so an active goal is tombstoned before the transcript is deleted.
func SetClearSessionHook(fn func(chatID string)) {
	goalHookMu.Lock()
	clearSessionHookFn = fn
	goalHookMu.Unlock()
}

// SetGoalWorkerPinProvider registers a provider returning the worker currently
// bound to an active (non-terminal) goal for the parent session.
func SetGoalWorkerPinProvider(fn func(sessionID string) (workerID string, active bool)) {
	goalHookMu.Lock()
	goalWorkerPinFn = fn
	goalHookMu.Unlock()
}

func SetGoalWorkerRemovedHook(fn func(sessionID, workerID string)) {
	goalHookMu.Lock()
	goalWorkerRemovedFn = fn
	goalHookMu.Unlock()
}

func getGoalWorkerRemovedHook() func(sessionID, workerID string) {
	goalHookMu.RLock()
	defer goalHookMu.RUnlock()
	return goalWorkerRemovedFn
}

func SetGoalUserMessageHook(fn func(sessionID string)) {
	goalHookMu.Lock()
	goalUserMessageFn = fn
	goalHookMu.Unlock()
}

func getGoalUserMessageHook() func(sessionID string) {
	goalHookMu.RLock()
	defer goalHookMu.RUnlock()
	return goalUserMessageFn
}

func getClearSessionHook() func(string) {
	goalHookMu.RLock()
	defer goalHookMu.RUnlock()
	return clearSessionHookFn
}

func isGoalWorkerPinned(sessionID, workerID string) bool {
	goalHookMu.RLock()
	fn := goalWorkerPinFn
	goalHookMu.RUnlock()
	if fn == nil || workerID == "" {
		return false
	}
	wid, active := fn(sessionID)
	return active && wid == workerID
}
