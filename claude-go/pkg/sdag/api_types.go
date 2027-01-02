package sdag

import (
	"time"
)

// SessionDagSpec mirrors spec_schema.json (session-dag-v1).
type SessionDagSpec struct {
	Name          string          `json:"name"`
	Description   string          `json:"description,omitempty"`
	Workspace     WorkspaceSpec   `json:"workspace,omitempty"`
	Defaults      DefaultsSpec    `json:"defaults,omitempty"`
	Coordinator   CoordinatorSpec `json:"coordinator"`
	Budget        BudgetSpec      `json:"budget,omitempty"`
	Nodes         []NodeSpec      `json:"nodes"`
	Edges         []EdgeSpec      `json:"edges"`
	FeedbackEdges []FeedbackEdgeSpec `json:"feedbackEdges,omitempty"`
}

type WorkspaceSpec struct {
	TaskID   string `json:"taskId,omitempty"`
	ThreadID string `json:"threadId,omitempty"`
	Cwd      string `json:"cwd,omitempty"`
}

type DefaultsSpec struct {
	ExecutionTrack string `json:"executionTrack,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	PermMode       string `json:"permMode,omitempty"`
	TimeoutMs      int64  `json:"timeoutMs,omitempty"`
	MaxRunTokens   int64  `json:"maxRunTokens,omitempty"`
}

type CoordinatorSpec struct {
	Model           string `json:"model"`
	ExecutionTrack  string `json:"executionTrack,omitempty"`
	ReuseSessionID  string `json:"reuseSessionId,omitempty"`
	KeepSessionModel bool  `json:"keepSessionModel,omitempty"`
	Cwd             string `json:"cwd,omitempty"`
	PermMode        string `json:"permMode,omitempty"`
	Charter         string `json:"charter,omitempty"`
	MaxInboxBatch   int    `json:"maxInboxBatch,omitempty"`
}

type BudgetSpec struct {
	MaxTotalTokens       int64 `json:"maxTotalTokens,omitempty"`
	MaxWallClockMs       int64 `json:"maxWallClockMs,omitempty"`
	MaxConcurrentNodes   int   `json:"maxConcurrentNodes,omitempty"`
	MaxCoordinatorWakes  int   `json:"maxCoordinatorWakes,omitempty"`
}

type NodeSpec struct {
	ID             string          `json:"id"`
	Title          string          `json:"title,omitempty"`
	Kind           string          `json:"kind"` // work | review | gate | approval
	Model          string          `json:"model,omitempty"`
	ExecutionTrack string          `json:"executionTrack,omitempty"`
	ReuseSessionID string          `json:"reuseSessionId,omitempty"`
	KeepSessionModel bool          `json:"keepSessionModel,omitempty"`
	Cwd            string          `json:"cwd,omitempty"`
	PermMode       string          `json:"permMode,omitempty"`
	Driver         string          `json:"driver,omitempty"` // turns | goal
	AutoDispatch   bool            `json:"autoDispatch,omitempty"`
	GoalCondition  string          `json:"goalCondition,omitempty"`
	Prompt         string          `json:"prompt,omitempty"`
	OutputSchema   map[string]any  `json:"outputSchema,omitempty"`
	Acceptance     *AcceptanceSpec `json:"acceptance,omitempty"`
	Gate           *NodeGateSpec   `json:"gate,omitempty"`
	JoinPolicy     *JoinPolicySpec `json:"joinPolicy,omitempty"`
	OnFailure      string          `json:"onFailure,omitempty"` // fail_fast | ask_coordinator | ask_human
	Retry          *RetrySpec      `json:"retry,omitempty"`
	TimeoutMs      int64           `json:"timeoutMs,omitempty"`
	MaxRunTokens   int64           `json:"maxRunTokens,omitempty"`
}

type AcceptanceSpec struct {
	Gates          []GateSpec `json:"gates,omitempty"`
	RequireVerdict bool       `json:"requireVerdict,omitempty"`
	SuccessWhen    string     `json:"successWhen,omitempty"` // all_gates_pass_and_verdict_pass | gates_only | verdict_only
}

type GateSpec struct {
	ID        string `json:"id"`
	Command   string `json:"command"`
	Cwd       string `json:"cwd,omitempty"`
	TimeoutMs int64  `json:"timeoutMs,omitempty"`
	MustPass  *bool  `json:"mustPass,omitempty"` // nil => true (must pass by default)
}

func (g GateSpec) Required() bool { return g.MustPass == nil || *g.MustPass }

type NodeGateSpec struct {
	Command   string `json:"command"`
	Cwd       string `json:"cwd,omitempty"`
	TimeoutMs int64  `json:"timeoutMs,omitempty"`
}

type JoinPolicySpec struct {
	Type string `json:"type,omitempty"` // all | any
}

type RetrySpec struct {
	MaxAttempts int   `json:"maxAttempts,omitempty"`
	BackoffMs   int64 `json:"backoffMs,omitempty"`
}

type EdgeSpec struct {
	From         string            `json:"from"`
	To           string            `json:"to"`
	Condition    string            `json:"condition,omitempty"`
	InputMapping map[string]string `json:"inputMapping,omitempty"`
}

type FeedbackEdgeSpec struct {
	ID            string `json:"id"`
	From          string `json:"from"`
	To            string `json:"to"`
	When          string `json:"when,omitempty"`
	MaxIterations int    `json:"maxIterations"`
	OnExhausted   string `json:"onExhausted"` // fail | ask_human
}

// RunStatus and NodeStatus values.
type RunStatus string

const (
	RunPending   RunStatus = "pending"
	RunRunning   RunStatus = "running"
	RunPaused    RunStatus = "paused"
	RunSucceeded RunStatus = "succeeded"
	RunFailed    RunStatus = "failed"
	RunCancelled RunStatus = "cancelled"
)

func (s RunStatus) Terminal() bool {
	return s == RunSucceeded || s == RunFailed || s == RunCancelled
}

type NodeStatus string

const (
	NodePending      NodeStatus = "pending"
	NodeReady        NodeStatus = "ready"
	NodeDispatching  NodeStatus = "dispatching"
	NodeRunning      NodeStatus = "running"
	NodeVerifying    NodeStatus = "verifying"
	NodeSucceeded    NodeStatus = "succeeded"
	NodeFailed       NodeStatus = "failed"
	NodeWaitingHuman NodeStatus = "waiting_human"
	NodeSkipped      NodeStatus = "skipped"
	NodeCancelled    NodeStatus = "cancelled"
)

func (s NodeStatus) Terminal() bool {
	return s == NodeSucceeded || s == NodeFailed || s == NodeSkipped || s == NodeCancelled
}

// DagRunState is the single authoritative aggregate persisted via Store.CompareAndSwap.
type DagRunState struct {
	Version       int64               `json:"version"`
	RunID         string              `json:"runId"`
	Spec          SessionDagSpec      `json:"spec"`
	SpecVersion   int                 `json:"specVersion"`
	Status        RunStatus           `json:"status"`
	Params        map[string]any      `json:"params,omitempty"`
	CreatedAt     time.Time           `json:"createdAt"`
	UpdatedAt     time.Time           `json:"updatedAt"`
	StartedAt     *time.Time          `json:"startedAt,omitempty"`
	FinishedAt    *time.Time          `json:"finishedAt,omitempty"`

	Coordinator   CoordinatorState    `json:"coordinator"`
	Nodes         map[string]*NodeState `json:"nodes"`
	FeedbackIters map[string]int        `json:"feedbackIters"`
	OpenDecisions []OpenDecision        `json:"openDecisions,omitempty"`

	BudgetUsed    BudgetUsed          `json:"budgetUsed"`
	WakeSeq       int64               `json:"wakeSeq"`
	Inbox         []InboxItem         `json:"inbox,omitempty"`
	InboxSeq      int64               `json:"inboxSeq"`
	LastWokenInboxSeq int64           `json:"lastWokenInboxSeq"`

	RecentEventIDs map[string]time.Time `json:"recentEventIds,omitempty"`
	ToolResults    map[string]ToolCacheEntry `json:"toolResults,omitempty"`
	ToolsBaseURL   string               `json:"toolsBaseUrl,omitempty"`
	ResultSummary  string               `json:"resultSummary,omitempty"`
}

type CoordinatorState struct {
	SessionID      string          `json:"sessionId"`
	ExecutionTrack string          `json:"executionTrack"`
	Model          string          `json:"model"`
	WorkerID       string          `json:"workerId,omitempty"`
	Cwd            string          `json:"cwd,omitempty"`
	PermMode       string          `json:"permMode,omitempty"`
	ActiveTurnKey  string          `json:"activeTurnKey,omitempty"`
	ActiveTurnID   string          `json:"activeTurnId,omitempty"`
	BusySince      *time.Time      `json:"busySince,omitempty"`
	PendingOutbox  *WakeOutboxItem `json:"pendingOutbox,omitempty"`
	LastCheckpoint string          `json:"lastCheckpoint,omitempty"`
	ExpectedNext   string          `json:"expectedNext,omitempty"`
	RunTokenHash   string          `json:"runTokenHash"`
}

type WakeOutboxItem struct {
	WakeKey     string     `json:"wakeKey"`
	TurnKey     string     `json:"turnKey"`
	MessageText string     `json:"messageText"`
	CreatedAt   time.Time  `json:"createdAt"`
	Attempts    int        `json:"attempts"`
	LastTryAt   *time.Time `json:"lastTryAt,omitempty"`
}

type NodeState struct {
	NodeID          string         `json:"nodeId"`
	Status          NodeStatus     `json:"status"`
	Iteration       int            `json:"iteration"`
	Attempt         int            `json:"attempt"`
	SessionID       string         `json:"sessionId,omitempty"`
	ExecutionTrack  string         `json:"executionTrack,omitempty"`
	Model           string         `json:"model,omitempty"`
	WorkerID        string         `json:"workerId,omitempty"`
	Cwd             string         `json:"cwd,omitempty"`
	PermMode        string         `json:"permMode,omitempty"`
	ResolvedCwd     string         `json:"resolvedCwd,omitempty"`
	ActiveTurnKey   string         `json:"activeTurnKey,omitempty"`
	ActiveTurnID    string         `json:"activeTurnId,omitempty"`
	GoalID          string         `json:"goalId,omitempty"`
	Verdict         string         `json:"verdict,omitempty"` // PASS | FAIL | ""
	Outputs         map[string]any `json:"outputs,omitempty"`
	LastOutput      string         `json:"lastOutput,omitempty"`
	LastRenderedPrompt string      `json:"lastRenderedPrompt,omitempty"`
	InputContext    map[string]any `json:"inputContext,omitempty"`
	FeedbackContext string        `json:"feedbackContext,omitempty"`
	GateResults     []GateResult   `json:"gateResults,omitempty"`
	GateRunSeq      int            `json:"gateRunSeq,omitempty"`
	LastError       string         `json:"lastError,omitempty"`
	NextRetryAt     *time.Time     `json:"nextRetryAt,omitempty"`
	StartedAt       *time.Time     `json:"startedAt,omitempty"`
	FinishedAt      *time.Time     `json:"finishedAt,omitempty"`
	UpdatedAt       time.Time      `json:"updatedAt"`
}

type BudgetUsed struct {
	Tokens           int64     `json:"tokens"`
	CoordinatorWakes int       `json:"coordinatorWakes"`
	NodeTurns        int       `json:"nodeTurns"`
	StartedAtMs      int64     `json:"startedAtMs"`
}

type InboxItem struct {
	Seq     int64     `json:"seq"`
	Type    string    `json:"type"`
	NodeID  string    `json:"nodeId,omitempty"`
	Summary string    `json:"summary"`
	At      time.Time `json:"at"`
}

type ToolCacheEntry struct {
	Tool   string         `json:"tool"`
	Result map[string]any `json:"result"`
	At     time.Time      `json:"at"`
}

type GateResult struct {
	GateID     string `json:"gateId"`
	Command    string `json:"command,omitempty"`
	Cwd        string `json:"cwd,omitempty"`
	MustPass   bool   `json:"mustPass"`
	Passed     bool   `json:"passed"`
	ExitCode   int    `json:"exitCode"`
	StdoutTail string `json:"stdoutTail,omitempty"`
	StderrTail string `json:"stderrTail,omitempty"`
	DurationMs int64  `json:"durationMs,omitempty"`
	Error      string `json:"error,omitempty"`
}

type DecisionOption struct {
	Value       string `json:"value"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type OpenDecision struct {
	ID             string           `json:"id"`
	RunID          string           `json:"runId"`
	NodeID         string           `json:"nodeId,omitempty"`
	Reason         string           `json:"reason"` // approval_node | on_failure | feedback_exhausted | coordinator | budget_exceeded
	Question       string           `json:"question"`
	Options        []DecisionOption `json:"options"`
	Status         string           `json:"status"` // open | answered | cancelled
	SelectedOption string           `json:"selectedOption,omitempty"`
	AnswerNote     string           `json:"answerNote,omitempty"`
	AnsweredBy     string           `json:"answeredBy,omitempty"`
	CreatedAt      time.Time        `json:"createdAt"`
	AnsweredAt     *time.Time       `json:"answeredAt,omitempty"`
}
