package botruntime

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	remoteBusyProbeTimeout     = 2 * time.Second
	remoteBusyCacheTTL         = 10 * time.Second
	remoteBusyUncertainCacheTT = 3 * time.Second
)

type remoteBusyCacheEntry struct {
	busy      bool
	ok        bool
	expiresAt time.Time
}

// probeRemoteBusy 查询远端 RC 会话是否仍在忙（带短 TTL 缓存与 2s 超时上限，避免 5s 一跳的对账器压垮远端）。
// 返回 (busy, ok)：ok=false 表示状态不确定（超时、非 2xx、网络错误、未配置 token、响应无 busy 字段），调用方必须 fail-safe 不回收。
func (r *Runtime) probeRemoteBusy(ctx context.Context, sessionID string) (bool, bool) {
	if sessionID == "" {
		return false, false
	}
	now := time.Now()
	if v, ok := r.remoteBusyCache.Load(sessionID); ok {
		if e, ok := v.(remoteBusyCacheEntry); ok && now.Before(e.expiresAt) {
			return e.busy, e.ok
		}
	}
	probe := r.remoteBusyProbe
	if probe == nil {
		probe = r.defaultRemoteBusyProbe
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithTimeout(ctx, remoteBusyProbeTimeout)
	defer cancel()
	busy, ok := probe(pctx, sessionID)
	ttl := remoteBusyCacheTTL
	if !ok {
		ttl = remoteBusyUncertainCacheTT
	}
	r.remoteBusyCache.Store(sessionID, remoteBusyCacheEntry{busy: busy, ok: ok, expiresAt: now.Add(ttl)})
	return busy, ok
}

// defaultRemoteBusyProbe 默认 HTTP 探针：GET {CLAUDE_GO_REMOTE_BASE_URL}/api/sessions/{id}/rc/state。
// 安全护栏：CLAUDE_GO_REMOTE_TOKEN / CLAUDE_GO_APP_TOKEN 均为空时不发起任何网络 I/O，直接返回 (false, false)。
func (r *Runtime) defaultRemoteBusyProbe(ctx context.Context, sessionID string) (bool, bool) {
	token := strings.TrimSpace(os.Getenv("CLAUDE_GO_REMOTE_TOKEN"))
	if token == "" {
		token = strings.TrimSpace(os.Getenv("CLAUDE_GO_APP_TOKEN"))
	}
	if token == "" || strings.TrimSpace(sessionID) == "" {
		return false, false
	}
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("CLAUDE_GO_REMOTE_BASE_URL")), "/")
	if base == "" {
		base = "http://127.0.0.1:18089"
	}
	if ctx == nil {
		ctx = context.Background()
	}
	pctx, cancel := context.WithTimeout(ctx, remoteBusyProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, base+"/api/sessions/"+url.PathEscape(sessionID)+"/rc/state", nil)
	if err != nil {
		return false, false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-App-Id", "webapp")
	if m, ok := r.sessionIndex.Load(sessionID); ok {
		if sm, ok := m.(sessionMeta); ok && sm.userID != "" {
			req.Header.Set("X-RC-User", sm.userID)
		}
	}
	client := &http.Client{
		Timeout: remoteBusyProbeTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, false
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return false, false
	}
	return parseRemoteBusyJSON(raw)
}

func parseRemoteBusyJSON(raw []byte) (bool, bool) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return false, false
	}
	lookupBusy := func(obj map[string]json.RawMessage) (bool, bool) {
		v, exists := obj["busy"]
		if !exists {
			return false, false
		}
		var b bool
		if err := json.Unmarshal(v, &b); err != nil {
			return false, false
		}
		return b, true
	}
	if b, ok := lookupBusy(m); ok {
		return b, true
	}
	for _, key := range []string{"state", "data"} {
		if sub, exists := m[key]; exists {
			var sm map[string]json.RawMessage
			if err := json.Unmarshal(sub, &sm); err == nil && sm != nil {
				if b, ok := lookupBusy(sm); ok {
					return b, true
				}
			}
		}
	}
	return false, false
}
