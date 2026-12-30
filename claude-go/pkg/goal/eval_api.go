package goal

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/types"
)

// MessageSender is the narrow api.Client surface used by APIClientEval.
type MessageSender interface {
	SendMessage(ctx context.Context, messages []types.APIMessage, systemPrompt []string, tools []types.APITool, maxTokens int, opts ...types.RequestOptions) (*types.APIResponse, error)
}

// APIClientEval evaluates goal conditions through the process's configured
// model client (protocol-aware: anthropic/openai/responses all work).
type APIClientEval struct {
	Client MessageSender
}

func (a *APIClientEval) Evaluate(ctx context.Context, req PrepareEvalRequest, timeout time.Duration) (EvalHTTPResult, error) {
	if a == nil || a.Client == nil {
		return EvalHTTPResult{}, errors.New("goal: evaluator client not configured")
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	prep, err := CorePrepareEval(req)
	if err != nil {
		return EvalHTTPResult{}, err
	}
	msgs := buildAPIMessages(prep.Messages)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	sender := a.Client
	if req.Model != "" {
		if wm, ok := a.Client.(interface{ WithModel(string) *api.Client }); ok {
			sender = wm.WithModel(req.Model)
		}
	}
	opts := types.RequestOptions{Thinking: json.RawMessage(`{"type":"disabled"}`)}
	resp, err := sender.SendMessage(ctx, msgs, []string{prep.SystemPrompt}, nil, prep.MaxTokens, opts)
	lat := time.Since(start).Milliseconds()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return EvalHTTPResult{TimedOut: true, LatencyMs: lat}, nil
		}
		msg := err.Error()
		status := 502
		lower := strings.ToLower(msg)
		switch {
		case strings.Contains(lower, "429") || strings.Contains(lower, "rate limit"):
			status = 429
		case strings.Contains(lower, "401"):
			status = 401
		case strings.Contains(lower, "403"):
			status = 403
		case strings.Contains(lower, "529") || strings.Contains(lower, "overloaded"):
			status = 529
		}
		return EvalHTTPResult{HTTPStatus: status, RawBody: msg, LatencyMs: lat, RetryAfterSec: parseRetryAfterText(msg)}, nil
	}
	var sb strings.Builder
	if resp != nil {
		for _, b := range resp.Content {
			if b.Type == types.ContentBlockText || b.Type == "" {
				sb.WriteString(b.Text)
			}
		}
	}
	return EvalHTTPResult{HTTPStatus: 200, RawBody: sb.String(), LatencyMs: lat}, nil
}

func buildAPIMessages(msgs []Message) []types.APIMessage {
	type part struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	var out []types.APIMessage
	var curRole string
	var curParts []part
	flush := func() {
		if curRole == "" {
			return
		}
		b, _ := json.Marshal(curParts)
		out = append(out, types.APIMessage{Role: curRole, Content: b})
		curRole = ""
		curParts = nil
	}
	for _, m := range msgs {
		role := m.Role
		if role != "assistant" {
			role = "user"
		}
		if curRole != "" && curRole != role {
			flush()
		}
		curRole = role
		curParts = append(curParts, part{Type: "text", Text: m.Content})
	}
	flush()
	if len(out) == 0 {
		out = append(out, types.APIMessage{Role: "user", Content: json.RawMessage(`[{"type":"text","text":""}]`)})
	}
	return out
}
