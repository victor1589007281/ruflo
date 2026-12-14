package api

import (
	"fmt"

	"github.com/anthropic/claude-go/pkg/degeneration"
)

// newDegenerateOutputError 从守卫取原因/位置/尾部样本。样本只留尾部 160 个
// 字符: 够看清重复单元 (表格行、验收条目、或真正的词循环), 又不会把整段
// 50 KiB 长文塞进错误串。
func newDegenerateOutputError(guard *degeneration.Detector) *DegenerateOutputError {
	return &DegenerateOutputError{
		Reason: guard.Reason(),
		Runes:  guard.TriggeredAtRunes(),
		Sample: guard.Sample(400),
		Detail: guard.Detail(),
	}
}

// DegenerateOutputError reports that the model fell into a repetition loop and
// the client stopped reading the response. It is a terminal condition: retrying
// the same prompt with the same model tends to reproduce the loop, so the engine
// must not route it through the normal retry/fallback path.
type DegenerateOutputError struct {
	// Reason is "lines" or "words" from pkg/degeneration.
	Reason string
	// Runes is how many decoded runes had been seen when the detector fired.
	Runes int
	// Sample is the trailing text at the moment of detection (escaped, bounded).
	// 没有它, 报告只能说明"重复了 words", 无法判断是真循环还是长文档里的
	// 结构化重复 (表格/验收条目) —— 这两种情形的处置完全相反。
	Sample string
	// Detail 是守卫给出的补充信息, 例如词循环的周期 "period=7"。
	Detail string
}

func (e *DegenerateOutputError) Error() string {
	if e == nil {
		return "degenerate model output"
	}
	msg := fmt.Sprintf("degenerate model output: repeated %s after %d characters; generation stopped",
		e.Reason, e.Runes)
	if e.Detail != "" {
		msg += "; " + e.Detail
	}
	if e.Sample != "" {
		msg += fmt.Sprintf("; tail=%q", e.Sample)
	}
	return msg
}
