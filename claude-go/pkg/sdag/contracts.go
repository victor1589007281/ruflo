package sdag

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// ============================================================================
// FROZEN CONTRACT FILE (owned by integration lead). Parallel WPs must NOT edit.
// All WPs compile standalone against api_types.go + contracts.go + spec_schema.json.
// ============================================================================

// Error codes (HTTP status in parentheses):
//   model_required (400), model_unknown (400), invalid_spec (400), schema_validation_failed (400),
//   feedback_exhausted (409), node_not_ready (409), turn_already_active (409), decision_not_found (404),
//   decision_already_answered (409), run_not_found (404), run_terminal (409), run_token_invalid (403),
//   client_call_conflict (409), model_pinned_conflict (409), session_provision_failed (502),
//   budget_exceeded (409), perm_mode_blocked (409), cwd_not_found (400).
type SDagError struct {
	Status  int    `json:"-"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

func (e *SDagError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return e.Code + ": " + e.Message
}

func NewError(status int, code, msg string) *SDagError {
	return &SDagError{Status: status, Code: code, Message: msg}
}

var ErrVersionConflict = errors.New("sdag: version conflict")
var ErrNotFound = errors.New("sdag: run not found")

// Store is the authoritative persistence layer (statestore bucket "sdags", key "sdag:<runID>").
// CompareAndSwap writes st (setting st.Version = expectedVersion+1 and UpdatedAt=now) iff stored Version == expectedVersion.
type Store interface {
	Load(runID string) (DagRunState, bool, error)
	Create(st DagRunState) error // expects Version 0 or sets Version=1; fails ErrVersionConflict if live key exists
	CompareAndSwap(st DagRunState, expectedVersion int64) error
	ListActive() ([]DagRunState, error)
	ListAll() ([]DagRunState, error)
	Delete(runID string) error
}

// WP-1 constructors (store.go):
//   func NewKVStore(ss statestore.StateStore) Store
//   func NewMemStore() Store

// Audit records for read-only SQLite projection (sdag_audit.db).
type AttemptRecord struct {
	ID             string `json:"id"` // <runID>:<nodeID>:<iter>:<attempt>
	RunID          string `json:"runId"`
	NodeID         string `json:"nodeId"`
	Iteration      int    `json:"iteration"`
	Attempt        int    `json:"attempt"`
	TurnKey        string `json:"turnKey"`
	SessionID      string `json:"sessionId"`
	Status         string `json:"status"` // submitted | completed | failed | timeout | superseded
	RenderedPrompt string `json:"renderedPrompt"`
	OutputText     string `json:"outputText,omitempty"`
	GateResultsJSON string `json:"gateResultsJson"`
	Tokens         int64  `json:"tokens"`
	Error          string `json:"error,omitempty"`
	CreatedAt      string `json:"createdAt"`
	FinishedAt     string `json:"finishedAt,omitempty"`
}

type EventLogRecord struct {
	ID         int64  `json:"id"`
	EventID    string `json:"eventId"`
	RunID      string `json:"runId"`
	Type       string `json:"type"`
	NodeID     string `json:"nodeId,omitempty"`
	FromStatus string `json:"fromStatus,omitempty"`
	ToStatus   string `json:"toStatus,omitempty"`
	Summary    string `json:"summary,omitempty"`
	PayloadJSON string `json:"payloadJson"`
	CreatedAt  string `json:"createdAt"`
}

type DecisionRecord struct {
	ID             string `json:"id"`
	RunID          string `json:"runId"`
	NodeID         string `json:"nodeId,omitempty"`
	Reason         string `json:"reason"`
	Question       string `json:"question"`
	OptionsJSON    string `json:"optionsJson"`
	Status         string `json:"status"`
	SelectedOption string `json:"selectedOption,omitempty"`
	AnswerNote     string `json:"answerNote,omitempty"`
	CreatedAt      string `json:"createdAt"`
	AnsweredAt     string `json:"answeredAt,omitempty"`
}

type AuditSink interface {
	AppendAttempt(rec AttemptRecord) error
	UpdateAttemptStatus(id string, status, outputText string, gateResultsJSON string, tokens int64, errStr, finishedAt string) error
	LogEvent(rec EventLogRecord) error // idempotent on EventID (INSERT OR IGNORE)
	UpsertDecision(rec DecisionRecord) error
	ListEvents(runID string, limit int, beforeID int64) ([]EventLogRecord, error)
	ListAttempts(runID, nodeID string, limit int) ([]AttemptRecord, error)
	ListDecisions(runID string) ([]DecisionRecord, error)
	Close() error
}

type nopAudit struct{}

func (nopAudit) AppendAttempt(AttemptRecord) error { return nil }
func (nopAudit) UpdateAttemptStatus(string, string, string, string, int64, string, string) error {
	return nil
}
func (nopAudit) LogEvent(EventLogRecord) error            { return nil }
func (nopAudit) UpsertDecision(DecisionRecord) error      { return nil }
func (nopAudit) ListEvents(string, int, int64) ([]EventLogRecord, error) { return nil, nil }
func (nopAudit) ListAttempts(string, string, int) ([]AttemptRecord, error) {
	return nil, nil
}
func (nopAudit) ListDecisions(string) ([]DecisionRecord, error) { return nil, nil }
func (nopAudit) Close() error                                  { return nil }

func NopAudit() AuditSink { return nopAudit{} }

// WP-1 constructor (audit.go):
//   func NewSQLiteAuditStore(path string) (AuditSink, error)

// ---------------------------------------------------------------------------
// Drivers (WP-3)
// ---------------------------------------------------------------------------

type ResolvedSession struct {
	SessionID      string `json:"sessionId"`
	ExecutionTrack string `json:"track"` // bunny | rc
	Model          string `json:"model,omitempty"`
	WorkerID       string `json:"workerId,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	PermMode       string `json:"permMode,omitempty"`
}

type SessionTarget = ResolvedSession

type TurnBudget struct {
	MaxTurns       int   `json:"maxTurns,omitempty"`
	MaxTokens      int64 `json:"maxTokens,omitempty"`
	WallTimeoutSec int   `json:"wallTimeoutSec,omitempty"`
}

type TurnRequest struct {
	IdemKey       string      `json:"idemKey"`
	Text          string      `json:"text"`
	WorkerID      string      `json:"workerId,omitempty"`
	Delivery      string      `json:"delivery,omitempty"` // bunny default "next_turn"
	Mode          string      `json:"mode,omitempty"`     // "turns" (default) | "goal"
	GoalCondition string      `json:"goalCondition,omitempty"`
	Budget        *TurnBudget `json:"budget,omitempty"`
	TimeoutMs     int64       `json:"timeoutMs,omitempty"`
	Source        string      `json:"source,omitempty"`   // always "sdag" for node turns; "sdag" for wakes
}

type TurnReceipt struct {
	TurnID      string `json:"turnId,omitempty"`
	TurnKey     string `json:"turnKey"`
	WorkerID    string `json:"workerId,omitempty"` // resolved bunny worker id (must be persisted back by caller)
	ResolvedCwd string `json:"resolvedCwd,omitempty"` // worker worktree/cwd
	GoalID      string `json:"goalId,omitempty"`
}

type SessionInspect struct {
	TurnRunning     bool   `json:"turnRunning"`
	RunningTurnID   string `json:"runningTurnId,omitempty"`
	RunningTurnKey  string `json:"runningTurnKey,omitempty"`
	UserInterrupted bool   `json:"userInterrupted"`
	BackgroundTasks int    `json:"backgroundTasks"`
	PermMode        string `json:"permMode,omitempty"`
	Model           string `json:"model,omitempty"`
	Cwd             string `json:"cwd,omitempty"`
}

type TranscriptMessage struct {
	Role      string    `json:"role"`
	Content   string    `json:"content"`
	Timestamp time.Time `json:"timestamp"`
}

type GoalSnapshot struct {
	Found     bool   `json:"found"`
	GoalID    string `json:"goalId,omitempty"`
	Status    string `json:"status,omitempty"` // active | paused | met | failed | cleared
	PauseKind string `json:"pauseKind,omitempty"`
	Unfinished bool  `json:"unfinished"`
	Failing   string `json:"failing,omitempty"`
}

type NodeDriver interface {
	// SendTurn must be idempotent on req.IdemKey, use Source "sdag" (never "goal"), and honor WorkerID affinity for bunny.
	SendTurn(ctx context.Context, target SessionTarget, req TurnRequest) (TurnReceipt, error)
	Inspect(ctx context.Context, target SessionTarget) (SessionInspect, error)
	RecentTranscript(ctx context.Context, target SessionTarget, limit int) ([]TranscriptMessage, error)
	Interrupt(ctx context.Context, target SessionTarget, turnID, turnKey, reason string) error
	// SetGoal / GetGoal for driver="goal" nodes. GetGoal must report raw status where cleared != met.
	SetGoal(ctx context.Context, target SessionTarget, condition string, budget *TurnBudget) (goalID string, err error)
	GetGoal(ctx context.Context, target SessionTarget) (GoalSnapshot, error)
}

type RunGatesRequest struct {
	RunID     string     `json:"runId"`
	NodeID    string     `json:"nodeId"`
	Iteration int        `json:"iteration"`
	Attempt   int        `json:"attempt"`
	Cwd       string     `json:"cwd"` // resolved default cwd (node ResolvedCwd)
	Gates     []GateSpec `json:"gates"`
}

type GateRunner interface {
	// RunGates executes the pre-declared commands (never accepts arbitrary commands from tools),
	// honoring per-gate TimeoutMs, capturing tails, and returning one GateResult per input gate (same order/IDs).
	RunGates(ctx context.Context, req RunGatesRequest) []GateResult
}

type ModelCatalog interface {
	Has(alias string) bool
	List() []string
}

// WP-3 constructors:
//   func NewNodeDriver(deps DriverDeps) NodeDriver  (DriverDeps declared by WP-3 in driver.go — used only by main.go)
//   func NewGateRunner() GateRunner
//   func NewModelCatalogFromMap(providers map[string][]string) ModelCatalog

// ---------------------------------------------------------------------------
// Pure Step (WP-2) and Events/Effects
// ---------------------------------------------------------------------------

type EventType string

const (
	EventStarted            EventType = "sdag.started"
	EventRestored           EventType = "sdag.restored"
	EventReconcile          EventType = "sdag.reconcile"
	EventTurnSubmitted      EventType = "sdag.turn_submitted" // Error != "" means submit failed
	EventTurnSettled        EventType = "sdag.turn_settled"
	EventGateFinished       EventType = "sdag.gate_finished"
	EventGoalStatus         EventType = "sdag.goal_status"
	EventTimer              EventType = "sdag.timer"
	EventDecisionAnswer     EventType = "sdag.decision_answered"
	EventPause              EventType = "sdag.pause"
	EventResume             EventType = "sdag.resume"
	EventCancel             EventType = "sdag.cancel"
	EventRetryNode          EventType = "sdag.retry_node"
	EventToolAction         EventType = "sdag.tool_action"
	EventUserMessage        EventType = "sdag.user_message"
	EventSessionProvisioned EventType = "sdag.session_provisioned"
)

type ToolCall struct {
	ToolName    string         `json:"toolName"`
	ClientCallID string        `json:"clientCallId,omitempty"`
	Args        map[string]any `json:"args"`
	RunToken    string         `json:"-"` // verified by Manager/InvokeTool before calling actor
}

type Event struct {
	ID         string    `json:"id"` // unique event_id for dedup via RecentEventIDs
	Type       EventType `json:"type"`
	At         time.Time `json:"at"`

	SessionID  string `json:"sessionId,omitempty"`
	WorkerID   string `json:"workerId,omitempty"`
	TurnID     string `json:"turnId,omitempty"`
	TurnKey    string `json:"turnKey,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	Status     string `json:"status,omitempty"` // for goal status: active|paused|met|failed|cleared
	Error      string `json:"error,omitempty"`
	Tokens     int64  `json:"tokens,omitempty"`
	ModelCalls int    `json:"modelCalls,omitempty"`

	NodeID       string            `json:"nodeId,omitempty"`
	GoalID       string            `json:"goalId,omitempty"`
	Reason       string            `json:"reason,omitempty"` // TimerKind for EventTimer: retry|wake_debounce|node_timeout|wake_ack_timeout|reconcile
	Instruction  string            `json:"instruction,omitempty"`
	NodeIDs      []string          `json:"nodeIds,omitempty"` // optional explicit nodes for retry/decision routing
	DecisionID   string            `json:"decisionId,omitempty"`
	Option       string            `json:"option,omitempty"`
	Note         string            `json:"note,omitempty"`
	AnsweredBy   string            `json:"answeredBy,omitempty"`
	GateResults  []GateResult      `json:"gateResults,omitempty"`
	OutputText   string            `json:"outputText,omitempty"` // fetched by actor via RecentTranscript before posting EventTurnSettled

	// provision result
	Session *ResolvedSession `json:"session,omitempty"`
	// tool action (mutating tools routed via Step)
	Tool *ToolCall `json:"tool,omitempty"`
}

type EffectType string

const (
	EffectDeliverCoordinatorWake EffectType = "deliver_coordinator_wake"
	EffectDispatchNode           EffectType = "dispatch_node"
	EffectRunGates               EffectType = "run_gates"
	EffectInterruptNode          EffectType = "interrupt_node"
	EffectScheduleTimer          EffectType = "schedule_timer"
	EffectProvisionSession       EffectType = "provision_session"
	EffectLogEvent               EffectType = "log_event" // optional helper; actor also logs transitions itself
)

type Effect struct {
	Type EffectType `json:"type"`

	// wake
	Wake *WakeOutboxItem `json:"wake,omitempty"`

	// dispatch / interrupt
	NodeID        string `json:"nodeId,omitempty"`
	Target        SessionTarget `json:"target,omitempty"`
	TurnKey       string `json:"turnKey,omitempty"`
	Prompt        string `json:"prompt,omitempty"`
	Driver        string `json:"driver,omitempty"` // turns | goal
	GoalCondition string `json:"goalCondition,omitempty"`
	TimeoutMs     int64  `json:"timeoutMs,omitempty"`
	MaxRunTokens  int64  `json:"maxRunTokens,omitempty"`
	Reason        string `json:"reason,omitempty"`
	TurnID        string `json:"turnId,omitempty"`

	// gates
	Iteration   int          `json:"iteration,omitempty"`
	Attempt     int          `json:"attempt,omitempty"`
	GateRunSeq  int          `json:"gateRunSeq,omitempty"`
	GatesCwd    string       `json:"gatesCwd,omitempty"`
	Gates       []GateSpec   `json:"gates,omitempty"`

	// timer
	TimerKey  string `json:"timerKey,omitempty"`
	TimerKind string `json:"timerKind,omitempty"`
	DelayMs   int64  `json:"delayMs,omitempty"`

	// provision
	SpecVersion int `json:"specVersion,omitempty"`
}

type StepResult struct {
	Next    *DagRunState   `json:"next"`
	Effects []Effect       `json:"effects,omitempty"`
	Reply   map[string]any `json:"reply,omitempty"` // tool result payload when ev.Type == EventToolAction
	Err     error          `json:"-"`              // business rejection (return SDagError where useful); actor turns this into error reply without CAS
	Skip    bool           `json:"skip,omitempty"` // dedup/no-op: actor skips CAS
}

type StepFunc func(state *DagRunState, ev Event) StepResult

type FieldError struct {
	Path    string `json:"path"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type ValidateOptions struct {
	ModelExists     func(alias string) bool
	// PreResolvedModels maps nodeID ("coordinator" or node id) -> model alias actually pinned on pre-resolved sessions.
	PreResolvedModels map[string]string
}

type ValidateSpecFunc func(raw []byte, opts ValidateOptions) (*SessionDagSpec, []FieldError)

// RenderWakeFunc renders the coordinator wake markdown. It may embed the literal placeholder
// "{{RUN_TOKEN}}" — Manager replaces it with the real plaintext runToken right before delivery
// so plaintext tokens are never persisted in Store.
type RenderWakeFunc func(state *DagRunState, toolsBaseURL string) string

// Coordinator tool names (7):
const (
	ToolReadState        = "dag_read_state"
	ToolInspect          = "dag_inspect"
	ToolDispatch         = "dag_dispatch"
	ToolProposePatch     = "dag_propose_patch"
	ToolRunGate          = "dag_run_gate"
	ToolRequestDecision  = "dag_request_decision"
	ToolCheckpoint       = "dag_checkpoint"
)

// Placeholder replaced by actor with actual runToken at delivery time.
const WakeTokenPlaceholder = "{{RUN_TOKEN}}"

// TurnKey helpers:
//   Coordinator wake TurnKey: fmt.Sprintf("sdag-wake-%s-%d", runID, wakeSeq)
//   Node turn TurnKey:        fmt.Sprintf("sdag-node-%s-%s-%d-%d", runID, nodeID, iteration, attempt)

// TurnSettledEvent is the raw fan-in payload from RC / Bunny hooks (main.go fan-out).
type TurnSettledEvent struct {
	SessionID  string
	WorkerID   string
	TurnID     string
	TurnKey    string
	Source     string
	Outcome    string
	Status     string
	Error      string
	Tokens     int64
	ModelCalls int
}

// ---------------------------------------------------------------------------
// Service interface (implemented by WP-4 Manager; consumed by WP-5 HTTP/MCP/tools)
// ---------------------------------------------------------------------------

type ValidateRequest struct {
	Spec          json.RawMessage    `json:"spec"`
	ModelOverrides map[string]string `json:"modelOverrides,omitempty"`
}

type ValidateResponse struct {
	Valid            bool           `json:"valid"`
	Errors           []FieldError   `json:"errors,omitempty"`
	NormalizedPreview *SessionDagSpec `json:"normalizedPreview,omitempty"`
}

type StartRunRequest struct {
	Spec                json.RawMessage          `json:"spec"`
	Params              map[string]any           `json:"params,omitempty"`
	ModelOverrides      map[string]string        `json:"modelOverrides,omitempty"`
	ResolvedCoordinator ResolvedSession          `json:"resolvedCoordinator"`
	ResolvedNodes       map[string]ResolvedSession `json:"resolvedNodes"`
	ProvisionCallbackURL string                  `json:"provisionCallbackUrl,omitempty"`
}

type StartRunResponse struct {
	RunID                string    `json:"runId"`
	CoordinatorSessionID string    `json:"coordinatorSessionId"`
	Status               RunStatus `json:"status"`
}

type RunSummary struct {
	RunID          string    `json:"runId"`
	Name           string    `json:"name"`
	Status         RunStatus `json:"status"`
	Version        int64     `json:"version"`
	CoordinatorID  string    `json:"coordinatorSessionId"`
	OpenDecisions  int       `json:"openDecisions"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
}

type ProvisionRequest struct {
	RunID       string `json:"runId"`
	NodeID      string `json:"nodeId"`
	SpecVersion int    `json:"specVersion"`
}

type ManagerDeps struct {
	Store      Store
	Audit      AuditSink
	Driver     NodeDriver
	GateRunner GateRunner

	// StepFn is injected by main.go (sdag.Step) so WP-4 compiles standalone without WP-2 files.
	StepFn         StepFunc
	ValidateSpecFn ValidateSpecFunc
	RenderWakeFn   RenderWakeFunc

	ModelExists func(alias string) bool
	ToolsBaseURL string // e.g. http://127.0.0.1:18089/sdag-tools/
	SecretKey   []byte // used to HMAC-derive deterministic per-run plaintext runToken from runID

	ProvisionSession func(ctx context.Context, req ProvisionRequest) (ResolvedSession, error)
	Now              func() time.Time
	Logf             func(format string, args ...any)
}

type Service interface {
	ValidateSpec(ctx context.Context, req ValidateRequest) (*ValidateResponse, error)
	StartRun(ctx context.Context, req StartRunRequest) (*StartRunResponse, error)
	ListRuns(ctx context.Context, statusFilter string) ([]RunSummary, error)
	GetRun(ctx context.Context, runID string) (*DagRunState, error)
	PauseRun(ctx context.Context, runID string) (*DagRunState, error)
	ResumeRun(ctx context.Context, runID string) (*DagRunState, error)
	CancelRun(ctx context.Context, runID string) (*DagRunState, error)
	AnswerDecision(ctx context.Context, runID, decisionID, option, note, answeredBy string) (*DagRunState, error)
	RetryNode(ctx context.Context, runID, nodeID, instruction string) (*DagRunState, error)
	ListRunEvents(ctx context.Context, runID string, limit int, beforeID int64) ([]EventLogRecord, error)
	ListRunAttempts(ctx context.Context, runID, nodeID string, limit int) ([]AttemptRecord, error)
	ListRunDecisions(ctx context.Context, runID string) ([]DecisionRecord, error)
	// InvokeTool handles both coordinator dag_* tools and validates _auth.runToken + loopback caller checks.
	InvokeTool(ctx context.Context, toolName string, args map[string]any) (any, error)
}

// ValidateSpec package function (WP-2, validate.go) must have signature:
//   func ValidateSpec(raw []byte, opts ValidateOptions) (*SessionDagSpec, []FieldError)
// Step package function (WP-2, step.go) must have signature:
//   func Step(state *DagRunState, ev Event) StepResult
// RenderWake package function (WP-2, render.go) must have signature:
//   func RenderWake(state *DagRunState, toolsBaseURL string) string
// RenderNodePrompt package function (WP-2, render.go) used by Step:
//   func RenderNodePrompt(spec *SessionDagSpec, node *NodeState, all map[string]*NodeState, extra string) string
//
// WP-4 Manager public surface (must also satisfy Service):
//   func NewManager(deps ManagerDeps) (*Manager, error)
//   func (m *Manager) Start(ctx context.Context) error   // RestoreAll + background sweepers; safe to call once
//   func (m *Manager) Shutdown()
//   func (m *Manager) OnTurnSettled(ctx context.Context, ev TurnSettledEvent)
//   func (m *Manager) OnUserMessage(ctx context.Context, sessionID string)

// WP-5 constructors (http.go / mcp.go):
//   func NewHTTPHandler(svc Service) http.Handler
//       Routes both /api/sdag/* (protected outer httpauth) and /sdag-tools/{toolName}
//       (non-/api prefix: enforce loopback RemoteAddr + _auth.runToken via InvokeTool).
//       Exact /api/sdag/* paths per routes_contract.md.
//   func NewMCPHandler(svc Service) http.Handler  // JSON-RPC 2.0: initialize, tools/list, tools/call (7 dag_* tools)
