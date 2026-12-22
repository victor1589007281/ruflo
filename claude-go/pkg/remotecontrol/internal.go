package remotecontrol

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// internal.go — WP4 独立 loopback 内部桥（绝不挂公开 wiki mux）。

const internalMaxBodyBytes = 1 << 20 // 1MB

// InternalServer 只绑定 127.0.0.1，通过 x-rc-token 与 sessionId 做会话隔离与恒时比对。
type InternalServer struct {
	deps        InternalServerDeps
	permTimeout time.Duration
	nowFn       func() time.Time
	logf        func(string, ...any)

	mu         sync.RWMutex
	started    bool
	closed     bool
	ln         net.Listener
	httpServer *http.Server
	port       int
	url        string
	closeCh    chan struct{}
	closeOnce  sync.Once
	closeErr   error
}

// NewInternalServer 构造内部桥实例（此时尚未监听端口，调 Start 后生效）。
func NewInternalServer(deps InternalServerDeps) *InternalServer {
	permTimeout := deps.PermTimeout
	if permTimeout <= 0 {
		permTimeout = DefaultPermTimeout
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logf := deps.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &InternalServer{
		deps:        deps,
		permTimeout: permTimeout,
		nowFn:       nowFn,
		logf:        logf,
		closeCh:     make(chan struct{}),
	}
}

// Start 同步绑定 127.0.0.1:<port>（port=0 时随机），返回时端口已可连接。
func (s *InternalServer) Start(ctx context.Context, port int) error {
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("remotecontrol: internal server already started")
	}
	if s.closed {
		s.mu.Unlock()
		return errors.New("remotecontrol: internal server already closed")
	}

	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		s.mu.Unlock()
		return err
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		s.mu.Unlock()
		return errors.New("remotecontrol: internal server unexpected listener address type")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/internal/rc/permission", s.handlePermission)
	mux.HandleFunc("/internal/rc/ask", s.handleAsk)
	mux.HandleFunc("/internal/rc/ingest", s.handleIngest)

	// 不设置 WriteTimeout：长轮询分片（默认 25s）不能被 server 写超时砍断；
	// 分片自身的超时由 BridgeApprove 的 slice 控制，连接关闭由 http.Server.Close 立即生效。
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	s.started = true
	s.ln = ln
	s.httpServer = srv
	s.port = addr.Port
	s.url = "http://127.0.0.1:" + strconv.Itoa(addr.Port)
	s.mu.Unlock()

	go func() {
		err := srv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logf("remotecontrol: internal bridge Serve exited: %v", err)
		}
	}()

	// ctx 取消时自动关闭；显式 Close 时 closeCh 关闭让本 goroutine 立即退出（不泄漏 goroutine）。
	go func() {
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-s.closeCh:
		}
	}()
	return nil
}

func (s *InternalServer) URL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.url
}

func (s *InternalServer) Port() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.port
}

// Close 立即关闭 listener 与所有活跃连接（不调用 Shutdown 干等长轮询，避免卡 25s）。
func (s *InternalServer) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		srv := s.httpServer
		ln := s.ln
		close(s.closeCh)
		s.mu.Unlock()

		if srv != nil {
			err := srv.Close()
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.closeErr = err
			}
		} else if ln != nil {
			_ = ln.Close()
		}
	})
	return s.closeErr
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

func internalWriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// internalSessionBody 解析请求 JSON body 并校验 sessionId + x-rc-token。
// 鉴权失败一律先写响应并返回 ok=false；绝不记录或泄露 token。
func (s *InternalServer) internalSessionBody(w http.ResponseWriter, r *http.Request) (string, []byte, map[string]json.RawMessage, bool) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		internalWriteJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return "", nil, nil, false
	}

	r.Body = http.MaxBytesReader(w, r.Body, internalMaxBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		internalWriteJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request body"})
		return "", nil, nil, false
	}
	var fields map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &fields) != nil || fields == nil {
		internalWriteJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return "", nil, nil, false
	}

	sid := internalFirstString(fields, "sessionId", "session_id", "sid")
	if sid == "" {
		internalWriteJSON(w, http.StatusBadRequest, map[string]any{"error": "sessionId required"})
		return "", nil, nil, false
	}

	gotToken := r.Header.Get("x-rc-token")
	if gotToken == "" || s.deps.TokenFunc == nil {
		internalWriteJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return "", nil, nil, false
	}
	wantToken, err := s.deps.TokenFunc(sid)
	if err != nil || wantToken == "" {
		// token 获取失败或为空一律 401 fail-closed，绝不放行。
		internalWriteJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return "", nil, nil, false
	}
	if subtle.ConstantTimeCompare([]byte(gotToken), []byte(wantToken)) != 1 {
		internalWriteJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return "", nil, nil, false
	}
	return sid, raw, fields, true
}

func internalFirstString(m map[string]json.RawMessage, keys ...string) string {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || len(raw) == 0 {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return s
		}
	}
	return ""
}

func internalFirstInt64(m map[string]json.RawMessage, keys ...string) int64 {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok || len(raw) == 0 {
			continue
		}
		var n json.Number
		if json.Unmarshal(raw, &n) == nil {
			if i, err := n.Int64(); err == nil {
				return i
			}
			if f, err := n.Float64(); err == nil {
				return int64(f)
			}
		}
	}
	return 0
}

func (s *InternalServer) internalSlice(fields map[string]json.RawMessage) time.Duration {
	ms := internalFirstInt64(fields, "sliceMs", "timeoutMs")
	slice := DefaultBridgeSlice
	if ms > 0 {
		slice = time.Duration(ms) * time.Millisecond
	}
	if slice > s.permTimeout {
		slice = s.permTimeout
	}
	return slice
}

func (s *InternalServer) internalBroker(w http.ResponseWriter, sid string) Broker {
	if s.deps.BrokerFunc == nil {
		internalWriteJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
		return nil
	}
	b := s.deps.BrokerFunc(sid)
	if b == nil {
		internalWriteJSON(w, http.StatusNotFound, map[string]any{"error": "session not found"})
		return nil
	}
	return b
}

func (s *InternalServer) handlePermission(w http.ResponseWriter, r *http.Request) {
	sid, _, fields, ok := s.internalSessionBody(w, r)
	if !ok {
		return
	}
	b := s.internalBroker(w, sid)
	if b == nil {
		return
	}

	rid := internalFirstString(fields, "requestId", "request_id")
	if rid == "" {
		rid = bridgeNewUUID()
	}
	toolName := internalFirstString(fields, "tool_name", "toolName")
	if toolName == "" {
		internalWriteJSON(w, http.StatusBadRequest, map[string]any{"error": "tool_name required"})
		return
	}
	toolUseID := internalFirstString(fields, "tool_use_id", "toolUseId")
	reason := internalFirstString(fields, "reason")
	input := fields["input"]
	if len(input) == 0 || !json.Valid(input) {
		input = json.RawMessage("{}")
	}

	req := ApprovalRequest{
		RequestID: rid,
		SessionID: sid,
		ToolUseID: toolUseID,
		ToolName:  toolName,
		Input:     input,
		Reason:    reason,
		CreatedAt: s.nowFn(),
	}
	v, err := b.BridgeApprove(r.Context(), req, s.internalSlice(fields))
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			// 客户端主动断开或服务关闭：无需再写响应。
			return
		}
		if errors.Is(err, ErrInvalidInput) {
			internalWriteJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request"})
			return
		}
		internalWriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "internal error"})
		return
	}
	internalWriteJSON(w, http.StatusOK, v)
}

func (s *InternalServer) handleAsk(w http.ResponseWriter, r *http.Request) {
	sid, _, fields, ok := s.internalSessionBody(w, r)
	if !ok {
		return
	}
	b := s.internalBroker(w, sid)
	if b == nil {
		return
	}

	questions := fields["questions"]
	if len(questions) == 0 || !json.Valid(questions) {
		internalWriteJSON(w, http.StatusBadRequest, map[string]any{"error": "questions required"})
		return
	}
	rid := internalFirstString(fields, "requestId", "request_id")
	if rid == "" {
		rid = bridgeNewUUID()
	}
	toolUseID := internalFirstString(fields, "tool_use_id", "toolUseId")

	req := AskRequest{
		RequestID: rid,
		SessionID: sid,
		ToolUseID: toolUseID,
		Questions: questions,
		CreatedAt: s.nowFn(),
	}
	v, err := b.BridgeAsk(r.Context(), req, s.internalSlice(fields))
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			return
		}
		if errors.Is(err, ErrInvalidInput) {
			internalWriteJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid request"})
			return
		}
		internalWriteJSON(w, http.StatusInternalServerError, map[string]any{"error": "internal error"})
		return
	}
	internalWriteJSON(w, http.StatusOK, v)
}

func (s *InternalServer) handleIngest(w http.ResponseWriter, r *http.Request) {
	sid, raw, _, ok := s.internalSessionBody(w, r)
	if !ok {
		return
	}
	if s.deps.IngestHandler == nil {
		internalWriteJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "ingest unavailable"})
		return
	}
	var req BridgeIngestReq
	if json.Unmarshal(raw, &req) != nil {
		internalWriteJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid ingest body"})
		return
	}
	// 强制绑定到已鉴权的 sid，防止跨会话写入帧或偏移。
	req.SessionID = sid
	resp, err := s.deps.IngestHandler(r.Context(), sid, req)
	if err != nil {
		internalWriteJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "ingest failed"})
		return
	}
	internalWriteJSON(w, http.StatusOK, resp)
}
