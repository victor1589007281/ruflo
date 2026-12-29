package goal

import (
	"hash/fnv"
	"math"
	"math/rand"
	"strings"
	"time"
)

// RetryBackoff returns the 1/5/15 minute table with 0–20% jitter. attempt is
// 1-based (1 → 1m, 2 → 5m, 3 → 15m). A larger upstream Retry-After (≤15min)
// wins; a small Retry-After (≤120s) may shorten the first retry to
// max(20s, Retry-After).
func RetryBackoff(attempt int, retryAfterSec int, now time.Time) time.Time {
	table := []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}
	idx := attempt - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(table) {
		idx = len(table) - 1
	}
	base := table[idx]
	// deterministic jitter per (attempt, now-second) for test stability
	seed := int64(attempt)*7919 + now.Unix()
	r := rand.New(rand.NewSource(seed))
	jitter := 1.0 + 0.2*r.Float64() // 1 + 0..20% => 1.0..1.2
	d := time.Duration(float64(base) * jitter)
	if retryAfterSec > 0 {
		ra := time.Duration(retryAfterSec) * time.Second
		if ra > d && ra <= 15*time.Minute {
			d = ra
		}
		if attempt == 1 && retryAfterSec <= 120 {
			alt := time.Duration(retryAfterSec) * time.Second
			if alt < 20*time.Second {
				alt = 20 * time.Second
			}
			if alt < d {
				d = alt
			}
		}
	}
	return now.Add(d)
}

// EvalRetryDelay is 5s / 15s / 30s for evaluator retry (retry kind eval).
func EvalRetryDelay(attempt int) time.Duration {
	switch attempt {
	case 0, 1:
		return 5 * time.Second
	case 2:
		return 15 * time.Second
	default:
		return 30 * time.Second
	}
}

// QuotaResetDeadline returns ResetAt + 60s when the window looks trustworthy
// (in the future and within 6h).
func QuotaResetDeadline(resetAt *time.Time, now time.Time) (time.Time, bool) {
	if resetAt == nil {
		return time.Time{}, false
	}
	if !resetAt.After(now) {
		return time.Time{}, false
	}
	if resetAt.Sub(now) > 6*time.Hour {
		return time.Time{}, false
	}
	return resetAt.Add(60 * time.Second), true
}

// ProgressHash computes a stable fingerprint of a verdict's met parts and
// failing evidence, used for NoProgressStreak detection.
func ProgressHash(v *EvalVerdict) string {
	if v == nil {
		return ""
	}
	h := fnv.New64a()
	var sb strings.Builder
	for _, p := range v.Parts {
		if p.Met {
			sb.WriteString("M|")
			sb.WriteString(strings.ToLower(strings.TrimSpace(p.Part)))
			sb.WriteString("|")
		}
	}
	sb.WriteString("F|")
	sb.WriteString(strings.ToLower(strings.TrimSpace(v.Failing)))
	sb.WriteString("|R|")
	sb.WriteString(strings.ToLower(strings.TrimSpace(v.Reason)))
	_, _ = h.Write([]byte(sb.String()))
	return formatHex64(h.Sum64())
}

func formatHex64(v uint64) string {
	const digits = "0123456789abcdef"
	var b [16]byte
	for i := 15; i >= 0; i-- {
		b[i] = digits[v&0xf]
		v >>= 4
	}
	return string(b[:])
}

// JaccardSimilarity compares two reason strings by token (Chinese rune bigram
// and ascii word) sets.
func JaccardSimilarity(a, b string) float64 {
	sa, sb := tokenSet(a), tokenSet(b)
	if len(sa) == 0 && len(sb) == 0 {
		return 1
	}
	if len(sa) == 0 || len(sb) == 0 {
		return 0
	}
	inter := 0
	for k := range sa {
		if _, ok := sb[k]; ok {
			inter++
		}
	}
	union := len(sa) + len(sb) - inter
	if union == 0 {
		return 0
	}
	return float64(inter) / float64(union)
}

func tokenSet(s string) map[string]struct{} {
	s = strings.ToLower(strings.TrimSpace(s))
	out := map[string]struct{}{}
	var word strings.Builder
	flush := func() {
		if word.Len() > 0 {
			out[word.String()] = struct{}{}
			word.Reset()
		}
	}
	var runes []rune
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			word.WriteRune(r)
			runes = nil
		} else {
			flush()
			if r > 127 {
				runes = append(runes, r)
				if len(runes) >= 2 {
					out[string(runes[len(runes)-2:])] = struct{}{}
				}
			} else {
				runes = nil
			}
		}
	}
	flush()
	return out
}

// IsInsufficientReason normalizes the native insufficient evidence reason.
func IsInsufficientReason(reason string) bool {
	norm := strings.ToLower(strings.TrimSpace(strings.Trim(strings.TrimSpace(reason), ".!。！")))
	return norm == "insufficient evidence in transcript"
}

// TotalBudgetExceeded reports whether the total budget is exhausted (never
// produces met:true).
func TotalBudgetExceeded(st GoalState, now time.Time) (bool, string) {
	b := st.TotalBudget
	if b == nil {
		return false, ""
	}
	if b.MaxTokens > 0 && st.TotalTokensUsed >= b.MaxTokens {
		return true, "total token budget exhausted"
	}
	if b.MaxTurns > 0 && st.TurnsWorked >= b.MaxTurns {
		return true, "total goal turn budget exhausted"
	}
	if b.DeadlineAt != nil && !now.Before(*b.DeadlineAt) {
		return true, "goal deadline reached"
	}
	if b.MaxWallTimeSec > 0 && !st.CreatedAt.IsZero() && now.Sub(st.CreatedAt) >= time.Duration(b.MaxWallTimeSec)*time.Second {
		return true, "total wall time budget exhausted"
	}
	return false, ""
}

// EstCostJitterClamp keeps math imported for potential normalization.
var _ = math.Max
