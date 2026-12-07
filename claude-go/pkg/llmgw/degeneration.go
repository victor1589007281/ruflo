package llmgw

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/anthropic/claude-go/pkg/degeneration"
)

// sseData returns the payload of an SSE data line, accepting both "data: " and
// "data:" (DashScope and a few compatible gateways omit the space).
func sseData(line []byte) ([]byte, bool) {
	if data, ok := bytes.CutPrefix(line, []byte("data: ")); ok {
		return data, true
	}
	if data, ok := bytes.CutPrefix(line, []byte("data:")); ok {
		return bytes.TrimSpace(data), true
	}
	return nil, false
}

// detectDegenerateResponse runs the detector over a complete non-streaming
// response body. It records the reason on rec and reports whether the response
// must be replaced with an error.
func detectDegenerateResponse(body []byte, rec *AccessRecord) bool {
	text := responseText(body)
	if text == "" {
		return false
	}
	d := degeneration.New()
	if !d.Feed(text) {
		return false
	}
	rec.DegenerateReason = d.Reason()
	rec.DegenerateAtRunes = d.TriggeredAtRunes()
	return true
}

// responseText extracts model-authored text from any of the three response
// shapes the gateway forwards: Anthropic content blocks, OpenAI chat choices,
// and OpenAI Responses output items.
func responseText(body []byte) string {
	var raw struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"content"`
		Choices []struct {
			Text    string `json:"text"`
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
		} `json:"choices"`
		Output []struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
		OutputText string `json:"output_text"`
	}
	if json.Unmarshal(body, &raw) != nil {
		return ""
	}

	var b strings.Builder
	for _, c := range raw.Content {
		switch {
		case c.Text != "":
			b.WriteString(c.Text)
			b.WriteByte('\n')
		case c.Thinking != "":
			b.WriteString(c.Thinking)
			b.WriteByte('\n')
		}
	}
	for _, c := range raw.Choices {
		if c.Message.Content != "" {
			b.WriteString(c.Message.Content)
			b.WriteByte('\n')
		}
		if c.Message.ReasoningContent != "" {
			b.WriteString(c.Message.ReasoningContent)
			b.WriteByte('\n')
		}
		if c.Text != "" {
			b.WriteString(c.Text)
			b.WriteByte('\n')
		}
	}
	for _, o := range raw.Output {
		for _, c := range o.Content {
			if c.Text != "" {
				b.WriteString(c.Text)
				b.WriteByte('\n')
			}
		}
	}
	if raw.OutputText != "" {
		b.WriteString(raw.OutputText)
	}
	return b.String()
}

// extractStreamText extracts text/thinking deltas from one SSE data payload.
// It is deliberately shape-tolerant: the gateway is a transparent proxy and
// must not fail a request because an upstream adds a field.
func extractStreamText(data []byte) string {
	var ev struct {
		Type         string          `json:"type"`
		Delta        json.RawMessage `json:"delta"`
		ContentBlock struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"content_block"`
		Choices []struct {
			Text  string `json:"text"`
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"delta"`
		} `json:"choices"`
		Message struct {
			Content []struct {
				Text     string `json:"text"`
				Thinking string `json:"thinking"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(data, &ev) != nil {
		return ""
	}

	var b strings.Builder
	if len(ev.Delta) > 0 {
		var s string
		if json.Unmarshal(ev.Delta, &s) == nil {
			// OpenAI Responses: {"type":"response.output_text.delta","delta":"..."}
			b.WriteString(s)
		} else {
			var d struct {
				Text     string `json:"text"`
				Thinking string `json:"thinking"`
			}
			if json.Unmarshal(ev.Delta, &d) == nil {
				// Anthropic: {"delta":{"type":"text_delta","text":"..."}}
				b.WriteString(d.Text)
				b.WriteString(d.Thinking)
			}
		}
	}
	if ev.ContentBlock.Text != "" {
		b.WriteString(ev.ContentBlock.Text)
	}
	if ev.ContentBlock.Thinking != "" {
		b.WriteString(ev.ContentBlock.Thinking)
	}
	for _, c := range ev.Choices {
		// OpenAI chat: {"choices":[{"delta":{"content":"..."}}]}
		b.WriteString(c.Delta.Content)
		b.WriteString(c.Delta.ReasoningContent)
		b.WriteString(c.Text)
	}
	for _, c := range ev.Message.Content {
		b.WriteString(c.Text)
		b.WriteString(c.Thinking)
	}
	return b.String()
}

// writeDegenerateEvent appends a protocol-appropriate error event to an
// already-started SSE response. The HTTP status is necessarily still 200.
func writeDegenerateEvent(w io.Writer, upstreamPath, reason string, runes int) {
	msg := fmt.Sprintf("output degenerated into a repetition loop (%s) after %d characters; generation stopped",
		reason, runes)
	switch {
	case strings.Contains(upstreamPath, "/messages"):
		writeSSE(w, "error", map[string]any{
			"type":  "error",
			"code":  "degenerate_output",
			"error": map[string]string{"type": "api_error", "message": msg},
		})
	case strings.Contains(upstreamPath, "/responses"):
		writeSSE(w, "error", map[string]any{
			"type":    "error",
			"code":    "degenerate_output",
			"message": msg,
		})
	default:
		// OpenAI chat completions: an error object in a data frame followed by
		// the normal terminator, which is what the SDKs already handle.
		writeSSE(w, "", map[string]any{
			"error": map[string]string{"type": "degenerate_output", "message": msg},
		})
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}
}

// writeDegenerateJSON writes a non-streaming error body. The caller has not
// written the status line yet, so it can return 502 instead of 200.
func writeDegenerateJSON(w io.Writer, upstreamPath, reason string, runes int) {
	msg := fmt.Sprintf("output degenerated into a repetition loop (%s) after %d characters; generation stopped",
		reason, runes)
	var v map[string]any
	if strings.Contains(upstreamPath, "/messages") {
		v = map[string]any{
			"type":  "error",
			"code":  "degenerate_output",
			"error": map[string]string{"type": "api_error", "message": msg},
		}
	} else {
		v = map[string]any{
			"error": map[string]string{"type": "degenerate_output", "message": msg},
		}
	}
	_ = json.NewEncoder(w).Encode(v)
}

func writeSSE(w io.Writer, event string, v any) {
	payload, err := json.Marshal(v)
	if err != nil {
		return
	}
	if event != "" {
		_, _ = fmt.Fprintf(w, "event: %s\n", event)
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\n", payload)
}
