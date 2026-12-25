package engine

import (
	"context"
	"testing"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/termreason"
)

func TestResolveTurnLimitsLegacyUnchanged(t *testing.T) {
	t.Setenv("BUDGET_CONTRACT_V1", "false")
	cases := []struct {
		cfgTurns, cfgTok, ovTurns, ovTok, wantTurns, wantTok int
	}{
		{40, 16384, 0, 0, 40, 16384},
		{40, 16384, 25, 4096, 25, 4096},
		{40, 16384, -1, -5, 40, 16384},
		{0, 0, 0, 0, 0, 0},
	}
	for _, c := range cases {
		mt, mk := resolveTurnLimits(c.cfgTurns, c.cfgTok, RunOverrides{MaxTurns: c.ovTurns, MaxTokens: c.ovTok})
		if mt != c.wantTurns || mk != c.wantTok {
			t.Fatalf("旧逻辑回归: got (%d,%d) want (%d,%d)", mt, mk, c.wantTurns, c.wantTok)
		}
	}
}

func TestResolveTurnLimitsExplicitPointers(t *testing.T) {
	t.Setenv("BUDGET_CONTRACT_V1", "false")
	zero, sixty, tok0 := 0, 60, 0
	// 显式 ptr(0) → 强制无限 0，即使 Config.MaxTurns=40 或 25 也不生效
	mt, mk := resolveTurnLimits(40, 16384, RunOverrides{MaxTurns: 30, MaxTurnsOverride: &zero, MaxTokensOverride: &tok0})
	if mt != 0 || mk != 0 {
		t.Fatalf("显式 ptr(0) 应为无限 0: got (%d,%d)", mt, mk)
	}
	// 显式 ptr(N) 优先于旧 ov.MaxTurns 与 Config
	mt, _ = resolveTurnLimits(40, 16384, RunOverrides{MaxTurns: 25, MaxTurnsOverride: &sixty})
	if mt != 60 {
		t.Fatalf("MaxTurnsOverride 应优先: got %d want 60", mt)
	}
	// 指针 override 经 WithRunOverrides 透传时不得被 IsZero() 丢弃（runoverrides.go 已知陷阱护栏）
	ctx := WithRunOverrides(context.Background(), RunOverrides{MaxTurnsOverride: &zero})
	got, ok := RunOverridesFromContext(ctx)
	if !ok || got.MaxTurnsOverride == nil || *got.MaxTurnsOverride != 0 {
		t.Fatalf("仅含 MaxTurnsOverride=ptr(0) 的 RunOverrides 被错误丢弃: ok=%v", ok)
	}
}

func TestResolveTurnLimitsBudgetFlagGate(t *testing.T) {
	bc := &budget.Contract{SchemaVersion: 1, WallTimeoutSec: budget.Inherit(), MaxTurns: budget.Unlimited(), MaxTokens: budget.Bounded(4096), Source: budget.SourceAPIRequest}
	// flag=false（默认）严格忽略 ov.Budget
	t.Setenv("BUDGET_CONTRACT_V1", "false")
	mt, mk := resolveTurnLimits(40, 16384, RunOverrides{Budget: bc})
	if mt != 40 || mk != 16384 {
		t.Fatalf("flag=false 时 Budget 必须完全忽略，got (%d,%d)", mt, mk)
	}
	// flag=true 时 unlimited → 0、bounded → value
	t.Setenv("BUDGET_CONTRACT_V1", "true")
	mt, mk = resolveTurnLimits(40, 16384, RunOverrides{Budget: bc})
	if mt != 0 || mk != 4096 {
		t.Fatalf("flag=true 时 unlimited/bounded 解析错误: got (%d,%d) want (0,4096)", mt, mk)
	}
	// inherit 不覆盖已解析 override（如显式 MaxTurnsOverride=55）
	t.Setenv("BUDGET_CONTRACT_V1", "1")
	fiftyFive := 55
	bInherit := budget.New(budget.SourceAPIRequest)
	mt, _ = resolveTurnLimits(40, 16384, RunOverrides{MaxTurnsOverride: &fiftyFive, Budget: bInherit})
	if mt != 55 {
		t.Fatalf("inherit 应保留上游已解析 override 55，got %d", mt)
	}
	// bounded 优先级：显式回合 budget 高于旧 Config.MaxTurns
	bBounded := budget.New(budget.SourceAPIRequest)
	bBounded.MaxTurns = budget.Bounded(75)
	mt, _ = resolveTurnLimits(40, 16384, RunOverrides{Budget: bBounded})
	if mt != 75 {
		t.Fatalf("flag=1 时 bounded(75) 应生效，got %d", mt)
	}
	// 确认 termreason/budget 与 engine 组合编译连通
	_ = termreason.FromContext(context.Background())
}

func TestBudgetContractV1EnabledValues(t *testing.T) {
	for _, tc := range []struct {
		val  string
		want bool
	}{{"", false}, {"false", false}, {"0", false}, {"TRUE", false}, {"true", true}, {"1", true}} {
		t.Setenv("BUDGET_CONTRACT_V1", tc.val)
		if got := budgetContractV1Enabled(); got != tc.want {
			t.Fatalf("BUDGET_CONTRACT_V1=%q got %v want %v", tc.val, got, tc.want)
		}
	}
}
