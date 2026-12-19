package main

import (
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/gatewaytelemetry"
	"github.com/anthropic/claude-go/pkg/types"
)

// responsesWSFeatureID 是遥测里的特性标识，与 webapp 引擎特性注册表一致。
const responsesWSFeatureID = "responses_ws"

// responsesWSFeatureEvent 是一次 Responses WebSocket 别名请求的检测与质量事件。
// 只记录观测元数据，不记录请求体、响应正文或鉴权信息。
type responsesWSFeatureEvent struct {
	gatewaytelemetry.Event

	RequestID string `json:"request_id"`
	SessionID string `json:"session_id,omitempty"`
	App       string `json:"app"`

	RequestedModel string `json:"requested_model,omitempty"`
	Model          string `json:"model"`
	Resolved       string `json:"resolved"`
	Alias          string `json:"alias,omitempty"`
	AliasOf        string `json:"alias_of,omitempty"`
	Provider       string `json:"provider,omitempty"`
	Protocol       string `json:"protocol,omitempty"`

	ConfiguredTransport string `json:"configured_transport"`
	DispatchTransport   string `json:"dispatch_transport"`
	ActualTransport     string `json:"actual_transport"`

	Stream           bool   `json:"stream"`
	Status           string `json:"status"`  // success | retry_success | error | cancelled
	Quality          string `json:"quality"` // ok | empty | truncated | refusal | degenerate | error | cancelled
	DownstreamStatus int    `json:"downstream_status"`
	UpstreamStatus   int    `json:"upstream_status"`
	ErrorKind        string `json:"error_kind,omitempty"`
	ErrorMessage     string `json:"error_message,omitempty"`
	StopReason       string `json:"stop_reason,omitempty"`

	DurationMs int64   `json:"duration_ms"`
	TTFTMs     float64 `json:"ttft_ms"`

	InputTokens         int  `json:"input_tokens"`
	InputEstimated      bool `json:"input_estimated"`
	OutputTokens        int  `json:"output_tokens"`
	CacheReadTokens     int  `json:"cache_read_tokens"`
	CacheCreationTokens int  `json:"cache_creation_tokens"`
	OutputChars         int  `json:"output_chars"`
	ThinkingChars       int  `json:"thinking_chars"`
	ToolCalls           int  `json:"tool_calls"`

	UsedWS          bool   `json:"used_ws"`
	FallbackHTTP    bool   `json:"fallback_http"`
	FallbackReason  string `json:"fallback_reason,omitempty"`
	WSDelta         bool   `json:"ws_delta"`
	WSEphemeral     bool   `json:"ws_ephemeral"`
	WSAttempts      int    `json:"ws_attempts"`
	ItemsSent       int    `json:"items_sent"`
	ItemsTotal      int    `json:"items_total"`
	ItemsSaved      int    `json:"items_saved"`
	WSSessionID     string `json:"ws_session_id,omitempty"`
	WSResponseID    string `json:"ws_response_id,omitempty"`
	WSUpstreamState string `json:"ws_upstream_state,omitempty"`
	Retries         int    `json:"retries"`
	Degraded        bool   `json:"degraded"`
}

// setFeatureContext 在模型解析完成、真正分派前补齐特性检测所需的元数据。
func (t *gatewayRequestTrace) setFeatureContext(alias, resolved, aliasOf, provider, protocol, configured, dispatch, app, sessionID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.alias = alias
	t.resolved = firstNonEmpty(resolved, t.resolved)
	t.aliasOf = aliasOf
	t.provider = provider
	t.protocol = protocol
	t.transport = configured
	t.dispatch = firstNonEmpty(dispatch, configured)
	t.app = app
	if sessionID != "" {
		t.sessionID = sessionID
	}
	t.mu.Unlock()
}

func (t *gatewayRequestTrace) setDispatchTransport(transport string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.dispatch = transport
	t.mu.Unlock()
}

func (t *gatewayRequestTrace) addOutput(textChars, thinkingChars, toolCalls int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.outputChars += textChars
	t.thinkingChars += thinkingChars
	t.toolCalls += toolCalls
	t.mu.Unlock()
}

// observeDeltaOutput 统计转发给下游的流式输出规模，用于质量判定（空回复/工具调用）。
func observeDeltaOutput(t *gatewayRequestTrace, d types.StreamDelta) {
	if t == nil {
		return
	}
	switch d.Type {
	case "content_block_start":
		if d.ContentBlock != nil && d.ContentBlock.Type == types.ContentBlockToolUse {
			t.addOutput(0, 0, 1)
		}
	case "content_block_delta":
		if d.Delta == nil {
			return
		}
		t.addOutput(utf8.RuneCountInString(d.Delta.Text), utf8.RuneCountInString(d.Delta.Thinking), 0)
	}
}

// observeResponseOutput 统计非流式完整响应的输出规模。
func observeResponseOutput(t *gatewayRequestTrace, resp *types.APIResponse) {
	if t == nil || resp == nil {
		return
	}
	var text, thinking, tools int
	for _, b := range resp.Content {
		text += utf8.RuneCountInString(b.Text)
		thinking += utf8.RuneCountInString(b.Thinking)
		if b.Type == types.ContentBlockToolUse {
			tools++
		}
	}
	t.addOutput(text, thinking, tools)
}

func requestSessionHeader(r *http.Request) string {
	if r == nil {
		return ""
	}
	v := strings.TrimSpace(r.Header.Get(claudeSessionHeader))
	if len(v) > 200 {
		v = v[:200]
	}
	return v
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (g *gateway) recordFeatureEvent(tr *gatewayRequestTrace, downstreamStatus int, started time.Time) {
	if g == nil || g.featureStore == nil || tr == nil {
		return
	}
	now := time.Now()
	ev := tr.featureEvent(g.featureStore, downstreamStatus, started, now)
	if ev == nil {
		return
	}
	if err := g.featureStore.Append(*ev); err != nil {
		log.Printf("[anthropic-gateway] feature_telemetry_write_failed feature=%s request_id=%s err=%v", responsesWSFeatureID, tr.id, err)
	}
}

func (t *gatewayRequestTrace) featureEvent(store *gatewaytelemetry.Store, downstreamStatus int, started, now time.Time) *responsesWSFeatureEvent {
	t.mu.Lock()
	requestedModel := t.requestedModel
	model := t.model
	resolved := t.resolved
	alias := t.alias
	aliasOf := t.aliasOf
	provider := t.provider
	protocol := t.protocol
	configured := t.transport
	dispatch := t.dispatch
	app := t.app
	sessionID := t.sessionID
	stream := t.stream
	upstreamStatus := t.upstreamStatus
	apiSeen := t.apiSeen
	rec := t.apiRec
	outputChars := t.outputChars
	thinkingChars := t.thinkingChars
	toolCalls := t.toolCalls
	t.mu.Unlock()

	obs := rec.ResponsesWS
	isWSFeature := strings.EqualFold(configured, api.ProtocolOpenAIResponsesWS) ||
		strings.EqualFold(dispatch, api.ProtocolOpenAIResponsesWS) ||
		obs != nil || strings.EqualFold(rec.Transport, api.ProtocolOpenAIResponsesWS)
	if !isWSFeature {
		return nil
	}

	actual := strings.TrimSpace(rec.Transport)
	if actual == "" {
		actual = firstNonEmpty(dispatch, configured)
	}
	if obs != nil && obs.UsedWS {
		actual = api.ProtocolOpenAIResponsesWS
	}

	status := "success"
	if apiSeen {
		if strings.TrimSpace(rec.Status) != "" {
			status = rec.Status
		} else if rec.ErrorKind != "" {
			status = "error"
		}
	} else if downstreamStatus == 0 {
		status = "cancelled"
	} else if downstreamStatus >= 400 {
		status = "error"
	}

	stopReason := rec.StopReason
	quality := "ok"
	switch {
	case status == "cancelled":
		quality = "cancelled"
	case status == "error":
		switch rec.ErrorKind {
		case "degenerate_output":
			quality = "degenerate"
		case "refusal":
			quality = "refusal"
		default:
			quality = "error"
		}
	case stopReason == "max_tokens":
		quality = "truncated"
	case stopReason == "refusal":
		quality = "refusal"
	case outputChars+thinkingChars == 0 && toolCalls == 0:
		quality = "empty"
	}

	wsAttempts, itemsSent, itemsTotal, itemsSaved := 0, 0, 0, 0
	usedWS, fallbackHTTP, fallbackReason := false, false, ""
	wsDelta, wsEphemeral := false, false
	wsSessionID, wsResponseID, wsUpstreamState := "", "", ""
	if obs != nil {
		usedWS = obs.UsedWS
		fallbackHTTP = obs.FallbackHTTP
		fallbackReason = obs.FallbackReason
		wsDelta = obs.Delta
		wsEphemeral = obs.Ephemeral
		wsAttempts = obs.Attempts
		itemsSent, itemsTotal, itemsSaved = obs.SentItems, obs.TotalItems, obs.DeltaItems
		wsSessionID, wsResponseID, wsUpstreamState = obs.SessionID, obs.ResponseID, obs.UpstreamStatus
	}
	if wsSessionID == "" {
		wsSessionID = sessionID
	}

	ev := &responsesWSFeatureEvent{
		Event:               store.NewEvent(now),
		RequestID:           t.id,
		SessionID:           sessionID,
		App:                 app,
		RequestedModel:      requestedModel,
		Model:               model,
		Resolved:            resolved,
		Alias:               alias,
		AliasOf:             aliasOf,
		Provider:            provider,
		Protocol:            protocol,
		ConfiguredTransport: configured,
		DispatchTransport:   dispatch,
		ActualTransport:     actual,
		Stream:              stream,
		Status:              status,
		Quality:             quality,
		DownstreamStatus:    downstreamStatus,
		UpstreamStatus:      upstreamStatus,
		ErrorKind:           rec.ErrorKind,
		ErrorMessage:        rec.ErrorMessage,
		StopReason:          stopReason,
		DurationMs:          now.Sub(started).Milliseconds(),
		TTFTMs:              rec.TTFTMs,
		InputTokens:         rec.InputTokens,
		InputEstimated:      rec.InputEstimated,
		OutputTokens:        rec.OutputTokens,
		CacheReadTokens:     rec.CacheReadTokens,
		CacheCreationTokens: rec.CacheCreationTokens,
		OutputChars:         outputChars,
		ThinkingChars:       thinkingChars,
		ToolCalls:           toolCalls,
		UsedWS:              usedWS,
		FallbackHTTP:        fallbackHTTP,
		FallbackReason:      fallbackReason,
		WSDelta:             wsDelta,
		WSEphemeral:         wsEphemeral,
		WSAttempts:          wsAttempts,
		ItemsSent:           itemsSent,
		ItemsTotal:          itemsTotal,
		ItemsSaved:          itemsSaved,
		WSSessionID:         wsSessionID,
		WSResponseID:        wsResponseID,
		WSUpstreamState:     wsUpstreamState,
		Retries:             rec.Retries,
		Degraded:            fallbackHTTP || wsAttempts > 1,
	}
	return ev
}
