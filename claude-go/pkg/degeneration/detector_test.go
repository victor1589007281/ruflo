package degeneration

import (
	"fmt"
	"strings"
	"testing"
)

func feedChunks(t *testing.T, d *Detector, text string, chunk int) bool {
	t.Helper()
	for i := 0; i < len(text); i += chunk {
		end := i + chunk
		if end > len(text) {
			end = len(text)
		}
		if d.Feed(text[i:end]) {
			return true
		}
	}
	return false
}

func TestDetectsPhraseLoopObservedInField(t *testing.T) {
	// The 7-phrase cycle from the 178 MB session. repeatedLines missed it at
	// maxPeriod=6; repeatedWords should catch it once the word window fills.
	cycle := []string{".", "Emit.", "Ok.", "Done.", "Go.", "Now.", "Write."}
	var b strings.Builder
	for i := 0; i < 400; i++ {
		b.WriteString(cycle[i%len(cycle)])
		b.WriteByte('\n')
	}

	d := New()
	if !feedChunks(t, d, b.String(), 64) {
		t.Fatal("7-phrase loop was not detected")
	}
	if d.Reason() == "" {
		t.Fatal("triggered without a reason")
	}
	if d.TriggeredAtRunes() > 12000 {
		t.Fatalf("detected too late: %d runes", d.TriggeredAtRunes())
	}
}

func TestDetectsCycleWithoutWhitespace(t *testing.T) {
	// Token deltas are not word-aligned; with no separators the 7-phrase cycle
	// arrives as one long "word". repeatedChars must catch it.
	cycle := []string{".", "Emit.", "Ok.", "Done.", "Go.", "Now.", "Write."}
	d := New()
	for i := 0; i < 2000; i++ {
		if d.Feed(cycle[i%len(cycle)]) {
			if d.Reason() != "chars" {
				t.Fatalf("reason = %q, want chars", d.Reason())
			}
			if d.TriggeredAtRunes() > 2000 {
				t.Fatalf("detected too late: %d runes", d.TriggeredAtRunes())
			}
			return
		}
	}
	t.Fatal("whitespace-free cycle was not detected")
}

func TestDetectsLineCycleBeyondOldPeriod(t *testing.T) {
	// An 8-line refrain is ordinary in generated prose, but not when it repeats
	// indefinitely. This exercises repeatedLines rather than repeatedWords.
	cycle := []string{
		"step one ok", "step two ok", "step three ok", "step four ok",
		"step five ok", "step six ok", "step seven ok", "step eight ok",
	}
	var b strings.Builder
	for i := 0; i < 8; i++ {
		for _, line := range cycle {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	if !repeatedLines([]rune(b.String())) {
		t.Fatal("8-line cycle was not detected by repeatedLines")
	}
	// 端到端只要求必被拦下：同一循环在字符层面也周期，repeatedChars 常先命中。
	d := New()
	if !feedChunks(t, d, b.String(), 32) {
		t.Fatal("8-line cycle was not detected")
	}
}

func TestStructuredJSONScopeDoesNotTriggerLineLoop(t *testing.T) {
	// 实测误杀: 六个系统各 7 行、只有 system 行不同 (6/7 = 86%)，旧判据
	// "窗口内 75% 行与前 p 行相同" 直接判成行循环，掐掉了合法的调研输出。
	systems := []string{"LogDB", "DTS", "DBK8SDeploy", "DBK8SNet", "claude-go", "infra", "MySQL", "Postgres"}
	var b strings.Builder
	b.WriteString("{\n  \"scope\": [\n")
	for _, s := range systems {
		b.WriteString("      {\n")
		b.WriteString("        \"system\": \"" + s + "\",\n")
		b.WriteString("        \"status\": \"not_searched\",\n")
		b.WriteString("        \"repos\": [],\n")
		b.WriteString("        \"evidence_count\": 0,\n")
		b.WriteString("        \"notes\": \"本轮未检索，理由同上；不得据本轮输出推断其能力有无。\"\n")
		b.WriteString("      },\n")
	}
	b.WriteString("  ]\n}\n")
	d := New()
	if feedChunks(t, d, b.String(), 64) {
		t.Fatalf("structured scope triggered %q at %d runes", d.Reason(), d.TriggeredAtRunes())
	}
}

func TestDetectsSingleLineLoop(t *testing.T) {
	d := New()
	if !feedChunks(t, d, strings.Repeat("// TODO: implement\n", 100), 12) {
		t.Fatal("single-line loop was not detected")
	}
	if d.Reason() != "lines" {
		t.Fatalf("reason = %q, want lines", d.Reason())
	}
}

func TestAllowsNormalProse(t *testing.T) {
	var b strings.Builder
	topics := []string{"scheduling", "memory", "latency", "routing", "sampling", "caching"}
	for i := 0; i < 80; i++ {
		b.WriteString("Paragraph ")
		b.WriteString(strings.Repeat("x", i))
		b.WriteString(" examines ")
		b.WriteString(topics[i%len(topics)])
		b.WriteString(" from angle ")
		b.WriteString(strings.Repeat("y", (i*3)%17+1))
		b.WriteString(" and reaches conclusion ")
		b.WriteString(strings.Repeat("z", (i*5)%23+1))
		b.WriteString(" without repeating itself.\n")
	}
	d := New()
	if feedChunks(t, d, b.String(), 50) {
		t.Fatalf("normal prose triggered %q at %d runes", d.Reason(), d.TriggeredAtRunes())
	}
}

func TestAllowsDistinctList(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 80; i++ {
		b.WriteString("item ")
		b.WriteString(strings.Repeat("x", i+1))
		b.WriteByte('\n')
	}
	d := New()
	if feedChunks(t, d, b.String(), 16) {
		t.Fatalf("distinct list triggered %q", d.Reason())
	}
}

func TestAllowsPrettyJSON(t *testing.T) {
	var b strings.Builder
	b.WriteString("{\n")
	for i := 0; i < 40; i++ {
		b.WriteString("  \"field_")
		b.WriteString(strings.Repeat("x", i+1))
		b.WriteString("\": ")
		b.WriteString(strings.Repeat("v", i+1))
		b.WriteString(",\n")
	}
	b.WriteString("  \"enabled\": true\n}\n")
	d := New()
	if feedChunks(t, d, b.String(), 40) {
		t.Fatalf("pretty JSON triggered %q", d.Reason())
	}
}

func TestSticky(t *testing.T) {
	d := New()
	feedChunks(t, d, strings.Repeat("same line\n", 40), 8)
	if !d.Triggered() {
		t.Fatal("expected trigger")
	}
	reason := d.Reason()
	if !d.Feed("a completely different sentence") {
		t.Fatal("detector must stay triggered")
	}
	if d.Reason() != reason {
		t.Fatalf("reason changed from %q to %q", reason, d.Reason())
	}
}

// feedRunes chunks on rune boundaries: byte slicing would split UTF-8
// sequences and corrupt the periodicity under test.
func feedRunes(t *testing.T, d *Detector, text string, chunk int) bool {
	t.Helper()
	rs := []rune(text)
	for i := 0; i < len(rs); i += chunk {
		end := i + chunk
		if end > len(rs) {
			end = len(rs)
		}
		if d.Feed(string(rs[i:end])) {
			return true
		}
	}
	return false
}

func TestDetectsCJKSentenceLoop(t *testing.T) {
	// Chinese has no spaces, so repeatedWords never applies, and one repeated
	// sentence easily exceeds the old 64-rune period cap. repeatedChars must
	// catch it at the extended cap.
	unit := strings.Repeat("退化循环检测", 16) + "。"
	if n := len([]rune(unit)); n <= 64 {
		t.Fatalf("test unit is %d runes, too short to exercise the extended period cap", n)
	}
	d := New()
	if !feedRunes(t, d, strings.Repeat(unit, 12), 50) {
		t.Fatal("CJK sentence loop was not detected")
	}
	if d.Reason() != "chars" {
		t.Fatalf("reason = %q, want chars", d.Reason())
	}
	if d.TriggeredAtRunes() > 1200 {
		t.Fatalf("detected too late: %d runes", d.TriggeredAtRunes())
	}
}

func TestHalfLineFragmentDoesNotVeto(t *testing.T) {
	// The tail window cuts the stream at an arbitrary rune, so parts[0] can be
	// an over-long fragment. It must stop collection, not veto the short-line
	// cycle already gathered behind it.
	var b strings.Builder
	b.WriteString(strings.Repeat("头", 80)) // fragment with no leading newline
	for i := 0; i < 5; i++ {
		b.WriteString("\nOK")
		b.WriteString("\nDone")
	}
	if !repeatedLines([]rune(b.String())) {
		t.Fatal("fragment at parts[0] vetoed a real line cycle")
	}
}

func TestBracketClosersDoNotTrip(t *testing.T) {
	// Deeply nested pretty JSON ends in alternating closers; that is honest
	// structure, not a low-diversity loop.
	var b strings.Builder
	for i := 0; i < 10; i++ {
		if i%2 == 0 {
			b.WriteString("}\n")
		} else {
			b.WriteString("]\n")
		}
	}
	if repeatedLines([]rune(b.String())) {
		t.Fatal("alternating JSON closers were classified as a line loop")
	}
	// Control: the same shape with letter content must still trigger.
	if !repeatedLines([]rune(strings.Repeat("ok\n", 10))) {
		t.Fatal("single-word loop no longer detected")
	}
}

func TestTailTrimHysteresis(t *testing.T) {
	// Steady state must not grow the tail past 2x the retained window, and
	// detection must keep working after several trims.
	var b strings.Builder
	for i := 0; i < 600; i++ {
		b.WriteString("Paragraph ")
		b.WriteString(strings.Repeat("x", i%97))
		b.WriteString(" concludes observation ")
		b.WriteString(strings.Repeat("y", (i*7)%31+1))
		b.WriteString(".\n")
	}
	d := New()
	if feedChunks(t, d, b.String(), 100) {
		t.Fatalf("varied prose triggered %q", d.Reason())
	}
	if len(d.tail) > 2*tailRunes {
		t.Fatalf("tail grew past hysteresis bound: %d runes", len(d.tail))
	}
	if len(d.tail) < tailRunes {
		t.Fatalf("tail trimmed below retained window: %d runes", len(d.tail))
	}
	if !feedChunks(t, d, strings.Repeat("same line\n", 40), 8) {
		t.Fatal("no detection after hysteresis trims")
	}
}

func TestStructuredJSONEntriesDoNotTriggerWordLoop(t *testing.T) {
	// 方案 JSON 的条目共用同一组键名与固定字段 ("op"/"risk"/"requirement_ids"),
	// 只有取值不同。旧判据 ("5 词后缀在窗口里出现 4 次") 会把它误判成词循环,
	// 真退化必须是同一单元**连续**重复。这里锁住: 结构化重复不得触发。
	var b strings.Builder
	b.WriteString(`{"documents":[`)
	for i := 0; i < 60; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"op":"upsert","risk":"claude-go 平台对接风险 %d","requirement_ids":["R%d"]}`, i, i%9+1)
	}
	b.WriteString(`]}`)
	d := New()
	if feedChunks(t, d, b.String(), 64) {
		t.Fatalf("structured JSON triggered %q (detail=%s) at %d runes", d.Reason(), d.Detail(), d.TriggeredAtRunes())
	}
}

func TestContiguousPhraseLoopStillTriggers(t *testing.T) {
	// 与字段实测同形: 7 词组无间隔地反复出现, 必须仍被判定为退化。
	cycle := []string{"Now.", "Write.", "Emit.", "Ok.", "Done.", "Go.", "Next."}
	var b strings.Builder
	// 500 个词: Feed 只在累计 1 KiB 或每 8 次喂入时检查, 文本太短根本走不到
	// 判定点, 测的就不是判据了。
	for i := 0; i < 500; i++ {
		b.WriteString(cycle[i%len(cycle)])
		b.WriteByte(' ')
	}
	text := b.String()
	if ok, period := repeatedWords([]rune(text)); !ok || period != len(cycle) {
		t.Fatalf("repeatedWords = (%v,%d), want (true,%d)", ok, period, len(cycle))
	}
	// 端到端只要求"必被拦下": 同一个 7 词循环在字符层面也是周期的, 因此
	// repeatedChars 往往先于 repeatedWords 命中 —— 两者都是真阳性, 不该
	// 把测试绑死在某一个判据上。
	d := New()
	if !feedChunks(t, d, text, 40) {
		t.Fatal("contiguous phrase loop was not detected")
	}
}
