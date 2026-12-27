package agent

import (
	"sync"

	"github.com/anthropic/claude-go/pkg/types"
)

// workflowRuntimeStats aggregates Dynamic Workflow runtime observation across
// all subagents of one workflow run. It is observation-only and never feeds
// back into budgets, concurrency or model routing.
type workflowRuntimeStats struct {
	mu               sync.Mutex
	prefixFreeze     workflowPrefixFreezeStats
	autoHandoffs     workflowAutoHandoffStats
	workingState     workflowWorkingStateStats
	runawayGuard     workflowRunawayStats
	goalContinuation workflowGoalContinuationStats
}

type workflowPrefixFreezeStats struct {
	Enabled           bool           `json:"enabled"`
	Agents            int            `json:"agents,omitempty"`
	Epochs            int            `json:"epochs,omitempty"`
	Refreshes         int            `json:"refreshes,omitempty"`
	ReusedTurns       int            `json:"reusedTurns,omitempty"`
	StrippedTurns     int            `json:"strippedTurns,omitempty"`
	LastRefreshReason string         `json:"lastRefreshReason,omitempty"`
	Reasons           map[string]int `json:"reasons,omitempty"`
}

type workflowAutoHandoffStats struct {
	Enabled           bool           `json:"enabled"`
	Agents            int            `json:"agents,omitempty"`
	Triggered         int            `json:"triggered,omitempty"`
	Completed         int            `json:"completed,omitempty"`
	Reasons           map[string]int `json:"reasons,omitempty"`
	LastReason        string         `json:"lastReason,omitempty"`
	MaxContextTokens  int            `json:"maxContextTokens,omitempty"`
	MaxToolCalls      int            `json:"maxToolCalls,omitempty"`
	ContextThreshold  int            `json:"contextThreshold,omitempty"`
	ToolCallThreshold int            `json:"toolCallThreshold,omitempty"`
}

type workflowWorkingStateStats struct {
	Enabled          bool `json:"enabled"`
	Agents           int  `json:"agents,omitempty"`
	Entries          int  `json:"entries,omitempty"`
	ActiveEntries    int  `json:"activeEntries,omitempty"`
	ClosedEntries    int  `json:"closedEntries,omitempty"`
	OpenTodos        int  `json:"openTodos,omitempty"`
	OpenQuestions    int  `json:"openQuestions,omitempty"`
	Events           int  `json:"events,omitempty"`
	Injections       int  `json:"injections,omitempty"`
	FullInjections   int  `json:"fullInjections,omitempty"`
	DeltaInjections  int  `json:"deltaInjections,omitempty"`
	InjectedBytes    int  `json:"injectedBytes,omitempty"`
	CompactionResets int  `json:"compactionResets,omitempty"`
}

type workflowRunawayStats struct {
	Enabled              bool           `json:"enabled"`
	Agents               int            `json:"agents,omitempty"`
	ToolRounds           int            `json:"toolRounds,omitempty"`
	RepeatedToolStreaks  int            `json:"repeatedToolStreaks,omitempty"`
	NoProgressStreaks    int            `json:"noProgressStreaks,omitempty"`
	FinalChecks          int            `json:"finalChecks,omitempty"`
	RepeatedFinalStreaks int            `json:"repeatedFinalStreaks,omitempty"`
	Reminders            int            `json:"reminders,omitempty"`
	ReminderByKind       map[string]int `json:"reminderByKind,omitempty"`
}

type workflowGoalContinuationStats struct {
	Enabled            bool           `json:"enabled"`
	Agents             int            `json:"agents,omitempty"`
	KickoffInjections  int            `json:"kickoffInjections,omitempty"`
	KickoffBytes       int            `json:"kickoffBytes,omitempty"`
	Continuations      int            `json:"continuations,omitempty"`
	ShortHints         int            `json:"shortHints,omitempty"`
	GoalCompleted      int            `json:"goalCompleted,omitempty"`
	RemainingOpenTodos int            `json:"remainingOpenTodos,omitempty"`
	StopReasons        map[string]int `json:"stopReasons,omitempty"`
	MaxContinuations   int            `json:"maxContinuations,omitempty"`
}

type workflowRuntimeSnapshot struct {
	PrefixFreeze     workflowPrefixFreezeStats     `json:"prefixFreeze"`
	AutoHandoffs     workflowAutoHandoffStats      `json:"autoHandoffs"`
	WorkingState     workflowWorkingStateStats     `json:"workingState"`
	RunawayGuard     workflowRunawayStats          `json:"runawayGuard"`
	GoalContinuation workflowGoalContinuationStats `json:"goalContinuation"`
}

func cloneCountMap(in map[string]int) map[string]int {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]int, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// AddResult folds one subagent's runtime stats into the workflow aggregate.
func (r *workflowRuntimeStats) AddResult(res NestedStreamResult) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if st := res.PrefixFreeze; st.Enabled {
		dst := &r.prefixFreeze
		dst.Enabled = true
		dst.Agents++
		dst.Epochs += st.Epoch
		dst.Refreshes += st.Refreshes
		dst.ReusedTurns += st.ReusedTurns
		dst.StrippedTurns += st.StrippedTurns
		if st.LastRefreshReason != "" {
			dst.LastRefreshReason = st.LastRefreshReason
		}
		if dst.Reasons == nil && len(st.Reasons) > 0 {
			dst.Reasons = make(map[string]int, len(st.Reasons))
		}
		for k, v := range st.Reasons {
			dst.Reasons[k] += v
		}
	}
	if st := res.AutoHandoff; st.Enabled {
		dst := &r.autoHandoffs
		dst.Enabled = true
		dst.Agents++
		if st.Triggered {
			dst.Triggered++
			dst.LastReason = st.Reason
			if dst.Reasons == nil {
				dst.Reasons = make(map[string]int)
			}
			dst.Reasons[st.Reason]++
		}
		if st.Completed {
			dst.Completed++
		}
		if st.ContextTokens > dst.MaxContextTokens {
			dst.MaxContextTokens = st.ContextTokens
		}
		if st.ToolCalls > dst.MaxToolCalls {
			dst.MaxToolCalls = st.ToolCalls
		}
		if st.ContextThreshold > 0 {
			dst.ContextThreshold = st.ContextThreshold
		}
		if st.ToolCallThreshold > 0 {
			dst.ToolCallThreshold = st.ToolCallThreshold
		}
	}
	if st := res.WorkingState; st.Enabled {
		dst := &r.workingState
		dst.Enabled = true
		dst.Agents++
		dst.Entries += st.Entries
		dst.ActiveEntries += st.ActiveEntries
		dst.ClosedEntries += st.ClosedEntries
		dst.OpenTodos += st.OpenTodos
		dst.OpenQuestions += st.OpenQuestions
		dst.Events += st.Events
		dst.Injections += st.Injections
		dst.FullInjections += st.FullInjections
		dst.DeltaInjections += st.DeltaInjections
		dst.InjectedBytes += st.InjectedBytes
		dst.CompactionResets += st.CompactionResets
	}
	if st := res.Runaway; st.Enabled {
		dst := &r.runawayGuard
		dst.Enabled = true
		dst.Agents++
		dst.ToolRounds += st.ToolRounds
		dst.RepeatedToolStreaks += st.RepeatedToolStreaks
		dst.NoProgressStreaks += st.NoProgressStreaks
		dst.FinalChecks += st.FinalChecks
		dst.RepeatedFinalStreaks += st.RepeatedFinalStreaks
		dst.Reminders += st.Reminders
		if dst.ReminderByKind == nil && len(st.ReminderByKind) > 0 {
			dst.ReminderByKind = make(map[string]int, len(st.ReminderByKind))
		}
		for k, v := range st.ReminderByKind {
			dst.ReminderByKind[k] += v
		}
	}
	if st := res.GoalContinuation; st.Enabled {
		dst := &r.goalContinuation
		dst.Enabled = true
		dst.Agents++
		if st.KickoffInjected {
			dst.KickoffInjections++
		}
		dst.KickoffBytes += st.KickoffBytes
		dst.Continuations += st.Continuations
		dst.ShortHints += st.ShortHints
		if st.GoalCompleted {
			dst.GoalCompleted++
		}
		dst.RemainingOpenTodos += st.RemainingOpenTodos
		if st.StopReason != "" {
			if dst.StopReasons == nil {
				dst.StopReasons = make(map[string]int)
			}
			dst.StopReasons[st.StopReason]++
		}
		if st.MaxContinuations > dst.MaxContinuations {
			dst.MaxContinuations = st.MaxContinuations
		}
	}
}

// Snapshot returns a copy safe to marshal after all agents finish.
func (r *workflowRuntimeStats) Snapshot() workflowRuntimeSnapshot {
	if r == nil {
		return workflowRuntimeSnapshot{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := workflowRuntimeSnapshot{
		PrefixFreeze:     r.prefixFreeze,
		AutoHandoffs:     r.autoHandoffs,
		WorkingState:     r.workingState,
		RunawayGuard:     r.runawayGuard,
		GoalContinuation: r.goalContinuation,
	}
	out.PrefixFreeze.Reasons = cloneCountMap(r.prefixFreeze.Reasons)
	out.AutoHandoffs.Reasons = cloneCountMap(r.autoHandoffs.Reasons)
	out.RunawayGuard.ReminderByKind = cloneCountMap(r.runawayGuard.ReminderByKind)
	out.GoalContinuation.StopReasons = cloneCountMap(r.goalContinuation.StopReasons)
	return out
}

// Unused import guard for types when the file is trimmed in isolation.
var _ = types.PrefixFreezeStats{}
