package sdag

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// OnTurnSettled is called by main.go's global RC/Bunny fan-out hook for EVERY
// session turn in the process. It must stay O(1) and non-blocking when the
// session belongs to no active SDAG run (the overwhelmingly common case).
func (m *Manager) OnTurnSettled(ctx context.Context, ev TurnSettledEvent) {
	if ev.SessionID == "" {
		return
	}
	runIDs := m.runIDsForSession(ev.SessionID)
	if len(runIDs) == 0 {
		// Lazy rebuild covers sessions not indexed yet right after restart.
		m.rebuildSessionIndex()
		runIDs = m.runIDsForSession(ev.SessionID)
	}
	if len(runIDs) == 0 {
		return
	}

	now := m.now()
	for _, runID := range runIDs {
		st, ok, err := m.deps.Store.Load(runID)
		if err != nil || !ok || st.Status.Terminal() {
			continue
		}

		matchedNodeID := ""
		var target SessionTarget
		matched := false

		if st.Coordinator.SessionID != "" && st.Coordinator.SessionID == ev.SessionID {
			// Ignore unrelated interactive turns on the coordinator session when
			// neither an active wake nor an sdag-wake TurnKey is involved.
			if st.Coordinator.ActiveTurnKey != "" ||
				(ev.TurnKey != "" && ev.TurnKey == st.Coordinator.ActiveTurnKey) ||
				strings.HasPrefix(ev.TurnKey, "sdag-wake-") {
				matched = true
				matchedNodeID = ""
				coord := st.Coordinator
				target = SessionTarget{
					SessionID:      coord.SessionID,
					ExecutionTrack: coord.ExecutionTrack,
					WorkerID:       coord.WorkerID,
					Cwd:            coord.Cwd,
					Model:          coord.Model,
					PermMode:       coord.PermMode,
				}
			}
		} else {
			bestScore := 0
			for id, ns := range st.Nodes {
				if ns == nil || ns.SessionID != ev.SessionID {
					continue
				}
				score := 0
				switch {
				case ev.TurnKey != "" && ns.ActiveTurnKey != "" && ev.TurnKey == ns.ActiveTurnKey:
					score = 100
				case ev.TurnID != "" && ns.ActiveTurnID != "" && ev.TurnID == ns.ActiveTurnID:
					score = 95
				case ns.Status == NodeRunning || ns.Status == NodeDispatching:
					score = 60
				case strings.HasPrefix(ev.TurnKey, "sdag-node-") && strings.Contains(ev.TurnKey, "-"+id+"-"):
					score = 30
				}
				if score > bestScore {
					bestScore = score
					matched = true
					matchedNodeID = id
					target = SessionTarget{
						SessionID:      ns.SessionID,
						ExecutionTrack: ns.ExecutionTrack,
						WorkerID:       sdagFirstNonEmpty(ev.WorkerID, ns.WorkerID),
						Cwd:            ns.Cwd,
						Model:          ns.Model,
						PermMode:       ns.PermMode,
					}
				}
			}
		}

		if !matched {
			continue
		}
		if ev.WorkerID != "" {
			target.WorkerID = ev.WorkerID
		}

		turnID, turnKey := ev.TurnID, ev.TurnKey
		outcome, status, errStr := ev.Outcome, ev.Status, ev.Error
		tokens, modelCalls, workerID := ev.Tokens, ev.ModelCalls, ev.WorkerID
		sid := ev.SessionID

		// Fetch transcript asynchronously so hook fan-in never blocks on IO.
		m.goBackground(func(bctx context.Context) {
			text := ""
			if m.deps.Driver != nil {
				tctx, cancel := context.WithTimeout(bctx, 5*time.Second)
				msgs, terr := m.deps.Driver.RecentTranscript(tctx, target, 5)
				cancel()
				if terr == nil {
					text = extractTailText(msgs, 64*1024)
				} else {
					m.logf("sdag: RecentTranscript failed on settle sid=%s err=%v", sid, terr)
				}
			}

			keyPart := turnID
			if keyPart == "" {
				keyPart = turnKey
			}
			if keyPart == "" {
				keyPart = sdagRandHex(6)
			}
			settleEv := Event{
				ID:         fmt.Sprintf("turn:%s:%s:%s", runID, keyPart, outcome),
				Type:       EventTurnSettled,
				At:         now,
				SessionID:  sid,
				WorkerID:   workerID,
				TurnID:     turnID,
				TurnKey:    turnKey,
				Outcome:    outcome,
				Status:     status,
				Error:      errStr,
				Tokens:     tokens,
				ModelCalls: modelCalls,
				NodeID:     matchedNodeID,
				OutputText: text,
			}
			a := m.getOrStartActor(runID)
			if a == nil {
				return
			}
			a.send(bctx, settleEv, 2*time.Second)
		})
	}
}

// OnUserMessage forwards a plain user message on a run-associated session to the run actor.
func (m *Manager) OnUserMessage(ctx context.Context, sessionID string) {
	if sessionID == "" {
		return
	}
	runIDs := m.runIDsForSession(sessionID)
	if len(runIDs) == 0 {
		m.rebuildSessionIndex()
		runIDs = m.runIDsForSession(sessionID)
	}
	for _, runID := range runIDs {
		st, ok, err := m.deps.Store.Load(runID)
		if err != nil || !ok || st.Status.Terminal() {
			continue
		}
		a := m.getOrStartActor(runID)
		if a == nil {
			continue
		}
		a.send(ctx, Event{
			ID:        fmt.Sprintf("umsg:%s:%s:%d", runID, sessionID, m.now().UnixNano()),
			Type:      EventUserMessage,
			At:        m.now(),
			SessionID: sessionID,
		}, 2*time.Second)
	}
}

// extractTailText extracts the last assistant message text (fallback: last
// non-empty message content) and truncates to maxBytes keeping the tail so
// trailing verdict/output JSON survives truncation.
func extractTailText(msgs []TranscriptMessage, maxBytes int) string {
	chosen := ""
	for i := len(msgs) - 1; i >= 0; i-- {
		if strings.EqualFold(msgs[i].Role, "assistant") && strings.TrimSpace(msgs[i].Content) != "" {
			chosen = msgs[i].Content
			break
		}
	}
	if chosen == "" {
		for i := len(msgs) - 1; i >= 0; i-- {
			if strings.TrimSpace(msgs[i].Content) != "" {
				chosen = msgs[i].Content
				break
			}
		}
	}
	if maxBytes > 0 && len(chosen) > maxBytes {
		chosen = chosen[len(chosen)-maxBytes:]
	}
	return chosen
}
