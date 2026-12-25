package budget

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestContractJSONShapeAndNoModelFields(t *testing.T) {
	c := &Contract{
		SchemaVersion:  1,
		WallTimeoutSec: Bounded(1800),
		MaxTurns:       Unlimited(),
		MaxTokens:      Inherit(),
		Source:         SourceSchedulePolicy,
		SourceDetail:   "daily-report",
	}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	for _, key := range []string{`"schemaVersion":1`, `"wallTimeoutSec":{"mode":"bounded","value":1800}`, `"maxTurns":{"mode":"unlimited"}`, `"maxTokens":{"mode":"inherit"}`, `"source":"schedule_policy"`, `"sourceDetail":"daily-report"`} {
		if !strings.Contains(s, key) {
			t.Errorf("JSON 缺少期望片段 %s: %s", key, s)
		}
	}
	for _, forbidden := range []string{"model", "Model", "fallback"} {
		if strings.Contains(s, forbidden) {
			t.Errorf("契约 JSON 绝不包含模型字段 %s: %s", forbidden, s)
		}
	}
	back, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if back.MaxTurns.Mode != ModeUnlimited || back.MaxTurns.Value != nil {
		t.Fatalf("unlimited round-trip 失败: %+v", back.MaxTurns)
	}
}

func TestValidateBoundsAndIllegalModes(t *testing.T) {
	cases := []struct {
		name string
		c    *Contract
		ok   bool
	}{
		{"合法组合", &Contract{SchemaVersion: 1, WallTimeoutSec: Bounded(5), MaxTurns: Bounded(10000), MaxTokens: Bounded(1024), Source: SourceRoleMeta}, true},
		{"上限合法", &Contract{SchemaVersion: 1, WallTimeoutSec: Bounded(86400), MaxTurns: Bounded(1), MaxTokens: Bounded(100000000), Source: SourceRoleMeta}, true},
		{"wall 低于下界", &Contract{SchemaVersion: 1, WallTimeoutSec: Bounded(4), MaxTurns: Inherit(), MaxTokens: Inherit(), Source: SourceRoleMeta}, false},
		{"wall 超上限", &Contract{SchemaVersion: 1, WallTimeoutSec: Bounded(86401), MaxTurns: Inherit(), MaxTokens: Inherit(), Source: SourceRoleMeta}, false},
		{"maxTurns 为 0", &Contract{SchemaVersion: 1, WallTimeoutSec: Inherit(), MaxTurns: Bounded(0), MaxTokens: Inherit(), Source: SourceRoleMeta}, false},
		{"maxTurns 伪装无限 100000", &Contract{SchemaVersion: 1, WallTimeoutSec: Inherit(), MaxTurns: Bounded(100000), MaxTokens: Inherit(), Source: SourceRoleMeta}, false},
		{"maxTurns 负数", &Contract{SchemaVersion: 1, WallTimeoutSec: Inherit(), MaxTurns: Bounded(-1), MaxTokens: Inherit(), Source: SourceRoleMeta}, false},
		{"maxTurns bounded 缺 value", &Contract{SchemaVersion: 1, WallTimeoutSec: Inherit(), MaxTurns: Bound{Mode: ModeBounded}, MaxTokens: Inherit(), Source: SourceRoleMeta}, false},
		{"maxTokens 低于 1024", &Contract{SchemaVersion: 1, WallTimeoutSec: Inherit(), MaxTurns: Inherit(), MaxTokens: Bounded(512), Source: SourceRoleMeta}, false},
		{"unlimited 携带 value", &Contract{SchemaVersion: 1, WallTimeoutSec: Inherit(), MaxTurns: Bound{Mode: ModeUnlimited, Value: Int(40)}, MaxTokens: Inherit(), Source: SourceRoleMeta}, false},
		{"inherit 携带 value", &Contract{SchemaVersion: 1, WallTimeoutSec: Bound{Mode: ModeInherit, Value: Int(30)}, MaxTurns: Inherit(), MaxTokens: Inherit(), Source: SourceRoleMeta}, false},
		{"非法 mode", &Contract{SchemaVersion: 1, WallTimeoutSec: Bound{Mode: "none"}, MaxTurns: Inherit(), MaxTokens: Inherit(), Source: SourceRoleMeta}, false},
		{"未知 schemaVersion", &Contract{SchemaVersion: 2, WallTimeoutSec: Inherit(), MaxTurns: Inherit(), MaxTokens: Inherit(), Source: SourceRoleMeta}, false},
		{"schemaVersion 缺省为 0 拒绝", &Contract{WallTimeoutSec: Inherit(), MaxTurns: Inherit(), MaxTokens: Inherit(), Source: SourceRoleMeta}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.c.Validate()
			if tc.ok && err != nil {
				t.Fatalf("期望通过却报错: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("期望报错却通过")
			}
		})
	}
	// 内部 NormalizeAndValidate 强制剥除 inherit/unlimited 上的 value
	n, err := NormalizeAndValidate(&Contract{MaxTurns: Bound{Mode: ModeUnlimited, Value: Int(40)}})
	if err != nil || n.MaxTurns.Value != nil || n.SchemaVersion != 1 {
		t.Fatalf("NormalizeAndValidate 剥除失败: %+v err=%v", n, err)
	}
}

func TestLegacyFromIntsZeroIsInheritNotUnlimited(t *testing.T) {
	c, err := LegacyFromInts(0, 0, 0, SourceSessionConfig)
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxTurns.Mode != ModeInherit || c.WallTimeoutSec.Mode != ModeInherit || c.MaxTokens.Mode != ModeInherit {
		t.Fatalf("旧平铺 0 必须投影为 inherit: %+v", c)
	}
	c2, err := LegacyFromInts(60, 1200, 2048, SourceAPIRequest)
	if err != nil {
		t.Fatal(err)
	}
	if c2.MaxTurns.Mode != ModeBounded || *c2.MaxTurns.Value != 60 || c2.LegacyMaxTurns() != 60 || c2.LegacyTimeoutSec() != 1200 {
		t.Fatalf("正整数应投影 bounded: %+v", c2)
	}
	c0, _ := LegacyFromInts(0, 0, 0, "")
	if c0.MaxTurns.Mode == ModeUnlimited {
		t.Fatal("不应在关闭 maxTurnsUnlimited 时产生 unlimited")
	}
	c3, err := LegacyFromIntsWithUnlimited(0, 600, 0, true, SourceRoleMeta)
	if err != nil || c3.MaxTurns.Mode != ModeUnlimited {
		t.Fatalf("maxTurnsUnlimited=true 时 0 应为 unlimited: %+v %v", c3, err)
	}
	if _, err := LegacyFromInts(-1, 100, 0, ""); err == nil {
		t.Fatal("负数 maxTurns 必须报错")
	}
	if _, err := LegacyFromInts(10, -5, 0, ""); err == nil {
		t.Fatal("负数 timeoutSec 必须报错")
	}
}

func TestMergePriorityFieldLevelIndependentInheritance(t *testing.T) {
	// 顶层只覆盖 wallTimeoutSec=3600，maxTurns inherit → maxTurns 继续取角色层 unlimited
	top := &Contract{SchemaVersion: 1, WallTimeoutSec: Bounded(3600), MaxTurns: Inherit(), MaxTokens: Inherit(), Source: SourceAPIRequest}
	role := &Contract{SchemaVersion: 1, WallTimeoutSec: Bounded(1800), MaxTurns: Unlimited(), MaxTokens: Bounded(50000), Source: SourceRoleMeta, SourceDetail: "analyst"}
	plat := &Contract{SchemaVersion: 1, WallTimeoutSec: Bounded(600), MaxTurns: Bounded(40), MaxTokens: Bounded(8192), Source: SourcePlatformDefault}
	m, err := MergePriority(top, role, plat)
	if err != nil {
		t.Fatal(err)
	}
	if m.WallTimeoutSec.Value == nil || *m.WallTimeoutSec.Value != 3600 {
		t.Fatalf("wallTimeoutSec 应取顶层 3600: %+v", m.WallTimeoutSec)
	}
	if m.MaxTurns.Mode != ModeUnlimited {
		t.Fatalf("maxTurns 应字段级继承角色层 unlimited: %+v", m.MaxTurns)
	}
	if m.MaxTokens.Value == nil || *m.MaxTokens.Value != 50000 {
		t.Fatalf("maxTokens 应取角色层 50000: %+v", m.MaxTokens)
	}
	eff := m.Effective
	if eff == nil || eff.WallTimeoutSec == nil || *eff.WallTimeoutSec != 3600 || eff.MaxTurns != nil {
		t.Fatalf("Effective 冻结值不符（unlimited 应为 nil）: %+v", eff)
	}
	if m.Source != SourceAPIRequest {
		t.Fatalf("source 记录首个贡献字段的来源，got %s", m.Source)
	}
	if m.ResolvedAt == "" {
		t.Fatal("resolvedAt 应填充")
	}
	// 修改合并结果不污染原层指针
	*m.WallTimeoutSec.Value = 999
	if *top.WallTimeoutSec.Value != 3600 {
		t.Fatal("MergePriority 应深拷贝 Value 指针")
	}
}

func TestTimeoutCauseContextAndFormat(t *testing.T) {
	parent := context.Background()
	ctx, cancel := context.WithTimeoutCause(parent, 20*time.Millisecond, &TimeoutCause{Kind: TimeoutKindTurn, LimitSec: 1800, Source: "schedule"})
	defer cancel()
	<-ctx.Done()
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) || ctx.Err() != context.DeadlineExceeded {
		t.Fatalf("WithTimeoutCause 到期后 ctx.Err() 必须保持 context.DeadlineExceeded，got %v", ctx.Err())
	}
	cause := context.Cause(ctx)
	var tc *TimeoutCause
	if !errors.As(cause, &tc) || tc.Source != "schedule" {
		t.Fatalf("context.Cause 未取回 *TimeoutCause: %T %v", cause, cause)
	}
	eff := &Effective{WallTimeoutSec: Int64(1800)}
	got := FormatBudgetError(eff, cause)
	want := "turn_timeout:1800s(source=schedule)"
	if got != want {
		t.Fatalf("FormatBudgetError=%q want %q", got, want)
	}
	wallCtx, cancelWall := context.WithTimeoutCause(parent, 5*time.Millisecond, &TimeoutCause{Kind: TimeoutKindWall, LimitSec: 0.3, Source: "review_budget"})
	defer cancelWall()
	<-wallCtx.Done()
	wallErr := FormatBudgetError(nil, context.Cause(wallCtx))
	if wallErr != "wall_timeout:300ms(scope=review_budget)" {
		t.Fatalf("wall_timeout 格式化不符: %q", wallErr)
	}
}

func TestEffectiveBudgetTextAndFlag(t *testing.T) {
	t.Setenv("BUDGET_CONTRACT_V1", "")
	if Enabled() {
		t.Fatal("BUDGET_CONTRACT_V1 默认必须 false")
	}
	t.Setenv("BUDGET_CONTRACT_V1", "true")
	if !Enabled() {
		t.Fatal("BUDGET_CONTRACT_V1=true 应为 true")
	}
	t.Setenv("BUDGET_CONTRACT_V1", "1")
	if !Enabled() {
		t.Fatal("BUDGET_CONTRACT_V1=1 应为 true")
	}
	u := New(SourceRoleMeta)
	u.MaxTurns = Unlimited()
	u.WallTimeoutSec = Bounded(1800)
	if txt := EffectiveBudgetText(u); !strings.Contains(txt, "不设固定上限") || !strings.Contains(txt, "1800") {
		t.Fatalf("unlimited 文案错误: %s", txt)
	}
	b := New(SourceRoleMeta)
	b.MaxTurns = Bounded(60)
	txt := EffectiveBudgetText(b)
	if !strings.Contains(txt, "60 轮") || strings.Contains(txt, "不设固定上限") {
		t.Fatalf("bounded 文案错误: %s", txt)
	}
}
