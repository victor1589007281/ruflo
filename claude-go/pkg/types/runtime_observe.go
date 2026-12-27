package types

// Runtime observation stats for the Dynamic Workflow optimizations. These are
// observation-only: they never participate in budgets, concurrency, routing or
// permissions.

// PrefixFreezeStats records the session-level frozen prompt/tool prefix and
// every epoch refresh (with an explicit reason) for one engine.
type PrefixFreezeStats struct {
	Enabled           bool           `json:"enabled"`
	Epoch             int            `json:"epoch,omitempty"`
	Refreshes         int            `json:"refreshes,omitempty"`
	ReusedTurns       int            `json:"reusedTurns,omitempty"`
	StrippedTurns     int            `json:"strippedTurns,omitempty"`
	LastRefreshReason string         `json:"lastRefreshReason,omitempty"`
	LastRefreshTurn   int            `json:"lastRefreshTurn,omitempty"`
	Reasons           map[string]int `json:"reasons,omitempty"`
	FrozenModel       string         `json:"frozenModel,omitempty"`
	FrozenSystemBytes int            `json:"frozenSystemBytes,omitempty"`
	FrozenTools       int            `json:"frozenTools,omitempty"`
	PrefixHash        string         `json:"prefixHash,omitempty"`
}

// AutoHandoffStats records whether the runtime threshold turned a turn into a
// tool-stripped handoff turn, and why.
type AutoHandoffStats struct {
	Enabled           bool   `json:"enabled"`
	Triggered         bool   `json:"triggered,omitempty"`
	Reason            string `json:"reason,omitempty"`
	ContextTokens     int    `json:"contextTokens,omitempty"`
	ToolCalls         int    `json:"toolCalls,omitempty"`
	ContextThreshold  int    `json:"contextThreshold,omitempty"`
	ToolCallThreshold int    `json:"toolCallThreshold,omitempty"`
	Turn              int    `json:"turn,omitempty"`
	Completed         bool   `json:"completed,omitempty"`
	NoticeBytes       int    `json:"noticeBytes,omitempty"`
}

// WorkingStateStats summarizes the run-local working-state ledger and its
// injection into the conversation tail.
type WorkingStateStats struct {
	Enabled          bool  `json:"enabled"`
	Entries          int   `json:"entries,omitempty"`
	ActiveEntries    int   `json:"activeEntries,omitempty"`
	ClosedEntries    int   `json:"closedEntries,omitempty"`
	OpenTodos        int   `json:"openTodos,omitempty"`
	OpenQuestions    int   `json:"openQuestions,omitempty"`
	Events           int   `json:"events,omitempty"`
	Revision         int64 `json:"revision,omitempty"`
	Injections       int   `json:"injections,omitempty"`
	FullInjections   int   `json:"fullInjections,omitempty"`
	DeltaInjections  int   `json:"deltaInjections,omitempty"`
	InjectedBytes    int   `json:"injectedBytes,omitempty"`
	CompactionResets int   `json:"compactionResets,omitempty"`
}

// RunawayStats summarizes turn-local runaway guard detections.
type RunawayStats struct {
	Enabled              bool           `json:"enabled"`
	ToolRounds           int            `json:"toolRounds,omitempty"`
	RepeatedToolStreaks  int            `json:"repeatedToolStreaks,omitempty"`
	NoProgressStreaks    int            `json:"noProgressStreaks,omitempty"`
	FinalChecks          int            `json:"finalChecks,omitempty"`
	RepeatedFinalStreaks int            `json:"repeatedFinalStreaks,omitempty"`
	Reminders            int            `json:"reminders,omitempty"`
	ReminderByKind       map[string]int `json:"reminderByKind,omitempty"`
}

// GoalContinuationStats summarizes the once-per-run goal contract and bounded
// continuation hints driven by open todos / repeated final replies.
type GoalContinuationStats struct {
	Enabled            bool   `json:"enabled"`
	KickoffInjected    bool   `json:"kickoffInjected,omitempty"`
	KickoffBytes       int    `json:"kickoffBytes,omitempty"`
	Continuations      int    `json:"continuations,omitempty"`
	ShortHints         int    `json:"shortHints,omitempty"`
	MaxContinuations   int    `json:"maxContinuations,omitempty"`
	GoalCompleted      bool   `json:"goalCompleted,omitempty"`
	RemainingOpenTodos int    `json:"remainingOpenTodos,omitempty"`
	StopReason         string `json:"stopReason,omitempty"`
}
