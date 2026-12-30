package main

import "testing"

func TestEffectiveCLIDisablePlanNext(t *testing.T) {
	cases := []struct {
		name  string
		flag  bool
		allow map[string]bool
		want  bool
	}{
		{"未设白名单默认保持EDG开启", false, nil, false},
		{"显式--no-plan-next", true, nil, true},
		{"白名单不含plan_next则关闭入口", false, map[string]bool{"Read": true, "Bash": true}, true},
		{"白名单显式包含plan_next则保留", false, map[string]bool{"Read": true, "plan_next": true}, false},
		{"空集fail-closed也关闭入口", false, map[string]bool{}, true},
	}
	for _, tc := range cases {
		got := effectiveCLIDisablePlanNext(tc.flag, tc.allow)
		if got != tc.want {
			t.Errorf("%s: effectiveCLIDisablePlanNext(%v, %v) = %v, want %v", tc.name, tc.flag, tc.allow, got, tc.want)
		}
	}
}
