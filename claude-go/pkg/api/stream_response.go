package api

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/anthropic/claude-go/pkg/types"
)

// SendMessageStream performs the existing StreamMessage request and aggregates its
// deltas into the same response shape used by SendMessage. It is intended for
// callers that need streaming transport semantics (notably progress/TTFB) but do
// not expose token-by-token output themselves.
//
// StreamMessage still owns HTTP retries, metrics, degeneration checks, and stream
// integrity validation. This adapter does not hide transport or aggregation errors
// and never executes tool_use blocks.
func (c *Client) SendMessageStream(
	ctx context.Context,
	messages []types.APIMessage,
	systemPrompt []string,
	tools []types.APITool,
	maxTokens int,
	opts ...types.RequestOptions,
) (*types.APIResponse, error) {
	eventCh, errCh := c.StreamMessage(ctx, messages, systemPrompt, tools, maxTokens, opts...)
	acc := newStreamResponseAccumulator()
	for event := range eventCh {
		acc.add(event)
	}
	var streamErr error
	for err := range errCh {
		if err != nil && streamErr == nil {
			streamErr = err
		}
	}
	if streamErr != nil {
		return nil, streamErr
	}
	resp := acc.response()
	if resp.Model == "" {
		resp.Model = c.Model
	}
	return resp, nil
}

type streamBlockAccumulator struct {
	block types.ContentBlock
	text  strings.Builder
	args  strings.Builder
}

type streamResponseAccumulator struct {
	resp   types.APIResponse
	usage  types.Usage
	blocks map[int]*streamBlockAccumulator
	order  []int
}

func newStreamResponseAccumulator() *streamResponseAccumulator {
	return &streamResponseAccumulator{
		resp:   types.APIResponse{Type: "message", Role: "assistant"},
		blocks: make(map[int]*streamBlockAccumulator),
	}
}

func (a *streamResponseAccumulator) add(event types.StreamDelta) {
	switch event.Type {
	case "message_start":
		if event.Message != nil {
			a.resp.ID = event.Message.ID
			if event.Message.Type != "" {
				a.resp.Type = event.Message.Type
			}
			if event.Message.Role != "" {
				a.resp.Role = event.Message.Role
			}
			a.resp.Model = event.Message.Model
			a.resp.StopReason = event.Message.StopReason
			// Some compatible gateways fill content in message_start and then send
			// deltas without content_block_start. Seed those blocks so their text is
			// not lost; a later regular block_start replaces the seeded value.
			for i, block := range event.Message.Content {
				a.order = append(a.order, i)
				acc := &streamBlockAccumulator{block: block}
				switch block.Type {
				case types.ContentBlockText:
					acc.text.WriteString(block.Text)
				case types.ContentBlockThinking:
					acc.text.WriteString(block.Thinking)
				case types.ContentBlockServerToolResult:
					acc.text.WriteString(block.Content)
				}
				a.blocks[i] = acc
			}
			mergeStreamUsage(&a.usage, event.Message.Usage)
		}
	case "content_block_start":
		if event.ContentBlock == nil {
			return
		}
		if _, exists := a.blocks[event.Index]; !exists {
			a.order = append(a.order, event.Index)
		}
		b := &streamBlockAccumulator{block: *event.ContentBlock}
		// Most Anthropic streams start with an empty text/thinking block. Keeping
		// an initial value also makes translated streams that fill block_start
		// equivalent to their non-streaming response.
		switch b.block.Type {
		case types.ContentBlockText:
			b.text.WriteString(b.block.Text)
		case types.ContentBlockThinking:
			b.text.WriteString(b.block.Thinking)
		case types.ContentBlockServerToolResult:
			b.text.WriteString(b.block.Content)
		}
		a.blocks[event.Index] = b
	case "content_block_delta":
		if event.Delta == nil {
			return
		}
		b := a.blockForDelta(event.Index, event.Delta.Type)
		switch event.Delta.Type {
		case "text_delta":
			b.text.WriteString(event.Delta.Text)
		case "thinking_delta":
			b.text.WriteString(event.Delta.Thinking)
		case "input_json_delta":
			b.args.WriteString(event.Delta.PartialJSON)
		}
		if event.Delta.StopReason != "" {
			a.resp.StopReason = event.Delta.StopReason
		}
	case "message_delta":
		mergeStreamUsage(&a.usage, event.Usage)
		if event.Delta != nil && event.Delta.StopReason != "" {
			a.resp.StopReason = event.Delta.StopReason
		}
	default:
		// Some compatible gateways put stop_reason on a terminal event with a
		// different type. Preserve it rather than making aggregation lossy.
		if event.Delta != nil && event.Delta.StopReason != "" {
			a.resp.StopReason = event.Delta.StopReason
		}
	}
}

func (a *streamResponseAccumulator) blockForDelta(index int, deltaType string) *streamBlockAccumulator {
	if b := a.blocks[index]; b != nil {
		return b
	}
	b := &streamBlockAccumulator{}
	switch deltaType {
	case "text_delta":
		b.block.Type = types.ContentBlockText
	case "thinking_delta":
		b.block.Type = types.ContentBlockThinking
	case "input_json_delta":
		b.block.Type = types.ContentBlockToolUse
	}
	a.blocks[index] = b
	a.order = append(a.order, index)
	return b
}

func (a *streamResponseAccumulator) response() *types.APIResponse {
	resp := a.resp
	if len(a.order) > 0 {
		resp.Content = make([]types.ContentBlock, 0, len(a.order))
		sort.Ints(a.order)
		for _, index := range a.order {
			b := a.blocks[index]
			block := b.block
			switch block.Type {
			case types.ContentBlockText:
				block.Text = b.text.String()
			case types.ContentBlockThinking:
				block.Thinking = b.text.String()
			case types.ContentBlockToolUse, types.ContentBlockServerToolUse:
				if b.args.Len() > 0 {
					// 与其它协议入口一致走 normalizeJSONArgs: 畸形 partial_json (如双左花括号) 若直接塞进
					// RawMessage，会让后续 messagesToAPI 的 json.Marshal 失败并把 content 序列化成 null。
					block.Input = json.RawMessage(normalizeJSONArgs(b.args.String()))
				} else if len(block.Input) == 0 {
					block.Input = json.RawMessage(`{}`)
				}
			case types.ContentBlockServerToolResult:
				block.Content = b.text.String()
			}
			resp.Content = append(resp.Content, block)
		}
	}
	if a.usage != (types.Usage{}) {
		usage := a.usage
		resp.Usage = &usage
	}
	return &resp
}

// Usage in message_delta is a cumulative snapshot, not an additional amount.
// Non-zero fields therefore replace the previous snapshot while zero fields leave
// message_start values intact (compatible gateways often omit input there).
func mergeStreamUsage(dst *types.Usage, src *types.Usage) {
	if dst == nil || src == nil {
		return
	}
	if src.InputTokens > 0 {
		dst.InputTokens = src.InputTokens
	}
	if src.OutputTokens > 0 {
		dst.OutputTokens = src.OutputTokens
	}
	if src.CacheReadInputTokens > 0 {
		dst.CacheReadInputTokens = src.CacheReadInputTokens
	}
	if src.CacheCreationInputTokens > 0 {
		dst.CacheCreationInputTokens = src.CacheCreationInputTokens
	}
}
