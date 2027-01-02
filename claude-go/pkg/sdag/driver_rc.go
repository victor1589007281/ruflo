package sdag

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/anthropic/claude-go/pkg/goal"
	"github.com/anthropic/claude-go/pkg/remotecontrol"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// RCDriver implements NodeDriver on the Remote Control track.
type RCDriver struct {
	deps DriverDeps
}

func NewRCDriver(deps DriverDeps) *RCDriver { return &RCDriver{deps: deps} }

func (d *RCDriver) SendTurn(ctx context.Context, target SessionTarget, req TurnRequest) (TurnReceipt, error) {
	if strings.EqualFold(strings.TrimSpace(req.Mode), "goal") && d.deps.Goal != nil {
		return d.goalSendTurn(ctx, target, req)
	}
	if d.deps.RC == nil {
		return TurnReceipt{}, fmt.Errorf("sdag: rc manager not configured")
	}
	if strings.TrimSpace(target.SessionID) == "" {
		return TurnReceipt{}, fmt.Errorf("sdag: empty session id for rc turn")
	}
	turnKey := turnKeyFor(req)
	te, err := d.deps.RC.EnsureLocalTurnEngine(target.SessionID)
	if err != nil || te == nil {
		if err == nil {
			err = fmt.Errorf("session not found in RC controller")
		}
		return TurnReceipt{}, fmt.Errorf("sdag: rc ensure turn engine %s: %w", target.SessionID, err)
	}
	res, err := postRCTurn(ctx, te, req.Text, turnKey, req.Budget)
	if err != nil {
		return TurnReceipt{}, err
	}
	turnID := ""
	if res != nil {
		turnID = res.TurnID
		if turnID == "" {
			turnID = res.ItemID
		}
	}
	return TurnReceipt{
		TurnID:      turnID,
		TurnKey:     turnKey,
		ResolvedCwd: target.Cwd,
	}, nil
}

func postRCTurn(ctx context.Context, te remotecontrol.TurnEngine, text, turnKey string, budget *TurnBudget) (*remotecontrol.PostMessageResult, error) {
	opts := remotecontrol.PostMessageOptions{
		Source:                nodeSource,
		ExplicitBudget:        rcExplicitBudget(budget),
		PreserveUserInterrupt: true,
	}
	if ope, ok := te.(remotecontrol.OptionsPostMessageEngine); ok {
		return ope.PostMessageWithOptions(ctx, text, turnKey, nil, nil, nil, opts)
	}
	return te.PostMessage(ctx, text, turnKey, nil, nil)
}

func (d *RCDriver) goalSendTurn(ctx context.Context, target SessionTarget, req TurnRequest) (TurnReceipt, error) {
	st, err := submitSessionGoal(ctx, d.deps, target, req.GoalCondition, req.Text, req.Budget)
	if err != nil {
		return TurnReceipt{}, err
	}
	return goalReceipt(st, turnKeyFor(req), target), nil
}

func (d *RCDriver) Inspect(ctx context.Context, target SessionTarget) (SessionInspect, error) {
	var snap SessionInspect
	perm, model, cwd := d.deps.sessionInfo(target.SessionID)
	snap.PermMode = firstNonEmpty(perm, target.PermMode)
	snap.Model = firstNonEmpty(model, target.Model)
	snap.Cwd = firstNonEmpty(cwd, target.Cwd)
	if d.deps.RC == nil {
		return snap, nil
	}
	te, ok := d.deps.RC.LocalTurnEngine(target.SessionID)
	if !ok || te == nil {
		return snap, nil
	}
	st := te.Snapshot()
	if st == nil {
		return snap, nil
	}
	snap.TurnRunning = st.Busy || st.Turn != nil || st.Phase == remotecontrol.PhaseRunning
	if st.Turn != nil {
		snap.RunningTurnID = st.Turn.ID
	}
	for _, it := range st.Outbox {
		if it.Status == "running" {
			if it.TurnID != "" {
				snap.RunningTurnID = it.TurnID
			}
			snap.RunningTurnKey = it.TurnKey
			break
		}
	}
	if st.Interrupted != nil && st.Interrupted.Reason == "user_interrupt" {
		snap.UserInterrupted = true
	}
	for _, t := range st.Activity.Tasks {
		switch strings.ToLower(t.Status) {
		case "completed", "failed", "cancelled", "stopped", "done":
		default:
			snap.BackgroundTasks++
		}
	}
	snap.Model = firstNonEmpty(st.Config.Model, snap.Model)
	snap.Cwd = firstNonEmpty(st.Config.Cwd, snap.Cwd)
	snap.PermMode = firstNonEmpty(st.Config.PermMode, snap.PermMode)
	return snap, nil
}

func (d *RCDriver) RecentTranscript(ctx context.Context, target SessionTarget, limit int) ([]TranscriptMessage, error) {
	return recentTranscript(ctx, d.deps, target, limit)
}

func (d *RCDriver) Interrupt(ctx context.Context, target SessionTarget, turnID, turnKey, reason string) error {
	if d.deps.RC == nil {
		return nil
	}
	te, err := d.deps.RC.EnsureLocalTurnEngine(target.SessionID)
	if err != nil || te == nil {
		// No live engine -> nothing running to interrupt.
		return nil
	}
	return interruptRCEngine(ctx, te, turnID, turnKey, reason)
}

func interruptRCEngine(ctx context.Context, te remotecontrol.TurnEngine, turnID, turnKey, reason string) error {
	code := strings.TrimSpace(reason)
	if code == "" {
		code = string(termreason.ParentCancel)
	}
	ireq := remotecontrol.InterruptRequest{
		Mode:           "stop",
		TurnKey:        turnKey,
		ExpectedTurnID: turnID,
		Reason:         code,
		Source:         nodeSource,
	}
	if ire, ok := te.(remotecontrol.InterruptReasonEngine); ok {
		_, err := ire.InterruptWithReason(ctx, ireq)
		if err != nil && errors.Is(err, remotecontrol.ErrTurnMismatch) {
			return nil
		}
		return err
	}
	err := te.Interrupt(ctx, "stop", "", turnKey)
	if errors.Is(err, remotecontrol.ErrTurnMismatch) {
		return nil
	}
	return err
}

func (d *RCDriver) SetGoal(ctx context.Context, target SessionTarget, condition string, budget *TurnBudget) (string, error) {
	return setSessionGoal(ctx, d.deps, target, condition, budget)
}

func (d *RCDriver) GetGoal(ctx context.Context, target SessionTarget) (GoalSnapshot, error) {
	return getSessionGoal(ctx, d.deps, target)
}

func goalReceipt(st goal.GoalState, turnKey string, target SessionTarget) TurnReceipt {
	wid := st.BindingWorkerID
	if wid == "" && strings.EqualFold(target.ExecutionTrack, "bunny") {
		wid = target.WorkerID
	}
	tk := st.ActiveTurnKey
	if tk != "" {
		turnKey = tk
	}
	return TurnReceipt{
		TurnID:      st.ActiveTurnID,
		TurnKey:     turnKey,
		WorkerID:    wid,
		ResolvedCwd: target.Cwd,
		GoalID:      st.GoalID,
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
