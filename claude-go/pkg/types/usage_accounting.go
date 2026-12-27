package types

// UsageStats separates two accounting views that must never be mixed:
//
//   - Billing (billing_*): the cumulative sum of every API call's usage. This is
//     what money is spent on and what budget/observability totals use.
//   - Context snapshot (context_snapshot_*): the prompt context size of a single
//     response (cache miss + cache hit + cache creation of that call). It is a
//     point-in-time size, NOT a cost and must never be summed into billing.
//
// The native Claude dynamic workflow progress payload used a per-response
// context snapshot as if it were cumulative usage (under-reporting by ~179x in
// one observed window). Keeping both views explicit here prevents that class of
// bug: TotalTokens is always cumulative billing; ContextSnapshot* is always
// per-call context.
type UsageStats struct {
	// Billing: cumulative over all API calls; cache-hit maps to
	// CacheReadInputTokens, cache-miss is uncached InputTokens.
	CacheMissTokens     int `json:"billing_cache_miss_tokens,omitempty"`
	CacheHitTokens      int `json:"billing_cache_hit_tokens,omitempty"`
	CacheCreationTokens int `json:"billing_cache_creation_tokens,omitempty"`
	OutputTokens        int `json:"billing_output_tokens,omitempty"`
	TotalTokens         int `json:"billing_total_tokens,omitempty"`
	APICalls            int `json:"api_calls,omitempty"`

	// Context snapshot: input context size of one API response. Never billing.
	ContextSnapshotTokens     int   `json:"context_snapshot_tokens,omitempty"`      // latest call
	ContextSnapshotPeakTokens int   `json:"context_snapshot_peak_tokens,omitempty"` // max over calls
	ContextSnapshotAvgTokens  int   `json:"context_snapshot_avg_tokens,omitempty"`  // sum / calls
	ContextSnapshotSumTokens  int64 `json:"context_snapshot_sum_tokens,omitempty"`  // exact merge accumulator
}

// AddCall records one API response's usage. Callers must de-duplicate by
// message id (or equivalent request identity) before calling this.
func (u *UsageStats) AddCall(usage *Usage) {
	if u == nil || usage == nil {
		return
	}
	miss := usage.InputTokens
	hit := usage.CacheReadInputTokens
	creation := usage.CacheCreationInputTokens
	out := usage.OutputTokens

	u.CacheMissTokens += miss
	u.CacheHitTokens += hit
	u.CacheCreationTokens += creation
	u.OutputTokens += out
	u.TotalTokens += miss + hit + creation + out

	ctx := miss + hit + creation
	u.APICalls++
	u.ContextSnapshotTokens = ctx
	if ctx > u.ContextSnapshotPeakTokens {
		u.ContextSnapshotPeakTokens = ctx
	}
	u.ContextSnapshotSumTokens += int64(ctx)
	u.ContextSnapshotAvgTokens = int(u.ContextSnapshotSumTokens / int64(u.APICalls))
}

// Add merges other into u. Billing fields are summed; context snapshot keeps
// the latest call from other, the global peak, and a call-weighted average.
func (u *UsageStats) Add(other UsageStats) {
	if u == nil {
		return
	}
	u.CacheMissTokens += other.CacheMissTokens
	u.CacheHitTokens += other.CacheHitTokens
	u.CacheCreationTokens += other.CacheCreationTokens
	u.OutputTokens += other.OutputTokens
	u.TotalTokens += other.TotalTokens
	u.APICalls += other.APICalls

	u.ContextSnapshotSumTokens += other.ContextSnapshotSumTokens
	if other.ContextSnapshotTokens > 0 {
		u.ContextSnapshotTokens = other.ContextSnapshotTokens
	}
	if other.ContextSnapshotPeakTokens > u.ContextSnapshotPeakTokens {
		u.ContextSnapshotPeakTokens = other.ContextSnapshotPeakTokens
	}
	if u.APICalls > 0 {
		u.ContextSnapshotAvgTokens = int(u.ContextSnapshotSumTokens / int64(u.APICalls))
	} else if other.ContextSnapshotAvgTokens > 0 {
		u.ContextSnapshotAvgTokens = other.ContextSnapshotAvgTokens
	}
}

// NormalizeUsageStats fills in legacy/partial payloads that only carried a
// single total token number (older AgentResult/AgentEvent producers).
func NormalizeUsageStats(fallbackTotal int, u UsageStats) UsageStats {
	if u.TotalTokens == 0 {
		if sum := u.CacheMissTokens + u.CacheHitTokens + u.CacheCreationTokens + u.OutputTokens; sum > 0 {
			u.TotalTokens = sum
		} else if fallbackTotal > 0 {
			u.TotalTokens = fallbackTotal
		}
	}
	return u
}

// CacheHitRate returns cache-hit tokens / total input tokens (0 when no input).
// Convenience for observability; not serialized so it is never double-accounted.
func (u UsageStats) CacheHitRate() float64 {
	denom := u.CacheMissTokens + u.CacheHitTokens + u.CacheCreationTokens
	if denom <= 0 {
		return 0
	}
	return float64(u.CacheHitTokens) / float64(denom)
}
