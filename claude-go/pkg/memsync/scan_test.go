package memsync

import (
	"os"
	"path/filepath"
	"testing"
)

func writeMemory(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

func TestStableIDs(t *testing.T) {
	path := "/tmp/memsync-test/memory/a.md"
	content := "---\nname: a\ndescription: d\n---\nbody\n"

	id1 := StableID(path)
	id2 := StableID(path)
	if id1 != id2 {
		t.Fatalf("id not stable: %q vs %q", id1, id2)
	}
	if len(id1) != len("mem_")+16 || id1[:4] != "mem_" {
		t.Fatalf("id shape = %q", id1)
	}
	if other := StableID("/tmp/memsync-test/memory/b.md"); other == id1 {
		t.Fatalf("different paths share id %q", id1)
	}

	w1 := DeriveWriteID(path, content)
	w2 := DeriveWriteID(path, content)
	if w1 != w2 {
		t.Fatalf("write id not stable: %q vs %q", w1, w2)
	}
	if len(w1) != len("wm_")+32 || w1[:3] != "wm_" {
		t.Fatalf("write id shape = %q", w1)
	}
	if changed := DeriveWriteID(path, content+"more"); changed == w1 {
		t.Fatal("content change must change write id")
	}
	if other := DeriveWriteID(path+"x", content); other == w1 {
		t.Fatal("path change must change write id")
	}
}

func TestDiscoverExcludesIndexAndDedupes(t *testing.T) {
	dir := t.TempDir()
	memDir := filepath.Join(dir, "projects", "p1", "memory")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMemory(t, memDir, "MEMORY.md", "- index only\n")
	a := writeMemory(t, memDir, "a.md", "---\nname: a\n---\nbody\n")
	b := writeMemory(t, memDir, "b.md", "---\nname: b\n---\nbody\n")

	pattern := filepath.Join(dir, "projects", "*", "memory", "*.md")
	paths, err := Discover([]string{pattern, pattern})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(paths) != 2 {
		t.Fatalf("paths = %#v, want 2", paths)
	}
	if paths[0] != a || paths[1] != b {
		t.Errorf("paths not sorted canonical: %#v", paths)
	}
}

func TestExpandPatternHome(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home dir")
	}
	if got := ExpandPattern("~/x"); got != filepath.Join(home, "x") {
		t.Errorf("ExpandPattern = %q", got)
	}
}
