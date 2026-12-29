package thinkingpolicy

import (
	"time"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/types"
)

// Observation 是一次 LLM 调用输出侧的静态思考观测结果（可直接写入 LLMCallRecord 或网关事件）。
type Observation struct {
	ThinkingChars      int
	TextChars          int
	ToolChars          int
	ToolCalls          int
	ThinkingTokens     int     // 上游 usage 报告的精确思考 token（0 = 上游未提供）
	ThinkingTokensEst  float64 // 按字符与输出 token 推算的思考 token 估计
	ThinkingRatio      float64 // 有效思考 token / output_tokens（无输出 token 时为 0）
	ThinkingDurationMs float64 // 首个 thinking 增量到最后一个 thinking 增量的墙钟跨度
	ToolFree           bool    // 本次未发出任何工具调用
	PureThinkingTrunc  bool    // max_tokens 截断且只有 thinking（正文与工具调用均为 0）
	EmptyOutput        bool    // thinking/text/tool 全空
}

// EffectiveThinkingTokens 返回可用于占比/告警的有效思考 token：
// 上游报告值 > 0 时优先用精确值，否则退回字符估算值。
func (o Observation) EffectiveThinkingTokens() float64 {
	if o.ThinkingTokens > 0 {
		return float64(o.ThinkingTokens)
	}
	return o.ThinkingTokensEst
}

// EstimateThinkingTokens 按非思考部分字符数反推思考 token 估计值。
// 当上游不返回 thinking/reasoning token 明细时（部分 Anthropic 透传网关），
// out_tok ≈ think_tok + text_chars/r_text + tool_chars/r_tool。
// thinkChars == 0 时直接返回 0（没有 thinking 块就没有思考 token）。
func EstimateThinkingTokens(outTokens int, thinkChars, textChars, toolChars int, rText, rTool float64) float64 {
	if thinkChars <= 0 {
		return 0
	}
	if rText <= 0 {
		rText = 3.0
	}
	if rTool <= 0 {
		rTool = 2.0
	}
	if outTokens <= 0 {
		// 无 output_tokens 锚点时按思考字符经验速率兜底
		return float64(thinkChars) / 2.5
	}
	est := float64(outTokens) - float64(textChars)/rText - float64(toolChars)/rTool
	if est < 0 {
		est = 0
	}
	// 思考字符本身也给出上限，避免 output_tokens 异常偏大时把全部输出算成思考
	maxByChars := float64(thinkChars) / 1.2
	if est > maxByChars && maxByChars > 0 {
		est = maxByChars
	}
	return est
}

// Tracker 在流式增量上做单次调用观测。非并发安全：调用方在读取流的那一个 goroutine 内串行调用。
type Tracker struct {
	thinkChars, textChars, toolChars, toolCalls int
	thinkTokRep                                 int
	firstThinkAt, lastThinkAt                   time.Time
	seenToolIndex                               map[int]struct{}
}

// NewTracker 创建流式观测器。
func NewTracker() *Tracker {
	return &Tracker{seenToolIndex: map[int]struct{}{}}
}

// ObserveDelta 消费一条 Anthropic 协议形态的 StreamDelta（翻译器产出的 delta 同样适用）。
func (t *Tracker) ObserveDelta(d types.StreamDelta, now time.Time) {
	if t == nil {
		return
	}
	if now.IsZero() {
		now = time.Now()
	}
	switch d.Type {
	case "message_start":
		if d.Message != nil && d.Message.Usage != nil && d.Message.Usage.ThinkingTokens > t.thinkTokRep {
			t.thinkTokRep = d.Message.Usage.ThinkingTokens
		}
	case "content_block_start":
		cb := d.ContentBlock
		if cb == nil {
			return
		}
		switch cb.Type {
		case types.ContentBlockThinking:
			if n := runeLen(cb.Thinking); n > 0 {
				t.thinkChars += n
				t.markThink(now)
			}
		case types.ContentBlockText:
			if cb.Text != "" {
				t.textChars += runeLen(cb.Text)
			}
		case types.ContentBlockToolUse:
			if _, ok := t.seenToolIndex[d.Index]; !ok {
				t.seenToolIndex[d.Index] = struct{}{}
				t.toolCalls++
			}
			t.toolChars += runeLen(cb.Name) + runeLen(string(cb.Input))
		}
	case "content_block_delta":
		dl := d.Delta
		if dl == nil {
			return
		}
		if dl.Thinking != "" {
			t.thinkChars += runeLen(dl.Thinking)
			t.markThink(now)
		}
		if dl.Text != "" {
			t.textChars += runeLen(dl.Text)
		}
		if dl.PartialJSON != "" {
			t.toolChars += runeLen(dl.PartialJSON)
		}
	case "message_delta":
		if d.Usage != nil && d.Usage.ThinkingTokens > 0 {
			t.thinkTokRep = d.Usage.ThinkingTokens
		}
	}
}

func (t *Tracker) markThink(now time.Time) {
	if t.firstThinkAt.IsZero() {
		t.firstThinkAt = now
	}
	t.lastThinkAt = now
}

// Finalize 汇总成 Observation。stopReason 与 outputTokens 用最终终态值传入。
func (t *Tracker) Finalize(outputTokens int, stopReason string) Observation {
	if t == nil {
		return Observation{ToolFree: true, EmptyOutput: true}
	}
	obs := BuildObservation(t.thinkChars, t.textChars, t.toolChars, t.toolCalls, t.thinkTokRep, outputTokens, stopReason)
	if !t.firstThinkAt.IsZero() && t.lastThinkAt.After(t.firstThinkAt) {
		obs.ThinkingDurationMs = float64(t.lastThinkAt.Sub(t.firstThinkAt).Milliseconds())
	}
	return obs
}

// FromResponse 对非流式响应计算输出侧观测。
func FromResponse(resp *types.APIResponse) Observation {
	if resp == nil {
		return Observation{ToolFree: true, EmptyOutput: true}
	}
	thinkChars, textChars, toolChars, toolCalls := 0, 0, 0, 0
	for _, b := range resp.Content {
		switch b.Type {
		case types.ContentBlockThinking:
			thinkChars += runeLen(b.Thinking)
		case types.ContentBlockText:
			textChars += runeLen(b.Text)
		case types.ContentBlockToolUse:
			toolCalls++
			toolChars += runeLen(b.Name) + runeLen(string(b.Input))
		}
	}
	outTok, repTok := 0, 0
	if resp.Usage != nil {
		outTok = resp.Usage.OutputTokens
		repTok = resp.Usage.ThinkingTokens
	}
	return BuildObservation(thinkChars, textChars, toolChars, toolCalls, repTok, outTok, resp.StopReason)
}

// BuildObservation 由四元字符/次数 + usage 汇总构造 Observation。
func BuildObservation(thinkChars, textChars, toolChars, toolCalls, reportedThinkTok, outTokens int, stopReason string) Observation {
	obs := Observation{
		ThinkingChars: thinkChars,
		TextChars:     textChars,
		ToolChars:     toolChars,
		ToolCalls:     toolCalls,
		ThinkingTokens: reportedThinkTok,
		ToolFree:      toolCalls == 0,
	}
	obs.ThinkingTokensEst = EstimateThinkingTokens(outTokens, thinkChars, textChars, toolChars, 0, 0)
	effThink := obs.EffectiveThinkingTokens()
	if outTokens > 0 && effThink > 0 {
		obs.ThinkingRatio = effThink / float64(outTokens)
		if obs.ThinkingRatio > 1 {
			obs.ThinkingRatio = 1
		}
	}
	obs.PureThinkingTrunc = stopReason == "max_tokens" && thinkChars > 0 && textChars == 0 && toolCalls == 0
	obs.EmptyOutput = thinkChars == 0 && textChars == 0 && toolCalls == 0
	return obs
}

func runeLen(s string) int {
	if s == "" {
		return 0
	}
	return utf8.RuneCountInString(s)
}
