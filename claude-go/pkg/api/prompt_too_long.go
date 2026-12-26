// package api — prompt_too_long (PTL) 错误统一识别与归一化。
//
// 为什么单独成文件: PTL 必须被识别为确定性请求错误 (不可重试、不可回退 HTTP、
// 不可切备用模型), 并且对外 (anthropic-gateway) 必须以 HTTP 400 +
// invalid_request_error + 含 "prompt is too long" 的文案返回 —— Claude Code CLI
// 与 claude-go 引擎都靠这个类型/文案触发紧急压缩。上游实际会以多种形态返回:
// HTTP 400 JSON (context_length_exceeded / prompt is too long), Responses 事件流
// error, 或 WS error 帧; 各处若各自用字符串判断极易漏判并触发重试风暴。
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/anthropic/claude-go/pkg/textutil"
)

var promptTooLongMarkers = []string{
	"prompt is too long",
	"prompt_too_long",
	"prompt too long",
	"context_length_exceeded",
	"maximum context length",
	"context length exceeded",
}

// isPromptTooLongText 判断文本是否包含上下文超限/PTL 判据。
func isPromptTooLongText(s string) bool {
	low := strings.ToLower(s)
	for _, m := range promptTooLongMarkers {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

// NewPromptTooLongError 构造归一化后的 PromptTooLongError: 消息保证包含
// "prompt is too long" 或 "prompt_too_long" 字样, 供下游 CLI/引擎识别。
func NewPromptTooLongError(msg string) *PromptTooLongError {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		msg = "prompt is too long"
	}
	low := strings.ToLower(msg)
	if !strings.Contains(low, "prompt is too long") && !strings.Contains(low, "prompt_too_long") {
		msg = "prompt is too long: " + msg
	}
	return &PromptTooLongError{Message: msg}
}

// IsPromptTooLongError 判断错误是否属于上下文长度超限。
// 覆盖 *PromptTooLongError、*ResponsesStreamError 及包装后的错误链。
func IsPromptTooLongError(err error) bool {
	if err == nil {
		return false
	}
	var ptl *PromptTooLongError
	if errors.As(err, &ptl) {
		return true
	}
	var rse *ResponsesStreamError
	if errors.As(err, &rse) {
		if contextLengthExceeded(rse.Code, rse.Message) ||
			contextLengthExceeded(rse.Type, rse.Message) ||
			isPromptTooLongText(rse.Type+" "+rse.Code+" "+rse.Message) {
			return true
		}
	}
	return isPromptTooLongText(err.Error())
}

// PromptTooLongMessage 返回归一化后的 PTL 消息文本 (含 "prompt is too long")。
func PromptTooLongMessage(err error) string {
	if err == nil {
		return "prompt is too long"
	}
	var ptl *PromptTooLongError
	if errors.As(err, &ptl) {
		return NewPromptTooLongError(ptl.Message).Message
	}
	return NewPromptTooLongError(err.Error()).Message
}

// promptTooLongBodyEnvelope 兼容 Anthropic / OpenAI / Responses 的常见错误外壳。
type promptTooLongBodyEnvelope struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Error   struct {
		Type    string `json:"type"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// promptTooLongFromBody 从上游非 2xx 响应体识别 PTL 并返回带明确类型的错误。
// 不匹配时返回 nil。status < 400 直接不判定 (调用方本应在非 200 分支调用)。
func promptTooLongFromBody(status int, body []byte) *PromptTooLongError {
	if status < 400 {
		return nil
	}
	var env promptTooLongBodyEnvelope
	structured := json.Unmarshal(body, &env) == nil
	if structured {
		joined := strings.Join([]string{env.Type, env.Code, env.Message,
			env.Error.Type, env.Error.Code, env.Error.Message}, " ")
		if isPromptTooLongText(joined) || contextLengthExceeded(env.Error.Code+" "+env.Code, env.Error.Message+" "+env.Message) {
			msg := strings.TrimSpace(env.Error.Message)
			if msg == "" {
				msg = strings.TrimSpace(env.Message)
			}
			code := strings.TrimSpace(env.Error.Code)
			if code == "" {
				code = strings.TrimSpace(env.Code)
			}
			if msg == "" {
				msg = strings.TrimSpace(textutil.TruncateBytes(string(body), 512, "…"))
			} else if code != "" && !strings.Contains(strings.ToLower(msg), strings.ToLower(code)) {
				msg = fmt.Sprintf("%s (%s)", msg, code)
			}
			return NewPromptTooLongError(msg)
		}
	}
	if isPromptTooLongText(string(body)) {
		return NewPromptTooLongError(strings.TrimSpace(textutil.TruncateBytes(string(body), 512, "…")))
	}
	return nil
}
