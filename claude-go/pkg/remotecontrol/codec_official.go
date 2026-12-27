package remotecontrol

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// codec_official.go — Codec B：官方 RC 信封（{event_type, sequence_num, payload}）编解码。
//
// 官方已知公共面（claude-code 2.1.207 二进制还原，见设计附录）：
//   - SSE data: {"event_type": ..., "sequence_num": N, "payload": {"type": ..., ...}}
//   - payload.type 已知为 "client_event" 与 "control_response"（后者带 request_id）。
//   - bridge-session 首帧形如 {type:"bridge-session", sessionId, bridgeSessionId, ...}，无 id: 行。
//
// 往返一致性约定（本包 Encode → Decode / RemoteRCClient 闭环）：
//   - client_event 类：payload 拷贝原 canonical 字段并设 type="client_event"、subtype=原 type、
//     canonicalType=原 type，同时把原始 canonical msg 的深拷贝放进 payload.event。
//   - control_response 类（permission_resolved / turn_interrupt_ack）：payload 设
//     type="control_response"、subtype=原 type、canonicalType=原 type、request_id=id(或 turnId)，
//     同时保留 payload.event=原始 canonical msg 深拷贝。
//   - Decode 时若 payload.event 为 map 则优先完整还原它（含原 canonical type）；若对端是外部官方
//     control_response（无 event 包装），则原样返回 payload 拷贝（保留 type:"control_response" 与 request_id）。
//   - 未知 payload.type：known=false、err=nil，msg 原样透传 payload 全部字段，绝不丢字段、绝不报错。

func init() {
	RegisterOfficialStreamHandler(ServeOfficialStream)
}

// officialClientEventTypes 已知 canonical client_event 类型集合（不含 control_response 两类）。
var officialClientEventTypes = map[string]bool{
	MsgTurnStart:          true,
	MsgTextDelta:          true,
	MsgThinkingDelta:      true,
	MsgToolStart:          true,
	MsgToolDelta:          true,
	MsgToolDone:           true,
	MsgAssistantMessage:   true,
	MsgTurnDone:           true,
	MsgPermissionRequest:  true,
	MsgQuestionRequest:    true,
	MsgQuestionResolved:   true,
	MsgInjectAccepted:     true,
	MsgSteerConsumed:      true,
	MsgInterrupted:        true,
	MsgResumed:            true,
	MsgInterruptDismissed: true,
	MsgConfigApplied:      true,
	MsgActivity:           true,
	MsgTaskStarted:        true,
	MsgTaskProgress:       true,
	MsgTaskNotification:   true,
	MsgError:              true,
	MsgTurnQueued:         true,
}

// officialControlResponseTypes 编码为官方 control_response 的 canonical 类型。
var officialControlResponseTypes = map[string]bool{
	MsgPermissionResolved: true,
	MsgTurnInterruptAck:   true,
}

func officialIsControlResponseCanonicalType(typ string) bool {
	return officialControlResponseTypes[typ]
}

// officialIsKnownCanonicalType 报告 canonical msg.type 是否属于已知集合（含合成帧名，便于服务端计数排除）。
func officialIsKnownCanonicalType(typ string) bool {
	if officialClientEventTypes[typ] || officialControlResponseTypes[typ] {
		return true
	}
	return typ == SyntheticRCGap || typ == SyntheticReset || typ == "control_response" || typ == "client_event"
}

// officialShallowCopyMap 浅拷贝 map（nil 返回非 nil 空 map）。
func officialShallowCopyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// officialDeepCopyMap 递归深拷贝 map[string]any / []any，避免输入与输出共享可变子结构。
func officialDeepCopyMap(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = officialDeepCopyValue(v)
	}
	return out
}

func officialDeepCopyValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return officialDeepCopyMap(t)
	case []any:
		cp := make([]any, len(t))
		for i, e := range t {
			cp[i] = officialDeepCopyValue(e)
		}
		return cp
	default:
		return v
	}
}

// EncodeOfficialEnvelope 将 canonical msg 编码为官方 SSE data 信封（绝不修改入参 msg）。
func EncodeOfficialEnvelope(seq uint64, msg map[string]any) map[string]any {
	msgCopy := officialShallowCopyMap(msg)
	typ, _ := msgCopy["type"].(string)

	if officialIsControlResponseCanonicalType(typ) {
		payload := officialDeepCopyMap(msgCopy)
		payload["type"] = "control_response"
		payload["subtype"] = typ
		payload["canonicalType"] = typ
		reqID := ""
		if s, ok := msgCopy["id"].(string); ok && s != "" {
			reqID = s
		} else if s, ok := msgCopy["turnId"].(string); ok && s != "" {
			reqID = s
		} else if v, exists := msgCopy["id"]; exists && v != nil {
			payload["request_id"] = v
		}
		if reqID != "" {
			payload["request_id"] = reqID
		}
		payload["event"] = officialDeepCopyMap(msgCopy)
		return map[string]any{
			"event_type":   "control_response",
			"sequence_num": seq,
			"payload":      payload,
		}
	}

	payload := officialDeepCopyMap(msgCopy)
	payload["type"] = "client_event"
	payload["subtype"] = typ
	if typ != "" {
		payload["canonicalType"] = typ
	}
	payload["event"] = officialDeepCopyMap(msgCopy)
	return map[string]any{
		"event_type":   "client_event",
		"sequence_num": seq,
		"payload":      payload,
	}
}

// DecodeOfficialEnvelope 解析官方信封：
//   - sequence_num 缺失或非法（负数/非整数/类型不支持）→ 返回 error；
//   - payload 非 map → 返回 error；
//   - payload.type 为 client_event / control_response → known=true；
//   - 其它 payload.type → known=false、err=nil，msg 完整拷贝 payload 所有字段。
func DecodeOfficialEnvelope(raw map[string]any) (seq uint64, msg map[string]any, known bool, err error) {
	if raw == nil {
		return 0, nil, false, fmt.Errorf("remotecontrol: official envelope is nil")
	}
	rawSeq, exists := raw["sequence_num"]
	if !exists || rawSeq == nil {
		return 0, nil, false, fmt.Errorf("remotecontrol: official envelope missing sequence_num")
	}
	seq, ok := officialUint64FromAny(rawSeq)
	if !ok {
		return 0, nil, false, fmt.Errorf("remotecontrol: invalid official sequence_num")
	}
	payload, ok := raw["payload"].(map[string]any)
	if !ok || payload == nil {
		return 0, nil, false, fmt.Errorf("remotecontrol: official envelope payload must be an object")
	}
	msg, known = officialDecodePayload(payload)
	return seq, msg, known, nil
}

// officialDecodePayload 解码官方 payload（供 DecodeOfficialEnvelope 与 RemoteRCClient 共用）。
func officialDecodePayload(payload map[string]any) (msg map[string]any, known bool) {
	pType, _ := payload["type"].(string)
	subtype, _ := payload["subtype"].(string)

	switch pType {
	case "client_event":
		if ev, ok := payload["event"].(map[string]any); ok && ev != nil {
			msg = officialDeepCopyMap(ev)
			if t, _ := msg["type"].(string); t == "" && subtype != "" {
				msg["type"] = subtype
			}
			return msg, true
		}
		msg = officialShallowCopyMap(payload)
		delete(msg, "type")
		delete(msg, "subtype")
		delete(msg, "canonicalType")
		delete(msg, "event")
		if subtype != "" {
			msg["type"] = subtype
		} else if ct, ok := payload["canonicalType"].(string); ok && ct != "" {
			msg["type"] = ct
		}
		return msg, true

	case "control_response":
		if ev, ok := payload["event"].(map[string]any); ok && ev != nil {
			msg = officialDeepCopyMap(ev)
			if t, _ := msg["type"].(string); t == "" && subtype != "" {
				msg["type"] = subtype
			}
			return msg, true
		}
		// 外部官方 control_response（无本包 event 包装）：原样保留 type:"control_response" 与 request_id 等字段。
		return officialDeepCopyMap(payload), true

	default:
		// 未知 payload.type：原样透传不丢字段。
		return officialDeepCopyMap(payload), false
	}
}

// officialUint64FromAny 支持 float64/int/int64/uint64/uint/json.Number/十进制数字字符串的非负整数转换。
func officialUint64FromAny(v any) (uint64, bool) {
	switch n := v.(type) {
	case uint64:
		return n, true
	case uint:
		return uint64(n), true
	case uint32:
		return uint64(n), true
	case int:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case int64:
		if n < 0 {
			return 0, false
		}
		return uint64(n), true
	case float64:
		if n < 0 || n > math.MaxUint64 || math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		return uint64(n), true
	case float32:
		f := float64(n)
		if f < 0 || math.Trunc(f) != f {
			return 0, false
		}
		return uint64(f), true
	case json.Number:
		return officialParseUintString(string(n))
	case string:
		return officialParseUintString(n)
	default:
		return 0, false
	}
}

func officialParseUintString(s string) (uint64, bool) {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}
