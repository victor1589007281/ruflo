package remotecontrol

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
)

// official_stream.go — Codec B 官方 SSE 服务端流与数据源绑定。
//
// 安全与挂载边界：
//   - 本流只暴露 canonical 帧编码后的官方信封，绝不输出任何 token；
//   - 公网挂载由 main.go 在 OfficialEnvelopeEnabled（默认 false）为 true 时显式挂载；
//   - WP5 /rc/official 子路由也可通过 lookupOfficialStreamHandler()（init 注册为 ServeOfficialStream）委托。

// OfficialStreamSource 按 sessionID 返回本进程内已挂载会话的 Bus 与 Store。
// 返回 ok=false 或 bus=nil 时官方流返回 404。store 可为 nil（此时不提供 sidecar 落盘与 Contract 计数）。
type OfficialStreamSource func(sessionID string) (Bus, Store, bool)

type OfficialBridgeSessionRecord struct {
	Type                string   `json:"type"`
	SessionID           string   `json:"sessionId"`
	BridgeSessionID     string   `json:"bridgeSessionId"`
	LastSequenceNum     uint64   `json:"lastSequenceNum"`
	DeclaredDialogKinds []string `json:"declaredDialogKinds"`
	SessionGroupingID   string   `json:"sessionGroupingId"`
	Capabilities        []string `json:"capabilities"`
}

var (
	officialSourceMu sync.RWMutex
	officialSource   OfficialStreamSource

	officialBridgeMu    sync.Mutex
	officialMemBridge   = map[string]OfficialBridgeSessionRecord{}
	officialConnsMu     sync.Mutex
	officialActiveConns = map[string]int{}
)

// SetOfficialStreamSource 绑定/清空（传 nil）官方流的数据源（并发安全）。
func SetOfficialStreamSource(src OfficialStreamSource) {
	officialSourceMu.Lock()
	officialSource = src
	officialSourceMu.Unlock()
}

func officialGetStreamSource() OfficialStreamSource {
	officialSourceMu.RLock()
	defer officialSourceMu.RUnlock()
	return officialSource
}

func officialBusIsNil(b Bus) bool {
	if b == nil {
		return true
	}
	v := reflect.ValueOf(b)
	switch v.Kind() {
	case reflect.Ptr, reflect.Interface, reflect.Map, reflect.Func, reflect.Chan, reflect.Slice:
		return v.IsNil()
	}
	return false
}

func officialValidSessionID(sid string) bool {
	if strings.TrimSpace(sid) == "" {
		return false
	}
	return !strings.ContainsAny(sid, `/\`) && !strings.Contains(sid, "..") && !strings.ContainsRune(sid, 0)
}

func officialFormatUUID(h string) string {
	if len(h) != 32 {
		return h
	}
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

func officialBridgeSidecarPath(store Store, sessionID string) string {
	if store == nil || strings.TrimSpace(store.Dir()) == "" || !officialValidSessionID(sessionID) {
		return ""
	}
	return filepath.Join(store.Dir(), sessionID+".bridge-session.json")
}

// officialLoadBridgeRecord 读取（或初始化并持久化）bridge-session sidecar；0600 原子写。
func officialLoadBridgeRecord(store Store, sessionID string, floorSeq uint64) OfficialBridgeSessionRecord {
	officialBridgeMu.Lock()
	defer officialBridgeMu.Unlock()

	sidecarPath := officialBridgeSidecarPath(store, sessionID)
	memKey := "mem|" + sessionID
	if sidecarPath != "" {
		memKey = sidecarPath
	}

	rec := officialMemBridge[memKey]
	rec.Type = "bridge-session"
	rec.SessionID = sessionID
	rec.DeclaredDialogKinds = []string{"permission", "question"}
	rec.Capabilities = []string{"interrupt_receipt_v1", "msg_lifecycle_v1"}

	if sidecarPath != "" {
		if raw, err := os.ReadFile(sidecarPath); err == nil {
			var disk OfficialBridgeSessionRecord
			if json.Unmarshal(raw, &disk) == nil {
				if disk.BridgeSessionID != "" {
					rec.BridgeSessionID = disk.BridgeSessionID
				}
				if disk.SessionGroupingID != "" {
					rec.SessionGroupingID = disk.SessionGroupingID
				}
				if disk.LastSequenceNum > rec.LastSequenceNum {
					rec.LastSequenceNum = disk.LastSequenceNum
				}
			}
		}
	}
	if rec.BridgeSessionID == "" {
		rec.BridgeSessionID = officialFormatUUID(officialNewUUIDHex())
	}
	if rec.SessionGroupingID == "" {
		rec.SessionGroupingID = officialFormatUUID(officialNewUUIDHex())
	}
	if rec.LastSequenceNum < floorSeq {
		rec.LastSequenceNum = floorSeq
	}
	officialMemBridge[memKey] = rec
	if sidecarPath != "" {
		_ = officialWriteBridgeRecordAtomic(sidecarPath, rec)
	}
	return rec
}

// officialSaveBridgeRecord 持久化 bridge-session（lastSequenceNum 只增不减，ID 保持不变）。
func officialSaveBridgeRecord(store Store, sessionID string, rec OfficialBridgeSessionRecord) {
	officialBridgeMu.Lock()
	defer officialBridgeMu.Unlock()

	sidecarPath := officialBridgeSidecarPath(store, sessionID)
	memKey := "mem|" + sessionID
	if sidecarPath != "" {
		memKey = sidecarPath
	}
	if prev, ok := officialMemBridge[memKey]; ok {
		if prev.BridgeSessionID != "" {
			rec.BridgeSessionID = prev.BridgeSessionID
		}
		if prev.SessionGroupingID != "" {
			rec.SessionGroupingID = prev.SessionGroupingID
		}
		if prev.LastSequenceNum > rec.LastSequenceNum {
			rec.LastSequenceNum = prev.LastSequenceNum
		}
	}
	rec.Type = "bridge-session"
	rec.SessionID = sessionID
	if rec.DeclaredDialogKinds == nil {
		rec.DeclaredDialogKinds = []string{"permission", "question"}
	}
	if rec.Capabilities == nil {
		rec.Capabilities = []string{"interrupt_receipt_v1", "msg_lifecycle_v1"}
	}
	officialMemBridge[memKey] = rec
	if sidecarPath != "" {
		_ = officialWriteBridgeRecordAtomic(sidecarPath, rec)
	}
}

func officialWriteBridgeRecordAtomic(path string, rec OfficialBridgeSessionRecord) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".bridge-session-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := tmp.Chmod(0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func officialNewUUIDHex() string {
	var b [16]byte
	if _, err := io.ReadFull(rand.Reader, b[:]); err != nil {
		s := strconv.FormatUint(uint64(time.Now().UnixNano()), 16)
		for len(s) < 32 {
			s = "0" + s
		}
		s = s[len(s)-32:]
		s = s[:12] + "4" + s[13:]
		return s
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return hex.EncodeToString(b[:])
}

// officialCursorFromRequest 游标优先级：Last-Event-ID > ?from_sequence_num= > ?after=。
// 非法（负数/小数/非数字）忽略并继续尝试下一来源。
func officialCursorFromRequest(r *http.Request) *uint64 {
	if r == nil {
		return nil
	}
	try := func(raw string) *uint64 {
		s := strings.TrimSpace(raw)
		if s == "" {
			return nil
		}
		v, ok := officialParseUintString(s)
		if !ok {
			return nil
		}
		return &v
	}
	if v := try(r.Header.Get("Last-Event-ID")); v != nil {
		return v
	}
	q := r.URL.Query()
	if v := try(q.Get("from_sequence_num")); v != nil {
		return v
	}
	if v := try(q.Get("after")); v != nil {
		return v
	}
	return nil
}

func officialWriteJSONError(w http.ResponseWriter, status int, errCode string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": errCode})
}

// ServeOfficialStream 提供 GET /v1/code/sessions/{sessionID}/events/stream 官方信封 SSE。
func ServeOfficialStream(w http.ResponseWriter, r *http.Request, sessionID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		officialWriteJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	if !officialValidSessionID(sessionID) {
		officialWriteJSONError(w, http.StatusBadRequest, "invalid_session_id")
		return
	}

	src := officialGetStreamSource()
	if src == nil {
		officialWriteJSONError(w, http.StatusNotFound, "not_found")
		return
	}
	bus, store, ok := src(sessionID)
	if !ok || officialBusIsNil(bus) {
		officialWriteJSONError(w, http.StatusNotFound, "not_found")
		return
	}

	// 在 WriteHeader 前断言 Flusher。
	if _, canFlush := w.(http.Flusher); !canFlush {
		officialWriteJSONError(w, http.StatusInternalServerError, "streaming_unsupported")
		return
	}
	rc := http.NewResponseController(w)

	// 单会话并发连接上限（默认 8）。
	officialConnsMu.Lock()
	if officialActiveConns[sessionID] >= DefaultMaxSSEPerSession {
		officialConnsMu.Unlock()
		officialWriteJSONError(w, http.StatusTooManyRequests, "too_many_connections")
		return
	}
	officialActiveConns[sessionID]++
	officialConnsMu.Unlock()
	defer func() {
		officialConnsMu.Lock()
		officialActiveConns[sessionID]--
		if officialActiveConns[sessionID] <= 0 {
			delete(officialActiveConns, sessionID)
		}
		officialConnsMu.Unlock()
	}()

	cursor := officialCursorFromRequest(r)
	floorSeq := uint64(0)
	if cursor != nil {
		floorSeq = *cursor
	}
	// sidecar 持久记录游标（断点续传不回退）。
	sidecarRec := officialLoadBridgeRecord(store, sessionID, floorSeq)
	after := cursor
	if after == nil && sidecarRec.LastSequenceNum > 0 {
		a := sidecarRec.LastSequenceNum
		after = &a
	}

	ch, cancel := bus.Subscribe(after, ListenerQueueCap)
	defer cancel()

	lastSentSeq := sidecarRec.LastSequenceNum
	persistedSeq := sidecarRec.LastSequenceNum
	rec := sidecarRec
	defer officialSaveBridgeRecord(store, sessionID, rec)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	h.Set("Connection", "keep-alive")
	h.Set("anthropic-version", "2023-06-01")
	w.WriteHeader(http.StatusOK)

	_, _ = io.WriteString(w, "retry: 2000\n\n")
	recData, err := json.Marshal(rec)
	if err == nil {
		// bridge-session 首帧无 id: 行，不占 sequence_num。
		_, _ = io.WriteString(w, "event: bridge-session\ndata: ")
		_, _ = w.Write(recData)
		_, _ = io.WriteString(w, "\n\n")
	}
	_ = rc.Flush()

	hbTicker := time.NewTicker(15 * time.Second)
	defer hbTicker.Stop()
	persistTicker := time.NewTicker(250 * time.Millisecond)
	defer persistTicker.Stop()

	flushAll := func() {
		_ = rc.Flush()
	}

	for {
		select {
		case <-r.Context().Done():
			return

		case <-hbTicker.C:
			if _, err := io.WriteString(w, ": hb\n\n"); err != nil {
				return
			}
			flushAll()

		case <-persistTicker.C:
			if rec.LastSequenceNum > persistedSeq {
				persistedSeq = rec.LastSequenceNum
				officialSaveBridgeRecord(store, sessionID, rec)
			}

		case f, open := <-ch:
			if !open {
				// 监听者被 Bus 关闭（慢消费或 Bus 关闭）：正常退出，客户端按最后 seq 重连。
				officialSaveBridgeRecord(store, sessionID, rec)
				return
			}

			msgType := f.Type
			if f.Msg != nil {
				if t, ok := f.Msg["type"].(string); ok && t != "" {
					msgType = t
				}
			}

			if f.IsSynthetic() || msgType == SyntheticRCGap || msgType == SyntheticReset {
				m := officialShallowCopyMap(f.Msg)
				if msgType == "" {
					msgType = SyntheticRCGap
				}
				m["type"] = msgType
				// 合成帧不带 sequence_num、不带 id:，客户端不得推进 lastSequenceNum。
				delete(m, "sequence_num")
				data, err := json.Marshal(m)
				if err != nil {
					continue
				}
				if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", msgType, data); err != nil {
					return
				}
				flushAll()
				continue
			}

			msgMap := officialShallowCopyMap(f.Msg)
			typ, _ := msgMap["type"].(string)
			if typ == "" {
				typ = f.Type
				if typ == "" {
					typ = "message"
				}
				msgMap["type"] = typ
			}
			env := EncodeOfficialEnvelope(f.Seq, msgMap)
			data, err := json.Marshal(env)
			if err != nil {
				continue
			}
			evType, _ := env["event_type"].(string)
			if evType == "" {
				evType = "client_event"
			}
			if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", f.Seq, evType, data); err != nil {
				return
			}
			flushAll()

			if f.Seq > lastSentSeq {
				lastSentSeq = f.Seq
			}
			if lastSentSeq > rec.LastSequenceNum {
				rec.LastSequenceNum = lastSentSeq
			}

			if store != nil && !officialIsKnownCanonicalType(typ) {
				_, _ = store.Update(func(s *PersistedState) {
					s.Contract.UnknownFrames++
					if s.Contract.Kinds == nil {
						s.Contract.Kinds = map[string]int{}
					}
					s.Contract.Kinds[typ]++
					found := false
					for _, name := range s.Contract.Samples {
						if name == typ {
							found = true
							break
						}
					}
					if !found && len(s.Contract.Samples) < 64 {
						// 只记录类型名，绝不写 payload 值（防敏感数据外泄）。
						s.Contract.Samples = append(s.Contract.Samples, typ)
					}
				})
			}
		}
	}
}

// NewOfficialEnvelopeHandler 返回无参官方信封 HTTP handler：
//   - /v1/code/sessions/{id}/events/stream → ServeOfficialStream
//   - /v1/code/sessions/{id}（GET）→ bridge-session 元信息 JSON
//   - 其它路径且带 ?sessionId= → 兜底走 ServeOfficialStream（方便自定义挂载与测试）
func NewOfficialEnvelopeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const prefix = "/v1/code/sessions/"
		if idx := strings.Index(r.URL.Path, prefix); idx >= 0 {
			rest := strings.TrimPrefix(r.URL.Path[idx+len(prefix):], "/")
			parts := strings.Split(rest, "/")
			sid := parts[0]
			if unescaped, err := url.PathUnescape(sid); err == nil {
				sid = unescaped
			}
			if sid == "" {
				officialWriteJSONError(w, http.StatusBadRequest, "session_id_required")
				return
			}
			tail := ""
			if len(parts) > 1 {
				tail = strings.Trim(strings.Join(parts[1:], "/"), "/")
			}
			if tail == "" {
				// GET /v1/code/sessions/{id} → bridge-session 元信息
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", http.MethodGet)
					officialWriteJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed")
					return
				}
				src := officialGetStreamSource()
				if src == nil {
					officialWriteJSONError(w, http.StatusNotFound, "not_found")
					return
				}
				bus, store, ok := src(sid)
				if !ok || officialBusIsNil(bus) {
					officialWriteJSONError(w, http.StatusNotFound, "not_found")
					return
				}
				rec := officialLoadBridgeRecord(store, sid, 0)
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("anthropic-version", "2023-06-01")
				w.WriteHeader(http.StatusOK)
				_ = json.NewEncoder(w).Encode(rec)
				return
			}
			if tail == "events/stream" {
				ServeOfficialStream(w, r, sid)
				return
			}
			officialWriteJSONError(w, http.StatusNotFound, "not_found")
			return
		}

		// 非 /v1/code/... 自定义挂载路径：query sessionId 兜底。
		sid := r.URL.Query().Get("sessionId")
		if sid == "" {
			sid = r.URL.Query().Get("session_id")
		}
		if sid == "" {
			officialWriteJSONError(w, http.StatusBadRequest, "session_id_required")
			return
		}
		ServeOfficialStream(w, r, sid)
	})
}
