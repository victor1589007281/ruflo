package main

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/api"
)

// gatewayRequestTrace 是一次入站 /messages 请求的关联状态。模型和上游指标由
// 处理链逐步补齐，最终只输出白名单字段；请求体、响应体和鉴权头不进入这里。
type gatewayRequestTrace struct {
	id string

	mu             sync.Mutex
	requestedModel string
	model          string
	resolved       string
	alias          string
	aliasOf        string
	provider       string
	protocol       string
	transport      string
	dispatch       string
	app            string
	sessionID      string
	stream         bool
	attempts       int
	upstreamStatus int

	apiSeen       bool
	apiRec        api.LLMCallRecord
	outputChars   int
	thinkingChars int
	toolCalls     int
}

type gatewayRequestTraceKey struct{}

func newGatewayRequestTrace(r *http.Request) (*http.Request, *gatewayRequestTrace) {
	id := strings.TrimSpace(r.Header.Get("X-Request-ID"))
	if !validGatewayRequestID(id) {
		id = "gwreq-" + newSessionID()
	}
	tr := &gatewayRequestTrace{id: id}
	return r.WithContext(context.WithValue(r.Context(), gatewayRequestTraceKey{}, tr)), tr
}

func validGatewayRequestID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}

func gatewayRequestTraceFrom(r *http.Request) *gatewayRequestTrace {
	if r == nil {
		return nil
	}
	tr, _ := r.Context().Value(gatewayRequestTraceKey{}).(*gatewayRequestTrace)
	return tr
}

func (t *gatewayRequestTrace) setModel(model, resolved string, stream bool) {
	if t == nil {
		return
	}
	t.mu.Lock()
	if t.requestedModel == "" {
		t.requestedModel = model
	}
	t.model, t.resolved, t.stream = model, resolved, stream
	t.mu.Unlock()
}

func (t *gatewayRequestTrace) observeAPI(rec api.LLMCallRecord) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.attempts = rec.Retries + 1
	t.upstreamStatus = rec.HTTPStatus
	t.apiSeen = true
	t.apiRec = rec
	t.mu.Unlock()
}

func (t *gatewayRequestTrace) observeUpstream(attempts, status int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.attempts = attempts
	t.upstreamStatus = status
	t.mu.Unlock()
}

func (t *gatewayRequestTrace) log(status int, started time.Time) {
	t.mu.Lock()
	model, resolved, stream := t.model, t.resolved, t.stream
	attempts, upstreamStatus := t.attempts, t.upstreamStatus
	t.mu.Unlock()
	log.Printf("[anthropic-gateway] request_complete request_id=%s model=%s resolved=%s stream=%t status=%d upstream_status=%d attempts=%d duration_ms=%d",
		t.id, orDefault(model, "unknown"), orDefault(resolved, "unknown"), stream,
		status, upstreamStatus, attempts, time.Since(started).Milliseconds())
}

// gatewayStatusWriter 记录真正写给下游的首个状态码，并保留流式/劫持接口。
// 没有写出响应（例如客户端先取消）时状态保持 0，不能伪报 200。
type gatewayStatusWriter struct {
	http.ResponseWriter
	status int
}

func (w *gatewayStatusWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *gatewayStatusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *gatewayStatusWriter) Flush() {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *gatewayStatusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("response writer does not support hijacking")
	}
	return h.Hijack()
}

func (w *gatewayStatusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// handleMessages 给所有成功、校验失败和上游失败路径一个统一的结束日志。
// 具体处理仍在 handleMessagesRequest，避免在多个 return 分支各写一套口径。
func (g *gateway) handleMessages(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	r, tr := newGatewayRequestTrace(r)
	w.Header().Set("X-Request-ID", tr.id)
	sw := &gatewayStatusWriter{ResponseWriter: w}
	defer func() {
		tr.log(sw.status, started)
		g.recordFeatureEvent(tr, sw.status, started)
	}()
	g.handleMessagesRequest(sw, r)
}
