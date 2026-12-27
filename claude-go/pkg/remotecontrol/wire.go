package remotecontrol

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// NewMsgFrame 构造普通 canonical 帧（Seq>0）。fields 会被浅拷贝并写入 "type"。
func NewMsgFrame(seq uint64, msgType string, fields map[string]any, at time.Time) Frame {
	m := make(map[string]any, len(fields)+1)
	for k, v := range fields {
		m[k] = v
	}
	m["type"] = msgType
	if at.IsZero() {
		at = time.Now()
	}
	return Frame{Seq: seq, Type: msgType, Msg: m, At: at}
}

// NewSyntheticFrame 构造不占 seq 的合成帧（rc_gap / reset）。
func NewSyntheticFrame(msgType string, fields map[string]any) Frame {
	m := make(map[string]any, len(fields)+1)
	for k, v := range fields {
		m[k] = v
	}
	m["type"] = msgType
	return Frame{Seq: 0, Type: msgType, Msg: m, At: time.Now(), Synthetic: true}
}

// IsSynthetic 报告是否为不占 seq 的合成帧。
func (f Frame) IsSynthetic() bool {
	return f.Synthetic || f.Seq == 0
}

// dataBytes 返回 data: 后的 JSON：
// 普通帧为 {"seq":N,"msg":{...},"at":"RFC3339Nano"}，合成帧为扁平的 {"type":"rc_gap",...}。
func (f Frame) dataBytes() ([]byte, error) {
	if f.IsSynthetic() {
		m := f.Msg
		if m == nil {
			m = map[string]any{"type": f.Type}
		}
		return json.Marshal(m)
	}
	msgBytes, err := json.Marshal(f.Msg)
	if err != nil {
		return nil, err
	}
	return json.Marshal(Envelope{Seq: f.Seq, Msg: msgBytes, At: f.At.UTC()})
}

// NDJSONLine 返回一行 <sid>.ndjson 落盘字节（含末尾换行）。合成帧返回 nil（不落盘）。
func (f Frame) NDJSONLine() ([]byte, error) {
	if f.IsSynthetic() {
		return nil, nil
	}
	b, err := f.dataBytes()
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// SSEBytes 返回完整 SSE 事件字节（含末尾空行）。
// 合成帧（Seq==0）绝不写 id: 行，防止污染浏览器 EventSource 的 Last-Event-ID。
func (f Frame) SSEBytes() ([]byte, error) {
	b, err := f.dataBytes()
	if err != nil {
		return nil, err
	}
	ev := f.Type
	if ev == "" && f.Msg != nil {
		if s, ok := f.Msg["type"].(string); ok {
			ev = s
		}
	}
	var sb strings.Builder
	if !f.IsSynthetic() {
		sb.WriteString("id: ")
		sb.WriteString(strconv.FormatUint(f.Seq, 10))
		sb.WriteByte('\n')
	}
	sb.WriteString("event: ")
	sb.WriteString(ev)
	sb.WriteString("\ndata: ")
	sb.Write(b)
	sb.WriteString("\n\n")
	return []byte(sb.String()), nil
}

// ParseNDJSONLine 解析一行 NDJSON；空行返回错误（调用方跳过末尾空行）。
func ParseNDJSONLine(line []byte) (Frame, error) {
	line = []byte(strings.TrimSpace(string(line)))
	if len(line) == 0 {
		return Frame{}, errors.New("empty ndjson line")
	}
	var env Envelope
	if err := json.Unmarshal(line, &env); err != nil {
		return Frame{}, err
	}
	if env.Seq == 0 || len(env.Msg) == 0 {
		return Frame{}, errors.New("ndjson envelope missing seq or msg")
	}
	var m map[string]any
	if err := json.Unmarshal(env.Msg, &m); err != nil {
		return Frame{}, err
	}
	t, _ := m["type"].(string)
	return Frame{Seq: env.Seq, Type: t, Msg: m, At: env.At}, nil
}

// WriteSSEFrame 将一帧按 SSE 线协议写到 w。
func WriteSSEFrame(w io.Writer, f Frame) error {
	b, err := f.SSEBytes()
	if err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

// WriteSSEHeartbeat 写 ": hb\n\n" 注释心跳（不影响 Last-Event-ID）。
func WriteSSEHeartbeat(w io.Writer) error {
	_, err := io.WriteString(w, ": hb\n\n")
	return err
}

// CursorFromRequest 解析 SSE 续传游标，优先级：Last-Event-ID > ?from_sequence_num= > ?after=。
// 三者都无（或非法负数）时返回 nil（直播尾）。显式 0 返回非 nil 指针指向 0（从最早可用窗口回放）。
func CursorFromRequest(r *http.Request) *uint64 {
	if r == nil {
		return nil
	}
	parse := func(s string) *uint64 {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil
		}
		v, err := strconv.ParseUint(s, 10, 63)
		if err != nil {
			return nil
		}
		return &v
	}
	if v := parse(r.Header.Get("Last-Event-ID")); v != nil {
		return v
	}
	if v := parse(r.URL.Query().Get("from_sequence_num")); v != nil {
		return v
	}
	if v := parse(r.URL.Query().Get("after")); v != nil {
		return v
	}
	return nil
}

// TruncateDenyMessage 将拒绝理由截断到最多 MaxDenyMessageLen 个字符（UTF-8 安全）。
func TruncateDenyMessage(msg string) string {
	if utf8.RuneCountInString(msg) <= MaxDenyMessageLen {
		return msg
	}
	r := []rune(msg)
	return string(r[:MaxDenyMessageLen])
}

// HTTPStatusForError 将 TurnEngine/Broker 返回的哨兵错误映射为统一 HTTP 状态码与 code。
// ok 为 true 时调用方使用对应状态码；业务 handler 正常分支不要用它。
func HTTPStatusForError(err error) (status int, code string, ok bool) {
	switch {
	case err == nil:
		return 200, "", true
	case errors.Is(err, ErrNotFound):
		return 404, "not_found", true
	case errors.Is(err, ErrForbidden):
		return 403, "forbidden", true
	case errors.Is(err, ErrInvalidInput):
		return 400, "invalid_input", true
	case errors.Is(err, ErrInvalidCancelReason):
		return 400, "invalid_cancel_reason", true
	case errors.Is(err, ErrTurnMismatch):
		return 409, "turn_mismatch", true
	case errors.Is(err, ErrNotPending), errors.Is(err, ErrConflict), errors.Is(err, ErrRunnerActive):
		return 409, "conflict", true
	case errors.Is(err, ErrHandoffInProgress):
		return 409, "handoff_in_progress", true
	case errors.Is(err, ErrWorkersActive):
		return 409, "workers_active", true
	case errors.Is(err, ErrTooManyConns):
		return 429, "too_many_sse_connections", true
	case errors.Is(err, ErrRateLimited):
		return 429, "rate_limited", true
	case errors.Is(err, ErrRCDisabled):
		return 503, "rc_disabled", true
	}
	return 500, "internal_error", true
}

// ClonePersistedState 深拷贝 state（经 JSON 往返保证切片/指针/map 完全独立）。
func ClonePersistedState(s *PersistedState) *PersistedState {
	if s == nil {
		return nil
	}
	b, err := json.Marshal(s)
	if err != nil {
		cp := *s
		return &cp
	}
	var out PersistedState
	if err := json.Unmarshal(b, &out); err != nil {
		cp := *s
		return &cp
	}
	if out.Pending == nil {
		out.Pending = []PendingItem{}
	}
	if out.PendingQuestions == nil {
		out.PendingQuestions = []PendingItem{}
	}
	if out.Outbox == nil {
		out.Outbox = []OutboxItem{}
	}
	if out.AllowRules == nil {
		out.AllowRules = []AllowRule{}
	}
	if out.TurnKeys == nil {
		out.TurnKeys = map[string]TurnKeyRecord{}
	}
	if out.Activity.Tasks == nil {
		out.Activity.Tasks = []TaskActivity{}
	}
	for i := range out.Activity.Tasks {
		wf := out.Activity.Tasks[i].Workflow
		if wf == nil {
			continue
		}
		if wf.Phases == nil {
			wf.Phases = []PhaseActivity{}
		}
		if wf.Agents == nil {
			wf.Agents = []AgentActivity{}
		}
	}
	return &out
}

// MatchAllowRuleValue 判定单条 allowRule 是否命中 (toolName, input)。
// Pattern 为空匹配整个工具；Pattern 非空时匹配 input.command（字符串）或紧凑 JSON 串。
func MatchAllowRuleValue(rule AllowRule, toolName string, input json.RawMessage) bool {
	if rule.ToolName != "" && rule.ToolName != toolName {
		return false
	}
	if rule.Pattern == "" {
		return true
	}
	var m map[string]any
	var cmd string
	if len(input) > 0 && json.Unmarshal(input, &m) == nil {
		if s, ok := m["command"].(string); ok {
			cmd = s
		}
	}
	targets := []string{cmd, string(input)}
	for _, t := range targets {
		if t == "" {
			continue
		}
		if rule.Prefix && strings.HasPrefix(t, rule.Pattern) {
			return true
		}
		if !rule.Prefix && t == rule.Pattern {
			return true
		}
	}
	return false
}

// FormatBridgeSliceRetry 返回内部桥长轮询分片超时的统一响应体。
func FormatBridgeSliceRetry() BridgeVerdict {
	return BridgeVerdict{Behavior: "retry", Retry: true}
}
