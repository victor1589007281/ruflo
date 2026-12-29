package api

import (
	"github.com/anthropic/claude-go/pkg/thinkingpolicy"
	"github.com/anthropic/claude-go/pkg/types"
)

// firstThinkingPolicy 取 variadic 参数里的第一个非 nil 策略（用于保持既有函数签名兼容）。
func firstThinkingPolicy(policies []*thinkingpolicy.Config) *thinkingpolicy.Config {
	for _, p := range policies {
		if p != nil {
			return p
		}
	}
	return nil
}

// applyResponsesPolicyReasoning 在默认翻译完成后用模型原子能力覆盖 Responses reasoning。
// 当模型未配置 thinkingPolicy 时完全不改写，保证与历史行为逐字节一致。
func applyResponsesPolicyReasoning(rreq *responsesRequest, req types.APIRequest, policies []*thinkingpolicy.Config) {
	p := firstThinkingPolicy(policies)
	if p == nil || rreq == nil {
		return
	}
	// 先在请求副本上幂等套用 default/budget/ceiling（调用方已套用时为 no-op），
	// 保证直接调用 anthropicToResponses 的链路同样吃到原子能力。
	reqCopy := req
	thinkingpolicy.ApplyToRequest(&reqCopy, p)
	spec, _, _ := thinkingpolicy.BuildResponsesReasoning(reqCopy, p)
	if spec == nil {
		rreq.Reasoning = nil
		return
	}
	rreq.Reasoning = &responsesReasoning{Effort: spec.Effort, Summary: spec.Summary}
}

// applyThinkingPolicy 在 opts 应用之后、协议翻译之前调用：按模型原子能力补默认 thinking/effort、
// 预算映射与档位天花板（幂等），并把请求前后思考意图摘要写入 LLMCallRecord 供指标与网关观测使用。
func (c *Client) applyThinkingPolicy(req *types.APIRequest, rec *LLMCallRecord) {
	if req == nil {
		return
	}
	in := thinkingpolicy.ParseRequested(req.Thinking, req.OutputConfig)
	if rec != nil {
		rec.RequestedEffort = in.Effort
	}
	if c == nil || c.ThinkingPolicy == nil {
		if rec != nil {
			rec.EffectiveEffort = in.Effort
			rec.EffectiveThinkingType = in.ThinkingType
			if rec.AppliedThinkingPolicies == nil {
				rec.AppliedThinkingPolicies = []string{}
			}
		}
		return
	}
	eff := thinkingpolicy.ApplyToRequest(req, c.ThinkingPolicy)
	if rec != nil {
		rec.EffectiveEffort = eff.Effort
		rec.EffectiveThinkingType = eff.ThinkingType
		rec.AppliedThinkingPolicies = append([]string{}, eff.Applied...)
	}
	// disabledMode=effort_none 在 Responses 线上把 disabled 映射为 reasoning.effort="none"，
	// 记录有效 effort="none" 供指标与网关观测展示真实出站档位。
	if thinkingpolicy.ForceHTTPForEffortNone(*req, c.ThinkingPolicy) {
		if rec != nil {
			rec.EffectiveEffort = "none"
		}
	}
}

// mergeThinkingPolicyFields 把请求级策略摘要合入即将发出的记录（不覆盖已显式写入的值）。
func mergeThinkingPolicyFields(rec *LLMCallRecord, meta LLMCallRecord) {
	if rec == nil {
		return
	}
	if rec.RequestedEffort == "" {
		rec.RequestedEffort = meta.RequestedEffort
	}
	if rec.EffectiveEffort == "" {
		rec.EffectiveEffort = meta.EffectiveEffort
	}
	if rec.EffectiveThinkingType == "" {
		rec.EffectiveThinkingType = meta.EffectiveThinkingType
	}
	if rec.AppliedThinkingPolicies == nil && meta.AppliedThinkingPolicies != nil {
		rec.AppliedThinkingPolicies = append([]string{}, meta.AppliedThinkingPolicies...)
	}
	if rec.Transport == "" && meta.Transport != "" {
		rec.Transport = meta.Transport
	}
}

// fillThinkingObservation 把输出侧观测写入 LLMCallRecord。
// ThinkingTokens 只放上游精确报告值（0=未报告）；ThinkingTokensEst 放字符/usage 估算值。
func fillThinkingObservation(rec *LLMCallRecord, obs thinkingpolicy.Observation) {
	if rec == nil {
		return
	}
	rec.ThinkingChars = obs.ThinkingChars
	rec.TextChars = obs.TextChars
	rec.ToolChars = obs.ToolChars
	rec.ToolCalls = obs.ToolCalls
	rec.ThinkingTokens = obs.ThinkingTokens
	rec.ThinkingTokensEst = obs.ThinkingTokensEst
	rec.ThinkingRatio = obs.ThinkingRatio
	rec.ThinkingDurationMs = obs.ThinkingDurationMs
	rec.PureThinkingTruncation = obs.PureThinkingTrunc
}
