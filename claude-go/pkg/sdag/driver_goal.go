package sdag

import (
	"context"
	"fmt"
	"strings"

	"github.com/anthropic/claude-go/pkg/goal"
)

// GoalDriver delegates goal lifecycle to goal.Manager and uses the underlying
// RC/Bunny drivers for inspection, transcript, and interrupts.
type GoalDriver struct {
	deps  DriverDeps
	rc    *RCDriver
	bunny *BunnyDriver
}

func NewGoalDriver(deps DriverDeps) *GoalDriver {
	return &GoalDriver{
		deps:  deps,
		rc:    NewRCDriver(deps),
		bunny: NewBunnyDriver(deps),
	}
}

func (d *GoalDriver) forTrack(target SessionTarget) NodeDriver {
	if strings.EqualFold(strings.TrimSpace(target.ExecutionTrack), "bunny") {
		return d.bunny
	}
	return d.rc
}

func (d *GoalDriver) SendTurn(ctx context.Context, target SessionTarget, req TurnRequest) (TurnReceipt, error) {
	if d.deps.Goal == nil {
		return TurnReceipt{}, fmt.Errorf("sdag: goal manager not configured")
	}
	st, err := submitSessionGoal(ctx, d.deps, target, req.GoalCondition, req.Text, req.Budget)
	if err != nil {
		return TurnReceipt{}, err
	}
	return goalReceipt(st, turnKeyFor(req), target), nil
}

func submitSessionGoal(ctx context.Context, deps DriverDeps, target SessionTarget, condition, fallbackText string, budget *TurnBudget) (goal.GoalState, error) {
	if deps.Goal == nil {
		return goal.GoalState{}, fmt.Errorf("sdag: goal manager not configured")
	}
	cond := strings.TrimSpace(condition)
	if cond == "" {
		cond = strings.TrimSpace(fallbackText)
	}
	plane := goalPlaneFor(deps, target)
	in := goal.SetGoalInput{
		Condition:   cond,
		Plane:       plane,
		SliceBudget: goalSliceBudget(budget),
	}
	if strings.EqualFold(target.ExecutionTrack, "bunny") {
		in.BindingWorkerID = target.WorkerID
	}
	return deps.Goal.SetGoal(ctx, target.SessionID, in)
}

func goalPlaneFor(deps DriverDeps, target SessionTarget) goal.Plane {
	if deps.PlaneForSession != nil {
		if p := strings.TrimSpace(deps.PlaneForSession(target.SessionID)); p != "" {
			return goal.Plane(p)
		}
	}
	switch strings.ToLower(strings.TrimSpace(target.ExecutionTrack)) {
	case "bunny":
		return goal.PlaneBunny
	case "rc":
		return goal.PlaneRC
	default:
		return "" // let goal.Manager's PlaneResolver decide
	}
}

func setSessionGoal(ctx context.Context, deps DriverDeps, target SessionTarget, condition string, budget *TurnBudget) (string, error) {
	st, err := submitSessionGoal(ctx, deps, target, condition, condition, budget)
	if err != nil {
		return "", err
	}
	return st.GoalID, nil
}

func getSessionGoal(ctx context.Context, deps DriverDeps, target SessionTarget) (GoalSnapshot, error) {
	if deps.Goal == nil {
		return GoalSnapshot{}, fmt.Errorf("sdag: goal manager not configured")
	}
	st, found, err := deps.Goal.GetGoal(ctx, target.SessionID)
	if err != nil {
		return GoalSnapshot{}, err
	}
	return GoalSnapshot{
		Found:      found,
		GoalID:     st.GoalID,
		Status:     string(st.Status), // verbatim: cleared must NEVER map to met
		PauseKind:  string(st.PauseKind),
		Unfinished: st.LastUnfinished,
		Failing:    st.LastFailing,
	}, nil
}

func (d *GoalDriver) Inspect(ctx context.Context, target SessionTarget) (SessionInspect, error) {
	return d.forTrack(target).Inspect(ctx, target)
}

func (d *GoalDriver) RecentTranscript(ctx context.Context, target SessionTarget, limit int) ([]TranscriptMessage, error) {
	return d.forTrack(target).RecentTranscript(ctx, target, limit)
}

func (d *GoalDriver) Interrupt(ctx context.Context, target SessionTarget, turnID, turnKey, reason string) error {
	return d.forTrack(target).Interrupt(ctx, target, turnID, turnKey, reason)
}

func (d *GoalDriver) SetGoal(ctx context.Context, target SessionTarget, condition string, budget *TurnBudget) (string, error) {
	return setSessionGoal(ctx, d.deps, target, condition, budget)
}

func (d *GoalDriver) GetGoal(ctx context.Context, target SessionTarget) (GoalSnapshot, error) {
	return getSessionGoal(ctx, d.deps, target)
}
