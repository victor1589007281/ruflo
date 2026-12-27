package contextasm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestAssembleNoTrimIsByteIdentical(t *testing.T) {
	prompt := "COMMON guidance\n<task>audit overview</task>\n<evidence>a.go:1</evidence>\n"
	out, st := Assemble(prompt, Options{SpillDir: t.TempDir()})
	if out != prompt {
		t.Fatalf("prompt changed without trimming:\n%q\n%q", prompt, out)
	}
	if st.Trimmed || st.SpillPath != "" || st.OriginalBytes != len(prompt) {
		t.Fatalf("unexpected stats: %+v", st)
	}
}

func TestAssembleSectionCapKeepsTagsAndSpills(t *testing.T) {
	full := strings.Repeat("证据内容 row ", 2000)
	prompt := "STATIC PREFIX\n<task>audit this page</task>\n<evidence>" + full + "</evidence>\n<handoff>done</handoff>\nTAIL"
	dir := t.TempDir()
	out, st := Assemble(prompt, Options{SpillDir: dir, EvidenceBytes: 600})
	if !st.Trimmed || st.SpillPath == "" {
		t.Fatalf("expected trim + spill: %+v", st)
	}
	if !strings.Contains(out, "<task>audit this page</task>") {
		t.Fatalf("task section lost: %s", out)
	}
	if !strings.Contains(out, "<evidence>") || !strings.Contains(out, "</evidence>") {
		t.Fatalf("evidence tags lost")
	}
	if !strings.Contains(out, trimMarker) {
		t.Fatalf("expected truncation marker")
	}
	if !strings.HasPrefix(out, "<!-- context-assembler:") {
		t.Fatalf("expected spill header: %q", out[:80])
	}
	if !utf8.ValidString(out) {
		t.Fatalf("output is not valid UTF-8")
	}
	// Evidence section content stays within its cap (marker/tags excluded by construction).
	for _, sec := range st.Sections {
		if sec.Name == "evidence" && sec.OutputBytes > 600 {
			t.Fatalf("evidence output %d exceeds cap 600", sec.OutputBytes)
		}
	}
	spilled, err := os.ReadFile(st.SpillPath)
	if err != nil {
		t.Fatalf("read spill: %v", err)
	}
	if string(spilled) != prompt {
		t.Fatalf("spill does not equal original prompt")
	}
	info, err := os.Stat(st.SpillPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("spill mode = %o, want 600", info.Mode().Perm())
	}
}

func TestAssemblePreservesSchemaAndRetrySuffix(t *testing.T) {
	body := strings.Repeat("x", 5000)
	suffix := "\n\n---\nIMPORTANT: Return your final answer as a single JSON value conforming to this JSON Schema.\n{\"type\":\"object\"}" +
		"\n\nYour previous response was rejected: bad json\nReturn ONLY a corrected JSON value matching the schema."
	out, st := Assemble("<task>t</task><files>"+body+"</files>"+suffix, Options{SpillDir: t.TempDir(), FilesBytes: 100})
	if !strings.HasSuffix(out, suffix) {
		t.Fatalf("schema/retry suffix was modified")
	}
	if st.ProtectedBytes != len(suffix) {
		t.Fatalf("protected bytes = %d, want %d", st.ProtectedBytes, len(suffix))
	}
}

func TestAssembleTotalBudgetAndDeterminism(t *testing.T) {
	prompt := "GUIDE\n<task>" + strings.Repeat("task ", 400) + "</task>\n<facts>" + strings.Repeat("fact ", 800) +
		"</facts>\n<evidence>" + strings.Repeat("ev ", 800) + "</evidence>\n<files>" + strings.Repeat("file ", 1200) +
		"</files>\n<handoff>" + strings.Repeat("hand ", 400) + "</handoff>"
	dir := t.TempDir()
	opts := Options{SpillDir: dir, TotalBudgetBytes: 2000}
	out1, st1 := Assemble(prompt, opts)
	out2, st2 := Assemble(prompt, opts)
	if out1 != out2 || st1.SpillPath != st2.SpillPath {
		t.Fatalf("assembler is not deterministic")
	}
	if !st1.Trimmed {
		t.Fatalf("expected trim: %+v", st1)
	}
	if len(out1) > 2000 {
		t.Fatalf("head output too large: %d > 2000", len(out1))
	}
	if !utf8.ValidString(out1) {
		t.Fatalf("invalid UTF-8")
	}
	// Priority: files trimmed most aggressively, task preserved reasonably.
	for _, sec := range st1.Sections {
		if sec.Name == "task" && sec.OutputBytes == 0 {
			t.Fatalf("task section should be preserved before lower priority sections: %+v", st1.Sections)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.Base(st1.SpillPath))); err != nil {
		t.Fatalf("spill file missing: %v", err)
	}
}

func TestRunStatsAggregate(t *testing.T) {
	var run RunStats
	run.Add(&Stats{OriginalBytes: 100, OutputBytes: 80, Trimmed: true, TrimmedBytes: 20, SpillPath: "a", Sections: []SectionStat{{Name: "files", OriginalBytes: 100, OutputBytes: 80, Trimmed: true}}})
	run.Add(&Stats{OriginalBytes: 50, OutputBytes: 50, Sections: []SectionStat{{Name: "files", OriginalBytes: 50, OutputBytes: 50}}})
	snap := run.Snapshot()
	if snap.Agents != 2 || snap.TrimmedAgents != 1 || snap.Spills != 1 || snap.TrimmedBytes != 20 {
		t.Fatalf("bad aggregate: %+v", snap)
	}
	if snap.Sections["files"].OriginalBytes != 150 || snap.Sections["files"].TrimmedAgents != 1 {
		t.Fatalf("bad section aggregate: %+v", snap.Sections)
	}
}
