package budget

import "testing"

func TestFromLegacyIntCompatOverCapAndZero(t *testing.T) {
	if b := FromLegacyIntCompat(0, "maxTurns"); b.Mode != ModeInherit || b.Value != nil {
		t.Fatalf("0 must map to inherit: %+v", b)
	}
	for _, v := range []int{80, 10000, 1000000} {
		b := FromLegacyIntCompat(v, "maxTurns")
		if b.Mode != ModeBounded || b.Value == nil || *b.Value != v {
			t.Fatalf("positive legacy %d must stay bounded %d (never unlimited): %+v", v, v, b)
		}
	}

	// 负数在旧平铺转换入口显式报错，绝不静默映射成 inherit/unlimited。
	for _, tc := range [][3]int{{-1, 0, 0}, {0, -1, 0}, {0, 0, -1}, {-100, -2, -3}} {
		if _, err := LegacyFromInts(tc[0], tc[1], tc[2], SourceSchedulePolicy); err == nil {
			t.Fatalf("LegacyFromInts(%v) must reject negative values", tc)
		}
		if _, err := LegacyFromIntsWithUnlimited(tc[0], tc[1], tc[2], false, SourceSchedulePolicy); err == nil {
			t.Fatalf("LegacyFromIntsWithUnlimited(%v) must reject negative values", tc)
		}
	}

	// 旧平铺 1000000 通过 LegacyFromIntsWithUnlimited 生成 Bounded(1000000)。
	c, err := LegacyFromIntsWithUnlimited(1000000, 0, 0, false, SourceSchedulePolicy)
	if err != nil {
		t.Fatalf("LegacyFromIntsWithUnlimited(1000000): %v", err)
	}
	if c.MaxTurns.Mode != ModeBounded || c.MaxTurns.Value == nil || *c.MaxTurns.Value != 1000000 {
		t.Fatalf("expected bounded 1000000, got %+v", c.MaxTurns)
	}
}

func TestSanitizeLegacyContractOverCapAndStrictValidate(t *testing.T) {
	in := New(SourceSchedulePolicy)
	in.MaxTurns = Bounded(1000000)
	in.MaxTokens = Bounded(200000000) // > MaxMaxTokens (100000000)
	in.WallTimeoutSec = Bounded(0)    // bounded<=0 -> inherit
	out := SanitizeLegacyContract(in)
	if out.MaxTurns.Mode != ModeBounded || out.MaxTurns.Value == nil || *out.MaxTurns.Value != 1000000 {
		t.Fatalf("SanitizeLegacyContract must keep over-cap maxTurns bounded: %+v", out.MaxTurns)
	}
	if out.MaxTokens.Mode != ModeBounded || out.MaxTokens.Value == nil || *out.MaxTokens.Value != 200000000 {
		t.Fatalf("SanitizeLegacyContract must keep over-cap maxTokens bounded: %+v", out.MaxTokens)
	}
	if out.WallTimeoutSec.Mode != ModeInherit || out.WallTimeoutSec.Value != nil {
		t.Fatalf("bounded 0 wallTimeoutSec should normalize to inherit: %+v", out.WallTimeoutSec)
	}
	// 入参不被修改
	if in.MaxTurns.Value == nil || *in.MaxTurns.Value != 1000000 || in.WallTimeoutSec.Mode != ModeBounded {
		t.Fatalf("SanitizeLegacyContract mutated input: %+v", in)
	}
	// 兼容层校验放行旧超上限 bounded（供落盘状态/内部合并使用）
	if err := ValidateLegacyContract(out); err != nil {
		t.Fatalf("ValidateLegacyContract must accept sanitized over-cap bounded: %v", err)
	}
	merged, err := MergePriorityLegacy(out)
	if err != nil || merged.MaxTurns.Value == nil || *merged.MaxTurns.Value != 1000000 {
		t.Fatalf("MergePriorityLegacy over-cap failed: %+v err=%v", merged, err)
	}

	// 显式 unlimited 保持 unlimited，绝不退回 bounded 或 inherit。
	unlim := SanitizeLegacyContract(&Contract{MaxTurns: Unlimited(), MaxTokens: Unlimited()})
	if unlim.MaxTurns.Mode != ModeUnlimited || unlim.MaxTokens.Mode != ModeUnlimited {
		t.Fatalf("explicit unlimited must stay unlimited: %+v", unlim)
	}

	// 严格 Validate 保持新契约上界：bounded:100000 > MaxMaxTurns(10000) 仍被拒绝。
	strict := New(SourceAPIRequest)
	strict.MaxTurns = Bounded(100000)
	if err := Validate(strict); err == nil {
		t.Fatalf("strict Validate must reject bounded maxTurns=100000 (> %d)", MaxMaxTurns)
	}
}
