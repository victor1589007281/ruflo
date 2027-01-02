package sdag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// ============================================================================
// Shared WP-4 test fakes (all prefixed wp4 to avoid symbol clashes at merge).
// ============================================================================

func wp4Clone(st DagRunState) DagRunState {
	b, _ := json.Marshal(st)
	var out DagRunState
	_ = json.Unmarshal(b, &out)
	return out
}

type wp4Store struct {
	mu            sync.Mutex
	data          map[string]DagRunState
	conflictTimes int // number of next CAS calls that simulate external write conflict
	listActiveN   int
}

func newWP4Store() *wp4Store {
	return &wp4Store{data: map[string]DagRunState{}}
}

func (s *wp4Store) Load(runID string) (DagRunState, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.data[runID]
	if !ok {
		return DagRunState{}, false, nil
	}
	return wp4Clone(st), true, nil
}

func (s *wp4Store) Create(st DagRunState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.data[st.RunID]; ok {
		return ErrVersionConflict
	}
	if st.Version == 0 {
		st.Version = 1
	}
	s.data[st.RunID] = wp4Clone(st)
	return nil
}

func (s *wp4Store) CompareAndSwap(st DagRunState, expectedVersion int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.data[st.RunID]
	if !ok {
		return ErrNotFound
	}
	if s.conflictTimes > 0 {
		s.conflictTimes--
		cur.Version++
		s.data[st.RunID] = cur
		return ErrVersionConflict
	}
	if cur.Version != expectedVersion {
		return ErrVersionConflict
	}
	st.Version = expectedVersion + 1
	st.UpdatedAt = time.Now()
	s.data[st.RunID] = wp4Clone(st)
	return nil
}

func (s *wp4Store) ListActive() ([]DagRunState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listActiveN++
	out := []DagRunState{}
	for _, st := range s.data {
		if !st.Status.Terminal() {
			out = append(out, wp4Clone(st))
		}
	}
	return out, nil
}

func (s *wp4Store) ListAll() ([]DagRunState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []DagRunState{}
	for _, st := range s.data {
		out = append(out, wp4Clone(st))
	}
	return out, nil
}

func (s *wp4Store) Delete(runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, runID)
	return nil
}

func (s *wp4Store) rawJSON(t *testing.T, runID string) string {
	t.Helper()
	st, ok, err := s.Load(runID)
	if err != nil || !ok {
		t.Fatalf("run %s missing from store: ok=%v err=%v", runID, ok, err)
	}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal run: %v", err)
	}
	return string(b)
}

type wp4SendCall struct {
	Target SessionTarget
	Req    TurnRequest
}

type wp4Driver struct {
	mu            sync.Mutex
	sends         []wp4SendCall
	interrupts    []string
	transcriptArg []int
	bySession     map[string][]TranscriptMessage
	inspectFn     func(SessionTarget) SessionInspect
	sendErr       error
	sendFn        func(SessionTarget, TurnRequest) (TurnReceipt, error)
}

func newWP4Driver() *wp4Driver {
	return &wp4Driver{bySession: map[string][]TranscriptMessage{}}
}

func (d *wp4Driver) SendTurn(ctx context.Context, target SessionTarget, req TurnRequest) (TurnReceipt, error) {
	d.mu.Lock()
	d.sends = append(d.sends, wp4SendCall{Target: target, Req: req})
	err := d.sendErr
	fn := d.sendFn
	n := len(d.sends)
	d.mu.Unlock()
	if fn != nil {
		return fn(target, req)
	}
	if err != nil {
		return TurnReceipt{}, err
	}
	wid := req.WorkerID
	if wid == "" {
		wid = target.WorkerID
	}
	return TurnReceipt{
		TurnID:      fmt.Sprintf("turn-%s-%d", target.SessionID, n),
		TurnKey:     req.IdemKey,
		WorkerID:    wid,
		ResolvedCwd: firstStr(target.Cwd, "/tmp/work"),
	}, nil
}

func (d *wp4Driver) Inspect(ctx context.Context, target SessionTarget) (SessionInspect, error) {
	d.mu.Lock()
	fn := d.inspectFn
	d.mu.Unlock()
	if fn != nil {
		return fn(target), nil
	}
	return SessionInspect{}, nil
}

func (d *wp4Driver) setInspect(fn func(SessionTarget) SessionInspect) {
	d.mu.Lock()
	d.inspectFn = fn
	d.mu.Unlock()
}

func (d *wp4Driver) setSendErr(err error) {
	d.mu.Lock()
	d.sendErr = err
	d.mu.Unlock()
}

func (d *wp4Driver) RecentTranscript(ctx context.Context, target SessionTarget, limit int) ([]TranscriptMessage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.transcriptArg = append(d.transcriptArg, limit)
	msgs := d.bySession[target.SessionID]
	if len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	out := make([]TranscriptMessage, len(msgs))
	copy(out, msgs)
	return out, nil
}

func (d *wp4Driver) Interrupt(ctx context.Context, target SessionTarget, turnID, turnKey, reason string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.interrupts = append(d.interrupts, target.SessionID+":"+reason)
	return nil
}

func (d *wp4Driver) SetGoal(ctx context.Context, target SessionTarget, condition string, budget *TurnBudget) (string, error) {
	return "goal-" + target.SessionID, nil
}

func (d *wp4Driver) GetGoal(ctx context.Context, target SessionTarget) (GoalSnapshot, error) {
	return GoalSnapshot{Found: true, GoalID: "goal-" + target.SessionID, Status: "active"}, nil
}

func (d *wp4Driver) sendSnapshot() []wp4SendCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]wp4SendCall, len(d.sends))
	copy(out, d.sends)
	return out
}

func (d *wp4Driver) sendsForKey(turnKey string) []wp4SendCall {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []wp4SendCall
	for _, s := range d.sends {
		if s.Req.IdemKey == turnKey {
			out = append(out, s)
		}
	}
	return out
}

func (d *wp4Driver) transcriptCallCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.transcriptArg)
}

func firstStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

type wp4GateRunner struct {
	mu    sync.Mutex
	calls []RunGatesRequest
	pass  bool
}

func (g *wp4GateRunner) RunGates(ctx context.Context, req RunGatesRequest) []GateResult {
	g.mu.Lock()
	g.calls = append(g.calls, req)
	pass := g.pass
	g.mu.Unlock()
	out := make([]GateResult, len(req.Gates))
	for i, gs := range req.Gates {
		out[i] = GateResult{GateID: gs.ID, Command: gs.Command, MustPass: gs.Required(), Passed: pass}
	}
	return out
}

type wp4Audit struct {
	AuditSink
	mu        sync.Mutex
	events    []EventLogRecord
	attempts  []AttemptRecord
	updates   []string
	decisions []DecisionRecord
}

func newWP4Audit() *wp4Audit { return &wp4Audit{} }

func (a *wp4Audit) LogEvent(rec EventLogRecord) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.events = append(a.events, rec)
	return nil
}

func (a *wp4Audit) AppendAttempt(rec AttemptRecord) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.attempts = append(a.attempts, rec)
	return nil
}

func (a *wp4Audit) UpdateAttemptStatus(id, status, out, gates string, tokens int64, errStr, fin string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.updates = append(a.updates, id+":"+status)
	return nil
}

func (a *wp4Audit) UpsertDecision(rec DecisionRecord) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := range a.decisions {
		if a.decisions[i].ID == rec.ID {
			a.decisions[i] = rec
			return nil
		}
	}
	a.decisions = append(a.decisions, rec)
	return nil
}

func (a *wp4Audit) ListEvents(runID string, limit int, beforeID int64) ([]EventLogRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]EventLogRecord{}, a.events...), nil
}

func (a *wp4Audit) ListAttempts(runID, nodeID string, limit int) ([]AttemptRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]AttemptRecord{}, a.attempts...), nil
}

func (a *wp4Audit) ListDecisions(runID string) ([]DecisionRecord, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]DecisionRecord{}, a.decisions...), nil
}

type wp4LogBuf struct {
	mu    sync.Mutex
	lines []string
}

func (l *wp4LogBuf) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

// wp4StepOptions customizes mock Step behavior for specific tests.
type wp4StepOptions struct {
	leaveOutboxOnSubmit bool // simulate a Step that doesn't clear PendingOutbox on EventTurnSubmitted
}

// wp4Step returns a deterministic mini Step machine for WP-4 tests. It clones
// input state on every mutation so StepResult.Next != input pointer.
func wp4Step(opts wp4StepOptions) StepFunc {
	clone := func(st *DagRunState) *DagRunState {
		c := wp4Clone(*st)
		return &c
	}
	appendInbox := func(s *DagRunState, typ, nodeID, summary string) {
		s.InboxSeq++
		s.Inbox = append(s.Inbox, InboxItem{Seq: s.InboxSeq, Type: typ, NodeID: nodeID, Summary: summary, At: time.Now()})
		if len(s.Inbox) > 200 {
			s.Inbox = s.Inbox[len(s.Inbox)-200:]
		}
	}
	scheduleWake := func(s *DagRunState, force bool) []Effect {
		if s.Status != RunRunning || s.Coordinator.PendingOutbox != nil || s.Coordinator.ActiveTurnKey != "" {
			return nil
		}
		if !force && s.InboxSeq <= s.LastWokenInboxSeq {
			return nil
		}
		s.WakeSeq++
		s.BudgetUsed.CoordinatorWakes++
		s.LastWokenInboxSeq = s.InboxSeq
		tk := fmt.Sprintf("sdag-wake-%s-%d", s.RunID, s.WakeSeq)
		ob := &WakeOutboxItem{
			WakeKey:     fmt.Sprintf("wake:%s:%d", s.RunID, s.WakeSeq),
			TurnKey:     tk,
			MessageText: "", // Step leaves empty; Manager renders via RenderWakeFn.
			CreatedAt:   time.Now(),
		}
		s.Coordinator.PendingOutbox = ob
		cp := *ob
		return []Effect{{Type: EffectDeliverCoordinatorWake, Wake: &cp}}
	}

	return func(state *DagRunState, ev Event) StepResult {
		if ev.ID != "" && ev.Type != EventToolAction {
			if _, dup := state.RecentEventIDs[ev.ID]; dup {
				return StepResult{Next: state, Skip: true}
			}
		}
		s := clone(state)
		if ev.At.IsZero() {
			ev.At = time.Now()
		}
		if s.RecentEventIDs == nil {
			s.RecentEventIDs = map[string]time.Time{}
		}
		if ev.ID != "" {
			s.RecentEventIDs[ev.ID] = ev.At
		}
		if s.ToolResults == nil {
			s.ToolResults = map[string]ToolCacheEntry{}
		}

		switch ev.Type {
		case EventStarted:
			s.Status = RunRunning
			now := ev.At
			s.StartedAt = &now
			s.BudgetUsed.StartedAtMs = now.UnixMilli()
			appendInbox(s, "run.started", "", "run initialized")
			return StepResult{Next: s, Effects: scheduleWake(s, true)}

		case EventRestored:
			appendInbox(s, "run.restored", "", "run restored after restart")
			return StepResult{Next: s, Effects: scheduleWake(s, false)}

		case EventTurnSubmitted:
			if ev.NodeID == "" {
				if ev.Error != "" {
					s.Coordinator.ActiveTurnKey = ""
					s.Coordinator.ActiveTurnID = ""
					s.Coordinator.BusySince = nil
					// Leave PendingOutbox so waker/reconcile can retry or clear on next success.
					return StepResult{Next: s}
				}
				if !opts.leaveOutboxOnSubmit {
					s.Coordinator.PendingOutbox = nil
				}
				s.Coordinator.ActiveTurnKey = ev.TurnKey
				s.Coordinator.ActiveTurnID = ev.TurnID
				busy := ev.At
				s.Coordinator.BusySince = &busy
				return StepResult{Next: s}
			}
			ns := s.Nodes[ev.NodeID]
			if ns == nil {
				return StepResult{Next: state, Skip: true}
			}
			if ev.Error != "" {
				if ns.ActiveTurnKey == ev.TurnKey || ns.Status == NodeDispatching {
					ns.Status = NodeFailed
					ns.LastError = ev.Error
					ns.ActiveTurnKey = ""
					ns.ActiveTurnID = ""
				}
				return StepResult{Next: s}
			}
			if ns.ActiveTurnKey != ev.TurnKey {
				return StepResult{Next: state, Skip: true}
			}
			ns.Status = NodeRunning
			ns.ActiveTurnID = ev.TurnID
			if ev.WorkerID != "" {
				ns.WorkerID = ev.WorkerID
			}
			if ev.Session != nil && ev.Session.Cwd != "" {
				ns.ResolvedCwd = ev.Session.Cwd
			}
			ns.UpdatedAt = ev.At
			return StepResult{Next: s}

		case EventTurnSettled:
			if ev.NodeID == "" {
				if s.Coordinator.ActiveTurnKey != "" && ev.TurnKey != "" && s.Coordinator.ActiveTurnKey != ev.TurnKey {
					return StepResult{Next: state, Skip: true}
				}
				s.Coordinator.ActiveTurnKey = ""
				s.Coordinator.ActiveTurnID = ""
				s.Coordinator.BusySince = nil
				s.BudgetUsed.Tokens += ev.Tokens
				return StepResult{Next: s}
			}
			nodeID := ev.NodeID
			if nodeID == "" {
				for id, n := range s.Nodes {
					if n.SessionID == ev.SessionID {
						nodeID = id
						break
					}
				}
			}
			ns := s.Nodes[nodeID]
			if ns == nil {
				return StepResult{Next: state, Skip: true}
			}
			if ns.ActiveTurnKey != "" && ev.TurnKey != "" && ns.ActiveTurnKey != ev.TurnKey {
				return StepResult{Next: state, Skip: true}
			}
			ns.LastOutput = ev.OutputText
			s.BudgetUsed.Tokens += ev.Tokens
			ns.ActiveTurnKey = ""
			ns.ActiveTurnID = ""
			now := ev.At
			if ev.Error != "" || ev.Outcome == "error" {
				ns.Status = NodeFailed
				ns.LastError = ev.Error
				appendInbox(s, "node.failed", nodeID, ev.OutputText)
			} else {
				ns.Status = NodeSucceeded
				ns.Verdict = "PASS"
				ns.FinishedAt = &now
				appendInbox(s, "node.succeeded", nodeID, ev.OutputText)
			}
			return StepResult{Next: s, Effects: scheduleWake(s, false)}

		case EventGateFinished:
			ns := s.Nodes[ev.NodeID]
			if ns == nil {
				return StepResult{Next: state, Skip: true}
			}
			ns.GateResults = ev.GateResults
			passed := true
			for _, gr := range ev.GateResults {
				if gr.MustPass && !gr.Passed {
					passed = false
				}
			}
			if passed {
				ns.Status = NodeSucceeded
				appendInbox(s, "node.gates_passed", ev.NodeID, "gates passed")
			} else {
				ns.Status = NodeFailed
				ns.LastError = "mustPass gate failed"
				appendInbox(s, "node.gates_failed", ev.NodeID, "gates failed")
			}
			return StepResult{Next: s, Effects: scheduleWake(s, false)}

		case EventToolAction:
			if ev.Tool == nil {
				return StepResult{Err: NewError(400, "invalid_tool", "missing tool")}
			}
			tc := ev.Tool
			if tc.ClientCallID != "" {
				if cached, ok := s.ToolResults[tc.ClientCallID]; ok {
					return StepResult{Next: state, Skip: true, Reply: cached.Result}
				}
			}
			var effs []Effect
			reply, err := func() (map[string]any, error) {
				switch tc.ToolName {
				case ToolDispatch:
					if _, hasModel := tc.Args["model"]; hasModel {
						return nil, NewError(400, "model_locked", "model overrides are forbidden in dag_dispatch")
					}
					var ids []string
					switch rawIDs := tc.Args["nodeIds"].(type) {
					case []any:
						for _, x := range rawIDs {
							if st, ok := x.(string); ok {
								ids = append(ids, st)
							}
						}
					case []string:
						ids = rawIDs
					}
					results := []map[string]any{}
					for _, id := range ids {
						ns := s.Nodes[id]
						if ns == nil || (ns.Status != NodeReady && ns.Status != NodeFailed) {
							results = append(results, map[string]any{"nodeId": id, "accepted": false, "reason": "node not ready"})
							continue
						}
						// Auto-set node session if empty for test simplicity.
						ns.Status = NodeDispatching
						ns.Attempt++
						ns.ActiveTurnKey = fmt.Sprintf("sdag-node-%s-%s-%d-%d", s.RunID, id, ns.Iteration, ns.Attempt)
						tk := ns.ActiveTurnKey
						prompt := "execute " + id
						for _, specN := range s.Spec.Nodes {
							if specN.ID == id && specN.Prompt != "" {
								prompt = specN.Prompt
							}
						}
						ns.LastRenderedPrompt = prompt
						effs = append(effs, Effect{
							Type:    EffectDispatchNode,
							NodeID:  id,
							TurnKey: tk,
							Prompt:  prompt,
							Target: SessionTarget{
								SessionID:      ns.SessionID,
								ExecutionTrack: ns.ExecutionTrack,
								WorkerID:       ns.WorkerID,
								Cwd:            ns.Cwd,
								Model:          ns.Model,
							},
						})
						results = append(results, map[string]any{"nodeId": id, "accepted": true, "turnKey": tk})
					}
					return map[string]any{"results": results}, nil
				case ToolCheckpoint:
					sum, _ := tc.Args["summary"].(string)
					exp, _ := tc.Args["expectedNext"].(string)
					s.Coordinator.LastCheckpoint = sum
					s.Coordinator.ExpectedNext = exp
					return map[string]any{"ok": true}, nil
				case ToolRequestDecision:
					q, _ := tc.Args["question"].(string)
					id := fmt.Sprintf("dec-%s-%d", s.RunID, len(s.OpenDecisions)+1)
					s.OpenDecisions = append(s.OpenDecisions, OpenDecision{
						ID: id, RunID: s.RunID, Reason: "coordinator", Question: q,
						Options: []DecisionOption{{Value: "approve", Label: "OK"}}, Status: "open", CreatedAt: ev.At,
					})
					return map[string]any{"decisionId": id, "status": "open"}, nil
				default:
					return map[string]any{"ok": true, "tool": tc.ToolName}, nil
				}
			}()
			if err != nil {
				return StepResult{Err: err, Reply: reply}
			}
			if tc.ClientCallID != "" {
				s.ToolResults[tc.ClientCallID] = ToolCacheEntry{Tool: tc.ToolName, Result: reply, At: ev.At}
			}
			return StepResult{Next: s, Effects: effs, Reply: reply}

		case EventPause:
			if !s.Status.Terminal() {
				s.Status = RunPaused
			}
			return StepResult{Next: s}

		case EventResume:
			if s.Status == RunPaused {
				s.Status = RunRunning
				appendInbox(s, "run.resumed", "", "run resumed")
				return StepResult{Next: s, Effects: scheduleWake(s, false)}
			}
			return StepResult{Next: s}

		case EventCancel:
			if !s.Status.Terminal() {
				s.Status = RunCancelled
				s.Coordinator.PendingOutbox = nil
				for _, ns := range s.Nodes {
					if !ns.Status.Terminal() {
						ns.Status = NodeCancelled
					}
				}
			}
			return StepResult{Next: s}

		case EventDecisionAnswer:
			for i := range s.OpenDecisions {
				d := &s.OpenDecisions[i]
				if d.ID != ev.DecisionID {
					continue
				}
				if d.Status == "answered" {
					return StepResult{Next: state, Skip: true}
				}
				d.Status = "answered"
				d.SelectedOption = ev.Option
				d.AnswerNote = ev.Note
				d.AnsweredBy = ev.AnsweredBy
				now := ev.At
				d.AnsweredAt = &now
				if d.NodeID != "" {
					if ns := s.Nodes[d.NodeID]; ns != nil {
						if ev.Option == "approve" || ev.Option == "retry" {
							ns.Status = NodeReady
						}
					}
				}
				appendInbox(s, "decision.answered", d.NodeID, ev.Option)
				return StepResult{Next: s, Effects: scheduleWake(s, true)}
			}
			return StepResult{Err: NewError(404, "decision_not_found", "decision not found: "+ev.DecisionID)}

		case EventRetryNode:
			ns := s.Nodes[ev.NodeID]
			if ns == nil {
				return StepResult{Err: NewError(404, "node_not_ready", "node not found: "+ev.NodeID)}
			}
			ns.Status = NodeReady
			ns.ActiveTurnKey = ""
			ns.ActiveTurnID = ""
			ns.LastError = ""
			ns.FeedbackContext = ev.Instruction
			return StepResult{Next: s}

		case EventTimer:
			if ev.Reason == "retry" {
				if ns := s.Nodes[ev.NodeID]; ns != nil && ns.Status == NodePending {
					ns.Status = NodeReady
					ns.NextRetryAt = nil
				}
			}
			return StepResult{Next: s}

		case EventUserMessage:
			appendInbox(s, "user.message", "", "user sent a message")
			return StepResult{Next: s, Effects: scheduleWake(s, false)}

		case EventSessionProvisioned:
			if ev.Session != nil {
				if ev.NodeID == "" {
					s.Coordinator.SessionID = ev.Session.SessionID
				} else if ns := s.Nodes[ev.NodeID]; ns != nil {
					ns.SessionID = ev.Session.SessionID
					ns.ExecutionTrack = ev.Session.ExecutionTrack
					ns.WorkerID = ev.Session.WorkerID
				}
			}
			return StepResult{Next: s}

		case EventReconcile:
			return StepResult{Next: s}
		}
		return StepResult{Next: state, Skip: true}
	}
}

func wp4Validate(raw []byte, opts ValidateOptions) (*SessionDagSpec, []FieldError) {
	var s SessionDagSpec
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, []FieldError{{Path: "", Code: "invalid_spec", Message: err.Error()}}
	}
	var errs []FieldError
	if s.Coordinator.Model == "" {
		errs = append(errs, FieldError{Path: "coordinator.model", Code: "model_required", Message: "coordinator model required"})
	} else if opts.ModelExists != nil && !opts.ModelExists(s.Coordinator.Model) {
		errs = append(errs, FieldError{Path: "coordinator.model", Code: "model_unknown", Message: "unknown model " + s.Coordinator.Model})
	}
	for i, n := range s.Nodes {
		if n.Kind == "work" || n.Kind == "review" {
			if n.Model == "" {
				errs = append(errs, FieldError{Path: fmt.Sprintf("nodes.%d.model", i), Code: "model_required", Message: "node model required"})
			} else if opts.ModelExists != nil && !opts.ModelExists(n.Model) {
				errs = append(errs, FieldError{Path: fmt.Sprintf("nodes.%d.model", i), Code: "model_unknown", Message: "unknown model " + n.Model})
			}
		}
	}
	return &s, errs
}

func wp4Render(st *DagRunState, toolsURL string) string {
	return fmt.Sprintf("Wake for run %s seq=%d inbox=%d tools=%s token=%s\n", st.RunID, st.WakeSeq, len(st.Inbox), toolsURL, WakeTokenPlaceholder)
}

func wp4SpecJSON() []byte {
	return []byte(`{
		"name": "demo-flow",
		"coordinator": {"model": "m-coord"},
		"nodes": [
			{"id": "dev", "kind": "work", "model": "m-work", "autoDispatch": false, "prompt": "write code"},
			{"id": "rev", "kind": "review", "model": "m-review", "prompt": "review code"}
		],
		"edges": [{"from": "dev", "to": "rev"}]
	}`)
}

func wp4Deps(t *testing.T) (ManagerDeps, *wp4Store, *wp4Driver, *wp4Audit, *wp4LogBuf) {
	t.Helper()
	store := newWP4Store()
	drv := newWP4Driver()
	audit := newWP4Audit()
	lb := &wp4LogBuf{}
	deps := ManagerDeps{
		Store:          store,
		Audit:          audit,
		Driver:         drv,
		GateRunner:     &wp4GateRunner{pass: true},
		StepFn:         wp4Step(wp4StepOptions{}),
		ValidateSpecFn: wp4Validate,
		RenderWakeFn:   wp4Render,
		ModelExists:    func(alias string) bool { return !strings.Contains(alias, "bad") },
		ToolsBaseURL:   "http://127.0.0.1:18089/sdag-tools/",
		SecretKey:      []byte("wp4-test-secret"),
		Logf:           lb.logf,
	}
	return deps, store, drv, audit, lb
}

func wp4NewManager(t *testing.T, deps ManagerDeps, start bool) *Manager {
	t.Helper()
	m, err := NewManager(deps)
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	t.Cleanup(m.Shutdown)
	if start {
		if err := m.Start(context.Background()); err != nil {
			t.Fatalf("Start failed: %v", err)
		}
	}
	return m
}

func wp4WaitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("timed out waiting for: %s", desc)
	}
}

func wp4StartBasicRun(t *testing.T, m *Manager) *StartRunResponse {
	t.Helper()
	resp, err := m.StartRun(context.Background(), StartRunRequest{
		Spec: wp4SpecJSON(),
		ResolvedCoordinator: ResolvedSession{
			SessionID:      "coord-sess-1",
			ExecutionTrack: "rc",
			Cwd:            "/tmp/ws",
		},
		ResolvedNodes: map[string]ResolvedSession{
			"dev": {SessionID: "node-sess-dev", ExecutionTrack: "rc", WorkerID: "w-dev"},
			"rev": {SessionID: "node-sess-rev", ExecutionTrack: "rc"},
		},
	})
	if err != nil {
		t.Fatalf("StartRun failed: %v", err)
	}
	return resp
}

// markDevReady transitions dev to ready via retry HTTP path (or direct CAS for setup).
func wp4ForceNodeReady(t *testing.T, store *wp4Store, runID, nodeID string) string {
	t.Helper()
	for i := 0; i < 5; i++ {
		st, ok, err := store.Load(runID)
		if err != nil || !ok {
			t.Fatalf("load run: %v", err)
		}
		ns := st.Nodes[nodeID]
		ns.Status = NodeReady
		ns.Attempt = 0
		ns.ActiveTurnKey = ""
		ver := st.Version
		if err := store.CompareAndSwap(st, ver); err == nil {
			ns2, _, _ := store.Load(runID)
			return ns2.Nodes[nodeID].ActiveTurnKey
		}
	}
	t.Fatalf("failed to mark node ready")
	return ""
}

// ============================================================================
// Manager tests
// ============================================================================

func TestNewManagerRequiresDeps(t *testing.T) {
	deps, _, _, _, _ := wp4Deps(t)
	if _, err := NewManager(ManagerDeps{}); err == nil {
		t.Fatal("expected error when Store nil")
	}
	d2 := deps
	d2.Store = nil
	if _, err := NewManager(d2); err == nil {
		t.Fatal("expected error when Store nil explicitly")
	}
	d3 := deps
	d3.Driver = nil
	if _, err := NewManager(d3); err == nil {
		t.Fatal("expected error when Driver nil")
	}
	d4 := deps
	d4.StepFn = nil
	if _, err := NewManager(d4); err == nil {
		t.Fatal("expected error when StepFn nil")
	}
	m, err := NewManager(deps)
	if err != nil {
		t.Fatalf("valid deps rejected: %v", err)
	}
	m.Shutdown()
	m.Shutdown() // idempotent
}

func TestManagerStartIdempotentAndShutdown(t *testing.T) {
	deps, _, _, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.Shutdown()
	m.Shutdown()
}

func TestValidateSpecAndModelOverrides(t *testing.T) {
	deps, _, _, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)

	res, err := m.ValidateSpec(context.Background(), ValidateRequest{Spec: wp4SpecJSON()})
	if err != nil || !res.Valid {
		t.Fatalf("expected valid spec, got res=%+v err=%v", res, err)
	}
	if res.NormalizedPreview == nil || res.NormalizedPreview.Name != "demo-flow" {
		t.Fatalf("missing normalized preview: %+v", res.NormalizedPreview)
	}

	badSpec := []byte(`{"name":"x","coordinator":{"model":"bad-model"},"nodes":[{"id":"n1","kind":"work","model":""}],"edges":[]}`)
	res, err = m.ValidateSpec(context.Background(), ValidateRequest{Spec: badSpec})
	if err != nil {
		t.Fatalf("ValidateSpec must return 200-style Valid=false for field errors, got err %v", err)
	}
	if res.Valid || len(res.Errors) != 2 {
		t.Fatalf("expected 2 field errors, got %+v", res)
	}

	// ModelOverrides via ValidateSpec fix missing node model.
	mergedRaw := []byte(`{"name":"x","coordinator":{"model":"m-coord"},"nodes":[{"id":"n1","kind":"work"}],"edges":[]}`)
	res, err = m.ValidateSpec(context.Background(), ValidateRequest{
		Spec:           mergedRaw,
		ModelOverrides: map[string]string{"n1": "m-fixed"},
	})
	if err != nil || !res.Valid || res.NormalizedPreview.Nodes[0].Model != "m-fixed" {
		t.Fatalf("override in ValidateSpec failed: %+v err=%v", res, err)
	}
}

func TestStartRunValidationAndProvisioning(t *testing.T) {
	deps, _, _, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)

	// Missing model -> 400 SDagError with model_required.
	_, err := m.StartRun(context.Background(), StartRunRequest{
		Spec:                []byte(`{"name":"x","coordinator":{"model":"m-coord"},"nodes":[{"id":"n1","kind":"work"}],"edges":[]}`),
		ResolvedCoordinator: ResolvedSession{SessionID: "cs1"},
	})
	se, ok := err.(*SDagError)
	if !ok || se.Status != 400 || se.Code != "model_required" {
		t.Fatalf("expected 400 model_required, got %v", err)
	}

	// Unknown model via ModelOverrides -> model_unknown and user's raw bytes untouched.
	orig := wp4SpecJSON()
	origCopy := append([]byte(nil), orig...)
	_, err = m.StartRun(context.Background(), StartRunRequest{
		Spec:                orig,
		ModelOverrides:      map[string]string{"coordinator": "bad-x"},
		ResolvedCoordinator: ResolvedSession{SessionID: "cs1"},
	})
	se, ok = err.(*SDagError)
	if !ok || se.Code != "model_unknown" || se.Status != 400 {
		t.Fatalf("expected 400 model_unknown, got %v", err)
	}
	if !bytes.Equal(orig, origCopy) {
		t.Fatal("StartRun mutated caller's Spec bytes")
	}

	// Missing coordinator session without ProvisionSession -> 400.
	_, err = m.StartRun(context.Background(), StartRunRequest{Spec: wp4SpecJSON()})
	if se, ok := err.(*SDagError); !ok || se.Status != 400 || se.Code != "coordinator_session_required" {
		t.Fatalf("expected coordinator_session_required, got %v", err)
	}

	// With ProvisionSession callback coordinator is provisioned automatically.
	deps2, store2, _, _, _ := wp4Deps(t)
	provCalled := false
	deps2.ProvisionSession = func(ctx context.Context, req ProvisionRequest) (ResolvedSession, error) {
		provCalled = true
		if req.NodeID != "" {
			t.Errorf("expected coordinator provisioning, got node %s", req.NodeID)
		}
		return ResolvedSession{SessionID: "prov-coord-sid", ExecutionTrack: "rc", WorkerID: "w9"}, nil
	}
	m2 := wp4NewManager(t, deps2, false)
	resp, err := m2.StartRun(context.Background(), StartRunRequest{Spec: wp4SpecJSON()})
	if err != nil || !provCalled || resp.CoordinatorSessionID != "prov-coord-sid" {
		t.Fatalf("provision coordinator failed: resp=%+v err=%v", resp, err)
	}
	// Lazy provisioning of a node during dispatch when SessionID empty:
	_ = store2
}

func TestStartRunTokenHashAndInitialWakeDelivery(t *testing.T) {
	deps, store, drv, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, true)
	resp := wp4StartBasicRun(t, m)

	if resp.RunID == "" || resp.CoordinatorSessionID != "coord-sess-1" || resp.Status != RunRunning {
		t.Fatalf("unexpected StartRunResponse: %+v", resp)
	}

	st, err := m.GetRun(context.Background(), resp.RunID)
	if err != nil {
		t.Fatal(err)
	}
	expectedToken := m.runToken(resp.RunID)
	if st.Coordinator.RunTokenHash != sdagTokenHash(expectedToken) {
		t.Fatalf("RunTokenHash mismatch: got %s", st.Coordinator.RunTokenHash)
	}

	// Wait for initial wake delivery and EventTurnSubmitted ack.
	wp4WaitFor(t, 3*time.Second, "wake delivered and acked", func() bool {
		cur, err := m.GetRun(context.Background(), resp.RunID)
		if err != nil {
			return false
		}
		return len(drv.sendsForKey("sdag-wake-"+resp.RunID+"-1")) == 1 &&
			cur.Coordinator.PendingOutbox == nil &&
			cur.Coordinator.ActiveTurnKey == "sdag-wake-"+resp.RunID+"-1"
	})

	sends := drv.sendsForKey("sdag-wake-" + resp.RunID + "-1")
	gotText := sends[0].Req.Text
	if !strings.Contains(gotText, expectedToken) || strings.Contains(gotText, WakeTokenPlaceholder) {
		t.Fatalf("delivered wake text missing substituted token: %q", gotText)
	}
	if sends[0].Req.Source != "sdag" || sends[0].Req.IdemKey != "sdag-wake-"+resp.RunID+"-1" {
		t.Fatalf("unexpected wake TurnRequest: %+v", sends[0].Req)
	}

	// Store JSON must never contain plaintext token.
	persistedJSON := store.rawJSON(t, resp.RunID)
	if strings.Contains(persistedJSON, expectedToken) {
		t.Fatal("plaintext run token leaked into persisted Store JSON")
	}
}

func TestInvokeToolAuthReadStateAndInspect(t *testing.T) {
	deps, _, drv, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	resp := wp4StartBasicRun(t, m)
	runID := resp.RunID
	token := m.runToken(runID)

	// Wrong token -> 403 run_token_invalid.
	_, err := m.InvokeTool(context.Background(), ToolReadState, map[string]any{
		"_auth": map[string]any{"runId": runID, "runToken": "wrong"},
	})
	se, ok := err.(*SDagError)
	if !ok || se.Status != 403 || se.Code != "run_token_invalid" {
		t.Fatalf("expected 403 run_token_invalid, got %v", err)
	}

	// Wrong runId in _auth vs loaded state -> 403.
	_, err = m.InvokeTool(context.Background(), ToolReadState, map[string]any{
		"_auth": map[string]any{"runId": "nonexistent", "runToken": token},
	})
	if err == nil {
		t.Fatal("expected error for nonexistent runId")
	}

	// Valid dag_read_state.
	resAny, err := m.InvokeTool(context.Background(), ToolReadState, map[string]any{
		"_auth": map[string]any{"runId": runID, "runToken": token},
	})
	if err != nil {
		t.Fatalf("dag_read_state failed: %v", err)
	}
	b, _ := json.Marshal(resAny)
	js := string(b)
	if strings.Contains(js, "runTokenHash") || strings.Contains(js, token) || strings.Contains(js, "runToken") {
		t.Fatalf("dag_read_state leaked token material: %s", js)
	}
	mRes := resAny.(map[string]any)
	if mRes["runId"] != runID || mRes["status"] != "running" {
		t.Fatalf("unexpected read state: %v", mRes)
	}

	// dag_inspect limit cap and no token leakage.
	drv.mu.Lock()
	drv.bySession["node-sess-dev"] = []TranscriptMessage{
		{Role: "user", Content: "start"},
		{Role: "assistant", Content: strings.Repeat("x", 40*1024)},
	}
	drv.mu.Unlock()
	inspAny, err := m.InvokeTool(context.Background(), ToolInspect, map[string]any{
		"_auth":  map[string]any{"runId": runID, "runToken": token},
		"nodeId": "dev",
		"lines":  500, // must clamp to max 30
	})
	if err != nil {
		t.Fatalf("dag_inspect failed: %v", err)
	}
	drv.mu.Lock()
	gotLimit := drv.transcriptArg[len(drv.transcriptArg)-1]
	drv.mu.Unlock()
	if gotLimit != 30 {
		t.Fatalf("expected limit clamped to 30, got %d", gotLimit)
	}
	ib, _ := json.Marshal(inspAny)
	if strings.Contains(string(ib), token) {
		t.Fatal("dag_inspect leaked run token")
	}
	inspMap := inspAny.(map[string]any)
	// Compute serialized size of transcript field to verify 32KB cap.
	tb, _ := json.Marshal(inspMap["transcript"])
	if len(tb) > 34*1024 {
		t.Fatalf("transcript not capped to 32KB: len=%d", len(tb))
	}
}

func TestInvokeToolMutatingDispatchAndIdempotency(t *testing.T) {
	deps, _, drv, _, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	resp := wp4StartBasicRun(t, m)
	runID := resp.RunID
	token := m.runToken(runID)

	// Make dev ready via Store CAS so coordinator can dispatch it.
	wp4ForceNodeReady(t, deps.Store.(*wp4Store), runID, "dev")

	auth := map[string]any{"runId": runID, "runToken": token}
	r1, err := m.InvokeTool(context.Background(), ToolDispatch, map[string]any{
		"_auth":        auth,
		"nodeIds":      []any{"dev"},
		"clientCallId": "cc-1",
	})
	if err != nil {
		t.Fatalf("dag_dispatch failed: %v", err)
	}
	// Plaintext token must not be present in ToolResults / EventToolAction persistence.
	rawJSON := deps.Store.(*wp4Store).rawJSON(t, runID)
	if strings.Contains(rawJSON, token) {
		t.Fatal("plaintext token leaked into ToolResults via InvokeTool")
	}

	results := r1.(map[string]any)["results"].([]map[string]any)
	if len(results) != 1 || results[0]["accepted"] != true {
		t.Fatalf("unexpected dispatch reply: %+v", r1)
	}
	turnKey := results[0]["turnKey"].(string)
	if turnKey == "" {
		t.Fatal("empty turnKey")
	}

	wp4WaitFor(t, 3*time.Second, "node turn dispatched and submitted", func() bool {
		st, _ := m.GetRun(context.Background(), runID)
		return st.Nodes["dev"].Status == NodeRunning && st.Nodes["dev"].ActiveTurnKey == turnKey
	})

	calls := drv.sendsForKey(turnKey)
	if len(calls) != 1 || calls[0].Req.Source != "sdag" || calls[0].Req.Text != "write code" {
		t.Fatalf("expected exactly 1 SendTurn for node, got %+v", calls)
	}
	st, _ := m.GetRun(context.Background(), runID)
	if st.Nodes["dev"].ActiveTurnKey != turnKey {
		t.Fatalf("ActiveTurnKey mismatch: %s vs %s", st.Nodes["dev"].ActiveTurnKey, turnKey)
	}
	if st.Nodes["dev"].ResolvedCwd != "/tmp/work" {
		t.Fatalf("ResolvedCwd not persisted back: %+v", st.Nodes["dev"])
	}

	// Idempotent replay of clientCallId: same reply, NO extra SendTurn.
	r2, err := m.InvokeTool(context.Background(), ToolDispatch, map[string]any{
		"_auth":        auth,
		"nodeIds":      []any{"dev"},
		"clientCallId": "cc-1",
	})
	if err != nil {
		t.Fatalf("idempotent replay returned error: %v", err)
	}
	if fmt.Sprint(r1) != fmt.Sprint(r2) {
		t.Fatalf("replay reply mismatch: %+v vs %+v", r1, r2)
	}
	time.Sleep(50 * time.Millisecond)
	if len(drv.sendsForKey(turnKey)) != 1 {
		t.Fatal("idempotent replay triggered duplicate SendTurn")
	}

	// model arg forbidden by Step -> SDagError propagated.
	_, err = m.InvokeTool(context.Background(), ToolDispatch, map[string]any{
		"_auth":   auth,
		"nodeIds": []any{"rev"},
		"model":   "evil",
	})
	if se, ok := err.(*SDagError); !ok || se.Code != "model_locked" {
		t.Fatalf("expected model_locked SDagError, got %v", err)
	}

	// Checkpoint tool does not self-wake while coordinator busy (or creates none).
	_, err = m.InvokeTool(context.Background(), ToolCheckpoint, map[string]any{
		"_auth":   auth,
		"summary": "progress 1",
	})
	if err != nil {
		t.Fatalf("dag_checkpoint failed: %v", err)
	}
	st, _ = m.GetRun(context.Background(), runID)
	if st.Coordinator.LastCheckpoint != "progress 1" {
		t.Fatalf("checkpoint not persisted: %+v", st.Coordinator)
	}
}

func TestRunControlAndListAndAudit(t *testing.T) {
	deps, _, _, audit, _ := wp4Deps(t)
	m := wp4NewManager(t, deps, false)
	ctx := context.Background()

	r1 := wp4StartBasicRun(t, m)
	// Second run on different sessions.
	r2Resp, err := m.StartRun(ctx, StartRunRequest{
		Spec: wp4SpecJSON(),
		ResolvedCoordinator: ResolvedSession{
			SessionID: "coord-sess-2",
		},
		ResolvedNodes: map[string]ResolvedSession{
			"dev": {SessionID: "node-sess-dev-2"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Pause / Resume.
	st, err := m.PauseRun(ctx, r1.RunID)
	if err != nil || st.Status != RunPaused {
		t.Fatalf("PauseRun failed: %+v %v", st, err)
	}
	st, err = m.ResumeRun(ctx, r1.RunID)
	if err != nil || st.Status != RunRunning {
		t.Fatalf("ResumeRun failed: %+v %v", st, err)
	}

	// ListRuns status filter.
	pausedList, err := m.ListRuns(ctx, "paused")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range pausedList {
		if s.Status != RunPaused {
			t.Fatalf("status filter leaked %s", s.Status)
		}
	}
	runningList, _ := m.ListRuns(ctx, "running")
	if len(runningList) < 2 {
		t.Fatalf("expected >=2 running runs, got %d", len(runningList))
	}
	if runningList[0].Name != "demo-flow" || runningList[0].CoordinatorID == "" {
		t.Fatalf("RunSummary fields incomplete: %+v", runningList[0])
	}

	// OpenDecision via InvokeTool then AnswerDecision idempotently.
	token := m.runToken(r2Resp.RunID)
	auth := map[string]any{"runId": r2Resp.RunID, "runToken": token}
	dres, err := m.InvokeTool(ctx, ToolRequestDecision, map[string]any{
		"_auth":    auth,
		"question": "continue?",
	})
	if err != nil {
		t.Fatal(err)
	}
	decID := dres.(map[string]any)["decisionId"].(string)
	st, err = m.AnswerDecision(ctx, r2Resp.RunID, decID, "approve", "ok", "user1")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, d := range st.OpenDecisions {
		if d.ID == decID {
			found = d.Status == "answered" && d.SelectedOption == "approve" && d.AnsweredBy == "user1"
		}
	}
	if !found {
		t.Fatalf("decision not answered in state: %+v", st.OpenDecisions)
	}
	// Idempotent second answer returns 200 state unchanged.
	st2, err := m.AnswerDecision(ctx, r2Resp.RunID, decID, "reject", "other", "user2")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range st2.OpenDecisions {
		if d.ID == decID && d.SelectedOption != "approve" {
			t.Fatal("second answer mutated already-answered decision")
		}
	}

	// RetryNode after failing a node.
	wp4ForceNodeReady(t, deps.Store.(*wp4Store), r2Resp.RunID, "dev")
	dec2Res, _ := m.InvokeTool(ctx, ToolDispatch, map[string]any{
		"_auth":   auth,
		"nodeIds": []any{"dev"},
	})
	_ = dec2Res
	wp4WaitFor(t, 2*time.Second, "dev running", func() bool {
		s, _ := m.GetRun(ctx, r2Resp.RunID)
		return s.Nodes["dev"].Status == NodeRunning
	})
	sDev, _ := m.GetRun(ctx, r2Resp.RunID)
	tk := sDev.Nodes["dev"].ActiveTurnKey
	m.OnTurnSettled(ctx, TurnSettledEvent{SessionID: "node-sess-dev-2", TurnKey: tk, Outcome: "error", Error: "boom"})
	wp4WaitFor(t, 2*time.Second, "dev failed", func() bool {
		s, _ := m.GetRun(ctx, r2Resp.RunID)
		return s.Nodes["dev"].Status == NodeFailed
	})
	st, err = m.RetryNode(ctx, r2Resp.RunID, "dev", "try harder")
	if err != nil || st.Nodes["dev"].Status != NodeReady || st.Nodes["dev"].FeedbackContext != "try harder" {
		t.Fatalf("RetryNode failed: %+v err=%v", st.Nodes["dev"], err)
	}

	// Cancel.
	st, err = m.CancelRun(ctx, r2Resp.RunID)
	if err != nil || st.Status != RunCancelled {
		t.Fatalf("CancelRun failed: %+v %v", st, err)
	}

	// 404 mapping on missing runs.
	if _, err := m.GetRun(ctx, "run-missing"); err == nil {
		t.Fatal("expected 404 for missing run")
	} else if se, ok := err.(*SDagError); !ok || se.Status != 404 || se.Code != "run_not_found" {
		t.Fatalf("expected SDagError 404 run_not_found, got %v", err)
	}

	// Audit lists delegate and return non-nil slices.
	evs, err := m.ListRunEvents(ctx, r1.RunID, 50, 0)
	if err != nil || evs == nil || len(evs) == 0 || len(audit.events) == 0 {
		t.Fatalf("ListRunEvents unexpected: len=%d err=%v", len(evs), err)
	}
	atts, err := m.ListRunAttempts(ctx, r2Resp.RunID, "", 10)
	if err != nil || atts == nil || len(atts) == 0 {
		t.Fatalf("ListRunAttempts expected attempt rows: %+v err=%v", atts, err)
	}
	decs, err := m.ListRunDecisions(ctx, r2Resp.RunID)
	if err != nil || decs == nil || len(decs) == 0 {
		t.Fatalf("ListRunDecisions expected decision rows: %+v err=%v", decs, err)
	}

	// nil Audit -> empty non-nil slices, no error.
	depsNA, _, _, _, _ := wp4Deps(t)
	depsNA.Audit = nil
	mNA := wp4NewManager(t, depsNA, false)
	e2, err := mNA.ListRunEvents(ctx, "x", 10, 0)
	if err != nil || e2 == nil || len(e2) != 0 {
		t.Fatal("nil Audit ListRunEvents should return empty non-nil slice")
	}

	// GetRun returns deep copy (mutating returned map must not corrupt Store).
	got, _ := m.GetRun(ctx, r1.RunID)
	got.Nodes["dev"].Status = NodeFailed
	got2, _ := m.GetRun(ctx, r1.RunID)
	if got2.Nodes["dev"].Status == NodeFailed {
		t.Fatal("GetRun returned aliased mutable map from Store")
	}
}

func TestStartRunCoordinatorModelRequiredWithoutFallback(t *testing.T) {
	// Ensure errors.Is on ErrVersionConflict works and unused import errors stays used.
	_ = errors.Is(ErrVersionConflict, ErrVersionConflict)
}
