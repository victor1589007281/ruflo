package goal

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ParseEvalVerdict parses an evaluator response with the three-level strategy:
//  1. direct JSON unmarshal;
//  2. strip markdown ```json fences;
//  3. balanced-brace scan for the first complete {...} object.
//
// After parsing, the schema is validated and normalized: ok MUST be an explicit
// boolean; impossible only honored with ok=false; unfinished only with ok=true.
func ParseEvalVerdict(raw string) (EvalVerdict, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return EvalVerdict{}, errors.New("empty evaluator response")
	}
	// Level 1
	if v, err := unmarshalVerdict(s); err == nil {
		return v, nil
	}
	// Level 2: strip code fences (first non-empty block)
	if stripped := stripJSONFences(s); stripped != "" && stripped != s {
		if v, err := unmarshalVerdict(stripped); err == nil {
			return v, nil
		}
	}
	// Level 3: balanced brace scan
	if obj := extractBalancedJSON(s); obj != "" {
		if v, err := unmarshalVerdict(obj); err == nil {
			return v, nil
		}
	}
	return EvalVerdict{}, errors.New("invalid evaluator JSON")
}

func stripJSONFences(s string) string {
	idx := strings.Index(s, "```")
	for idx >= 0 {
		rest := s[idx+3:]
		nl := strings.IndexByte(rest, '\n')
		if nl < 0 {
			return ""
		}
		body := rest[nl+1:]
		end := strings.Index(body, "```")
		if end < 0 {
			return ""
		}
		block := strings.TrimSpace(body[:end])
		if block != "" {
			return block
		}
		after := body[end+3:]
		idx = strings.Index(after, "```")
		if idx >= 0 {
			idx += len(s) - len(after)
			// fall through with absolute index
			rest = s[idx+3:]
			nl = strings.IndexByte(rest, '\n')
			if nl < 0 {
				return ""
			}
			body = rest[nl+1:]
			end = strings.Index(body, "```")
			if end < 0 {
				return ""
			}
			block = strings.TrimSpace(body[:end])
			if block != "" {
				return block
			}
			break
		}
		break
	}
	return ""
}

func extractBalancedJSON(s string) string {
	depth := 0
	start := -1
	inStr := false
	escaped := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inStr {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			if depth > 0 {
				depth--
				if depth == 0 && start >= 0 {
					return s[start : i+1]
				}
			}
		}
	}
	return ""
}

func unmarshalVerdict(s string) (EvalVerdict, error) {
	var raw struct {
		Parts      []EvalPart `json:"parts"`
		Failing    string     `json:"failing"`
		Ok         *bool      `json:"ok"`
		Reason     string     `json:"reason"`
		Impossible bool       `json:"impossible"`
		Unfinished bool       `json:"unfinished"`
	}
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return EvalVerdict{}, err
	}
	if raw.Ok == nil {
		return EvalVerdict{}, errors.New("ok field missing or not boolean")
	}
	v := EvalVerdict{
		Parts:      raw.Parts,
		Failing:    raw.Failing,
		Ok:         raw.Ok,
		Reason:     strings.TrimSpace(raw.Reason),
		Impossible: raw.Impossible,
		Unfinished: raw.Unfinished,
	}
	if v.Reason == "" {
		if v.OkValue() {
			v.Reason = "condition satisfied"
		} else {
			v.Reason = "condition not satisfied"
		}
	}
	if v.OkValue() {
		v.Impossible = false
	} else {
		v.Unfinished = false
		v.Insufficient = IsInsufficientReason(v.Reason)
	}
	return v, nil
}

// TruncateTranscript applies head/tail preservation when transcript exceeds the
// budget: keep the first message (goal activation) and the last K messages with
// an explicit elision marker.
func TruncateTranscript(msgs []Message, maxChars, keepTail int) []Message {
	if maxChars <= 0 || keepTail <= 0 {
		keepTail = 40
	}
	total := 0
	for _, m := range msgs {
		total += len(m.Content)
	}
	if maxChars <= 0 || total <= maxChars {
		return msgs
	}
	if len(msgs) <= keepTail+1 {
		return msgs
	}
	out := make([]Message, 0, keepTail+2)
	out = append(out, msgs[0])
	out = append(out, Message{Role: "user", Content: "[transcript middle elided by goal evaluator for context budget]"})
	out = append(out, msgs[len(msgs)-keepTail:]...)
	// Trim oversized tail messages from the head until under budget.
	budget := maxChars
	for _, m := range out {
		budget -= len(m.Content)
	}
	for i := 2; i < len(out) && budget < 0; i++ {
		over := -budget
		if over >= len(out[i].Content) {
			budget += len(out[i].Content)
			out[i].Content = "[elided]"
			continue
		}
		cut := len(out[i].Content) - over
		if cut < len(out[i].Content) {
			out[i].Content = "[…]" + out[i].Content[cut:]
		}
		budget = 0
	}
	return out
}

// PrepareEvalRequestFromState builds the PrepareEvalRequest given transcript
// messages and state.
func PrepareEvalRequestFromState(st GoalState, msgs []Message, model, sessionID, cwd, permMode, transcriptPath, lastAssistant string) PrepareEvalRequest {
	tail := TruncateTranscript(msgs, 180_000, 40)
	// Stable prompt id per goal evaluation turn (changes each evaluation, stable on retries).
	sum := sha1.Sum([]byte(fmt.Sprintf("%s|%s|%d|%d", sessionID, st.GoalID, st.TurnsWorked, st.LastCompletedSeq)))
	promptID := fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
	return PrepareEvalRequest{
		Condition:            st.Condition,
		TurnsWorked:          st.TurnsWorked,
		StopHookActive:       st.TurnsWorked > 1 || st.LastCompletedSeq > 1,
		LastAssistantMessage: lastAssistant,
		TranscriptMessages:   tail,
		Model:                model,
		PromptID:             promptID,
		SessionID:            sessionID,
		Cwd:                  cwd,
		PermissionMode:       permMode,
		TranscriptPath:       transcriptPath,
	}
}

// CorePrepareEval is the pure prepare-eval implementation shared with the
// webapp local RC bridge via /internal/goal/v1/prepare-eval.
func CorePrepareEval(req PrepareEvalRequest) (PrepareEvalResponse, error) {
	stopJSON, err := BuildStopHookInput(req)
	if err != nil {
		return PrepareEvalResponse{}, err
	}
	msgs := req.TranscriptMessages
	if len(msgs) == 0 && strings.TrimSpace(req.TranscriptTail) != "" {
		msgs = []Message{{Role: "user", Content: req.TranscriptTail}}
	}
	// Ensure alternating-role-friendly representation: keep native roles.
	transcript := TruncateTranscript(msgs, 180_000, 40)
	outMsgs := make([]Message, 0, len(transcript)+1)
	outMsgs = append(outMsgs, transcript...)
	outMsgs = append(outMsgs, Message{
		Role:    "user",
		Content: BuildEvalUserPrompt(req.Condition, req.TurnsWorked, stopJSON),
	})
	outMsgs = append(outMsgs, req.Correction...)
	return PrepareEvalResponse{
		SystemPrompt: EvalSystemPrompt,
		Messages:     outMsgs,
		MaxTokens:    32768,
		TimeoutSec:   30,
		Tools:        []any{},
		StopHookJSON: stopJSON,
	}, nil
}

// EvalHTTPClient is the evaluator transport used by the claude-go controller.
type EvalHTTPClient interface {
	Evaluate(ctx context.Context, req PrepareEvalRequest, timeout time.Duration) (EvalHTTPResult, error)
}

// AnthropicEvalClient sends a tools-less /v1/messages request to the gateway.
type AnthropicEvalClient struct {
	BaseURL string
	APIKey  string
	Model   string
	Headers map[string]string
	Client  *http.Client
}

func (c *AnthropicEvalClient) Evaluate(ctx context.Context, req PrepareEvalRequest, timeout time.Duration) (EvalHTTPResult, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	prep, err := CorePrepareEval(req)
	if err != nil {
		return EvalHTTPResult{}, err
	}
	body := map[string]any{
		"model":      firstNonEmpty(req.Model, c.Model),
		"max_tokens": prep.MaxTokens,
		"system": []map[string]any{
			{"type": "text", "text": prep.SystemPrompt, "cache_control": map[string]any{"type": "ephemeral"}},
		},
		"messages": prep.Messages,
		"stream":   false,
	}
	b, _ := json.Marshal(body)
	u := strings.TrimRight(c.BaseURL, "/")
	if !strings.HasSuffix(u, "/v1/messages") {
		u += "/v1/messages"
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return EvalHTTPResult{}, err
	}
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("anthropic-version", "2023-06-01")
	if c.APIKey != "" {
		httpReq.Header.Set("x-api-key", c.APIKey)
		httpReq.Header.Set("authorization", "Bearer "+c.APIKey)
	}
	for k, v := range c.Headers {
		httpReq.Header.Set(k, v)
	}
	cli := c.Client
	if cli == nil {
		cli = &http.Client{}
	}
	start := time.Now()
	resp, err := cli.Do(httpReq)
	lat := time.Since(start).Milliseconds()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return EvalHTTPResult{TimedOut: true, LatencyMs: lat}, nil
		}
		return EvalHTTPResult{HTTPStatus: 0, RawBody: err.Error(), LatencyMs: lat}, nil
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		ra := parseRetryAfterHeader(resp.Header.Get("Retry-After"))
		return EvalHTTPResult{HTTPStatus: resp.StatusCode, RawBody: string(rb), LatencyMs: lat, RetryAfterSec: ra}, nil
	}
	text := extractAnthropicText(rb)
	return EvalHTTPResult{HTTPStatus: resp.StatusCode, RawBody: text, LatencyMs: lat}, nil
}

func extractAnthropicText(b []byte) string {
	var resp struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(b, &resp); err == nil && len(resp.Content) > 0 {
		var sb strings.Builder
		for _, c := range resp.Content {
			if c.Type == "text" || c.Type == "" {
				sb.WriteString(c.Text)
			}
		}
		if sb.Len() > 0 {
			return sb.String()
		}
	}
	return string(b)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// EvalWithCorrection evaluates and performs one same-prefix correction retry
// when the response cannot be parsed. It returns the parsed verdict, raw
// result, and whether the verdict is valid.
func EvalWithCorrection(ctx context.Context, client EvalHTTPClient, req PrepareEvalRequest, timeout time.Duration) (EvalVerdict, EvalHTTPResult, error) {
	if client == nil {
		return EvalVerdict{}, EvalHTTPResult{}, fmt.Errorf("goal: evaluator client not configured")
	}
	res, err := client.Evaluate(ctx, req, timeout)
	if err != nil {
		return EvalVerdict{}, res, err
	}
	if res.TimedOut {
		return EvalVerdict{}, res, nil
	}
	if res.HTTPStatus != 0 && (res.HTTPStatus < 200 || res.HTTPStatus >= 300) {
		return EvalVerdict{}, res, fmt.Errorf("evaluator http %d", res.HTTPStatus)
	}
	v, perr := ParseEvalVerdict(res.RawBody)
	if perr == nil {
		return v, res, nil
	}
	// One same-prefix correction retry.
	req2 := req
	req2.Correction = append([]Message(nil), req.Correction...)
	req2.Correction = append(req2.Correction,
		Message{Role: "assistant", Content: res.RawBody},
		Message{Role: "user", Content: EvalCorrectionPrompt},
	)
	res2, err2 := client.Evaluate(ctx, req2, timeout)
	if err2 != nil {
		return EvalVerdict{}, res2, err2
	}
	if res2.TimedOut {
		return EvalVerdict{}, res2, nil
	}
	if res2.HTTPStatus != 0 && (res2.HTTPStatus < 200 || res2.HTTPStatus >= 300) {
		return EvalVerdict{}, res2, fmt.Errorf("evaluator http %d", res2.HTTPStatus)
	}
	v2, perr2 := ParseEvalVerdict(res2.RawBody)
	if perr2 != nil {
		return EvalVerdict{}, res2, fmt.Errorf("invalid evaluator response: %w", perr2)
	}
	return v2, res2, nil
}

// parseRetryAfterHeader parses HTTP Retry-After seconds or HTTP-date into seconds.
func parseRetryAfterHeader(v string) int {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return n
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := int(time.Until(t).Seconds()); d > 0 {
			return d
		}
	}
	return 0
}

// parseRetryAfterText extracts retry-after seconds from an API error body/message.
func parseRetryAfterText(s string) int {
	lower := strings.ToLower(s)
	for _, key := range []string{`"retry_after"`, `"retryafter"`, "retry-after:", "retry_after:"} {
		if i := strings.Index(lower, key); i >= 0 {
			rest := lower[i+len(key):]
			rest = strings.TrimLeft(rest, " :\"")
			j := 0
			for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
				j++
			}
			if j > 0 {
				if n, err := strconv.Atoi(rest[:j]); err == nil && n > 0 {
					return n
				}
			}
		}
	}
	return 0
}
