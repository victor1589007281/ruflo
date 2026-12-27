package remotecontrol

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"
)

// codec_webapp.go — Go 侧 Codec A：canonical msg → webapp 帧词表映射。
//
// 与 WP8 webapp/backend/src/lib/claudeGoRemote.ts 的 translateCanonicalEnvelope 表 1:1 对齐。
// 注意：本映射只产纯协议帧，不伪造 webapp DB Message 持久化行（rc_message 行由 webapp 落库后下发）。

// CodecWebappTranslator 维护单会话块边界、已关闭工具块集合与文本累积的有状态翻译器。
// 零值可用；推荐用 NewCodecWebappTranslator() 构造。
type CodecWebappTranslator struct {
	mu            sync.Mutex
	blockOpen     bool
	blockKind     string // "text" | "thinking" | "tool"
	openIndex     int
	nextIndex     int
	openToolID    string
	deltaText     strings.Builder
	assistantText strings.Builder
	closedToolIDs map[string]bool
}

func NewCodecWebappTranslator() *CodecWebappTranslator {
	return &CodecWebappTranslator{
		closedToolIDs: make(map[string]bool),
	}
}

// TranslateCanonicalToWebapp 无状态单次翻译（每次调用独立临时状态，不跨调用累积增量文本）。
func TranslateCanonicalToWebapp(msg map[string]any) []map[string]any {
	return NewCodecWebappTranslator().Translate(msg)
}

func (t *CodecWebappTranslator) Translate(msg map[string]any) []map[string]any {
	if msg == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	// 兼容直接传入 envelope {seq, msg:{...}} 的便利调用。
	if inner, ok := msg["msg"].(map[string]any); ok && msg["type"] == nil {
		msg = inner
	}
	typ, _ := msg["type"].(string)

	switch typ {
	case SyntheticRCGap:
		out := codecWebappShallowCopy(msg)
		out["type"] = SyntheticRCGap
		return []map[string]any{out}

	case SyntheticReset:
		missing := codecWebappInt(msg["missing"])
		out := map[string]any{
			"type":    SyntheticRCGap,
			"stale":   true,
			"missing": missing,
		}
		if v, exists := msg["latestSeq"]; exists {
			out["latestSeq"] = v
		}
		return []map[string]any{out}

	case MsgTurnStart:
		frames := []map[string]any{}
		if stop := t.closeBlockLocked(); stop != nil {
			frames = append(frames, stop)
		}
		t.deltaText.Reset()
		t.assistantText.Reset()
		model := ""
		if m, ok := msg["model"].(string); ok {
			model = m
		}
		frames = append(frames,
			map[string]any{
				"type": "stream_event",
				"event": map[string]any{
					"type": "message_start",
					"message": map[string]any{
						"model": model,
						"usage": map[string]any{},
					},
				},
			},
			map[string]any{
				"type":     "rc_activity",
				"activity": map[string]any{"busy": true},
			},
		)
		return frames

	case MsgTextDelta:
		text := codecWebappStr(msg["text"])
		frames := []map[string]any{}
		if t.blockOpen && t.blockKind != "text" {
			frames = append(frames, t.blockStopFrameLocked())
		}
		if !t.blockOpen {
			idx := t.openNewBlockLocked("text")
			frames = append(frames, map[string]any{
				"type": "stream_event",
				"event": map[string]any{
					"type":          "content_block_start",
					"index":         idx,
					"content_block": map[string]any{"type": "text", "text": ""},
				},
			})
		}
		t.deltaText.WriteString(text)
		frames = append(frames, map[string]any{
			"type": "stream_event",
			"event": map[string]any{
				"type":  "content_block_delta",
				"index": t.openIndex,
				"delta": map[string]any{"type": "text_delta", "text": text},
			},
		})
		return frames

	case MsgThinkingDelta:
		text := codecWebappStr(msg["text"])
		if text == "" {
			text = codecWebappStr(msg["thinking"])
		}
		frames := []map[string]any{}
		if t.blockOpen && t.blockKind != "thinking" {
			frames = append(frames, t.blockStopFrameLocked())
		}
		if !t.blockOpen {
			idx := t.openNewBlockLocked("thinking")
			frames = append(frames, map[string]any{
				"type": "stream_event",
				"event": map[string]any{
					"type":          "content_block_start",
					"index":         idx,
					"content_block": map[string]any{"type": "thinking", "thinking": ""},
				},
			})
		}
		frames = append(frames, map[string]any{
			"type": "stream_event",
			"event": map[string]any{
				"type":  "content_block_delta",
				"index": t.openIndex,
				"delta": map[string]any{"type": "thinking_delta", "thinking": text},
			},
		})
		return frames

	case MsgToolStart:
		toolUseID := codecWebappFirstStr(msg, "toolUseId", "tool_use_id")
		name := codecWebappFirstStr(msg, "name", "toolName", "tool_name")
		if name == "" {
			name = "tool"
		}
		frames := []map[string]any{}
		if t.blockOpen {
			frames = append(frames, t.blockStopFrameLocked())
		}
		t.openIndex = t.nextIndex
		idx := t.openIndex
		t.nextIndex++
		frames = append(frames, map[string]any{
			"type": "stream_event",
			"event": map[string]any{
				"type":          "content_block_start",
				"index":         idx,
				"content_block": map[string]any{"type": "tool_use", "id": toolUseID, "name": name},
			},
		})
		inputVal := msg["input"]
		hasInput := inputVal != nil
		if !hasInput {
			inputVal = map[string]any{}
		}
		if hasInput {
			pj, err := json.Marshal(inputVal)
			if err == nil {
				frames = append(frames, map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type":  "content_block_delta",
						"index": idx,
						"delta": map[string]any{"type": "input_json_delta", "partial_json": string(pj)},
					},
				})
			}
		}
		// 工具块立即关闭，不置 blockOpen。
		frames = append(frames, map[string]any{
			"type": "stream_event",
			"event": map[string]any{
				"type":  "content_block_stop",
				"index": idx,
			},
		})
		if t.closedToolIDs == nil {
			t.closedToolIDs = make(map[string]bool)
		}
		if len(t.closedToolIDs) > 1024 {
			t.closedToolIDs = make(map[string]bool)
		}
		if toolUseID != "" {
			t.closedToolIDs[toolUseID] = true
		}
		frames = append(frames, map[string]any{
			"type": "assistant",
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "tool_use", "id": toolUseID, "name": name, "input": inputVal},
				},
			},
		})
		return frames

	case MsgToolDelta:
		toolUseID := codecWebappFirstStr(msg, "toolUseId", "tool_use_id", "tool_id")
		if toolUseID != "" && t.closedToolIDs != nil && t.closedToolIDs[toolUseID] {
			// tool_start 已携带完整 input 并关闭块：忽略后续 delta，防重复拼接 input JSON。
			return nil
		}
		partial := codecWebappFirstStr(msg, "partialJson", "partial_json", "text")
		idx := 0
		if t.blockOpen {
			idx = t.openIndex
		}
		return []map[string]any{
			{
				"type": "stream_event",
				"event": map[string]any{
					"type":  "content_block_delta",
					"index": idx,
					"delta": map[string]any{"type": "input_json_delta", "partial_json": partial},
				},
			},
		}

	case MsgToolDone:
		toolUseID := codecWebappFirstStr(msg, "toolUseId", "tool_use_id")
		isError := codecWebappBool(msg["isError"])
		if _, ok := msg["isError"]; !ok {
			isError = codecWebappBool(msg["is_error"])
		}
		contentVal := msg["content"]
		if contentVal == nil {
			contentVal = ""
		} else if _, ok := contentVal.(string); !ok {
			if b, err := json.Marshal(contentVal); err == nil {
				contentVal = string(b)
			}
		}
		return []map[string]any{
			{
				"type": "user",
				"message": map[string]any{
					"role": "user",
					"content": []any{
						map[string]any{
							"type":        "tool_result",
							"tool_use_id": toolUseID,
							"content":     contentVal,
							"is_error":    isError,
						},
					},
				},
			},
		}

	case MsgAssistantMessage:
		text := codecWebappStr(msg["text"])
		blocks := codecWebappContentSlice(msg["content"])
		if blocks == nil {
			blocks = []any{map[string]any{"type": "text", "text": text}}
		}
		if text != "" {
			t.assistantText.WriteString(text)
		}
		return []map[string]any{
			{
				"type": "assistant",
				"message": map[string]any{
					"role":    "assistant",
					"content": blocks,
				},
			},
		}

	case MsgTurnDone:
		frames := []map[string]any{}
		if stop := t.closeBlockLocked(); stop != nil {
			frames = append(frames, stop)
		}
		status := codecWebappStr(msg["status"])
		if status == "" {
			status = "completed"
		}
		isError := status == "failed" || codecWebappBool(msg["is_error"]) || codecWebappBool(msg["isError"])
		subtype := "success"
		if status == "failed" || status == "cancelled" || status == "interrupted" || status == "canceled" || isError {
			subtype = "error_during_execution"
		}
		numTurns := codecWebappInt(msg["numTurns"])
		if _, ok := msg["numTurns"]; !ok {
			numTurns = codecWebappInt(msg["num_turns"])
		}
		if numTurns < 1 {
			numTurns = 1
		}

		resultText := ""
		if status == "failed" {
			resultText = codecWebappFirstNonEmpty(
				codecWebappStr(msg["error"]),
				codecWebappStr(msg["text"]),
				codecWebappStr(msg["result"]),
				codecWebappStr(msg["reply"]),
				t.assistantText.String(),
				t.deltaText.String(),
			)
		} else {
			resultText = codecWebappFirstNonEmpty(
				codecWebappStr(msg["text"]),
				codecWebappStr(msg["result"]),
				codecWebappStr(msg["reply"]),
				t.assistantText.String(),
				t.deltaText.String(),
			)
		}
		if strings.TrimSpace(resultText) == "" {
			switch {
			case status == "failed":
				resultText = "本轮执行失败"
			case status == "cancelled" || status == "interrupted":
				resultText = "（本轮已中断）"
			default:
				resultText = "已完成回合"
			}
		}
		t.deltaText.Reset()
		t.assistantText.Reset()

		frames = append(frames,
			map[string]any{
				"type":      "result",
				"subtype":   subtype,
				"num_turns": numTurns,
				"result":    resultText,
				"is_error":  isError,
			},
			map[string]any{
				"type":     "rc_activity",
				"activity": map[string]any{"busy": false},
			},
		)
		return frames

	case MsgPermissionRequest:
		createdAt, ok := codecWebappEpochMs(codecWebappFirstVal(msg, "createdAt", "created_at"))
		if !ok {
			createdAt = time.Now().UnixMilli()
		}
		input := msg["input"]
		if input == nil {
			input = map[string]any{}
		}
		perm := map[string]any{
			"id":          codecWebappStr(msg["id"]),
			"tool_use_id": codecWebappFirstStr(msg, "toolUseId", "tool_use_id"),
			"tool_name":   codecWebappFirstStr(msg, "toolName", "tool_name"),
			"input":       input,
			"created_at":  createdAt,
		}
		if reason := codecWebappStr(msg["reason"]); reason != "" {
			perm["reason"] = reason
		}
		if exp, exists := codecWebappFirstExists(msg, "expiresAt", "expires_at"); exists && exp != nil {
			perm["expires_at"] = exp
		}
		return []map[string]any{{"type": "permission_request", "permission": perm}}

	case MsgPermissionResolved:
		perm := map[string]any{
			"id":    codecWebappStr(msg["id"]),
			"allow": codecWebappBool(msg["allow"]),
		}
		if m, exists := msg["message"]; exists && m != nil && codecWebappStr(m) != "" {
			perm["message"] = m
		}
		if codecWebappBool(msg["timeout"]) {
			perm["timeout"] = true
		}
		return []map[string]any{{"type": "permission_result", "permission": perm}}

	case MsgQuestionRequest:
		createdAt, ok := codecWebappEpochMs(codecWebappFirstVal(msg, "createdAt", "created_at"))
		if !ok {
			createdAt = time.Now().UnixMilli()
		}
		questions := msg["questions"]
		if questions == nil {
			questions = []any{}
		}
		q := map[string]any{
			"id":         codecWebappStr(msg["id"]),
			"questions":  questions,
			"created_at": createdAt,
		}
		return []map[string]any{{"type": "question_request", "question": q}}

	case MsgQuestionResolved:
		q := map[string]any{"id": codecWebappStr(msg["id"])}
		if codecWebappBool(msg["cancelled"]) {
			q["cancelled"] = true
			if m, exists := msg["message"]; exists && m != nil {
				q["message"] = m
			}
		} else if ans, exists := msg["answers"]; exists {
			q["answers"] = ans
		}
		if codecWebappBool(msg["timeout"]) {
			q["timeout"] = true
		}
		return []map[string]any{{"type": "question_result", "question": q}}

	case MsgInterrupted:
		reason := codecWebappStr(msg["reason"])
		if reason == "" {
			reason = "interrupted"
		}
		frame := map[string]any{
			"type":           "turn_interrupted",
			"reason":         reason,
			"at":             time.Now().UnixMilli(),
			"last_user_text": codecWebappFirstStr(msg, "lastUserText", "last_user_text"),
		}
		if ts, ok := codecWebappEpochMs(codecWebappFirstVal(msg, "turnStartedAt", "turn_started_at")); ok {
			frame["turn_started_at"] = ts
		}
		inflight := msg["inflight"]
		if inflight == nil {
			frame["inflight"] = []string{}
		} else if rv := reflect.ValueOf(inflight); rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
			if rv.Len() == 0 {
				frame["inflight"] = []string{}
			} else {
				frame["inflight"] = inflight
			}
		} else {
			frame["inflight"] = []string{}
		}
		return []map[string]any{frame}

	case MsgTurnInterruptAck:
		mode := codecWebappStr(msg["mode"])
		if mode == "" {
			mode = "control"
		}
		frame := map[string]any{"type": "rc_interrupt_ack", "mode": mode}
		if tid := codecWebappStr(msg["turnId"]); tid != "" {
			frame["turnId"] = tid
		}
		return []map[string]any{frame}

	case MsgActivity:
		busy := false
		if b, ok := msg["busy"]; ok {
			busy = codecWebappBool(b)
		} else if s, ok := msg["status"].(string); ok {
			busy = s == "running"
		}
		activity := map[string]any{"busy": busy}
		if st, exists := msg["status"]; exists {
			activity["status"] = st
		}
		if sum, exists := msg["summary"]; exists {
			activity["summary"] = sum
		}
		return []map[string]any{{"type": "rc_activity", "activity": activity}}

	case MsgTaskStarted, MsgTaskProgress, MsgTaskNotification:
		frame := codecWebappShallowCopy(msg)
		delete(frame, "type")
		frame["type"] = "system"
		frame["subtype"] = typ
		return []map[string]any{frame}

	case MsgTurnQueued:
		return []map[string]any{{"type": "rc_activity", "activity": map[string]any{"busy": true}}}

	case MsgError:
		m := codecWebappFirstStr(msg, "message", "error")
		if m == "" {
			if errObj, ok := msg["error"].(map[string]any); ok {
				m = codecWebappStr(errObj["message"])
			}
		}
		if m == "" {
			m = "远端执行出错"
		}
		runes := []rune(m)
		if len(runes) > 1000 {
			m = string(runes[:1000])
		}
		return []map[string]any{{"type": "rc_error", "message": m}}

	default:
		return []map[string]any{{
			"type":     "rc_activity",
			"activity": map[string]any{"busy": false, "system_status": "unknown_frame"},
		}}
	}
}

func (t *CodecWebappTranslator) blockStopFrameLocked() map[string]any {
	idx := t.openIndex
	t.blockOpen = false
	t.blockKind = ""
	t.openToolID = ""
	return map[string]any{
		"type": "stream_event",
		"event": map[string]any{
			"type":  "content_block_stop",
			"index": idx,
		},
	}
}

func (t *CodecWebappTranslator) closeBlockLocked() map[string]any {
	if !t.blockOpen {
		return nil
	}
	return t.blockStopFrameLocked()
}

func (t *CodecWebappTranslator) openNewBlockLocked(kind string) int {
	t.blockOpen = true
	t.blockKind = kind
	t.openIndex = t.nextIndex
	t.nextIndex++
	return t.openIndex
}

// ─── 本文件内部辅助（codecWebapp 前缀） ───────────────────────────────────────

func codecWebappShallowCopy(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

func codecWebappStr(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}

func codecWebappBool(v any) bool {
	switch b := v.(type) {
	case bool:
		return b
	case string:
		return b == "true" || b == "1"
	case float64:
		return b != 0
	case int:
		return b != 0
	default:
		return false
	}
}

func codecWebappInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	case json.Number:
		i, _ := strconv.Atoi(string(n))
		return i
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err != nil {
			return 0
		}
		return int(f)
	default:
		return 0
	}
}

func codecWebappFirstVal(m map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			return v
		}
	}
	return nil
}

func codecWebappFirstExists(m map[string]any, keys ...string) (any, bool) {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			return v, true
		}
	}
	return nil, false
}

func codecWebappFirstStr(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			if s := codecWebappStr(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func codecWebappFirstNonEmpty(vals ...string) string {
	for _, s := range vals {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func codecWebappContentSlice(c any) []any {
	if c == nil {
		return nil
	}
	if arr, ok := c.([]any); ok {
		if len(arr) == 0 {
			return nil
		}
		return arr
	}
	rv := reflect.ValueOf(c)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return nil
	}
	if rv.Len() == 0 {
		return nil
	}
	out := make([]any, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		out[i] = rv.Index(i).Interface()
	}
	return out
}

// codecWebappEpochMs 对齐 TS toEpochMs：RFC3339 字符串 / 数字字符串 / epoch 秒或毫秒 → epoch ms。
func codecWebappEpochMs(v any) (int64, bool) {
	switch n := v.(type) {
	case float64:
		if n > 0 && n < 1e11 {
			return int64(n * 1000), true
		}
		return int64(n), true
	case int:
		if n > 0 && n < 1e11 {
			return int64(n) * 1000, true
		}
		return int64(n), true
	case int64:
		if n > 0 && n < 1e11 {
			return n * 1000, true
		}
		return n, true
	case json.Number:
		f, err := n.Float64()
		if err != nil {
			return 0, false
		}
		return codecWebappEpochMs(f)
	case string:
		s := strings.TrimSpace(n)
		if s == "" {
			return 0, false
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return codecWebappEpochMs(f)
		}
		if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return ts.UnixMilli(), true
		}
		if ts, err := time.Parse(time.RFC3339, s); err == nil {
			return ts.UnixMilli(), true
		}
		return 0, false
	default:
		return 0, false
	}
}
