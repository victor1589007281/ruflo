package engine

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/engine/internal_hook"
	"github.com/anthropic/claude-go/pkg/runaway"
	"github.com/anthropic/claude-go/pkg/types"
	"github.com/anthropic/claude-go/pkg/workstate"
)

const (
	defaultAutoHandoffContextTokens = 70000
	defaultAutoHandoffToolCalls     = 60
	defaultGoalContinuationMax      = 2
)

// workingStateCounters tracks injection activity (observation only).
type workingStateCounters struct {
	injections       int
	fullInjections   int
	deltaInjections  int
	injectedBytes    int
	compactionResets int
}

// autoHandoffThresholds resolves the runtime thresholds. 0 means default; a
// negative value disables that dimension.
func (e *QueryEngine) autoHandoffThresholds() (contextTokens, toolCalls int) {
	contextTokens = defaultAutoHandoffContextTokens
	toolCalls = defaultAutoHandoffToolCalls
	if e != nil && e.Config != nil {
		if e.Config.AutoHandoffContextTokens > 0 {
			contextTokens = e.Config.AutoHandoffContextTokens
		} else if e.Config.AutoHandoffContextTokens < 0 {
			contextTokens = 0
		}
		if e.Config.AutoHandoffToolCalls > 0 {
			toolCalls = e.Config.AutoHandoffToolCalls
		} else if e.Config.AutoHandoffToolCalls < 0 {
			toolCalls = 0
		}
	}
	return contextTokens, toolCalls
}

func (e *QueryEngine) goalContinuationMax() int {
	if e != nil && e.Config != nil && e.Config.GoalContinuationMax > 0 {
		return e.Config.GoalContinuationMax
	}
	return defaultGoalContinuationMax
}

// workingStateLedger returns the engine's ledger, creating it lazily.
func (e *QueryEngine) workingStateLedger() *workstate.Ledger {
	if e == nil {
		return nil
	}
	e.obsMu.Lock()
	defer e.obsMu.Unlock()
	if e.workLedger == nil {
		e.workLedger = workstate.New()
	}
	return e.workLedger
}

func (e *QueryEngine) noteWorkingStateInjection(full bool, bytes int) {
	if e == nil {
		return
	}
	e.obsMu.Lock()
	e.wsCounters.injections++
	if full {
		e.wsCounters.fullInjections++
	} else {
		e.wsCounters.deltaInjections++
	}
	e.wsCounters.injectedBytes += bytes
	e.obsMu.Unlock()
}

func (e *QueryEngine) noteWorkingStateCompactionReset() {
	if e == nil {
		return
	}
	e.obsMu.Lock()
	e.wsCounters.compactionResets++
	e.obsMu.Unlock()
}

func (e *QueryEngine) publishAutoHandoff(st types.AutoHandoffStats) {
	if e == nil {
		return
	}
	e.obsMu.Lock()
	e.autoHandoffStats = st
	e.obsMu.Unlock()
}

func (e *QueryEngine) publishRunaway(st types.RunawayStats) {
	if e == nil {
		return
	}
	e.obsMu.Lock()
	e.runawayStats = st
	e.obsMu.Unlock()
}

func (e *QueryEngine) publishGoal(st types.GoalContinuationStats) {
	if e == nil {
		return
	}
	e.obsMu.Lock()
	e.goalStats = st
	e.obsMu.Unlock()
}

// AutoHandoffStats returns the last run's auto-handoff observation.
func (e *QueryEngine) AutoHandoffStats() types.AutoHandoffStats {
	if e == nil {
		return types.AutoHandoffStats{}
	}
	e.obsMu.Lock()
	defer e.obsMu.Unlock()
	st := e.autoHandoffStats
	if e.Config != nil {
		st.Enabled = e.Config.AutoHandoff
	}
	return st
}

// RunawayStats returns the last run's runaway guard observation.
func (e *QueryEngine) RunawayStats() types.RunawayStats {
	if e == nil {
		return types.RunawayStats{}
	}
	e.obsMu.Lock()
	defer e.obsMu.Unlock()
	st := e.runawayStats
	if e.Config != nil {
		st.Enabled = e.Config.RunawayGuard
	}
	if len(e.runawayStats.ReminderByKind) > 0 {
		st.ReminderByKind = make(map[string]int, len(e.runawayStats.ReminderByKind))
		for k, v := range e.runawayStats.ReminderByKind {
			st.ReminderByKind[k] = v
		}
	}
	return st
}

// WorkingStateStats returns ledger counts plus injection observation.
func (e *QueryEngine) WorkingStateStats() types.WorkingStateStats {
	if e == nil {
		return types.WorkingStateStats{}
	}
	e.obsMu.Lock()
	led := e.workLedger
	c := e.wsCounters
	enabled := e.Config != nil && e.Config.WorkingState
	e.obsMu.Unlock()
	st := types.WorkingStateStats{
		Enabled:          enabled,
		Injections:       c.injections,
		FullInjections:   c.fullInjections,
		DeltaInjections:  c.deltaInjections,
		InjectedBytes:    c.injectedBytes,
		CompactionResets: c.compactionResets,
	}
	if led != nil {
		ls := led.Stats()
		st.Entries = ls.Entries
		st.ActiveEntries = ls.ActiveEntries
		st.ClosedEntries = ls.ClosedEntries
		st.OpenTodos = ls.OpenTodos
		st.OpenQuestions = ls.OpenQuestions
		st.Events = ls.Events
		st.Revision = ls.Revision
	}
	return st
}

// GoalContinuationStats returns the last run's goal-continuation observation.
func (e *QueryEngine) GoalContinuationStats() types.GoalContinuationStats {
	if e == nil {
		return types.GoalContinuationStats{}
	}
	e.obsMu.Lock()
	defer e.obsMu.Unlock()
	st := e.goalStats
	if e.Config != nil {
		st.Enabled = e.Config.GoalContinuation
	}
	return st
}

func observeRunawayStats(enabled bool, st runaway.Stats) types.RunawayStats {
	out := types.RunawayStats{
		Enabled:              enabled,
		ToolRounds:           st.ToolRounds,
		RepeatedToolStreaks:  st.RepeatedToolStreaks,
		NoProgressStreaks:    st.NoProgressStreaks,
		FinalChecks:          st.FinalChecks,
		RepeatedFinalStreaks: st.RepeatedFinalStreaks,
		Reminders:            st.Reminders,
	}
	if len(st.ReminderByKind) > 0 {
		out.ReminderByKind = make(map[string]int, len(st.ReminderByKind))
		for k, v := range st.ReminderByKind {
			out.ReminderByKind[k] = v
		}
	}
	return out
}

func runtimeTextNotice(text string) types.Message {
	return types.Message{
		Type:      types.MessageTypeUser,
		UUID:      internal_hook.GenerateUUID(),
		Content:   []types.ContentBlock{{Type: types.ContentBlockText, Text: text}},
		CreatedAt: time.Now(),
	}
}

func autoHandoffNotice(reason string, ctxTokens, toolCalls, ctxTh, toolTh int) types.Message {
	text := fmt.Sprintf(
		"[AUTO_HANDOFF] Runtime handoff threshold reached (%s: context=%d/%d tokens, tool_calls=%d/%d). Tools are disabled for this final turn.\n"+
			"Stop calling tools. Return a concise 2-5 KB handoff covering: (1) what is done, (2) verified evidence (paths:lines, commands/results), (3) remaining todos, (4) what must not be repeated. "+
			"If a JSON schema was required, return valid JSON conforming to that schema and carry the handoff in its summary/notes/evidence fields.",
		reason, ctxTokens, ctxTh, toolCalls, toolTh)
	return runtimeTextNotice(text)
}

func goalKickoffNotice(goal string) types.Message {
	if strings.TrimSpace(goal) == "" {
		goal = "(see the task above)"
	}
	text := "[GOAL_CONTRACT]\nGoal: " + goal +
		"\nWork contract: use the working_state tool to track multi-step work (todos, questions, decisions, constraints) and close each todo only after it is verified. " +
		"Do not stop while todos remain open unless you report the exact blocker with evidence. " +
		"Do not repeat identical tool calls or identical final replies. Deliver the final answer in the requested format (including JSON schema when specified).\n[/GOAL_CONTRACT]"
	return runtimeTextNotice(text)
}

func workingStateNotice(block string) types.Message {
	return runtimeTextNotice("Engine-maintained working state (single writer; update via working_state):\n" + block)
}

func goalTodoPreview(entries []workstate.Entry) string {
	parts := make([]string, 0, 4)
	for i, e := range entries {
		if i >= 3 {
			parts = append(parts, fmt.Sprintf("+%d more", len(entries)-3))
			break
		}
		parts = append(parts, fmt.Sprintf("[%s] %s", e.ID, clipUTF8(e.Text, 120)))
	}
	return strings.Join(parts, "; ")
}

func goalContinueNotice(open int, preview string) types.Message {
	text := fmt.Sprintf(
		"[GOAL_CONTINUE] working_state still has %d open todo(s): %s. Continue with tools to complete and close them; if blocked, report the exact blocker with evidence.",
		open, preview)
	return runtimeTextNotice(text)
}

func clipUTF8(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	i := max
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i] + "…"
}

func assistantTextOnly(blocks []types.ContentBlock) string {
	var b strings.Builder
	for _, blk := range blocks {
		if blk.Type != types.ContentBlockText || blk.Text == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(blk.Text)
	}
	return b.String()
}

// extractGoalSource picks the latest real user task text, skipping internal
// runtime notices injected by this engine on earlier iterations/runs.
func extractGoalSource(messages []types.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		m := messages[i]
		if m.Type != types.MessageTypeUser {
			continue
		}
		var b strings.Builder
		for _, blk := range m.Content {
			if blk.Type == types.ContentBlockText && blk.Text != "" {
				if b.Len() > 0 {
					b.WriteByte('\n')
				}
				b.WriteString(blk.Text)
			}
		}
		text := strings.TrimSpace(b.String())
		if text == "" {
			continue
		}
		if strings.HasPrefix(text, "[GOAL_") || strings.HasPrefix(text, "[AUTO_HANDOFF]") ||
			strings.HasPrefix(text, "[WORKING_STATE") || strings.HasPrefix(text, "Engine-maintained working state") ||
			strings.HasPrefix(text, "<working_state") {
			continue
		}
		return clipUTF8(text, 800)
	}
	return ""
}
