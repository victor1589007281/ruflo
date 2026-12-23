package botstore

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bot.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestMigrationRepeatableAndTables(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bot.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if s.Path() != path {
		t.Fatalf("Path() = %q, want %q", s.Path(), path)
	}
	wantTables := []string{
		"bot_items", "questions", "runs", "run_inputs", "subjects", "chat_messages",
		"event_log", "desk_layouts", "confirm_tokens", "wakeups", "focus_states", "receipts", "legacy_id_map",
	}
	rows, err := s.db.Query(`SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		found[n] = true
	}
	rows.Close()
	if len(found) < 13 {
		t.Fatalf("expected >=13 tables, got %d (%v)", len(found), found)
	}
	for _, w := range wantTables {
		if !found[w] {
			t.Fatalf("missing table %s", w)
		}
	}
	var idxFound bool
	err = s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='index' AND name='ux_bot_items_active_dedupe')`).Scan(&idxFound)
	if err != nil || !idxFound {
		t.Fatalf("partial unique index missing: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen existing DB twice to prove migrations are idempotent.
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen Open: %v", err)
	}
	ctx := context.Background()
	it, _, err := s2.CreateItem(ctx, "u1", &botcontract.BotItem{Title: "persisted"})
	if err != nil {
		t.Fatal(err)
	}
	_ = s2.Close()

	s3, err := Open(path)
	if err != nil {
		t.Fatalf("third Open: %v", err)
	}
	defer s3.Close()
	got, err := s3.GetItem(ctx, "u1", it.ID)
	if err != nil || got.Title != "persisted" || got.Version != 1 {
		t.Fatalf("data did not survive reopen: %+v err=%v", got, err)
	}
}

func TestConcurrentItemCAS10Goroutines(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	it, created, err := s.CreateItem(ctx, "u1", &botcontract.BotItem{Title: "approve deploy", Kind: "decision"})
	if err != nil || !created || it.Version != 1 {
		t.Fatalf("CreateItem: %+v created=%v err=%v", it, created, err)
	}

	beforeEvents, err := s.EventsAfter(ctx, "u1", 0, 1000)
	if err != nil {
		t.Fatal(err)
	}

	const N = 10
	start := make(chan struct{})
	var wg sync.WaitGroup
	var okCount atomic.Int32
	var conflictCount atomic.Int32
	errsCh := make(chan error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			res := &botcontract.Resolution{Action: "approve", Actor: "tester"}
			got, err := s.UpdateItemState(ctx, "u1", it.ID, 1, botcontract.ItemStateResolved, res)
			if err == nil {
				if got.Version != 2 || got.State != botcontract.ItemStateResolved {
					t.Errorf("winner got unexpected item: %+v", got)
				}
				okCount.Add(1)
				return
			}
			errsCh <- err
			var vce *botcontract.VersionConflictError
			if errors.As(err, &vce) && errors.Is(err, botcontract.ErrVersionConflict) {
				if vce.CurrentVersion != 2 || vce.Expected != 1 {
					t.Errorf("VersionConflictError fields: %+v", vce)
				}
				conflictCount.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errsCh)
	for err := range errsCh {
		t.Logf("loser error: %v", err)
	}
	if okCount.Load() != 1 || conflictCount.Load() != 9 {
		t.Fatalf("CAS result: ok=%d conflicts=%d, want 1 and 9", okCount.Load(), conflictCount.Load())
	}
	finalIt, err := s.GetItem(ctx, "u1", it.ID)
	if err != nil || finalIt.Version != 2 {
		t.Fatalf("final item version=%v err=%v", finalIt, err)
	}
	afterEvents, err := s.EventsAfter(ctx, "u1", 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	itemUpdatedCount := 0
	for _, ev := range afterEvents {
		if ev.Type == botcontract.EventItemUpdated {
			itemUpdatedCount++
		}
	}
	if itemUpdatedCount != 2 { // 1 create + 1 winning update
		t.Fatalf("item.updated events = %d, want 2", itemUpdatedCount)
	}
	_ = beforeEvents
}

func TestConcurrentDedupeActivePartialUnique(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const N = 12

	for round := 0; round < 3; round++ {
		start := make(chan struct{})
		var wg sync.WaitGroup
		ids := make([]string, N)
		createdFlags := make([]bool, N)
		errs := make([]error, N)
		dk := "dedupe-key-shared"
		for i := 0; i < N; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				got, created, err := s.CreateItem(ctx, "u1", &botcontract.BotItem{
					Title:     "dedupe candidate",
					Kind:      "review",
					DedupeKey: dk,
				})
				if err == nil {
					ids[i] = got.ID
					createdFlags[i] = created
				} else {
					errs[i] = err
				}
			}(i)
		}
		close(start)
		wg.Wait()

		createdN := 0
		for i := 0; i < N; i++ {
			if errs[i] != nil {
				t.Fatalf("CreateItem err: %v", errs[i])
			}
			if createdFlags[i] {
				createdN++
			}
			if ids[i] != ids[0] {
				t.Fatalf("inconsistent deduped IDs: %v", ids)
			}
		}
		if createdN != 1 {
			t.Fatalf("expected exactly 1 created=true, got %d", createdN)
		}
		active, err := s.ListItems(ctx, "u1", []string{botcontract.ItemStateNeedsYou, botcontract.ItemStateSnoozed})
		if err != nil || len(active) != 1 {
			t.Fatalf("active items = %d, want 1 (err=%v)", len(active), err)
		}
		// Resolving it frees the active dedupe key so a new active item can be created.
		if _, err := s.UpdateItemState(ctx, "u1", active[0].ID, 0, botcontract.ItemStateResolved, nil); err != nil {
			t.Fatal(err)
		}
	}

	// Also concurrent UpsertItem inside MutateTx with dedupe collision must merge into one active row.
	var wg2 sync.WaitGroup
	start2 := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg2.Add(1)
		go func(i int) {
			defer wg2.Done()
			<-start2
			err := s.MutateTx(ctx, "u1", func(tx *Tx) error {
				it := &botcontract.BotItem{Title: "upsert", Body: "body", DedupeKey: "upsert-dk"}
				return tx.UpsertItem(it, 0)
			})
			if err != nil {
				t.Errorf("MutateTx UpsertItem: %v", err)
			}
		}(i)
	}
	close(start2)
	wg2.Wait()
	active, err := s.ListItems(ctx, "u1", []string{botcontract.ItemStateNeedsYou})
	var withDK int
	for _, it := range active {
		if it.DedupeKey == "upsert-dk" {
			withDK++
		}
	}
	if err != nil || withDK != 1 {
		t.Fatalf("upsert-dk active count = %d, want 1 (err=%v)", withDK, err)
	}
}

func TestMutateTxRollbackErrorAndPanic(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	it, _, err := s.CreateItem(ctx, "u1", &botcontract.BotItem{Title: "orig"})
	if err != nil {
		t.Fatal(err)
	}
	seqBefore, err := s.LatestSeq(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}

	sentinel := errors.New("boom")
	err = s.MutateTx(ctx, "u1", func(tx *Tx) error {
		newIt := &botcontract.BotItem{ID: "it_should_rollback", Title: "temp"}
		if _, _, err := insertItemReturning(ctx, tx, newIt); err != nil {
			return err
		}
		if err := tx.UpsertItem(&botcontract.BotItem{ID: it.ID, Title: "mutated-in-tx", Version: it.Version}, it.Version); err != nil {
			return err
		}
		if _, err := tx.Event("custom.note", "n1", map[string]any{"x": 1}); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("expected sentinel error, got %v", err)
	}
	assertCleanRollbackState(t, s, ctx, it.ID, seqBefore)

	// Panic inside MutateTx must also roll back and re-panic.
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Errorf("expected panic to propagate")
			}
		}()
		_ = s.MutateTx(ctx, "u1", func(tx *Tx) error {
			_, err := tx.Event("custom.panic", "p1", map[string]any{"a": 1})
			if err != nil {
				return err
			}
			itMut := &botcontract.BotItem{ID: it.ID, Title: "panic-title", Kind: "decision", State: botcontract.ItemStateNeedsYou, Tier: "P1"}
			if err := tx.UpsertItem(itMut, 1); err != nil {
				return err
			}
			panic("kaboom")
		})
	}()
	assertCleanRollbackState(t, s, ctx, it.ID, seqBefore)

	// Store still healthy after rollback/panic; next event seq continues cleanly.
	nextIt, _, err := s.CreateItem(ctx, "u1", &botcontract.BotItem{Title: "after"})
	if err != nil {
		t.Fatal(err)
	}
	if nextIt.Version != 1 {
		t.Fatalf("next item version = %d", nextIt.Version)
	}
	seqAfter, _ := s.LatestSeq(ctx, "u1")
	if seqAfter != seqBefore+1 {
		t.Fatalf("seq after rollback = %d, want %d (no gaps)", seqAfter, seqBefore+1)
	}
}

func insertItemReturning(ctx context.Context, tx *Tx, it *botcontract.BotItem) (*botcontract.BotItem, bool, error) {
	if err := tx.UpsertItem(it, 0); err != nil {
		return nil, false, err
	}
	return it, true, nil
}

func assertCleanRollbackState(t *testing.T, s *Store, ctx context.Context, itemID string, seqBefore int64) {
	t.Helper()
	got, err := s.GetItem(ctx, "u1", itemID)
	if err != nil || got.Title != "orig" || got.Version != 1 {
		t.Fatalf("item mutated after rollback: %+v err=%v", got, err)
	}
	_, err = s.GetItem(ctx, "u1", "it_should_rollback")
	if !errors.Is(err, botcontract.ErrNotFound) {
		t.Fatalf("inserted row not rolled back: %v", err)
	}
	seq, err := s.LatestSeq(ctx, "u1")
	if err != nil || seq != seqBefore {
		t.Fatalf("LatestSeq after rollback = %d (err=%v), want %d", seq, err, seqBefore)
	}
}

func TestAnswerQuestionForItemAtomic(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	it, _, err := s.CreateItem(ctx, "u1", &botcontract.BotItem{
		Kind: "decision", Title: "pick one",
		Options: []botcontract.Option{{ID: "opt_a", Label: "方案A"}, {ID: "opt_b", Label: "方案B", Style: "primary"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	q1 := &botcontract.Question{RunID: "run_1", ItemID: it.ID, SessionID: "sess1", Question: "Q1?", Options: it.Options}
	q2 := &botcontract.Question{RunID: "run_1", ItemID: it.ID, SessionID: "sess1", Question: "Q2?"}
	qOther := &botcontract.Question{RunID: "run_other", ItemID: "it_other", SessionID: "sess2", Question: "other?"}
	for _, q := range []*botcontract.Question{q1, q2, qOther} {
		if err := s.CreateQuestion(ctx, "u1", q); err != nil {
			t.Fatal(err)
		}
	}
	oq, err := s.OpenQuestionByRun(ctx, "u1", "run_1")
	if err != nil || oq.State != botcontract.QuestionStateOpen {
		t.Fatalf("OpenQuestionByRun before: %+v err=%v", oq, err)
	}

	eventsBefore, _ := s.EventsAfter(ctx, "u1", 0, 10000)
	seqBeforeEvents := len(eventsBefore)

	gotQ, gotIt, err := s.AnswerQuestionForItem(ctx, "u1", it.ID, "opt_b", "", it.Version, "alice")
	if err != nil {
		t.Fatalf("AnswerQuestionForItem: %v", err)
	}
	if gotQ == nil || gotQ.State != botcontract.QuestionStateAnswered || gotQ.AnswerOptionID != "opt_b" || gotQ.AnswerText != "方案B" || gotQ.AnsweredAt == "" {
		t.Fatalf("returned question not properly answered: %+v", gotQ)
	}
	if gotIt.State != botcontract.ItemStateResolved || gotIt.Version != 2 || gotIt.Resolution == nil ||
		gotIt.Resolution.OptionID != "opt_b" || gotIt.Resolution.OptionText != "方案B" || gotIt.Resolution.Actor != "alice" || gotIt.Resolution.At == "" {
		t.Fatalf("returned item state/resolution wrong: %+v res=%+v", gotIt, gotIt.Resolution)
	}

	// All open questions on this item must be answered in DB; unrelated question stays open.
	oqAfter, err := s.OpenQuestionByRun(ctx, "u1", "run_1")
	if !errors.Is(err, botcontract.ErrNotFound) || oqAfter != nil {
		t.Fatalf("expected ErrNotFound for run_1 after answer, got %+v err=%v", oqAfter, err)
	}
	if _, err := s.OpenQuestionByRun(ctx, "u1", "run_other"); err != nil {
		t.Fatalf("unrelated run question should stay open: %v", err)
	}
	eventsAfter, _ := s.EventsAfter(ctx, "u1", 0, 10000)
	newEvents := eventsAfter[seqBeforeEvents:]
	foundItemEv := false
	for _, ev := range newEvents {
		if ev.Type == botcontract.EventItemUpdated && ev.EntityID == it.ID {
			foundItemEv = true
			v, _ := ev.Payload["version"].(float64)
			if v != 2 || ev.Payload["state"] != botcontract.ItemStateResolved {
				t.Fatalf("item.updated payload stale: %v", ev.Payload)
			}
		}
	}
	if !foundItemEv {
		t.Fatalf("no item.updated event emitted for answer")
	}

	// Idempotent retry when already resolved and expectVersion==0 -> (nil, currentItem, nil), no bump.
	qRetry, itRetry, err := s.AnswerQuestionForItem(ctx, "u1", it.ID, "opt_b", "", 0, "alice")
	if err != nil || qRetry != nil || itRetry.Version != 2 {
		t.Fatalf("idempotent retry: q=%+v it=%+v err=%v", qRetry, itRetry, err)
	}
	// Stale version -> VersionConflictError.
	_, _, err = s.AnswerQuestionForItem(ctx, "u1", it.ID, "opt_b", "", 1, "alice")
	var vce *botcontract.VersionConflictError
	if !errors.As(err, &vce) {
		t.Fatalf("stale expectVersion should give VersionConflictError, got %v", err)
	}

	// Snoozed item can be answered -> resolved; item without open questions returns nil question.
	snoozedIt, _, _ := s.CreateItem(ctx, "u1", &botcontract.BotItem{Title: "snooze me"})
	snoozedIt, err = s.SnoozeItem(ctx, "u1", snoozedIt.ID, snoozedIt.Version, time.Now().Add(time.Hour))
	if err != nil || snoozedIt.State != botcontract.ItemStateSnoozed || snoozedIt.Resolution == nil || snoozedIt.Resolution.Action != "snooze" {
		t.Fatalf("SnoozeItem failed: %+v err=%v", snoozedIt, err)
	}
	qNil, resIt, err := s.AnswerQuestionForItem(ctx, "u1", snoozedIt.ID, "", "自由回复", snoozedIt.Version, "bob")
	if err != nil || qNil != nil || resIt.State != botcontract.ItemStateResolved || resIt.Resolution.Action != "answer" {
		t.Fatalf("answer snoozed/no-question item: q=%+v it=%+v err=%v", qNil, resIt, err)
	}

	// Item state machine invalid transitions.
	_, err = s.UpdateItemState(ctx, "u1", it.ID, 0, botcontract.ItemStateNeedsYou, nil)
	if !errors.Is(err, botcontract.ErrInvalidState) {
		t.Fatalf("expected ErrInvalidState for resolved->needs_you, got %v", err)
	}
	// Idempotent same-state with matching version returns current item.
	sameIt, err := s.UpdateItemState(ctx, "u1", it.ID, 2, botcontract.ItemStateResolved, nil)
	if err != nil || sameIt.Version != 2 {
		t.Fatalf("same-state idempotent: %+v err=%v", sameIt, err)
	}
}

func TestItemEventPayloadIsBotItemShape(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	it, _, _ := s.CreateItem(ctx, "u1", &botcontract.BotItem{Title: "json check", Options: []botcontract.Option{{ID: "1", Label: "Yes"}}})
	evs, err := s.EventsAfter(ctx, "u1", 0, 10)
	if err != nil || len(evs) == 0 {
		t.Fatalf("no events: %v", err)
	}
	last := evs[len(evs)-1]
	raw, _ := json.Marshal(last.Payload)
	var decoded botcontract.BotItem
	if err := json.Unmarshal(raw, &decoded); err != nil || decoded.ID != it.ID || decoded.Version != 1 || decoded.Options[0].Label != "Yes" {
		t.Fatalf("payload is not BotItem JSON: %s err=%v", strings.TrimSpace(string(raw)), err)
	}
}
