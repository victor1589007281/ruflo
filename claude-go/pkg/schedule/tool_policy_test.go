package schedule

import (
	"strings"
	"testing"
)

func TestNormalizePolicyToolFields(t *testing.T) {
	pol, err := normalizePolicyChecked(Policy{
		ExecutorType: "claude_native",
		ToolProfile:  " research ",
		AllowedTools: []string{" WebSearch ", "WebFetch", "WebSearch", "", "Read"},
		TimeoutSec:   60,
	}, "bot_dispatch")
	if err != nil {
		t.Fatalf("normalizePolicyChecked: %v", err)
	}
	if pol.ToolProfile != "research" {
		t.Fatalf("ToolProfile = %q, want research", pol.ToolProfile)
	}
	if len(pol.AllowedTools) != 3 || pol.AllowedTools[0] != "WebSearch" || pol.AllowedTools[1] != "WebFetch" || pol.AllowedTools[2] != "Read" {
		t.Fatalf("AllowedTools = %#v", pol.AllowedTools)
	}

	if _, err := normalizePolicyChecked(Policy{ToolProfile: "bogus"}, "bot_dispatch"); err == nil || !strings.Contains(err.Error(), "invalid toolProfile") {
		t.Fatalf("invalid toolProfile err = %v", err)
	}

	if !hasNonEmptyPolicy(Policy{ToolProfile: "research"}) {
		t.Fatal("toolProfile-only policy must be non-empty for patch semantics")
	}
	if !hasNonEmptyPolicy(Policy{AllowedTools: []string{"WebFetch"}}) {
		t.Fatal("allowedTools-only policy must be non-empty for patch semantics")
	}
}
