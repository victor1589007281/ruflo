package workstate

import (
	"strings"
	"testing"
	"time"
)

func TestLedgerOperationsAndIdempotency(t *testing.T) {
	l := New()
	// Deterministic clock for retention tests.
	now := time.Unix(1700000000, 0)
	l.now = func() time.Time { return now }

	e1, changed, err := l.Apply(1, Operation{Operation: "add", Kind: "todo", Text: "audit page A", OperationID: "op-1"})
	if err != nil || !changed || e1.ID != "ws-1" || e1.Status != StatusActive {
		t.Fatalf("add: %+v changed=%v err=%v", e1, changed, err)
	}
	eDup, changed, err := l.Apply(2, Operation{Operation: "add", Kind: "todo", Text: "different", OperationID: "op-1"})
	if err != nil || changed || eDup.ID != e1.ID || eDup.Text != "audit page A" {
		t.Fatalf("idempotency: %+v changed=%v err=%v", eDup, changed, err)
	}
	if l.Revision() != 1 {
		t.Fatalf("revision = %d, want 1", l.Revision())
	}
	e2, _, err := l.Apply(2, Operation{Operation: "add", Kind: "decision", Text: "use facts pack"})
	if err != nil || e2.ID != "ws-2" {
		t.Fatalf("second add: %+v %v", e2, err)
	}
	upd, _, err := l.Apply(3, Operation{Operation: "update", ID: e1.ID, Text: "audit page A and B"})
	if err != nil || upd.Text != "audit page A and B" || upd.Kind != "todo" {
		t.Fatalf("update: %+v %v", upd, err)
	}
	closed, changed, err := l.Apply(4, Operation{Operation: "close", ID: e1.ID})
	if err != nil || !changed || closed.Status != StatusClosed {
		t.Fatalf("close: %+v %v", closed, err)
	}
	st := l.Stats()
	if st.Entries != 2 || st.ActiveEntries != 1 || st.ClosedEntries != 1 || st.OpenTodos != 0 || st.Events != 4 {
		t.Fatalf("stats = %+v", st)
	}
	if _, _, err := l.Apply(5, Operation{Operation: "close", ID: "nope"}); err == nil {
		t.Fatal("expected unknown id error")
	}
	if _, _, err := l.Apply(5, Operation{Operation: "add", Kind: "bogus", Text: "x"}); err == nil {
		t.Fatal("expected invalid kind error")
	}
}

func TestLedgerRenderTrimPriorityAndUTF8(t *testing.T) {
	l := New()
	_, _, _ = l.Apply(1, Operation{Operation: "add", Kind: "note", Text: "important decision " + strings.Repeat("决策", 30)})
	_, _, _ = l.Apply(2, Operation{Operation: "add", Kind: "gap", Text: "missing evidence " + strings.Repeat("缺口", 30)})
	_, _, _ = l.Apply(3, Operation{Operation: "add", Kind: "question", Text: "open question " + strings.Repeat("问题", 30)})
	_, _, _ = l.Apply(4, Operation{Operation: "add", Kind: "todo", Text: "closed item " + strings.Repeat("旧", 30)})
	_, _, _ = l.Apply(5, Operation{Operation: "close", ID: "ws-4"})

	full := l.RenderFull(700)
	if full == "" || !strings.Contains(full, "working_state") {
		t.Fatalf("bad render: %q", full)
	}
	if len(full) > 700 {
		t.Fatalf("render exceeds budget: %d > 700", len(full))
	}
	if strings.Contains(full, "ws-4") {
		t.Fatalf("closed item should be trimmed before active items: %s", full)
	}
	if !strings.Contains(full, "ws-1") {
		t.Fatalf("highest-priority active item should survive: %s", full)
	}
}

func TestLedgerDeltaAndEventsSince(t *testing.T) {
	l := New()
	_, _, _ = l.Apply(1, Operation{Operation: "add", Kind: "fact", Text: "fact one"})
	rev1 := l.Revision()
	if all := l.RenderDelta(0, 4096); !strings.Contains(all, "ws-1") {
		t.Fatalf("delta from 0 missing ws-1: %q", all)
	}
	if none := l.RenderDelta(rev1, 4096); none != "" {
		t.Fatalf("delta at same rev should be empty: %q", none)
	}
	_, _, _ = l.Apply(2, Operation{Operation: "add", Kind: "constraint", Text: "no full dumps"})
	d := l.RenderDelta(rev1, 4096)
	if !strings.Contains(d, `delta="true"`) || !strings.Contains(d, "ws-2") || strings.Contains(d, "ws-1") {
		t.Fatalf("delta incorrect: %q", d)
	}
	evs := l.EventsSince(rev1)
	if len(evs) != 1 || evs[0].OperationID != "" || evs[0].Entry.ID != "ws-2" {
		t.Fatalf("events = %+v", evs)
	}
}

func TestLedgerClosedRetentionAndSave(t *testing.T) {
	l := New()
	now := time.Unix(1700000000, 0)
	l.now = func() time.Time { return now }
	e, _, _ := l.Apply(1, Operation{Operation: "add", Kind: "todo", Text: "old"})
	_, _, _ = l.Apply(1, Operation{Operation: "close", ID: e.ID})
	now = now.Add(8 * 24 * time.Hour)
	if st := l.Stats(); st.Entries != 0 {
		t.Fatalf("closed entry was not pruned: %+v", st)
	}
	_, _, _ = l.Apply(2, Operation{Operation: "add", Kind: "note", Text: "fresh"})
	path := t.TempDir() + "/ledger.json"
	if err := l.Save(path); err != nil {
		t.Fatalf("save: %v", err)
	}
}
