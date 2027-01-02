package sdag

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// BunnyDriver implements NodeDriver on the Bunny multi-worker track.
type BunnyDriver struct {
	deps DriverDeps
}

func NewBunnyDriver(deps DriverDeps) *BunnyDriver { return &BunnyDriver{deps: deps} }

func (d *BunnyDriver) SendTurn(ctx context.Context, target SessionTarget, req TurnRequest) (TurnReceipt, error) {
	workerID := firstNonEmpty(strings.TrimSpace(req.WorkerID), strings.TrimSpace(target.WorkerID))
	if d.deps.Workers == nil {
		return TurnReceipt{}, fmt.Errorf("sdag: bunny workers not configured")
	}
	if workerID == "" {
		workerID = d.mostRecentWorker(target.SessionID)
	}

	if strings.EqualFold(strings.TrimSpace(req.Mode), "goal") && d.deps.Goal != nil {
		tg := target
		if tg.WorkerID == "" {
			tg.WorkerID = workerID
		}
		st, err := submitSessionGoal(ctx, d.deps, tg, req.GoalCondition, req.Text, req.Budget)
		if err != nil {
			return TurnReceipt{}, err
		}
		rec := goalReceipt(st, turnKeyFor(req), tg)
		rec.ResolvedCwd = d.workerCwd(target.SessionID, firstNonEmpty(rec.WorkerID, workerID), target.Cwd)
		return rec, nil
	}

	turnKey := turnKeyFor(req)
	delivery := strings.TrimSpace(req.Delivery)
	if delivery == "" {
		delivery = "next_turn"
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "/internal/sdag/workers", nil)
	if err != nil {
		return TurnReceipt{}, fmt.Errorf("sdag: build bunny request: %w", err)
	}
	res, err := d.deps.Workers.SubmitWorkerMessage(httpReq, target.SessionID, sessionapi.WorkerIncoming{
		ID:             turnKey,
		TurnKey:        turnKey,
		Text:           req.Text,
		WorkerID:       workerID,
		Delivery:       delivery,
		Source:         nodeSource,
		From:           nodeSource,
		ExplicitBudget: bunnyWorkerBudget(req.Budget),
	})
	if err != nil {
		return TurnReceipt{}, err
	}
	resWorkerID := workerID
	turnID := ""
	if res != nil {
		if res.WorkerID != "" {
			resWorkerID = res.WorkerID
		}
		turnID = res.MessageID
	}
	return TurnReceipt{
		TurnID:      turnID,
		TurnKey:     turnKey,
		WorkerID:    resWorkerID,
		ResolvedCwd: d.workerCwd(target.SessionID, resWorkerID, target.Cwd),
	}, nil
}

func (d *BunnyDriver) mostRecentWorker(sid string) string {
	ws, err := d.deps.Workers.ListWorkers(sid)
	if err != nil {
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

func (d *BunnyDriver) workerCwd(sid, workerID, fallback string) string {
	if workerID != "" {
		if ws, err := d.deps.Workers.ListWorkers(sid); err == nil {
			for _, w := range ws {
				if w.WorkerID == workerID && w.Worktree != nil && strings.TrimSpace(w.Worktree.Path) != "" {
					return w.Worktree.Path
				}
			}
		}
	}
	return fallback
}

func (d *BunnyDriver) Inspect(ctx context.Context, target SessionTarget) (SessionInspect, error) {
	perm, model, cwd := d.deps.sessionInfo(target.SessionID)
	snap := SessionInspect{
		PermMode: firstNonEmpty(perm, target.PermMode),
		Model:    firstNonEmpty(model, target.Model),
		Cwd:      firstNonEmpty(cwd, target.Cwd),
	}
	if d.deps.Workers == nil {
		return snap, nil
	}
	ws, err := d.deps.Workers.ListWorkers(target.SessionID)
	if err != nil {
		d.deps.logf("sdag: bunny ListWorkers(%s) failed: %v", target.SessionID, err)
		return snap, nil
	}
	bound := target.WorkerID
	for _, w := range ws {
		switch w.State {
		case "running", "waiting_user":
			if bound != "" && w.WorkerID == bound {
				snap.TurnRunning = true
				snap.RunningTurnID = w.CurrentMessageID
				snap.RunningTurnKey = w.CurrentMessageID
				if strings.TrimSpace(w.ModelAlias) != "" {
					snap.Model = w.ModelAlias
				}
				if w.Worktree != nil && strings.TrimSpace(w.Worktree.Path) != "" {
					snap.Cwd = w.Worktree.Path
				}
			} else {
				snap.BackgroundTasks++
			}
		}
	}
	// Still surface target worker's worktree cwd/model when idle.
	if bound != "" && (snap.Cwd == "" || snap.Model == "") {
		for _, w := range ws {
			if w.WorkerID == bound {
				if snap.Model == "" {
					snap.Model = w.ModelAlias
				}
				if snap.Cwd == "" && w.Worktree != nil {
					snap.Cwd = w.Worktree.Path
				}
				break
			}
		}
	}
	return snap, nil
}

func (d *BunnyDriver) RecentTranscript(ctx context.Context, target SessionTarget, limit int) ([]TranscriptMessage, error) {
	return recentTranscript(ctx, d.deps, target, limit)
}

func (d *BunnyDriver) Interrupt(ctx context.Context, target SessionTarget, turnID, turnKey, reason string) error {
	if d.deps.Workers == nil {
		return nil
	}
	workerID := target.WorkerID
	if workerID == "" {
		// Find the specific worker owning turnID/turnKey so we never cancel an
		// arbitrary worker, nor pass "" (which router rejects).
		ws, err := d.deps.Workers.ListWorkers(target.SessionID)
		if err != nil {
			return nil
		}
		for _, w := range ws {
			if turnID != "" && w.CurrentMessageID == turnID {
				workerID = w.WorkerID
				break
			}
		}
		if workerID == "" {
			for _, w := range ws {
				if w.State == "running" || w.State == "waiting_user" {
					if workerID == "" {
						workerID = w.WorkerID
					}
				}
			}
		}
	}
	if workerID == "" {
		return nil
	}
	return d.deps.Workers.CancelWorkerTurn(target.SessionID, workerID, nodeSource)
}

func (d *BunnyDriver) SetGoal(ctx context.Context, target SessionTarget, condition string, budget *TurnBudget) (string, error) {
	return setSessionGoal(ctx, d.deps, target, condition, budget)
}

func (d *BunnyDriver) GetGoal(ctx context.Context, target SessionTarget) (GoalSnapshot, error) {
	return getSessionGoal(ctx, d.deps, target)
}
