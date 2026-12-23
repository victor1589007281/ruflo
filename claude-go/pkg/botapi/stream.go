package botapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// handleStream 实现 SSE 实时事件流（契约 §4.5 SSE 段）。
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	defer s.metrics.IncStreamDisconnects()
	ctx := r.Context()
	uid := userIDFromCtx(ctx)

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")

	// 起始游标：query after 优先，再 Last-Event-ID，再 LatestSeq。
	var afterSeq int64
	hasCursor := false
	if raw := r.URL.Query().Get("after"); raw != "" {
		if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 0 {
			afterSeq = v
			hasCursor = true
		}
	}
	if !hasCursor {
		if raw := r.Header.Get("Last-Event-ID"); raw != "" {
			if v, err := strconv.ParseInt(raw, 10, 64); err == nil && v >= 0 {
				afterSeq = v
				hasCursor = true
			}
		}
	}

	curSeq := afterSeq
	if !hasCursor {
		latest, err := s.store.LatestSeq(ctx, uid)
		if err != nil {
			writeJSONStatus(w, http.StatusInternalServerError, botcontract.ErrorResponse{Error: err.Error()})
			return
		}
		curSeq = latest
	}

	w.WriteHeader(http.StatusOK)
	flushOK := s.flushResponse(w)
	if !flushOK {
		return
	}

	// 断档太老被清理：发送 bot.resync 后关闭连接。
	if afterSeq > 0 {
		minSeq, mErr := s.store.MinSeq(ctx)
		if mErr == nil && minSeq > 0 && afterSeq < minSeq-1 {
			latest, _ := s.store.LatestSeq(ctx, uid)
			resyncPayload, _ := json.Marshal(map[string]any{"seq": latest, "type": botcontract.EventResync})
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", latest, botcontract.EventResync, resyncPayload)
			_ = s.flushResponse(w)
			return
		}
	}

	writeEvent := func(ev botcontract.Event) bool {
		b, err := json.Marshal(ev)
		if err != nil {
			return true
		}
		if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", ev.Seq, ev.Type, b); err != nil {
			return false
		}
		if ev.Seq > curSeq {
			curSeq = ev.Seq
		}
		return true
	}

	poll := func() bool {
		evs, err := s.store.EventsAfter(ctx, userIDFromCtx(r.Context()), curSeq, 200)
		if err != nil {
			return ctx.Err() == nil
		}
		if len(evs) == 0 {
			return true
		}
		wrote := false
		for _, ev := range evs {
			if ev.Seq <= curSeq {
				continue // 单调游标保护：绝不假设连续 seq+1
			}
			if !writeEvent(ev) {
				return false
			}
			wrote = true
		}
		if wrote {
			return s.flushResponse(w)
		}
		return true
	}

	// 立即先拉一次存量游标之后的未读事件，降低客户端等待延迟。
	if !poll() {
		return
	}

	pollTicker := time.NewTicker(200 * time.Millisecond)
	defer pollTicker.Stop()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.stopCh:
			return
		case <-heartbeat.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			if !s.flushResponse(w) {
				return
			}
		case <-pollTicker.C:
			if !poll() {
				return
			}
		}
	}
}

func (s *Server) flushResponse(w http.ResponseWriter) bool {
	rc := http.NewResponseController(w)
	if err := rc.Flush(); err != nil {
		// httptest 或特殊 writer 兜底：尝试 http.Flusher 接口断言。
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
			return true
		}
		// 若 Flush 不支持，仍继续（不视为致命错误），除非写已失败。
		return true
	}
	return true
}
