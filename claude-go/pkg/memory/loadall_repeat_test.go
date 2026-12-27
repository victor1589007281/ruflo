package memory

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAllIsRepeatableAcrossCalls(t *testing.T) {
	cwd := t.TempDir()
	claudeMD := filepath.Join(cwd, "CLAUDE.md")
	if err := os.WriteFile(claudeMD, []byte("project instructions for repeat test\n"), 0o644); err != nil {
		t.Fatalf("write CLAUDE.md: %v", err)
	}

	l := NewLoader(cwd)
	first := l.LoadAll()
	second := l.LoadAll()
	if len(first) == 0 || len(second) == 0 {
		t.Fatalf("LoadAll returned empty: first=%d second=%d", len(first), len(second))
	}

	countFirst := 0
	for _, f := range first {
		if f.Path == claudeMD {
			countFirst++
		}
	}
	countSecond := 0
	for _, f := range second {
		if f.Path == claudeMD {
			countSecond++
		}
	}
	if countFirst != 1 || countSecond != 1 {
		t.Fatalf("CLAUDE.md should load exactly once per call: first=%d second=%d", countFirst, countSecond)
	}
	if len(first) != len(second) {
		t.Fatalf("LoadAll changed across calls: first=%d second=%d", len(first), len(second))
	}
}
