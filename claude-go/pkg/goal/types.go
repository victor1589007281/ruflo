// Package goal implements the Goal v1 Final controller for claude-go.
//
// The package is split into a pure state machine (machine.go), pure prompt /
// parsing / guardrail helpers (prompt.go, evaluator.go, backoff.go, errors.go,
// guardrails.go), a persistent CAS store (store.go), a per-session single
// goroutine actor (actor.go), the manager (manager.go) and runtime adapters
// (adapter.go, rc_adapter.go, bunny_adapter.go, handoff.go).
//
// All state transitions happen inside the session actor; effects (submitting a
// goal turn, cancelling a turn, scheduling a timer, calling the evaluator and
// emitting status) are persisted first and executed afterwards. This is the
// "persist before side effect" invariant required by the Goal v1 design.
package goal

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// -----------------------------------------------------------------------------
// Enums
// -----------------------------------------------------------------------------

type Plane string

const (
	PlaneRC       Plane = "rc"
	PlaneBunny    Plane = "bunny"
	PlaneLocalCLI Plane = "local_cli"
	PlaneAuto     Plane = "auto"
)

type Status string

const (
	StatusActive  Status = "active"
	StatusPaused  Status = "paused"
	StatusMet     Status = "met"
	StatusFailed  Status = "failed"
	StatusCleared Status = "cleared"
)

// Terminal reports whether the status is a terminal state that never advances.
func (s Status) Terminal() bool {
	return s == StatusMet || s == StatusFailed || s == StatusCleared
}

type Phase string

const (
	PhaseIdleReady    Phase = "idle_ready"
	PhaseTurnRunning  Phase = "turn_running"
	PhaseEvaluating   Phase = "evaluating"
	PhaseRetryBackoff Phase = "retry_backoff"
	PhaseQuotaWaiting Phase = "quota_waiting"
	PhaseBgDeferring  Phase = "bg_deferring"
)

type PauseKind string

const (
	PauseManual               PauseKind = "manual"
	PauseModelPause           PauseKind = "model_pause"
	PauseUserAbort            PauseKind = "user_abort"
	PauseGoalCheckError       PauseKind = "goal_check_error"
	PauseGoalCheckTimeout     PauseKind = "goal_check_timeout"
	PauseInsufficientEvidence PauseKind = "insufficient_evidence"
	PauseTurnError            PauseKind = "turn_error"
	PauseBilling              PauseKind = "billing"
	PauseAuth                 PauseKind = "auth"
	PauseContextLimit         PauseKind = "context_limit"
	PauseModelUnavailable     PauseKind = "model_unavailable"
	PauseOrgUsagePaused       PauseKind = "org_usage_paused"
	PauseBudgetExhausted      PauseKind = "budget_exhausted"
	PauseGoalCheckCapped      PauseKind = "goal_check_capped"
	PauseWorkerRemoved        PauseKind = "worker_removed"
	PausePolicyBlocked        PauseKind = "policy_blocked"
	PausePlaneConflict        PauseKind = "plane_conflict"
	PauseTranscriptLost       PauseKind = "transcript_lost"
	PauseControllerDisabled   PauseKind = "controller_disabled"
)

type TurnOutcome string

const (
	OutcomeCompleted       TurnOutcome = "completed"
	OutcomeUserAbort       TurnOutcome = "user_abort"
	OutcomeGoalCancel      TurnOutcome = "goal_cancel"
	OutcomeHandoffCancel   TurnOutcome = "handoff_cancel"
	OutcomeBudgetExhausted TurnOutcome = "slice_budget_exhausted"
	OutcomeError           TurnOutcome = "error"
	OutcomeAdmissionFailed TurnOutcome = "admission_failed"
)

type CancelReason string

const (
	CancelUserAbort   CancelReason = "user_abort"
	CancelManualPause CancelReason = "manual_pause"
	CancelClear       CancelReason = "clear"
	CancelReplace     CancelReason = "replace"
	CancelHandoff     CancelReason = "handoff"
)

// -----------------------------------------------------------------------------
// Core state
// -----------------------------------------------------------------------------

type PartVerdict struct {
	Part     string `json:"part"`
	Evidence string `json:"evidence,omitempty"`
	Met      bool   `json:"met"`
}

// Budget is the per-turn slice budget (maps to RC ExplicitTurnBudget / engine
// per-turn limits).
type Budget struct {
	MaxTurns       int   `json:"maxTurns,omitempty"`
	MaxTokens      int64 `json:"maxTokens,omitempty"`
	WallTimeoutSec int   `json:"wallTimeoutSec,omitempty"`
}

// GoalBudget is the total goal budget. Exhausting it pauses the goal as
// paused(budget_exhausted) and never produces met:true.
type GoalBudget struct {
	MaxTurns       int        `json:"maxTurns,omitempty"`
	MaxTokens      uint64     `json:"maxTokens,omitempty"`
	MaxWallTimeSec int        `json:"maxWallTimeSec,omitempty"`
	DeadlineAt     *time.Time `json:"deadlineAt,omitempty"`
}

type GoalProposal struct {
	ProposalID string    `json:"proposalId"`
	Condition  string    `json:"condition"`
	AskUser    bool      `json:"askUser,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

type HandoffPlan struct {
	HandoffID      string    `json:"handoffId"`
	FromPlane      Plane     `json:"fromPlane"`
	ToPlane        Plane     `json:"toPlane"`
	FromWorkerID   string    `json:"fromWorkerId,omitempty"`
	TargetWorkerID string    `json:"targetWorkerId,omitempty"`
	Phase          string    `json:"phase"` // draining | canceling | migrating | migrated | completing
	StartedAt      time.Time `json:"startedAt"`
	DeadlineAt     time.Time `json:"deadlineAt"`
	DrainTimeoutMs int       `json:"drainTimeoutMs,omitempty"`
}

// GoalState is the authoritative KV payload stored under key goal:<sessionID>.
type GoalState struct {
	GoalID                 string        `json:"goalId"`
	SessionID              string        `json:"sessionId"`
	Plane                  Plane         `json:"plane"`
	Condition              string        `json:"condition"`
	Status                 Status        `json:"status"`
	Phase                  Phase         `json:"phase,omitempty"`
	PauseKind              PauseKind     `json:"pauseKind,omitempty"`
	PauseReason            string        `json:"pauseReason,omitempty"`
	Epoch                  int64         `json:"epoch"`
	Version                int64         `json:"version"`
	Seq                    uint64        `json:"seq"`
	LastCompletedSeq       uint64        `json:"lastCompletedSeq"`
	TurnsWorked            int           `json:"turnsWorked"`
	BindingWorkerID        string        `json:"bindingWorkerId,omitempty"`
	ActiveTurnID           string        `json:"activeTurnId,omitempty"`
	ActiveTurnKey          string        `json:"activeTurnKey,omitempty"`
	TurnStartedAt          *time.Time    `json:"turnStartedAt,omitempty"`
	SetTurnID              string        `json:"setTurnId,omitempty"`
	LastReason             string        `json:"lastReason,omitempty"`
	LastParts              []PartVerdict `json:"lastParts,omitempty"`
	LastFailing            string        `json:"lastFailing,omitempty"`
	LastUnfinished         bool          `json:"lastUnfinished,omitempty"`
	RetryCount             int           `json:"retryCount"`
	RetryKind              string        `json:"retryKind,omitempty"`
	RetryAt                *time.Time    `json:"retryAt,omitempty"`
	QuotaResetAt           *time.Time    `json:"quotaResetAt,omitempty"`
	QuotaWaits             int           `json:"quotaWaits"`
	ConsecutiveCheckErrors int           `json:"consecutiveCheckErrors"`
	InsufficientStreak     int           `json:"insufficientStreak"`
	NoProgressStreak       int           `json:"noProgressStreak"`
	LastProgressHash       string        `json:"lastProgressHash,omitempty"`
	LastTurnToolCalls      int           `json:"lastTurnToolCalls,omitempty"`
	LastTurnToolDigest     string        `json:"lastTurnToolDigest,omitempty"`
	LastProgressDigest     string        `json:"lastProgressDigest,omitempty"`
	BgIdleChecks           int           `json:"bgIdleChecks"`
	BgCheckInAt            *time.Time    `json:"bgCheckInAt,omitempty"`
	TotalTokensUsed        uint64        `json:"totalTokensUsed"`
	TotalBudget            *GoalBudget   `json:"totalBudget,omitempty"`
	SliceBudget            *Budget       `json:"sliceBudget,omitempty"`
	PendingProposal        *GoalProposal `json:"pendingProposal,omitempty"`
	PendingHandoff         *HandoffPlan  `json:"pendingHandoff,omitempty"`
	ResumeOnNextUserMsg    bool          `json:"resumeOnNextUserMsg"`
	AwaitUserEval          bool          `json:"awaitUserEval,omitempty"`
	PendingModelPause      bool          `json:"pendingModelPause,omitempty"`
	PendingPauseReason     string        `json:"pendingPauseReason,omitempty"`
	PendingNotice          string        `json:"pendingNotice,omitempty"`
	CompactAttempted       bool          `json:"compactAttempted,omitempty"`
	ConsecutiveBlocks      int           `json:"consecutiveBlocks,omitempty"`
	TimeoutRetries         int           `json:"timeoutRetries,omitempty"`
	MediaRetries           int           `json:"mediaRetries,omitempty"`
	ConflictAttempts       int           `json:"conflictAttempts,omitempty"`
	RestartRecoveries      int           `json:"restartRecoveries,omitempty"`
	CreatedAt              time.Time     `json:"createdAt"`
	UpdatedAt              time.Time     `json:"updatedAt"`
	EndedAt                *time.Time    `json:"endedAt,omitempty"`
	HandoffError           string        `json:"handoffError,omitempty"`
}

// StatusRecord is the transcript/SSE goal_status attachment payload. It
// distinguishes met / sentinel / unfinished / failed / cleared explicitly so
// consumers never have to guess from met alone.
type StatusRecord struct {
	Type            string        `json:"type"` // always "goal_status"
	SessionID       string        `json:"session_id,omitempty"`
	GoalID          string        `json:"goal_id,omitempty"`
	Version         int64         `json:"version"`
	Epoch           int64         `json:"epoch"`
	State           string        `json:"state"` // active | paused | met | failed | cleared
	Phase           string        `json:"phase,omitempty"`
	Met             bool          `json:"met"`
	Sentinel        bool          `json:"sentinel"`
	Unfinished      bool          `json:"unfinished"`
	Failed          bool          `json:"failed"`
	Cleared         bool          `json:"cleared"`
	PauseKind       string        `json:"pause_kind,omitempty"`
	PauseReason     string        `json:"pause_reason,omitempty"`
	Condition       string        `json:"condition"`
	Reason          string        `json:"reason,omitempty"`
	LastReason      string        `json:"last_reason,omitempty"`
	Parts           []PartVerdict `json:"parts,omitempty"`
	Failing         string        `json:"failing,omitempty"`
	TurnsWorked     int           `json:"turns_worked"`
	Iterations      int           `json:"iterations,omitempty"`
	DurationMs      int64         `json:"durationMs,omitempty"`
	Tokens          uint64        `json:"tokens,omitempty"`
	Seq             uint64        `json:"seq"`
	Plane           Plane         `json:"plane,omitempty"`
	RetryAt         *time.Time    `json:"retry_at,omitempty"`
	QuotaResetAt    *time.Time    `json:"quota_reset_at,omitempty"`
	BindingWorkerID string        `json:"binding_worker_id,omitempty"`
	PendingHandoff  *HandoffPlan  `json:"pending_handoff,omitempty"`
	PendingProposal *GoalProposal `json:"pending_proposal,omitempty"`
	HandoffError    string        `json:"handoff_error,omitempty"`
	TS              time.Time     `json:"ts"`
}

// StatusFromState projects GoalState into the wire StatusRecord.
func StatusFromState(st GoalState, now time.Time) StatusRecord {
	if now.IsZero() {
		now = time.Now()
	}
	rec := StatusRecord{
		Type:            "goal_status",
		SessionID:       st.SessionID,
		GoalID:          st.GoalID,
		Version:         st.Version,
		Epoch:           st.Epoch,
		State:           string(st.Status),
		Phase:           string(st.Phase),
		PauseKind:       string(st.PauseKind),
		PauseReason:     st.PauseReason,
		Condition:       st.Condition,
		LastReason:      st.LastReason,
		Parts:           st.LastParts,
		Failing:         st.LastFailing,
		TurnsWorked:     st.TurnsWorked,
		Iterations:      st.TurnsWorked,
		Seq:             st.Seq,
		Plane:           st.Plane,
		RetryAt:         st.RetryAt,
		QuotaResetAt:    st.QuotaResetAt,
		BindingWorkerID: st.BindingWorkerID,
		PendingHandoff:  st.PendingHandoff,
		PendingProposal: st.PendingProposal,
		HandoffError:    st.HandoffError,
		TS:              now,
	}
	if st.CreatedAt.IsZero() || now.Before(st.CreatedAt) {
		rec.DurationMs = 0
	} else {
		end := now
		if st.EndedAt != nil {
			end = *st.EndedAt
		}
		rec.DurationMs = end.Sub(st.CreatedAt).Milliseconds()
	}
	rec.Tokens = st.TotalTokensUsed
	if st.Status == StatusActive && st.Seq == 0 && st.TurnsWorked == 0 && st.LastCompletedSeq == 0 && st.LastReason == "" {
		// Native activation sentinel: met:false + sentinel:true.
		rec.Sentinel = true
	}
	switch st.Status {
	case StatusMet:
		rec.Met = true
		rec.Unfinished = st.LastUnfinished
		rec.Reason = st.LastReason
	case StatusFailed:
		rec.Failed = true
		rec.Reason = st.LastReason
	case StatusCleared:
		rec.Cleared = true
		// Native clear sentinel: met:true + sentinel:true.
		rec.Met = true
		rec.Sentinel = true
	}
	return rec
}

// Event / Effect types for the pure machine.
type EventType string

const (
	EventSetGoal            EventType = "set_goal"
	EventSetGoalTool        EventType = "set_goal_tool"
	EventProposalDecision   EventType = "proposal_decision"
	EventDispatch           EventType = "dispatch"
	EventTurnSettled        EventType = "turn_settled"
	EventTurnRejected       EventType = "turn_rejected"
	EventBindWorker         EventType = "bind_worker"
	EventBindTurn           EventType = "bind_turn"
	EventEvalResult         EventType = "eval_result"
	EventTimer              EventType = "timer"
	EventPause              EventType = "pause"
	EventResume             EventType = "resume"
	EventClear              EventType = "clear"
	EventUpdateBudget       EventType = "update_budget"
	EventUserMessage        EventType = "user_message"
	EventStartHandoff       EventType = "start_handoff"
	EventHandoffPhase       EventType = "handoff_phase"
	EventHandoffCommit      EventType = "handoff_commit"
	EventHandoffComplete    EventType = "handoff_complete"
	EventHandoffRollback    EventType = "handoff_rollback"
	EventBackgroundCheck    EventType = "background_check"
	EventPolicyBlocked      EventType = "policy_blocked"
	EventControllerDisabled EventType = "controller_disabled"
)

type Event struct {
	Type EventType
	Now  time.Time

	// SetGoal / SetGoalTool
	Condition string
	GoalID    string
	Source    string // cmd | tool
	AskUser   bool
	TurnID    string

	// ProposalDecision
	ProposalID string
	Decision   string // approve | decline | expire

	// TurnSettled
	Outcome         TurnOutcome
	TurnKey         string
	Epoch           int64
	Seq             uint64
	Failure         *UpstreamFailure
	ModelCalls      int
	Tokens          int64
	BackgroundTasks int
	ToolCalls       int
	ToolDigest      string

	// EvalResult
	Verdict           *EvalVerdict
	TimedOut          bool
	EvalErr           string
	EvalRetryAfterSec int

	// Timer
	TimerKind string // turn_retry | eval_retry | quota | bg_checkin | proposal | dispatch

	// Pause / Resume / Clear
	Reason    string
	PauseKind PauseKind

	// UserMessage
	IsPlainUser bool

	// Budget resets (PATCH max_iter/deadline 0 clear)
	ResetMaxTurns    bool
	ResetMaxTokens   bool
	ResetMaxWallTime bool
	ResetDeadline    bool

	// Handoff
	ToPlane      Plane
	DrainTimeout time.Duration
	WorkerID     string
	HandoffPhase string

	// Budget / config overrides
	SliceBudget *Budget
	TotalBudget *GoalBudget

	// RequestID / idempotency key for SetGoal
	IdempotencyKey string
}

type EffectType string

const (
	EffectPersist         EffectType = "persist"
	EffectSubmitTurn      EffectType = "submit_turn"
	EffectCancelTurn      EffectType = "cancel_turn"
	EffectScheduleTimer   EffectType = "schedule_timer"
	EffectCancelTimer     EffectType = "cancel_timer"
	EffectEmitStatus      EffectType = "emit_status"
	EffectCallEvaluator   EffectType = "call_evaluator"
	EffectWriteTranscript EffectType = "write_transcript"
	EffectDispatchNow     EffectType = "dispatch_now"
	EffectNotice          EffectType = "notice"
	EffectHandoffMigrate  EffectType = "handoff_migrate"
	EffectHandoffCommit   EffectType = "handoff_commit"
	EffectCompact         EffectType = "compact"
)

type Effect struct {
	Type         EffectType
	TurnKey      string
	TurnID       string
	Seq          uint64
	Epoch        int64
	Content      string
	CancelReason CancelReason
	TimerKind    string
	At           time.Time
	StatusRecord *StatusRecord
	Notice       string
	ToPlane      Plane
}

// -----------------------------------------------------------------------------
// RuntimeAdapter contract
// -----------------------------------------------------------------------------

type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type TranscriptOpts struct {
	MaxChars int
}

type SessionSnapshot struct {
	Plane           Plane
	TurnRunning     bool
	RunningTurnID   string
	RunningTurnKey  string
	RunningSource   string
	UserInterrupted bool
	BackgroundTasks int
	ActiveWorkers   int
	BindingWorkerID string
	PermMode        string
	Model           string
	Cwd             string
	Untrusted       bool
	HooksRestricted bool
}

type SubmitTurnRequest struct {
	SessionID string
	GoalID    string
	Plane     Plane
	WorkerID  string
	TurnKey   string
	Epoch     int64
	Content   string
	Budget    *Budget
	Source    string
	IsWake    bool
}

type TurnSettledEvent struct {
	SessionID       string
	WorkerID        string
	TurnID          string
	TurnKey         string
	Epoch           int64
	Seq             uint64
	Outcome         TurnOutcome
	Failure         *UpstreamFailure
	ModelCalls      int
	Tokens          int64
	Source          string
	BackgroundTasks int
	ToolCalls       int
	ToolDigest      string
}

// RuntimeAdapter is implemented by the RC and Bunny execution planes. Every
// method must be idempotent and concurrency safe.
// SessionTurnCanceler is an optional adapter capability: cancel using both the
// session id and the goal turn key / id.
type Compacter interface {
	Compact(ctx context.Context, sessionID string) error
}

type SessionTurnCanceler interface {
	CancelGoalTurnForSession(ctx context.Context, sessionID, turnID string, reason CancelReason) error
}

type RuntimeAdapter interface {
	Plane() Plane
	SubmitGoalTurn(ctx context.Context, req SubmitTurnRequest) (string, error)
	CancelGoalTurn(ctx context.Context, turnID string, reason CancelReason) error
	Inspect(ctx context.Context, sessionID string) (SessionSnapshot, error)
	Transcript(ctx context.Context, sessionID string, opts TranscriptOpts) ([]Message, error)
	EmitStatus(ctx context.Context, sessionID string, rec StatusRecord) error
}

// -----------------------------------------------------------------------------
// Evaluator verdict
// -----------------------------------------------------------------------------

type EvalPart struct {
	Part     string `json:"part"`
	Evidence string `json:"evidence,omitempty"`
	Met      bool   `json:"met"`
}

type EvalVerdict struct {
	Parts      []EvalPart `json:"parts,omitempty"`
	Failing    string     `json:"failing"`
	Ok         *bool      `json:"ok"`
	Reason     string     `json:"reason"`
	Impossible bool       `json:"impossible,omitempty"`
	Unfinished bool       `json:"unfinished,omitempty"`
	// Derived, not serialized to the model.
	Insufficient bool `json:"-"`
}

// OkValue returns the verdict's ok boolean (false when missing).
func (v EvalVerdict) OkValue() bool {
	return v.Ok != nil && *v.Ok
}

// MarshalJSON keeps field order parts, failing, ok, reason, impossible,
// unfinished when encoding verdicts for fixtures/comparison.
func (v EvalVerdict) MarshalJSON() ([]byte, error) {
	type ordered struct {
		Parts      []EvalPart `json:"parts,omitempty"`
		Failing    string     `json:"failing"`
		Ok         *bool      `json:"ok"`
		Reason     string     `json:"reason"`
		Impossible bool       `json:"impossible,omitempty"`
		Unfinished bool       `json:"unfinished,omitempty"`
	}
	return json.Marshal(ordered{
		Parts: v.Parts, Failing: v.Failing, Ok: v.Ok, Reason: v.Reason,
		Impossible: v.Impossible, Unfinished: v.Unfinished,
	})
}

// -----------------------------------------------------------------------------
// Core RPC (prepare-eval / decide) DTOs
// -----------------------------------------------------------------------------

type PrepareEvalRequest struct {
	Condition            string    `json:"condition"`
	TurnsWorked          int       `json:"turnsWorked"`
	StopHookActive       bool      `json:"stopHookActive"`
	LastAssistantMessage string    `json:"lastAssistantMessage,omitempty"`
	TranscriptTail       string    `json:"transcriptTail,omitempty"`
	TranscriptMessages   []Message `json:"transcriptMessages,omitempty"`
	Correction           []Message `json:"correction,omitempty"`
	Model                string    `json:"model,omitempty"`
	PromptID             string    `json:"promptId,omitempty"`
	Effort               string    `json:"effort,omitempty"`
	ContextWindow        int       `json:"contextWindow,omitempty"`
	SessionID            string    `json:"sessionId,omitempty"`
	TranscriptPath       string    `json:"transcriptPath,omitempty"`
	Cwd                  string    `json:"cwd,omitempty"`
	PermissionMode       string    `json:"permissionMode,omitempty"`
}

type PrepareEvalResponse struct {
	SystemPrompt string    `json:"systemPrompt"`
	Messages     []Message `json:"messages"`
	MaxTokens    int       `json:"maxTokens"`
	TimeoutSec   int       `json:"timeoutSec"`
	Tools        []any     `json:"tools"`
	StopHookJSON string    `json:"stopHookJson"`
}

type EvalHTTPResult struct {
	HTTPStatus    int    `json:"httpStatus"`
	RawBody       string `json:"rawBody"`
	TimedOut      bool   `json:"timedOut"`
	LatencyMs     int64  `json:"latencyMs,omitempty"`
	RetryAfterSec int    `json:"retryAfterSec,omitempty"`
}

type CoreEvent struct {
	Type             string           `json:"type"`
	Reason           string           `json:"reason,omitempty"`
	TurnKey          string           `json:"turnKey,omitempty"`
	TurnID           string           `json:"turnId,omitempty"`
	Seq              uint64           `json:"seq,omitempty"`
	Epoch            int64            `json:"epoch,omitempty"`
	Outcome          string           `json:"outcome,omitempty"`
	Failure          *UpstreamFailure `json:"failure,omitempty"`
	EvalRes          *EvalHTTPResult  `json:"evalRes,omitempty"`
	TimerKind        string           `json:"timerKind,omitempty"`
	IsPlainUser      bool             `json:"isPlainUser,omitempty"`
	ToPlane          string           `json:"toPlane,omitempty"`
	HandoffPhase     string           `json:"handoffPhase,omitempty"`
	Condition        string           `json:"condition,omitempty"`
	GoalID           string           `json:"goalId,omitempty"`
	TargetWorkerID   string           `json:"targetWorkerId,omitempty"`
	SliceBudget      *Budget          `json:"sliceBudget,omitempty"`
	TotalBudget      *GoalBudget      `json:"totalBudget,omitempty"`
	PauseKind        string           `json:"pauseKind,omitempty"`
	ProposalID       string           `json:"proposalId,omitempty"`
	Decision         string           `json:"decision,omitempty"`
	AskUser          bool             `json:"askUser,omitempty"`
	LastReason       string           `json:"lastReason,omitempty"`
	LastFailing      string           `json:"lastFailing,omitempty"`
	BackgroundTasks  int              `json:"backgroundTasks,omitempty"`
	ResetMaxTurns    bool             `json:"resetMaxTurns,omitempty"`
	ResetMaxTokens   bool             `json:"resetMaxTokens,omitempty"`
	ResetMaxWallTime bool             `json:"resetMaxWallTime,omitempty"`
	ResetDeadline    bool             `json:"resetDeadline,omitempty"`
	ModelCalls       int              `json:"modelCalls,omitempty"`
	Tokens           int64            `json:"tokens,omitempty"`
	ToolCalls        int              `json:"toolCalls,omitempty"`
	ToolDigest       string           `json:"toolDigest,omitempty"`
}

type DecideRequest struct {
	State  GoalState  `json:"state"`
	Event  CoreEvent  `json:"event"`
	Now    *time.Time `json:"now,omitempty"`
	Config *Config    `json:"config,omitempty"`
}

type DecideResponse struct {
	NextState        GoalState     `json:"nextState"`
	Effects          []Effect      `json:"effects"`
	Changed          bool          `json:"changed"`
	GoalStatusRecord *StatusRecord `json:"goalStatusRecord,omitempty"`
	RetryAfterMs     int64         `json:"retryAfterMs,omitempty"`
}

// Config carries runtime tunables; all values have safe defaults.
type Config struct {
	ModelProposedGoals        string `json:"modelProposedGoals,omitempty"` // auto | alwaysAsk | disabled
	StrictCap8                bool   `json:"strictCap8,omitempty"`
	KeepOnFatalError          bool   `json:"keepOnFatalError,omitempty"`
	FatalDeleteGoal           bool   `json:"fatalDeleteGoal,omitempty"`
	EvalEffort                string `json:"evalEffort,omitempty"`
	EvalContextWindow         int    `json:"evalContextWindow,omitempty"`
	EvalMaxCheckErrors        int    `json:"evalMaxCheckErrors,omitempty"`
	EvalTimeoutRetries        int    `json:"evalTimeoutRetries,omitempty"`
	HooksRestricted           bool   `json:"hooksRestricted,omitempty"`
	InsufficientLimit         int    `json:"insufficientLimit,omitempty"`
	NoProgressWarn            int    `json:"noProgressWarn,omitempty"`
	NoProgressPause           int    `json:"noProgressPause,omitempty"`
	EvalTimeoutSec            int    `json:"evalTimeoutSec,omitempty"`
	BgCheckinMinutes          int    `json:"bgCheckinMinutes,omitempty"`
	MaxTurnsCap               int    `json:"maxTurnsCap,omitempty"`
	ResumeOnUserMsgAfterAbort bool   `json:"resumeOnUserMsgAfterAbort,omitempty"`
	ResumeOnManualUserMsg     bool   `json:"resumeOnManualUserMsg,omitempty"`
	Controller                string `json:"controller,omitempty"` // all | off
	MaxConditionChars         int    `json:"maxConditionChars,omitempty"`
}

// DefaultConfig returns the locked defaults of Goal v1 Final.
func DefaultConfig() Config {
	return Config{
		ModelProposedGoals: "auto",
		StrictCap8:         false,
		KeepOnFatalError:   true,
		EvalMaxCheckErrors: 3,
		EvalTimeoutRetries: 1,
		InsufficientLimit:  3,
		NoProgressWarn:     6,
		NoProgressPause:    10,
		EvalTimeoutSec:     30,
		BgCheckinMinutes:   30,
		MaxTurnsCap:        20,
		Controller:         "all",
		MaxConditionChars:  8000,
	}
}

func (c Config) withDefaults() Config {
	d := DefaultConfig()
	zeroCfg := c.Controller == "" && c.EvalTimeoutSec == 0 && c.NoProgressPause == 0 && c.EvalMaxCheckErrors == 0
	if c.ModelProposedGoals == "" {
		c.ModelProposedGoals = d.ModelProposedGoals
	}
	if c.EvalMaxCheckErrors <= 0 {
		c.EvalMaxCheckErrors = d.EvalMaxCheckErrors
	}
	if c.InsufficientLimit < 0 || (c.InsufficientLimit == 0 && zeroCfg) {
		c.InsufficientLimit = d.InsufficientLimit
	}
	if c.EvalEffort == "" {
		c.EvalEffort = "high"
	}
	if c.EvalContextWindow <= 0 {
		c.EvalContextWindow = 200000
	}
	if !c.KeepOnFatalError && !c.FatalDeleteGoal {
		c.KeepOnFatalError = true
	}
	if c.EvalTimeoutRetries < 0 {
		c.EvalTimeoutRetries = d.EvalTimeoutRetries
	}
	if c.NoProgressWarn <= 0 {
		c.NoProgressWarn = d.NoProgressWarn
	}
	if c.NoProgressPause <= 0 {
		c.NoProgressPause = d.NoProgressPause
	}
	if c.EvalTimeoutSec <= 0 {
		c.EvalTimeoutSec = d.EvalTimeoutSec
	}
	if c.BgCheckinMinutes <= 0 {
		c.BgCheckinMinutes = d.BgCheckinMinutes
	}
	if c.MaxTurnsCap <= 0 {
		c.MaxTurnsCap = d.MaxTurnsCap
	}
	if c.Controller == "" {
		c.Controller = d.Controller
	}
	if c.MaxConditionChars <= 0 {
		c.MaxConditionChars = d.MaxConditionChars
	}
	return c
}

// ControllerEnabled reports whether the goal controller is enabled (CLAUDE_GOAL_CONTROLLER != off).
func (c Config) ControllerEnabled() bool {
	return c.withDefaults().Controller != "off"
}

func boolPtr(b bool) *bool { return &b }

// CleanCondition trims whitespace and strips zero-width/invisible runes used to bypass non-empty checks.
func CleanCondition(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		switch r {
		case '\u200b', '\u200c', '\u200d', '\u2060', '\ufeff':
			return -1
		}
		return r
	}, s))
}
