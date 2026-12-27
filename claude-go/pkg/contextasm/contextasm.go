// Package contextasm implements the forced pre-call Context Assembler for
// Dynamic Workflow subagents. It enforces per-section and total byte budgets
// on tagged prompt sections (<task>, <evidence>, <facts>, <handoff>, <files>),
// preserves the dynamic-workflow schema/retry suffix verbatim, and spills the
// full original prompt to a deterministic content-addressed artifact so the
// trimmed bytes remain recoverable by the agent.
package contextasm

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

const (
	// DefaultTotalBudgetBytes is the default cap for the prompt head (all
	// content before the protected schema/retry suffix), including the spill
	// header when trimming occurs.
	DefaultTotalBudgetBytes = 24576
	DefaultTaskBytes        = 4096
	DefaultEvidenceBytes    = 3072
	DefaultFactsBytes       = 4096
	DefaultHandoffBytes     = 5120
	DefaultFilesBytes       = 8192

	defaultSpillDir = ".claude-go/artifacts/prompts"
	trimMarker      = "\n…[context assembler trimmed]…\n"
	schemaMarker    = "\n\n---\nIMPORTANT: Return your final answer as a single JSON value conforming to this JSON Schema."
	retryMarker     = "\n\nYour previous response was rejected: "
)

// sectionOrder is also the order used when the total budget forces further
// trimming: files first, then evidence/facts/handoff, task last.
var sectionOrder = []string{"files", "evidence", "facts", "handoff", "task"}

// Options controls the assembler budgets and spill location.
type Options struct {
	TotalBudgetBytes int
	TaskBytes        int
	EvidenceBytes    int
	FactsBytes       int
	HandoffBytes     int
	FilesBytes       int
	SpillDir         string
}

func (o Options) normalized() Options {
	if o.TotalBudgetBytes <= 0 {
		o.TotalBudgetBytes = DefaultTotalBudgetBytes
	}
	if o.TaskBytes <= 0 {
		o.TaskBytes = DefaultTaskBytes
	}
	if o.EvidenceBytes <= 0 {
		o.EvidenceBytes = DefaultEvidenceBytes
	}
	if o.FactsBytes <= 0 {
		o.FactsBytes = DefaultFactsBytes
	}
	if o.HandoffBytes <= 0 {
		o.HandoffBytes = DefaultHandoffBytes
	}
	if o.FilesBytes <= 0 {
		o.FilesBytes = DefaultFilesBytes
	}
	if strings.TrimSpace(o.SpillDir) == "" {
		o.SpillDir = defaultSpillDir
	}
	return o
}

func (o Options) budgetFor(name string) int {
	switch name {
	case "task":
		return o.TaskBytes
	case "evidence":
		return o.EvidenceBytes
	case "facts":
		return o.FactsBytes
	case "handoff":
		return o.HandoffBytes
	case "files":
		return o.FilesBytes
	}
	return 0
}

// SectionStat reports the before/after size of one tagged section.
type SectionStat struct {
	Name          string `json:"name"`
	OriginalBytes int    `json:"originalBytes"`
	OutputBytes   int    `json:"outputBytes"`
	Trimmed       bool   `json:"trimmed,omitempty"`
}

// Stats describes one assembler invocation.
type Stats struct {
	OriginalBytes  int           `json:"originalBytes"`
	HeadBytes      int           `json:"headBytes"`
	OutputBytes    int           `json:"outputBytes"`
	ProtectedBytes int           `json:"protectedBytes,omitempty"`
	Trimmed        bool          `json:"trimmed,omitempty"`
	TrimmedBytes   int           `json:"trimmedBytes,omitempty"`
	SpillPath      string        `json:"spillPath,omitempty"`
	SpillError     string        `json:"spillError,omitempty"`
	Sections       []SectionStat `json:"sections,omitempty"`
}

// SectionTotals aggregates one section across a workflow run.
type SectionTotals struct {
	OriginalBytes int `json:"originalBytes,omitempty"`
	OutputBytes   int `json:"outputBytes,omitempty"`
	TrimmedAgents int `json:"trimmedAgents,omitempty"`
}

// RunStats aggregates assembler observations across a workflow run.
type RunStats struct {
	Agents        int                      `json:"agents,omitempty"`
	OriginalBytes int                      `json:"originalBytes,omitempty"`
	OutputBytes   int                      `json:"outputBytes,omitempty"`
	TrimmedAgents int                      `json:"trimmedAgents,omitempty"`
	TrimmedBytes  int                      `json:"trimmedBytes,omitempty"`
	Spills        int                      `json:"spills,omitempty"`
	Sections      map[string]SectionTotals `json:"sections,omitempty"`

	mu sync.Mutex `json:"-"`
}

// Add merges one invocation's stats into the run aggregate.
func (r *RunStats) Add(s *Stats) {
	if r == nil || s == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Agents++
	r.OriginalBytes += s.OriginalBytes
	r.OutputBytes += s.OutputBytes
	if s.Trimmed {
		r.TrimmedAgents++
	}
	if s.TrimmedBytes > 0 {
		r.TrimmedBytes += s.TrimmedBytes
	}
	if s.SpillPath != "" && s.SpillError == "" {
		r.Spills++
	}
	if r.Sections == nil {
		r.Sections = make(map[string]SectionTotals, len(s.Sections))
	}
	for _, sec := range s.Sections {
		t := r.Sections[sec.Name]
		t.OriginalBytes += sec.OriginalBytes
		t.OutputBytes += sec.OutputBytes
		if sec.Trimmed {
			t.TrimmedAgents++
		}
		r.Sections[sec.Name] = t
	}
}

// Snapshot returns a copy safe to marshal concurrently.
func (r *RunStats) Snapshot() RunStats {
	if r == nil {
		return RunStats{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := *r
	if len(r.Sections) > 0 {
		out.Sections = make(map[string]SectionTotals, len(r.Sections))
		for k, v := range r.Sections {
			out.Sections[k] = v
		}
	}
	return out
}

type rawSection struct {
	openStart  int
	openEnd    int
	closeStart int
	closeEnd   int
	name       string
	content    string
}

var openTagRe = regexp.MustCompile(`<(task|evidence|facts|handoff|files)(?:\s[^>]*)?>`)

// splitProtected splits a prompt into controllable head and protected
// dynamic-workflow instruction suffix (JSON schema + validation retry text).
func splitProtected(prompt string) (head, suffix string) {
	idx := -1
	for _, marker := range []string{schemaMarker, retryMarker} {
		if i := strings.Index(prompt, marker); i >= 0 && (idx < 0 || i < idx) {
			idx = i
		}
	}
	if idx < 0 {
		return prompt, ""
	}
	return prompt[:idx], prompt[idx:]
}

// parseSections finds tagged sections in order. Unmatched open tags are
// ignored and preserved as ordinary text.
func parseSections(head string) []rawSection {
	locs := openTagRe.FindAllStringSubmatchIndex(head, -1)
	if len(locs) == 0 {
		return nil
	}
	out := make([]rawSection, 0, len(locs))
	cursor := 0
	for _, loc := range locs {
		if loc[0] < cursor {
			continue
		}
		name := head[loc[2]:loc[3]]
		closeTag := "</" + name + ">"
		closeRel := strings.Index(head[loc[1]:], closeTag)
		if closeRel < 0 {
			continue
		}
		closeStart := loc[1] + closeRel
		out = append(out, rawSection{
			openStart:  loc[0],
			openEnd:    loc[1],
			closeStart: closeStart,
			closeEnd:   closeStart + len(closeTag),
			name:       name,
			content:    head[loc[1]:closeStart],
		})
		cursor = closeStart + len(closeTag)
	}
	return out
}

// truncateUTF8 keeps a head and a small tail of s so the result is at most
// limit bytes and remains valid UTF-8. The tail is useful for evidence lists
// and handoff endings where the final TODOs usually live.
func truncateUTF8(s string, limit int) string {
	if limit >= len(s) {
		return s
	}
	if limit <= 0 {
		return ""
	}
	if limit <= len(trimMarker) {
		return trimToRuneBoundary(s, limit)
	}
	remaining := limit - len(trimMarker)
	headLen := remaining * 70 / 100
	tailLen := remaining - headLen
	head := trimToRuneBoundary(s, headLen)
	tailStart := len(s) - tailLen
	if tailStart < len(head) {
		tailStart = len(head)
	}
	for tailStart < len(s) && !isRuneStart(s[tailStart]) {
		tailStart++
	}
	tail := trimToRuneBoundary(s[tailStart:], limit-len(head)-len(trimMarker))
	return head + trimMarker + tail
}

func trimToRuneBoundary(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	i := max
	for i > 0 && !isRuneStart(s[i]) {
		i--
	}
	return s[:i]
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }

func spillPath(o Options, prompt string) string {
	sum := sha256.Sum256([]byte(prompt))
	return filepath.Join(o.SpillDir, "prompt-"+hex.EncodeToString(sum[:6])+".md")
}

var spillMu sync.Mutex

// writeSpill writes the full prompt atomically with 0600 permissions.
func writeSpill(path, prompt string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	spillMu.Lock()
	defer spillMu.Unlock()
	f, err := os.CreateTemp(filepath.Dir(path), ".prompt-spill-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.WriteString(prompt); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// Assemble applies section and total budgets to prompt. It is deterministic:
// the same prompt and options always produce byte-identical output and spill
// path (filesystem write errors do not alter the rendered prompt).
func Assemble(prompt string, opts Options) (string, Stats) {
	o := opts.normalized()
	stats := Stats{OriginalBytes: len(prompt)}
	if prompt == "" {
		return prompt, stats
	}
	head, suffix := splitProtected(prompt)
	stats.ProtectedBytes = len(suffix)

	sections := parseSections(head)
	if len(sections) == 0 {
		stats.HeadBytes = len(head)
		stats.OutputBytes = len(prompt)
		return prompt, stats
	}

	// Per-occurrence caps from section options.
	caps := make([]int, len(sections))
	origContentLen := 0
	for i, sec := range sections {
		caps[i] = o.budgetFor(sec.name)
		origContentLen += len(sec.content)
	}
	fixedLen := len(head) - origContentLen
	path := spillPath(o, prompt)
	header := fmt.Sprintf("<!-- context-assembler: full original prompt saved to %s -->\n", path)

	// Effective content length after section caps.
	contentLen := func() int {
		n := 0
		for i, sec := range sections {
			n += len(truncateUTF8(sec.content, caps[i]))
		}
		return n
	}

	// First pass without reserving header space; if the head fits, no spill.
	maxContentNoHeader := o.TotalBudgetBytes - fixedLen
	if maxContentNoHeader < 0 {
		maxContentNoHeader = 0
	}
	shrinkTo := func(allowed int) {
		// Shrink caps in trim-priority order until the sum of capped content
		// lengths is at most allowed.
		for _, name := range sectionOrder {
			for i, sec := range sections {
				if sec.name != name {
					continue
				}
				for contentLen() > allowed && caps[i] > 0 {
					over := contentLen() - allowed
					if over >= caps[i] {
						caps[i] = 0
					} else {
						caps[i] -= over
					}
				}
			}
		}
	}
	if fixedLen+contentLen() > o.TotalBudgetBytes {
		shrinkTo(o.TotalBudgetBytes - fixedLen)
	}

	trimmedAny := false
	for i, sec := range sections {
		if len(truncateUTF8(sec.content, caps[i])) < len(sec.content) {
			trimmedAny = true
			break
		}
	}
	if !trimmedAny {
		stats.HeadBytes = len(head)
		stats.OutputBytes = len(prompt)
		stats.Sections = sectionStats(sections, caps)
		return prompt, stats
	}

	// Reserve space for the spill header inside the total head budget too.
	if maxHeaderContent := o.TotalBudgetBytes - fixedLen - len(header); maxHeaderContent < contentLen() {
		if maxHeaderContent < 0 {
			maxHeaderContent = 0
		}
		shrinkTo(maxHeaderContent)
	}

	var b strings.Builder
	b.WriteString(header)
	last := 0
	for i, sec := range sections {
		b.WriteString(head[last:sec.openStart])
		b.WriteString(head[sec.openStart:sec.openEnd])
		b.WriteString(truncateUTF8(sec.content, caps[i]))
		b.WriteString(head[sec.closeStart:sec.closeEnd])
		last = sec.closeEnd
	}
	b.WriteString(head[last:])
	outHead := b.String()
	out := outHead + suffix

	secStats := sectionStats(sections, caps)
	stats.HeadBytes = len(outHead)
	stats.OutputBytes = len(out)
	stats.Sections = secStats
	stats.Trimmed = true
	stats.SpillPath = path
	if err := writeSpill(path, prompt); err != nil {
		stats.SpillError = err.Error()
	}
	if stats.OriginalBytes > stats.OutputBytes {
		stats.TrimmedBytes = stats.OriginalBytes - stats.OutputBytes
	}
	return out, stats
}

func sectionStats(sections []rawSection, caps []int) []SectionStat {
	out := make([]SectionStat, 0, len(sections))
	for i, sec := range sections {
		clen := len(truncateUTF8(sec.content, caps[i]))
		out = append(out, SectionStat{
			Name:          sec.name,
			OriginalBytes: len(sec.content),
			OutputBytes:   clen,
			Trimmed:       clen < len(sec.content),
		})
	}
	return out
}
