package degeneration

import (
	"strings"
	"testing"
)

// TestRepeatedCharsRejectsPrefixedList pins the 0.95 threshold: a list whose
// lines share a prefix reaches ~0.905 at period 2, which must not be enough.
func TestRepeatedCharsRejectsPrefixedList(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 80; i++ {
		b.WriteString("item ")
		b.WriteString(strings.Repeat("x", i+1))
		b.WriteByte('\n')
	}
	if repeatedChars([]rune(b.String())) {
		t.Fatal("prefixed list was classified as a character cycle")
	}
}
