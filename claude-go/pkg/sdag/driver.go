package sdag

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/anthropic/claude-go/pkg/goal"
	"github.com/anthropic/claude-go/pkg/remotecontrol"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// TranscriptFunc loads transcript messages for a session id (worker-scoped
// chat ids of the form "<sid>:w:<workerID>" may also be passed).
type TranscriptFunc func(ctx context.Context, sessionID string, limit int) ([]TranscriptMessage, error)

// BunnyWorkersLike is the minimal Bunny worker surface implemented directly by
// *feishu.SessionManager (bot.Sessions()).
type BunnyWorkersLike interface {
	ListWorkers(sessionID string) ([]sessionapi.WorkerInfo, error)
	SubmitWorkerMessage(r *http.Request, sessionID string, msg sessionapi.WorkerIncoming) (*sessionapi.WorkerSubmission, error)
	CancelWorkerTurn(sessionID, workerID, source string) error
}

// RCManagerLike is the minimal Remote Control manager surface implemented
// directly by *remotecontrol.Manager.
type RCManagerLike interface {
	EnsureLocalTurnEngine(sessionID string) (remotecontrol.TurnEngine, error)
	LocalTurnEngine(sessionID string) (remotecontrol.TurnEngine, bool)
}

// GoalManagerLike is the minimal goal controller surface implemented directly
// by *goal.Manager.
type GoalManagerLike interface {
	SetGoal(ctx context.Context, sid string, in goal.SetGoalInput) (goal.GoalState, error)
	GetGoal(ctx context.Context, sid string) (goal.GoalState, bool, error)
}

// DriverDeps wires the external managers used by the sdag NodeDriver.
type DriverDeps struct {
	RC      RCManagerLike    // *remotecontrol.Manager
	Workers BunnyWorkersLike // bot.Sessions() (*feishu.SessionManager)
	Goal    GoalManagerLike  // *goal.Manager (nil disables goal mode delegation)

	// Transcript optionally loads session transcript messages. When nil,
	// RecentTranscript returns an empty slice.
	Transcript TranscriptFunc

	// SessionInfo optionally returns (permMode, model, cwd) for a session id.
	// Typical wiring: host := bot.Sessions().SessionHost(); sp, err := host.Get(sid)
	// returning sp.PermissionMode, sp.ModelAlias, sp.Cwd.
	SessionInfo func(sessionID string) (permMode string, model string, cwd string)

	// PlaneForSession optionally resolves the goal plane ("rc" | "bunny") for a
	// session id. When nil, target.ExecutionTrack / goal PlaneResolver is used.
	PlaneForSession func(sessionID string) string

	Logf func(format string, args ...any)
}

// NewNodeDriver returns a MultiDriver routing by target.ExecutionTrack.
func NewNodeDriver(deps DriverDeps) NodeDriver { return NewMultiDriver(deps) }

// MultiDriver routes NodeDriver calls to RCDriver or BunnyDriver according to
// target.ExecutionTrack, delegating goal-mode turns to GoalDriver.
type MultiDriver struct {
	deps  DriverDeps
	rc    *RCDriver
	bunny *BunnyDriver
	goal  *GoalDriver
}

func NewMultiDriver(deps DriverDeps) *MultiDriver {
	return &MultiDriver{
		deps:  deps,
		rc:    NewRCDriver(deps),
		bunny: NewBunnyDriver(deps),
		goal:  NewGoalDriver(deps),
	}
}

func (m *MultiDriver) forTrack(target SessionTarget) NodeDriver {
	if strings.EqualFold(strings.TrimSpace(target.ExecutionTrack), "bunny") {
		return m.bunny
	}
	return m.rc
}

func (m *MultiDriver) SendTurn(ctx context.Context, target SessionTarget, req TurnRequest) (TurnReceipt, error) {
	if strings.EqualFold(strings.TrimSpace(req.Mode), "goal") {
		return m.goal.SendTurn(ctx, target, req)
	}
	return m.forTrack(target).SendTurn(ctx, target, req)
}

func (m *MultiDriver) Inspect(ctx context.Context, target SessionTarget) (SessionInspect, error) {
	return m.forTrack(target).Inspect(ctx, target)
}

func (m *MultiDriver) RecentTranscript(ctx context.Context, target SessionTarget, limit int) ([]TranscriptMessage, error) {
	return m.forTrack(target).RecentTranscript(ctx, target, limit)
}

func (m *MultiDriver) Interrupt(ctx context.Context, target SessionTarget, turnID, turnKey, reason string) error {
	return m.forTrack(target).Interrupt(ctx, target, turnID, turnKey, reason)
}

func (m *MultiDriver) SetGoal(ctx context.Context, target SessionTarget, condition string, budget *TurnBudget) (string, error) {
	return m.goal.SetGoal(ctx, target, condition, budget)
}

func (m *MultiDriver) GetGoal(ctx context.Context, target SessionTarget) (GoalSnapshot, error) {
	return m.goal.GetGoal(ctx, target)
}

var fallbackTurnSeq atomic.Int64

func turnKeyFor(req TurnRequest) string {
	if k := strings.TrimSpace(req.IdemKey); k != "" {
		return k
	}
	return fmt.Sprintf("sdag-%d-%d", time.Now().UnixNano(), fallbackTurnSeq.Add(1))
}

// nodeSource is the fixed source tag for every turn submitted by sdag.
const nodeSource = "sdag"

func rcExplicitBudget(b *TurnBudget) *remotecontrol.ExplicitTurnBudget {
	if b == nil {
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

func bunnyWorkerBudget(b *TurnBudget) *sessionapi.WorkerTurnBudget {
	if b == nil {
		return &sessionapi.WorkerTurnBudget{MaxTurns: 20, WallTimeoutSec: 1800}
	}
	wb := &sessionapi.WorkerTurnBudget{
		MaxTurns:       b.MaxTurns,
		WallTimeoutSec: b.WallTimeoutSec,
	}
	if b.MaxTokens > 0 {
		wb.RunMaxTokens = int(b.MaxTokens)
	}
	return wb
}

func goalSliceBudget(b *TurnBudget) *goal.Budget {
	if b == nil {
		return nil
	}
	return &goal.Budget{
		MaxTurns:       b.MaxTurns,
		MaxTokens:      b.MaxTokens,
		WallTimeoutSec: b.WallTimeoutSec,
	}
}

func (d DriverDeps) sessionInfo(sid string) (permMode, model, cwd string) {
	if d.SessionInfo != nil {
		return d.SessionInfo(sid)
	}
	return "", "", ""
}

func (d DriverDeps) logf(format string, args ...any) {
	if d.Logf != nil {
		d.Logf(format, args...)
	}
}

func tailTranscript(msgs []TranscriptMessage, limit int) []TranscriptMessage {
	if limit > 0 && len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	out := make([]TranscriptMessage, len(msgs))
	copy(out, msgs)
	return out
}

func recentTranscript(ctx context.Context, deps DriverDeps, target SessionTarget, limit int) ([]TranscriptMessage, error) {
	if deps.Transcript == nil {
		return []TranscriptMessage{}, nil
	}
	if target.WorkerID != "" {
		wsid := target.SessionID + ":w:" + target.WorkerID
		if msgs, err := deps.Transcript(ctx, wsid, limit); err == nil && len(msgs) > 0 {
			return tailTranscript(msgs, limit), nil
		}
	}
	msgs, err := deps.Transcript(ctx, target.SessionID, limit)
	if err != nil {
		return nil, err
	}
	return tailTranscript(msgs, limit), nil
}
