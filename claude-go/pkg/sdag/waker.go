package sdag

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// deliverWake performs pre-checked, idempotent coordinator wake delivery for a
// persisted PendingOutbox item. Plaintext runToken is substituted only into the
// outgoing delivery string, never written back to Store.
func (m *Manager) deliverWake(ctx context.Context, runID, turnKey string, attempt, deferrals int) {
	if m.ctx.Err() != nil {
		return
	}
	flightKey := runID + "|" + turnKey
	if _, loaded := m.inflightWakes.LoadOrStore(flightKey, true); loaded {
		return
	}
	defer m.inflightWakes.Delete(flightKey)

	st, ok, err := m.deps.Store.Load(runID)
	if err != nil || !ok || st.Status != RunRunning {
		return
	}
	if st.Coordinator.PendingOutbox == nil || st.Coordinator.PendingOutbox.TurnKey != turnKey {
		return // already delivered or superseded by a newer outbox
	}
	out := *st.Coordinator.PendingOutbox
	coord := st.Coordinator
	target := SessionTarget{
		SessionID:      coord.SessionID,
		ExecutionTrack: coord.ExecutionTrack,
		WorkerID:       coord.WorkerID,
		Cwd:            coord.Cwd,
		Model:          coord.Model,
		PermMode:       coord.PermMode,
	}

	if ctx == nil {
		ctx = m.ctx
	}

	// T5 precheck: never inject a wake into an actively running turn or plan mode.
	if m.deps.Driver != nil {
		ictx, cancel := context.WithTimeout(ctx, 5*time.Second)
		insp, ierr := m.deps.Driver.Inspect(ictx, target)
		cancel()
		if ierr == nil {
			if insp.TurnRunning {
				if insp.RunningTurnKey == turnKey {
					// Wake turn is already running on the session (e.g. after restart);
					// reconcile our state via submission ack instead of resending.
					m.postWakeSubmitted(runID, out, coord, TurnReceipt{TurnID: insp.RunningTurnID, TurnKey: turnKey})
					return
				}
				if deferrals < 240 {
					m.scheduleWakeRetry(runID, turnKey, 5*time.Second, attempt, deferrals+1)
				}
				return
			}
			if strings.EqualFold(strings.TrimSpace(insp.PermMode), "plan") {
				if m.deps.Audit != nil {
					_ = m.deps.Audit.LogEvent(EventLogRecord{
						EventID:     fmt.Sprintf("wake-plan-%s-%d", turnKey, m.now().UnixNano()),
						RunID:       runID,
						Type:        "wake_deferred_plan_mode",
						FromStatus:  string(st.Status),
						ToStatus:    string(st.Status),
						Summary:     "coordinator session in plan mode; wake deferred 20s",
						PayloadJSON: sdagJSONString(map[string]any{"turnKey": turnKey, "permMode": insp.PermMode}),
						CreatedAt:   m.now().UTC().Format(time.RFC3339Nano),
					})
				}
				if deferrals < 90 {
					m.scheduleWakeRetry(runID, turnKey, 20*time.Second, attempt, deferrals+1)
				}
				return
			}
			if insp.UserInterrupted {
				if deferrals < 120 {
					m.scheduleWakeRetry(runID, turnKey, 15*time.Second, attempt, deferrals+1)
				}
				return
			}
		}
	}

	msgTemplate := out.MessageText
	if msgTemplate == "" {
		msgTemplate = m.renderWakeText(&st, &out)
	}
	plainToken := m.runToken(runID)
	hadPlaceholder := strings.Contains(msgTemplate, WakeTokenPlaceholder)
	text := strings.ReplaceAll(msgTemplate, WakeTokenPlaceholder, plainToken)
	if !hadPlaceholder && !strings.Contains(text, plainToken) {
		text += fmt.Sprintf("\n\n[SDAG coordinator auth]\nrunId: %s\nrunToken: %s\n", runID, plainToken)
	}

	sctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	receipt, err := m.deps.Driver.SendTurn(sctx, target, TurnRequest{
		IdemKey:  out.TurnKey,
		Text:     text,
		WorkerID: target.WorkerID,
		Delivery: "next_turn",
		Mode:     "turns",
		Source:   "sdag",
	})
	cancel()

	if err != nil {
		m.wakeFailMu.Lock()
		m.wakeFailCounts[flightKey]++
		fails := m.wakeFailCounts[flightKey]
		m.wakeFailMu.Unlock()

		m.logf("sdag: wake SendTurn failed runID=%s turnKey=%s attempt=%d err=%v", runID, turnKey, attempt+1, err)
		if fails >= 8 {
			m.wakeFailMu.Lock()
			m.wakeFailCounts[flightKey] = 0
			m.wakeFailMu.Unlock()
			if m.deps.Audit != nil {
				_ = m.deps.Audit.LogEvent(EventLogRecord{
					EventID:     fmt.Sprintf("wake-failed-%s-%d", turnKey, m.now().UnixNano()),
					RunID:       runID,
					Type:        "wake_delivery_failed",
					FromStatus:  string(st.Status),
					ToStatus:    string(st.Status),
					Summary:     "coordinator wake delivery failed repeatedly: " + err.Error(),
					PayloadJSON: sdagJSONString(map[string]any{"turnKey": turnKey, "error": err.Error()}),
					CreatedAt:   m.now().UTC().Format(time.RFC3339Nano),
				})
			}
			// Surface on the run via a reconcile event so Step can append inbox/decision.
			if a := m.getOrStartActor(runID); a != nil {
				a.send(ctx, Event{
					ID:        fmt.Sprintf("wake-fail-%s-%d", turnKey, m.now().UnixNano()),
					Type:      EventReconcile,
					Reason:    "wake_delivery_failed",
					TurnKey:   out.TurnKey,
					SessionID: coord.SessionID,
					Error:     err.Error(),
					At:        m.now(),
				}, 3*time.Second)
			}
		}

		// Exponential backoff: 5s, 10s, 20s, 40s, capped at 60s.
		backoff := 5 * time.Second
		for i := 0; i < attempt && i < 4; i++ {
			backoff *= 2
		}
		if backoff > 60*time.Second {
			backoff = 60 * time.Second
		}
		m.scheduleWakeRetry(runID, turnKey, backoff, attempt+1, deferrals)
		return
	}

	m.wakeFailMu.Lock()
	delete(m.wakeFailCounts, flightKey)
	m.wakeFailMu.Unlock()

	m.postWakeSubmitted(runID, out, coord, receipt)
}

func (m *Manager) postWakeSubmitted(runID string, out WakeOutboxItem, coord CoordinatorState, receipt TurnReceipt) {
	a := m.getOrStartActor(runID)
	if a == nil {
		return
	}
	ctx, cancel := context.WithTimeout(m.ctx, 10*time.Second)
	defer cancel()
	wid := receipt.WorkerID
	if wid == "" {
		wid = coord.WorkerID
	}
	_, _, err := a.call(ctx, Event{
		ID:        "submit:" + out.TurnKey,
		Type:      EventTurnSubmitted,
		At:        m.now(),
		SessionID: coord.SessionID,
		WorkerID:  wid,
		TurnID:    receipt.TurnID,
		TurnKey:   out.TurnKey,
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		m.logf("sdag: posting coordinator EventTurnSubmitted failed runID=%s turnKey=%s err=%v", runID, out.TurnKey, err)
	}
}

func (m *Manager) scheduleWakeRetry(runID, turnKey string, delay time.Duration, attempt, deferrals int) {
	key := "wake-retry:" + runID + "|" + turnKey
	m.scheduleTimer(key, delay, func() {
		m.deliverWake(m.ctx, runID, turnKey, attempt, deferrals)
	})
}
