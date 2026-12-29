// Package thinkingpolicy 定义「按模型组合开启」的思考控制原子能力与
// 思考观测口径（字符数 / 时长 / 思考 token 估算 / 纯思考截断 / 默认阈值）。
//
// 本包只依赖 types 与标准库，不 import pkg/api 或 pkg/agent/modelconfig，
// 因此 modelconfig（配置解析与热加载）、api（四种出站协议客户端）、
// cmd/anthropic-gateway（网关透传与遥测）可以共用同一份实现，保证
// 「页面看到的原子能力配置」与「出站请求真实应用的规则」永远一致。
//
// 组合原则：
//   - 所有字段零值 = 该原子能力未开启；写哪几项键就只启用哪几项，互不隐式捆绑。
//   - 绝不改变模型路由（不触发 autoFallbackEnabled，不跨模型切换）。
//   - 解析走标准 encoding/json 非严格模式，旧二进制忽略 thinkingPolicy 字段。
package thinkingpolicy

import (
	"encoding/json"
	"strings"

	"github.com/anthropic/claude-go/pkg/types"
)

// DisabledMode 取值常量。
const (
	// DisabledAuto 保持协议默认（非 DeepSeek 的 Responses 映射 none，DeepSeek 省略）。
	DisabledAuto = ""
	// DisabledEffortNone 显式下发 effort="none"（绕过 DeepSeek none→省略 的收敛）。
	DisabledEffortNone = "effort_none"
	// DisabledOmit 遇到 thinking.disabled 时省略 reasoning（用上游默认，等价于不改行为）。
	DisabledOmit = "omit"
	// DisabledBridgeAnthropic 网关专属：带 thinking.disabled 的请求改走 provider 原生 Anthropic /messages。
	// api.Client 直连遇到此值且未被网关桥接时回退到 effort_none。
	DisabledBridgeAnthropic = "bridge_anthropic"
)

// OpenAIThinking 取值常量（protocol=openai /chat/completions 翻译透传）。
const (
	OpenAIThinkingOff             = ""                // 不透传（历史行为）
	OpenAIThinkingReasoningEffort = "reasoning_effort" // 写 OpenAI reasoning_effort 字段
	OpenAIThinkingObject         = "thinking"         // 写 thinking:{type,budget_tokens} 对象
	OpenAIThinkingBoth           = "both"             // 同时写 thinking 与 reasoning_effort
)

// Thresholds 是判定「雷霆大思考」的可调阈值（静态分析与页面诊断共用）。
// 阈值只影响分析/告警口径，绝不修改线上请求行为。
type Thresholds struct {
	// ThinkCharsWarn 单次 thinking 字符数软阈值（默认 8000）。
	ThinkCharsWarn int `json:"thinkCharsWarn,omitempty"`
	// ThinkCharsHigh 单次 thinking 字符数高阈值（默认 20000）。
	ThinkCharsHigh int `json:"thinkCharsHigh,omitempty"`
	// ThinkTokensWarn 单次估算思考 token 阈值（默认 4000）。
	ThinkTokensWarn int `json:"thinkTokensWarn,omitempty"`
	// ThinkRatioWarn 思考 token 占输出 token 比例告警线（默认 0.75）。
	ThinkRatioWarn float64 `json:"thinkRatioWarn,omitempty"`
	// MinOutputTokensForRatio 低于此输出 token 数的调用不参与思考占比告警（默认 800）。
	MinOutputTokensForRatio int `json:"minOutputTokensForRatio,omitempty"`
	// DurationSecWarn 单次调用端到端耗时告警秒数（默认 60）。
	DurationSecWarn float64 `json:"durationSecWarn,omitempty"`
	// ChainCallsWarn 单条用户消息链内 API 调用次数告警线（默认 20）。
	ChainCallsWarn int `json:"chainCallsWarn,omitempty"`
	// ChainRepeatToolRateWarn 链内重复工具调用占比告警线（默认 0.05）。
	ChainRepeatToolRateWarn float64 `json:"chainRepeatToolRateWarn,omitempty"`
}

// DefaultThresholds 返回未配置模型时的默认判定阈值。
func DefaultThresholds() Thresholds {
	return Thresholds{
		ThinkCharsWarn:          8000,
		ThinkCharsHigh:          20000,
		ThinkTokensWarn:         4000,
		ThinkRatioWarn:          0.75,
		MinOutputTokensForRatio: 800,
		DurationSecWarn:         60,
		ChainCallsWarn:          20,
		ChainRepeatToolRateWarn: 0.05,
	}
}

// ResolvedThresholds 把模型自定义阈值叠加到默认阈值上（0/负数表示用默认）。
func (c *Config) ResolvedThresholds() Thresholds {
	out := DefaultThresholds()
	if c == nil || c.Thresholds == nil {
		return out
	}
	t := c.Thresholds
	if t.ThinkCharsWarn > 0 {
		out.ThinkCharsWarn = t.ThinkCharsWarn
	}
	if t.ThinkCharsHigh > 0 {
		out.ThinkCharsHigh = t.ThinkCharsHigh
	}
	if t.ThinkTokensWarn > 0 {
		out.ThinkTokensWarn = t.ThinkTokensWarn
	}
	if t.ThinkRatioWarn > 0 {
		out.ThinkRatioWarn = t.ThinkRatioWarn
	}
	if t.MinOutputTokensForRatio > 0 {
		out.MinOutputTokensForRatio = t.MinOutputTokensForRatio
	}
	if t.DurationSecWarn > 0 {
		out.DurationSecWarn = t.DurationSecWarn
	}
	if t.ChainCallsWarn > 0 {
		out.ChainCallsWarn = t.ChainCallsWarn
	}
	if t.ChainRepeatToolRateWarn > 0 {
		out.ChainRepeatToolRateWarn = t.ChainRepeatToolRateWarn
	}
	return out
}

// Config 单模型思考原子能力配置。字段全部可选，按存在与否独立组合。
type Config struct {
	// NormalizeEffort 开启后按模型目录/EffortMap 收敛推理档位（如 DeepSeek low/high/max，
	// xhigh→max；显式配了 EffortMap 时以 EffortMap 为准）。
	NormalizeEffort bool `json:"normalizeEffort,omitempty"`
	// EffortMap 自定义 effort 映射（键不区分大小写，值可为 "low"/"high"/"max"/"none"/""）。
	// 例如把上游不稳定的 "max" 显式映射为 "high"：{"max":"high","xhigh":"high"}。
	EffortMap map[string]string `json:"effortMap,omitempty"`
	// EffortCeiling 推理档位天花板（"low"/"medium"/"high"/"xhigh"/"max"），高于它的请求被压到该档。
	EffortCeiling string `json:"effortCeiling,omitempty"`

	// DisabledMode 见上方常量："" | "effort_none" | "omit" | "bridge_anthropic"。
	DisabledMode string `json:"disabledMode,omitempty"`

	// DefaultThinking 调用方未传 thinking 字段时注入的默认 thinking 对象，
	// 例如 {"type":"disabled"} 或 {"type":"enabled","budget_tokens":4096}。
	DefaultThinking map[string]interface{} `json:"defaultThinking,omitempty"`
	// DefaultEffort 调用方未传 output_config.effort 时注入的默认 effort（如 "low"/"high"）。
	DefaultEffort string `json:"defaultEffort,omitempty"`

	// BudgetEffort 开启「budget_tokens → effort」清晰映射（默认 ≤budgetLowMax→low，
	// ≤budgetHighMax→high，其余→max），消除 4096→medium→high 的间接错位。
	BudgetEffort  bool `json:"budgetEffort,omitempty"`
	BudgetLowMax  int  `json:"budgetLowMax,omitempty"`  // 默认 4096
	BudgetHighMax int  `json:"budgetHighMax,omitempty"` // 默认 24576

	// OpenAIThinking protocol=openai 时 thinking/effort 透传形态：
	// ""(不透传) | "reasoning_effort" | "thinking" | "both"。
	OpenAIThinking string `json:"openaiThinking,omitempty"`

	// Thresholds 该模型的雷霆大思考静态分析阈值（仅分析用，可整段继承/按字段覆盖）。
	Thresholds *Thresholds `json:"thresholds,omitempty"`
}

// IsZero 判断配置是否未开启任何出站修改原子能力（阈值配置不算出站修改）。
func (c *Config) IsZero() bool {
	if c == nil {
		return true
	}
	return !c.NormalizeEffort && len(c.EffortMap) == 0 && c.EffortCeiling == "" &&
		c.DisabledMode == "" && len(c.DefaultThinking) == 0 && c.DefaultEffort == "" &&
		!c.BudgetEffort && (c.OpenAIThinking == "" || c.OpenAIThinking == OpenAIThinkingOff)
}

// EnabledCapabilities 返回当前开启的原子能力名称列表（稳定顺序，供配置接口与页面展示）。
func (c *Config) EnabledCapabilities() []string {
	out := []string{}
	if c == nil {
		return out
	}
	if c.NormalizeEffort {
		out = append(out, "normalize_effort")
	}
	if len(c.EffortMap) > 0 {
		out = append(out, "effort_map")
	}
	if strings.TrimSpace(c.EffortCeiling) != "" {
		out = append(out, "effort_ceiling")
	}
	if strings.TrimSpace(c.DisabledMode) != "" {
		out = append(out, "disabled_mode:"+c.DisabledMode)
	}
	if len(c.DefaultThinking) > 0 {
		out = append(out, "default_thinking")
	}
	if strings.TrimSpace(c.DefaultEffort) != "" {
		out = append(out, "default_effort")
	}
	if c.BudgetEffort {
		out = append(out, "budget_effort")
	}
	if mode := strings.TrimSpace(c.OpenAIThinking); mode != "" && mode != OpenAIThinkingOff {
		out = append(out, "openai_thinking:"+mode)
	}
	if c.Thresholds != nil {
		out = append(out, "thresholds")
	}
	return out
}

// Clone 深拷贝一份配置（阈值与 map 独立，防止热加载/别名合并共享底层指针）。
func (c *Config) Clone() *Config {
	if c == nil {
		return nil
	}
	out := *c
	if c.EffortMap != nil {
		out.EffortMap = make(map[string]string, len(c.EffortMap))
		for k, v := range c.EffortMap {
			out.EffortMap[k] = v
		}
	}
	if c.DefaultThinking != nil {
		b, _ := json.Marshal(c.DefaultThinking)
		var m map[string]interface{}
		_ = json.Unmarshal(b, &m)
		out.DefaultThinking = m
	}
	if c.Thresholds != nil {
		t := *c.Thresholds
		out.Thresholds = &t
	}
	return &out
}

// Merge 把 override 的非零字段叠加到 base（用于 aliasOf 别名继承：子条目只覆盖指定原子能力）。
func Merge(base, override *Config) *Config {
	if base == nil {
		if override == nil {
			return nil
		}
		return override.Clone()
	}
	out := base.Clone()
	if override == nil {
		return out
	}
	if override.NormalizeEffort {
		out.NormalizeEffort = true
	}
	if len(override.EffortMap) > 0 {
		if out.EffortMap == nil {
			out.EffortMap = map[string]string{}
		}
		for k, v := range override.EffortMap {
			out.EffortMap[strings.ToLower(strings.TrimSpace(k))] = strings.ToLower(strings.TrimSpace(v))
		}
	}
	if override.EffortCeiling != "" {
		out.EffortCeiling = override.EffortCeiling
	}
	if override.DisabledMode != "" {
		out.DisabledMode = override.DisabledMode
	}
	if len(override.DefaultThinking) > 0 {
		b, _ := json.Marshal(override.DefaultThinking)
		var m map[string]interface{}
		_ = json.Unmarshal(b, &m)
		out.DefaultThinking = m
	}
	if override.DefaultEffort != "" {
		out.DefaultEffort = override.DefaultEffort
	}
	if override.BudgetEffort {
		out.BudgetEffort = true
	}
	if override.BudgetLowMax != 0 {
		out.BudgetLowMax = override.BudgetLowMax
	}
	if override.BudgetHighMax != 0 {
		out.BudgetHighMax = override.BudgetHighMax
	}
	if override.OpenAIThinking != "" {
		out.OpenAIThinking = override.OpenAIThinking
	}
	if override.Thresholds != nil {
		t := DefaultThresholds()
		if out.Thresholds != nil {
			merged := Merge(&Config{Thresholds: out.Thresholds}, nil).ResolvedThresholds()
			t = merged
		}
		tCopy := t
		// 仅覆盖显式非零字段
		src := *override.Thresholds
		out.Thresholds = &Thresholds{
			ThinkCharsWarn:          pickInt(src.ThinkCharsWarn, tCopy.ThinkCharsWarn),
			ThinkCharsHigh:          pickInt(src.ThinkCharsHigh, tCopy.ThinkCharsHigh),
			ThinkTokensWarn:         pickInt(src.ThinkTokensWarn, tCopy.ThinkTokensWarn),
			ThinkRatioWarn:          pickFloat(src.ThinkRatioWarn, tCopy.ThinkRatioWarn),
			MinOutputTokensForRatio: pickInt(src.MinOutputTokensForRatio, tCopy.MinOutputTokensForRatio),
			DurationSecWarn:         pickFloat(src.DurationSecWarn, tCopy.DurationSecWarn),
			ChainCallsWarn:          pickInt(src.ChainCallsWarn, tCopy.ChainCallsWarn),
			ChainRepeatToolRateWarn: pickFloat(src.ChainRepeatToolRateWarn, tCopy.ChainRepeatToolRateWarn),
		}
	}
	return out
}

func pickInt(v, def int) int {
	if v != 0 {
		return v
	}
	return def
}

func pickFloat(v, def float64) float64 {
	if v != 0 {
		return v
	}
	return def
}

// RequestedThinking 请求方原始（入站 Anthropic 侧）的思考意图摘要。
type RequestedThinking struct {
	ThinkingType string `json:"thinking_type"` // "", "enabled", "disabled"
	BudgetTokens int    `json:"budget_tokens,omitempty"`
	Effort       string `json:"effort,omitempty"` // 原始 output_config.effort（未做策略修改）
}

// EffectiveThinking 应用策略后的有效思考意图（供翻译层与遥测记录）。
type EffectiveThinking struct {
	ThinkingType string   `json:"thinking_type"` // "", "enabled", "disabled"
	BudgetTokens int      `json:"budget_tokens,omitempty"`
	Effort       string   `json:"effort,omitempty"` // 策略后、线上翻译前的 effort
	Applied      []string `json:"applied,omitempty"`
}

// ParseRequested 解析 Anthropic APIRequest 的 thinking 与 output_config。
func ParseRequested(thinking, outputConfig json.RawMessage) RequestedThinking {
	out := RequestedThinking{}
	if len(thinking) > 0 {
		var t struct {
			Type         string `json:"type"`
			BudgetTokens int    `json:"budget_tokens"`
		}
		if json.Unmarshal(thinking, &t) == nil {
			out.ThinkingType = strings.ToLower(strings.TrimSpace(t.Type))
			out.BudgetTokens = t.BudgetTokens
		}
	}
	if len(outputConfig) > 0 {
		var oc struct {
			Effort string `json:"effort"`
		}
		if json.Unmarshal(outputConfig, &oc) == nil {
			out.Effort = strings.ToLower(strings.TrimSpace(oc.Effort))
		}
	}
	return out
}

var effortRank = map[string]int{
	"none": 0, "minimal": 1, "low": 2, "medium": 3, "high": 4, "xhigh": 5, "max": 6,
}

// BudgetToEffort 把 budget_tokens 映射为档位。
func BudgetToEffort(budget int, lowMax, highMax int) string {
	if lowMax <= 0 {
		lowMax = 4096
	}
	if highMax <= 0 {
		highMax = 24576
	}
	switch {
	case budget <= 0:
		return ""
	case budget <= lowMax:
		return "low"
	case budget <= highMax:
		return "high"
	default:
		return "max"
	}
}

// ApplyToRequest 在 opts 应用之后、协议翻译之前调用：按原子能力补默认 thinking / 默认 effort、
// 执行预算→effort 映射与档位天花板。幂等：同一请求重复调用不会重复叠加（因为默认注入只在缺失时发生，
// 天花板取 min 幂等）。
func ApplyToRequest(req *types.APIRequest, cfg *Config) EffectiveThinking {
	res := EffectiveThinking{Applied: []string{}}
	if req == nil {
		return res
	}
	orig := ParseRequested(req.Thinking, req.OutputConfig)

	if cfg != nil {
		if len(orig.ThinkingType) == 0 || orig.ThinkingType == "" {
			if len(cfg.DefaultThinking) > 0 {
				if b, err := json.Marshal(cfg.DefaultThinking); err == nil {
					req.Thinking = b
					res.Applied = append(res.Applied, "default_thinking")
				}
			}
		}
		if orig.Effort == "" && strings.TrimSpace(cfg.DefaultEffort) != "" {
			setRequestEffort(req, cfg.DefaultEffort)
			res.Applied = append(res.Applied, "default_effort")
		}
		cur := ParseRequested(req.Thinking, req.OutputConfig)
		if cur.Effort == "" && cfg.BudgetEffort && cur.ThinkingType == "enabled" && cur.BudgetTokens > 0 {
			bEff := BudgetToEffort(cur.BudgetTokens, cfg.BudgetLowMax, cfg.BudgetHighMax)
			setRequestEffort(req, bEff)
			cur.Effort = bEff
			res.Applied = append(res.Applied, "budget_effort")
		}
		if ceil := strings.ToLower(strings.TrimSpace(cfg.EffortCeiling)); ceil != "" && cur.Effort != "" {
			if cr, ok1 := effortRank[cur.Effort]; ok1 {
				if mr, ok2 := effortRank[ceil]; ok2 && cr > mr {
					setRequestEffort(req, ceil)
					cur.Effort = ceil
					res.Applied = append(res.Applied, "effort_ceiling")
				}
			}
		}
	}

	after := ParseRequested(req.Thinking, req.OutputConfig)
	res.ThinkingType = after.ThinkingType
	res.BudgetTokens = after.BudgetTokens
	res.Effort = after.Effort
	if cfg != nil && after.ThinkingType == "disabled" {
		// 标记 disabledMode 已匹配本次关闭思考请求（实际 wire 映射在 Responses / 网关桥接层完成）。
		// 仅写入观测标签，不改 req.Thinking，保持 Anthropic 协议请求体不受影响。
		switch strings.TrimSpace(cfg.DisabledMode) {
		case DisabledEffortNone:
			res.Applied = append(res.Applied, "disabled_effort_none")
		}
	}
	if res.Applied == nil {
		res.Applied = []string{}
	}
	return res
}

func setRequestEffort(req *types.APIRequest, effort string) {
	m := map[string]interface{}{}
	if len(req.OutputConfig) > 0 {
		_ = json.Unmarshal(req.OutputConfig, &m)
	}
	if m == nil {
		m = map[string]interface{}{}
	}
	m["effort"] = effort
	b, err := json.Marshal(m)
	if err == nil {
		req.OutputConfig = b
	}
}

// ForceHTTPForEffortNone 判断本次请求解析后的 Responses wire effort 是否为 "none"。
// 实测 opencode 上游 WS response.create 会忽略 reasoning.effort="none"（仍返回 thinking 块与
// thinking_tokens），而 HTTP /responses 下发同样的 reasoning 可真正得到 reasoning_tokens=0。
// 返回 true 时调用方可在仅本次请求内把 WS 传输切到同模型 HTTP /responses（不切换模型）。
func ForceHTTPForEffortNone(req types.APIRequest, cfg *Config) bool {
	if cfg == nil {
		return false
	}
	spec, _, _ := BuildResponsesReasoning(req, cfg)
	return spec != nil && spec.Effort == "none"
}

// ReasoningSpec 与 Responses wire 上的 reasoning 对象一一对应（避免本包反向依赖 api）。
type ReasoningSpec struct {
	Effort  string
	Summary string
}

// BuildResponsesReasoning 按策略生成 Responses reasoning 配置。
// 返回 (spec, wireEffort, appliedCaps)。spec == nil 表示不下发 reasoning 字段。
func BuildResponsesReasoning(req types.APIRequest, cfg *Config) (spec *ReasoningSpec, wireEffort string, applied []string) {
	applied = []string{}
	info := ParseRequested(req.Thinking, req.OutputConfig)
	effort := info.Effort

	// 兜底预算映射（即使调用方没先走 ApplyToRequest 也成立）
	if effort == "" && info.ThinkingType == "enabled" && info.BudgetTokens > 0 {
		if cfg != nil && cfg.BudgetEffort {
			effort = BudgetToEffort(info.BudgetTokens, cfg.BudgetLowMax, cfg.BudgetHighMax)
			applied = append(applied, "budget_effort")
		} else {
			switch {
			case info.BudgetTokens <= 2048:
				effort = "low"
			case info.BudgetTokens <= 8192:
				effort = "medium"
			case info.BudgetTokens <= 24576:
				effort = "high"
			default:
				effort = "max"
			}
		}
	}

	disabledMode := ""
	if cfg != nil {
		disabledMode = strings.TrimSpace(cfg.DisabledMode)
	}

	if effort == "" {
		if info.ThinkingType == "disabled" {
			switch disabledMode {
			case DisabledEffortNone, DisabledBridgeAnthropic:
				// bridge_anthropic 未被网关桥接（例如原生引擎直连 Responses）时兜底 effort_none
				effort = "none"
				applied = append(applied, "disabled_effort_none")
			case DisabledOmit:
				return nil, "", applied
			default:
				if !isDeepSeekModel(req.Model) {
					effort = "none"
				} else {
					// 未开启 disabledMode 原子能力时保持历史行为：DeepSeek 省略
					return nil, "", applied
				}
			}
		} else {
			return nil, "", applied
		}
	}

	wireEffort = normalizeWireEffort(effort, req.Model, cfg, disabledMode)
	if wireEffort == "" {
		return nil, "", applied
	}
	return &ReasoningSpec{Effort: wireEffort, Summary: "auto"}, wireEffort, applied
}

func isDeepSeekModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "deepseek")
}

func normalizeWireEffort(effort, model string, cfg *Config, disabledMode string) string {
	e := strings.ToLower(strings.TrimSpace(effort))
	if e == "" {
		return ""
	}
	// 1) 自定义 effortMap 优先（仅在开启 normalizeEffort 或显式配置 effortMap 时）
	if cfg != nil && (cfg.NormalizeEffort || len(cfg.EffortMap) > 0) && len(cfg.EffortMap) > 0 {
		if mapped, ok := cfg.EffortMap[e]; ok {
			if mapped == "" {
				return ""
			}
			// 映射结果若是 deepseek 目录档位仍需收敛大小写
			e = strings.ToLower(strings.TrimSpace(mapped))
			if e == "none" {
				return "none"
			}
		}
	}
	// 2) 模型目录枚举收敛（历史默认保留：deepseek 仅 low/high/max）
	if isDeepSeekModel(model) {
		switch e {
		case "minimal", "low":
			return "low"
		case "medium", "high":
			return "high"
		case "xhigh", "max":
			return "max"
		case "none":
			if disabledMode == DisabledEffortNone || disabledMode == DisabledBridgeAnthropic {
				return "none"
			}
			return ""
		}
	}
	return e
}

// OpenAIThinkingFields 返回 OpenAI /chat/completions 请求体上应写入的 thinking 与 reasoning_effort。
// 未开启 OpenAIThinking 原子能力时两者均为空（与改造前逐字节一致）。
func OpenAIThinkingFields(req types.APIRequest, cfg *Config) (thinking json.RawMessage, reasoningEffort string) {
	if cfg == nil {
		return nil, ""
	}
	mode := strings.TrimSpace(cfg.OpenAIThinking)
	if mode == "" || mode == OpenAIThinkingOff {
		return nil, ""
	}
	info := ParseRequested(req.Thinking, req.OutputConfig)
	wantThinking := mode == OpenAIThinkingObject || mode == OpenAIThinkingBoth
	wantEffort := mode == OpenAIThinkingReasoningEffort || mode == OpenAIThinkingBoth

	if wantThinking {
		if len(req.Thinking) > 0 {
			thinking = append(json.RawMessage(nil), req.Thinking...)
		} else if info.Effort != "" {
			typ := "enabled"
			if info.Effort == "none" {
				typ = "disabled"
			}
			thinking = json.RawMessage(`{"type":"` + typ + `"}`)
		}
	}
	if wantEffort {
		eff := info.Effort
		if eff == "" && info.ThinkingType == "enabled" && info.BudgetTokens > 0 {
			eff = BudgetToEffort(info.BudgetTokens, cfg.BudgetLowMax, cfg.BudgetHighMax)
		}
		if eff == "" && info.ThinkingType == "disabled" {
			if cfg.DisabledMode == DisabledEffortNone || cfg.DisabledMode == DisabledOmit || cfg.DisabledMode == DisabledBridgeAnthropic || cfg.DisabledMode == "" {
				eff = "none"
			}
		}
		if eff != "" {
			if cfg.NormalizeEffort || len(cfg.EffortMap) > 0 {
				// OpenAI chat 不套 Responses 的 deepseek 枚举裁剪，除非 effortMap 显式给了值
				if mapped, ok := cfg.EffortMap[strings.ToLower(eff)]; ok {
					eff = strings.ToLower(strings.TrimSpace(mapped))
				}
			}
			reasoningEffort = eff
		}
	}
	return thinking, reasoningEffort
}

// ApplyAnthropicJSONBody 对原始 Anthropic /messages JSON 请求体应用透传侧原子能力
// （defaultThinking / defaultEffort / budgetEffort / effortCeiling）。
// 只有当确有字段被改写时才重新序列化并返回新字节；否则原样返回 body，保证零行为漂移。
// 仅修改 thinking 与 output_config 两个键，其余键（messages/tools/metadata 等）原封不动。
func ApplyAnthropicJSONBody(body []byte, cfg *Config) []byte {
	if cfg == nil || len(body) == 0 {
		return body
	}
	if cfg.DefaultThinking == nil && cfg.DefaultEffort == "" && !cfg.BudgetEffort && strings.TrimSpace(cfg.EffortCeiling) == "" {
		return body
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil || raw == nil {
		return body
	}
	req := types.APIRequest{Thinking: raw["thinking"], OutputConfig: raw["output_config"]}
	res := ApplyToRequest(&req, cfg)
	if len(res.Applied) == 0 {
		return body
	}
	if req.Thinking != nil {
		raw["thinking"] = req.Thinking
	}
	if req.OutputConfig != nil {
		raw["output_config"] = req.OutputConfig
	}
	out, err := json.Marshal(raw)
	if err != nil {
		return body
	}
	return out
}

// AnthropicBodyEffective 返回 Anthropic 协议体上最终生效的思考摘要（透传不改写时即原请求本身）。
func AnthropicEffective(req types.APIRequest) EffectiveThinking {
	info := ParseRequested(req.Thinking, req.OutputConfig)
	return EffectiveThinking{
		ThinkingType: info.ThinkingType,
		BudgetTokens: info.BudgetTokens,
		Effort:       info.Effort,
		Applied:      []string{},
	}
}
