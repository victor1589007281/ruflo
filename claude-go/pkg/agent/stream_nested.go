package agent

import (
	"encoding/json"
	"strings"

	"github.com/anthropic/claude-go/pkg/contextasm"
	"github.com/anthropic/claude-go/pkg/types"
)

// NestedStreamResult is collected from a nested agent's SubmitStream event feed.
// It mirrors what the non-streaming SubmitMessage path returns (assistant text)
// plus usage/tool metrics and Claude-style transcript lines for Dynamic Workflow.
type NestedStreamResult struct {
	Text            string
	Tokens          int // cumulative billing total = Usage.TotalTokens
	ToolUses        int
	ToolResultBytes int
	Usage           types.UsageStats
	Transcript      [][]byte
	// Compactions is the number of context compaction windows opened by this
	// subagent engine (0 when none). Used by Dynamic Workflow observability.
	Compactions int
	// ContextAssembly records the pre-call Context Assembler result for this
	// subagent when enabled (nil when the assembler was not invoked).
	ContextAssembly *contextasm.Stats
	// Runtime observation for the Dynamic Workflow optimizations. Zero-valued
	// with Enabled=false when the corresponding feature is not enabled.
	PrefixFreeze     types.PrefixFreezeStats
	AutoHandoff      types.AutoHandoffStats
	WorkingState     types.WorkingStateStats
	Runaway          types.RunawayStats
	GoalContinuation types.GoalContinuationStats
	Err              error
}

// ConsumeNestedStream drains a nested agent's stream channel, forwarding raw
// stream events to opts.OnEvent and collecting final text + usage.
func ConsumeNestedStream(streamCh <-chan types.StreamEvent, opts RunOptions) NestedStreamResult {
	var all, last strings.Builder
	res := NestedStreamResult{}
	seenMessageIDs := make(map[string]struct{})
	emit := func(ev types.StreamEvent) {
		if opts.OnEvent != nil {
			opts.OnEvent(ev)
		}
	}
	for ev := range streamCh {
		switch ev.Kind {
		case types.StreamEventToolStart:
			res.ToolUses++
			emit(ev)
		case types.StreamEventToolDone:
			if ev.ToolResultBytes > 0 {
				res.ToolResultBytes += ev.ToolResultBytes
			} else {
				res.ToolResultBytes += len(ev.ToolResult)
			}
			emit(ev)
		case types.StreamEventMessageDone:
			msg := ev.Message
			if msg == nil {
				continue
			}
			var b strings.Builder
			for _, blk := range msg.Content {
				if blk.Type == types.ContentBlockText {
					b.WriteString(blk.Text)
				}
			}
			text := b.String()
			if text != "" {
				all.WriteString(text)
				last.Reset()
				last.WriteString(text)
			}
			if msg.Usage != nil {
				// Deduplicate by message UUID: replayed/merged stream frames for
				// the same assistant response must not be billed twice.
				dup := false
				if msg.UUID != "" {
					if _, ok := seenMessageIDs[msg.UUID]; ok {
						dup = true
					} else {
						seenMessageIDs[msg.UUID] = struct{}{}
					}
				}
				if !dup {
					res.Usage.AddCall(msg.Usage)
					res.Tokens = res.Usage.TotalTokens
				}
			}
			if line, err := json.Marshal(map[string]any{
				"type": "assistant",
				"message": map[string]any{
					"role":    "assistant",
					"content": msg.Content,
				},
			}); err == nil {
				res.Transcript = append(res.Transcript, line)
			}
			if msg.IsApiErrorMessage && res.Err == nil {
				msgText := strings.TrimSpace(msg.ApiError)
				if msgText == "" {
					msgText = strings.TrimSpace(text)
				}
				if msgText == "" {
					msgText = "subagent API error"
				}
				res.Err = &nestedAPIError{msg: msgText}
			}
			emit(ev)
		case types.StreamEventError:
			if ev.Error != nil && res.Err == nil {
				res.Err = ev.Error
			}
			emit(ev)
		}
	}
	if opts.ReturnFinalText {
		res.Text = last.String()
	} else {
		res.Text = all.String()
	}
	return res
}

type nestedAPIError struct{ msg string }

func (e *nestedAPIError) Error() string { return e.msg }
