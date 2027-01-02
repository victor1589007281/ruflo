package sdag

import (
	"fmt"
	"path/filepath"
	"testing"
)

func TestSQLiteAuditStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "audit.db")
	sink, err := NewSQLiteAuditStore(path)
	if err != nil {
		t.Fatalf("open audit store: %v", err)
	}

	// Append attempts (including auto ID and SQL-injection-looking strings).
	prompt := "it's a 'test'; DROP TABLE sdag_attempts; --"
	if err := sink.AppendAttempt(AttemptRecord{
		ID: "r1:n1:0:1", RunID: "r1", NodeID: "n1", Iteration: 0, Attempt: 1,
		TurnKey: "tk1", SessionID: "s1", Status: "submitted", RenderedPrompt: prompt, Tokens: 0,
	}); err != nil {
		t.Fatalf("append attempt 1: %v", err)
	}
	if err := sink.AppendAttempt(AttemptRecord{
		RunID: "r1", NodeID: "n2", Iteration: 0, Attempt: 1, Status: "submitted", RenderedPrompt: "p2",
	}); err != nil {
		t.Fatalf("append attempt with auto ID: %v", err)
	}
	if err := sink.AppendAttempt(AttemptRecord{
		ID: "r2:n1:0:1", RunID: "r2", NodeID: "n1", Status: "submitted",
	}); err != nil {
		t.Fatalf("append other-run attempt: %v", err)
	}

	if err := sink.UpdateAttemptStatus("r1:n1:0:1", "completed", "out 'quoted' text", "", 42, "", "2026-01-02T00:01:00Z"); err != nil {
		t.Fatalf("update attempt: %v", err)
	}

	attempts, err := sink.ListAttempts("r1", "", 0)
	if err != nil || len(attempts) != 2 {
		t.Fatalf("ListAttempts r1 got %d err=%v", len(attempts), err)
	}
	// ORDER BY rowid DESC -> auto-ID attempt inserted last is first; find r1:n1:0:1.
	var updated *AttemptRecord
	for i := range attempts {
		if attempts[i].ID == "r1:n1:0:1" {
			updated = &attempts[i]
		}
	}
	if updated == nil {
		t.Fatal("attempt r1:n1:0:1 not found")
	}
	if updated.Status != "completed" || updated.OutputText != "out 'quoted' text" || updated.GateResultsJSON != "[]" || updated.Tokens != 42 || updated.FinishedAt != "2026-01-02T00:01:00Z" || updated.RenderedPrompt != prompt {
		t.Fatalf("unexpected updated attempt: %+v", updated)
	}

	n1Only, err := sink.ListAttempts("r1", "n1", 100)
	if err != nil || len(n1Only) != 1 || n1Only[0].NodeID != "n1" {
		t.Fatalf("nodeID filter failed: %+v err=%v", n1Only, err)
	}

	// Events: idempotency + pagination.
	for i := 0; i < 10; i++ {
		rec := EventLogRecord{
			EventID: fmt.Sprintf("ev-%d", i), RunID: "r1", Type: "sdag.timer", Summary: fmt.Sprintf("s%d", i), PayloadJSON: `{"i":1}`,
		}
		if err := sink.LogEvent(rec); err != nil {
			t.Fatalf("log event %d: %v", i, err)
		}
	}
	// Duplicate EventID with different summary must be ignored.
	if err := sink.LogEvent(EventLogRecord{EventID: "ev-5", RunID: "r1", Type: "sdag.timer", Summary: "DUPLICATE"}); err != nil {
		t.Fatalf("duplicate event insert: %v", err)
	}
	page1, err := sink.ListEvents("r1", 4, 0)
	if err != nil || len(page1) != 4 {
		t.Fatalf("page1 got %d err=%v", len(page1), err)
	}
	if page1[0].Summary != "s9" || page1[3].Summary != "s6" {
		t.Fatalf("unexpected page1 order: %+v", page1)
	}
	page2, err := sink.ListEvents("r1", 4, page1[3].ID)
	if err != nil || len(page2) != 4 || page2[0].Summary != "s5" {
		t.Fatalf("page2 pagination failed: %+v err=%v", page2, err)
	}
	// Duplicate ignored check + default/cap limits don't error.
	page3, err := sink.ListEvents("r1", 0, 0)
	if err != nil || len(page3) != 10 {
		t.Fatalf("expected exactly 10 events total, got %d err=%v", len(page3), err)
	}
	for _, e := range page3 {
		if e.EventID == "ev-5" && e.Summary != "s5" {
			t.Fatalf("INSERT OR IGNORE failed to preserve original: %+v", e)
		}
		if e.CreatedAt == "" {
			t.Fatal("expected auto-filled CreatedAt on event")
		}
	}
	otherEvents, err := sink.ListEvents("r2", 100, 0)
	if err != nil || len(otherEvents) != 0 {
		t.Fatalf("runID filter leaked events: %d", len(otherEvents))
	}

	// Decisions upsert.
	d := DecisionRecord{
		ID: "dec1", RunID: "r1", NodeID: "n1", Reason: "on_failure", Question: "Retry?",
		Status: "open", CreatedAt: "2026-01-02T00:00:00Z",
	}
	if err := sink.UpsertDecision(d); err != nil {
		t.Fatal(err)
	}
	d2 := DecisionRecord{
		ID: "dec2", RunID: "r1", Reason: "approval_node", Question: "Approve?",
		Status: "open", CreatedAt: "2026-01-02T00:00:01Z",
	}
	if err := sink.UpsertDecision(d2); err != nil {
		t.Fatal(err)
	}
	d.Status = "answered"
	d.SelectedOption = "retry"
	d.AnswerNote = "go ahead"
	d.AnsweredAt = "2026-01-02T00:05:00Z"
	if err := sink.UpsertDecision(d); err != nil {
		t.Fatal(err)
	}
	decs, err := sink.ListDecisions("r1")
	if err != nil || len(decs) != 2 {
		t.Fatalf("ListDecisions got %d err=%v", len(decs), err)
	}
	if decs[0].ID != "dec1" || decs[0].Status != "answered" || decs[0].SelectedOption != "retry" || decs[0].OptionsJSON != "[]" || decs[0].AnsweredAt != "2026-01-02T00:05:00Z" {
		t.Fatalf("upsert decision result unexpected: %+v", decs[0])
	}

	// Persistence: close and reopen same file.
	if err := sink.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	sink2, err := NewSQLiteAuditStore(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer sink2.Close()

	attempts2, err := sink2.ListAttempts("r1", "n1", 10)
	if err != nil || len(attempts2) != 1 || attempts2[0].OutputText != "out 'quoted' text" {
		t.Fatalf("attempts not persisted after reopen: %+v err=%v", attempts2, err)
	}
	events2, err := sink2.ListEvents("r1", 100, 0)
	if err != nil || len(events2) != 10 {
		t.Fatalf("events not persisted after reopen: %d err=%v", len(events2), err)
	}
	decs2, err := sink2.ListDecisions("r1")
	if err != nil || len(decs2) != 2 || decs2[0].Status != "answered" {
		t.Fatalf("decisions not persisted after reopen: %+v err=%v", decs2, err)
	}
}
