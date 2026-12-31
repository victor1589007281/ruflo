package goal

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strings"
	"sync"
	"time"
)

// UserNotifier is an optional adapter capability used for model-visible
// notices (e.g. "Goal set" after a proposal is approved).
type UserNotifier interface {
	EmitNotice(ctx context.Context, sessionID, text string) error
}

// ManagerDeps configures a GoalManager.
type ManagerDeps struct {
	Store    Store
	Adapter  RuntimeAdapter
	Eval     EvalHTTPClient
	EvalFunc func() EvalHTTPClient
	Config   Config
	ConfigFn func() Config
	Now      func() time.Time
	Logf     func(string, ...any)
	// RestoreDelay returns the per-session boot stagger; nil uses a
	// deterministic 5–30s hash delay.
	RestoreDelay func(sessionID string) time.Duration
	// PlaneResolver chooses the execution plane for a session when the caller
	// passes plane=auto (e.g. bunny track sessions).
	PlaneResolver func(sessionID string) Plane
	// SessionValidator checks that the session exists before creating a goal.
	SessionValidator func(sessionID string) error
	// SessionGate returns persisted cwd/permMode plus trust/hook gate results
	// for cold sessions and Bunny workers (where adapter Inspect lacks them).
	SessionGate func(sessionID string) (cwd, permMode string, untrusted, hooksRestricted bool, err error)
	// RejectMemStore forbids creating goals on a volatile MemStore (E8).
	RejectMemStore bool
}

// Manager owns all session goal actors.
type Manager struct {
	store            Store
	adapter          RuntimeAdapter
	eval             EvalHTTPClient
	cfg              Config
	cfgFn            func() Config
	evalFn           func() EvalHTTPClient
	nowFn            func() time.Time
	logf             func(string, ...any)
	restoreDelay     func(string) time.Duration
	planeResolver    func(string) Plane
	sessionValidator func(string) error
	rejectMemStore   bool
	sessionGate      func(string) (cwd, permMode string, untrusted, hooksRestricted bool, err error)

	mu     sync.Mutex
	actors map[string]*actor
	closed bool
	hub    *Hub
}

// NewManager constructs a GoalManager.
func NewManager(deps ManagerDeps) *Manager {
	if deps.Store == nil {
		deps.Store = NewMemStore()
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Logf == nil {
		deps.Logf = func(string, ...any) {}
	}
	if deps.ConfigFn == nil {
		cfg := deps.Config
		deps.ConfigFn = func() Config { return cfg }
	}
	m := &Manager{
		store:            deps.Store,
		adapter:          deps.Adapter,
		eval:             deps.Eval,
		evalFn:           deps.EvalFunc,
		cfg:              deps.Config,
		cfgFn:            deps.ConfigFn,
		nowFn:            deps.Now,
		logf:             deps.Logf,
		restoreDelay:     deps.RestoreDelay,
		planeResolver:    deps.PlaneResolver,
		sessionValidator: deps.SessionValidator,
		rejectMemStore:   deps.RejectMemStore,
		sessionGate:      deps.SessionGate,
		actors:           map[string]*actor{},
		hub:              NewHub(),
	}
	return m
}

func (m *Manager) now() time.Time { return m.nowFn() }

func (m *Manager) Config() Config {
	if m.cfgFn != nil {
		return m.cfgFn().withDefaults()
	}
	return m.cfg.withDefaults()
}

// SetConfig updates the static config (tests / hot reload without ConfigFn).
func (m *Manager) SetConfig(cfg Config) {
	m.mu.Lock()
	m.cfg = cfg
	m.mu.Unlock()
}

// EvalClient returns the evaluator transport.
func (m *Manager) EvalClient() EvalHTTPClient {
	if m.evalFn != nil {
		if c := m.evalFn(); c != nil {
			return c
		}
	}
	if m.eval != nil {
		return m.eval
	}
	return nil
}

// Adapter returns the runtime adapter.
func (m *Manager) Adapter() RuntimeAdapter { return m.adapter }

// Hub returns the goal_status event hub.
func (m *Manager) Hub() *Hub { return m.hub }

func (m *Manager) publish(rec StatusRecord) {
	if m.hub != nil {
		m.hub.Publish(rec)
	}
}

func (m *Manager) getActor(sid string, create bool) (*actor, bool, error) {
	if sid == "" {
		return nil, false, fmt.Errorf("goal: empty session id")
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, false, errors.New("goal manager closed")
	}
	if a, ok := m.actors[sid]; ok {
		m.mu.Unlock()
		return a, true, nil
	}
	m.mu.Unlock()
	if !create {
		return nil, false, nil
	}
	st, ok, err := m.store.Load(sid)
	if err != nil {
		return nil, false, err
	}
	a := newActor(m, sid, st, ok)
	m.mu.Lock()
	if existing, ok2 := m.actors[sid]; ok2 {
		m.mu.Unlock()
		return existing, true, nil
	}
	m.actors[sid] = a
	m.mu.Unlock()
	a.start()
	return a, true, nil
}

// SetGoalInput is the REST Create/replace input.
type SetGoalInput struct {
	Condition       string
	Plane           Plane
	BindingWorkerID string
	SliceBudget     *Budget
	TotalBudget     *GoalBudget
	IdempotencyKey  string
	GoalID          string
}

// SetGoal creates or replaces a session goal (T1).
// checkGates evaluates plan mode / workspace trust / hooks restrictions using
// adapter inspection plus the persisted session spec fallback (cold sessions,
// Bunny plane). Missing trust data fails closed via SessionGate.
func (m *Manager) checkGates(ctx context.Context, sid string) error {
	var snap SessionSnapshot
	if m.adapter != nil {
		if s, err := m.adapter.Inspect(ctx, sid); err == nil {
			snap = s
		}
	}
	cwd, perm, untrusted, hooks := snap.Cwd, snap.PermMode, snap.Untrusted, snap.HooksRestricted
	if m.sessionGate != nil {
		gcwd, gperm, guntrusted, ghooks, gerr := m.sessionGate(sid)
		if gerr != nil {
			return fmt.Errorf("%w: %v", ErrSessionNotFound, gerr)
		}
		if perm == "" {
			perm = gperm
		}
		if cwd == "" {
			cwd = gcwd
		}
		untrusted = untrusted || guntrusted
		hooks = hooks || ghooks
	}
	_ = cwd
	if untrusted {
		return ErrGateUntrusted
	}
	if hooks {
		return ErrGateHooksRestricted
	}
	if strings.EqualFold(strings.TrimSpace(perm), "plan") {
		return ErrPlanMode
	}
	return nil
}

func (m *Manager) SetGoal(ctx context.Context, sid string, in SetGoalInput) (GoalState, error) {
	cfg := m.Config()
	if !cfg.ControllerEnabled() {
		return GoalState{}, ErrControllerOff
	}
	if cfg.HooksRestricted {
		return GoalState{}, ErrGateHooksRestricted
	}
	if _, isMem := m.store.(*MemStore); isMem && m.rejectMemStore {
		return GoalState{}, ErrMemStore
	}
	if m.sessionValidator != nil {
		if err := m.sessionValidator(sid); err != nil {
			return GoalState{}, fmt.Errorf("%w: %v", ErrSessionNotFound, err)
		}
	}
	if err := m.checkGates(context.Background(), sid); err != nil {
		return GoalState{}, err
	}
	cond := CleanCondition(in.Condition)
	if cond == "" || len([]rune(cond)) > cfg.MaxConditionChars {
		return GoalState{}, fmt.Errorf("%w: condition must be 1..%d characters", ErrInvalidCondition, cfg.MaxConditionChars)
	}
	a, _, err := m.getActor(sid, true)
	if err != nil {
		return GoalState{}, err
	}
	st, has := a.snapshot()
	plane := in.Plane
	if plane == "" || plane == PlaneAuto {
		var resolved Plane
		if m.planeResolver != nil {
			if p := m.planeResolver(sid); p != "" && p != PlaneAuto {
				resolved = p
			}
		}
		if resolved == "" && has && !st.Status.Terminal() && st.Plane != "" {
			resolved = st.Plane
		}
		if resolved == "" {
			if m.adapter != nil {
				resolved = m.adapter.Plane()
			} else {
				resolved = PlaneRC
			}
		}
		plane = resolved
	}
	if has && st.Status == StatusActive && st.Plane != "" && plane != st.Plane {
		return st, ErrGoalPlaneConflict
	}
	// Same-condition active goal is idempotent (no progress reset).
	if has && st.Status == StatusActive && st.Condition == cond {
		return st, nil
	}
	if has && (st.Status == StatusActive || st.Status == StatusPaused) && plane != "" && st.Plane == "" {
		// adopt plane when state lacked it
	}
	ev := Event{
		Type:        EventSetGoal,
		Now:         m.now(),
		Condition:   cond,
		GoalID:      in.GoalID,
		Source:      "cmd",
		ToPlane:     plane,
		SliceBudget: in.SliceBudget,
		TotalBudget: in.TotalBudget,
	}
	if ev.GoalID == "" {
		ev.GoalID = newGoalID()
	}
	res, err := a.call(ctx, ev)
	if err != nil {
		return st, err
	}
	// If the actor had no plane yet, stamp it via a direct stored update is
	// handled by the adapter's plane at creation time; we persist the plane by
	// ensuring the adapter knows. For RC/Bunny adapters Plane() is fixed.
	if res.Plane == "" {
		res.Plane = plane
	}
	return res, nil
}

// GetGoal returns the latest goal state (including tombstones).
func (m *Manager) GetGoal(ctx context.Context, sid string) (GoalState, bool, error) {
	a, ok, err := m.getActor(sid, false)
	if err == nil && ok {
		st, has := a.snapshot()
		return st, has, nil
	}
	st, has, lerr := m.store.Load(sid)
	if lerr != nil {
		return GoalState{}, false, lerr
	}
	return st, has, nil
}

// Pause pauses an active goal (T24).
func (m *Manager) Pause(ctx context.Context, sid, reason string, kind PauseKind) (GoalState, error) {
	a, ok, err := m.getActor(sid, false)
	if err != nil {
		return GoalState{}, err
	}
	if !ok {
		st, has, _ := m.store.Load(sid)
		if !has || st.Status.Terminal() {
			return GoalState{}, ErrNoActiveGoal
		}
		a, _, err = m.getActor(sid, true)
		if err != nil {
			return GoalState{}, err
		}
	}
	st, _ := a.snapshot()
	if st.GoalID == "" || st.Status.Terminal() {
		return st, ErrNoActiveGoal
	}
	if st.Status == StatusPaused {
		return st, nil
	}
	if kind == "" {
		kind = PauseManual
	}
	return a.call(ctx, Event{Type: EventPause, Now: m.now(), Reason: reason, PauseKind: kind})
}

// Resume resumes a paused goal (REST /goal/resume).
func (m *Manager) Resume(ctx context.Context, sid, reason string) (GoalState, error) {
	if !m.Config().ControllerEnabled() {
		return GoalState{}, ErrControllerOff
	}
	a, ok, err := m.getActor(sid, false)
	if err != nil {
		return GoalState{}, err
	}
	if !ok {
		st, has, _ := m.store.Load(sid)
		if !has || st.Status != StatusPaused {
			return GoalState{}, ErrNotPaused
		}
		a, _, err = m.getActor(sid, true)
		if err != nil {
			return GoalState{}, err
		}
	}
	st, _ := a.snapshot()
	if st.GoalID == "" || st.Status != StatusPaused {
		return st, ErrNotPaused
	}
	return a.call(ctx, Event{Type: EventResume, Now: m.now(), Reason: reason})
}

// Clear removes the goal and writes the native clear sentinel tombstone (T28).
func (m *Manager) Clear(ctx context.Context, sid string, expectedEpoch *int64) (bool, error) {
	a, ok, err := m.getActor(sid, false)
	if err != nil {
		return false, err
	}
	if !ok {
		st, has, _ := m.store.Load(sid)
		if !has || st.Status.Terminal() {
			return true, nil
		}
		a, _, err = m.getActor(sid, true)
		if err != nil {
			return false, err
		}
	}
	st, _ := a.snapshot()
	if expectedEpoch != nil && !st.Status.Terminal() && *expectedEpoch != st.Epoch {
		return false, ErrStaleEpoch
	}
	if st.GoalID == "" {
		return true, nil
	}
	if _, err := a.call(ctx, Event{Type: EventClear, Now: m.now()}); err != nil {
		return false, err
	}
	return true, nil
}

// Proposal returns the current pending proposal (if any).
func (m *Manager) Proposal(ctx context.Context, sid string) (*GoalProposal, error) {
	st, has, err := m.GetGoal(ctx, sid)
	if err != nil || !has {
		return nil, err
	}
	return st.PendingProposal, nil
}

// DecideProposal approves or declines a pending SetGoal(ask_user) proposal (T4).
func (m *Manager) DecideProposal(ctx context.Context, sid, proposalID, decision string) (GoalState, error) {
	a, ok, err := m.getActor(sid, false)
	if err != nil {
		return GoalState{}, err
	}
	if !ok {
		return GoalState{}, fmt.Errorf("goal: proposal not found")
	}
	st, _ := a.snapshot()
	if st.PendingProposal == nil {
		return st, fmt.Errorf("goal: proposal not found")
	}
	if proposalID == "" || st.PendingProposal.ProposalID != proposalID {
		return st, fmt.Errorf("goal: proposal not found")
	}
	if m.now().After(st.PendingProposal.ExpiresAt) && decision == "approve" {
		return st, fmt.Errorf("goal: proposal expired")
	}
	ev := Event{Type: EventProposalDecision, Now: m.now(), ProposalID: proposalID, Decision: decision, GoalID: newGoalID()}
	return a.call(ctx, ev)
}

// OnTurnSettled routes a typed turn outcome to the session actor (T6/T19/T25).
func (m *Manager) OnTurnSettled(ctx context.Context, ev TurnSettledEvent) {
	if ev.SessionID == "" {
		return
	}
	a, ok, err := m.getActor(ev.SessionID, false)
	if err != nil {
		return
	}
	if !ok {
		// Only wake dormant goals when there is a persisted non-terminal state.
		st, has, lerr := m.store.Load(ev.SessionID)
		if lerr != nil || !has || st.Status.Terminal() {
			return
		}
		a, _, err = m.getActor(ev.SessionID, true)
		if err != nil {
			return
		}
	}
	if strings.HasPrefix(ev.TurnKey, "goal:") {
		parts := strings.Split(ev.TurnKey, ":")
		if len(parts) >= 4 {
			if ev.Seq == 0 {
				var seq uint64
				_, _ = fmt.Sscanf(parts[len(parts)-2], "%d", &seq)
				ev.Seq = seq
			}
			if ev.Epoch == 0 {
				var epoch int64
				_, _ = fmt.Sscanf(strings.TrimPrefix(parts[len(parts)-1], "e"), "%d", &epoch)
				ev.Epoch = epoch
			}
		}
	}
	gev := Event{
		Type:            EventTurnSettled,
		Now:             m.now(),
		Outcome:         ev.Outcome,
		TurnKey:         ev.TurnKey,
		Epoch:           ev.Epoch,
		Seq:             ev.Seq,
		Failure:         ev.Failure,
		ModelCalls:      ev.ModelCalls,
		Tokens:          ev.Tokens,
		BackgroundTasks: ev.BackgroundTasks,
		ToolCalls:       ev.ToolCalls,
		ToolDigest:      ev.ToolDigest,
	}
	a.send(gev)
}

// OnUserMessage wakes a model_pause goal on a genuine plain-text user message
// (T27) and marks active goals for a post-user-turn evaluation (C2).
func (m *Manager) OnUserMessage(ctx context.Context, sid string, isPlainUser bool) {
	if !isPlainUser || sid == "" {
		return
	}
	a, ok, err := m.getActor(sid, false)
	if err != nil || !ok {
		st, has, lerr := m.store.Load(sid)
		if lerr != nil || !has || st.Status.Terminal() {
			return
		}
		a, _, err = m.getActor(sid, true)
		if err != nil {
			return
		}
	}
	a.send(Event{Type: EventUserMessage, Now: m.now(), IsPlainUser: true})
}

// ClearForSession stops timers, cancels in-flight goal turns and tombstones the
// goal before the session itself is deleted (E7).
func (m *Manager) ClearForSession(ctx context.Context, sid, reason string) error {
	if !strings.HasPrefix(reason, "") {
		reason = "session_cleared"
	}
	cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	a, ok, err := m.getActor(sid, false)
	if err != nil {
		return err
	}
	if !ok {
		st, has, lerr := m.store.Load(sid)
		if lerr != nil || !has || st.Status.Terminal() {
			return nil
		}
		a, _, err = m.getActor(sid, true)
		if err != nil {
			return err
		}
	}
	st, _ := a.snapshot()
	if st.GoalID != "" && !st.Status.Terminal() {
		if _, cerr := a.call(cctx, Event{Type: EventClear, Now: m.now()}); cerr != nil {
			m.logf("goal: ClearForSession timeout/err sid=%s: %v", sid, cerr)
		}
	}
	m.mu.Lock()
	delete(m.actors, sid)
	m.mu.Unlock()
	a.stop()
	return nil
}

// ApplyControllerOff pauses all active goals on emergency shutdown.
func (m *Manager) ApplyControllerOff(ctx context.Context) int {
	active, err := m.store.ListActive()
	if err != nil {
		return 0
	}
	n := 0
	for _, st := range active {
		if st.Status == StatusActive {
			a, _, err := m.getActor(st.SessionID, true)
			if err != nil {
				continue
			}
			_, _ = a.call(ctx, Event{Type: EventControllerDisabled, Now: m.now()})
			n++
		}
	}
	return n
}

// BudgetResets marks limits to clear explicitly (0 means "clear the limit").
type BudgetResets struct {
	ResetMaxTurns    bool
	ResetMaxTokens   bool
	ResetMaxWallTime bool
	ResetDeadline    bool
}

// UpdateBudget adjusts a goal's budgets without resetting progress.
func (m *Manager) UpdateBudget(ctx context.Context, sid string, slice *Budget, total *GoalBudget, resets ...BudgetResets) (GoalState, error) {
	a, ok, err := m.getActor(sid, false)
	if err != nil {
		return GoalState{}, err
	}
	if !ok {
		st, has, lerr := m.store.Load(sid)
		if lerr != nil || !has || st.Status.Terminal() {
			return GoalState{}, ErrNoActiveGoal
		}
		a, _, err = m.getActor(sid, true)
		if err != nil {
			return GoalState{}, err
		}
	}
	ev := Event{Type: EventUpdateBudget, Now: m.now(), SliceBudget: slice, TotalBudget: total}
	if len(resets) > 0 {
		ev.ResetMaxTurns = resets[0].ResetMaxTurns
		ev.ResetMaxTokens = resets[0].ResetMaxTokens
		ev.ResetMaxWallTime = resets[0].ResetMaxWallTime
		ev.ResetDeadline = resets[0].ResetDeadline
	}
	return a.call(ctx, ev)
}

// RestoreAll reconciles all active goals from KV after a process restart (§7.3).
func (m *Manager) RestoreAll(ctx context.Context) error {
	active, err := m.store.ListActive()
	if err != nil {
		return err
	}
	for _, st := range active {
		sid := st.SessionID
		delay := m.restoreDelayFor(sid)
		go func() {
			if delay > 0 {
				select {
				case <-time.After(delay):
				case <-ctx.Done():
					return
				}
			}
			_ = m.RestoreSessionNow(sid)
		}()
	}
	return nil
}

func (m *Manager) restoreDelayFor(sid string) time.Duration {
	if m.restoreDelay != nil {
		return m.restoreDelay(sid)
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(sid))
	// 5–30s deterministic stagger to avoid a restart thundering herd.
	return 5*time.Second + time.Duration(h.Sum32()%25)*time.Second
}

// RestoreSessionNow performs the restart reconciliation for one session.
func (m *Manager) RestoreSessionNow(sid string) error {
	st, has, err := m.store.Load(sid)
	if err != nil || !has || st.Status.Terminal() {
		return err
	}
	if st.BindingWorkerID != "" {
		if b, ok := m.adapter.(interface{ BindWorker(string, string) }); ok {
			b.BindWorker(sid, st.BindingWorkerID)
		}
	}
	a, _, err := m.getActor(sid, true)
	if err != nil {
		return err
	}
	if st.PendingHandoff != nil {
		if st.PendingHandoff.Phase == "migrated" || st.Plane == st.PendingHandoff.ToPlane {
			a.send(Event{Type: EventHandoffComplete, Now: m.now()})
		} else {
			a.send(Event{Type: EventHandoffRollback, Now: m.now(), Reason: "process restarted during handoff"})
		}
		return nil
	}
	switch st.Status {
	case StatusPaused:
		return nil
	case StatusActive:
		switch st.Phase {
		case PhaseTurnRunning:
			// If the adopted runner still has this turn running, let its settle
			// callback drive evaluation; otherwise reconcile as interrupted.
			if m.adapter != nil {
				if snap, ierr := m.adapter.Inspect(context.Background(), sid); ierr == nil && snap.TurnRunning {
					if st.ActiveTurnKey != "" && snap.RunningTurnKey == st.ActiveTurnKey {
						return nil
					}
				}
			}
			a.send(Event{
				Type: EventTurnRejected, Now: m.now(), TurnKey: st.ActiveTurnKey, Epoch: st.Epoch,
				Reason:  "server_restart",
				Failure: &UpstreamFailure{Kind: FailureNetwork, IsTransient: true, Message: "server restart interrupted goal turn"},
			})
		case PhaseRetryBackoff:
			at := m.now()
			if st.RetryAt != nil {
				at = *st.RetryAt
			}
			a.startTimerIfDue("retry", at, st.Epoch, st)
		case PhaseQuotaWaiting:
			at := m.now()
			if st.QuotaResetAt != nil {
				at = *st.QuotaResetAt
			}
			a.startTimerIfDue("quota", at, st.Epoch, st)
		case PhaseEvaluating:
			a.send(Event{Type: EventTimer, TimerKind: "eval_now", Epoch: st.Epoch, Now: m.now()})
		case PhaseBgDeferring:
			// Reconcile immediately on restart: the background task may have
			// finished (or died) while we were down; don't wait out the old
			// check-in window before inspecting.
			a.send(Event{Type: EventTimer, TimerKind: "bg_checkin", Epoch: st.Epoch, Now: m.now()})
		default:
			a.send(Event{Type: EventDispatch, Now: m.now()})
		}
	}
	return nil
}

// Shutdown stops all actors without modifying persisted goals.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.closed = true
	actors := make([]*actor, 0, len(m.actors))
	for _, a := range m.actors {
		actors = append(actors, a)
	}
	m.actors = map[string]*actor{}
	m.mu.Unlock()
	for _, a := range actors {
		a.stop()
	}
}

// -----------------------------------------------------------------------------
// Tool service methods
// -----------------------------------------------------------------------------

func normalizeGoalSessionID(sid string) string {
	if i := strings.Index(sid, ":w:"); i > 0 {
		return sid[:i]
	}
	return sid
}

func (m *Manager) SetGoalFromTool(ctx context.Context, sessionID, turnID, condition string, askUser bool) (string, error) {
	sessionID = normalizeGoalSessionID(sessionID)
	cfg := m.Config()
	if !cfg.ControllerEnabled() || cfg.ModelProposedGoals == "disabled" {
		return "", errors.New("SetGoal is disabled for this session")
	}
	cond := CleanCondition(condition)
	if cond == "" || len([]rune(cond)) > 500 {
		return "", errors.New("SetGoal condition must be 1..500 characters")
	}
	if _, isMem := m.store.(*MemStore); isMem && m.rejectMemStore {
		return "", ErrMemStore
	}
	if err := m.checkGates(ctx, sessionID); err != nil {
		return "", err
	}
	a, _, err := m.getActor(sessionID, true)
	if err != nil {
		return "", err
	}
	if turnID == "" {
		if cur, ok := a.snapshot(); ok && cur.Phase == PhaseTurnRunning {
			turnID = cur.ActiveTurnKey
		}
	}
	ev := Event{
		Type: EventSetGoalTool, Now: m.now(), Condition: cond, AskUser: askUser,
		TurnID: turnID, GoalID: newGoalID(), Source: "tool",
	}
	st, err := a.call(ctx, ev)
	if err != nil {
		return "", err
	}
	if st.PendingProposal != nil && st.PendingProposal.Condition == cond {
		return SetGoalResultProposal, nil
	}
	if st.Status == StatusActive && st.Condition == cond {
		return SetGoalResultDirect, nil
	}
	return SetGoalResultProposal, nil
}

func (m *Manager) PauseGoalFromTool(ctx context.Context, sessionID, turnID, reason string) (string, error) {
	sessionID = normalizeGoalSessionID(sessionID)
	st, has, err := m.GetGoal(ctx, sessionID)
	if err != nil {
		return "", err
	}
	if !has || st.GoalID == "" || st.Status.Terminal() {
		return PauseGoalResultNone, errors.New(PauseGoalResultNone)
	}
	if st.Status == StatusPaused {
		return PauseGoalResultAlready, errors.New(PauseGoalResultAlready)
	}
	curTurn := turnID
	if curTurn == "" {
		curTurn = st.ActiveTurnKey
	}
	if st.SetTurnID != "" && curTurn != "" && curTurn == st.SetTurnID {
		return PauseGoalResultSetTurn, errors.New(PauseGoalResultSetTurn)
	}
	a, _, err := m.getActor(sessionID, true)
	if err != nil {
		return "", err
	}
	if _, err := a.call(ctx, Event{Type: EventPause, Now: m.now(), Reason: reason, PauseKind: PauseModelPause, TurnID: curTurn}); err != nil {
		return "", err
	}
	return PauseGoalResultOK, nil
}

func (m *Manager) GetGoalJSON(sessionID string) (string, error) {
	sessionID = normalizeGoalSessionID(sessionID)
	st, has, err := m.GetGoal(context.Background(), sessionID)
	if err != nil {
		return "", err
	}
	return GetGoalPayload(st, has), nil
}

// -----------------------------------------------------------------------------
// Event hub (goal_status SSE)
// -----------------------------------------------------------------------------

type Hub struct {
	mu   sync.RWMutex
	subs map[string]map[chan StatusRecord]struct{}
}

func NewHub() *Hub {
	return &Hub{subs: map[string]map[chan StatusRecord]struct{}{}}
}

func (h *Hub) Subscribe(sessionID string) (<-chan StatusRecord, func()) {
	ch := make(chan StatusRecord, 32)
	h.mu.Lock()
	if h.subs[sessionID] == nil {
		h.subs[sessionID] = map[chan StatusRecord]struct{}{}
	}
	h.subs[sessionID][ch] = struct{}{}
	h.mu.Unlock()
	cancel := func() {
		h.mu.Lock()
		if m := h.subs[sessionID]; m != nil {
			delete(m, ch)
			if len(m) == 0 {
				delete(h.subs, sessionID)
			}
		}
		h.mu.Unlock()
	}
	return ch, cancel
}

func (h *Hub) Publish(rec StatusRecord) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.subs[rec.SessionID] {
		select {
		case ch <- rec:
		default:
		}
	}
}

// OnWorkerRemoved pauses an active goal when its bound Bunny worker is deleted.
func (m *Manager) OnWorkerRemoved(sid, workerID string) {
	a, ok, err := m.getActor(sid, false)
	if err != nil {
		return
	}
	if !ok {
		loaded, has, lerr := m.store.Load(sid)
		if lerr != nil || !has || loaded.Status.Terminal() {
			return
		}
		if loaded.BindingWorkerID != "" && loaded.BindingWorkerID != workerID {
			return
		}
		a, _, err = m.getActor(sid, true)
		if err != nil {
			return
		}
	}
	st, _ := a.snapshot()
	if st.GoalID == "" || st.Status.Terminal() {
		return
	}
	if st.BindingWorkerID != "" && st.BindingWorkerID != workerID {
		return
	}
	a.send(Event{Type: EventPause, Now: m.now(), PauseKind: PauseWorkerRemoved, Reason: "goal worker removed"})
}
