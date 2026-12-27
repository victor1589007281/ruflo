// Package dynworkflow implements Claude-compatible dynamic workflows:
// a workflow is a plain JavaScript script whose pure-literal `export const meta`
// declares phases, and whose body orchestrates subagents with agent()/parallel()/
// pipeline()/phase()/log()/budget/workflow().
//
// The script runs in an embedded goja runtime (pure Go) on a goja_nodejs
// event loop. Subagent execution is injected through Options.RunAgent, so this
// package has no dependency on pkg/agent or pkg/engine.
package dynworkflow

import (
	"context"
	"encoding/json"
	"time"

	"github.com/anthropic/claude-go/pkg/types"
)

// PhaseMeta is one phase declared in `export const meta = { phases: [...] }`.
type PhaseMeta struct {
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	Model  string `json:"model,omitempty"`
}

// Meta is the validated pure-literal `meta` object of a workflow script.
type Meta struct {
	Name        string      `json:"name"`
	Description string      `json:"description"`
	WhenToUse   string      `json:"whenToUse,omitempty"`
	Phases      []PhaseMeta `json:"phases,omitempty"`
}

// AgentOptions are the per-call options accepted by agent(prompt, opts).
// Schema is the parsed JSON Schema object (root must be object with properties).
type AgentOptions struct {
	Label     string
	Phase     string
	Model     string
	Effort    string
	Isolation string
	AgentType string
	Schema    map[string]any
	Attempt   int
	// OnEvent receives progress from the running subagent (may be nil).
	OnEvent func(AgentEvent)
}

// AgentEvent is a progress callback payload from a running subagent.
// Tokens, ToolUses and ToolResultBytes are cumulative for the current attempt;
// Usage carries the detailed billing/context breakdown for that same attempt.
type AgentEvent struct {
	Kind            string // "tool_start" | "tool_done" | "message" | "status"
	ToolName        string
	ToolSummary     string
	Tokens          int
	ToolUses        int
	ToolResultBytes int
	Usage           types.UsageStats
	AssistantMsg    string
}

// AgentResult is what Options.RunAgent returns for one attempt.
// Tokens is the cumulative billing total; Usage is the detailed breakdown.
type AgentResult struct {
	Text            string
	Tokens          int
	ToolUses        int
	ToolResultBytes int
	Usage           types.UsageStats
	// Transcript optional lines (already JSON-encoded objects) appended to
	// agent-<id>.jsonl, e.g. nested engine messages.
	Transcript [][]byte
}

// AgentFunc executes one subagent attempt. opts.OnEvent may be nil.
type AgentFunc func(ctx context.Context, prompt string, opts AgentOptions) (AgentResult, error)

// Options configures a workflow run.
type Options struct {
	Script string
	Args   any
	// ArgsSet distinguishes `args: null` from an omitted args field.
	ArgsSet bool

	RunID         string
	TaskID        string
	TranscriptDir string // empty disables artifact writing
	Cwd           string // base dir for relative scriptPath without a session cwd
	ResumeDir     string // directory of a previous run to resume from (journal.jsonl)

	// BudgetTotal is the token ceiling; <=0 means no limit (budget.total === null).
	BudgetTotal int64
	// BudgetSpentInitial is added to the runtime-managed token spend.
	BudgetSpentInitial int64

	MaxConcurrency int // 0 => min(16, max(1, NumCPU()-2))
	MaxAgents      int // 0 => 1000
	MaxItems       int // 0 => 4096

	RunAgent AgentFunc

	// OnProgress receives full state snapshots after phase/agent transitions.
	OnProgress func(Snapshot)
	// OnLog receives log() messages.
	OnLog func(string)

	// ResolveWorkflow resolves a saved workflow name to script source.
	// Used by workflow(name) and (at the tool layer) by the name input.
	ResolveWorkflow func(ctx context.Context, name string) (string, error)
	// WorkflowResolver optional filesystem base for scriptPath reads is left to callers.
}

// PhaseState is a phase's live state in a snapshot (1-based Index).
type PhaseState struct {
	Index  int    `json:"index"`
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
}

// AgentState is a subagent's live state in a snapshot.
type AgentState struct {
	ID              string
	Label           string
	PhaseIndex      int
	PhaseTitle      string
	Model           string
	State           string // queued | start | progress | done | error | stopped
	Attempt         int
	PromptPreview   string
	LastToolName    string
	LastToolSummary string
	Tokens          int
	ToolCalls       int
	ToolResultBytes int
	Usage           types.UsageStats
	QueuedAt        int64 // unix ms
	StartedAt       int64
	LastProgressAt  int64
	FinishedAt      int64
	DurationMs      int64
	ResultPreview   string
	Error           string
}

// Snapshot is the full workflow progress state at one point in time.
type Snapshot struct {
	Name                 string
	Phases               []PhaseState
	Agents               []AgentState
	CurrentPhase         int
	Summary              string
	Logs                 []string
	TotalTokens          int
	TotalToolUse         int
	TotalToolResultBytes int
	Usage                types.UsageStats
	UpdatedAt            int64 // unix ms
	Done                 bool
	Status               string // running | completed | failed | stopped
}

// Result is returned by Run.
type Result struct {
	Meta            *Meta
	RunID           string
	TaskID          string
	TranscriptDir   string
	Status          string // completed | failed | stopped
	Value           any
	RawJSON         json.RawMessage
	Error           string
	TotalTokens     int
	ToolUses        int
	ToolResultBytes int
	Usage           types.UsageStats
	AgentCount      int
	Duration        time.Duration
	Snapshot        Snapshot
	CachedAgents    int
}
