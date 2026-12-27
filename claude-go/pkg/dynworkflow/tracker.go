package dynworkflow

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/types"
)

const (
	maxPreviewPrompt = 600
	maxPreviewResult = 1200
	maxPreviewError  = 600
	maxPreviewTool   = 400
	maxLogsKept      = 200
	maxLogChars      = 2000
)

type agentRec struct {
	id              string
	label           string
	phaseIndex      int
	phaseTitle      string
	model           string
	state           string
	attempt         int
	promptPreview   string
	lastToolName    string
	lastToolSummary string
	tokens          int
	toolCalls       int
	toolResultBytes int
	usage           types.UsageStats
	queuedAt        int64
	startedAt       int64
	lastProgressAt  int64
	finishedAt      int64
	durationMs      int64
	resultPreview   string
	errorText       string
}

type tracker struct {
	mu                   sync.Mutex
	name                 string
	phases               []PhaseState
	agents               []*agentRec
	byID                 map[string]*agentRec
	currentPhase         int
	logs                 []string
	status               string
	done                 bool
	updatedAt            int64
	extraToolUse         int
	extraToolResultBytes int
	extraUsage           types.UsageStats
	shared               *sharedRun
}

func nowMs() int64 { return time.Now().UnixMilli() }

func clipText(s string, max int) string {
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

func newTracker(meta *Meta, shared *sharedRun) *tracker {
	t := &tracker{
		name:      meta.Name,
		byID:      make(map[string]*agentRec),
		status:    "running",
		updatedAt: nowMs(),
		shared:    shared,
	}
	for i, p := range meta.Phases {
		t.phases = append(t.phases, PhaseState{Index: i + 1, Title: p.Title, Detail: p.Detail})
	}
	return t
}

func (t *tracker) addPhaseLocked(title string) (int, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return 0, fmt.Errorf("phase title must be a non-empty string")
	}
	for _, p := range t.phases {
		if p.Title == title {
			return p.Index, nil
		}
	}
	if len(t.phases) >= MaxPhases {
		return 0, fmt.Errorf("too many workflow phases (max %d)", MaxPhases)
	}
	idx := len(t.phases) + 1
	t.phases = append(t.phases, PhaseState{Index: idx, Title: title})
	t.updatedAt = nowMs()
	return idx, nil
}

func (t *tracker) addPhase(title string) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.addPhaseLocked(title)
}

func (t *tracker) setCurrentPhaseByTitle(title string) error {
	title = strings.TrimSpace(title)
	if title == "" {
		return fmt.Errorf("phase() expects a non-empty title string")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	idx, err := t.addPhaseLocked(title)
	if err != nil {
		return err
	}
	t.currentPhase = idx
	t.updatedAt = nowMs()
	return nil
}

func (t *tracker) currentPhaseInfo() (int, string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.currentPhase <= 0 {
		return 0, ""
	}
	for _, p := range t.phases {
		if p.Index == t.currentPhase {
			return p.Index, p.Title
		}
	}
	return 0, ""
}

func (t *tracker) resolveAgentPhase(optPhase string) (int, string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	optPhase = strings.TrimSpace(optPhase)
	if optPhase != "" {
		idx, err := t.addPhaseLocked(optPhase)
		if err != nil {
			return 0, "", err
		}
		for _, p := range t.phases {
			if p.Index == idx {
				return idx, p.Title, nil
			}
		}
		return idx, optPhase, nil
	}
	if t.currentPhase > 0 {
		for _, p := range t.phases {
			if p.Index == t.currentPhase {
				return p.Index, p.Title, nil
			}
		}
	}
	return 0, "", nil
}

func (t *tracker) addAgent(rec *agentRec) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.agents = append(t.agents, rec)
	t.byID[rec.id] = rec
	t.updatedAt = nowMs()
}

func (t *tracker) getAgent(id string) *agentRec {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.byID[id]
}

func (t *tracker) startAgent(id string, ts int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec := t.byID[id]
	if rec == nil {
		return
	}
	if rec.state == "queued" {
		rec.state = "start"
	}
	rec.startedAt = ts
	rec.lastProgressAt = ts
	t.updatedAt = ts
}

func (t *tracker) setAttempt(id string, attempt int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if rec := t.byID[id]; rec != nil {
		rec.attempt = attempt
		t.updatedAt = nowMs()
	}
}

func (t *tracker) addTokenDeltaLocked(delta int) {
	if delta > 0 && t.shared != nil {
		t.shared.tokens.Add(int64(delta))
	}
}

// totalsBase is the cumulative accounting of all finished attempts for one
// agent. A running attempt reports attempt-local cumulative counters; adding
// them to this base distinguishes retries instead of double-counting them.
type totalsBase struct {
	Usage           types.UsageStats
	ToolUses        int
	ToolResultBytes int
}

func updateAgentTotalsLocked(rec *agentRec, base totalsBase, tokens, toolUses, toolResultBytes int, usage types.UsageStats, toolStart bool, shared *sharedRun) {
	oldTotal := rec.usage.TotalTokens
	cand := base.Usage
	cand.Add(types.NormalizeUsageStats(tokens, usage))
	// Events/results within one attempt are monotonic; accept a candidate that
	// advances billing totals (or adds call detail at the same total) and ignore
	// stale out-of-order events.
	if cand.TotalTokens > rec.usage.TotalTokens ||
		(cand.TotalTokens == rec.usage.TotalTokens && cand.APICalls >= rec.usage.APICalls) {
		if cand.TotalTokens > 0 || cand.APICalls > 0 {
			rec.usage = cand
			rec.tokens = cand.TotalTokens
		}
	}
	if delta := rec.usage.TotalTokens - oldTotal; delta > 0 && shared != nil {
		shared.tokens.Add(int64(delta))
	}
	if toolStart && toolUses <= 0 {
		if rec.toolCalls < base.ToolUses+1 {
			rec.toolCalls = base.ToolUses + 1
		}
	} else {
		candTools := base.ToolUses + toolUses
		if candTools > rec.toolCalls {
			rec.toolCalls = candTools
		}
	}
	if candBytes := base.ToolResultBytes + toolResultBytes; candBytes > rec.toolResultBytes {
		rec.toolResultBytes = candBytes
	}
}

func (t *tracker) applyEvent(id string, base totalsBase, ev AgentEvent) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec := t.byID[id]
	if rec == nil {
		return
	}
	ts := nowMs()
	if rec.state == "queued" || rec.state == "start" {
		rec.state = "progress"
	}
	rec.lastProgressAt = ts
	if ev.ToolName != "" {
		rec.lastToolName = ev.ToolName
	}
	if ev.ToolSummary != "" {
		rec.lastToolSummary = clipText(ev.ToolSummary, maxPreviewTool)
	}
	updateAgentTotalsLocked(rec, base, ev.Tokens, ev.ToolUses, ev.ToolResultBytes, ev.Usage, ev.Kind == "tool_start", t.shared)
	t.updatedAt = ts
}

func (t *tracker) syncResultTotals(id string, base totalsBase, tokens, toolUses, toolResultBytes int, usage types.UsageStats) totalsBase {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec := t.byID[id]
	if rec == nil {
		return base
	}
	updateAgentTotalsLocked(rec, base, tokens, toolUses, toolResultBytes, usage, false, t.shared)
	rec.lastProgressAt = nowMs()
	t.updatedAt = rec.lastProgressAt
	return totalsBase{Usage: rec.usage, ToolUses: rec.toolCalls, ToolResultBytes: rec.toolResultBytes}
}

func (t *tracker) finishDone(id string, ts int64, resultPreview string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec := t.byID[id]
	if rec == nil {
		return
	}
	if rec.state == "stopped" {
		return
	}
	rec.state = "done"
	rec.finishedAt = ts
	if rec.startedAt > 0 && ts >= rec.startedAt {
		rec.durationMs = ts - rec.startedAt
	}
	rec.resultPreview = clipText(resultPreview, maxPreviewResult)
	rec.errorText = ""
	t.updatedAt = ts
}

func (t *tracker) finishError(id string, ts int64, errText string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec := t.byID[id]
	if rec == nil {
		return
	}
	if rec.state == "stopped" {
		return
	}
	rec.state = "error"
	rec.finishedAt = ts
	if rec.startedAt > 0 && ts >= rec.startedAt {
		rec.durationMs = ts - rec.startedAt
	}
	rec.errorText = clipText(errText, maxPreviewError)
	rec.lastProgressAt = ts
	t.updatedAt = ts
}

// stopAgent marks a non-terminal agent as stopped; it returns true if the
// agent was still active (and not already terminal).
func (t *tracker) stopAgent(id string, ts int64, reason string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec := t.byID[id]
	if rec == nil {
		return false
	}
	switch rec.state {
	case "done", "error", "stopped":
		return false
	}
	rec.state = "stopped"
	rec.finishedAt = ts
	if rec.startedAt > 0 && ts >= rec.startedAt {
		rec.durationMs = ts - rec.startedAt
	}
	if reason != "" {
		rec.errorText = clipText(reason, maxPreviewError)
	}
	t.updatedAt = ts
	return true
}

// finishAllActive marks any non-terminal agents stopped (cancel path).
func (t *tracker) finishAllActive(ts int64, reason string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, rec := range t.agents {
		switch rec.state {
		case "done", "error", "stopped":
			continue
		}
		rec.state = "stopped"
		rec.finishedAt = ts
		if rec.startedAt > 0 && ts >= rec.startedAt {
			rec.durationMs = ts - rec.startedAt
		}
		if reason != "" {
			rec.errorText = clipText(reason, maxPreviewError)
		}
		n++
	}
	t.updatedAt = ts
	return n
}

func (t *tracker) tokensOf(id string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if rec := t.byID[id]; rec != nil {
		return rec.usage.TotalTokens
	}
	return 0
}

func (t *tracker) usageOf(id string) types.UsageStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	if rec := t.byID[id]; rec != nil {
		return rec.usage
	}
	return types.UsageStats{}
}

func (t *tracker) toolCallsOf(id string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if rec := t.byID[id]; rec != nil {
		return rec.toolCalls
	}
	return 0
}

func (t *tracker) toolResultBytesOf(id string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if rec := t.byID[id]; rec != nil {
		return rec.toolResultBytes
	}
	return 0
}

func (t *tracker) addChildTotals(tokens, toolUses, toolResultBytes int, usage types.UsageStats) {
	t.mu.Lock()
	defer t.mu.Unlock()
	usage = types.NormalizeUsageStats(tokens, usage)
	if usage.TotalTokens > 0 {
		t.extraUsage.Add(usage)
	}
	if toolUses > 0 {
		t.extraToolUse += toolUses
	}
	if toolResultBytes > 0 {
		t.extraToolResultBytes += toolResultBytes
	}
	t.updatedAt = nowMs()
}

func (t *tracker) addLog(msg string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	msg = clipText(strings.TrimSpace(msg), maxLogChars)
	if len(t.logs) >= maxLogsKept {
		copy(t.logs, t.logs[len(t.logs)-maxLogsKept+1:])
		t.logs = t.logs[:maxLogsKept-1]
	}
	t.logs = append(t.logs, msg)
	t.updatedAt = nowMs()
}

func (t *tracker) setDone(status string) Snapshot {
	t.mu.Lock()
	t.done = true
	t.status = status
	t.updatedAt = nowMs()
	t.mu.Unlock()
	return t.snapshot()
}

func (t *tracker) snapshot() Snapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	snap := Snapshot{
		Name:         t.name,
		Phases:       append([]PhaseState(nil), t.phases...),
		CurrentPhase: t.currentPhase,
		Logs:         append([]string(nil), t.logs...),
		UpdatedAt:    t.updatedAt,
		Done:         t.done,
		Status:       t.status,
	}
	totalUsage := t.extraUsage
	totalTools := t.extraToolUse
	totalToolResultBytes := t.extraToolResultBytes
	snap.Agents = make([]AgentState, 0, len(t.agents))
	for _, rec := range t.agents {
		totalUsage.Add(rec.usage)
		totalTools += rec.toolCalls
		totalToolResultBytes += rec.toolResultBytes
		snap.Agents = append(snap.Agents, AgentState{
			ID:              rec.id,
			Label:           rec.label,
			PhaseIndex:      rec.phaseIndex,
			PhaseTitle:      rec.phaseTitle,
			Model:           rec.model,
			State:           rec.state,
			Attempt:         rec.attempt,
			PromptPreview:   rec.promptPreview,
			LastToolName:    rec.lastToolName,
			LastToolSummary: rec.lastToolSummary,
			Tokens:          rec.usage.TotalTokens,
			ToolCalls:       rec.toolCalls,
			ToolResultBytes: rec.toolResultBytes,
			Usage:           rec.usage,
			QueuedAt:        rec.queuedAt,
			StartedAt:       rec.startedAt,
			LastProgressAt:  rec.lastProgressAt,
			FinishedAt:      rec.finishedAt,
			DurationMs:      rec.durationMs,
			ResultPreview:   rec.resultPreview,
			Error:           rec.errorText,
		})
	}
	snap.TotalTokens = totalUsage.TotalTokens
	snap.TotalToolUse = totalTools
	snap.TotalToolResultBytes = totalToolResultBytes
	snap.Usage = totalUsage
	if n := len(t.logs); n > 0 {
		snap.Summary = clipText(t.logs[n-1], 400)
	} else if t.currentPhase > 0 {
		for _, p := range t.phases {
			if p.Index == t.currentPhase {
				snap.Summary = "Phase: " + p.Title
				break
			}
		}
	}
	if snap.Summary == "" {
		snap.Summary = t.name
	}
	return snap
}
