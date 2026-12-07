// Package degeneration detects autoregressive output degeneracy: the model
// falling into a low-entropy loop and repeating a small set of lines or words
// until the token budget is exhausted.
//
// This is a text-level guard, deliberately independent of any model or wire
// protocol. It is used in two places:
//
//   - pkg/api: on the decoded assistant text before a delta reaches the engine;
//   - pkg/llmgw: on the raw SSE text before it is forwarded to a client.
//
// Both places see the same failure mode but different representations, so the
// detector takes plain text and keeps a bounded tail. Detection is intentionally
// conservative: repeating a line once or twice, or a list of distinct items, is
// normal prose and must not trip it.
package degeneration

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// tailRunes bounds memory: degeneracy is a local property, and an 8 KiB tail
	// is several times longer than the repeated units we have observed.
	tailRunes = 8192

	// minFeeds avoids running the (line/word) scans on every token. Checks also
	// run once per 1 KiB of text so callers that feed whole blocks still get
	// timely detection.
	minFeeds     = 24
	checkEvery   = 8
	checkRunes   = 1024
	lineWindow   = 20
	maxLineRunes = 64

	// maxPeriod has to cover the 7-phrase loop observed in the field
	// (".", "Emit.", "Ok.", "Done.", "Go.", "Now.", "Write."). The old value of
	// 6 missed it in repeatedLines; repeatedWords caught it later, after the
	// output had already grown to ~8.4 KiB.
	maxPeriod = 12
)

// Detector is a streaming degeneracy detector. Feed is cheap and safe to call
// for every text delta. Once it returns true it stays true (sticky), so callers
// can stop the stream without re-checking.
type Detector struct {
	tail       []rune
	feeds      int
	lastCheck  int
	totalRunes int
	triggered  bool
	reason     string
}

// New returns an empty detector.
func New() *Detector {
	return &Detector{tail: make([]rune, 0, tailRunes)}
}

// Feed appends text and reports whether output degeneracy has been detected.
func (d *Detector) Feed(s string) bool {
	if d == nil || d.triggered || s == "" {
		return d != nil && d.triggered
	}

	rs := []rune(s)
	d.totalRunes += len(rs)
	d.feeds++
	d.tail = append(d.tail, rs...)
	if len(d.tail) > 2*tailRunes {
		// Hysteresis: trim only after the tail has grown a full extra window,
		// so steady state costs one 32 KiB copy per tailRunes fed instead of
		// one per delta. Every detector reads a bounded suffix (lineWindow
		// lines / last 1024 runes / last 160 words), so the oversized tail
		// between trims changes nothing they see. The Detector is used from a
		// single goroutine, so there is no aliasing concern either way.
		tail := make([]rune, tailRunes)
		copy(tail, d.tail[len(d.tail)-tailRunes:])
		d.tail = tail
	}

	sinceCheck := d.totalRunes - d.lastCheck
	if sinceCheck < checkRunes && (d.feeds < minFeeds || d.feeds%checkEvery != 0) {
		return false
	}
	d.lastCheck = d.totalRunes

	switch {
	case repeatedLines(d.tail):
		d.reason = "lines"
	case repeatedChars(d.tail):
		d.reason = "chars"
	case repeatedWords(d.tail):
		d.reason = "words"
	default:
		return false
	}
	d.triggered = true
	return true
}

// Triggered reports whether the detector has fired.
func (d *Detector) Triggered() bool {
	return d != nil && d.triggered
}

// Reason returns "lines", "chars", or "words" after triggering, and "" otherwise.
func (d *Detector) Reason() string {
	if d == nil {
		return ""
	}
	return d.reason
}

// TriggeredAtRunes returns how many runes had been fed when the detector fired.
func (d *Detector) TriggeredAtRunes() int {
	if d == nil {
		return 0
	}
	return d.totalRunes
}

// repeatedLines detects a short cycle of non-empty lines, or a window with
// almost no line diversity. Long lines (prose, code, JSON blobs) disqualify the
// window: they are exactly where a periodic-line heuristic produces false
// positives.
func repeatedLines(tail []rune) bool {
	parts := strings.Split(string(tail), "\n")
	lines := make([]string, 0, lineWindow)
	for i := len(parts) - 1; i >= 0 && len(lines) < lineWindow; i-- {
		s := strings.TrimSpace(parts[i])
		if s == "" {
			continue
		}
		if utf8.RuneCountInString(s) > maxLineRunes {
			// parts[0] is a fragment: the tail window cuts the stream at an
			// arbitrary rune, so its first "line" may be the decapitated head
			// of a real line. A long fragment must not veto the whole window —
			// stop collecting and judge what we already have. A long line
			// anywhere else is real and still disqualifies.
			if i == 0 {
				break
			}
			return false
		}
		lines = append(lines, s)
	}
	// Restore chronological order for period comparison.
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	if len(lines) < 8 {
		return false
	}

	unique := make(map[string]struct{}, len(lines))
	for _, s := range lines {
		unique[s] = struct{}{}
	}
	if len(unique) <= 2 {
		// A couple of alternating closers ("}" / "]") are how deeply nested
		// pretty-printed JSON ends — honest structure, not degeneracy.
		// Require letter/digit content on this fast path; a genuine
		// punctuation loop is still caught by repeatedChars once its span
		// reaches 512 runes.
		return hasAlphaNumeric(lines)
	}

	for period := 2; period <= maxPeriod; period++ {
		if len(lines) <= period+4 {
			continue
		}
		matches, total := 0, 0
		for i := period; i < len(lines); i++ {
			total++
			if lines[i] == lines[i-period] {
				matches++
			}
		}
		if total >= 8 && float64(matches)/float64(total) >= 0.75 {
			return true
		}
	}
	return false
}

// repeatedChars catches cycles with no whitespace between iterations, e.g. the
// model emitting ".Emit.Ok.Done.Go.Now.Write." forever. Token deltas are not
// word-aligned, so by the time text reaches a detector the cycle may be one
// long "word"; line and word heuristics both miss it.
//
// The bar is deliberately high: a 512+ rune span matching itself at a period of
// 2..256 with >=95% agreement. Ordinary prose, code, and JSON do not repeat a
// 512-rune block that exactly.
//
// The period cap is 256, not 64, so that CJK loops are covered: Chinese text
// has no spaces, so repeatedWords never sees it, and one repeated Chinese
// sentence easily exceeds 64 runes per cycle. For periods above 64 the match
// must be exact: legitimate long-row output (e.g. SQL inserts whose rows
// differ only in an incrementing timestamp) can reach 96-98% self-similarity
// at a 65+ rune period, while a real degeneration loop re-emits the same
// tokens and is rune-exact.
func repeatedChars(tail []rune) bool {
	if len(tail) < 512 {
		return false
	}
	window := tail
	if len(window) > 1024 {
		window = window[len(window)-1024:]
	}
	for period := 2; period <= 256; period++ {
		// Leave one full period before the compared span so window[i-period]
		// always has an in-range predecessor.
		span := ((len(window) - period) / period) * period
		if span < 512 {
			continue
		}
		matches, total := 0, 0
		for i := len(window) - span; i < len(window); i++ {
			total++
			if window[i] == window[i-period] {
				matches++
			}
		}
		// 0.95, not 0.90: a list of lines sharing a prefix ("item x", "item xx",
		// ...) reaches ~0.905 at period 2 just from the repeated prefix and
		// newline, without actually being periodic. Above period 64 only an
		// exact match counts — see the doc comment.
		threshold := 0.95
		if period > 64 {
			threshold = 1.0
		}
		if total >= 512 && float64(matches)/float64(total) >= threshold {
			return true
		}
	}
	return false
}

// repeatedWords detects a single word repeated 24+ times, or a 5-word suffix
// repeated 4+ times. The latter catches phrase cycles whose period is longer
// than maxPeriod, and is what caught the field failure.
func repeatedWords(tail []rune) bool {
	words := strings.Fields(string(tail))
	if len(words) < 120 {
		return false
	}
	if len(words) > 160 {
		words = words[len(words)-160:]
	}
	if sameWord(words, 24) {
		return true
	}
	if len(words) < 25 {
		return false
	}
	suffix := strings.Join(words[len(words)-5:], " ")
	count := 0
	for i := 0; i+5 <= len(words); i++ {
		if strings.Join(words[i:i+5], " ") == suffix {
			count++
			if count >= 4 {
				return true
			}
		}
	}
	return false
}

func hasAlphaNumeric(lines []string) bool {
	for _, s := range lines {
		for _, r := range s {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return true
			}
		}
	}
	return false
}

func sameWord(words []string, n int) bool {
	if len(words) < n {
		return false
	}
	last := words[len(words)-1]
	for _, w := range words[len(words)-n:] {
		if w != last {
			return false
		}
	}
	return true
}
