package agent

import (
	"strings"
	"testing"
)

func TestTruncateMiddleRunes(t *testing.T) {
	short := "短目标"
	if got, ok := truncateMiddleRunes(short, 100); ok || got != short {
		t.Fatalf("short string changed: %q ok=%v", got, ok)
	}

	// 头部 A、尾部 B，截断后头尾都要保住，总长不超过预算。
	long := strings.Repeat("A", 4000) + strings.Repeat("B", 4000)
	got, ok := truncateMiddleRunes(long, 1000)
	if !ok {
		t.Fatal("long string should be truncated")
	}
	if n := len([]rune(got)); n > 1000 {
		t.Errorf("truncated runes=%d, want <=1000", n)
	}
	if !strings.HasPrefix(got, "A") || !strings.HasSuffix(got, "B") {
		t.Errorf("head/tail not preserved: head=%q tail=%q", got[:5], got[len(got)-5:])
	}
	if !strings.Contains(got, "truncated") {
		t.Errorf("missing truncation marker: %q", got[maxInt(0, len(got)-60):])
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
