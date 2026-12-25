// Package budget 实现 §3.2 BudgetContract 三态预算契约（Phase 0 公共基座）。
//
// 本包只依赖标准库，不 import types/engine/api，避免在 schedule、sessionapi、
// remotecontrol、botruntime 之间形成循环依赖（§3.2.1/G1）。
package budget

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"time"
)

// Mode 预算三态（§3.2.1）。
type Mode string

const (
	ModeInherit   Mode = "inherit"   // 未指定：沿优先级链继续向上游查找
	ModeUnlimited Mode = "unlimited" // 显式无限：真无限，需调用方显式选择
	ModeBounded   Mode = "bounded"   // 有界：必须携带合法区间的正整数 Value
)

// BudgetSource 取值（与 §3.2.1 TS BudgetSource 联合类型一一对应）。
const (
	SourceSchedulePolicy   = "schedule_policy"
	SourceScheduleOverride = "schedule_override"
	SourceRoleMeta         = "role_meta"
	SourceSessionConfig    = "session_config"
	SourceAPIRequest       = "api_request"
	SourcePlatformDefault  = "platform_default"
)

// bounded 合法区间（§3.2.1 上界、下界与合法性校验表）。
const (
	MinWallTimeoutSec = 5
	MaxWallTimeoutSec = 86400

	MinMaxTurns = 1
	MaxMaxTurns = 10000

	MinMaxTokens = 1024
	MaxMaxTokens = 100000000
)

// TimeoutCause.Kind 取值（§3.2.6）。
const (
	TimeoutKindTurn = "turn_timeout"
	TimeoutKindWall = "wall_timeout"
)

// Enabled 报告 BUDGET_CONTRACT_V1 是否开启（§3.6.2 默认 false）。
func Enabled() bool {
	v := strings.ToLower(strings.TrimSpace(getenv("BUDGET_CONTRACT_V1")))
	return v == "true" || v == "1"
}

var getenv = os.Getenv

// Bound 单字段三态约束；Value 为指针以区分「未给值」与显式整数。
type Bound struct {
	Mode  Mode `json:"mode"`
	Value *int `json:"value,omitempty"`
}

// Effective 回合开始时冻结的实际生效值（§3.2.1）；nil 表示不限。
type Effective struct {
	WallTimeoutSec *int64 `json:"wallTimeoutSec"`
	MaxTurns       *int   `json:"maxTurns"`
	MaxTokens      *int64 `json:"maxTokens"`
}

// Contract 统一预算契约；严禁加入任何 model/modelAlias/fallbackModel 字段（§1.4 模型铁律）。
type Contract struct {
	SchemaVersion  int        `json:"schemaVersion"`
	WallTimeoutSec Bound      `json:"wallTimeoutSec"`
	MaxTurns       Bound      `json:"maxTurns"`
	MaxTokens      Bound      `json:"maxTokens"`
	Source         string     `json:"source"`
	SourceDetail   string     `json:"sourceDetail,omitempty"`
	ResolvedAt     string     `json:"resolvedAt,omitempty"`
	Effective      *Effective `json:"effective,omitempty"`
}

// Int 返回指向 v 的指针，便于构造 Bound 与 Effective。
func Int(v int) *int { return &v }

// Int64 返回指向 v 的 int64 指针。
func Int64(v int64) *int64 { return &v }

// Bounded 构造有界 Bound。
func Bounded(v int) Bound { return Bound{Mode: ModeBounded, Value: Int(v)} }

// Inherit 构造继承 Bound。
func Inherit() Bound { return Bound{Mode: ModeInherit} }

// Unlimited 构造显式无限 Bound。
func Unlimited() Bound { return Bound{Mode: ModeUnlimited} }

// New 构造一个全 inherit、SchemaVersion=1 的空契约（便于调用方逐字段赋值后直接 Validate）。
func New(source string) *Contract {
	if source == "" {
		source = SourceAPIRequest
	}
	return &Contract{
		SchemaVersion:  1,
		WallTimeoutSec: Inherit(),
		MaxTurns:       Inherit(),
		MaxTokens:      Inherit(),
		Source:         source,
	}
}

// normalizeBound 处理内部零值：Mode=="" 视为 inherit（Go 结构体字面量友好）；
// 返回规范后的副本，不修改原值。
func normalizeBound(b Bound) (Bound, error) {
	m := b.Mode
	if m == "" {
		m = ModeInherit
	}
	switch m {
	case ModeInherit, ModeUnlimited:
		// 内部归一强制剥除 value（§3.2.1：内部合并选择强制置 nil）。
		return Bound{Mode: m}, nil
	case ModeBounded:
		out := Bound{Mode: ModeBounded}
		if b.Value != nil {
			v := *b.Value
			out.Value = &v
		}
		return out, nil
	default:
		return Bound{}, fmt.Errorf("budget: 非法 mode %q（应为 inherit/unlimited/bounded）", string(b.Mode))
	}
}

func (b Bound) validateRange(name string, minV, maxV int) error {
	switch b.Mode {
	case ModeInherit, ModeUnlimited:
		if b.Value != nil {
			return fmt.Errorf("budget: %s mode=%s 禁止携带 value（收到 %d）", name, b.Mode, *b.Value)
		}
		return nil
	case ModeBounded:
		if b.Value == nil {
			return fmt.Errorf("budget: %s mode=bounded 缺少 value", name)
		}
		v := *b.Value
		if v < minV || v > maxV {
			return fmt.Errorf("budget: %s value=%d 超出合法区间 [%d,%d]", name, v, minV, maxV)
		}
		return nil
	default:
		return fmt.Errorf("budget: %s 非法 mode %q", name, string(b.Mode))
	}
}

// Validate 严格校验契约（供 HTTP API 入参 400 拒绝路径使用，§3.2.1/§3.2.4）。
// inherit/unlimited 携带 value、负数、越界、未知 SchemaVersion 一律报错，绝不静默折叠。
func (c Contract) Validate() error {
	if c.SchemaVersion != 1 {
		return fmt.Errorf("budget: 不支持的 schemaVersion=%d（仅支持 1）", c.SchemaVersion)
	}
	if err := c.WallTimeoutSec.validateRange("wallTimeoutSec", MinWallTimeoutSec, MaxWallTimeoutSec); err != nil {
		return err
	}
	if err := c.MaxTurns.validateRange("maxTurns", MinMaxTurns, MaxMaxTurns); err != nil {
		return err
	}
	if err := c.MaxTokens.validateRange("maxTokens", MinMaxTokens, MaxMaxTokens); err != nil {
		return err
	}
	if c.Source == "" {
		return errors.New("budget: source 不能为空")
	}
	return nil
}

// Validate 包级入口（nil 安全），供持有 *Contract 的调用方直接 budget.Validate(b) 使用。
func Validate(c *Contract) error {
	if c == nil {
		return errors.New("budget: contract 为 nil")
	}
	return c.Validate()
}

// NormalizeAndValidate 内部归一：SchemaVersion 0→1、空 mode→inherit、inherit/unlimited 剥除 value，
// 深拷贝后执行严格区间校验。不会修改传入的 c。
func NormalizeAndValidate(c *Contract) (*Contract, error) {
	if c == nil {
		return nil, errors.New("budget: contract 为 nil")
	}
	out := *c
	out.SchemaVersion = c.SchemaVersion
	if out.SchemaVersion == 0 {
		out.SchemaVersion = 1
	}
	var err error
	if out.WallTimeoutSec, err = normalizeBound(c.WallTimeoutSec); err != nil {
		return nil, err
	}
	if out.MaxTurns, err = normalizeBound(c.MaxTurns); err != nil {
		return nil, err
	}
	if out.MaxTokens, err = normalizeBound(c.MaxTokens); err != nil {
		return nil, err
	}
	if out.Source == "" {
		out.Source = SourcePlatformDefault
	}
	if err := out.Validate(); err != nil {
		return nil, err
	}
	return &out, nil
}

// Parse 解析 HTTP JSON 预算并严格校验（未知字段忽略以兼容 passthrough 透传，但字段值严格校验）。
func Parse(data []byte) (*Contract, error) {
	var c Contract
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("budget: JSON 解析失败: %w", err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func firstNonInherit(layers []*Contract, pick func(*Contract) Bound) (Bound, int) {
	for i, l := range layers {
		if l == nil {
			continue
		}
		b := pick(l)
		if b.Mode == "" {
			b.Mode = ModeInherit
		}
		if b.Mode != ModeInherit {
			return b, i
		}
	}
	return Inherit(), -1
}

// MergePriority 按字段级独立继承规则从高到低合并 layers（§3.2.3：layers[0] 优先级最高）。
// 调用方应把 platform_default 契约作为最后一个元素传入以表达显式平台兜底；
// 若全部层某字段均为 inherit，该字段保持 inherit（ComputeEffective 投影为 nil，即本层不施加限制）。
// source 记录「贡献第一个非 inherit 字段的最高优先级层」的来源（或全部 inherit 时的 platform_default），
// SourceDetail 同步取该层明细；resolvedAt 记录合并时刻。
func MergePriority(layers ...*Contract) (*Contract, error) {
	norm := make([]*Contract, 0, len(layers))
	for _, l := range layers {
		if l == nil {
			continue
		}
		n, err := NormalizeAndValidate(l)
		if err != nil {
			return nil, err
		}
		norm = append(norm, n)
	}
	out := &Contract{
		SchemaVersion:  1,
		WallTimeoutSec: Inherit(),
		MaxTurns:       Inherit(),
		MaxTokens:      Inherit(),
		Source:         SourcePlatformDefault,
		ResolvedAt:     time.Now().UTC().Format(time.RFC3339),
	}
	primaryIdx := -1
	consider := func(idx int) {
		if idx >= 0 && primaryIdx == -1 {
			primaryIdx = idx
		}
	}
	b, i := firstNonInherit(norm, func(c *Contract) Bound { return c.WallTimeoutSec })
	out.WallTimeoutSec = b
	consider(i)
	b, i = firstNonInherit(norm, func(c *Contract) Bound { return c.MaxTurns })
	out.MaxTurns = b
	consider(i)
	b, i = firstNonInherit(norm, func(c *Contract) Bound { return c.MaxTokens })
	out.MaxTokens = b
	consider(i)
	if primaryIdx >= 0 {
		p := norm[primaryIdx]
		if p.Source != "" {
			out.Source = p.Source
		}
		out.SourceDetail = p.SourceDetail
	} else {
		// 全部 inherit：沿用首个非空 sourceDetail 便于审计，来源标记 platform_default。
		for _, l := range norm {
			if l.SourceDetail != "" {
				out.SourceDetail = l.SourceDetail
				break
			}
		}
	}
	eff := out.ComputeEffective()
	out.Effective = &eff
	return out, nil
}

// ComputeEffective 由契约自身的三态字段计算 Effective（inherit/unlimited 投影为 nil）。
func (c *Contract) ComputeEffective() Effective {
	var eff Effective
	if c == nil {
		return eff
	}
	if c.WallTimeoutSec.Mode == ModeBounded && c.WallTimeoutSec.Value != nil {
		v := int64(*c.WallTimeoutSec.Value)
		eff.WallTimeoutSec = &v
	}
	if c.MaxTurns.Mode == ModeBounded && c.MaxTurns.Value != nil {
		v := *c.MaxTurns.Value
		eff.MaxTurns = &v
	}
	if c.MaxTokens.Mode == ModeBounded && c.MaxTokens.Value != nil {
		v := int64(*c.MaxTokens.Value)
		eff.MaxTokens = &v
	}
	return eff
}

// FreezeEffective 返回填充了冻结 Effective 字段的契约副本（供写入 TurnInfo.Budget / 落库 budget_json）。
func (c *Contract) FreezeEffective() *Contract {
	if c == nil {
		return nil
	}
	out := *c
	eff := out.ComputeEffective()
	out.Effective = &eff
	if out.ResolvedAt == "" {
		out.ResolvedAt = time.Now().UTC().Format(time.RFC3339)
	}
	return &out
}

// Legacy 投影（§3.2.3/§3.2.4）：bounded 返回 value，inherit/unlimited 返回 0。
func (c *Contract) LegacyMaxTurns() int {
	if c != nil && c.MaxTurns.Mode == ModeBounded && c.MaxTurns.Value != nil {
		return *c.MaxTurns.Value
	}
	return 0
}

func (c *Contract) LegacyMaxTokens() int {
	if c != nil && c.MaxTokens.Mode == ModeBounded && c.MaxTokens.Value != nil {
		return *c.MaxTokens.Value
	}
	return 0
}

func (c *Contract) LegacyTimeoutSec() int {
	if c != nil && c.WallTimeoutSec.Mode == ModeBounded && c.WallTimeoutSec.Value != nil {
		return *c.WallTimeoutSec.Value
	}
	return 0
}

// FromLegacyInt 平铺旧整数 → Bound（§3.2.2）：正整数 → bounded；0 → inherit（绝不解释为无限）；负数 → 报错。
func FromLegacyInt(v int) (Bound, error) {
	if v < 0 {
		return Bound{}, fmt.Errorf("budget: 旧平铺字段不允许负数 %d（负数既不表示默认也不表示无限）", v)
	}
	if v == 0 {
		return Inherit(), nil
	}
	return Bounded(v), nil
}

// LegacyFromInts 旧平铺字段转换为 Contract（§3.2.2/G1）。
// 参数顺序 maxTurns, timeoutSec, maxTokens；source 为空时默认 SourceAPIRequest。
// 0 投影为 inherit 而非 unlimited；任一参数为负数直接返回错误（API 层映射 400）。
func LegacyFromInts(maxTurns, timeoutSec, maxTokens int, source string) (*Contract, error) {
	return LegacyFromIntsWithUnlimited(maxTurns, timeoutSec, maxTokens, false, source)
}

// LegacyFromIntsWithUnlimited 同 LegacyFromInts，额外支持 §3.2.2 显式 maxTurnsUnlimited=true 便捷键：
// 仅当 maxTurns == 0 且 maxTurnsUnlimited == true 时把 maxTurns 解释为显式 unlimited。
func LegacyFromIntsWithUnlimited(maxTurns, timeoutSec, maxTokens int, maxTurnsUnlimited bool, source string) (*Contract, error) {
	mt, err := FromLegacyInt(maxTurns)
	if err != nil {
		return nil, fmt.Errorf("maxTurns: %w", err)
	}
	if maxTurnsUnlimited && maxTurns == 0 {
		mt = Unlimited()
	}
	to, err := FromLegacyInt(timeoutSec)
	if err != nil {
		return nil, fmt.Errorf("timeoutSec: %w", err)
	}
	mk, err := FromLegacyInt(maxTokens)
	if err != nil {
		return nil, fmt.Errorf("maxTokens: %w", err)
	}
	c := &Contract{
		SchemaVersion:  1,
		WallTimeoutSec: to,
		MaxTurns:       mt,
		MaxTokens:      mk,
		Source:         source,
	}
	if c.Source == "" {
		c.Source = SourceAPIRequest
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

// TimeoutCause 放入 context.WithTimeoutCause 的超时原因（§3.2.6）。
// 到期后 ctx.Err() 仍为 context.DeadlineExceeded，context.Cause(ctx) 返回 *TimeoutCause。
type TimeoutCause struct {
	Kind     string  `json:"kind"`     // turn_timeout | wall_timeout
	LimitSec float64 `json:"limitSec"` // 预算秒数（支持 d.Seconds() 小数秒）
	Source   string  `json:"source"`   // 预算来源（BudgetContract.Source 或 scope）
}

// Error 输出标准机器可解析前缀 turn_timeout:1800s(source=schedule)。
func (t *TimeoutCause) Error() string {
	if t == nil {
		return "turn_timeout"
	}
	kind := t.Kind
	if kind == "" {
		kind = TimeoutKindTurn
	}
	limit := formatSecondsLimit(t.LimitSec)
	s := kind
	if limit != "" {
		s += ":" + limit
	}
	if t.Source != "" {
		s += "(source=" + t.Source + ")"
	}
	return s
}

func formatSecondsLimit(sec float64) string {
	if sec <= 0 || math.IsNaN(sec) || math.IsInf(sec, 0) {
		return ""
	}
	if sec == math.Trunc(sec) {
		return strconv.FormatInt(int64(sec), 10) + "s"
	}
	return strconv.FormatFloat(sec, 'f', 3, 64) + "s"
}

// FormatBudgetError 按 §3.2.6 统一格式化预算相关 error 字符串。
// cause 含 *TimeoutCause 时输出 turn_timeout:<sec>s(source=<source>) 或 wall_timeout:<ms>ms(scope=<scope>)。
func FormatBudgetError(effective *Effective, cause error) string {
	var tc *TimeoutCause
	if errors.As(cause, &tc) && tc != nil {
		if tc.Kind == TimeoutKindWall {
			ms := int64(math.Round(tc.LimitSec * 1000))
			s := "wall_timeout"
			if ms > 0 {
				s += fmt.Sprintf(":%dms", ms)
			}
			scope := tc.Source
			if scope == "" {
				scope = "review_budget"
			}
			return s + "(scope=" + scope + ")"
		}
		sec := tc.LimitSec
		if sec <= 0 && effective != nil && effective.WallTimeoutSec != nil {
			sec = float64(*effective.WallTimeoutSec)
		}
		s := "turn_timeout"
		if lim := formatSecondsLimit(sec); lim != "" {
			s += ":" + lim
		}
		if tc.Source != "" {
			s += "(source=" + tc.Source + ")"
		}
		return s
	}
	if cause != nil {
		return cause.Error()
	}
	return ""
}

// EffectiveBudgetText 渲染与真实生效预算一致的提示词文案（§3.2.5 第 3 条、§6.3.3 roleBudgetConstraintText 统一口径）。
// 优先读取 c.Effective，未冻结时实时计算；source 缺省显示 platform_default。
func EffectiveBudgetText(c *Contract) string {
	var eff Effective
	source := SourcePlatformDefault
	if c != nil {
		eff = c.ComputeEffective()
		if c.Effective != nil {
			eff = *c.Effective
		}
		if c.Source != "" {
			source = c.Source
		}
	}
	if eff.MaxTurns == nil {
		if eff.WallTimeoutSec != nil {
			return fmt.Sprintf("本轮模型轮数不设固定上限；请在预算墙钟（约 %d 秒）内完成并输出完整结论，避免无意义重复调用工具。", *eff.WallTimeoutSec)
		}
		return "本轮模型轮数不设固定上限；请在预算墙钟内完成并输出完整结论，避免无意义重复调用工具。"
	}
	return fmt.Sprintf("本轮模型轮数预算上限为 %d 轮（来源：%s）；接近上限时请优先整理已有证据并输出完整报告，不要开启新的分支探索。", *eff.MaxTurns, source)
}
