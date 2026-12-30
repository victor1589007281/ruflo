package goal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/remotecontrol"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// TranscriptProvider loads session transcript messages for the evaluator.
type TranscriptProvider func(ctx context.Context, sessionID string, opts TranscriptOpts) ([]Message, error)

// StatusSink optionally receives goal_status records (e.g. transcript writer).
type StatusSink func(ctx context.Context, sessionID string, rec StatusRecord) error

var (
	_ RuntimeAdapter      = (*RCAdapter)(nil)
	_ SessionTurnCanceler = (*RCAdapter)(nil)
	_ UserNotifier        = (*RCAdapter)(nil)
	_ PlaneMigrator       = (*RCAdapter)(nil)
)

// RCAdapter implements RuntimeAdapter on top of the claude-go RC TurnController.
type RCAdapter struct {
	rc            *remotecontrol.Manager
	transcript    TranscriptProvider
	sink          StatusSink
	activeWorkers func(sessionID string) int
	trusted       func(cwd string) bool
	hooksRestrict func(cwd string) bool
}

// RCAdapterDeps configures an RCAdapter.
type RCAdapterDeps struct {
	RC            *remotecontrol.Manager
	Transcript    TranscriptProvider
	StatusSink    StatusSink
	ActiveWorkers func(sessionID string) int
	Trusted       func(cwd string) bool
	HooksRestrict func(cwd string) bool
}

func NewRCAdapter(deps RCAdapterDeps) *RCAdapter {
	return &RCAdapter{
		rc:            deps.RC,
		transcript:    deps.Transcript,
		sink:          deps.StatusSink,
		activeWorkers: deps.ActiveWorkers,
		trusted:       deps.Trusted,
		hooksRestrict: deps.HooksRestrict,
	}
}

func (a *RCAdapter) Plane() Plane { return PlaneRC }

func (a *RCAdapter) engine(ctx context.Context, sid string) (remotecontrol.TurnEngine, error) {
	if a.rc == nil {
		return nil, fmt.Errorf("goal: rc manager not configured")
	}
	te, err := a.rc.EnsureLocalTurnEngine(sid)
	if err != nil || te == nil {
		return nil, &UpstreamFailure{Kind: FailureKind("admission_failed"), Message: "session not found in RC controller"}
	}
	return te, nil
}

func budgetToExplicit(b *Budget) *remotecontrol.ExplicitTurnBudget {
	if b == nil {
		// Default slice budget: bounded per-turn execution so a runaway goal
		// turn always returns to the evaluator.
		return &remotecontrol.ExplicitTurnBudget{MaxTurns: 20, WallTimeoutSec: 1800}
	}
	eb := &remotecontrol.ExplicitTurnBudget{
		MaxTurns:       b.MaxTurns,
		WallTimeoutSec: b.WallTimeoutSec,
	}
	if b.MaxTokens > 0 {
		eb.RunMaxTokens = int(b.MaxTokens)
	}
	return eb
}

func (a *RCAdapter) SubmitGoalTurn(ctx context.Context, req SubmitTurnRequest) (string, error) {
	te, err := a.engine(ctx, req.SessionID)
	if err != nil {
		return "", err
	}
	opts := remotecontrol.PostMessageOptions{
		Source:                "goal",
		ExplicitBudget:        budgetToExplicit(req.Budget),
		PreserveUserInterrupt: true,
	}
	if ope, ok := te.(remotecontrol.OptionsPostMessageEngine); ok {
		res, err := ope.PostMessageWithOptions(ctx, req.Content, req.TurnKey, nil, nil, nil, opts)
		if err != nil {
			switch {
			case errors.Is(err, remotecontrol.ErrUserInterrupted):
				return "", ErrUserInterrupted
			case errors.Is(err, remotecontrol.ErrWorkersActive):
				return "", ErrWorkersActive
			case errors.Is(err, remotecontrol.ErrHandoffInProgress):
				return "", ErrGoalPlaneConflict
			default:
				return "", translateRCFailure(err)
			}
		}
		if res == nil {
			return "", nil
		}
		if res.TurnID != "" {
			return res.TurnID, nil
		}
		return res.ItemID, nil
	}
	// Fallback to the plain PostMessage interface (no goal metadata).
	res, err := te.PostMessage(ctx, req.Content, req.TurnKey, nil, nil)
	if err != nil {
		return "", translateRCFailure(err)
	}
	if res == nil {
		return "", nil
	}
	if res.TurnID != "" {
		return res.TurnID, nil
	}
	return res.ItemID, nil
}

func translateRCFailure(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "workers_active") || strings.Contains(lower, "429") || strings.Contains(lower, "rate limit") {
		return &UpstreamFailure{Kind: FailureRateLimited, HTTPStatus: 429, Message: msg}
	}
	if strings.Contains(lower, "401") || strings.Contains(lower, "403") || strings.Contains(lower, "auth") {
		return &UpstreamFailure{Kind: FailureAuth, HTTPStatus: 401, Message: msg}
	}
	return &UpstreamFailure{Kind: FailureUnknown, IsTransient: true, Message: msg}
}

func (a *RCAdapter) CancelGoalTurn(ctx context.Context, turnID string, reason CancelReason) error {
	if a.rc == nil {
		return nil
	}
	// turnID may be a turn key (goal:...) or a turn id.
	var turnKey, expectedID string
	if strings.HasPrefix(turnID, "goal:") {
		turnKey = turnID
	} else {
		expectedID = turnID
	}
	code := termreason.ParentCancel
	src := "goal"
	switch reason {
	case CancelUserAbort:
		code = termreason.UserCancel
		src = "user"
	case CancelHandoff:
		code = termreason.ParentCancel
		src = "handoff"
	case CancelManualPause, CancelClear, CancelReplace:
		code = termreason.ParentCancel
		src = "goal"
	}
	// Find the session engine by scanning is not possible here; the actor
	// passes CancelTurn with TurnKey only. We need the session id, so Cancel
	// lookups are performed by Manager via adapter state. Keep a registry of
	// active session IDs? Instead, the actor calls CancelGoalTurn with turnID;
	// wrap it: see manager.CancelTurnForSession. This method handles direct
	// engine calls when caller passes "sid|turnID".
	if sid, id, ok := strings.Cut(turnID, "|"); ok {
		turnID = id
		if strings.HasPrefix(id, "goal:") {
			turnKey = id
			expectedID = ""
		} else {
			expectedID = id
			turnKey = ""
		}
		te, err := a.engine(ctx, sid)
		if err != nil {
			return err
		}
		return interruptEngine(ctx, te, remotecontrol.InterruptRequest{
			Mode: "stop", TurnKey: turnKey, ExpectedTurnID: expectedID,
			Reason: string(code), Source: src,
		})
	}
	_ = turnKey
	_ = expectedID
	return fmt.Errorf("goal: rc cancel requires session|turn identifier")
}

func interruptEngine(ctx context.Context, te remotecontrol.TurnEngine, req remotecontrol.InterruptRequest) error {
	if ire, ok := te.(remotecontrol.InterruptReasonEngine); ok {
		_, err := ire.InterruptWithReason(ctx, req)
		if err != nil && errors.Is(err, remotecontrol.ErrTurnMismatch) {
			return nil // already settled
		}
		return err
	}
	mode := req.Mode
	if mode == "" {
		mode = "stop"
	}
	return te.Interrupt(ctx, mode, req.Text, req.TurnKey)
}

func (a *RCAdapter) Inspect(ctx context.Context, sessionID string) (SessionSnapshot, error) {
	var snap SessionSnapshot
	snap.Plane = PlaneRC
	if a.rc == nil {
		return snap, nil
	}
	te, ok := a.rc.LocalTurnEngine(sessionID)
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
			snap.RunningTurnID = it.TurnID
			snap.RunningTurnKey = it.TurnKey
			snap.RunningSource = it.Source
			if snap.RunningSource == "" {
				snap.RunningSource = "interactive"
			}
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
	snap.Model = st.Config.Model
	snap.Cwd = st.Config.Cwd
	snap.PermMode = st.Config.PermMode
	if strings.TrimSpace(snap.Cwd) != "" {
		if a.trusted != nil {
			snap.Untrusted = !a.trusted(snap.Cwd)
		}
		if a.hooksRestrict != nil {
			snap.HooksRestricted = a.hooksRestrict(snap.Cwd)
		}
	}
	if a.activeWorkers != nil {
		snap.ActiveWorkers = a.activeWorkers(sessionID)
	}
	return snap, nil
}

func (a *RCAdapter) Transcript(ctx context.Context, sessionID string, opts TranscriptOpts) ([]Message, error) {
	if a.transcript == nil {
		return nil, nil
	}
	return a.transcript(ctx, sessionID, opts)
}

func (a *RCAdapter) EmitStatus(ctx context.Context, sessionID string, rec StatusRecord) error {
	if a.sink == nil {
		return nil
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	return a.sink(cctx, sessionID, rec)
}

// CancelGoalTurnForSession implements SessionTurnCanceler: cancels the
// session's in-flight turn using its session id.
func (a *RCAdapter) CancelGoalTurnForSession(ctx context.Context, sessionID, turnID string, reason CancelReason) error {
	te, err := a.engine(ctx, sessionID)
	if err != nil {
		return err
	}
	code := termreason.ParentCancel
	src := "goal"
	switch reason {
	case CancelUserAbort:
		code = termreason.UserCancel
		src = "user"
	case CancelHandoff:
		code = termreason.ParentCancel
		src = "handoff"
	}
	req := remotecontrol.InterruptRequest{Mode: "stop", Reason: string(code), Source: src}
	if strings.HasPrefix(turnID, "goal:") {
		req.TurnKey = turnID
	} else if strings.HasPrefix(turnID, "turn") {
		req.ExpectedTurnID = turnID
	}
	return interruptEngine(ctx, te, req)
}

// CancelTurnForSession is kept as an alias for existing callers.
func (a *RCAdapter) CancelTurnForSession(ctx context.Context, sessionID, turnID string, reason CancelReason) error {
	return a.CancelGoalTurnForSession(ctx, sessionID, turnID, reason)
}

// EmitNotice delivers a model-visible notice (e.g. "Goal set: ...") through the
// RC outbox so the model sees proposal approvals.
func (a *RCAdapter) EmitNotice(ctx context.Context, sessionID, text string) error {
	te, err := a.engine(ctx, sessionID)
	if err != nil {
		return err
	}
	if ope, ok := te.(remotecontrol.OptionsPostMessageEngine); ok {
		_, err = ope.PostMessageWithOptions(ctx, text, "", nil, nil, nil, remotecontrol.PostMessageOptions{Source: "goal_notice"})
		return err
	}
	return nil
}

// MigratePlane stops/unloads the RC controller when handing off to Bunny so the
// session is no longer held by the RC exclusive guard.
func (a *RCAdapter) MigratePlane(ctx context.Context, sessionID string, fromPlane, toPlane Plane, targetWorkerID string) (string, error) {
	if fromPlane == PlaneRC && toPlane == PlaneBunny {
		if a.rc != nil {
			if err := a.rc.StopForHandoff(ctx, sessionID); err != nil {
				return "", err
			}
		}
		return targetWorkerID, nil
	}
	if toPlane == PlaneRC {
		return targetWorkerID, nil
	}
	return "", fmt.Errorf("goal: rc adapter cannot migrate %s -> %s", fromPlane, toPlane)
}
