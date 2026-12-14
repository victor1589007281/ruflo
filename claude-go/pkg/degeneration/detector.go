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
	"fmt"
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
	// lineWindow 要容纳 maxPeriod 行周期的 4 个完整周期 (12*4=48)，否则
	// 最长周期的循环在窗口里凑不出判据。
	lineWindow   = 48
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
	// detail 补充触发细节 (如词循环的周期), 只用于观测/排障, 不参与判定。
	detail string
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
	default:
		if ok, period := repeatedWords(d.tail); ok {
			d.reason = "words"
			d.detail = fmt.Sprintf("period=%d", period)
		} else {
			return false
		}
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

// Detail returns extra trigger detail (e.g. "period=7"), or "".
func (d *Detector) Detail() string {
	if d == nil {
		return ""
	}
	return d.detail
}

// TriggeredAtRunes returns how many runes had been fed when the detector fired.
func (d *Detector) TriggeredAtRunes() int {
	if d == nil {
		return 0
	}
	return d.totalRunes
}

// Sample returns the last n runes of text seen so far, for diagnostics.
//
// 触发时正文已被丢弃, 没有它就只能看到"重复 words"却不知道重复的是什么 ——
// 无法区分真循环与结构化长文档 (表格行/验收条目) 的假阳性。
func (d *Detector) Sample(n int) string {
	if d == nil || n <= 0 || len(d.tail) == 0 {
		return ""
	}
	if n > len(d.tail) {
		n = len(d.tail)
	}
	return string(d.tail[len(d.tail)-n:])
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

	// 真循环的尾部必然由**完全相同**的 p 行单元连续重复组成。旧判据用
	// "窗口内 75% 的行与前 p 行相同"，会被结构化 JSON 条目误伤: scope 里六个
	// 系统各 7 行、只有 system 行不同 (6/7 ≈ 86%) 就足以触发 —— 实测
	// "repeated lines after 12596 characters" 掐掉的正是这种合法输出。
	// 这里与 repeatedWords 对齐: 只检查最后 4 个周期是否逐行相等。
	for period := 2; period <= maxPeriod; period++ {
		span := 4 * period
		if len(lines) < span {
			continue
		}
		ok := true
		for i := len(lines) - span + period; i < len(lines); i++ {
			if lines[i] != lines[i-period] {
				ok = false
				break
			}
		}
		if ok {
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

// repeatedWords detects degeneration, not structural similarity:
//
//   - one word repeated 24+ times; or
//   - the same p-word unit (p = 1..maxPeriod) repeated **three times in a row**
//     at the tail.
//
// 旧判据是"5 词后缀在 160 词窗口里出现 4 次", 它把"结构化长文档"误判成循环:
// 方案 JSON 里大量条目的键名与固定字段完全相同 (`"op": "upsert", "risk":`,
// `"requirement_ids": [`), 这些片段在窗口里出现四次并不代表模型在自重复。
// 真退化 (如字段实测的 ". Emit. Ok. Done. Go. Now. Write." 7 周期) 是**连续**
// 重复的 —— 中间不插入任何新内容。所以这里改成在尾部按周期 p 检查"同一单元
// 连续出现 3 次": 循环必然满足, 而表格/JSON 条目的相同字段被各不相同的取值
// 隔开, 不会满足。
func repeatedWords(tail []rune) (bool, int) {
	words := strings.Fields(string(tail))
	if len(words) < 120 {
		return false, 0
	}
	if len(words) > 200 {
		words = words[len(words)-200:]
	}
	if sameWord(words, 24) {
		return true, 1
	}
	for p := 1; p <= maxPeriod; p++ {
		// 尾部必须是完整周期: 检查最后 4 个周期逐词相等。用"逐词对比
		// words[i] 与 words[i-p]"而不是按切片对齐, 是因为流式文本的尾部
		// 起点任意, 循环单元很少正好从窗口边界开始。
		span := 4 * p
		if len(words) < span {
			continue
		}
		ok := true
		for i := len(words) - span + p; i < len(words); i++ {
			if words[i] != words[i-p] {
				ok = false
				break
			}
		}
		if ok {
			return true, p
		}
	}
	return false, 0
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
