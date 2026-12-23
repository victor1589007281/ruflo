package botapi

import (
	"errors"
	"net/http"
	"sync"
	"time"
)

// MountLazy 把 /api/bot/ 与 /api/desk/ 惰性挂载到外层 mux（外层已有 httpauth.Middleware）。
// 首次 HTTP 请求或后台预热成功后缓存真实 handler；initFn 失败不缓存，下次请求自动重试。
// 失败返回 503 JSON {"error":"bot_init_failed","message":...}，绝不 panic。
func MountLazy(mux *http.ServeMux, initFn func() (http.Handler, error)) {
	var (
		mu     sync.Mutex
		cached http.Handler
	)

	getHandler := func() (http.Handler, error) {
		mu.Lock()
		defer mu.Unlock()
		if cached != nil {
			return cached, nil
		}
		if initFn == nil {
			return nil, errors.New("initFn is nil")
		}
		h, err := initFn()
		if err != nil {
			return nil, err
		}
		if h == nil {
			return nil, errors.New("initFn returned nil handler")
		}
		cached = h
		return cached, nil
	}

	lazy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, err := getHandler()
		if err != nil {
			writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{
				"error":   "bot_init_failed",
				"message": err.Error(),
			})
			return
		}
		h.ServeHTTP(w, r)
	})

	mux.Handle("/api/bot/", lazy)
	mux.Handle("/api/desk/", lazy)

	// 后台预热（300ms 后触发一次）：若 botRef 尚未就绪失败也不缓存，等真实请求再重试。
	go func() {
		defer func() { _ = recover() }()
		timer := time.NewTimer(300 * time.Millisecond)
		defer timer.Stop()
		<-timer.C
		_, _ = getHandler()
	}()
}
