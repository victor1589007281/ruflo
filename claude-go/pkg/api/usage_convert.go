package api

import "github.com/anthropic/claude-go/pkg/types"

// anthropicUsageFromOpenAI 把 OpenAI 风格的 token 计数换算成 Anthropic 口径。
//
// OpenAI 的 input_tokens / prompt_tokens 是**含缓存命中**的输入总量，而 Anthropic
// 的 input_tokens 只算未命中缓存的输入 (客户端会把它和 cache_read_input_tokens
// 相加得到上下文大小)。直接透传会让客户端把缓存 token 记两遍：上下文估算翻倍，
// 自动压缩阈值被提前触发 (频繁压缩)，且真实超限时错误统计失真。
func anthropicUsageFromOpenAI(inputTokens, outputTokens, cachedTokens int, reasoningTokens ...int) *types.Usage {
	if inputTokens < 0 {
		inputTokens = 0
	}
	if cachedTokens < 0 {
		cachedTokens = 0
	}
	if cachedTokens > inputTokens {
		cachedTokens = inputTokens
	}
	uncached := inputTokens - cachedTokens
	u := &types.Usage{
		InputTokens:          uncached,
		OutputTokens:         outputTokens,
		CacheReadInputTokens: cachedTokens,
	}
	if len(reasoningTokens) > 0 && reasoningTokens[0] > 0 {
		u.ThinkingTokens = reasoningTokens[0]
	}
	return u
}
