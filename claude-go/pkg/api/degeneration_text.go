package api

import "github.com/anthropic/claude-go/pkg/types"

// streamDeltaText extracts the model-authored text from one decoded SSE delta.
//
// Tool input JSON is deliberately excluded: a long tool argument (a generated
// file, a list of records) legitimately repeats structural tokens, and cutting
// the stream there would break valid tool calls. Thinking is included because
// some models put the entire answer in a thinking block.
func streamDeltaText(d types.StreamDelta) string {
	if d.Delta != nil {
		if d.Delta.Text != "" {
			return d.Delta.Text
		}
		if d.Delta.Thinking != "" {
			return d.Delta.Thinking
		}
	}
	if d.ContentBlock != nil {
		if d.ContentBlock.Text != "" {
			return d.ContentBlock.Text
		}
		if d.ContentBlock.Thinking != "" {
			return d.ContentBlock.Thinking
		}
	}
	return ""
}

// responseText extracts model-authored text from a non-streaming response.
func responseText(resp *types.APIResponse) string {
	if resp == nil {
		return ""
	}
	var out []byte
	for _, block := range resp.Content {
		switch block.Type {
		case types.ContentBlockText:
			out = append(out, block.Text...)
		case types.ContentBlockThinking:
			out = append(out, block.Thinking...)
		}
		out = append(out, '\n')
	}
	return string(out)
}
