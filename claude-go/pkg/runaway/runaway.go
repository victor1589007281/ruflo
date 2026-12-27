// Package runaway implements turn-local runaway detection for agent loops:
// repeated identical tool-call rounds, consecutive tool rounds with no
// verified progress, and repeated final replies. It only emits short tail
// reminders (the engine injects them as normal user messages) and never
// changes budgets, concurrency, or model routing.
package runaway

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"sync"
)

const (
	KindRepeatedTools = "repeated_tools"
	KindNoProgress    = "no_progress"
	KindRepeatedFinal = "repeated_final"

	DefaultMinStreak = 3
)

// Reminder is one short nudge to append to the conversation tail.
type Reminder struct {
	Kind string
	Text string
}

// Config tunes detection thresholds.
type Config struct {
	MinStreak int
}

// Stats is the observation summary exposed to run.json/panels.
type Stats struct {
	ToolRounds           int            `json:"toolRounds,omitempty"`
	RepeatedToolStreaks  int            `json:"repeatedToolStreaks,omitempty"`
	NoProgressStreaks    int            `json:"noProgressStreaks,omitempty"`
	FinalChecks          int            `json:"finalChecks,omitempty"`
	RepeatedFinalStreaks int            `json:"repeatedFinalStreaks,omitempty"`
	Reminders            int            `json:"reminders,omitempty"`
	ReminderByKind       map[string]int `json:"reminderByKind,omitempty"`
}

// Guard is a concurrency-safe runaway detector for one agent loop.
type Guard struct {
	mu    sync.Mutex
	min   int
	stats Stats

	lastSignature   string
	signatureStreak int
	repeatedEmitted bool

	noProgressStreak  int
	noProgressEmitted bool

	lastFinalHash string
	finalStreak   int
	finalEmitted  bool
}

// New creates a guard with the configured minimum streak (default 3).
func New(cfg Config) *Guard {
	min := cfg.MinStreak
	if min <= 0 {
		min = DefaultMinStreak
	}
	return &Guard{min: min}
}

// Reset clears per-run state and counters.
func (g *Guard) Reset() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	min := g.min
	*g = Guard{min: min}
}

// Stats returns a copy of the observation counters.
func (g *Guard) Stats() Stats {
	if g == nil {
		return Stats{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	out := g.stats
	if len(g.stats.ReminderByKind) > 0 {
		out.ReminderByKind = make(map[string]int, len(g.stats.ReminderByKind))
		for k, v := range g.stats.ReminderByKind {
			out.ReminderByKind[k] = v
		}
	}
	return out
}

func signatureOf(sigs []string) string {
	if len(sigs) == 0 {
		return ""
	}
	cp := append([]string(nil), sigs...)
	sort.Strings(cp)
	return strings.Join(cp, "\x1f")
}

func (g *Guard) bumpReminder(kind string) {
	g.stats.Reminders++
	if g.stats.ReminderByKind == nil {
		g.stats.ReminderByKind = make(map[string]int)
	}
	g.stats.ReminderByKind[kind]++
}

// ObserveTools records one tool-call round. signatures should be canonical
// per-call signatures (tool name + normalized arguments); anySuccess is true
// when at least one tool result indicates real progress (not an error).
func (g *Guard) ObserveTools(turn int, signatures []string, anySuccess bool) *Reminder {
	if g == nil || len(signatures) == 0 {
		return nil
	}
	sig := signatureOf(signatures)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stats.ToolRounds++
	if sig == g.lastSignature {
		g.signatureStreak++
	} else {
		g.lastSignature = sig
		g.signatureStreak = 1
		g.repeatedEmitted = false
	}
	if anySuccess {
		g.noProgressStreak = 0
		g.noProgressEmitted = false
	} else {
		g.noProgressStreak++
	}

	repeatedTriggered := false
	if g.signatureStreak >= g.min && !g.repeatedEmitted {
		g.repeatedEmitted = true
		g.stats.RepeatedToolStreaks++
		repeatedTriggered = true
	}
	noProgressTriggered := false
	if g.noProgressStreak >= g.min && !g.noProgressEmitted {
		g.noProgressEmitted = true
		g.stats.NoProgressStreaks++
		noProgressTriggered = true
	}
	if !repeatedTriggered && !noProgressTriggered {
		return nil
	}
	var b strings.Builder
	b.WriteString("NO_PROGRESS_NUDGE (turn ")
	b.WriteString(itoa(turn))
	b.WriteString("): ")
	switch {
	case repeatedTriggered && noProgressTriggered:
		b.WriteString("the last ")
		b.WriteString(itoa(g.signatureStreak))
		b.WriteString(" tool rounds repeated identical calls and produced no verified progress. ")
		b.WriteString("Do not repeat the same call. Use existing evidence to change approach, or finalize with a concise handoff of verified facts, remaining blockers, and exact next steps.")
	case repeatedTriggered:
		b.WriteString("the same tool call pattern repeated ")
		b.WriteString(itoa(g.signatureStreak))
		b.WriteString(" times with no new information. Do not repeat it again; either use a different approach or finalize with a concise handoff (verified facts, blockers, TODOs).")
	default:
		b.WriteString("the last ")
		b.WriteString(itoa(g.noProgressStreak))
		b.WriteString(" tool rounds produced no verified progress (errors/no useful output). Verify the failing command or path before retrying; if blocked, return a concise handoff naming the exact blocker and evidence.")
	}
	kind := KindNoProgress
	if repeatedTriggered && !noProgressTriggered {
		kind = KindRepeatedTools
	}
	g.bumpReminder(kind)
	return &Reminder{Kind: kind, Text: b.String()}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func looksLikeRefusal(text string) bool {
	t := strings.ToLower(strings.TrimSpace(text))
	if t == "" {
		return false
	}
	markers := []string{
		"i can't", "i cannot", "i won't", "i will not", "unable to assist",
		"cannot assist", "can't help with", "cannot help with",
		"safety", "unsafe", "policy prohibits", "refuse", "refusal",
		"不能帮助", "无法协助", "不能协助", "拒绝", "安全策略", "违反",
	}
	for _, m := range markers {
		if strings.Contains(t, m) {
			return true
		}
	}
	return false
}

// IsRefusal reports whether text looks like a user/safety refusal. Exported so
// engine-level goal continuation shares the exact same refusal precedence and
// never pushes a refusal into another turn.
func IsRefusal(text string) bool { return looksLikeRefusal(text) }

// ObserveFinal checks an assistant final reply. Repeated identical non-refusal
// replies beyond the streak threshold emit a nudge; user/safety refusal text
// always takes precedence and is never nudged.
func (g *Guard) ObserveFinal(turn int, text string) *Reminder {
	if g == nil {
		return nil
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || looksLikeRefusal(trimmed) {
		return nil
	}
	sum := sha256.Sum256([]byte(trimmed))
	hash := hex.EncodeToString(sum[:8])
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stats.FinalChecks++
	if hash == g.lastFinalHash {
		g.finalStreak++
	} else {
		g.lastFinalHash = hash
		g.finalStreak = 1
		g.finalEmitted = false
	}
	if g.finalStreak < g.min || g.finalEmitted {
		return nil
	}
	g.finalEmitted = true
	g.stats.RepeatedFinalStreaks++
	g.bumpReminder(KindRepeatedFinal)
	return &Reminder{
		Kind: KindRepeatedFinal,
		Text: "NO_PROGRESS_NUDGE (turn " + itoa(turn) + "): the same final reply has been produced " +
			itoa(g.finalStreak) + " times. Do not repeat it. Re-check the goal and working state, make new verified progress with tools if anything is still open, or report the exact blocker with evidence and close/finish the task.",
	}
}
