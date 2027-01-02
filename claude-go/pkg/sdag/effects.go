package sdag

import (
	"context"
	"fmt"
	"time"
)

// executeEffects runs a batch sequentially (caller handles async dispatch).
func (m *Manager) executeEffects(ctx context.Context, st *DagRunState, effects []Effect) {
	for _, eff := range effects {
		m.executeOneEffect(ctx, st, eff)
	}
}

func (m *Manager) executeOneEffect(ctx context.Context, st *DagRunState, eff Effect) {
	switch eff.Type {
	case EffectDeliverCoordinatorWake:
		if eff.Wake == nil {
			return
		}
		turnKey := eff.Wake.TurnKey
		if turnKey == "" && st.Coordinator.PendingOutbox != nil {
			turnKey = st.Coordinator.PendingOutbox.TurnKey
		}
		if turnKey == "" {
			return
		}
		m.deliverWake(ctx, st.RunID, turnKey, 0, 0)
	case EffectDispatchNode:
		m.deliverNodeTurn(ctx, st.RunID, eff, 0)
	case EffectRunGates:
		m.runNodeGates(ctx, st, eff)
	case EffectInterruptNode:
		m.interruptNode(ctx, st.RunID, eff)
	case EffectScheduleTimer:
		m.scheduleEffectTimer(st.RunID, eff)
	case EffectProvisionSession:
		m.provisionNodeSession(ctx, st, eff)
	case EffectLogEvent:
		if m.deps.Audit != nil {
			_ = m.deps.Audit.LogEvent(EventLogRecord{
				EventID:     fmt.Sprintf("fx-%s-%d-%s", st.RunID, m.now().UnixNano(), sdagRandHex(3)),
				RunID:       st.RunID,
				Type:        "sdag_effect_log",
				NodeID:      eff.NodeID,
				FromStatus:  string(st.Status),
				ToStatus:    string(st.Status),
				Summary:     eff.Reason,
				PayloadJSON: sdagJSONString(map[string]any{"nodeId": eff.NodeID, "reason": eff.Reason, "turnKey": eff.TurnKey}),
				CreatedAt:   m.now().UTC().Format(time.RFC3339Nano),
			})
		}
	}
}

func sdagTargetFromNode(effTarget SessionTarget, ns *NodeState) SessionTarget {
	t := effTarget
	if ns != nil {
		if t.SessionID == "" {
			t.SessionID = ns.SessionID
		}
		if t.ExecutionTrack == "" {
			t.ExecutionTrack = ns.ExecutionTrack
		}
		if t.WorkerID == "" {
			t.WorkerID = ns.WorkerID
		}
		if t.Cwd == "" {
			t.Cwd = ns.Cwd
		}
		if t.Model == "" {
			t.Model = ns.Model
		}
		if t.PermMode == "" {
			t.PermMode = ns.PermMode
		}
	}
	if t.ExecutionTrack == "" {
		t.ExecutionTrack = "rc"
	}
	return t
}

func (m *Manager) deliverNodeTurn(ctx context.Context, runID string, eff Effect, retryNo int) {
	if m.ctx.Err() != nil || eff.NodeID == "" || eff.TurnKey == "" {
		return
	}
	flightKey := runID + "|" + eff.TurnKey
	if _, loaded := m.inflightDispatches.LoadOrStore(flightKey, true); loaded {
		return
	}
	defer m.inflightDispatches.Delete(flightKey)

	st, ok, err := m.deps.Store.Load(runID)
	if err != nil || !ok || st.Status != RunRunning {
		return // skip if run paused/cancelled/terminal
	}
	ns := st.Nodes[eff.NodeID]
	if ns == nil || ns.Status != NodeDispatching || ns.ActiveTurnKey != eff.TurnKey {
		return // stale effect (superseded by feedback reset / retry / cancel)
	}
	target := sdagTargetFromNode(eff.Target, ns)

	// Lazy provisioning when a node session was not pre-resolved at StartRun.
	if target.SessionID == "" {
		if m.deps.ProvisionSession == nil {
			m.postNodeSubmitted(runID, eff, target, TurnReceipt{}, "node session not provisioned")
			return
		}
		pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		sess, perr := m.deps.ProvisionSession(pctx, ProvisionRequest{
			RunID:       runID,
			NodeID:      eff.NodeID,
			SpecVersion: st.SpecVersion,
		})
		cancel()
		if perr != nil || sess.SessionID == "" {
			msg := "node session provisioning failed"
			if perr != nil {
				msg += ": " + perr.Error()
			}
			m.postNodeSubmitted(runID, eff, target, TurnReceipt{}, msg)
			return
		}
		sessCopy := sess
		if a := m.getOrStartActor(runID); a != nil {
			actx, acancel := context.WithTimeout(ctx, 10*time.Second)
			_, _, aerr := a.call(actx, Event{
				ID:        fmt.Sprintf("prov:%s:%s:%d", runID, eff.NodeID, m.now().UnixNano()),
				Type:      EventSessionProvisioned,
				At:        m.now(),
				NodeID:    eff.NodeID,
				SessionID: sess.SessionID,
				Session:   &sessCopy,
			})
			acancel()
			if aerr != nil {
				m.logf("sdag: EventSessionProvisioned failed runID=%s node=%s err=%v", runID, eff.NodeID, aerr)
			}
		}
		target = sdagTargetFromNode(target, &NodeState{
			SessionID:      sess.SessionID,
			ExecutionTrack: sess.ExecutionTrack,
			WorkerID:       sess.WorkerID,
			Cwd:            sess.Cwd,
			Model:          sess.Model,
			PermMode:       sess.PermMode,
		})
		m.updateSessionIndexFromRun(runID)
	}

	// Precheck Inspect so we never submit onto a running turn in the same session.
	if m.deps.Driver != nil {
		ictx, cancel := context.WithTimeout(ctx, 5*time.Second)
		insp, ierr := m.deps.Driver.Inspect(ictx, target)
		cancel()
		if ierr == nil && insp.TurnRunning {
			if insp.RunningTurnKey == eff.TurnKey {
				// Already running with our idempotent TurnKey; reconcile state.
				m.postNodeSubmitted(runID, eff, target, TurnReceipt{TurnID: insp.RunningTurnID, WorkerID: target.WorkerID}, "")
				return
			}
			if retryNo < 12 {
				m.scheduleTimer("node-retry:"+flightKey, 5*time.Second, func() {
					m.deliverNodeTurn(m.ctx, runID, eff, retryNo+1)
				})
			} else {
				m.postNodeSubmitted(runID, eff, target, TurnReceipt{}, "node session busy timeout")
			}
			return
		}
	}

	mode := "turns"
	if eff.Driver == "goal" {
		mode = "goal"
	}
	var budget *TurnBudget
	if eff.MaxRunTokens > 0 || eff.TimeoutMs > 0 {
		budget = &TurnBudget{MaxTokens: eff.MaxRunTokens}
		if eff.TimeoutMs > 0 {
			budget.WallTimeoutSec = int(eff.TimeoutMs / 1000)
		}
	}
	sctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	receipt, err := m.deps.Driver.SendTurn(sctx, target, TurnRequest{
		IdemKey:       eff.TurnKey,
		Text:          eff.Prompt,
		WorkerID:      target.WorkerID,
		Delivery:      "next_turn",
		Mode:          mode,
		GoalCondition: eff.GoalCondition,
		Budget:        budget,
		TimeoutMs:     eff.TimeoutMs,
		Source:        "sdag",
	})
	cancel()
	if err != nil {
		m.logf("sdag: node SendTurn failed runID=%s node=%s turnKey=%s err=%v", runID, eff.NodeID, eff.TurnKey, err)
		m.postNodeSubmitted(runID, eff, target, TurnReceipt{}, err.Error())
		return
	}

	m.postNodeSubmitted(runID, eff, target, receipt, "")
	m.scheduleNodeTimeoutTimer(runID, eff)
}

func (m *Manager) postNodeSubmitted(runID string, eff Effect, target SessionTarget, receipt TurnReceipt, errStr string) {
	a := m.getOrStartActor(runID)
	if a == nil {
		return
	}
	ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
	defer cancel()
	wid := receipt.WorkerID
	if wid == "" {
		wid = target.WorkerID
	}
	sid := target.SessionID
	_, _, err := a.call(ctx, Event{
		ID:        "submit:" + eff.TurnKey,
		Type:      EventTurnSubmitted,
		At:        m.now(),
		NodeID:    eff.NodeID,
		SessionID: sid,
		WorkerID:  wid,
		TurnID:    receipt.TurnID,
		TurnKey:   eff.TurnKey,
		GoalID:    receipt.GoalID,
		Error:     errStr,
		Session: &ResolvedSession{
			SessionID:      sid,
			ExecutionTrack: target.ExecutionTrack,
			Model:          target.Model,
			WorkerID:       wid,
			Cwd:            receipt.ResolvedCwd,
		},
	})
	if err != nil {
		m.logf("sdag: posting node EventTurnSubmitted failed runID=%s node=%s turnKey=%s err=%v", runID, eff.NodeID, eff.TurnKey, err)
	}
}

func (m *Manager) updateSessionIndexFromRun(runID string) {
	if st, ok, err := m.deps.Store.Load(runID); err == nil && ok {
		m.updateSessionIndex(&st)
	}
}

func (m *Manager) nodeTimeoutMs(st *DagRunState, nodeID string, effTimeout int64) int64 {
	if effTimeout > 0 {
		return effTimeout
	}
	for _, ns := range st.Spec.Nodes {
		if ns.ID == nodeID && ns.TimeoutMs > 0 {
			return ns.TimeoutMs
		}
	}
	return st.Spec.Defaults.TimeoutMs
}

func (m *Manager) scheduleNodeTimeoutTimer(runID string, eff Effect) {
	st, ok, err := m.deps.Store.Load(runID)
	if err != nil || !ok {
		return
	}
	timeoutMs := m.nodeTimeoutMs(&st, eff.NodeID, eff.TimeoutMs)
	if timeoutMs <= 0 {
		return
	}
	key := "node-timeout:" + runID + "|" + eff.TurnKey
	m.scheduleTimer(key, time.Duration(timeoutMs)*time.Millisecond, func() {
		cur, ok, err := m.deps.Store.Load(runID)
		if err != nil || !ok || cur.Status.Terminal() {
			return
		}
		ns := cur.Nodes[eff.NodeID]
		if ns == nil || ns.ActiveTurnKey != eff.TurnKey {
			return
		}
		if ns.Status != NodeRunning && ns.Status != NodeDispatching {
			return
		}
		target := sdagTargetFromNode(SessionTarget{}, ns)
		ictx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
		_ = m.deps.Driver.Interrupt(ictx, target, ns.ActiveTurnID, ns.ActiveTurnKey, "node_timeout")
		cancel()
		if a := m.getOrStartActor(runID); a != nil {
			a.send(m.ctx, Event{
				ID:      fmt.Sprintf("ntimeout:%s:%s", runID, eff.TurnKey),
				Type:    EventTimer,
				Reason:  "node_timeout",
				NodeID:  eff.NodeID,
				TurnKey: eff.TurnKey,
				TurnID:  ns.ActiveTurnID,
				Error:   "node_timeout",
				At:      m.now(),
			}, 5*time.Second)
		}
	})
}

func (m *Manager) runNodeGates(ctx context.Context, st *DagRunState, eff Effect) {
	iter, attempt := eff.Iteration, eff.Attempt
	cwd := eff.GatesCwd
	if ns := st.Nodes[eff.NodeID]; ns != nil {
		if iter == 0 {
			iter = ns.Iteration
		}
		if attempt == 0 {
			attempt = ns.Attempt
		}
		if cwd == "" {
			cwd = ns.ResolvedCwd
			if cwd == "" {
				cwd = ns.Cwd
			}
		}
	}
	if cwd == "" {
		cwd = st.Spec.Defaults.Cwd
	}
	if cwd == "" {
		cwd = st.Spec.Workspace.Cwd
	}

	seq := eff.GateRunSeq
	if seq == 0 {
		if ns := st.Nodes[eff.NodeID]; ns != nil {
			seq = ns.GateRunSeq
		}
	}

	// Budget timeout from gate timeouts + generous buffer.
	var totalTimeout time.Duration
	for _, g := range eff.Gates {
		gt := time.Duration(g.TimeoutMs) * time.Millisecond
		if gt <= 0 {
			gt = 120 * time.Second
		}
		totalTimeout += gt
	}
	if totalTimeout <= 0 {
		totalTimeout = 60 * time.Second
	}
	totalTimeout += 30 * time.Second

	gctx, cancel := context.WithTimeout(ctx, totalTimeout)
	results := m.safeRunGates(gctx, RunGatesRequest{
		RunID:     st.RunID,
		NodeID:    eff.NodeID,
		Iteration: iter,
		Attempt:   attempt,
		Cwd:       cwd,
		Gates:     eff.Gates,
	})
	cancel()

	a := m.getOrStartActor(st.RunID)
	if a == nil {
		return
	}
	a.send(ctx, Event{
		ID:          fmt.Sprintf("gate:%s:%s:%d", st.RunID, eff.NodeID, seq),
		Type:        EventGateFinished,
		At:          m.now(),
		NodeID:      eff.NodeID,
		GateResults: results,
	}, 10*time.Second)
}

func (m *Manager) safeRunGates(ctx context.Context, req RunGatesRequest) (results []GateResult) {
	defer func() {
		if r := recover(); r != nil {
			results = make([]GateResult, len(req.Gates))
			for i, g := range req.Gates {
				results[i] = GateResult{
					GateID:   g.ID,
					Command:  g.Command,
					Cwd:      g.Cwd,
					MustPass: g.Required(),
					Passed:   false,
					Error:    fmt.Sprintf("gate runner panic: %v", r),
				}
			}
		}
	}()
	if m.deps.GateRunner == nil {
		results = make([]GateResult, len(req.Gates))
		for i, g := range req.Gates {
			results[i] = GateResult{GateID: g.ID, Command: g.Command, MustPass: g.Required(), Error: "gate runner not configured"}
		}
		return results
	}
	return m.deps.GateRunner.RunGates(ctx, req)
}

func (m *Manager) interruptNode(ctx context.Context, runID string, eff Effect) {
	if m.deps.Driver == nil {
		return
	}
	st, ok, err := m.deps.Store.Load(runID)
	if err != nil || !ok {
		return
	}
	ns := st.Nodes[eff.NodeID]
	target := sdagTargetFromNode(eff.Target, ns)
	turnID := eff.TurnID
	turnKey := eff.TurnKey
	if ns != nil {
		if turnID == "" {
			turnID = ns.ActiveTurnID
		}
		if turnKey == "" {
			turnKey = ns.ActiveTurnKey
		}
	}
	reason := eff.Reason
	if reason == "" {
		reason = "sdag interrupt"
	}
	ictx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := m.deps.Driver.Interrupt(ictx, target, turnID, turnKey, reason); err != nil {
		m.logf("sdag: Interrupt failed runID=%s node=%s err=%v", runID, eff.NodeID, err)
	}
}

func (m *Manager) scheduleEffectTimer(runID string, eff Effect) {
	kind := eff.TimerKind
	if kind == "" {
		kind = "reconcile"
	}
	delay := time.Duration(eff.DelayMs) * time.Millisecond
	if delay < 0 {
		delay = 0
	}
	key := fmt.Sprintf("effect-timer:%s|%s|%s", runID, eff.TimerKey, kind)
	m.scheduleTimer(key, delay, func() {
		st, ok, err := m.deps.Store.Load(runID)
		if err != nil || !ok || st.Status.Terminal() {
			return
		}
		nodeID := eff.NodeID
		if nodeID == "" {
			if _, exists := st.Nodes[eff.TimerKey]; exists {
				nodeID = eff.TimerKey
			}
		}
		a := m.getOrStartActor(runID)
		if a == nil {
			return
		}
		a.send(m.ctx, Event{
			ID:      fmt.Sprintf("timer:%s:%s:%s:%d", runID, eff.TimerKey, kind, m.now().UnixNano()),
			Type:    EventTimer,
			Reason:  kind,
			NodeID:  nodeID,
			TurnKey: eff.TurnKey,
			At:      m.now(),
		}, 5*time.Second)
	})
}

func (m *Manager) provisionNodeSession(ctx context.Context, st *DagRunState, eff Effect) {
	if m.deps.ProvisionSession == nil {
		return
	}
	specVer := eff.SpecVersion
	if specVer <= 0 {
		specVer = st.SpecVersion
	}
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	sess, err := m.deps.ProvisionSession(pctx, ProvisionRequest{
		RunID:       st.RunID,
		NodeID:      eff.NodeID,
		SpecVersion: specVer,
	})
	cancel()
	if err != nil {
		m.logf("sdag: ProvisionSession effect failed runID=%s node=%s err=%v", st.RunID, eff.NodeID, err)
		return
	}
	a := m.getOrStartActor(st.RunID)
	if a == nil {
		return
	}
	sessCopy := sess
	a.send(ctx, Event{
		ID:        fmt.Sprintf("prov:%s:%s:%s", st.RunID, eff.NodeID, sdagRandHex(4)),
		Type:      EventSessionProvisioned,
		At:        m.now(),
		NodeID:    eff.NodeID,
		SessionID: sess.SessionID,
		Session:   &sessCopy,
	}, 10*time.Second)
	m.updateSessionIndexFromRun(st.RunID)
}
