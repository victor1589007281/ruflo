package sdag

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/remotecontrol"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

type submitCall struct {
	req      *http.Request
	sid      string
	msg      sessionapi.WorkerIncoming
	headerOK bool
	ctxOK    bool
}

type fakeBunnyWorkers struct {
	workers      []sessionapi.WorkerInfo
	submits      []submitCall
	submitResult *sessionapi.WorkerSubmission
	submitErr    error
	cancelCalls  []string // sid|workerID|source
}

func (f *fakeBunnyWorkers) ListWorkers(_ string) ([]sessionapi.WorkerInfo, error) {
	return append([]sessionapi.WorkerInfo(nil), f.workers...), nil
}

func (f *fakeBunnyWorkers) SubmitWorkerMessage(r *http.Request, sid string, msg sessionapi.WorkerIncoming) (*sessionapi.WorkerSubmission, error) {
	sc := submitCall{req: r, sid: sid, msg: msg}
	if r != nil {
		sc.headerOK = r.Header != nil
		sc.ctxOK = r.Context() != nil
	}
	f.submits = append(f.submits, sc)
	if f.submitErr != nil {
		return nil, f.submitErr
	}
	if f.submitResult != nil {
		cp := *f.submitResult
		return &cp, nil
	}
	wid := msg.WorkerID
	if wid == "" {
		wid = "spawned-worker"
	}
	return &sessionapi.WorkerSubmission{MessageID: "m-" + msg.TurnKey, WorkerID: wid, Mode: "next_turn"}, nil
}

func (f *fakeBunnyWorkers) CancelWorkerTurn(sid, wid, source string) error {
	f.cancelCalls = append(f.cancelCalls, sid+"|"+wid+"|"+source)
	return nil
}

func TestBunnySendTurnWorkerAffinityAndCwd(t *testing.T) {
	now := time.Now()
	w := &fakeBunnyWorkers{
		workers: []sessionapi.WorkerInfo{
			{WorkerID: "old-worker", State: "idle", LastActive: now.Add(-time.Hour), Worktree: &sessionapi.WorktreeView{Path: "/wt/old"}},
			{WorkerID: "stopped-recent", State: "stopped", LastActive: now.Add(time.Minute)},
			{WorkerID: "recent-worker", State: "idle", LastActive: now, Worktree: &sessionapi.WorktreeView{Path: "/wt/recent"}},
		},
	}
	d := NewNodeDriver(DriverDeps{Workers: w})

	// No explicit worker: picks most recent NON-stopped worker ("recent-worker").
	rec, err := d.SendTurn(context.Background(), SessionTarget{SessionID: "sess", ExecutionTrack: "bunny"},
		TurnRequest{IdemKey: "turn-k1", Text: "build it", Source: "goal"})
	if err != nil {
		t.Fatalf("SendTurn err: %v", err)
	}
	if len(w.submits) != 1 {
		t.Fatalf("expected 1 submit, got %d", len(w.submits))
	}
	msg := w.submits[0].msg
	if msg.Source != "sdag" || msg.From != "sdag" {
		t.Fatalf("Source/From must be sdag: %+v", msg)
	}
	if msg.TurnKey != "turn-k1" || msg.ID != "turn-k1" {
		t.Fatalf("TurnKey/ID mismatch: %+v", msg)
	}
	if msg.Delivery != "next_turn" || msg.WorkerID != "recent-worker" {
		t.Fatalf("delivery/worker mismatch: %+v", msg)
	}
	if !w.submits[0].headerOK || !w.submits[0].ctxOK {
		t.Fatalf("http request to SubmitWorkerMessage must be non-nil with Header and Context")
	}
	if rec.WorkerID != "recent-worker" || rec.ResolvedCwd != "/wt/recent" || rec.TurnKey != "turn-k1" {
		t.Fatalf("receipt mismatch: %+v", rec)
	}

	// req.WorkerID takes precedence over target.WorkerID; ResolvedCwd from worktree.
	rec2, err := d.SendTurn(context.Background(), SessionTarget{SessionID: "sess", ExecutionTrack: "bunny", WorkerID: "recent-worker"},
		TurnRequest{IdemKey: "k2", Text: "hi", WorkerID: "old-worker", Delivery: "queue"})
	if err != nil || w.submits[1].msg.WorkerID != "old-worker" || w.submits[1].msg.Delivery != "queue" {
		t.Fatalf("explicit worker/delivery not honored: %+v err=%v", w.submits[1].msg, err)
	}
	if rec2.ResolvedCwd != "/wt/old" {
		t.Fatalf("ResolvedCwd = %q, want /wt/old", rec2.ResolvedCwd)
	}

	// When no live worker exists, passes "" so bunny can spawn a new worker, and
	// receipt reflects the newly returned WorkerID + its worktree.
	w2 := &fakeBunnyWorkers{
		workers:      []sessionapi.WorkerInfo{{WorkerID: "dead", State: "stopped", LastActive: now}},
		submitResult: &sessionapi.WorkerSubmission{MessageID: "msg-new", WorkerID: "brand-new", Mode: "new_worker"},
	}
	w2.workers = append(w2.workers, sessionapi.WorkerInfo{
		WorkerID: "brand-new", State: "running", LastActive: now,
		Worktree: &sessionapi.WorktreeView{Path: "/wt/brand-new"},
	})
	// Only return "dead" and "brand-new" on second lookup (worktree lookup).
	d2 := NewNodeDriver(DriverDeps{Workers: w2})
	// Make ListWorkers not pre-match brand-new before spawn: use submitResult path directly.
	rec3, err := d2.SendTurn(context.Background(), SessionTarget{SessionID: "sess", ExecutionTrack: "bunny"},
		TurnRequest{IdemKey: "k3", Text: "spawn please"})
	if err != nil {
		t.Fatal(err)
	}
	if rec3.WorkerID != "brand-new" {
		t.Fatalf("expected spawned WorkerID brand-new, got %+v", rec3)
	}
}

func TestBunnySendTurnSpawnsWhenOnlyStoppedWorkers(t *testing.T) {
	w := &fakeBunnyWorkers{
		workers: []sessionapi.WorkerInfo{{WorkerID: "stopped1", State: "stopped", LastActive: time.Now()}},
	}
	d := NewBunnyDriver(DriverDeps{Workers: w})
	rec, err := d.SendTurn(context.Background(), SessionTarget{SessionID: "s"}, TurnRequest{IdemKey: "k", Text: "go"})
	if err != nil {
		t.Fatal(err)
	}
	if w.submits[0].msg.WorkerID != "" {
		t.Fatalf("expected empty workerID to trigger spawn, got %q", w.submits[0].msg.WorkerID)
	}
	if rec.WorkerID != "spawned-worker" {
		t.Fatalf("expected fake spawned-worker, got %q", rec.WorkerID)
	}
}

func TestBunnyInspectWorkerIsolation(t *testing.T) {
	w := &fakeBunnyWorkers{
		workers: []sessionapi.WorkerInfo{
			{WorkerID: "w-target", State: "idle", CurrentMessageID: ""},
			{WorkerID: "w-other", State: "running", CurrentMessageID: "other-turn", ModelAlias: "other-m"},
			{WorkerID: "w-third", State: "waiting_user", CurrentMessageID: "third-turn"},
			{WorkerID: "w-idle2", State: "idle"},
		},
	}
	d := NewNodeDriver(DriverDeps{
		Workers: w,
		SessionInfo: func(sid string) (string, string, string) {
			return "acceptEdits", "model-info", "/cwd-info"
		},
	})

	// Target worker is idle while OTHER workers run -> TurnRunning must be false.
	insp, err := d.Inspect(context.Background(), SessionTarget{SessionID: "s", ExecutionTrack: "bunny", WorkerID: "w-target"})
	if err != nil {
		t.Fatal(err)
	}
	if insp.TurnRunning || insp.RunningTurnID != "" {
		t.Fatalf("mis-attributed another worker's turn to target: %+v", insp)
	}
	if insp.BackgroundTasks != 2 {
		t.Fatalf("BackgroundTasks = %d, want 2", insp.BackgroundTasks)
	}
	if insp.PermMode != "acceptEdits" {
		t.Fatalf("PermMode = %q, want acceptEdits", insp.PermMode)
	}

	// Now target worker running -> TurnRunning=true and only other running counted in BackgroundTasks.
	w.workers[0].State = "running"
	w.workers[0].CurrentMessageID = "target-turn"
	w.workers[0].ModelAlias = "m-target"
	w.workers[0].Worktree = &sessionapi.WorktreeView{Path: "/wt/target"}
	insp2, err := d.Inspect(context.Background(), SessionTarget{SessionID: "s", ExecutionTrack: "bunny", WorkerID: "w-target"})
	if err != nil {
		t.Fatal(err)
	}
	if !insp2.TurnRunning || insp2.RunningTurnID != "target-turn" {
		t.Fatalf("target running not detected: %+v", insp2)
	}
	if insp2.BackgroundTasks != 2 {
		t.Fatalf("BackgroundTasks = %d, want 2 (other running + third waiting_user)", insp2.BackgroundTasks)
	}
	if insp2.Cwd != "/wt/target" {
		t.Fatalf("Cwd should come from target worker worktree: %+v", insp2)
	}

	// Interrupt specific worker.
	if err := d.Interrupt(context.Background(), SessionTarget{SessionID: "s", ExecutionTrack: "bunny", WorkerID: "w-target"}, "target-turn", "", ""); err != nil {
		t.Fatal(err)
	}
	if len(w.cancelCalls) != 1 || w.cancelCalls[0] != "s|w-target|sdag" {
		t.Fatalf("CancelWorkerTurn calls = %v", w.cancelCalls)
	}
}

func TestMultiDriverRoutesByTrack(t *testing.T) {
	w := &fakeBunnyWorkers{}
	eng := &baseRCEngine{}
	rc := &fakeRCManager{engines: map[string]remotecontrol.TurnEngine{"rc-sess": eng}}
	d := NewNodeDriver(DriverDeps{RC: rc, Workers: w})

	// Bunny track -> Workers.SubmitWorkerMessage.
	if _, err := d.SendTurn(context.Background(), SessionTarget{SessionID: "b-sess", ExecutionTrack: "bunny"}, TurnRequest{IdemKey: "b1", Text: "bunny"}); err != nil {
		t.Fatal(err)
	}
	if len(w.submits) != 1 {
		t.Fatalf("bunny track did not route to bunny driver")
	}
	// "" and "rc" tracks -> RC PostMessageWithOptions.
	if _, err := d.SendTurn(context.Background(), SessionTarget{SessionID: "rc-sess", ExecutionTrack: "rc"}, TurnRequest{IdemKey: "r1", Text: "rc"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.SendTurn(context.Background(), SessionTarget{SessionID: "rc-sess"}, TurnRequest{IdemKey: "r2", Text: "default"}); err != nil {
		t.Fatal(err)
	}
	if eng.plainCalls != 2 {
		t.Fatalf("rc track turns not routed to RC (plainCalls=%d)", eng.plainCalls)
	}
}
