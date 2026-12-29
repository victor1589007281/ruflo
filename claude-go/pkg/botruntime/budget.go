package botruntime

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/budget"
)

func envFlagEnabled(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "true", "1":
		return true
	}
	return false
}

func cancelReasonV1Enabled() bool { return envFlagEnabled("CANCEL_REASON_V1") }

func cancelStrictStatusMapEnabled() bool { return envFlagEnabled("CANCEL_REASON_STRICT_STATUS_MAP") }

func cloneBudgetContract(c *budget.Contract) *budget.Contract {
	if c == nil {
		return nil
	}
	out := *c
	if c.WallTimeoutSec.Value != nil {
		v := *c.WallTimeoutSec.Value
		out.WallTimeoutSec.Value = &v
	}
	if c.MaxTurns.Value != nil {
		v := *c.MaxTurns.Value
		out.MaxTurns.Value = &v
	}
	if c.MaxTokens.Value != nil {
		v := *c.MaxTokens.Value
		out.MaxTokens.Value = &v
	}
	if c.Effective != nil {
		eff := *c.Effective
		if eff.WallTimeoutSec != nil {
			v := *eff.WallTimeoutSec
			eff.WallTimeoutSec = &v
		}
		if eff.MaxTurns != nil {
			v := *eff.MaxTurns
			eff.MaxTurns = &v
		}
		if eff.MaxTokens != nil {
			v := *eff.MaxTokens
			eff.MaxTokens = &v
		}
		out.Effective = &eff
	}
	return &out
}

// looseFlatBudget 把旧平铺整数迁移为 Budget 契约：0 -> inherit（不解释为 unlimited），
// maxTurnsUnlimited && maxTurns==0 -> unlimited，负数报错（带字段名）。
// 注意：不对旧平铺正整数调用 Contract.Validate() 的下界校验，避免历史 timeoutSec=1..4 配置被判非法。
func looseFlatBudget(maxTurns, timeoutSec, maxTokens int, maxTurnsUnlimited bool, source string) (*budget.Contract, error) {
	if maxTurns < 0 {
		return nil, fmt.Errorf("maxTurns: budget: 旧平铺字段不允许负数 %d（负数既不表示默认也不表示无限）", maxTurns)
	}
	if timeoutSec < 0 {
		return nil, fmt.Errorf("timeoutSec: budget: 旧平铺字段不允许负数 %d（负数既不表示默认也不表示无限）", timeoutSec)
	}
	if maxTokens < 0 {
		return nil, fmt.Errorf("maxTokens: budget: 旧平铺字段不允许负数 %d（负数既不表示默认也不表示无限）", maxTokens)
	}
	mt := budget.FromLegacyIntCompat(maxTurns, "maxTurns")
	if maxTurnsUnlimited && maxTurns == 0 {
		mt = budget.Unlimited()
	}
	to := budget.FromLegacyIntCompat(timeoutSec, "wallTimeoutSec")
	mk := budget.FromLegacyIntCompat(maxTokens, "maxTokens")
	if source == "" {
		source = budget.SourceAPIRequest
	}
	return &budget.Contract{
		SchemaVersion:  1,
		WallTimeoutSec: to,
		MaxTurns:       mt,
		MaxTokens:      mk,
		Source:         source,
	}, nil
}

// mergeBudgetPriority 逐字段按 layers[0] 最高优先级合并（MergePriority 语义）并兼容旧平铺/落盘值：
// 保留超过新契约上界的旧正整数 bounded（如 maxTurns=1000000），bounded<=0 归一为 inherit。
func mergeBudgetPriority(layers ...*budget.Contract) *budget.Contract {
	filtered := make([]*budget.Contract, 0, len(layers))
	for _, l := range layers {
		if l != nil {
			filtered = append(filtered, budget.SanitizeLegacyContract(l))
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	merged, err := budget.MergePriorityLegacy(filtered...)
	if err != nil || merged == nil {
		merged = mergeBudgetLayersLoose(filtered...)
	}
	return merged.FreezeEffective()
}

func mergeBudgetLayersLoose(layers ...*budget.Contract) *budget.Contract {
	pick := func(f func(*budget.Contract) budget.Bound) budget.Bound {
		for _, l := range layers {
			if l == nil {
				continue
			}
			b := f(l)
			m := b.Mode
			if m == "" {
				m = budget.ModeInherit
			}
			if m != budget.ModeInherit {
				if m != budget.ModeBounded {
					b.Value = nil
				}
				return b
			}
		}
		return budget.Inherit()
	}
	out := &budget.Contract{
		SchemaVersion:  1,
		WallTimeoutSec: pick(func(c *budget.Contract) budget.Bound { return c.WallTimeoutSec }),
		MaxTurns:       pick(func(c *budget.Contract) budget.Bound { return c.MaxTurns }),
		MaxTokens:      pick(func(c *budget.Contract) budget.Bound { return c.MaxTokens }),
		Source:         budget.SourcePlatformDefault,
	}
	for _, l := range layers {
		if l == nil {
			continue
		}
		nonInherit := func(b budget.Bound) bool { return b.Mode != "" && b.Mode != budget.ModeInherit }
		if nonInherit(l.WallTimeoutSec) || nonInherit(l.MaxTurns) || nonInherit(l.MaxTokens) {
			if l.Source != "" {
				out.Source = l.Source
				out.SourceDetail = l.SourceDetail
			}
			break
		}
	}
	eff := out.ComputeEffective()
	out.Effective = &eff
	return out.FreezeEffective()
}

func budgetJSONString(c *budget.Contract) string {
	if c == nil {
		return ""
	}
	raw, err := json.Marshal(c.FreezeEffective())
	if err != nil {
		return ""
	}
	return string(raw)
}

// validateExplicitBudgetInput 严格校验外部显式传入的 Budget 契约。
func validateExplicitBudgetInput(c *budget.Contract, defaultSource string) (*budget.Contract, error) {
	return botcontract.ValidateBudgetInput(c, defaultSource)
}

func budgetMaxTurnsUnlimited(c *budget.Contract) bool {
	return c != nil && c.MaxTurns.Mode == budget.ModeUnlimited
}

// roleBudgetConstraintTextForBudget 按 Budget 三态契约生成运行预算说明（区分 bounded / unlimited / inherit，
// 继承态绝不宣称无限制，且不使用「没有最大轮数限制 / 无限制 / 无 --max-turns 限制」等旧误述）。
func roleBudgetConstraintTextForBudget(b *budget.Contract) string {
	if b == nil {
		return roleBudgetConstraintText(0, 0)
	}
	src := b.Source
	if src == "" {
		src = budget.SourcePlatformDefault
	}
	var s string
	switch {
	case b.MaxTurns.Mode == budget.ModeUnlimited:
		s = "单次运行模型轮数不设固定上限（显式 unlimited 预算配置）"
	case b.MaxTurns.Mode == budget.ModeBounded && b.MaxTurns.Value != nil:
		s = fmt.Sprintf("单次运行模型迭代上限为 %d 轮（预算来源：%s）", *b.MaxTurns.Value, src)
	default:
		s = "单次运行轮数未单独指定固定上限，继承上游或执行器默认模型迭代预算（默认上限 40 轮）"
	}
	switch {
	case b.WallTimeoutSec.Mode == budget.ModeBounded && b.WallTimeoutSec.Value != nil:
		s += fmt.Sprintf("，单次运行超时时间为 %d 秒", *b.WallTimeoutSec.Value)
	case b.WallTimeoutSec.Mode == budget.ModeUnlimited:
		s += "，墙钟超时显式不设固定上限"
	}
	switch {
	case b.MaxTokens.Mode == budget.ModeBounded && b.MaxTokens.Value != nil:
		s += fmt.Sprintf("，单次运行 token 预算上限为 %d", *b.MaxTokens.Value)
	case b.MaxTokens.Mode == budget.ModeUnlimited:
		s += "，单次运行 token 预算不设固定上限"
	}
	return s + "。"
}
