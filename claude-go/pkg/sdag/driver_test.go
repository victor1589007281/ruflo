package sdag

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/goal"
	"github.com/anthropic/claude-go/pkg/remotecontrol"
)

type baseRCEngine struct {
	snap        *remotecontrol.PersistedState
	lastText    string
	lastTurnKey string
	plainCalls  int
	result      *remotecontrol.PostMessageResult
	postErr     error
	intTurnKeys []string
}

func (e *baseRCEngine) Ensure(context.Context, remotecontrol.SessionConfig) error { return nil }
func (e *baseRCEngine) PostMessage(_ context.Context, text, turnKey string, _ []remotecontrol.Attachment, _ []remotecontrol.AllowRule) (*remotecontrol.PostMessageResult, error) {
	e.plainCalls++
	e.lastText, e.lastTurnKey = text, turnKey
	if e.result != nil || e.postErr != nil {
		return e.result, e.postErr
	}
	return &remotecontrol.PostMessageResult{TurnID: "turn-plain", ItemID: "item-1"}, nil
}
func (e *baseRCEngine) Inject(context.Context, string, string) (bool, string, error) {
	return false, "", nil
}
func (e *baseRCEngine) Interrupt(_ context.Context, _, _, turnKey string) error {
	e.intTurnKeys = append(e.intTurnKeys, turnKey)
	return nil
}
func (e *baseRCEngine) UpdateConfig(context.Context, remotecontrol.ConfigPatch) (*remotecontrol.ConfigResult, error) {
	return nil, nil
}
func (e *baseRCEngine) DismissInterrupt(context.Context) error { return nil }
func (e *baseRCEngine) Resume(context.Context, string) (*remotecontrol.PostMessageResult, error) {
	return nil, nil
}
func (e *baseRCEngine) Handoff(context.Context, string, bool) ([]remotecontrol.OutboxItem, bool, error) {
	return nil, false, nil
}
func (e *baseRCEngine) Snapshot() *remotecontrol.PersistedState { return e.snap }
func (e *baseRCEngine) Subscribe(*uint64, int) (<-chan remotecontrol.Frame, func()) {
	return make(chan remotecontrol.Frame), func() {}
}
func (e *baseRCEngine) BindOwner(string, string) (*remotecontrol.PersistedState, error) {
	return nil, nil
}
func (e *baseRCEngine) Dispose(context.Context, bool) {}

type optionsRCEngine struct {
	*baseRCEngine
	lastOpts     *remotecontrol.PostMessageOptions
	optTurnID    string
	intReqs      []remotecontrol.InterruptRequest
	intReasonErr error
}

func (e *optionsRCEngine) PostMessageWithOptions(_ context.Context, text, turnKey string, _ []remotecontrol.Attachment, _ []remotecontrol.AllowRule, _ *budget.Contract, opts remotecontrol.PostMessageOptions) (*remotecontrol.PostMessageResult, error) {
	e.lastText, e.lastTurnKey = text, turnKey
	cp := opts
	e.lastOpts = &cp
	if e.optTurnID != "" {
		return &remotecontrol.PostMessageResult{TurnID: e.optTurnID, ItemID: "item-opt"}, nil
	}
	return &remotecontrol.PostMessageResult{ItemID: "item-opt-only"}, nil
}

func (e *optionsRCEngine) InterruptWithReason(_ context.Context, req remotecontrol.InterruptRequest) (remotecontrol.InterruptResult, error) {
	e.intReqs = append(e.intReqs, req)
	return remotecontrol.InterruptResult{Acked: true}, e.intReasonErr
}

type fakeRCManager struct {
	mu      sync.Mutex
	engines map[string]remotecontrol.TurnEngine
	ensErr  error
}

func (m *fakeRCManager) EnsureLocalTurnEngine(sid string) (remotecontrol.TurnEngine, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ensErr != nil {
		return nil, m.ensErr
	}
	if te, ok := m.engines[sid]; ok {
		return te, nil
	}
	return nil, errors.New("session not found")
}

func (m *fakeRCManager) LocalTurnEngine(sid string) (remotecontrol.TurnEngine, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	te, ok := m.engines[sid]
	return te, ok
}

type fakeGoalManager struct {
	setCalls []goal.SetGoalInput
	sid      string
	st       goal.GoalState
	found    bool
	err      error
}

func (g *fakeGoalManager) SetGoal(_ context.Context, sid string, in goal.SetGoalInput) (goal.GoalState, error) {
	g.sid = sid
	g.setCalls = append(g.setCalls, in)
	if g.err != nil {
		return goal.GoalState{}, g.err
	}
	if g.st.GoalID == "" {
		g.st.GoalID = "goal-test-1"
	}
	g.st.Status = goal.StatusActive
	g.found = true
	return g.st, nil
}

func (g *fakeGoalManager) GetGoal(_ context.Context, _ string) (goal.GoalState, bool, error) {
	return g.st, g.found, g.err
}

var (
	_ remotecontrol.TurnEngine               = (*baseRCEngine)(nil)
	_ remotecontrol.OptionsPostMessageEngine = (*optionsRCEngine)(nil)
	_ remotecontrol.InterruptReasonEngine    = (*optionsRCEngine)(nil)
)

func TestRCDriverSendTurnSourceAndBudget(t *testing.T) {
	base := &baseRCEngine{}
	ope := &optionsRCEngine{baseRCEngine: base, optTurnID: "turn-42"}
	rc := &fakeRCManager{engines: map[string]remotecontrol.TurnEngine{"s1": ope}}
	d := NewNodeDriver(DriverDeps{RC: rc})

	// Even with req.Source == "goal", source must be "sdag".
	rec, err := d.SendTurn(context.Background(), SessionTarget{SessionID: "s1", ExecutionTrack: "rc", Cwd: "/work"},
		TurnRequest{
			IdemKey: "sdag-node-1", Text: "do work", Source: "goal",
			Budget: &TurnBudget{MaxTurns: 5, MaxTokens: 1234, WallTimeoutSec: 60},
		})
	if err != nil {
		t.Fatalf("SendTurn err: %v", err)
	}
	if rec.TurnID != "turn-42" || rec.TurnKey != "sdag-node-1" {
		t.Fatalf("receipt = %+v", rec)
	}
	opts := ope.lastOpts
	if opts == nil || opts.Source != "sdag" {
		t.Fatalf("opts.Source = %+v, want sdag", opts)
	}
	if !opts.PreserveUserInterrupt {
		t.Fatalf("PreserveUserInterrupt must be true")
	}
	if opts.ExplicitBudget == nil || opts.ExplicitBudget.RunMaxTokens != 1234 || opts.ExplicitBudget.MaxTurns != 5 || opts.ExplicitBudget.WallTimeoutSec != 60 {
		t.Fatalf("ExplicitBudget = %+v", opts.ExplicitBudget)
	}
	if base.lastTurnKey != "sdag-node-1" || base.lastText != "do work" {
		t.Fatalf("post args: key=%q text=%q", base.lastTurnKey, base.lastText)
	}

	// Fallback plain PostMessage when engine does not implement OptionsPostMessageEngine.
	base2 := &baseRCEngine{}
	rc2 := &fakeRCManager{engines: map[string]remotecontrol.TurnEngine{"s2": base2}}
	d2 := NewNodeDriver(DriverDeps{RC: rc2})
	rec2, err := d2.SendTurn(context.Background(), SessionTarget{SessionID: "s2", ExecutionTrack: "rc"},
		TurnRequest{IdemKey: "k2", Text: "hello", Source: "interactive"})
	if err != nil || base2.plainCalls != 1 || rec2.TurnID != "turn-plain" || rec2.TurnKey != "k2" {
		t.Fatalf("fallback failed: rec=%+v plain=%d err=%v", rec2, base2.plainCalls, err)
	}
}

func TestRCDriverInspectAndInterrupt(t *testing.T) {
	eng := &baseRCEngine{
		snap: &remotecontrol.PersistedState{
			Busy: true,
			Turn: &remotecontrol.TurnInfo{ID: "turn-busy"},
			Outbox: []remotecontrol.OutboxItem{
				{TurnID: "turn-busy", TurnKey: "key-busy", Status: "running"},
				{TurnID: "turn-q", TurnKey: "key-q", Status: "queued"},
			},
			Interrupted: &remotecontrol.InterruptedInfo{Reason: "user_interrupt"},
			Config:      remotecontrol.SessionConfig{Model: "m-rc", Cwd: "/rc-cwd", PermMode: "default"},
		},
	}
	eng.snap.Activity.Tasks = append(eng.snap.Activity.Tasks,
		remotecontrol.TaskActivity{Status: "running"},
		remotecontrol.TaskActivity{Status: "completed"},
		remotecontrol.TaskActivity{Status: "in_progress"},
	)
	rc := &fakeRCManager{engines: map[string]remotecontrol.TurnEngine{"s1": eng}}
	d := NewNodeDriver(DriverDeps{RC: rc})

	insp, err := d.Inspect(context.Background(), SessionTarget{SessionID: "s1", ExecutionTrack: "rc"})
	if err != nil {
		t.Fatal(err)
	}
	if !insp.TurnRunning || insp.RunningTurnID != "turn-busy" || insp.RunningTurnKey != "key-busy" {
		t.Fatalf("running inspect mismatch: %+v", insp)
	}
	if !insp.UserInterrupted || insp.BackgroundTasks != 2 {
		t.Fatalf("interrupted/bg tasks mismatch: %+v", insp)
	}
	if insp.Model != "m-rc" || insp.Cwd != "/rc-cwd" || insp.PermMode != "default" {
		t.Fatalf("config fields mismatch: %+v", insp)
	}

	if err := d.Interrupt(context.Background(), SessionTarget{SessionID: "s1"}, "turn-busy", "key-busy", ""); err != nil {
		t.Fatal(err)
	}
	// InterruptWithReason path on options engine:
	ope := &optionsRCEngine{baseRCEngine: &baseRCEngine{}}
	rc2 := &fakeRCManager{engines: map[string]remotecontrol.TurnEngine{"s1": ope}}
	d2 := NewNodeDriver(DriverDeps{RC: rc2})
	if err := d2.Interrupt(context.Background(), SessionTarget{SessionID: "s1"}, "turn-x", "key-x", ""); err != nil {
		t.Fatal(err)
	}
	if len(ope.intReqs) != 1 || ope.intReqs[0].Source != "sdag" || ope.intReqs[0].ExpectedTurnID != "turn-x" || ope.intReqs[0].TurnKey != "key-x" {
		t.Fatalf("interrupt requests: %+v", ope.intReqs)
	}
}

func TestGoalModeAndClearedNeverMet(t *testing.T) {
	eng := &baseRCEngine{}
	rc := &fakeRCManager{engines: map[string]remotecontrol.TurnEngine{"s1": eng}}
	gm := &fakeGoalManager{found: true, st: goal.GoalState{GoalID: "g-1", Status: goal.StatusCleared, LastUnfinished: true, LastFailing: "check failed"}}
	d := NewNodeDriver(DriverDeps{RC: rc, Goal: gm})

	// GetGoal before SetGoal: tombstone cleared must remain "cleared".
	snap, err := d.GetGoal(context.Background(), SessionTarget{SessionID: "s1", ExecutionTrack: "rc"})
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Found || snap.Status != "cleared" || !snap.Unfinished || snap.Failing != "check failed" {
		t.Fatalf("cleared goal snapshot corrupted: %+v", snap)
	}

	// SetGoal direct API.
	gm.st = goal.GoalState{GoalID: "g-2", ActiveTurnID: "at-1", ActiveTurnKey: "goal:g-2:1"}
	gid, err := d.SetGoal(context.Background(), SessionTarget{SessionID: "s1", ExecutionTrack: "rc"},
		"all tests pass", &TurnBudget{MaxTokens: 5000, MaxTurns: 10})
	if err != nil || gid != "g-2" {
		t.Fatalf("SetGoal gid=%q err=%v", gid, err)
	}
	lastIn := gm.setCalls[len(gm.setCalls)-1]
	if lastIn.Plane != goal.PlaneRC || lastIn.SliceBudget == nil || lastIn.SliceBudget.MaxTokens != 5000 {
		t.Fatalf("SetGoalInput = %+v", lastIn)
	}

	// SendTurn with Mode == "goal" delegates to SetGoal (not raw PostMessage).
	rec, err := d.SendTurn(context.Background(), SessionTarget{SessionID: "s1", ExecutionTrack: "rc"},
		TurnRequest{Mode: "goal", IdemKey: "ik", GoalCondition: "ship it", Text: "fallback"})
	if err != nil || rec.GoalID != "g-2" || eng.plainCalls != 0 {
		t.Fatalf("goal-mode SendTurn rec=%+v plainCalls=%d err=%v", rec, eng.plainCalls, err)
	}
	if gm.setCalls[len(gm.setCalls)-1].Condition != "ship it" {
		t.Fatalf("goal condition = %q", gm.setCalls[len(gm.setCalls)-1].Condition)
	}
}

func TestRecentTranscriptLimitAndFallback(t *testing.T) {
	mk := func(n int) []TranscriptMessage {
		out := make([]TranscriptMessage, n)
		for i := 0; i < n; i++ {
			out[i] = TranscriptMessage{Role: "assistant", Content: string(rune('a' + i))}
		}
		return out
	}
	var keys []string
	d := NewNodeDriver(DriverDeps{
		Transcript: func(_ context.Context, sid string, _ int) ([]TranscriptMessage, error) {
			keys = append(keys, sid)
			if sid == "sess:w:w1" {
				return mk(5), nil
			}
			return mk(3), nil
		},
	})
	msgs, err := d.RecentTranscript(context.Background(), SessionTarget{SessionID: "sess", ExecutionTrack: "bunny", WorkerID: "w1"}, 2)
	if err != nil || len(msgs) != 2 || msgs[0].Content != "d" || msgs[1].Content != "e" {
		t.Fatalf("worker transcript tail = %+v, err=%v", msgs, err)
	}
	if len(keys) != 1 || keys[0] != "sess:w:w1" {
		t.Fatalf("expected worker-scoped key first, got %v", keys)
	}

	// Fallback to session id when worker transcript empty.
	d2 := NewNodeDriver(DriverDeps{
		Transcript: func(_ context.Context, sid string, _ int) ([]TranscriptMessage, error) {
			if sid == "sess:w:w9" {
				return nil, nil
			}
			return mk(3), nil
		},
	})
	msgs2, err := d2.RecentTranscript(context.Background(), SessionTarget{SessionID: "sess", WorkerID: "w9"}, 5)
	if err != nil || len(msgs2) != 3 {
		t.Fatalf("fallback transcript = %+v, err=%v", msgs2, err)
	}

	// Nil transcript func -> empty slice, no panic.
	d3 := NewNodeDriver(DriverDeps{})
	msgs3, err := d3.RecentTranscript(context.Background(), SessionTarget{SessionID: "sess"}, 5)
	if err != nil || len(msgs3) != 0 {
		t.Fatalf("nil transcript got %v, err=%v", msgs3, err)
	}
}
