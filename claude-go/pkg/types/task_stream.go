package types

import "context"

// TaskUsage is the token/tool/duration usage snapshot attached to a task frame.
// TotalTokens (and the billing_* fields) are cumulative billing; the
// context_snapshot_* fields are per-response prompt context sizes and must not
// be summed into billing.
type TaskUsage struct {
	TotalTokens int   `json:"total_tokens,omitempty"`
	ToolUses    int   `json:"tool_uses,omitempty"`
	DurationMs  int64 `json:"duration_ms,omitempty"`

	APICalls                   int `json:"api_calls,omitempty"`
	BillingCacheMissTokens     int `json:"billing_cache_miss_tokens,omitempty"`
	BillingCacheHitTokens      int `json:"billing_cache_hit_tokens,omitempty"`
	BillingCacheCreationTokens int `json:"billing_cache_creation_tokens,omitempty"`
	BillingOutputTokens        int `json:"billing_output_tokens,omitempty"`
	ToolResultBytes            int `json:"tool_result_bytes,omitempty"`

	ContextSnapshotTokens     int `json:"context_snapshot_tokens,omitempty"`
	ContextSnapshotPeakTokens int `json:"context_snapshot_peak_tokens,omitempty"`
	ContextSnapshotAvgTokens  int `json:"context_snapshot_avg_tokens,omitempty"`
}

// ApplyUsageStats copies the detailed accounting fields from stats into the
// task usage frame while keeping TotalTokens as the cumulative billing total.
func (t *TaskUsage) ApplyUsageStats(stats UsageStats) {
	if t == nil {
		return
	}
	stats = NormalizeUsageStats(t.TotalTokens, stats)
	if stats.TotalTokens > 0 {
		t.TotalTokens = stats.TotalTokens
	}
	t.APICalls = stats.APICalls
	t.BillingCacheMissTokens = stats.CacheMissTokens
	t.BillingCacheHitTokens = stats.CacheHitTokens
	t.BillingCacheCreationTokens = stats.CacheCreationTokens
	t.BillingOutputTokens = stats.OutputTokens
	t.ContextSnapshotTokens = stats.ContextSnapshotTokens
	t.ContextSnapshotPeakTokens = stats.ContextSnapshotPeakTokens
	t.ContextSnapshotAvgTokens = stats.ContextSnapshotAvgTokens
}

// TaskStreamEvent carries the Claude-compatible dynamic-workflow task payload:
// task_started / task_progress (workflow_progress) / task_notification.
// Field names mirror the canonical RC wire contract (snake_case).
type TaskStreamEvent struct {
	TaskID           string           `json:"task_id"`
	Description      string           `json:"description,omitempty"`
	TaskType         string           `json:"task_type,omitempty"`
	WorkflowName     string           `json:"workflow_name,omitempty"`
	Prompt           string           `json:"prompt,omitempty"` // full script (task_started)
	Status           string           `json:"status,omitempty"` // task_notification
	Summary          string           `json:"summary,omitempty"`
	Usage            *TaskUsage       `json:"usage,omitempty"`
	WorkflowProgress []map[string]any `json:"workflow_progress,omitempty"`
	OutputFile       string           `json:"output_file,omitempty"`
	TranscriptDir    string           `json:"transcript_dir,omitempty"`
	RunID            string           `json:"run_id,omitempty"`
	ToolUseID        string           `json:"tool_use_id,omitempty"`
	SubagentType     string           `json:"subagent_type,omitempty"`
	SpawnDepth       int              `json:"spawn_depth,omitempty"`
	IsBackgrounded   bool             `json:"is_backgrounded,omitempty"`
}

// StreamEmitter consumes engine stream events (e.g. the RC SSE emitter).
type StreamEmitter func(StreamEvent)

type streamEmitterKey struct{}

// WithStreamEmitter attaches a per-run stream emitter to ctx.
func WithStreamEmitter(ctx context.Context, emit StreamEmitter) context.Context {
	if ctx == nil || emit == nil {
		return ctx
	}
	return context.WithValue(ctx, streamEmitterKey{}, emit)
}

// StreamEmitterFromContext returns the per-run stream emitter attached to ctx.
func StreamEmitterFromContext(ctx context.Context) StreamEmitter {
	if ctx == nil {
		return nil
	}
	emit, _ := ctx.Value(streamEmitterKey{}).(StreamEmitter)
	return emit
}
