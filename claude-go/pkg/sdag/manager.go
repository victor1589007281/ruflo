package sdag

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var _ Service = (*Manager)(nil)

// Manager coordinates per-run actors, hook fan-in, wake delivery and recovery.
//
// Required ManagerDeps (NewManager fails when missing):
//   - Store: authoritative persistence (never closed by Shutdown).
//   - Driver: node/wake session driver (SendTurn / Inspect / RecentTranscript).
//   - StepFn: pure state transition function (injected by main.go as sdag.Step).
//
// Optional deps: Audit (defaults to NopAudit), GateRunner, ValidateSpecFn,
// RenderWakeFn, ModelExists, ProvisionSession, Now, Logf, SecretKey, ToolsBaseURL.
// Package-level Step/ValidateSpec/RenderWake/store/driver constructors are never
// referenced directly so WP-4 stays decoupled and testable in isolation.
type Manager struct {
	deps ManagerDeps

	mu            sync.RWMutex
	actors        map[string]*actor
	sessionToRun  map[string]map[string]bool // sessionID -> set of runIDs
	runSessions   map[string]map[string]bool // runID -> set of sessionIDs (reverse index)
	closed        atomic.Bool
	lastIndexScan time.Time

	ctx    context.Context
	cancel context.CancelFunc

	startOnce    sync.Once
	shutdownOnce sync.Once
	wg           sync.WaitGroup
	effectSem    chan struct{} // bounds concurrent effect/gate/transcript IO goroutines

	timersMu sync.Mutex
	timers   map[string]*time.Timer

	inflightWakes      sync.Map // "runID|turnKey" -> bool (wake delivery in progress)
	inflightDispatches sync.Map // "runID|turnKey" -> bool (node dispatch in progress)
	wakeFailMu         sync.Mutex
	wakeFailCounts     map[string]int // "runID|turnKey" -> consecutive failed SendTurn attempts
	secretWarned       sync.Once
}

// NewManager validates required dependencies and builds an idle Manager.
// Start must be called to launch background recovery and the reconciler, though
// synchronous APIs (StartRun, GetRun, InvokeTool, ...) also work before Start.
func NewManager(deps ManagerDeps) (*Manager, error) {
	if deps.Store == nil {
		return nil, errors.New("sdag: NewManager requires deps.Store")
	}
	if deps.Driver == nil {
		return nil, errors.New("sdag: NewManager requires deps.Driver")
	}
	if deps.StepFn == nil {
		return nil, errors.New("sdag: NewManager requires deps.StepFn")
	}
	if deps.Audit == nil {
		deps.Audit = NopAudit()
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Logf == nil {
		deps.Logf = log.Printf
	}
	m := &Manager{
		deps:           deps,
		actors:         map[string]*actor{},
		sessionToRun:   map[string]map[string]bool{},
		runSessions:    map[string]map[string]bool{},
		timers:         map[string]*time.Timer{},
		wakeFailCounts: map[string]int{},
		effectSem:      make(chan struct{}, 64),
	}
	m.ctx, m.cancel = context.WithCancel(context.Background())
	return m, nil
}

// Start is idempotent. It launches asynchronous RestoreAll and a 30s periodic
// reconciler. Cancelling the passed ctx cancels background work like Shutdown.
func (m *Manager) Start(ctx context.Context) error {
	m.startOnce.Do(func() {
		if ctx != nil && ctx.Done() != nil {
			m.wg.Add(1)
			go func() {
				defer m.wg.Done()
				select {
				case <-ctx.Done():
					m.cancel()
				case <-m.ctx.Done():
				}
			}()
		}
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			if err := m.RestoreAll(m.ctx); err != nil && !errors.Is(err, context.Canceled) {
				m.logf("sdag: RestoreAll failed: %v", err)
			}
		}()
		m.wg.Add(1)
		go m.reconcileLoop()
	})
	return nil
}

// Shutdown cancels background loops/timers and stops all run actors.
// It never closes the shared Store or Audit sink (owned by main.go).
func (m *Manager) Shutdown() {
	m.shutdownOnce.Do(func() {
		m.mu.Lock()
		m.closed.Store(true)
		actors := make([]*actor, 0, len(m.actors))
		for _, a := range m.actors {
			actors = append(actors, a)
		}
		m.actors = map[string]*actor{}
		m.mu.Unlock()

		m.cancel()

		m.timersMu.Lock()
		for k, t := range m.timers {
			if t != nil {
				t.Stop()
			}
			delete(m.timers, k)
		}
		m.timersMu.Unlock()

		for _, a := range actors {
			a.stop()
		}

		done := make(chan struct{})
		go func() {
			m.wg.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			m.logf("sdag: Shutdown timed out waiting for background goroutines")
		}
	})
}

func (m *Manager) now() time.Time {
	if m.deps.Now != nil {
		return m.deps.Now()
	}
	return time.Now()
}

func (m *Manager) logf(format string, args ...any) {
	if m.deps.Logf != nil {
		m.deps.Logf(format, args...)
	}
}

// runToken derives the deterministic plaintext coordinator token for a run.
// Never persisted; only its SHA-256 hex hash is stored in CoordinatorState.
func (m *Manager) runToken(runID string) string {
	key := m.deps.SecretKey
	if len(key) == 0 {
		m.secretWarned.Do(func() {
			m.logf("sdag: SecretKey empty; using insecure fallback key (test only)")
		})
		key = []byte("sdag-test-fallback-secret")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("sdag-run-token:" + runID))
	return hex.EncodeToString(mac.Sum(nil))
}

func sdagTokenHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (m *Manager) getOrStartActor(runID string) *actor {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed.Load() {
		return nil
	}
	if a, ok := m.actors[runID]; ok {
		return a
	}
	a := newActor(m, runID)
	m.actors[runID] = a
	a.start()
	return a
}

func (m *Manager) updateSessionIndex(st *DagRunState) {
	if st == nil || st.RunID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed.Load() {
		return
	}
	if st.Status.Terminal() {
		// Drop index mappings for finished runs so the hot fan-in path stays small.
		for sid := range m.runSessions[st.RunID] {
			delete(m.sessionToRun, sid)
		}
		delete(m.runSessions, st.RunID)
		return
	}
	nextSessions := map[string]bool{}
	if st.Coordinator.SessionID != "" {
		nextSessions[st.Coordinator.SessionID] = true
	}
	for _, ns := range st.Nodes {
		if ns != nil && ns.SessionID != "" {
			nextSessions[ns.SessionID] = true
		}
	}
	for sid := range m.runSessions[st.RunID] {
		if !nextSessions[sid] {
			delete(m.sessionToRun[sid], st.RunID)
			if len(m.sessionToRun[sid]) == 0 {
				delete(m.sessionToRun, sid)
			}
		}
	}
	for sid := range nextSessions {
		set := m.sessionToRun[sid]
		if set == nil {
			set = map[string]bool{}
			m.sessionToRun[sid] = set
		}
		set[st.RunID] = true
	}
	m.runSessions[st.RunID] = nextSessions
}

func (m *Manager) runIDsForSession(sessionID string) []string {
	m.mu.RLock()
	set := m.sessionToRun[sessionID]
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	m.mu.RUnlock()
	return ids
}

// rebuildSessionIndex lazily rebuilds sessionToRun from active runs in Store
// (throttled so unknown-session hook fan-out stays O(1) and never hammers Store).
func (m *Manager) rebuildSessionIndex() {
	m.mu.Lock()
	if time.Since(m.lastIndexScan) < 5*time.Second || m.closed.Load() {
		m.mu.Unlock()
		return
	}
	m.lastIndexScan = time.Now()
	m.mu.Unlock()

	states, err := m.deps.Store.ListActive()
	if err != nil {
		return
	}
	for i := range states {
		m.updateSessionIndex(&states[i])
	}
}

func (m *Manager) scheduleTimer(key string, delay time.Duration, fn func()) {
	if delay < 0 {
		delay = 0
	}
	m.timersMu.Lock()
	if m.closed.Load() || m.ctx.Err() != nil {
		m.timersMu.Unlock()
		return
	}
	if old, ok := m.timers[key]; ok && old != nil {
		old.Stop()
	}
	var t *time.Timer
	t = time.AfterFunc(delay, func() {
		m.timersMu.Lock()
		current := m.timers[key]
		if current == t {
			delete(m.timers, key)
		}
		m.timersMu.Unlock()
		if current != t {
			return // superseded by a newer timer with the same dedup key
		}
		if m.ctx.Err() != nil {
			return
		}
		fn()
	})
	m.timers[key] = t
	m.timersMu.Unlock()
}

// goBackground runs fn on m.ctx with a bounded concurrency semaphore and wg tracking.
func (m *Manager) goBackground(fn func(ctx context.Context)) {
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		select {
		case m.effectSem <- struct{}{}:
			defer func() { <-m.effectSem }()
		case <-m.ctx.Done():
			return
		}
		defer func() {
			if r := recover(); r != nil {
				m.logf("sdag: recovered panic in background task: %v", r)
			}
		}()
		fn(m.ctx)
	}()
}

// ---------------------------------------------------------------------------
// Service methods
// ---------------------------------------------------------------------------

func sdagMergeOverrides(raw []byte, overrides map[string]string) ([]byte, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil, NewError(400, "invalid_spec", "spec is required")
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		// Tolerate double-encoded JSON strings.
		var s string
		if uerr := json.Unmarshal(raw, &s); uerr == nil {
			if uerr2 := json.Unmarshal([]byte(s), &obj); uerr2 == nil {
				goto parsed
			}
		}
		return nil, NewError(400, "invalid_spec", "spec is not a valid JSON object: "+err.Error())
	}
parsed:
	if obj == nil {
		return nil, NewError(400, "invalid_spec", "spec must be a JSON object")
	}
	if len(overrides) > 0 {
		if ov, ok := overrides["coordinator"]; ok && ov != "" {
			coord, _ := obj["coordinator"].(map[string]any)
			if coord == nil {
				coord = map[string]any{}
				obj["coordinator"] = coord
			}
			coord["model"] = ov
		}
		if rawNodes, ok := obj["nodes"].([]any); ok {
			for _, rn := range rawNodes {
				nm, _ := rn.(map[string]any)
				if nm == nil {
					continue
				}
				id, _ := nm["id"].(string)
				if ov, ok := overrides[id]; ok && ov != "" {
					nm["model"] = ov
				}
			}
		}
	}
	return json.Marshal(obj)
}

func (m *Manager) ValidateSpec(ctx context.Context, req ValidateRequest) (*ValidateResponse, error) {
	merged, err := sdagMergeOverrides(req.Spec, req.ModelOverrides)
	if err != nil {
		return nil, err
	}
	if m.deps.ValidateSpecFn == nil {
		var spec SessionDagSpec
		if err := json.Unmarshal(merged, &spec); err != nil {
			return &ValidateResponse{Valid: false, Errors: []FieldError{{Path: "", Code: "invalid_spec", Message: err.Error()}}}, nil
		}
		return &ValidateResponse{Valid: true, NormalizedPreview: &spec}, nil
	}
	spec, fieldErrs := m.deps.ValidateSpecFn(merged, ValidateOptions{ModelExists: m.deps.ModelExists})
	return &ValidateResponse{
		Valid:             len(fieldErrs) == 0,
		Errors:            fieldErrs,
		NormalizedPreview: spec,
	}, nil
}

func sdagNewRunID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("run-%d", time.Now().UnixNano())
	}
	return "run-" + hex.EncodeToString(b[:])
}

func firstValidationErrorCode(errs []FieldError) string {
	for _, fe := range errs {
		switch fe.Code {
		case "model_required", "model_unknown", "invalid_spec":
			return fe.Code
		}
	}
	return "invalid_spec"
}

func (m *Manager) StartRun(ctx context.Context, req StartRunRequest) (*StartRunResponse, error) {
	merged, err := sdagMergeOverrides(req.Spec, req.ModelOverrides)
	if err != nil {
		return nil, err
	}
	preResolved := map[string]string{}
	if req.ResolvedCoordinator.Model != "" {
		preResolved["coordinator"] = req.ResolvedCoordinator.Model
	}
	for id, rs := range req.ResolvedNodes {
		if rs.Model != "" {
			preResolved[id] = rs.Model
		}
	}

	var spec *SessionDagSpec
	if m.deps.ValidateSpecFn != nil {
		var fieldErrs []FieldError
		spec, fieldErrs = m.deps.ValidateSpecFn(merged, ValidateOptions{
			ModelExists:       m.deps.ModelExists,
			PreResolvedModels: preResolved,
		})
		if len(fieldErrs) > 0 {
			code := firstValidationErrorCode(fieldErrs)
			msg := fieldErrs[0].Message
			if fieldErrs[0].Path != "" {
				msg = fieldErrs[0].Path + ": " + msg
			}
			serr := NewError(400, code, msg)
			serr.Details = fieldErrs
			return nil, serr
		}
		if spec == nil {
			return nil, NewError(400, "invalid_spec", "validation returned nil spec")
		}
	} else {
		var s SessionDagSpec
		if err := json.Unmarshal(merged, &s); err != nil {
			return nil, NewError(400, "invalid_spec", err.Error())
		}
		spec = &s
	}

	// Apply explicit model overrides to the resolved spec snapshot too so callers
	// with lightweight ValidateSpecFn mocks still get overrides honored.
	if spec.Coordinator.Model == "" && req.ResolvedCoordinator.Model != "" {
		spec.Coordinator.Model = req.ResolvedCoordinator.Model
	}
	if ov, ok := req.ModelOverrides["coordinator"]; ok && ov != "" {
		spec.Coordinator.Model = ov
	}
	coordModel := spec.Coordinator.Model
	if spec.Coordinator.KeepSessionModel && req.ResolvedCoordinator.Model != "" {
		coordModel = req.ResolvedCoordinator.Model
	}
	if coordModel == "" {
		return nil, NewError(400, "model_required", "coordinator model is required")
	}

	now := m.now()
	runID := ""
	// Allocate a collision-free run ID (crypto/rand 6 bytes; loop is belt & braces).
	for i := 0; i < 5; i++ {
		candidate := sdagNewRunID()
		if _, ok, lerr := m.deps.Store.Load(candidate); lerr == nil && !ok {
			runID = candidate
			break
		}
	}
	if runID == "" {
		return nil, errors.New("sdag: could not allocate unique runId")
	}

	// Provision coordinator session synchronously when not pre-resolved.
	coordSess := req.ResolvedCoordinator
	if coordSess.SessionID == "" {
		if m.deps.ProvisionSession == nil {
			return nil, NewError(400, "coordinator_session_required", "resolvedCoordinator.sessionId is empty and no ProvisionSession configured")
		}
		prov, perr := m.deps.ProvisionSession(ctx, ProvisionRequest{RunID: runID, NodeID: "", SpecVersion: 1})
		if perr != nil {
			return nil, NewError(502, "session_provision_failed", "coordinator session provisioning failed: "+perr.Error())
		}
		if coordSess.SessionID == "" {
			coordSess.SessionID = prov.SessionID
		}
		if coordSess.ExecutionTrack == "" {
			coordSess.ExecutionTrack = prov.ExecutionTrack
		}
		if coordSess.WorkerID == "" {
			coordSess.WorkerID = prov.WorkerID
		}
		if coordSess.Cwd == "" {
			coordSess.Cwd = prov.Cwd
		}
		if coordSess.PermMode == "" {
			coordSess.PermMode = prov.PermMode
		}
		if prov.Model != "" && spec.Coordinator.KeepSessionModel {
			coordModel = prov.Model
		}
	}
	if coordSess.SessionID == "" {
		return nil, NewError(502, "session_provision_failed", "coordinator provisioning returned empty sessionId")
	}
	coordTrack := coordSess.ExecutionTrack
	if coordTrack == "" {
		coordTrack = spec.Coordinator.ExecutionTrack
	}
	if coordTrack == "" {
		coordTrack = "rc"
	}
	coordCwd := coordSess.Cwd
	if coordCwd == "" {
		coordCwd = spec.Coordinator.Cwd
	}
	if coordCwd == "" {
		coordCwd = spec.Defaults.Cwd
	}
	coordPerm := coordSess.PermMode
	if coordPerm == "" {
		coordPerm = spec.Coordinator.PermMode
	}
	if coordPerm == "" {
		coordPerm = spec.Defaults.PermMode
	}

	nodes := make(map[string]*NodeState, len(spec.Nodes))
	for _, ns := range spec.Nodes {
		model := ns.Model
		if ov, ok := req.ModelOverrides[ns.ID]; ok && ov != "" {
			model = ov
		}
		rs := req.ResolvedNodes[ns.ID]
		if ns.KeepSessionModel && rs.Model != "" {
			model = rs.Model
		}
		if (ns.Kind == "work" || ns.Kind == "review") && model == "" {
			return nil, NewError(400, "model_required", fmt.Sprintf("node %s model is required", ns.ID))
		}
		track := rs.ExecutionTrack
		if track == "" {
			track = ns.ExecutionTrack
		}
		if track == "" {
			track = spec.Defaults.ExecutionTrack
		}
		if track == "" {
			track = "rc"
		}
		cwd := rs.Cwd
		if cwd == "" {
			cwd = ns.Cwd
		}
		if cwd == "" {
			cwd = spec.Defaults.Cwd
		}
		perm := rs.PermMode
		if perm == "" {
			perm = ns.PermMode
		}
		if perm == "" {
			perm = spec.Defaults.PermMode
		}
		nodes[ns.ID] = &NodeState{
			NodeID:         ns.ID,
			Status:         NodePending,
			Iteration:      1,
			Attempt:        0,
			SessionID:      sdagFirstNonEmpty(rs.SessionID, ns.ReuseSessionID),
			ExecutionTrack: track,
			Model:          model,
			WorkerID:       rs.WorkerID,
			Cwd:            cwd,
			PermMode:       perm,
			UpdatedAt:      now,
		}
	}

	params := req.Params
	if params == nil {
		params = map[string]any{}
	}
	initial := DagRunState{
		Version:     0,
		RunID:       runID,
		Spec:        *spec,
		SpecVersion: 1,
		Status:      RunPending,
		Params:      params,
		CreatedAt:   now,
		UpdatedAt:   now,
		Coordinator: CoordinatorState{
			SessionID:      coordSess.SessionID,
			ExecutionTrack: coordTrack,
			Model:          coordModel,
			WorkerID:       coordSess.WorkerID,
			Cwd:            coordCwd,
			PermMode:       coordPerm,
			RunTokenHash:   sdagTokenHash(m.runToken(runID)),
		},
		Nodes:          nodes,
		FeedbackIters:  map[string]int{},
		ToolsBaseURL:   m.deps.ToolsBaseURL,
		RecentEventIDs: map[string]time.Time{},
		ToolResults:    map[string]ToolCacheEntry{},
	}
	if err := m.deps.Store.Create(initial); err != nil {
		return nil, err
	}
	m.updateSessionIndex(&initial)

	a := m.getOrStartActor(runID)
	if a == nil {
		return nil, errors.New("sdag: manager is shut down")
	}
	next, _, err := a.call(ctx, Event{
		ID:   "started:" + runID,
		Type: EventStarted,
		At:   m.now(),
	})
	if err != nil {
		return nil, err
	}
	status := initial.Status
	coordID := initial.Coordinator.SessionID
	if next != nil {
		status = next.Status
		if next.Coordinator.SessionID != "" {
			coordID = next.Coordinator.SessionID
		}
	}
	return &StartRunResponse{RunID: runID, CoordinatorSessionID: coordID, Status: status}, nil
}

func sdagFirstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func sdagEnsureMaps(st *DagRunState) {
	if st.Nodes == nil {
		st.Nodes = map[string]*NodeState{}
	}
	if st.FeedbackIters == nil {
		st.FeedbackIters = map[string]int{}
	}
	if st.RecentEventIDs == nil {
		st.RecentEventIDs = map[string]time.Time{}
	}
	if st.ToolResults == nil {
		st.ToolResults = map[string]ToolCacheEntry{}
	}
}

func (m *Manager) loadRun(runID string) (*DagRunState, error) {
	st, ok, err := m.deps.Store.Load(runID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, NewError(404, "run_not_found", "run not found: "+runID)
	}
	sdagEnsureMaps(&st)
	return &st, nil
}

func (m *Manager) GetRun(ctx context.Context, runID string) (*DagRunState, error) {
	return m.loadRun(runID)
}

func (m *Manager) ListRuns(ctx context.Context, statusFilter string) ([]RunSummary, error) {
	states, err := m.deps.Store.ListAll()
	if err != nil {
		return nil, err
	}
	out := make([]RunSummary, 0, len(states))
	for _, s := range states {
		if statusFilter != "" {
			if statusFilter == "terminal" {
				if !s.Status.Terminal() {
					continue
				}
			} else if string(s.Status) != statusFilter {
				continue
			}
		}
		openCount := 0
		for _, d := range s.OpenDecisions {
			if d.Status == "open" {
				openCount++
			}
		}
		out = append(out, RunSummary{
			RunID:         s.RunID,
			Name:          s.Spec.Name,
			Status:        s.Status,
			Version:       s.Version,
			CoordinatorID: s.Coordinator.SessionID,
			OpenDecisions: openCount,
			CreatedAt:     s.CreatedAt,
			UpdatedAt:     s.UpdatedAt,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].RunID < out[j].RunID
	})
	return out, nil
}

func (m *Manager) runControl(ctx context.Context, runID string, ev Event) (*DagRunState, error) {
	if _, err := m.loadRun(runID); err != nil {
		return nil, err
	}
	a := m.getOrStartActor(runID)
	if a == nil {
		return nil, errors.New("sdag: manager is shut down")
	}
	if ev.At.IsZero() {
		ev.At = m.now()
	}
	if ev.ID == "" {
		ev.ID = fmt.Sprintf("%s:%s:%d", ev.Type, runID, m.now().UnixNano())
	}
	if _, _, err := a.call(ctx, ev); err != nil {
		return nil, err
	}
	return m.loadRun(runID)
}

func (m *Manager) PauseRun(ctx context.Context, runID string) (*DagRunState, error) {
	return m.runControl(ctx, runID, Event{Type: EventPause})
}

func (m *Manager) ResumeRun(ctx context.Context, runID string) (*DagRunState, error) {
	return m.runControl(ctx, runID, Event{Type: EventResume})
}

func (m *Manager) CancelRun(ctx context.Context, runID string) (*DagRunState, error) {
	return m.runControl(ctx, runID, Event{Type: EventCancel})
}

func (m *Manager) AnswerDecision(ctx context.Context, runID, decisionID, option, note, answeredBy string) (*DagRunState, error) {
	if decisionID == "" {
		return nil, NewError(400, "decision_not_found", "decisionId is required")
	}
	return m.runControl(ctx, runID, Event{
		Type:       EventDecisionAnswer,
		DecisionID: decisionID,
		Option:     option,
		Note:       note,
		AnsweredBy: answeredBy,
	})
}

func (m *Manager) RetryNode(ctx context.Context, runID, nodeID, instruction string) (*DagRunState, error) {
	if nodeID == "" {
		return nil, NewError(400, "node_not_ready", "nodeId is required")
	}
	return m.runControl(ctx, runID, Event{
		Type:        EventRetryNode,
		NodeID:      nodeID,
		Instruction: instruction,
		Note:        instruction,
	})
}

func (m *Manager) ListRunEvents(ctx context.Context, runID string, limit int, beforeID int64) ([]EventLogRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	if m.deps.Audit == nil {
		return []EventLogRecord{}, nil
	}
	events, err := m.deps.Audit.ListEvents(runID, limit, beforeID)
	if err != nil {
		return nil, err
	}
	if events == nil {
		events = []EventLogRecord{}
	}
	return events, nil
}

func (m *Manager) ListRunAttempts(ctx context.Context, runID, nodeID string, limit int) ([]AttemptRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	if m.deps.Audit == nil {
		return []AttemptRecord{}, nil
	}
	attempts, err := m.deps.Audit.ListAttempts(runID, nodeID, limit)
	if err != nil {
		return nil, err
	}
	if attempts == nil {
		attempts = []AttemptRecord{}
	}
	return attempts, nil
}

func (m *Manager) ListRunDecisions(ctx context.Context, runID string) ([]DecisionRecord, error) {
	if m.deps.Audit == nil {
		return []DecisionRecord{}, nil
	}
	decisions, err := m.deps.Audit.ListDecisions(runID)
	if err != nil {
		return nil, err
	}
	if decisions == nil {
		decisions = []DecisionRecord{}
	}
	return decisions, nil
}

// ---------------------------------------------------------------------------
// Coordinator tools (InvokeTool)
// ---------------------------------------------------------------------------

var sdagKnownTools = map[string]bool{
	ToolReadState:       true,
	ToolInspect:         true,
	ToolDispatch:        true,
	ToolProposePatch:    true,
	ToolRunGate:         true,
	ToolRequestDecision: true,
	ToolCheckpoint:      true,
}

func (m *Manager) InvokeTool(ctx context.Context, toolName string, args map[string]any) (any, error) {
	if !sdagKnownTools[toolName] {
		return nil, NewError(400, "unknown_tool", "unknown sdag tool: "+toolName)
	}
	authMap, _ := args["_auth"].(map[string]any)
	authRunID, _ := authMap["runId"].(string)
	authToken, _ := authMap["runToken"].(string)
	if authRunID == "" || authToken == "" {
		return nil, NewError(403, "run_token_invalid", "_auth.runId and _auth.runToken are required")
	}
	st, err := m.loadRun(authRunID)
	if err != nil {
		return nil, err
	}
	if st.RunID != authRunID || subtle.ConstantTimeCompare([]byte(sdagTokenHash(authToken)), []byte(st.Coordinator.RunTokenHash)) != 1 {
		return nil, NewError(403, "run_token_invalid", "invalid run token for run")
	}

	switch toolName {
	case ToolReadState:
		includeOutputs := false
		if b, ok := args["includeOutputs"].(bool); ok {
			includeOutputs = b
		}
		return buildReadStateReply(st, includeOutputs), nil
	case ToolInspect:
		return m.toolInspect(ctx, st, args)
	}

	// Mutating tools go through the run actor -> StepFn -> CAS so state and
	// idempotency (clientCallId in ToolResults) stay serialized.
	argsCopy := maps.Clone(args)
	if argsCopy == nil {
		argsCopy = map[string]any{}
	}
	// Never let the plaintext token enter Event payloads, ToolResults or Audit.
	delete(argsCopy, "_auth")
	delete(argsCopy, "runToken")

	clientCallID, _ := args["clientCallId"].(string)
	if clientCallID == "" {
		clientCallID = sdagRandHex(8)
	}
	evID := "tool:" + st.RunID + ":" + toolName + ":" + clientCallID
	tc := &ToolCall{
		ToolName:     toolName,
		ClientCallID: clientCallID,
		Args:         argsCopy,
		RunToken:     authToken, // json:"-" so it is never serialized into Store/Audit.
	}
	a := m.getOrStartActor(st.RunID)
	if a == nil {
		return nil, errors.New("sdag: manager is shut down")
	}
	_, reply, err := a.call(ctx, Event{
		ID:   evID,
		Type: EventToolAction,
		At:   m.now(),
		Tool: tc,
	})
	if err != nil {
		return nil, err
	}
	if reply == nil {
		reply = map[string]any{"ok": true}
	}
	return reply, nil
}

func sdagRandHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func buildReadStateReply(st *DagRunState, includeOutputs bool) map[string]any {
	coord := map[string]any{
		"sessionId":      st.Coordinator.SessionID,
		"executionTrack": st.Coordinator.ExecutionTrack,
		"model":          st.Coordinator.Model,
		"workerId":       st.Coordinator.WorkerID,
		"cwd":            st.Coordinator.Cwd,
		"permMode":       st.Coordinator.PermMode,
		"activeTurnKey":  st.Coordinator.ActiveTurnKey,
		"activeTurnId":   st.Coordinator.ActiveTurnID,
		"lastCheckpoint": st.Coordinator.LastCheckpoint,
		"expectedNext":   st.Coordinator.ExpectedNext,
		"busySince":      st.Coordinator.BusySince,
		"hasPendingWake": st.Coordinator.PendingOutbox != nil,
	}

	kindByID := map[string]string{}
	titleByID := map[string]string{}
	order := make([]string, 0, len(st.Nodes))
	seen := map[string]bool{}
	for _, ns := range st.Spec.Nodes {
		kindByID[ns.ID] = ns.Kind
		titleByID[ns.ID] = ns.Title
		if _, ok := st.Nodes[ns.ID]; ok && !seen[ns.ID] {
			order = append(order, ns.ID)
			seen[ns.ID] = true
		}
	}
	var extra []string
	for id := range st.Nodes {
		if !seen[id] {
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	order = append(order, extra...)

	nodes := make([]map[string]any, 0, len(order))
	for _, id := range order {
		ns := st.Nodes[id]
		if ns == nil {
			continue
		}
		entry := map[string]any{
			"nodeId":         ns.NodeID,
			"kind":           kindByID[id],
			"title":          titleByID[id],
			"status":         string(ns.Status),
			"iteration":      ns.Iteration,
			"attempt":        ns.Attempt,
			"model":          ns.Model,
			"executionTrack": ns.ExecutionTrack,
			"sessionId":      ns.SessionID,
			"workerId":       ns.WorkerID,
			"verdict":        ns.Verdict,
			"lastError":      ns.LastError,
			"activeTurnKey":  ns.ActiveTurnKey,
		}
		if includeOutputs {
			entry["outputs"] = ns.Outputs
		}
		nodes = append(nodes, entry)
	}

	openDecisions := make([]map[string]any, 0)
	answeredCount := 0
	for _, d := range st.OpenDecisions {
		if d.Status != "open" {
			answeredCount++
			continue
		}
		openDecisions = append(openDecisions, map[string]any{
			"id":        d.ID,
			"nodeId":    d.NodeID,
			"question":  d.Question,
			"options":   d.Options,
			"reason":    d.Reason,
			"createdAt": d.CreatedAt,
		})
	}

	feedbackSummary := make([]map[string]any, 0, len(st.Spec.FeedbackEdges))
	for _, fe := range st.Spec.FeedbackEdges {
		feedbackSummary = append(feedbackSummary, map[string]any{
			"id":            fe.ID,
			"from":          fe.From,
			"to":            fe.To,
			"maxIterations": fe.MaxIterations,
			"used":          st.FeedbackIters[fe.ID],
		})
	}

	return map[string]any{
		"runId":                 st.RunID,
		"status":                string(st.Status),
		"specVersion":           st.SpecVersion,
		"coordinator":           coord,
		"nodes":                 nodes,
		"openDecisions":         openDecisions,
		"answeredDecisionCount": answeredCount,
		"budgetUsed":            st.BudgetUsed,
		"feedbackIters":         st.FeedbackIters,
		"feedbackEdges":         feedbackSummary,
		"lastCheckpoint":        st.Coordinator.LastCheckpoint,
		"expectedNext":          st.Coordinator.ExpectedNext,
		"resultSummary":         st.ResultSummary,
	}
}

func (m *Manager) toolInspect(ctx context.Context, st *DagRunState, args map[string]any) (map[string]any, error) {
	nodeID, _ := args["nodeId"].(string)
	if nodeID == "" {
		return nil, NewError(400, "node_not_ready", "nodeId is required")
	}
	limit := 8
	switch v := args["lines"].(type) {
	case float64:
		limit = int(v)
	case int:
		limit = v
	case int64:
		limit = int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			limit = int(n)
		}
	}
	if limit <= 0 {
		limit = 8
	}
	if limit > 30 {
		limit = 30
	}

	var target SessionTarget
	status, verdict, lastErr := "", "", ""
	var gateResults []GateResult

	if nodeID == "coordinator" {
		coord := st.Coordinator
		target = SessionTarget{
			SessionID:      coord.SessionID,
			ExecutionTrack: coord.ExecutionTrack,
			WorkerID:       coord.WorkerID,
			Cwd:            coord.Cwd,
			Model:          coord.Model,
			PermMode:       coord.PermMode,
		}
		status = string(st.Status)
	} else {
		ns, ok := st.Nodes[nodeID]
		if !ok || ns == nil {
			return nil, NewError(404, "node_not_found", "node not found in run: "+nodeID)
		}
		status, verdict, lastErr = string(ns.Status), ns.Verdict, ns.LastError
		gateResults = ns.GateResults
		target = SessionTarget{
			SessionID:      ns.SessionID,
			ExecutionTrack: ns.ExecutionTrack,
			WorkerID:       ns.WorkerID,
			Cwd:            ns.Cwd,
			Model:          ns.Model,
			PermMode:       ns.PermMode,
		}
	}

	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	msgs, err := m.deps.Driver.RecentTranscript(tctx, target, limit)
	if err != nil {
		return nil, NewError(502, "inspect_failed", "RecentTranscript failed: "+err.Error())
	}

	type item struct {
		Role      string `json:"role"`
		Content   string `json:"content"`
		Timestamp string `json:"timestamp,omitempty"`
	}
	outMsgs := make([]item, 0, len(msgs))
	const maxBytes = 32 * 1024
	budget := maxBytes
	// Walk newest-first so newest content is preserved under the 32KB cap, then reverse.
	for i := len(msgs) - 1; i >= 0; i-- {
		c := msgs[i].Content
		if len(c) > budget {
			c = c[:budget]
		}
		if c == "" && budget <= 0 {
			break
		}
		budget -= len(c)
		ts := ""
		if !msgs[i].Timestamp.IsZero() {
			ts = msgs[i].Timestamp.UTC().Format(time.RFC3339)
		}
		outMsgs = append(outMsgs, item{Role: msgs[i].Role, Content: c, Timestamp: ts})
		if budget <= 0 {
			break
		}
	}
	for l, r := 0, len(outMsgs)-1; l < r; l, r = l+1, r-1 {
		outMsgs[l], outMsgs[r] = outMsgs[r], outMsgs[l]
	}

	return map[string]any{
		"nodeId":      nodeID,
		"status":      status,
		"verdict":     verdict,
		"lastError":   lastErr,
		"gateResults": gateResults,
		"transcript":  outMsgs,
	}, nil
}
