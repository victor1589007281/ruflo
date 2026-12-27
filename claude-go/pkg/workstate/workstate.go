// Package workstate implements the single-writer working-state ledger used by
// long-running agent loops. The ledger records corrections, constraints,
// decisions, todos, questions, context gaps, facts and notes, provides
// operationId idempotency for event replay, and renders bounded state blocks
// for injection into the conversation tail without disturbing the prompt
// cache prefix.
package workstate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	StatusActive = "active"
	StatusClosed = "closed"

	DefaultRenderMaxBytes = 4096
	DefaultClosedRetention = 7 * 24 * time.Hour
	maxEntryTextBytes      = 1200
)

var allowedKinds = map[string]bool{
	"correction": true,
	"constraint": true,
	"decision":   true,
	"todo":       true,
	"question":   true,
	"gap":        true,
	"fact":       true,
	"note":       true,
}

// Entry is one ledger item. The ID is stable across updates.
type Entry struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Text        string `json:"text"`
	Status      string `json:"status"`
	OperationID string `json:"operationId,omitempty"`
	UpdatedTurn int    `json:"updatedTurn,omitempty"`
	Revision    int64  `json:"revision,omitempty"`
	ClosedAt    int64  `json:"closedAt,omitempty"`
}

// Event is an append-only audit record for one accepted mutation.
type Event struct {
	Seq         int64  `json:"seq"`
	Revision    int64  `json:"revision"`
	Operation   string `json:"operation"`
	OperationID string `json:"operationId,omitempty"`
	Entry       Entry  `json:"entry"`
}

// Operation is a ledger mutation request.
type Operation struct {
	Operation   string `json:"operation"` // add|update|close|reopen
	ID          string `json:"id,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Text        string `json:"text,omitempty"`
	OperationID string `json:"operationId,omitempty"`
}

// Stats summarizes ledger state for run metadata and observation panels.
type Stats struct {
	Entries       int   `json:"entries"`
	ActiveEntries int   `json:"activeEntries"`
	ClosedEntries int   `json:"closedEntries"`
	OpenTodos     int   `json:"openTodos"`
	OpenQuestions int   `json:"openQuestions"`
	Events        int   `json:"events"`
	Revision      int64 `json:"revision"`
}

// Ledger is a concurrency-safe in-memory working-state ledger.
type Ledger struct {
	mu        sync.Mutex
	entries   map[string]*Entry
	order     []string
	events    []Event
	nextID    int
	revision  int64
	opResults map[string]Entry
	now       func() time.Time
}

// New creates an empty ledger.
func New() *Ledger {
	return &Ledger{
		entries:   make(map[string]*Entry),
		opResults: make(map[string]Entry),
		now:       time.Now,
	}
}

func normalizeKind(kind, fallback string) (string, error) {
	k := strings.ToLower(strings.TrimSpace(kind))
	if k == "" {
		return fallback, nil
	}
	if !allowedKinds[k] {
		return "", fmt.Errorf("unknown kind %q; allowed: correction, constraint, decision, todo, question, gap, fact, note", kind)
	}
	return k, nil
}

func clipText(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	i := max
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i] + "…"
}

// Apply performs an add/update/close/reopen mutation. It is idempotent when
// OperationID is set: a duplicate operation returns the original entry with
// changed=false and no new event/revision.
func (l *Ledger) Apply(turn int, op Operation) (Entry, bool, error) {
	if l == nil {
		return Entry{}, false, fmt.Errorf("working-state ledger is not enabled")
	}
	name := strings.ToLower(strings.TrimSpace(op.Operation))
	switch name {
	case "add", "update", "close", "reopen":
	default:
		return Entry{}, false, fmt.Errorf("unknown operation %q (use add/update/close/reopen)", op.Operation)
	}
	opID := strings.TrimSpace(op.OperationID)
	l.mu.Lock()
	defer l.mu.Unlock()
	if opID != "" {
		if prev, ok := l.opResults[opID]; ok {
			return prev, false, nil
		}
	}

	nowUnix := l.now().Unix()
	var entry Entry
	switch name {
	case "add":
		kind, err := normalizeKind(op.Kind, "note")
		if err != nil {
			return Entry{}, false, err
		}
		text := clipText(op.Text, maxEntryTextBytes)
		if text == "" {
			return Entry{}, false, fmt.Errorf("text is required for add")
		}
		l.nextID++
		entry = Entry{
			ID:          fmt.Sprintf("ws-%d", l.nextID),
			Kind:        kind,
			Text:        text,
			Status:      StatusActive,
			OperationID: opID,
			UpdatedTurn: turn,
		}
		l.entries[entry.ID] = &entry
		l.order = append(l.order, entry.ID)
	case "update", "close", "reopen":
		id := strings.TrimSpace(op.ID)
		if id == "" {
			return Entry{}, false, fmt.Errorf("id is required for %s", name)
		}
		cur, ok := l.entries[id]
		if !ok {
			return Entry{}, false, fmt.Errorf("unknown working-state entry %q", id)
		}
		entry = *cur
		switch name {
		case "update":
			kind, err := normalizeKind(op.Kind, entry.Kind)
			if err != nil {
				return Entry{}, false, err
			}
			if text := clipText(op.Text, maxEntryTextBytes); text != "" {
				entry.Text = text
			} else if kind == entry.Kind && strings.TrimSpace(op.Kind) == "" && strings.TrimSpace(op.Text) == "" {
				return Entry{}, false, fmt.Errorf("update requires text or kind")
			}
			entry.Kind = kind
		case "close":
			entry.Status = StatusClosed
			entry.ClosedAt = nowUnix
		case "reopen":
			entry.Status = StatusActive
			entry.ClosedAt = 0
		}
		entry.OperationID = opID
		entry.UpdatedTurn = turn
	}
	l.revision++
	entry.Revision = l.revision
	// Store a copy so callers mutating the returned entry cannot corrupt the ledger.
	saved := entry
	if cur, ok := l.entries[entry.ID]; ok {
		*cur = saved
	} else {
		l.entries[entry.ID] = &saved
	}
	l.events = append(l.events, Event{
		Seq:         int64(len(l.events) + 1),
		Revision:    l.revision,
		Operation:   name,
		OperationID: opID,
		Entry:       saved,
	})
	if opID != "" {
		l.opResults[opID] = saved
	}
	return saved, true, nil
}

// List returns entries in creation order with active entries first.
func (l *Ledger) List() []Entry {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked()
	out := make([]Entry, 0, len(l.entries))
	for _, id := range l.order {
		if e, ok := l.entries[id]; ok {
			out = append(out, *e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ai, aj := out[i].Status == StatusActive, out[j].Status == StatusActive
		if ai != aj {
			return ai
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Get returns one entry by ID.
func (l *Ledger) Get(id string) (Entry, bool) {
	if l == nil {
		return Entry{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[id]
	if !ok {
		return Entry{}, false
	}
	return *e, true
}

// Revision returns the current ledger revision.
func (l *Ledger) Revision() int64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.revision
}

// EventsSince returns mutations with revision > since.
func (l *Ledger) EventsSince(since int64) []Event {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Event, 0)
	for _, ev := range l.events {
		if ev.Revision > since {
			out = append(out, ev)
		}
	}
	return out
}

// Stats returns counts for observation.
func (l *Ledger) Stats() Stats {
	if l == nil {
		return Stats{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked()
	st := Stats{Revision: l.revision, Events: len(l.events)}
	for _, e := range l.entries {
		st.Entries++
		if e.Status == StatusActive {
			st.ActiveEntries++
			if e.Kind == "todo" {
				st.OpenTodos++
			}
			if e.Kind == "question" {
				st.OpenQuestions++
			}
		} else {
			st.ClosedEntries++
		}
	}
	return st
}

// OpenTodos returns active todo entries.
func (l *Ledger) OpenTodos() []Entry {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Entry
	for _, id := range l.order {
		e := l.entries[id]
		if e != nil && e.Status == StatusActive && e.Kind == "todo" {
			out = append(out, *e)
		}
	}
	return out
}

// RenderFull renders all entries within maxBytes using the trim order:
// closed/non-active → open questions → context gaps → everything else.
func (l *Ledger) RenderFull(maxBytes int) string {
	if l == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked()
	entries := l.listLocked()
	return renderEntries("working_state", entries, maxBytes, false)
}

// RenderDelta renders the current snapshots of entries mutated since
// sinceRevision, within maxBytes. Returns "" when there is no change.
func (l *Ledger) RenderDelta(sinceRevision int64, maxBytes int) string {
	if l == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pruneLocked()
	if sinceRevision >= l.revision {
		return ""
	}
	// Affected entry IDs in mutation order (current snapshot wins).
	seen := make(map[string]bool)
	var entries []Entry
	for _, ev := range l.events {
		if ev.Revision <= sinceRevision {
			continue
		}
		if seen[ev.Entry.ID] {
			continue
		}
		seen[ev.Entry.ID] = true
		if cur, ok := l.entries[ev.Entry.ID]; ok {
			entries = append(entries, *cur)
		}
	}
	if len(entries) == 0 {
		return ""
	}
	return renderEntries("working_state", entries, maxBytes, true)
}

func (l *Ledger) listLocked() []Entry {
	out := make([]Entry, 0, len(l.entries))
	for _, id := range l.order {
		if e, ok := l.entries[id]; ok {
			out = append(out, *e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		ai, aj := out[i].Status == StatusActive, out[j].Status == StatusActive
		if ai != aj {
			return ai
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func (l *Ledger) pruneLocked() {
	cutoff := l.now().Add(-DefaultClosedRetention).Unix()
	for id, e := range l.entries {
		if e.Status == StatusClosed && e.ClosedAt > 0 && e.ClosedAt < cutoff {
			delete(l.entries, id)
		}
	}
}

func trimPriority(e Entry) int {
	// Lower number is trimmed first.
	if e.Status != StatusActive {
		return 0 // closed / non-active
	}
	switch e.Kind {
	case "question":
		return 1
	case "gap":
		return 2
	default:
		return 3
	}
}

func renderEntries(tag string, entries []Entry, maxBytes int, delta bool) string {
	if len(entries) == 0 {
		return ""
	}
	if maxBytes <= 0 {
		maxBytes = DefaultRenderMaxBytes
	}
	open := "<" + tag + ">"
	if delta {
		open = "<" + tag + ` delta="true">`
	}
	closeTag := "</" + tag + ">"
	lines := make([]string, len(entries))
	for i, e := range entries {
		lines[i] = fmt.Sprintf("[%s] %s %s: %s", e.ID, e.Kind, e.Status, clipText(e.Text, 400))
	}
	fits := func() bool {
		n := len(open) + len(closeTag) + 1 // newline before close tag
		for _, ln := range lines {
			n += len(ln) + 1
		}
		return n <= maxBytes
	}
	// Trim in priority order, oldest/lowest-priority first.
	for !fits() {
		removeIdx := -1
		bestPrio := 100
		for i, e := range entries {
			if lines[i] == "" {
				continue
			}
			p := trimPriority(e)
			if p < bestPrio {
				bestPrio = p
				removeIdx = i
			}
		}
		if removeIdx < 0 {
			break
		}
		lines[removeIdx] = ""
	}
	var b strings.Builder
	b.WriteString(open)
	b.WriteByte('\n')
	for _, ln := range lines {
		if ln == "" {
			continue
		}
		b.WriteString(ln)
		b.WriteByte('\n')
	}
	b.WriteString(closeTag)
	return b.String()
}

// Save writes the ledger to path atomically (0600).
func (l *Ledger) Save(path string) error {
	if l == nil || strings.TrimSpace(path) == "" {
		return nil
	}
	l.mu.Lock()
	l.pruneLocked()
	payload := struct {
		Revision int64   `json:"revision"`
		Order    []string `json:"order"`
		Entries  []Entry `json:"entries"`
		Events   []Event `json:"events"`
	}{
		Revision: l.revision,
		Order:    append([]string(nil), l.order...),
		Entries:  l.listLocked(),
		Events:   append([]Event(nil), l.events...),
	}
	l.mu.Unlock()
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
