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

// usageSemanticsAnthropicSplit 标记网关遥测里的 token 口径：input_tokens 是
// 未命中缓存的输入，cache_read_tokens 是命中缓存的输入（Anthropic 拆分口径），
// 总输入 = input + cache_read。旧版本网关写的事件没有该字段，按包含口径或
// 时间点兼容解析。
const usageSemanticsAnthropicSplit = "anthropic_split"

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

	UsageSemantics      string `json:"usage_semantics,omitempty"`
	InputTokens         int    `json:"input_tokens"`
	InputEstimated      bool   `json:"input_estimated"`
	OutputTokens        int    `json:"output_tokens"`
	CacheReadTokens     int    `json:"cache_read_tokens"`
	CacheCreationTokens int    `json:"cache_creation_tokens"`
	OutputChars         int    `json:"output_chars"`
	ThinkingChars       int    `json:"thinking_chars"`
	ToolCalls           int    `json:"tool_calls"`

	UsedWS         bool   `json:"used_ws"`
	FallbackHTTP   bool   `json:"fallback_http"`
	FallbackReason string `json:"fallback_reason,omitempty"`
	WSDelta        bool   `json:"ws_delta"`
	WSEphemeral    bool   `json:"ws_ephemeral"`
	WSAttempts     int    `json:"ws_attempts"`
	// WS 全量触发原因与规范前缀回填观测 (不记录内容):
	//   ws_full_reason: no_session | busy | mismatch | compaction | new_context | invariant | retry
	//   ws_delta_block: 增量判定失败的结构计数 (missing/new × item 类型)
	//   ws_delta_first_diff: 失配时按序比较的首个差异位置 (仅下标+类型)
	//   ws_merged_*:    全量轮从规范历史回填的前缀 item 数 (含 reasoning 数)
	//   ws_input_reasoning: 客户端完整 input 里自带的 reasoning item 数
	//   ws_failure_class: 触发重试/回退的稳定错误分类
	//   ws_busy_wait_ms / ws_busy_fallback: 同链排队等待与超时降级临时连接
	//   ws_sticky_http: 链级粘性 HTTP 回退跳过本轮 WS
	//   ws_compaction_reset: compaction_trigger 后清空增量基线
	WSFullReason      string `json:"ws_full_reason,omitempty"`
	WSDeltaBlock      string `json:"ws_delta_block,omitempty"`
	WSDeltaFirstDiff  string `json:"ws_delta_first_diff,omitempty"`
	WSFailureClass    string `json:"ws_failure_class,omitempty"`
	WSBusyWaitMs      int64  `json:"ws_busy_wait_ms,omitempty"`
	WSBusyFallback    bool   `json:"ws_busy_fallback,omitempty"`
	WSStickyHTTP      bool   `json:"ws_sticky_http,omitempty"`
	WSCompactionReset bool   `json:"ws_compaction_reset,omitempty"`
	WSMergedItems     int    `json:"ws_merged_items,omitempty"`
	WSMergedReasoning int    `json:"ws_merged_reasoning,omitempty"`
	WSInputReasoning  int    `json:"ws_input_reasoning,omitempty"`
	WSChainKey        string `json:"ws_chain_key,omitempty"`
	ItemsSent         int    `json:"items_sent"`
	ItemsTotal        int    `json:"items_total"`
	ItemsSaved        int    `json:"items_saved"`
	WSSessionID       string `json:"ws_session_id,omitempty"`
	WSResponseID      string `json:"ws_response_id,omitempty"`
	WSUpstreamState   string `json:"ws_upstream_state,omitempty"`
	// HTTP 回退分支独立观测 (不混入上面的 WS 字段)。
	HTTPAttempts      int    `json:"http_attempts,omitempty"`
	HTTPStatus        int    `json:"http_status,omitempty"`
	HTTPResponseID    string `json:"http_response_id,omitempty"`
	HTTPUpstreamState string `json:"http_upstream_state,omitempty"`
	Retries           int    `json:"retries"`
	Degraded          bool   `json:"degraded"`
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
	if t == nil {
		return nil
	}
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
		} else if downstreamStatus >= 400 || upstreamStatus >= 400 || rec.HTTPStatus >= 400 {
			status = "error"
		} else if downstreamStatus == 0 {
			status = "cancelled"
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
	httpAttempts, httpStatus, httpResponseID, httpUpstreamState := 0, 0, "", ""
	wsFullReason, wsDeltaBlock, wsDeltaFirstDiff, wsChainKey := "", "", "", ""
	wsFailureClass := ""
	wsBusyWaitMs := int64(0)
	wsBusyFallback, wsStickyHTTP, wsCompactionReset := false, false, false
	wsMergedItems, wsMergedReasoning, wsInputReasoning := 0, 0, 0
	if obs != nil {
		usedWS = obs.UsedWS
		fallbackHTTP = obs.FallbackHTTP
		fallbackReason = obs.FallbackReason
		wsDelta = obs.Delta
		wsEphemeral = obs.Ephemeral
		wsAttempts = obs.Attempts
		itemsSent, itemsTotal, itemsSaved = obs.SentItems, obs.TotalItems, obs.DeltaItems
		wsSessionID, wsResponseID, wsUpstreamState = obs.SessionID, obs.ResponseID, obs.UpstreamStatus
		httpAttempts, httpStatus = obs.HTTPAttempts, obs.HTTPStatus
		httpResponseID, httpUpstreamState = obs.HTTPResponseID, obs.HTTPUpstreamStatus
		wsFullReason, wsDeltaBlock, wsChainKey = obs.FullReason, obs.DeltaBlock, obs.ChainKey
		wsDeltaFirstDiff, wsFailureClass = obs.DeltaFirstDiff, obs.FailureClass
		wsBusyWaitMs, wsBusyFallback = obs.BusyWaitMs, obs.BusyFallback
		wsStickyHTTP, wsCompactionReset = obs.StickyHTTP, obs.CompactionReset
		wsMergedItems, wsMergedReasoning, wsInputReasoning = obs.MergedItems, obs.MergedReasoning, obs.InputReasoning
	}
	if wsSessionID == "" {
		wsSessionID = sessionID
	}

	// usage_semantics 只在采样源确定是 Anthropic 拆分口径时标记:
	// input_tokens 为未命中缓存输入, cache_read_tokens 单列。OpenAI 系
	// usage 已由 anthropicUsageFromOpenAI 归一成该口径; 但 InputEstimated
	// 是 prompt 字符估算的总输入, 不能声称拆分口径，否则下游按
	// input + cache_read 求总和时会重复计入缓存部分。
	usageSemantics := ""
	if !rec.InputEstimated && rec.InputTokens > 0 {
		switch strings.TrimSpace(firstNonEmpty(rec.Transport, dispatch, configured, protocol)) {
		case api.ProtocolAnthropic, api.ProtocolOpenAI, api.ProtocolOpenAIResponses, api.ProtocolOpenAIResponsesWS:
			usageSemantics = usageSemanticsAnthropicSplit
		}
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
		UsageSemantics:      usageSemantics,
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
		WSFullReason:        wsFullReason,
		WSDeltaBlock:        wsDeltaBlock,
		WSDeltaFirstDiff:    wsDeltaFirstDiff,
		WSFailureClass:      wsFailureClass,
		WSBusyWaitMs:        wsBusyWaitMs,
		WSBusyFallback:      wsBusyFallback,
		WSStickyHTTP:        wsStickyHTTP,
		WSCompactionReset:   wsCompactionReset,
		WSMergedItems:       wsMergedItems,
		WSMergedReasoning:   wsMergedReasoning,
		WSInputReasoning:    wsInputReasoning,
		WSChainKey:          wsChainKey,
		ItemsSent:           itemsSent,
		ItemsTotal:          itemsTotal,
		ItemsSaved:          itemsSaved,
		WSSessionID:         wsSessionID,
		WSResponseID:        wsResponseID,
		WSUpstreamState:     wsUpstreamState,
		HTTPAttempts:        httpAttempts,
		HTTPStatus:          httpStatus,
		HTTPResponseID:      httpResponseID,
		HTTPUpstreamState:   httpUpstreamState,
		Retries:             rec.Retries,
		Degraded:            fallbackHTTP || wsAttempts > 1,
	}
	return ev
}
