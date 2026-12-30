package goal

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// BunnyWorkers is the narrow sessionworker/Bunny surface consumed by BunnyAdapter.
type BunnyWorkers interface {
	ListWorkers(sessionID string) ([]sessionapi.WorkerInfo, error)
	SubmitWorkerMessage(r *http.Request, sessionID string, msg sessionapi.WorkerIncoming) (*sessionapi.WorkerSubmission, error)
	CancelWorkerTurn(sessionID, workerID, source string) error
	HandoffWorkersToRC(sessionID string) (*sessionapi.WorkerHandoffResult, error)
}

// BunnyAdapter implements RuntimeAdapter on top of the Bunny multi-worker plane.
type BunnyAdapter struct {
	workers    BunnyWorkers
	transcript TranscriptProvider
	sink       StatusSink

	mu      sync.Mutex
	binding map[string]string // sessionID -> binding worker id
}

func NewBunnyAdapter(workers BunnyWorkers, transcript TranscriptProvider, sink StatusSink) *BunnyAdapter {
	return &BunnyAdapter{workers: workers, transcript: transcript, sink: sink, binding: map[string]string{}}
}

var (
	_ RuntimeAdapter      = (*BunnyAdapter)(nil)
	_ SessionTurnCanceler = (*BunnyAdapter)(nil)
	_ UserNotifier        = (*BunnyAdapter)(nil)
)

func (a *BunnyAdapter) Plane() Plane { return PlaneBunny }

func (a *BunnyAdapter) BindWorker(sessionID, workerID string) {
	a.mu.Lock()
	if workerID == "" {
		delete(a.binding, sessionID)
	} else {
		a.binding[sessionID] = workerID
	}
	a.mu.Unlock()
}

func (a *BunnyAdapter) boundWorker(sessionID string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.binding[sessionID]
}

func (a *BunnyAdapter) pickWorker(sessionID, requested string) string {
	if requested != "" {
		return requested
	}
	if b := a.boundWorker(sessionID); b != "" {
		return b
	}
	if a.workers == nil {
		return ""
	}
	ws, err := a.workers.ListWorkers(sessionID)
	if err != nil || len(ws) == 0 {
		return ""
	}
	best := ""
	var bestAt time.Time
	for _, w := range ws {
		if w.State == "stopped" {
			continue
		}
		if best == "" || w.LastActive.After(bestAt) {
			best = w.WorkerID
			bestAt = w.LastActive
		}
	}
	return best
}

func (a *BunnyAdapter) SubmitGoalTurn(ctx context.Context, req SubmitTurnRequest) (string, error) {
	if a.workers == nil {
		return "", &UpstreamFailure{Kind: FailureKind("admission_failed"), Message: "bunny workers not configured"}
	}
	workerID := a.pickWorker(req.SessionID, req.WorkerID)
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, "/internal/goal/workers", nil)
	budget := req.Budget
	if budget == nil {
		budget = &Budget{MaxTurns: 20, WallTimeoutSec: 1800}
	}
	wb := &sessionapi.WorkerTurnBudget{
		MaxTurns: budget.MaxTurns, RunMaxTokens: int(budget.MaxTokens),
		WallTimeoutSec: budget.WallTimeoutSec,
	}
	res, err := a.workers.SubmitWorkerMessage(httpReq, req.SessionID, sessionapi.WorkerIncoming{
		ID: req.TurnKey, TurnKey: req.TurnKey, GoalID: req.GoalID, Text: req.Content,
		WorkerID: workerID, Delivery: "next_turn", Source: "goal",
		ExplicitBudget: wb, From: "goal",
	})
	if err != nil {
		msg := err.Error()
		if strings.Contains(strings.ToLower(msg), "workers") || strings.Contains(strings.ToLower(msg), "busy") {
			return "", ErrWorkersActive
		}
		return "", &UpstreamFailure{Kind: FailureKind("admission_failed"), Message: msg}
	}
	if res == nil {
		return "", nil
	}
	if res.WorkerID != "" {
		a.BindWorker(req.SessionID, res.WorkerID)
	}
	if res.WorkerID == "" {
		// Explicitly ask the actor to retry later; worker creation failed.
		return "", &UpstreamFailure{Kind: FailureKind("admission_failed"), Message: "no worker available"}
	}
	return firstNonEmpty(res.MessageID, req.TurnKey), nil
}

func (a *BunnyAdapter) CancelGoalTurnForSession(ctx context.Context, sessionID, turnID string, reason CancelReason) error {
	if a.workers == nil {
		return nil
	}
	source := "goal"
	switch reason {
	case CancelUserAbort:
		source = "user_abort"
	case CancelHandoff:
		source = "handoff"
	}
	workerID := a.boundWorker(sessionID)
	if ws, err := a.workers.ListWorkers(sessionID); err == nil {
		for _, w := range ws {
			if turnID != "" && w.CurrentMessageID == turnID {
				workerID = w.WorkerID
				break
			}
		}
	}
	if workerID == "" {
		return nil
	}
	return a.workers.CancelWorkerTurn(sessionID, workerID, source)
}

func (a *BunnyAdapter) CancelGoalTurn(ctx context.Context, turnID string, reason CancelReason) error {
	return fmt.Errorf("goal: bunny cancel requires session identifier")
}

func (a *BunnyAdapter) Inspect(ctx context.Context, sessionID string) (SessionSnapshot, error) {
	snap := SessionSnapshot{Plane: PlaneBunny, BindingWorkerID: a.boundWorker(sessionID)}
	if a.workers == nil {
		return snap, nil
	}
	ws, err := a.workers.ListWorkers(sessionID)
	if err != nil {
		return snap, nil
	}
	bound := a.boundWorker(sessionID)
	for _, w := range ws {
		if w.State != "stopped" {
			snap.ActiveWorkers++
		}
		switch w.State {
		case "running", "waiting_user":
			if bound != "" && w.WorkerID == bound {
				snap.TurnRunning = true
				snap.RunningTurnID = w.CurrentMessageID
				snap.RunningTurnKey = w.CurrentMessageID
			} else {
				snap.BackgroundTasks++
			}
		}
	}
	return snap, nil
}

func (a *BunnyAdapter) BoundWorker(sessionID string) string { return a.boundWorker(sessionID) }

func (a *BunnyAdapter) Transcript(ctx context.Context, sessionID string, opts TranscriptOpts) ([]Message, error) {
	if a.transcript == nil {
		return nil, nil
	}
	if wid := a.boundWorker(sessionID); wid != "" {
		if msgs, err := a.transcript(ctx, sessionID+":w:"+wid, opts); err == nil && len(msgs) > 0 {
			return msgs, nil
		}
	}
	return a.transcript(ctx, sessionID, opts)
}

func (a *BunnyAdapter) EmitStatus(ctx context.Context, sessionID string, rec StatusRecord) error {
	if a.sink == nil {
		return nil
	}
	return a.sink(ctx, sessionID, rec)
}

func (a *BunnyAdapter) MigratePlane(ctx context.Context, sessionID string, fromPlane, toPlane Plane, targetWorkerID string) (string, error) {
	if toPlane == PlaneRC {
		if a.workers == nil {
			return "", fmt.Errorf("goal: bunny workers not configured")
		}
		if _, err := a.workers.HandoffWorkersToRC(sessionID); err != nil {
			return "", err
		}
		a.BindWorker(sessionID, "")
		return "", nil
	}
	if toPlane == PlaneBunny {
		alive := func(wid string) bool {
			if wid == "" || a.workers == nil {
				return false
			}
			ws, err := a.workers.ListWorkers(sessionID)
			if err != nil {
				return false
			}
			for _, w := range ws {
				if w.WorkerID == wid && w.State != "stopped" {
					return true
				}
			}
			return false
		}
		if targetWorkerID != "" && alive(targetWorkerID) {
			a.BindWorker(sessionID, targetWorkerID)
			return targetWorkerID, nil
		}
		if bound := a.boundWorker(sessionID); alive(bound) {
			return bound, nil
		}
		// RC→Bunny default path: ensure a live worker exists (create if needed).
		if ens, ok := a.workers.(interface {
			EnsureWorker(string, string) (string, error)
		}); ok {
			wid, err := ens.EnsureWorker(sessionID, "")
			if err != nil {
				return "", err
			}
			if wid == "" {
				return "", fmt.Errorf("goal: bunny ensure worker returned empty id")
			}
			a.BindWorker(sessionID, wid)
			return wid, nil
		}
		if a.workers != nil {
			if ws, err := a.workers.ListWorkers(sessionID); err == nil {
				for _, w := range ws {
					if w.State != "stopped" {
						a.BindWorker(sessionID, w.WorkerID)
						return w.WorkerID, nil
					}
				}
			}
		}
		return "", fmt.Errorf("goal: no bunny worker available")
	}
	return "", fmt.Errorf("goal: unsupported handoff target %s", toPlane)
}

// EmitNotice submits a model-visible notice to the bound Bunny worker (e.g. an
// approved goal proposal). It uses the interactive source so goal turns remain
// isolated to Source="goal".
func (a *BunnyAdapter) EmitNotice(ctx context.Context, sessionID, text string) error {
	if a.workers == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	workerID := a.boundWorker(sessionID)
	httpReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, "/internal/goal/notice", nil)
	_, err := a.workers.SubmitWorkerMessage(httpReq, sessionID, sessionapi.WorkerIncoming{
		ID: fmt.Sprintf("goal-notice-%d", time.Now().UnixNano()), Text: text,
		WorkerID: workerID, Delivery: "queue", Source: "goal_notice", From: "goal",
	})
	return err
}
