package sdag

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"
)

type actorMsg struct {
	ev      Event
	replyCh chan actorReply // nil for async fire-and-forget
}

type actorReply struct {
	state *DagRunState
	reply map[string]any
	err   error
}

// actor serializes all state transitions for one DagRunState. Only the actor
// goroutine calls StepFn and Store.CompareAndSwap for this run.
type actor struct {
	runID    string
	m        *Manager
	ch       chan actorMsg
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
}

func newActor(m *Manager, runID string) *actor {
	return &actor{
		runID:  runID,
		m:      m,
		ch:     make(chan actorMsg, 256),
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
}

func (a *actor) start() { go a.loop() }

func (a *actor) stop() {
	a.stopOnce.Do(func() { close(a.stopCh) })
	select {
	case <-a.doneCh:
	case <-time.After(3 * time.Second):
	}
}

func (a *actor) loop() {
	defer close(a.doneCh)
	for {
		select {
		case <-a.stopCh:
			return
		case msg := <-a.ch:
			res := a.handleSafe(msg.ev)
			if msg.replyCh != nil {
				msg.replyCh <- res
			}
		}
	}
}

func (a *actor) handleSafe(ev Event) (res actorReply) {
	defer func() {
		if r := recover(); r != nil {
			a.m.logf("sdag: actor panic runID=%s evType=%s: %v", a.runID, ev.Type, r)
			res = actorReply{err: fmt.Errorf("sdag: actor internal panic: %v", r)}
		}
	}()
	res.state, res.reply, res.err = a.handle(ev)
	return res
}

// call posts an event and waits synchronously for the actor's processing.
func (a *actor) call(ctx context.Context, ev Event) (*DagRunState, map[string]any, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
	}
	resp := make(chan actorReply, 1)
	select {
	case a.ch <- actorMsg{ev: ev, replyCh: resp}:
	case <-a.doneCh:
		return nil, nil, errors.New("sdag: run actor stopped")
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	select {
	case r := <-resp:
		return r.state, r.reply, r.err
	case <-a.doneCh:
		return nil, nil, errors.New("sdag: run actor stopped")
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

// trySend enqueues an event without ever blocking the caller (hook fan-in safe).
func (a *actor) trySend(ev Event) bool {
	select {
	case <-a.doneCh:
		return false
	default:
	}
	select {
	case a.ch <- actorMsg{ev: ev}:
		return true
	default:
		a.m.logf("sdag: actor mailbox full, dropping event runID=%s type=%s id=%s", a.runID, ev.Type, ev.ID)
		return false
	}
}

// send enqueues an event waiting up to timeout (or ctx/manager shutdown).
func (a *actor) send(ctx context.Context, ev Event, timeout time.Duration) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	tctx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		tctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	select {
	case a.ch <- actorMsg{ev: ev}:
		return true
	case <-a.doneCh:
		return false
	case <-tctx.Done():
		a.m.logf("sdag: actor send timed out runID=%s type=%s", a.runID, ev.Type)
		return false
	}
}

func (a *actor) handle(ev Event) (*DagRunState, map[string]any, error) {
	m := a.m
	if ev.At.IsZero() {
		ev.At = m.now()
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		curVal, ok, err := m.deps.Store.Load(a.runID)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			return nil, nil, NewError(404, "run_not_found", "run not found: "+a.runID)
		}
		sdagEnsureMaps(&curVal)
		cur := curVal
		curPtr := &cur

		res := safeStep(m.deps.StepFn, curPtr, ev)
		if res.Err != nil {
			return nil, res.Reply, res.Err
		}
		if res.Skip || res.Next == nil || res.Next == curPtr {
			stCopy := *curPtr
			return &stCopy, res.Reply, nil
		}

		next := *res.Next
		sdagEnsureMaps(&next)
		next.Nodes = maps.Clone(next.Nodes)
		if ev.Type == EventTurnSubmitted && ev.Error == "" && ev.NodeID != "" && next.Nodes[ev.NodeID] != nil {
			nc := *next.Nodes[ev.NodeID]
			if nc.WorkerID == "" && ev.WorkerID != "" {
				nc.WorkerID = ev.WorkerID
			}
			if nc.ResolvedCwd == "" && ev.Session != nil && ev.Session.Cwd != "" {
				nc.ResolvedCwd = ev.Session.Cwd
			}
			next.Nodes[ev.NodeID] = &nc
		}
		if next.Coordinator.PendingOutbox != nil {
			ob := *next.Coordinator.PendingOutbox
			if ob.MessageText == "" {
				ob.MessageText = m.renderWakeText(&next, &ob)
			}
			next.Coordinator.PendingOutbox = &ob
		}

		// Fill effect wake text from the (now rendered) outbox so effects carry text too.
		effects := make([]Effect, len(res.Effects))
		copy(effects, res.Effects)
		for i := range effects {
			if effects[i].Type != EffectDeliverCoordinatorWake || effects[i].Wake == nil {
				continue
			}
			w := *effects[i].Wake
			if w.MessageText == "" && next.Coordinator.PendingOutbox != nil &&
				(w.TurnKey == "" || w.TurnKey == next.Coordinator.PendingOutbox.TurnKey) {
				w.MessageText = next.Coordinator.PendingOutbox.MessageText
			}
			effects[i].Wake = &w
		}

		expectedVersion := cur.Version
		next.Version = expectedVersion + 1
		err = m.deps.Store.CompareAndSwap(next, expectedVersion)
		if err != nil {
			if errors.Is(err, ErrVersionConflict) {
				lastErr = err
				continue // reload latest state and re-run StepFn
			}
			return nil, nil, err
		}

		// Reload so Version/UpdatedAt match Store exactly.
		stored := next
		if loaded, lok, lerr := m.deps.Store.Load(a.runID); lerr == nil && lok {
			sdagEnsureMaps(&loaded)
			stored = loaded
		}

		// Narrow actor-local defense: a successful coordinator turn submission must
		// never leave a matching PendingOutbox behind (e.g. partial Step mocks).
		if ev.Type == EventTurnSubmitted && ev.NodeID == "" && ev.Error == "" &&
			stored.Coordinator.PendingOutbox != nil &&
			(ev.TurnKey == "" || stored.Coordinator.PendingOutbox.TurnKey == ev.TurnKey) {
			cur2 := stored
			next2 := stored
			next2.Coordinator = stored.Coordinator
			next2.Coordinator.PendingOutbox = nil
			if next2.Coordinator.ActiveTurnKey == "" && ev.TurnKey != "" {
				next2.Coordinator.ActiveTurnKey = ev.TurnKey
				next2.Coordinator.ActiveTurnID = ev.TurnID
				busy := ev.At
				next2.Coordinator.BusySince = &busy
			}
			if cerr := m.deps.Store.CompareAndSwap(next2, cur2.Version); cerr == nil {
				if loaded, lok, lerr := m.deps.Store.Load(a.runID); lerr == nil && lok {
					sdagEnsureMaps(&loaded)
					stored = loaded
				} else {
					next2.Version = cur2.Version + 1
					stored = next2
				}
			}
		}

		m.updateSessionIndex(&stored)
		m.auditTransition(&cur, &stored, ev)

		if len(effects) > 0 {
			stForEffects := stored
			for _, eff := range effects {
				effCopy := eff
				m.goBackground(func(ctx context.Context) {
					m.executeOneEffect(ctx, &stForEffects, effCopy)
				})
			}
		}

		out := stored
		return &out, res.Reply, nil
	}
	return nil, nil, fmt.Errorf("sdag: CAS conflict after retries: %w", lastErr)
}

func safeStep(fn StepFunc, st *DagRunState, ev Event) (res StepResult) {
	defer func() {
		if r := recover(); r != nil {
			res = StepResult{Err: fmt.Errorf("sdag: StepFn panic: %v", r)}
		}
	}()
	return fn(st, ev)
}

func (m *Manager) renderWakeText(st *DagRunState, ob *WakeOutboxItem) string {
	if m.deps.RenderWakeFn != nil {
		if text := m.deps.RenderWakeFn(st, m.deps.ToolsBaseURL); text != "" {
			return text
		}
	}
	// Fallback plain summary so wake delivery always has content + token placeholder.
	return fmt.Sprintf("# SDAG Run %s (%s)\nWake: %s\nToken: %s\nReady nodes and inbox updates require your review.\n",
		st.RunID, st.Spec.Name, ob.TurnKey, WakeTokenPlaceholder)
}

func sdagAttemptRecordID(runID, nodeID string, iter, attempt int) string {
	return fmt.Sprintf("%s:%s:%d:%d", runID, nodeID, iter, attempt)
}

func sdagJSONString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

// auditTransition projects the committed CAS transition into the SQLite audit
// sink best-effort (errors are logged and never affect state transitions).
func (m *Manager) auditTransition(prev, next *DagRunState, ev Event) {
	if m.deps.Audit == nil {
		return
	}
	nowStr := m.now().UTC().Format(time.RFC3339Nano)

	fromStatus := string(prev.Status)
	toStatus := string(next.Status)
	if ev.NodeID != "" {
		if pn := prev.Nodes[ev.NodeID]; pn != nil {
			fromStatus = string(pn.Status)
		}
		if nn := next.Nodes[ev.NodeID]; nn != nil {
			toStatus = string(nn.Status)
		}
	}
	summary := fmt.Sprintf("%s", ev.Type)
	if ev.NodeID != "" {
		summary = fmt.Sprintf("%s node=%s %s->%s", ev.Type, ev.NodeID, fromStatus, toStatus)
	} else {
		summary = fmt.Sprintf("%s run %s->%s", ev.Type, fromStatus, toStatus)
	}
	payload := sdagJSONString(map[string]any{
		"eventId":    ev.ID,
		"type":       string(ev.Type),
		"nodeId":     ev.NodeID,
		"turnKey":    ev.TurnKey,
		"turnId":     ev.TurnID,
		"outcome":    ev.Outcome,
		"decisionId": ev.DecisionID,
		"runStatus":  string(next.Status),
	})

	rec := EventLogRecord{
		EventID:     fmt.Sprintf("ev-%s-%d", next.RunID, next.Version),
		RunID:       next.RunID,
		Type:        string(ev.Type),
		NodeID:      ev.NodeID,
		FromStatus:  fromStatus,
		ToStatus:    toStatus,
		Summary:     summary,
		PayloadJSON: payload,
		CreatedAt:   nowStr,
	}
	if err := m.deps.Audit.LogEvent(rec); err != nil {
		m.logf("sdag: audit LogEvent failed: %v", err)
	}

	// Decisions: upsert newly added or updated decisions.
	prevDec := map[string]OpenDecision{}
	for _, d := range prev.OpenDecisions {
		prevDec[d.ID] = d
	}
	for _, d := range next.OpenDecisions {
		old, existed := prevDec[d.ID]
		if existed && old.Status == d.Status && old.SelectedOption == d.SelectedOption &&
			old.AnswerNote == d.AnswerNote && old.Question == d.Question {
			continue
		}
		drec := DecisionRecord{
			ID:             d.ID,
			RunID:          next.RunID,
			NodeID:         d.NodeID,
			Reason:         d.Reason,
			Question:       d.Question,
			OptionsJSON:    sdagJSONString(d.Options),
			Status:         d.Status,
			SelectedOption: d.SelectedOption,
			AnswerNote:     d.AnswerNote,
			CreatedAt:      d.CreatedAt.UTC().Format(time.RFC3339Nano),
		}
		if d.AnsweredAt != nil {
			drec.AnsweredAt = d.AnsweredAt.UTC().Format(time.RFC3339Nano)
		}
		if err := m.deps.Audit.UpsertDecision(drec); err != nil {
			m.logf("sdag: audit UpsertDecision failed: %v", err)
		}
	}

	// Attempts: insert rows for newly incremented attempts; update on settle/terminal.
	for id, ns := range next.Nodes {
		if ns == nil || ns.Attempt <= 0 {
			continue
		}
		var pns *NodeState
		if prev != nil {
			pns = prev.Nodes[id]
		}
		attemptNew := pns == nil || ns.Attempt != pns.Attempt || ns.Iteration != pns.Iteration
		attemptID := sdagAttemptRecordID(next.RunID, id, ns.Iteration, ns.Attempt)
		if attemptNew && (ns.Status == NodeDispatching || ns.Status == NodeRunning || ns.Status == NodeVerifying) {
			arec := AttemptRecord{
				ID:              attemptID,
				RunID:           next.RunID,
				NodeID:          id,
				Iteration:       ns.Iteration,
				Attempt:         ns.Attempt,
				TurnKey:         ns.ActiveTurnKey,
				SessionID:       ns.SessionID,
				Status:          "submitted",
				RenderedPrompt:  ns.LastRenderedPrompt,
				GateResultsJSON: sdagJSONString(sdagNonNilGates(ns.GateResults)),
				CreatedAt:       nowStr,
			}
			if err := m.deps.Audit.AppendAttempt(arec); err != nil {
				m.logf("sdag: audit AppendAttempt failed: %v", err)
			}
		}

		statusChanged := pns != nil && pns.Status != ns.Status
		nodeSettled := (ev.Type == EventTurnSettled || ev.Type == EventGateFinished) &&
			(ev.NodeID == id || (ev.NodeID == "" && ns.SessionID != "" && ns.SessionID == ev.SessionID))
		if statusChanged && (ns.Status.Terminal() || nodeSettled) {
			stStr := "completed"
			lowErr := strings.ToLower(ns.LastError)
			switch {
			case strings.Contains(lowErr, "timeout") || ns.LastError == "node_timeout":
				stStr = "timeout"
			case ns.Status == NodeFailed || ns.LastError != "":
				stStr = "failed"
			case ns.Status == NodeCancelled:
				stStr = "superseded"
			}
			finishedAt := ""
			if ns.Status.Terminal() || ev.Type == EventTurnSettled || ev.Type == EventGateFinished {
				finishedAt = nowStr
			}
			tokens := ev.Tokens
			if err := m.deps.Audit.UpdateAttemptStatus(attemptID, stStr, ns.LastOutput, sdagJSONString(sdagNonNilGates(ns.GateResults)), tokens, ns.LastError, finishedAt); err != nil {
				m.logf("sdag: audit UpdateAttemptStatus failed: %v", err)
			}
		}
	}
}

func sdagNonNilGates(g []GateResult) []GateResult {
	if g == nil {
		return []GateResult{}
	}
	return g
}
