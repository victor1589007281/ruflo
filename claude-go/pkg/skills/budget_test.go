package skills

import (
	"fmt"
	"strings"
	"testing"
)

func TestShortListingBudgetRunes(t *testing.T) {
	if got := ShortListingBudgetRunes(0); got != shortListingDescBudget {
		t.Fatalf("unknown window budget = %d", got)
	}
	if got := ShortListingBudgetRunes(100000); got != 100000*2/100*4 {
		t.Fatalf("100k window budget = %d", got)
	}
	if got := ShortListingBudgetRunes(1000000); got != 5000*4 {
		t.Fatalf("cap budget = %d, want 20000", got)
	}
	if got := ShortListingBudgetRunes(32000); got < shortListingDescBudget {
		t.Fatalf("small window budget shrank below fallback: %d", got)
	}
}

func TestFormatShortListingDynamicBudgetMoreDescription(t *testing.T) {
	reg := NewRegistry()
	for i := 0; i < 40; i++ {
		reg.Register(&Skill{
			Name:        fmt.Sprintf("skill-%02d", i),
			Description: strings.Repeat("desc ", 60),
		})
	}
	small := reg.FormatShortListingWithBudget(0, 32000)
	large := reg.FormatShortListingWithBudget(0, 1000000)
	if len([]rune(large)) <= len([]rune(small)) {
		t.Fatalf("large window listing not larger: small=%d large=%d", len([]rune(small)), len([]rune(large)))
	}
	// All names remain listed in both.
	for i := 0; i < 40; i++ {
		name := fmt.Sprintf("skill-%02d", i)
		if !strings.Contains(small, "- "+name) || !strings.Contains(large, "- "+name) {
			t.Fatalf("name %s missing", name)
		}
	}
}
