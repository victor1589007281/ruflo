package schedule

import (
	"encoding/json"
	"strings"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
)

// cloneBudget 深拷贝 Budget 契约，避免共享 Value / Effective 指针。
func cloneBudget(c *budget.Contract) *budget.Contract {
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

// validateBudgetInput 严格校验外部传入的 Budget 契约（§3.2.1/§3.2.4）：
// inherit/unlimited 携带 value、负数、越界、非法 mode 一律报错（在剥离 value 之前先 Validate），
// 错误文案保留具体字段名（maxTurns / maxTokens / wallTimeoutSec）。绝不修改入参。
func validateBudgetInput(c *budget.Contract, defaultSource string) (*budget.Contract, error) {
	if c == nil {
		return nil, nil
	}
	cp := cloneBudget(c)
	if cp.SchemaVersion == 0 {
		cp.SchemaVersion = 1
	}
	if cp.Source == "" {
		cp.Source = defaultSource
		if cp.Source == "" {
			cp.Source = budget.SourceAPIRequest
		}
	}
	for _, bp := range []*budget.Bound{&cp.WallTimeoutSec, &cp.MaxTurns, &cp.MaxTokens} {
		if bp.Mode == "" {
			bp.Mode = budget.ModeInherit
		}
	}
	if err := cp.Validate(); err != nil {
		return nil, err
	}
	nb, err := budget.NormalizeAndValidate(cp)
	if err != nil {
		return nil, err
	}
	return nb, nil
}

func validateFlatPolicyNonNegative(p Policy) error {
	if p.MaxTurns < 0 {
		return badRequestf("maxTurns must be >= 0 (got %d; 0 means inherit, negative is rejected)", p.MaxTurns)
	}
	if p.TimeoutSec < 0 {
		return badRequestf("timeoutSec must be >= 0 (got %d; 0 means default timeout, negative is rejected)", p.TimeoutSec)
	}
	if p.MaxTokens < 0 {
		return badRequestf("maxTokens must be >= 0 (got %d; 0 means inherit, negative is rejected)", p.MaxTokens)
	}
	return nil
}

// legacyPolicyBudget 将旧平铺 Policy 迁移为 Budget 契约（0 → inherit；timeoutSec==0 → 显式平台默认 bounded）。
func legacyPolicyBudget(p Policy, kind string) (*budget.Contract, error) {
	wall := budget.Bound{Mode: budget.ModeInherit}
	src := budget.SourceSchedulePolicy
	if p.TimeoutSec == 0 {
		wall = budget.Bounded(defaultTimeoutForKind(kind))
		if p.MaxTurns == 0 && p.MaxTokens == 0 {
			src = budget.SourcePlatformDefault
		}
	} else {
		wall = budget.FromLegacyIntCompat(p.TimeoutSec, "wallTimeoutSec")
	}
	if p.MaxTurns < 0 {
		return nil, badRequestf("maxTurns: budget: 旧平铺字段不允许负数 %d（负数既不表示默认也不表示无限）", p.MaxTurns)
	}
	if p.MaxTokens < 0 {
		return nil, badRequestf("maxTokens: budget: 旧平铺字段不允许负数 %d（负数既不表示默认也不表示无限）", p.MaxTokens)
	}
	mt := budget.FromLegacyIntCompat(p.MaxTurns, "maxTurns")
	mk := budget.FromLegacyIntCompat(p.MaxTokens, "maxTokens")
	b := &budget.Contract{
		SchemaVersion:  1,
		WallTimeoutSec: wall,
		MaxTurns:       mt,
		MaxTokens:      mk,
		Source:         src,
	}
	// 注意：旧平铺正整数只拒绝负数，不套用新契约 bounded 下界（如旧任务 timeoutSec=1 必须继续可跑）；
	// 显式传入的 budget 对象则在 validateBudgetInput 中走严格 Validate()。
	return b, nil
}

// normalizePolicyChecked 归一 Policy 并校验负平铺字段与显式 Budget（400 ValidationError）。
func normalizePolicyChecked(p Policy, kind string) (Policy, error) {
	if err := validateFlatPolicyNonNegative(p); err != nil {
		return p, err
	}
	p.ToolProfile = strings.TrimSpace(p.ToolProfile)
	if p.ToolProfile != "" && !builtin.ValidToolProfile(builtin.ToolProfile(p.ToolProfile)) {
		return p, badRequestf("invalid toolProfile %q", p.ToolProfile)
	}
	p.AllowedTools = normalizePolicyAllowedTools(p.AllowedTools)
	if p.ExecutorType == "" {
		p.ExecutorType = "claude_native"
	}
	if p.SessionPolicy == "" {
		p.SessionPolicy = "reuse_role_session"
	}
	if p.Budget != nil {
		nb, err := validateBudgetInput(p.Budget, budget.SourceSchedulePolicy)
		if err != nil {
			return p, badRequestf("invalid budget: %v", err)
		}
		p.Budget = nb
		// 显式 Budget 与旧平铺字段保持投影同步，供未读 budget 的旧执行器使用。
		p.MaxTurns = nb.LegacyMaxTurns()
		p.MaxTokens = nb.LegacyMaxTokens()
		if ws := nb.LegacyTimeoutSec(); ws > 0 {
			p.TimeoutSec = ws
		} else if p.TimeoutSec <= 0 {
			// inherit 墙钟在 legacy 平铺字段上落平台默认兜底；explicit unlimited 保留 p.TimeoutSec 原值供旧字段读取，
			// executeRun 在预算契约开启时会按 Budget.WallTimeoutSec.Mode 判定是否施加墙钟超时。
			p.TimeoutSec = defaultTimeoutForKind(kind)
		}
		return p, nil
	}
	b, err := legacyPolicyBudget(p, kind)
	if err != nil {
		return p, err
	}
	p.Budget = b
	if p.TimeoutSec == 0 {
		p.TimeoutSec = defaultTimeoutForKind(kind)
	}
	return p, nil
}

// normalizePolicyAllowedTools 去空白、去重并保持声明顺序；空集合归一为 nil，避免 JSON 里落 [] 噪声。
func normalizePolicyAllowedTools(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, raw := range in {
		name := strings.TrimSpace(raw)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// buildRunBudgetAndProjection 计算单次运行的冻结预算（MergePriority：override > policy > platform_default）
// 以及投影回旧平铺字段后的 Policy。
func buildRunBudgetAndProjection(p Policy, kind string, ovPolicy *Policy) (Policy, *budget.Contract, error) {
	var policyLayer *budget.Contract
	if p.Budget != nil {
		if nb, err := validateBudgetInput(p.Budget, budget.SourceSchedulePolicy); err == nil {
			policyLayer = nb
		} else if legacy, lerr := legacyPolicyBudget(p, kind); lerr == nil {
			// scanTask 为旧平铺（如 timeoutSec=1）迁移出的 Budget 不满足新契约下界时，按旧平铺原值重建。
			policyLayer = legacy
		} else {
			return p, nil, badRequestf("invalid budget: %v", err)
		}
	} else {
		nb, err := legacyPolicyBudget(p, kind)
		if err != nil {
			return p, nil, err
		}
		policyLayer = nb
	}
	policyLayer.Source = budget.SourceSchedulePolicy

	defaultLayer := budget.New(budget.SourcePlatformDefault)
	defaultLayer.WallTimeoutSec = budget.Bounded(defaultTimeoutForKind(kind))

	var overrideLayer *budget.Contract
	if ovPolicy != nil {
		if err := validateFlatPolicyNonNegative(*ovPolicy); err != nil {
			return p, nil, err
		}
		if ovPolicy.Budget != nil {
			nb, err := validateBudgetInput(ovPolicy.Budget, budget.SourceScheduleOverride)
			if err != nil {
				return p, nil, badRequestf("invalid budget: %v", err)
			}
			overrideLayer = nb
		} else {
			ol, err := budget.LegacyFromInts(ovPolicy.MaxTurns, ovPolicy.TimeoutSec, ovPolicy.MaxTokens, budget.SourceScheduleOverride)
			if err != nil {
				return p, nil, badRequestf("%v", err)
			}
			overrideLayer = ol
		}
		overrideLayer.Source = budget.SourceScheduleOverride
		// 平铺 override（若给出正值）叠加在 override budget 之上，同样以 schedule_override 来源参与最高优先级合并。
		if ovPolicy.MaxTurns > 0 {
			overrideLayer.MaxTurns = budget.FromLegacyIntCompat(ovPolicy.MaxTurns, "maxTurns")
		}
		if ovPolicy.MaxTokens > 0 {
			overrideLayer.MaxTokens = budget.FromLegacyIntCompat(ovPolicy.MaxTokens, "maxTokens")
		}
		if ovPolicy.TimeoutSec > 0 {
			overrideLayer.WallTimeoutSec = budget.FromLegacyIntCompat(ovPolicy.TimeoutSec, "wallTimeoutSec")
		}
	}

	merged, err := budget.MergePriority(overrideLayer, policyLayer, defaultLayer)
	if err != nil {
		// 显式传入的 Budget 必已在校验入口拒绝；此处只可能是旧平铺正整数低于新契约下界（如 timeoutSec=1），
		// 对旧平铺值做无范围重校验的同优先级合并，保持旧任务可继续执行。
		merged = mergeLayersLoose(overrideLayer, policyLayer, defaultLayer)
	}
	frozen := merged.FreezeEffective()
	p.Budget = frozen
	p.MaxTurns = frozen.LegacyMaxTurns()
	p.MaxTokens = frozen.LegacyMaxTokens()
	if ws := frozen.LegacyTimeoutSec(); ws > 0 {
		p.TimeoutSec = ws
	} else if frozen.WallTimeoutSec.Mode != budget.ModeUnlimited {
		p.TimeoutSec = defaultTimeoutForKind(kind)
	}
	return p, frozen, nil
}

func marshalBudgetJSON(b *budget.Contract) string {
	if b == nil {
		return ""
	}
	raw, err := json.Marshal(b.FreezeEffective())
	if err != nil {
		return ""
	}
	return string(raw)
}

// mergeLayersLoose 与 budget.MergePriority 同优先级语义（layers[0] 最高，逐字段取首个非 inherit），
// 但不对旧平铺迁移值施加新契约下界校验。
func mergeLayersLoose(layers ...*budget.Contract) *budget.Contract {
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
		if l.WallTimeoutSec.Mode != "" && l.WallTimeoutSec.Mode != budget.ModeInherit ||
			l.MaxTurns.Mode != "" && l.MaxTurns.Mode != budget.ModeInherit ||
			l.MaxTokens.Mode != "" && l.MaxTokens.Mode != budget.ModeInherit {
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
