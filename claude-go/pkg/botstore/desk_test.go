package botstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestRunsCASPatchAndQueries(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	r := &botcontract.Run{SubjectKey: "sub_b", SessionID: "sess1", Prompt: "do work"}
	if err := s.CreateRun(ctx, "u1", r); err != nil {
		t.Fatal(err)
	}
	if r.ID == "" || r.State != botcontract.RunStateQueued || r.FenceToken != 1 || r.CreatedAt == "" {
		t.Fatalf("CreateRun defaults not populated: %+v", r)
	}

	// Mismatched fromState -> false, nil, no state change, no event.
	evBefore, _ := s.EventsAfter(ctx, "u1", 0, 1000)
	ok, err := s.UpdateRunState(ctx, "u1", r.ID, botcontract.RunStateRunning, botcontract.RunStateCompleted, "bad", "")
	if err != nil || ok {
		t.Fatalf("expected CAS mismatch false,nil got ok=%v err=%v", ok, err)
	}
	evAfter, _ := s.EventsAfter(ctx, "u1", 0, 1000)
	if len(evAfter) != len(evBefore) {
		t.Fatalf("CAS mismatch emitted event(s): %d -> %d", len(evBefore), len(evAfter))
	}

	ok, err = s.UpdateRunState(ctx, "u1", r.ID, botcontract.RunStateQueued, botcontract.RunStateRunning, "", "")
	if err != nil || !ok {
		t.Fatalf("queued->running failed: %v", err)
	}
	gotRun, _ := s.GetRun(ctx, "u1", r.ID)
	if gotRun.StartedAt == "" || gotRun.State != botcontract.RunStateRunning {
		t.Fatalf("running fields not set: %+v", gotRun)
	}

	// RunPatch only updates non-nil fields.
	tokens := 123
	patch := botcontract.RunPatch{InputTokens: &tokens, ResultCard: &botcontract.ResultCard{Title: "R", Summary: "S", Verdict: "pass"}}
	upd, err := s.UpdateRun(ctx, "u1", r.ID, patch)
	if err != nil || upd.InputTokens != 123 || upd.ResultCard == nil || upd.ResultCard.Title != "R" {
		t.Fatalf("UpdateRun: %+v err=%v", upd, err)
	}
	if upd.HostRunID != "" || upd.Reply != "" {
		t.Fatalf("UpdateRun touched untouched fields: %+v", upd)
	}

	// tx.UpsertRun for lease/fence updates.
	err = s.MutateTx(ctx, "u1", func(tx *Tx) error {
		runInTx, err := getRunTx(ctx, tx.conn, "u1", r.ID)
		if err != nil {
			return err
		}
		runInTx.FenceToken = 7
		runInTx.LeaseUntil = timeToISO(time.Now().Add(time.Minute))
		runInTx.LeaseOwner = "worker-1"
		return tx.UpsertRun(runInTx)
	})
	if err != nil {
		t.Fatal(err)
	}
	gotRun, _ = s.GetRun(ctx, "u1", r.ID)
	if gotRun.FenceToken != 7 || gotRun.LeaseOwner != "worker-1" {
		t.Fatalf("UpsertRun fence/lease fields lost: %+v", gotRun)
	}

	ok, err = s.UpdateRunState(ctx, "u1", r.ID, botcontract.RunStateRunning, botcontract.RunStateCompleted, "reply done", "")
	if err != nil || !ok {
		t.Fatalf("running->completed: ok=%v err=%v", ok, err)
	}
	gotRun, _ = s.GetRun(ctx, "u1", r.ID)
	if gotRun.Reply != "reply done" || gotRun.FinishedAt == "" {
		t.Fatalf("completed fields wrong: %+v", gotRun)
	}

	// ActiveRunBySession / ListActiveRuns.
	r2 := &botcontract.Run{SubjectKey: "sub_a", SessionID: "sess1", State: botcontract.RunStateQueued}
	_ = s.CreateRun(ctx, "u1", r2)
	act, err := s.ActiveRunBySession(ctx, "u1", "sess1")
	if err != nil || act.ID != r2.ID {
		t.Fatalf("ActiveRunBySession: %+v err=%v", act, err)
	}
	activeRuns, err := s.ListActiveRuns(ctx, "u1")
	if err != nil || len(activeRuns) != 1 {
		t.Fatalf("ListActiveRuns: %d err=%v", len(activeRuns), err)
	}
	_, err = s.ActiveRunBySession(ctx, "u1", "sess_missing")
	if !errors.Is(err, botcontract.ErrNotFound) {
		t.Fatalf("expected ErrNotFound: %v", err)
	}

	// ListRuns filters and non-nil slices.
	runs, err := s.ListRuns(ctx, "u1", "sub_a", nil, 0)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListRuns subject filter: %d err=%v", len(runs), err)
	}
	emptyRuns, err := s.ListRuns(ctx, "nobody", "", nil, 0)
	b, _ := json.Marshal(emptyRuns)
	if err != nil || string(b) != "[]" {
		t.Fatalf("ListRuns empty should marshal to []: %s err=%v", b, err)
	}
}

func TestConsumeRunInputsAtomicAndOrdered(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// Insert out of chronological order to test created_at ordering.
	textsByTime := []string{"second", "first", "third"}
	offsets := []int{2, 1, 3}
	for i := range textsByTime {
		in := &botcontract.RunInput{
			SessionID: "sess1", SubjectKey: "sub", Kind: "supplement", Text: textsByTime[i],
			Disposition: botcontract.DispSupplementQueued,
			CreatedAt:   time.Date(2026, 12, 22, 10, 0, offsets[i], 0, time.UTC).Format(time.RFC3339Nano),
		}
		if err := s.EnqueueRunInput(ctx, "u1", in); err != nil {
			t.Fatal(err)
		}
		if in.ID == "" {
			t.Fatal("EnqueueRunInput did not populate ID")
		}
	}
	_ = s.EnqueueRunInput(ctx, "u1", &botcontract.RunInput{SessionID: "sess2", Kind: "supplement", Text: "other session"})
	_ = s.EnqueueRunInput(ctx, "u2", &botcontract.RunInput{SessionID: "sess1", Kind: "supplement", Text: "other user"})

	// Two concurrent consumers: total consumed rows must be exactly 3, partitioned disjointly.
	var wg sync.WaitGroup
	start := make(chan struct{})
	batches := make([][]botcontract.RunInput, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			b, err := s.ConsumeRunInputs(ctx, "u1", "sess1")
			if err != nil {
				t.Errorf("ConsumeRunInputs: %v", err)
			}
			batches[i] = b
		}(i)
	}
	close(start)
	wg.Wait()
	total := len(batches[0]) + len(batches[1])
	if total != 3 {
		t.Fatalf("concurrent consume total = %d, want 3 (b0=%d b1=%d)", total, len(batches[0]), len(batches[1]))
	}
	var nonEmpty []botcontract.RunInput
	if len(batches[0]) > 0 {
		nonEmpty = batches[0]
	} else {
		nonEmpty = batches[1]
	}
	wantOrder := []string{"first", "second", "third"}
	if len(nonEmpty) != 3 {
		t.Fatalf("one consumer should get all 3 serialized rows, got %d", len(nonEmpty))
	}
	for i, in := range nonEmpty {
		if in.Text != wantOrder[i] || in.State != "consumed" || in.ConsumedAt == "" {
			t.Fatalf("row %d wrong: %+v", i, in)
		}
	}

	// Second (subsequent) call returns non-nil empty slice.
	again, err := s.ConsumeRunInputs(ctx, "u1", "sess1")
	raw, _ := json.Marshal(again)
	if err != nil || len(again) != 0 || string(raw) != "[]" {
		t.Fatalf("second consume: %s err=%v", raw, err)
	}
	// Other session / other user unaffected.
	q2, _ := s.ListRunInputs(ctx, "u1", "sess2", "queued")
	if len(q2) != 1 {
		t.Fatalf("sess2 inputs disturbed: %d", len(q2))
	}
	qu2, _ := s.ListRunInputs(ctx, "u2", "", "")
	if len(qu2) != 1 || qu2[0].State != "queued" {
		t.Fatalf("u2 inputs disturbed: %+v", qu2)
	}
}

func TestSubjectsUpsertSpecAndProjection(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	err := s.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "sub_b", Kind: "bot", Species: "bee", Name: "小蜂", Role: "perf", Color: "gold",
		Steer: true, Supplement: true, SessionID: "sess1", RunID: "run0",
	})
	if err != nil {
		t.Fatal(err)
	}
	prog := 0.25
	seq1, err := s.UpsertSubjects(ctx, "u1", []botcontract.Subject{
		{Key: "sub_b", Kind: "bot", Species: "bee", Name: "小蜂", Role: "perf", Color: "gold", State: botcontract.SubjectRunning, Bubble: "压测中", Progress: &prog, Steer: true, Supplement: true, SessionID: "sess1", RunID: "run1"},
		{Key: "sub_a", Kind: "bot", Species: "owl", Name: "猫头鹰", Role: "reviewer", State: botcontract.SubjectIdle},
	})
	if err != nil || seq1 <= 0 {
		t.Fatalf("UpsertSubjects seq=%d err=%v", seq1, err)
	}
	subs, err := s.ListSubjects(ctx, "u1")
	if err != nil || len(subs) != 2 || subs[0].Key != "sub_a" || subs[1].Key != "sub_b" {
		t.Fatalf("ListSubjects sorted by key failed: %+v err=%v", subs, err)
	}
	subB := subs[1]
	if subB.State != botcontract.SubjectRunning || subB.Bubble != "压测中" || subB.RunID != "run1" || subB.Progress == nil || *subB.Progress != 0.25 || subB.UpdatedSeq == 0 {
		t.Fatalf("subject projection wrong: %+v", subB)
	}
	if subB.UpdatedSeq > seq1 {
		t.Fatalf("subject UpdatedSeq (%d) should be <= returned max seq (%d)", subB.UpdatedSeq, seq1)
	}

	// Unchanged UpsertSubjects must not emit subject.updated or change updated_seq/updated_at.
	evCountBefore, _ := s.EventsAfter(ctx, "u1", 0, 1000)
	beforeSeqB := subB.UpdatedSeq
	beforeUpdAt := subB.UpdatedAt
	progCopy := 0.25
	_, err = s.UpsertSubjects(ctx, "u1", []botcontract.Subject{
		{Key: "sub_b", Kind: "bot", Species: "bee", Name: "小蜂", Role: "perf", Color: "gold", State: botcontract.SubjectRunning, Bubble: "压测中", Progress: &progCopy, Steer: true, Supplement: true, SessionID: "sess1", RunID: "run1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	subs2, _ := s.ListSubjects(ctx, "u1")
	evCountAfter, _ := s.EventsAfter(ctx, "u1", 0, 1000)
	if subs2[1].UpdatedSeq != beforeSeqB || subs2[1].UpdatedAt != beforeUpdAt {
		t.Fatalf("unchanged subject bumped updated_seq/updated_at: %+v", subs2[1])
	}
	// Allow len(evCountAfter) == len(evCountBefore) (no new events for unchanged subject).
	if len(evCountAfter) != len(evCountBefore) {
		t.Fatalf("unchanged subject emitted events: %d -> %d", len(evCountBefore), len(evCountAfter))
	}

	// UpsertSubjectSpec preserves state/bubble/progress/run_id on same session, allows run_id change on session change.
	_ = s.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "sub_b", Kind: "bot", Species: "bee", Name: "新名字", Role: "perf2", SessionID: "sess1", State: botcontract.SubjectIdle,
	})
	subAfterSpec, _, _ := getSubjectTx(ctx, s.db, "u1", "sub_b")
	if subAfterSpec.Name != "新名字" || subAfterSpec.Role != "perf2" || subAfterSpec.State != botcontract.SubjectRunning ||
		subAfterSpec.Bubble != "压测中" || subAfterSpec.RunID != "run1" || subAfterSpec.Progress == nil {
		t.Fatalf("UpsertSubjectSpec overwrote runtime state or missed spec: %+v", subAfterSpec)
	}
	_ = s.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "sub_b", Kind: "bot", Species: "bee", Name: "新名字", SessionID: "sess2", RunID: "run2",
	})
	subAfterSessionChange, _, _ := getSubjectTx(ctx, s.db, "u1", "sub_b")
	if subAfterSessionChange.SessionID != "sess2" || subAfterSessionChange.RunID != "run2" || subAfterSessionChange.State != botcontract.SubjectRunning {
		t.Fatalf("session change should update run_id and keep state: %+v", subAfterSessionChange)
	}
}

func TestChatSeqLiveHydrationAndOrder(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	it1, _, _ := s.CreateItem(ctx, "u1", &botcontract.BotItem{Title: "card A", Kind: "decision"})
	it2, _, _ := s.CreateItem(ctx, "u1", &botcontract.BotItem{Title: "card B", Kind: "review"})

	var msgs []*botcontract.ChatMessage
	for i := 0; i < 5; i++ {
		m, err := s.AppendChat(ctx, "u1", &botcontract.ChatMessage{
			Role: "assistant", Kind: "decision", Text: fmt.Sprintf("msg %d", i),
			ItemIDs: []string{it1.ID, "missing_item", it2.ID},
			Items:   []botcontract.BotItem{{ID: "stale", Title: "stale snapshot"}},
		})
		if err != nil {
			t.Fatalf("AppendChat: %v", err)
		}
		if m.ID == "" || m.Seq <= 0 || m.CreatedAt == "" || len(m.Items) != 2 {
			t.Fatalf("AppendChat return: %+v", m)
		}
		if i > 0 && m.Seq <= msgs[i-1].Seq {
			t.Fatalf("seq not strictly increasing: %d -> %d", msgs[i-1].Seq, m.Seq)
		}
		msgs = append(msgs, m)

		// data_json in DB must NOT store Items.
		var dataJSON string
		if err := s.db.QueryRowContext(ctx, `SELECT data_json FROM chat_messages WHERE id = ?`, m.ID).Scan(&dataJSON); err != nil {
			t.Fatal(err)
		}
		var rawMap map[string]any
		_ = json.Unmarshal([]byte(dataJSON), &rawMap)
		if _, ok := rawMap["items"]; ok {
			t.Fatalf("data_json contains Items body: %s", dataJSON)
		}
	}

	// Update item state after chat was written -> ListChat must hydrate live item.
	resolved, err := s.UpdateItemState(ctx, "u1", it1.ID, 0, botcontract.ItemStateResolved, &botcontract.Resolution{Action: "approve", Actor: "u"})
	if err != nil {
		t.Fatal(err)
	}
	listed, err := s.ListChat(ctx, "u1", 0, 0)
	if err != nil || len(listed) != 5 {
		t.Fatalf("ListChat: len=%d err=%v", len(listed), err)
	}
	for i, m := range listed {
		if i > 0 && m.Seq <= listed[i-1].Seq {
			t.Fatalf("ListChat not ascending: %d then %d", listed[i-1].Seq, m.Seq)
		}
		if len(m.Items) != 2 || m.Items[0].ID != it1.ID || m.Items[0].State != botcontract.ItemStateResolved || m.Items[0].Version != resolved.Version || m.Items[1].ID != it2.ID {
			t.Fatalf("hydrated Items wrong on msg %d: %+v", i, m.Items)
		}
	}
	gotOne, err := s.GetChat(ctx, "u1", msgs[0].ID)
	if err != nil || gotOne.Items[0].State != botcontract.ItemStateResolved {
		t.Fatalf("GetChat hydration wrong: %+v err=%v", gotOne, err)
	}

	// Pagination with beforeSeq and limit -> most recent N before beforeSeq, ascending.
	page, err := s.ListChat(ctx, "u1", 2, msgs[3].Seq)
	if err != nil || len(page) != 2 || page[0].ID != msgs[1].ID || page[1].ID != msgs[2].ID {
		t.Fatalf("ListChat beforeSeq window wrong: %+v err=%v", page, err)
	}

	// chat.appended events carry matching seq and message payload.
	evs, _ := s.EventsAfter(ctx, "u1", 0, 1000)
	var chatEvents []botcontract.Event
	for _, ev := range evs {
		if ev.Type == botcontract.EventChatAppended {
			chatEvents = append(chatEvents, ev)
		}
	}
	if len(chatEvents) != 5 {
		t.Fatalf("expected 5 chat.appended events, got %d", len(chatEvents))
	}
	for i, ev := range chatEvents {
		if ev.Seq != msgs[i].Seq || int64(ev.Payload["seq"].(float64)) != ev.Seq || ev.Payload["id"] != msgs[i].ID {
			t.Fatalf("chat event %d seq/payload mismatch: ev.Seq=%d payload=%v", i, ev.Seq, ev.Payload["seq"])
		}
	}

	// Tx.InsertChat inside MutateTx.
	var txMsg *botcontract.ChatMessage
	err = s.MutateTx(ctx, "u1", func(tx *Tx) error {
		m := &botcontract.ChatMessage{Role: "user", Kind: "text", Text: "hello"}
		if err := tx.InsertChat(m); err != nil {
			return err
		}
		txMsg = m
		return nil
	})
	if err != nil || txMsg.Seq == 0 {
		t.Fatalf("tx.InsertChat failed: %+v err=%v", txMsg, err)
	}
	emptyChat, _ := s.ListChat(ctx, "no_such_user", 0, 0)
	b, _ := json.Marshal(emptyChat)
	if string(b) != "[]" {
		t.Fatalf("ListChat empty should be [], got %s", b)
	}
}

func widgetByID(t *testing.T, doc *botcontract.LayoutDoc, id string) botcontract.LayoutWidget {
	t.Helper()
	for _, w := range doc.Widgets {
		if w.ID == id {
			return w
		}
	}
	t.Fatalf("widget %s not found in %+v", id, doc)
	return botcontract.LayoutWidget{}
}

func setWidgetPos(doc *botcontract.LayoutDoc, id string, x, y float64) {
	for i := range doc.Widgets {
		if doc.Widgets[i].ID == id {
			doc.Widgets[i].X = x
			doc.Widgets[i].Y = y
			doc.Widgets[i].UpdatedAt = nowISO()
		}
	}
}

func TestLayoutCreateMergeAndConflict(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// Default layout & unsaved version 0.
	d0, v0, err := s.GetLayout(ctx, "u1")
	if err != nil || v0 != 0 || d0.Profile != "desktop" || len(d0.Widgets) != 4 {
		t.Fatalf("default layout wrong: %+v ver=%d err=%v", d0, v0, err)
	}
	wr := widgetByID(t, d0, "w_review_1")
	if wr.Type != "review" || wr.X != 0 || wr.Y != 0 || wr.W != 360 || wr.H != 300 || wr.Collapsed || wr.UpdatedAt == "" {
		t.Fatalf("review default widget wrong: %+v", wr)
	}
	wk := widgetByID(t, d0, "w_kanban_1")
	if wk.X != 380 || wk.W != 640 || wk.H != 300 {
		t.Fatalf("kanban default widget wrong: %+v", wk)
	}

	// Invalid baseVersion on nonexistent row -> VersionConflictError CurrentVersion 1.
	_, _, _, err = s.SaveLayout(ctx, "u1", 5, d0)
	var vce *botcontract.VersionConflictError
	if !errors.As(err, &vce) || vce.CurrentVersion != 1 {
		t.Fatalf("expected VersionConflictError CurrentVersion=1, got %v", err)
	}

	v1, doc1, merged, err := s.SaveLayout(ctx, "u1", 0, d0)
	if err != nil || v1 != 1 || merged {
		t.Fatalf("initial SaveLayout failed: v=%d merged=%v err=%v", v1, merged, err)
	}
	gotDoc, gotV, err := s.GetLayout(ctx, "u1")
	if err != nil || gotV != 1 || len(gotDoc.Widgets) != 4 {
		t.Fatalf("GetLayout after save: v=%d err=%v", gotV, err)
	}

	// baseVersion == curVersion -> direct overwrite, merged=false, version+1.
	direct := cloneLayoutDocPtr(doc1)
	direct.Profile = "mobile"
	v2, _, m2, err := s.SaveLayout(ctx, "u1", 1, direct)
	if err != nil || v2 != 2 || m2 {
		t.Fatalf("equal baseVersion overwrite: v=%d m=%v err=%v", v2, m2, err)
	}

	// Stale base, DIFFERENT widgets (user did not touch review widget; timestamps on review older than cur's).
	baseAtV2 := cloneLayoutDocPtr(direct)
	curAtV2 := cloneLayoutDocPtr(direct)
	// User B edits only kanban and profile remains; sets kanban UpdatedAt later.
	setWidgetPos(baseAtV2, "w_kanban_1", 777, 100)
	baseAtV2.Widgets[1].UpdatedAt = time.Now().Add(2 * time.Second).UTC().Format(time.RFC3339Nano)
	// Meanwhile server A edits review.
	setWidgetPos(curAtV2, "w_review_1", 123, 45)
	vA, _, mA, err := s.SaveLayout(ctx, "u1", v2, curAtV2)
	if err != nil || vA != 3 || mA {
		t.Fatalf("A save: v=%d m=%v err=%v", vA, mA, err)
	}
	vB, docB, mB, err := s.SaveLayout(ctx, "u1", v2, baseAtV2)
	if err != nil || !mB || vB != vA+1 {
		t.Fatalf("B stale merge expected success merged=true, got v=%d m=%v err=%v", vB, mB, err)
	}
	if got := widgetByID(t, docB, "w_review_1").X; got != 123 {
		t.Fatalf("merge lost A's review edit: X=%v", got)
	}
	if got := widgetByID(t, docB, "w_kanban_1").X; got != 777 {
		t.Fatalf("merge lost B's kanban edit: X=%v", got)
	}

	// Same widget stale-base edit -> VersionConflictError with CurrentVersion == current.
	// True conflict requires server to change the SAME widget after baseVersion.
	_, curVerNow, _ := s.GetLayout(ctx, "u1")
	snapAtCur, _, _ := s.GetLayout(ctx, "u1")
	userDoc := cloneLayoutDocPtr(snapAtCur)
	setWidgetPos(userDoc, "w_review_1", 999, 45)
	srvDoc := cloneLayoutDocPtr(snapAtCur)
	setWidgetPos(srvDoc, "w_review_1", 555, 45)
	if _, _, _, err := s.SaveLayout(ctx, "u1", curVerNow, srvDoc); err != nil {
		t.Fatal(err)
	}
	_, curVerAfterSrv, _ := s.GetLayout(ctx, "u1")
	_, _, _, err = s.SaveLayout(ctx, "u1", curVerNow, userDoc)
	if !errors.As(err, &vce) || vce.CurrentVersion != curVerAfterSrv || !errors.Is(err, botcontract.ErrVersionConflict) {
		t.Fatalf("same-widget conflict expected VersionConflictError CurrentVersion=%d, got %v", curVerAfterSrv, err)
	}

	// Concurrent different widgets merge for all 4 writers.
	_, verNow, _ := s.GetLayout(ctx, "u1")
	snapshot, _, _ := s.GetLayout(ctx, "u1")
	ids := []string{"w_review_1", "w_kanban_1", "w_memo_1", "w_pomodoro_1"}
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, len(ids))
	mergedFlags := make([]bool, len(ids))
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			d := cloneLayoutDocPtr(snapshot)
			setWidgetPos(d, id, float64(1000+i*50), float64(50*i))
			<-start
			_, _, m, err := s.SaveLayout(ctx, "u1", verNow, d)
			errs[i] = err
			mergedFlags[i] = m
		}(i, id)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent diff-widget writer %d failed: %v", i, err)
		}
		if !mergedFlags[i] {
			t.Logf("writer %d did not set merged (if it won initial race)", i)
		}
	}
	afterDiff, afterDiffVer, _ := s.GetLayout(ctx, "u1")
	if afterDiffVer != verNow+4 {
		t.Fatalf("expected 4 merged bumps to v%d, got v%d", verNow+4, afterDiffVer)
	}
	for i, id := range ids {
		if got := widgetByID(t, afterDiff, id).X; got != float64(1000+i*50) {
			t.Fatalf("widget %s X=%v after concurrent merge", id, got)
		}
	}

	// Concurrent SAME widget edits: exactly 1 winner, others VersionConflictError.
	_, verSame, _ := s.GetLayout(ctx, "u1")
	sameSnap, _, _ := s.GetLayout(ctx, "u1")
	const C = 10
	start2 := make(chan struct{})
	errsC := make([]error, C)
	var wgC sync.WaitGroup
	for i := 0; i < C; i++ {
		wgC.Add(1)
		go func(i int) {
			defer wgC.Done()
			d := cloneLayoutDocPtr(sameSnap)
			setWidgetPos(d, "w_review_1", float64(2000+i*10), 0)
			<-start2
			_, _, _, err := s.SaveLayout(ctx, "u1", verSame, d)
			errsC[i] = err
		}(i)
	}
	close(start2)
	wgC.Wait()
	okN, conflictN := 0, 0
	for _, e := range errsC {
		if e == nil {
			okN++
		} else if errors.As(e, &vce) {
			conflictN++
		} else {
			t.Fatalf("unexpected error type: %v", e)
		}
	}
	if okN != 1 || conflictN != C-1 {
		t.Fatalf("same-widget concurrent result: ok=%d conflict=%d", okN, conflictN)
	}
}

func cloneLayoutDocPtr(d *botcontract.LayoutDoc) *botcontract.LayoutDoc {
	c := cloneLayoutDoc(d)
	return &c
}

func TestConfirmTokensAndReceipts(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// Receipts: INSERT OR IGNORE and round-trip.
	res1 := &botcontract.ActionResponse{OK: true, Summary: "first", Seq: 12, Items: []botcontract.BotItem{{ID: "x", Title: "t"}}}
	if err := s.SaveActionResult(ctx, "u1", "act-1", "approve_item", res1); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveActionResult(ctx, "u1", "act-1", "approve_item", &botcontract.ActionResponse{OK: false, Summary: "overwrite attempt", Seq: 99}); err != nil {
		t.Fatal(err)
	}
	found, err := s.FindActionResult(ctx, "u1", "act-1")
	if err != nil || found.Summary != "first" || found.Seq != 12 || len(found.Items) != 1 {
		t.Fatalf("FindActionResult not INSERT OR IGNORE / bad decode: %+v err=%v", found, err)
	}
	if _, err := s.FindActionResult(ctx, "u1", "missing"); !errors.Is(err, botcontract.ErrNotFound) {
		t.Fatalf("missing receipt should be ErrNotFound: %v", err)
	}
	// Cross-user isolation on action receipts.
	if _, err := s.FindActionResult(ctx, "u2", "act-1"); !errors.Is(err, botcontract.ErrNotFound) {
		t.Fatalf("receipt should be scoped to user: %v", err)
	}
	// Failed receipts are not terminal: a later success replaces the failure,
	// after which the successful receipt is once again immutable.
	if err := s.SaveActionResult(ctx, "u1", "act-fail", "dispatch", &botcontract.ActionResponse{OK: false, Message: "workers_active"}); err != nil {
		t.Fatal(err)
	}
	failed, err := s.FindActionResult(ctx, "u1", "act-fail")
	if err != nil || failed.OK || failed.Message != "workers_active" {
		t.Fatalf("failed receipt round-trip wrong: %+v err=%v", failed, err)
	}
	if err := s.SaveActionResult(ctx, "u1", "act-fail", "dispatch", &botcontract.ActionResponse{OK: true, Summary: "recovered", Seq: 21}); err != nil {
		t.Fatal(err)
	}
	recovered, err := s.FindActionResult(ctx, "u1", "act-fail")
	if err != nil || !recovered.OK || recovered.Summary != "recovered" || recovered.Seq != 21 {
		t.Fatalf("successful retry should replace failed receipt: %+v err=%v", recovered, err)
	}
	if err := s.SaveActionResult(ctx, "u1", "act-fail", "dispatch", &botcontract.ActionResponse{OK: false, Summary: "late failure"}); err != nil {
		t.Fatal(err)
	}
	kept, err := s.FindActionResult(ctx, "u1", "act-fail")
	if err != nil || !kept.OK || kept.Summary != "recovered" {
		t.Fatalf("successful receipt should stay immutable: %+v err=%v", kept, err)
	}

	// Confirm tokens: sha256 stored, not plaintext.
	if err := s.CreateConfirmToken(ctx, "u1", "plain-secret-123", "hashA", "删除 5 项", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var storedHash string
	if err := s.db.QueryRowContext(ctx, `SELECT token_hash FROM confirm_tokens LIMIT 1`).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	if storedHash == "plain-secret-123" || storedHash != sha256Hex("plain-secret-123") {
		t.Fatalf("token_hash wrong: %s", storedHash)
	}

	// Cross-user attempt fails AND must not consume u1's token.
	if err := s.ConsumeConfirmToken(ctx, "u2", "plain-secret-123", "hashA"); !errors.Is(err, botcontract.ErrConfirmTokenInvalid) {
		t.Fatalf("cross-user consume should fail: %v", err)
	}
	if err := s.ConsumeConfirmToken(ctx, "u1", "plain-secret-123", "hashWrong"); !errors.Is(err, botcontract.ErrConfirmTokenInvalid) {
		t.Fatalf("wrong actionHash should fail: %v", err)
	}

	// Concurrent consume by 10 goroutines: exactly 1 succeeds.
	const N = 10
	start := make(chan struct{})
	var wg sync.WaitGroup
	okCount := atomic.Int32{}
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := s.ConsumeConfirmToken(ctx, "u1", "plain-secret-123", "hashA"); err == nil {
				okCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if okCount.Load() != 1 {
		t.Fatalf("concurrent token consume winners = %d, want 1", okCount.Load())
	}
	// Replay fails.
	if err := s.ConsumeConfirmToken(ctx, "u1", "plain-secret-123", "hashA"); !errors.Is(err, botcontract.ErrConfirmTokenInvalid) {
		t.Fatalf("token replay must fail: %v", err)
	}

	// Expired token fails.
	_ = s.CreateConfirmToken(ctx, "u1", "expired-tok", "hashA", "exp", time.Now().Add(-time.Minute))
	if err := s.ConsumeConfirmToken(ctx, "u1", "expired-tok", "hashA"); !errors.Is(err, botcontract.ErrConfirmTokenInvalid) {
		t.Fatalf("expired token should fail: %v", err)
	}
}

func TestEventsGlobalSeqAndFocusWakeup(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	_, _, _ = s.CreateItem(ctx, "u1", &botcontract.BotItem{Title: "u1 item"})
	_, _, _ = s.CreateItem(ctx, "u2", &botcontract.BotItem{Title: "u2 item"})
	_, _ = s.AppendChat(ctx, "u1", &botcontract.ChatMessage{Role: "user", Text: "hi"})

	l1, err := s.LatestSeq(ctx, "u1")
	l2, _ := s.LatestSeq(ctx, "u2")
	if err != nil || l1 != l2 || l1 < 3 {
		t.Fatalf("LatestSeq should be global: u1=%d u2=%d err=%v", l1, l2, err)
	}
	minSeq, err := s.MinSeq(ctx)
	if err != nil || minSeq != 1 {
		t.Fatalf("MinSeq=%d err=%v, want 1", minSeq, err)
	}
	// Non-object event payload wrapped under "value".
	_ = s.MutateTx(ctx, "u1", func(tx *Tx) error {
		_, err := tx.Event("custom.scalar", "e1", 42)
		return err
	})
	evs, err := s.EventsAfter(ctx, "u1", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	lastEv := evs[len(evs)-1]
	if lastEv.Payload["value"].(float64) != 42 || lastEv.Seq != l1+1 {
		t.Fatalf("scalar payload wrap or global seq wrong: %+v", lastEv)
	}
	firstU1, _ := s.EventsAfter(ctx, "u1", 0, 1)
	if len(firstU1) != 1 || firstU1[0].Seq != 1 {
		t.Fatalf("EventsAfter afterSeq=0 limit=1 should return seq=1: %+v", firstU1)
	}
	// afterSeq is exclusive: u2's event is at seq=2, so next u1 event after seq=1 is seq=3.
	afterOne, _ := s.EventsAfter(ctx, "u1", 1, 1)
	if len(afterOne) != 1 || afterOne[0].Seq != 3 || afterOne[0].UserID != "u1" {
		t.Fatalf("EventsAfter afterSeq=1 limit=1 should return u1 seq=3: %+v", afterOne)
	}

	// Focus & wakeups.
	f0, err := s.GetFocus(ctx, "u1")
	if err != nil || f0.Active {
		t.Fatalf("initial focus: %+v err=%v", f0, err)
	}
	until := time.Now().Add(25 * time.Minute).UTC().Truncate(time.Second)
	f1, err := s.SetFocus(ctx, "u1", true, &until)
	if err != nil || !f1.Active || f1.Until != timeToISO(until) {
		t.Fatalf("SetFocus: %+v err=%v", f1, err)
	}
	f1Get, _ := s.GetFocus(ctx, "u1")
	if f1Get != f1 {
		t.Fatalf("GetFocus != SetFocus: %+v vs %+v", f1Get, f1)
	}
	evsF, _ := s.EventsAfter(ctx, "u1", lastEv.Seq, 100)
	var focusEvFound bool
	for _, ev := range evsF {
		if ev.Type == botcontract.EventFocusUpdated && ev.Payload["active"] == true {
			focusEvFound = true
		}
	}
	if !focusEvFound {
		t.Fatal("focus.updated event missing")
	}

	base := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	for i := 1; i <= 3; i++ {
		w := &botcontract.Wakeup{Title: fmt.Sprintf("w%d", i), DueAt: timeToISO(base.Add(time.Duration(i) * time.Hour))}
		if err := s.CreateWakeup(ctx, "u1", w); err != nil || w.ID == "" {
			t.Fatalf("CreateWakeup: %v", err)
		}
	}
	allW, _ := s.ListWakeups(ctx, "u1", time.Time{}, time.Time{})
	if len(allW) != 3 || allW[0].Title != "w1" || allW[2].Title != "w3" {
		t.Fatalf("ListWakeups order: %+v", allW)
	}
	rngW, _ := s.ListWakeups(ctx, "u1", base.Add(90*time.Minute), base.Add(150*time.Minute))
	if len(rngW) != 1 || rngW[0].Title != "w2" {
		t.Fatalf("ListWakeups from/to filter: %+v", rngW)
	}
}

func TestBootstrapSnapshotAndEmptySlices(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const u = "u_boot"

	// Empty user: non-nil slices (JSON arrays, never null).
	bEmpty, seqEmpty, err := s.Bootstrap(ctx, "empty_user")
	if err != nil {
		t.Fatal(err)
	}
	if seqEmpty != 0 || bEmpty.Subjects == nil || bEmpty.Items == nil || bEmpty.Runs == nil || bEmpty.Messages == nil || bEmpty.Wakeups == nil {
		t.Fatalf("empty bootstrap slices/seq: %+v seq=%d", bEmpty, seqEmpty)
	}
	rawEmpty, _ := json.Marshal(bEmpty)
	var mEmpty map[string]any
	_ = json.Unmarshal(rawEmpty, &mEmpty)
	for _, k := range []string{"subjects", "items", "runs", "wakeups", "messages"} {
		if _, ok := mEmpty[k].([]any); !ok {
			t.Fatalf("BootstrapData.%s not JSON array: %v", k, mEmpty[k])
		}
	}

	// Subjects.
	_ = s.UpsertSubjectSpec(ctx, u, botcontract.Subject{Key: "b_sub", Name: "B"})
	_ = s.UpsertSubjectSpec(ctx, u, botcontract.Subject{Key: "a_sub", Name: "A"})

	// Items: 4 active + 35 closed.
	var activeIDs []string
	for i := 0; i < 4; i++ {
		it, _, err := s.CreateItem(ctx, u, &botcontract.BotItem{Title: fmt.Sprintf("active %d", i), Kind: "review"})
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			it, err = s.SnoozeItem(ctx, u, it.ID, it.Version, time.Now().Add(time.Hour))
			if err != nil {
				t.Fatal(err)
			}
		}
		activeIDs = append(activeIDs, it.ID)
	}
	for i := 0; i < 35; i++ {
		it, _, _ := s.CreateItem(ctx, u, &botcontract.BotItem{Title: fmt.Sprintf("closed %d", i)})
		if _, err := s.UpdateItemState(ctx, u, it.ID, 0, botcontract.ItemStateResolved, nil); err != nil {
			t.Fatal(err)
		}
	}

	// Runs: 3 active + 60 completed.
	for i := 0; i < 3; i++ {
		st := botcontract.RunStateRunning
		if i%2 == 0 {
			st = botcontract.RunStateQueued
		}
		_ = s.CreateRun(ctx, u, &botcontract.Run{ID: fmt.Sprintf("run_act_%d", i), State: st})
	}
	for i := 0; i < 60; i++ {
		r := &botcontract.Run{State: botcontract.RunStateCompleted}
		if err := s.CreateRun(ctx, u, r); err != nil {
			t.Fatal(err)
		}
	}

	// Layout, focus, wakeups.
	vLayout, _, _, err := s.SaveLayout(ctx, u, 0, defaultDoc())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = s.SetFocus(ctx, u, true, nil)
	_ = s.CreateWakeup(ctx, u, &botcontract.Wakeup{Title: "wakeup1"})

	// Chat: 55 messages; first message references an active item that we resolve later.
	for i := 0; i < 55; i++ {
		itemIDs := []string{activeIDs[0], activeIDs[1], "nonexistent_item"}
		_, err := s.AppendChat(ctx, u, &botcontract.ChatMessage{Role: "user", Kind: "text", Text: fmt.Sprintf("m%d", i), ItemIDs: itemIDs})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Resolve activeIDs[0] AFTER chat insertion to verify hydration uses live DB state.
	resolvedFirst, err := s.UpdateItemState(ctx, u, activeIDs[0], 0, botcontract.ItemStateResolved, nil)
	if err != nil {
		t.Fatal(err)
	}

	data, lastSeq, err := s.Bootstrap(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	globalLatest, _ := s.LatestSeq(ctx, u)
	if lastSeq != globalLatest {
		t.Fatalf("Bootstrap lastSeq=%d != LatestSeq=%d", lastSeq, globalLatest)
	}
	// All user events must have seq <= lastSeq.
	uEvs, _ := s.EventsAfter(ctx, u, 0, 100000)
	if len(uEvs) > 0 && uEvs[len(uEvs)-1].Seq > lastSeq {
		t.Fatalf("Bootstrap snapshot older than emitted events: last event seq=%d lastSeq=%d", uEvs[len(uEvs)-1].Seq, lastSeq)
	}

	if len(data.Subjects) != 2 || data.Subjects[0].Key != "a_sub" {
		t.Fatalf("Bootstrap subjects: %+v", data.Subjects)
	}
	// Items: active now = 3 (one resolved) + 30 closed.
	wantActive := 3
	gotActive := 0
	gotClosed := 0
	foundResolvedFirst := false
	for _, it := range data.Items {
		switch it.State {
		case botcontract.ItemStateNeedsYou, botcontract.ItemStateSnoozed:
			gotActive++
		case botcontract.ItemStateResolved, botcontract.ItemStateSupersede:
			gotClosed++
			if it.ID == activeIDs[0] {
				foundResolvedFirst = true
			}
		}
	}
	if gotActive != wantActive || gotClosed != 30 || !foundResolvedFirst {
		t.Fatalf("Bootstrap items active=%d closed=%d foundResolved=%v", gotActive, gotClosed, foundResolvedFirst)
	}
	// Runs: 3 active included + recent 50 -> 53 (active 3 not in latest 50 because 60 newer completed exist).
	if len(data.Runs) != 53 {
		t.Fatalf("Bootstrap runs len=%d, want 53 (3 active + 50 recent)", len(data.Runs))
	}
	runSet := map[string]bool{}
	for _, r := range data.Runs {
		runSet[r.ID] = true
	}
	for i := 0; i < 3; i++ {
		if !runSet[fmt.Sprintf("run_act_%d", i)] {
			t.Fatalf("active run %d missing in Bootstrap", i)
		}
	}
	if len(data.Messages) != 50 {
		t.Fatalf("Bootstrap messages len=%d, want 50", len(data.Messages))
	}
	if !data.MessagesHasMore {
		t.Fatal("Bootstrap with 55 chat rows should report messagesHasMore=true")
	}
	for i := 1; i < len(data.Messages); i++ {
		if data.Messages[i].Seq <= data.Messages[i-1].Seq {
			t.Fatal("Bootstrap messages not ascending by seq")
		}
	}
	// First of the 50 messages is overall message index 5; find the last message and verify live Items.
	lastM := data.Messages[len(data.Messages)-1]
	if len(lastM.Items) != 2 {
		t.Fatalf("Bootstrap message hydration skipped existing/failed missing: %+v", lastM.Items)
	}
	// Item activeIDs[1] is snoozed -> check hydrated state is snoozed.
	var seenSnoozed bool
	for _, it := range lastM.Items {
		if it.ID == activeIDs[1] && it.State == botcontract.ItemStateSnoozed {
			seenSnoozed = true
		}
	}
	if !seenSnoozed {
		t.Fatalf("Bootstrap message item state not live (want snoozed): %+v", lastM.Items)
	}
	if data.LayoutVersion != vLayout || len(data.Layout.Widgets) != 4 || !data.Focus.Active || len(data.Wakeups) != 1 || data.ServerTime == "" {
		t.Fatalf("Bootstrap layout/focus/wakeups mismatch: layoutV=%d focus=%+v wakeups=%d", data.LayoutVersion, data.Focus, len(data.Wakeups))
	}
	_ = resolvedFirst
}

func TestConcurrentMixedReadWriteNoDeadlock(t *testing.T) {
	s := openTestStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	done := make(chan error, 8)
	var wg sync.WaitGroup
	// 4 writers
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			uid := fmt.Sprintf("u%d", w%2)
			for i := 0; i < 25; i++ {
				it, _, err := s.CreateItem(ctx, uid, &botcontract.BotItem{Kind: "decision", Title: fmt.Sprintf("w%d-%d", w, i)})
				if err != nil {
					done <- err
					return
				}
				if _, err := s.AppendChat(ctx, uid, &botcontract.ChatMessage{Role: "assistant", Kind: "decision", ItemIDs: []string{it.ID}}); err != nil {
					done <- err
					return
				}
				if _, _, err := s.AnswerQuestionForItem(ctx, uid, it.ID, "", "ok", it.Version, "bot"); err != nil {
					done <- err
					return
				}
				if _, err := s.UpsertSubjects(ctx, uid, []botcontract.Subject{{Key: "k1", Kind: "bot", State: botcontract.SubjectRunning, Bubble: fmt.Sprintf("b%d", i)}}); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}(w)
	}
	// 4 readers (Bootstrap, ListChat, ListItems, EventsAfter, GetLayout concurrently)
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func(r int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				uid := fmt.Sprintf("u%d", r%2)
				if _, _, err := s.Bootstrap(ctx, uid); err != nil {
					done <- err
					return
				}
				if _, err := s.ListChat(ctx, uid, 20, 0); err != nil {
					done <- err
					return
				}
				if _, err := s.ListItems(ctx, uid, nil); err != nil {
					done <- err
					return
				}
				if _, err := s.EventsAfter(ctx, uid, 0, 100); err != nil {
					done <- err
					return
				}
				if _, _, err := s.GetLayout(ctx, uid); err != nil {
					done <- err
					return
				}
			}
			done <- nil
		}(r)
	}
	go func() { wg.Wait(); close(done) }()
	for err := range done {
		if err != nil {
			t.Fatalf("concurrent mixed IO error: %v (ctx=%v)", err, ctx.Err())
		}
	}
}

func TestBootstrapWithLimitPaginationMetadata(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	uid := "u_boot_limit"
	for i := 0; i < 12; i++ {
		if _, err := s.AppendChat(ctx, uid, &botcontract.ChatMessage{
			Role: "user", Kind: "text", Text: fmt.Sprintf("m%d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}

	page5, _, err := s.BootstrapWithLimit(ctx, uid, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(page5.Messages) != 5 || !page5.MessagesHasMore {
		t.Fatalf("limit=5: len=%d hasMore=%v", len(page5.Messages), page5.MessagesHasMore)
	}
	if page5.Messages[0].Text != "m7" || page5.Messages[4].Text != "m11" {
		t.Fatalf("limit=5: expected latest page m7..m11, got %q..%q", page5.Messages[0].Text, page5.Messages[4].Text)
	}
	for i := 1; i < len(page5.Messages); i++ {
		if page5.Messages[i].Seq <= page5.Messages[i-1].Seq {
			t.Fatal("limit=5 messages not ascending by seq")
		}
	}

	exact, _, err := s.BootstrapWithLimit(ctx, uid, 12)
	if err != nil {
		t.Fatal(err)
	}
	if len(exact.Messages) != 12 || exact.MessagesHasMore {
		t.Fatalf("limit=12 exact: len=%d hasMore=%v", len(exact.Messages), exact.MessagesHasMore)
	}

	def, _, err := s.Bootstrap(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if len(def.Messages) != 12 || def.MessagesHasMore {
		t.Fatalf("default Bootstrap: len=%d hasMore=%v", len(def.Messages), def.MessagesHasMore)
	}
}
