package main

// overthinking.go 实现「思考控制原子能力」在网关出站侧的透传/桥接接线、
// 「雷霆大思考」overthinking 遥测分片与 admin 查询口, 以及配额耗尽 429 原地快速失败。
//
// 边界纪律:
//   - 绝不开启 autoFallbackEnabled 或跨模型切换, 所有失败都在当前模型原地快速失败;
//   - overthinking 遥测使用独立 feature 分片目录 (feature="overthinking"), 绝不写进
//     responses_ws 目录污染现有 WS 面板口径;
//   - 遥测初始化/写入失败只记日志与计数, 不影响请求路径。

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/gatewaytelemetry"
	"github.com/anthropic/claude-go/pkg/thinkingpolicy"
	"github.com/anthropic/claude-go/pkg/types"
)

const (
	overthinkingFeatureID = "overthinking"

	// maxSSEObserveLineBytes 是 SSE 观察者单行缓冲上限; 超限丢弃至下一个换行,
	// 防止异常上游单行巨型 JSON 把网关内存撑爆。只影响观测, 不影响转发字节。
	maxSSEObserveLineBytes = 512 << 10
	// passthroughNonStreamCaptureBytes 是非流式响应体为 FromResponse 预读的窗口上限
	// (32MB); 超出部分仍边读边原样转发给下游, 保证完整转发。
	passthroughNonStreamCaptureBytes = 32 << 20
	// passthroughErrorCaptureBytes 是错误响应体预读窗口上限 (1MB); 超出部分同样回放转发。
	passthroughErrorCaptureBytes = 1 << 20
)

// ─── 思考策略解析与 bridge_anthropic ─────────────────────────────────────────

// thinkingPolicyForResolved 返回本次请求生效的 thinkingPolicy:
// 优先取 ResolvedConfig 已解析合并好的 ThinkingPolicy (含 aliasOf 继承),
// 若调用方手搓 ResolvedConfig 未填该字段, 回退查 registry 的模型参数。
func (g *gateway) thinkingPolicyForResolved(rc modelconfig.ResolvedConfig) *thinkingpolicy.Config {
	if rc.ThinkingPolicy != nil {
		return rc.ThinkingPolicy
	}
	if g != nil && g.registry != nil {
		if alias := strings.TrimSpace(rc.Alias); alias != "" {
			if mc := g.registry.LookupModelParams(alias); mc != nil {
				return mc.ThinkingPolicy
			}
		}
	}
	return nil
}

// bridgeToAnthropic 是纯决策函数: 是否把本次请求桥接到原生 Anthropic /messages 透传。
// 触发条件 (全部满足):
//   - policy 的 disabledMode 配为 bridge_anthropic;
//   - 入站 thinking.type == "disabled";
//   - 当前选定出站传输不是原生 anthropic (例如 openai / openai-responses / openai-responses-ws);
//   - provider 原生 BaseURL 非空 (proxyPassthrough 用 TrimRight(BaseURL,"/")+"/messages");
//   - 未因原生视频块强制走 OpenAI 翻译 (videoForceOpenAI 保留原生视频路由优先)。
func bridgeToAnthropic(pol *thinkingpolicy.Config, in thinkingpolicy.RequestedThinking, configuredTransport, baseURL string, videoForceOpenAI bool) bool {
	return pol != nil &&
		pol.DisabledMode == thinkingpolicy.DisabledBridgeAnthropic &&
		in.ThinkingType == "disabled" &&
		strings.TrimSpace(baseURL) != "" &&
		configuredTransport != "" && configuredTransport != "anthropic" &&
		!videoForceOpenAI
}

// initOverthinkingTrace 在模型解析完成后记录入站思考意图、出站裸模型名与 session 兜底。
func initOverthinkingTrace(tr *gatewayRequestTrace, r *http.Request, req types.APIRequest, bareModel string) {
	if tr == nil {
		return
	}
	tr.setThinkingIn(thinkingpolicy.ParseRequested(req.Thinking, req.OutputConfig))
	tr.setBareModel(bareModel)
	tr.setSessionFallback(overthinkingSessionFallback(r, req.Metadata))
}

func overthinkingSessionFallback(r *http.Request, metadata json.RawMessage) string {
	if len(metadata) > 0 {
		var m struct {
			UserID string `json:"user_id"`
		}
		if json.Unmarshal(metadata, &m) == nil {
			if v := strings.TrimSpace(m.UserID); v != "" {
				return truncateRunes(v, 200)
			}
		}
	}
	if r != nil {
		for _, h := range []string{"X-Session-Id", "Session-Id", "session_id"} {
			if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
				return truncateRunes(v, 200)
			}
		}
		if v := strings.TrimSpace(r.URL.Query().Get("session_id")); v != "" {
			return truncateRunes(v, 200)
		}
	}
	return ""
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}

// ─── gatewayRequestTrace 的思考观测状态方法 (全部持锁, 兼容并发 OnLLMMetrics) ─────

func (t *gatewayRequestTrace) setThinkingIn(in thinkingpolicy.RequestedThinking) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.thinkIn = in.ThinkingType
	t.budgetTokensIn = in.BudgetTokens
	t.effortIn = in.Effort
	t.mu.Unlock()
}

func (t *gatewayRequestTrace) setBareModel(bare string) {
	if t == nil || strings.TrimSpace(bare) == "" {
		return
	}
	t.mu.Lock()
	t.bareModel = bare
	t.mu.Unlock()
}

func (t *gatewayRequestTrace) setSessionFallback(sess string) {
	if t == nil || sess == "" {
		return
	}
	t.mu.Lock()
	if t.sessionID == "" {
		t.sessionID = sess
	}
	t.mu.Unlock()
}

// notePassthroughModel 供直接调用 proxyPassthrough (未经 handleMessagesRequest) 的场景
// 补齐 requestedModel / thinkIn, 不覆盖 handleMessagesRequest 已记录的入站原名。
func (t *gatewayRequestTrace) notePassthroughModel(body []byte, bareModel string) {
	if t == nil {
		return
	}
	var req types.APIRequest
	_ = json.Unmarshal(body, &req)
	t.mu.Lock()
	if t.requestedModel == "" {
		t.requestedModel = req.Model
	}
	if t.bareModel == "" {
		t.bareModel = bareModel
	}
	if t.thinkIn == "" && t.effortIn == "" && t.budgetTokensIn == 0 {
		in := thinkingpolicy.ParseRequested(req.Thinking, req.OutputConfig)
		t.thinkIn = in.ThinkingType
		t.budgetTokensIn = in.BudgetTokens
		t.effortIn = in.Effort
	}
	if !t.stream && req.Stream {
		t.stream = true
	}
	t.mu.Unlock()
}

// setThinkingOut 设置出站思考摘要, 并把本次新应用的策略名合并进 appliedPolicies (去重保序)。
func (t *gatewayRequestTrace) setThinkingOut(thinkType, effort string, applied []string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.thinkTypeOut = thinkType
	t.effortOut = effort
	t.appliedPolicies = mergePolicyNamesLocked(t.appliedPolicies, applied)
	t.mu.Unlock()
}

func (t *gatewayRequestTrace) previewThinkingOut(req types.APIRequest, pol *thinkingpolicy.Config, transport ...string) {
	// 浅拷贝: ApplyToRequest 只替换 Thinking / OutputConfig 为新分配的字节, 不原地改底层数组。
	cp := req
	eff := thinkingpolicy.ApplyToRequest(&cp, pol)
	if tr := firstNonEmpty(transport...); strings.HasPrefix(tr, "openai-responses") {
		// Responses 出站时 effort_out 展示真实下发的 wire effort（如 effort_none 映射出的 none）。
		if spec, wireEffort, _ := thinkingpolicy.BuildResponsesReasoning(cp, pol); spec != nil {
			eff.Effort = wireEffort
		}
	}
	t.setThinkingOut(eff.ThinkingType, eff.Effort, eff.Applied)
}

func (t *gatewayRequestTrace) addAppliedPolicies(policies ...string) {
	if t == nil || len(policies) == 0 {
		return
	}
	t.mu.Lock()
	t.appliedPolicies = mergePolicyNamesLocked(t.appliedPolicies, policies)
	t.mu.Unlock()
}

func mergePolicyNamesLocked(base []string, extra []string) []string {
	out := make([]string, 0, len(base)+len(extra))
	seen := make(map[string]struct{}, len(base)+len(extra))
	for _, v := range base {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	for _, v := range extra {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	if out == nil {
		out = []string{}
	}
	return out
}

func deltaHasVisibleOutput(d types.StreamDelta) bool {
	if d.Delta != nil && (d.Delta.Thinking != "" || d.Delta.Text != "" || d.Delta.PartialJSON != "") {
		return true
	}
	if d.Type == "content_block_start" && d.ContentBlock != nil {
		cb := d.ContentBlock
		if cb.Type == types.ContentBlockToolUse || cb.Thinking != "" || cb.Text != "" {
			return true
		}
	}
	return false
}

// observeThinkDelta 供翻译路径 streamMessages 在转发 StreamDelta 时同步喂给 thinkTracker。
func (t *gatewayRequestTrace) observeThinkDelta(d types.StreamDelta) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.thinkTracker == nil {
		t.thinkTracker = thinkingpolicy.NewTracker()
	}
	now := time.Now()
	t.thinkTracker.ObserveDelta(d, now)
	t.trackerUsed = true
	if d.Message != nil && d.Message.Usage != nil {
		u := d.Message.Usage
		if t.inTokens == 0 && u.InputTokens > 0 {
			t.inTokens = u.InputTokens
		}
		if u.OutputTokens > 0 {
			t.outTokens = u.OutputTokens
		}
	}
	if d.Usage != nil {
		u := d.Usage
		if t.inTokens == 0 && u.InputTokens > 0 {
			t.inTokens = u.InputTokens
		}
		if u.OutputTokens > 0 {
			t.outTokens = u.OutputTokens
		}
	}
	if d.Delta != nil && d.Delta.StopReason != "" {
		t.stopReason = d.Delta.StopReason
	}
	if t.ttftMs == 0 && deltaHasVisibleOutput(d) {
		base := t.startedAt
		if base.IsZero() {
			base = now
		}
		t.ttftMs = float64(now.Sub(base).Microseconds()) / 1000.0
	}
}

func (t *gatewayRequestTrace) observeNonStreamResponse(resp *types.APIResponse) {
	if t == nil || resp == nil {
		return
	}
	obs := thinkingpolicy.FromResponse(resp)
	inTok, outTok, cacheRead := 0, 0, 0
	if resp.Usage != nil {
		inTok = resp.Usage.InputTokens
		outTok = resp.Usage.OutputTokens
		cacheRead = resp.Usage.CacheReadInputTokens
	}
	t.setPassthroughObservation(obs, inTok, outTok, cacheRead, resp.StopReason, 0)
}

func (t *gatewayRequestTrace) setPassthroughObservation(obs thinkingpolicy.Observation, inTok, outTok, cacheRead int, stopReason string, ttftMs float64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.thinkObs = obs
	t.hasThinkObs = true
	if inTok > 0 {
		t.inTokens = inTok
	}
	t.outTokens = outTok
	if cacheRead > 0 {
		t.cacheReadTokens = cacheRead
	}
	if stopReason != "" {
		t.stopReason = stopReason
	}
	if ttftMs > 0 && t.ttftMs == 0 {
		t.ttftMs = ttftMs
	}
	t.mu.Unlock()
}

func (t *gatewayRequestTrace) markCancelled() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.cancelled = true
	t.mu.Unlock()
}

func (t *gatewayRequestTrace) markTransportError(kind string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.upstreamFailed = true
	if t.errorKind == "" {
		t.errorKind = kind
	}
	t.mu.Unlock()
}

func (t *gatewayRequestTrace) markQuotaExhausted(upstreamStatus int, _ string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.quotaExhausted = true
	t.upstreamFailed = true
	t.errorKind = "quota_exhausted"
	if upstreamStatus > 0 {
		t.upstreamStatus = upstreamStatus
	} else {
		t.upstreamStatus = http.StatusTooManyRequests
	}
	t.mu.Unlock()
}

func (t *gatewayRequestTrace) markHTTPError(status int, kind, _ string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.upstreamStatus = status
	if kind != "" {
		t.errorKind = kind
	}
	t.mu.Unlock()
}

// observeUpstreamError 记录翻译路径返回的上游错误; 配额耗尽类错误额外标记
// quota_exhausted / error_kind=quota_exhausted / upstream_status=429。
func (t *gatewayRequestTrace) observeUpstreamError(err error) {
	if t == nil || err == nil {
		return
	}
	msg := err.Error()
	if isQuotaExhaustedErrorString(msg) {
		t.mu.Lock()
		t.quotaExhausted = true
		t.upstreamFailed = true
		t.errorKind = "quota_exhausted"
		t.upstreamStatus = http.StatusTooManyRequests
		t.mu.Unlock()
		return
	}
	t.mu.Lock()
	t.upstreamFailed = true
	if t.errorKind == "" {
		t.errorKind = classifyOverthinkingErrorText(0, msg)
	}
	t.mu.Unlock()
}

// ─── 配额耗尽原地快速失败 (不跨模型切换, 不让 CLI 陷入 429 重试风暴) ─────────────

// isQuotaExhaustedErrorString 识别 api.Client 返回错误文本中的配额耗尽特征。
func isQuotaExhaustedErrorString(s string) bool {
	if strings.TrimSpace(s) == "" {
		return false
	}
	lower := strings.ToLower(s)
	if strings.Contains(s, "API 429") && strings.Contains(s, "不可重试") {
		return true
	}
	if strings.Contains(lower, "gousagelimiterror") || strings.Contains(lower, "go_usage_limit_error") ||
		strings.Contains(lower, "usage limit exceeded") || strings.Contains(lower, "usage_limit_exceeded") {
		return true
	}
	return api.IsQuotaExhaustedBody(http.StatusTooManyRequests, s)
}

// quotaExhaustedMessage 构造面向下游的错误文案。绝不包含 prompt is too long / prompt_too_long
// (否则 Claude Code CLI 会误判为超长上下文而触发紧急压缩, 而不是把配额耗尽报错停下来)。
func quotaExhaustedMessage(upstreamSummary string) string {
	const base = "上游用量配额已耗尽，已原地快速失败（未切换模型）"
	summary := strings.Join(strings.Fields(upstreamSummary), " ")
	summary = truncateRunes(summary, 240)
	candidate := base
	if summary != "" {
		candidate = base + "；上游摘要: " + summary
	}
	lower := strings.ToLower(candidate)
	if strings.Contains(lower, "prompt is too long") || strings.Contains(lower, "prompt_too_long") {
		// 摘要里混入了 PTL 字样: 去掉摘要只留固定文案, 保证触发不了 CLI 的 PTL 判定。
		return base
	}
	return candidate
}

func writeQuotaExhaustedError(w http.ResponseWriter, upstreamSummary string) {
	msg := quotaExhaustedMessage(upstreamSummary)
	payload, err := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    "invalid_request_error",
			"message": msg,
		},
	})
	if err != nil {
		payload = []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"上游用量配额已耗尽（未切换模型）"}}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write(payload)
}

func classifyOverthinkingErrorText(status int, text string) string {
	lower := strings.ToLower(text)
	switch {
	case strings.Contains(lower, "prompt_too_long") || strings.Contains(lower, "prompt is too long") || strings.Contains(lower, "context_length_exceeded"):
		return "prompt_too_long"
	case strings.Contains(lower, "gousagelimiterror") || strings.Contains(lower, "go_usage_limit_error") ||
		strings.Contains(lower, "usage limit exceeded") || strings.Contains(lower, "usage_limit_exceeded") || strings.Contains(lower, "insufficient_quota"):
		return "quota_exhausted"
	case strings.Contains(lower, "rate_limit") || status == http.StatusTooManyRequests:
		return "rate_limit"
	case strings.Contains(lower, "overloaded") || status == 529:
		return "overloaded"
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		return "timeout"
	case strings.Contains(lower, "refusal"):
		return "refusal"
	default:
		if status >= 400 {
			return "upstream_error"
		}
		return ""
	}
}

// handlePassthroughError 处理透传上游 >=400 响应 (尚未写任何下游响应头)。
// 配额耗尽 (429 不可重试 / GoUsageLimitError 等) 改写为 HTTP 400; 其它错误原字节回传。
func (g *gateway) handlePassthroughError(w http.ResponseWriter, resp *http.Response, tr *gatewayRequestTrace) {
	head, _ := io.ReadAll(io.LimitReader(resp.Body, passthroughErrorCaptureBytes))
	status := resp.StatusCode
	bodyStr := string(head)
	lower := strings.ToLower(bodyStr)

	quota := api.IsQuotaExhaustedBody(status, bodyStr) ||
		((status == http.StatusTooManyRequests || status == http.StatusBadRequest) && strings.Contains(lower, "gousagelimiterror")) ||
		(status == http.StatusTooManyRequests && api.IsNonRetryable429(status, bodyStr))
	if quota {
		tr.markQuotaExhausted(status, bodyStr)
		log.Printf("[anthropic-gateway] 上游配额耗尽 (upstream_status=%d), 原地快速失败改写为 HTTP 400 (未切换模型)", status)
		writeQuotaExhaustedError(w, bodyStr)
		return
	}

	tr.markHTTPError(status, classifyOverthinkingErrorText(status, bodyStr), bodyStr)
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(status)
	// 原字节回传: 先写预读窗口, 再把剩余部分流式转发, 总字节与上游完全一致。
	_, _ = w.Write(head)
	_, _ = io.Copy(w, resp.Body)
}

// ─── proxyPassthrough 响应观测转发 (不改动任何转发字节) ───────────────────────────

func writePassthroughNonStream(w http.ResponseWriter, resp *http.Response, pending []byte, pendingErr error, trace *gatewayRequestTrace) {
	// 先读观测窗口再写下游: 观测解析失败也照常转发原始字节。
	head, _ := io.ReadAll(io.LimitReader(resp.Body, passthroughNonStreamCaptureBytes))
	var sample []byte
	if len(pending) > 0 {
		sample = make([]byte, 0, len(pending)+len(head))
		sample = append(sample, pending...)
		sample = append(sample, head...)
	} else {
		sample = head
	}
	if trace != nil {
		var respObj types.APIResponse
		if err := json.Unmarshal(sample, &respObj); err == nil {
			obs := thinkingpolicy.FromResponse(&respObj)
			inTok, outTok, cacheRead := 0, 0, 0
			if respObj.Usage != nil {
				inTok = respObj.Usage.InputTokens
				outTok = respObj.Usage.OutputTokens
				cacheRead = respObj.Usage.CacheReadInputTokens
			}
			trace.setPassthroughObservation(obs, inTok, outTok, cacheRead, respObj.StopReason, 0)
		}
	}

	if len(pending) > 0 {
		if _, err := w.Write(pending); err != nil {
			return
		}
	}
	if len(head) > 0 {
		if _, err := w.Write(head); err != nil {
			return
		}
	}
	// 超出 32MB 窗口的剩余字节继续转发, 不丢一字节。
	_, _ = io.Copy(w, resp.Body)
}

func writePassthroughSSE(w http.ResponseWriter, flusher http.Flusher, resp *http.Response, pending []byte, pendingErr error, started time.Time, trace *gatewayRequestTrace) {
	obs := newSSEThinkingObserver(started)
	defer func() {
		if trace != nil {
			trace.setPassthroughObservation(obs.finalize(), obs.inTokens, obs.outTokens, obs.cacheReadTokens, obs.stopReason, obs.ttftMs)
		}
	}()

	if len(pending) > 0 {
		obs.feed(pending)
		if _, err := w.Write(pending); err != nil {
			log.Printf("[anthropic-gateway] passthrough 回传写入失败: %v", err)
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
	if pendingErr != nil {
		if pendingErr != io.EOF {
			log.Printf("[anthropic-gateway] passthrough 首块读取失败: %v", pendingErr)
		}
		return
	}

	// 流式回传: 每块原字节立即写给下游并 flush, 观察者只在内存里同步切行解析,
	// 不缓冲等待、不改写、不延迟任何转发给下游的字节。
	buf := make([]byte, 16*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			obs.feed(buf[:n])
			if _, werr := w.Write(buf[:n]); werr != nil {
				log.Printf("[anthropic-gateway] passthrough 回传写入失败: %v", werr)
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			break
		}
	}
	if flusher != nil {
		flusher.Flush()
	}
}

// sseThinkingObserver 是增量 Anthropic SSE 行解析器 (非并发安全, 只在读流 goroutine 使用)。
type sseThinkingObserver struct {
	tracker         *thinkingpolicy.Tracker
	started         time.Time
	lineBuf         []byte
	discarding      bool
	inTokens        int
	outTokens       int
	thinkTokensMax  int
	cacheReadTokens int
	stopReason      string
	ttftMs          float64
}

func newSSEThinkingObserver(started time.Time) *sseThinkingObserver {
	if started.IsZero() {
		started = time.Now()
	}
	return &sseThinkingObserver{tracker: thinkingpolicy.NewTracker(), started: started}
}

// feed 消费一段上游响应字节, 只读取不修改; 超出 512KB 的单行丢弃到下一个换行为止。
func (o *sseThinkingObserver) feed(p []byte) {
	for len(p) > 0 {
		nl := bytes.IndexByte(p, '\n')
		if o.discarding {
			if nl < 0 {
				return
			}
			o.discarding = false
			p = p[nl+1:]
			continue
		}
		if nl < 0 {
			o.lineBuf = append(o.lineBuf, p...)
			if len(o.lineBuf) > maxSSEObserveLineBytes {
				o.lineBuf = nil
				o.discarding = true
			}
			return
		}
		o.lineBuf = append(o.lineBuf, p[:nl]...)
		o.handleLine(o.lineBuf)
		o.lineBuf = o.lineBuf[:0]
		p = p[nl+1:]
	}
}

func (o *sseThinkingObserver) handleLine(line []byte) {
	s := strings.TrimSpace(string(line))
	if !strings.HasPrefix(s, "data:") {
		return
	}
	payload := strings.TrimSpace(s[len("data:"):])
	if payload == "" || payload == "[DONE]" {
		return
	}
	var sd types.StreamDelta
	if err := json.Unmarshal([]byte(payload), &sd); err != nil {
		return
	}
	now := time.Now()
	o.tracker.ObserveDelta(sd, now)

	// Usage 位置: message_start 在 Message.Usage, message_delta 在 d.Usage。
	if sd.Message != nil && sd.Message.Usage != nil {
		o.noteUsage(sd.Message.Usage)
	}
	if sd.Usage != nil {
		o.noteUsage(sd.Usage)
	}
	if sd.Delta != nil && sd.Delta.StopReason != "" {
		o.stopReason = sd.Delta.StopReason
	} else if sd.Message != nil && sd.Message.StopReason != "" && o.stopReason == "" {
		o.stopReason = sd.Message.StopReason
	}
	if o.ttftMs == 0 && deltaHasVisibleOutput(sd) {
		o.ttftMs = float64(now.Sub(o.started).Microseconds()) / 1000.0
	}
}

func (o *sseThinkingObserver) noteUsage(u *types.Usage) {
	if u == nil {
		return
	}
	// input_tokens 首次非零; output_tokens 最后非零; thinking_tokens 精确值取最大非零。
	if o.inTokens == 0 && u.InputTokens > 0 {
		o.inTokens = u.InputTokens
	}
	if u.OutputTokens > 0 {
		o.outTokens = u.OutputTokens
	}
	if u.ThinkingTokens > o.thinkTokensMax {
		o.thinkTokensMax = u.ThinkingTokens
	}
	if u.CacheReadInputTokens > 0 {
		o.cacheReadTokens = u.CacheReadInputTokens
	}
}

func (o *sseThinkingObserver) finalize() thinkingpolicy.Observation {
	obs := o.tracker.Finalize(o.outTokens, o.stopReason)
	if o.thinkTokensMax > obs.ThinkingTokens {
		obs.ThinkingTokens = o.thinkTokensMax
	}
	return obs
}

// ─── 事件结构、status/quality 判定与落盘 ─────────────────────────────────────────

type overthinkingEvent struct {
	gatewaytelemetry.Event

	RequestID     string `json:"request_id"`
	SessionID     string `json:"session_id"`
	App           string `json:"app"`
	Role          string `json:"role"`
	UserAgent     string `json:"user_agent"`
	RetryAttempts int    `json:"retry_attempts"`

	RequestedModel    string `json:"requested_model"`
	Model             string `json:"model"`
	Provider          string `json:"provider"`
	Protocol          string `json:"protocol"`
	Transport         string `json:"transport"`
	DispatchTransport string `json:"dispatch_transport"`

	Stream         bool   `json:"stream"`
	Status         string `json:"status"`  // success | error | cancelled
	Quality        string `json:"quality"` // ok | pure_thinking_trunc | truncated | empty | degenerate | refusal | error | cancelled | quota_exhausted
	HTTPStatus     int    `json:"http_status"`
	UpstreamStatus int    `json:"upstream_status"`
	ErrorKind      string `json:"error_kind"`
	StopReason     string `json:"stop_reason"`

	DurationMs float64 `json:"duration_ms"`
	TTFTMs     float64 `json:"ttft_ms"`
	ThinkMs    float64 `json:"think_ms"`

	InputTokens       int     `json:"input_tokens"`
	OutputTokens      int     `json:"output_tokens"`
	CacheReadTokens   int     `json:"cache_read_tokens"`
	ThinkingTokens    int     `json:"thinking_tokens"` // 上游精确上报, 0=未报
	ThinkingTokensEst float64 `json:"thinking_tokens_est"`
	ThinkingRatio     float64 `json:"thinking_ratio"`

	ThinkingChars int `json:"thinking_chars"`
	TextChars     int `json:"text_chars"`
	ToolChars     int `json:"tool_chars"`
	ToolCalls     int `json:"tool_calls"`

	PureThinkingTruncation bool `json:"pure_thinking_truncation"`
	EmptyOutput            bool `json:"empty_output"`

	ThinkTypeIn     string   `json:"think_type_in"`
	BudgetTokensIn  int      `json:"budget_tokens_in"`
	EffortIn        string   `json:"effort_in"`
	ThinkTypeOut    string   `json:"think_type_out"`
	EffortOut       string   `json:"effort_out"`
	AppliedPolicies []string `json:"applied_policies"`
}

type overthinkingOutcomeInput struct {
	ctxCancelled     bool
	downstreamStatus int
	upstreamStatus   int
	quotaExhausted   bool
	upstreamFailed   bool
	errorKind        string
	stopReason       string
	obs              thinkingpolicy.Observation
}

// classifyOverthinkingOutcome 是纯函数, 统一判定 status / quality / error_kind。
func classifyOverthinkingOutcome(in overthinkingOutcomeInput) (status, quality, errKind string) {
	if in.ctxCancelled {
		return "cancelled", "cancelled", "cancelled"
	}
	if in.downstreamStatus >= 400 || in.upstreamStatus >= 400 || in.upstreamFailed {
		if in.quotaExhausted {
			return "error", "quota_exhausted", "quota_exhausted"
		}
		ek := in.errorKind
		if ek == "" {
			ek = "upstream_error"
		}
		return "error", "error", ek
	}

	// 2xx 成功路径的静态质量规则 (按优先级从高到低)。
	switch {
	case in.obs.PureThinkingTrunc:
		quality = "pure_thinking_trunc"
	case in.stopReason == "max_tokens":
		quality = "truncated"
	case in.obs.EmptyOutput:
		quality = "empty"
	case in.stopReason == "refusal":
		quality = "refusal"
	case in.obs.TextChars < 20 && in.obs.ToolCalls == 0 && in.obs.ThinkingChars > 0 && in.stopReason != "tool_use":
		quality = "degenerate"
	default:
		quality = "ok"
	}
	return "success", quality, ""
}

func (g *gateway) recordOverthinkingEvent(tr *gatewayRequestTrace, downstreamStatus int, started time.Time) {
	if g == nil || tr == nil || g.overthinkStore == nil {
		return
	}
	now := time.Now()
	store := g.overthinkStore
	ev := tr.buildOverthinkingEvent(store, downstreamStatus, started, now)
	if err := store.Append(ev); err != nil {
		atomic.AddInt64(&g.overthinkWriteErrors, 1)
		log.Printf("[anthropic-gateway] overthinking_telemetry_write_failed request_id=%s err=%v", tr.id, err)
		return
	}
	atomic.AddInt64(&g.overthinkRecorded, 1)
}

func (t *gatewayRequestTrace) buildOverthinkingEvent(store *gatewaytelemetry.Store, downstreamStatus int, started, now time.Time) *overthinkingEvent {
	t.mu.Lock()
	id := t.id
	sessionID := t.sessionID
	app := t.app
	role := t.role
	userAgent := t.userAgent
	attempts := t.attempts
	requestedModel := t.requestedModel
	modelField := firstNonEmpty(t.bareModel, t.model)
	bareModel := t.bareModel
	provider := t.provider
	protocol := t.protocol
	transport := t.transport
	dispatch := t.dispatch
	stream := t.stream
	upstreamStatus := t.upstreamStatus
	cancelled := t.cancelled
	upstreamFailed := t.upstreamFailed
	errorKind := t.errorKind
	quotaExhausted := t.quotaExhausted
	thinkObs := t.thinkObs
	hasThinkObs := t.hasThinkObs
	// Tracker 非并发安全, Finalize 必须在持有 t.mu 时完成。
	if !hasThinkObs && t.trackerUsed && t.thinkTracker != nil {
		thinkObs = t.thinkTracker.Finalize(t.outTokens, t.stopReason)
		hasThinkObs = true
	}
	inTokens, outTokens, cacheRead := t.inTokens, t.outTokens, t.cacheReadTokens
	stopReason, ttftMs := t.stopReason, t.ttftMs
	thinkIn, budgetIn, effortIn := t.thinkIn, t.budgetTokensIn, t.effortIn
	thinkTypeOut, effortOut := t.thinkTypeOut, t.effortOut
	applied := append([]string(nil), t.appliedPolicies...)
	apiSeen := t.apiSeen
	rec := t.apiRec
	t.mu.Unlock()

	if bareModel != "" {
		modelField = bareModel
	}
	roleField := role
	if apiSeen && rec.Role != "" {
		roleField = rec.Role
	}
	roleField = truncateRunes(roleField, 120)

	retryAttempts := 0
	if apiSeen {
		retryAttempts = rec.Retries
	} else if attempts > 1 {
		retryAttempts = attempts - 1
	}
	if retryAttempts < 0 {
		retryAttempts = 0
	}

	dispatchTransport := dispatch
	if apiSeen && strings.TrimSpace(rec.Transport) != "" {
		dispatchTransport = rec.Transport
	}
	dispatchTransport = protoName(firstNonEmpty(dispatchTransport, transport, protocol))

	if apiSeen {
		if rec.InputTokens > 0 || inTokens == 0 {
			inTokens = rec.InputTokens
		}
		if rec.OutputTokens > 0 || outTokens == 0 {
			outTokens = rec.OutputTokens
		}
		if rec.CacheReadTokens > 0 || cacheRead == 0 {
			cacheRead = rec.CacheReadTokens
		}
		if rec.StopReason != "" {
			stopReason = rec.StopReason
		}
	}

	obs := thinkObs
	useAPIObs := apiSeen && (rec.ThinkingChars != 0 || rec.TextChars != 0 || rec.ToolChars != 0 ||
		rec.ToolCalls != 0 || rec.ThinkingTokens != 0 || rec.ThinkingTokensEst != 0 ||
		rec.PureThinkingTruncation || rec.ThinkingDurationMs != 0 || rec.EffectiveThinkingType != "")
	if useAPIObs {
		// 翻译路径优先采用 api.Client 汇总好的本次输出观测。
		obs = thinkingpolicy.BuildObservation(rec.ThinkingChars, rec.TextChars, rec.ToolChars, rec.ToolCalls,
			rec.ThinkingTokens, outTokens, stopReason)
		if rec.PureThinkingTruncation {
			obs.PureThinkingTrunc = true
		}
		if rec.ThinkingTokensEst > 0 {
			obs.ThinkingTokensEst = rec.ThinkingTokensEst
		}
		if rec.ThinkingRatio > 0 {
			obs.ThinkingRatio = rec.ThinkingRatio
		}
		obs.ThinkingDurationMs = rec.ThinkingDurationMs
		hasThinkObs = true
	}
	if !hasThinkObs {
		obs = thinkingpolicy.BuildObservation(0, 0, 0, 0, 0, outTokens, stopReason)
	}
	// 保证 empty_output 与字符/工具计数严格一致。
	obs.EmptyOutput = obs.ThinkingChars == 0 && obs.TextChars == 0 && obs.ToolCalls == 0

	quotaExhausted = quotaExhausted || rec.ErrorKind == "quota_exhausted"
	if quotaExhausted && upstreamStatus == 0 {
		upstreamStatus = http.StatusTooManyRequests
	}
	if apiSeen && rec.ErrorKind != "" {
		errorKind = rec.ErrorKind
	}
	ctxCancelled := cancelled || downstreamStatus == 0
	upstreamFailedFlag := upstreamFailed || (apiSeen && (rec.Status == "error" || (rec.ErrorKind != "" && rec.Status != "success" && rec.Status != "retry_success")))

	status, quality, errKindOut := classifyOverthinkingOutcome(overthinkingOutcomeInput{
		ctxCancelled:     ctxCancelled,
		downstreamStatus: downstreamStatus,
		upstreamStatus:   upstreamStatus,
		quotaExhausted:   quotaExhausted,
		upstreamFailed:   upstreamFailedFlag,
		errorKind:        firstNonEmpty(errorKind, rec.ErrorKind),
		stopReason:       stopReason,
		obs:              obs,
	})

	thinkingTokens := obs.ThinkingTokens
	if thinkingTokens < 0 {
		thinkingTokens = 0
	}
	// 口径说明: 上游精确上报 thinking_tokens > 0 时, 同时把 thinking_tokens_est 也设为该
	// 精确值, 方便页面无需分支直接消费 thinking_tokens_est 得到真实思考规模; 未上报时才填估算值。
	thinkingTokensEst := obs.ThinkingTokensEst
	if thinkingTokens > 0 {
		thinkingTokensEst = float64(thinkingTokens)
	}
	thinkingRatio := obs.ThinkingRatio
	if thinkingRatio <= 0 && thinkingTokensEst > 0 && outTokens > 0 {
		thinkingRatio = thinkingTokensEst / float64(outTokens)
		if thinkingRatio > 1 {
			thinkingRatio = 1
		}
	}

	ttftFinal := ttftMs
	if apiSeen && rec.TTFTMs > 0 {
		ttftFinal = rec.TTFTMs
	}
	durationMs := float64(now.Sub(started).Microseconds()) / 1000.0
	if apiSeen && rec.DurationSec > 0 {
		durationMs = rec.DurationSec * 1000
	}

	if apiSeen && rec.EffectiveThinkingType != "" {
		thinkTypeOut = rec.EffectiveThinkingType
	}
	if apiSeen && rec.EffectiveEffort != "" {
		effortOut = rec.EffectiveEffort
	}
	appliedOut := mergePolicyNamesLocked(applied, nil)
	if apiSeen && len(rec.AppliedThinkingPolicies) > 0 {
		appliedOut = mergePolicyNamesLocked(appliedOut, rec.AppliedThinkingPolicies)
	}
	if appliedOut == nil {
		appliedOut = []string{}
	}

	env := gatewaytelemetry.Event{}
	if store != nil {
		env = store.NewEvent(now)
	}
	return &overthinkingEvent{
		Event:                  env,
		RequestID:              id,
		SessionID:              sessionID,
		App:                    firstNonEmpty(app, "unknown"),
		Role:                   roleField,
		UserAgent:              truncateRunes(userAgent, 120),
		RetryAttempts:          retryAttempts,
		RequestedModel:         requestedModel,
		Model:                  modelField,
		Provider:               provider,
		Protocol:               protoName(protocol),
		Transport:              protoName(firstNonEmpty(transport, protocol)),
		DispatchTransport:      dispatchTransport,
		Stream:                 stream,
		Status:                 status,
		Quality:                quality,
		HTTPStatus:             downstreamStatus,
		UpstreamStatus:         upstreamStatus,
		ErrorKind:              errKindOut,
		StopReason:             stopReason,
		DurationMs:             durationMs,
		TTFTMs:                 ttftFinal,
		ThinkMs:                obs.ThinkingDurationMs,
		InputTokens:            inTokens,
		OutputTokens:           outTokens,
		CacheReadTokens:        cacheRead,
		ThinkingTokens:         thinkingTokens,
		ThinkingTokensEst:      thinkingTokensEst,
		ThinkingRatio:          thinkingRatio,
		ThinkingChars:          obs.ThinkingChars,
		TextChars:              obs.TextChars,
		ToolChars:              obs.ToolChars,
		ToolCalls:              obs.ToolCalls,
		PureThinkingTruncation: obs.PureThinkingTrunc,
		EmptyOutput:            obs.EmptyOutput,
		ThinkTypeIn:            thinkIn,
		BudgetTokensIn:         budgetIn,
		EffortIn:               effortIn,
		ThinkTypeOut:           thinkTypeOut,
		EffortOut:              effortOut,
		AppliedPolicies:        appliedOut,
	}
}

// ─── admin 查询端点 (本地管理口风格, 无需鉴权) ───────────────────────────────────

type overthinkingModelCaps struct {
	Alias               string                    `json:"alias"`
	Model               string                    `json:"model"`
	Provider            string                    `json:"provider"`
	Protocol            string                    `json:"protocol"`
	Transport           string                    `json:"transport"`
	ThinkingPolicy      *thinkingpolicy.Config    `json:"thinkingPolicy"`
	EnabledCapabilities []string                  `json:"enabledCapabilities"`
	Thresholds          thinkingpolicy.Thresholds `json:"thresholds"`
}

type overthinkingCapabilitiesResponse struct {
	OK        bool                      `json:"ok"`
	GatewayID string                    `json:"gatewayId"`
	Now       int64                     `json:"now"`
	Defaults  thinkingpolicy.Thresholds `json:"defaults"`
	Models    []overthinkingModelCaps   `json:"models"`
}

func (g *gateway) handleOverthinkingCapabilities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	models := make([]overthinkingModelCaps, 0)
	if g != nil && g.registry != nil {
		aliases := append([]string(nil), g.registry.AllAliases()...)
		sort.Strings(aliases)
		seen := make(map[string]struct{}, len(aliases))
		for _, alias := range aliases {
			if _, dup := seen[alias]; dup {
				continue
			}
			seen[alias] = struct{}{}

			mc := g.registry.LookupModelParams(alias)
			entry := g.registry.GetModel(alias)
			bareModel := g.registry.LookupProviderName(alias)
			if entry != nil && strings.TrimSpace(entry.ProviderName) != "" {
				bareModel = entry.ProviderName
			}
			provider := g.registry.LookupProviderByAlias(alias)
			if i := strings.IndexByte(alias, ':'); i > 0 && provider == "" {
				provider = alias[:i]
			}

			var cfg *thinkingpolicy.Config
			protocol, transport := "anthropic", "anthropic"
			if mc != nil {
				cfg = mc.ThinkingPolicy
				protocol = protoName(mc.Protocol)
				transport = protocol
				if gp := strings.TrimSpace(mc.GatewayProtocol); gp != "" {
					transport = gp
				}
			}
			caps := cfg.EnabledCapabilities()
			if caps == nil {
				caps = []string{}
			}
			models = append(models, overthinkingModelCaps{
				Alias:               alias,
				Model:               bareModel,
				Provider:            provider,
				Protocol:            protocol,
				Transport:           transport,
				ThinkingPolicy:      cfg,
				EnabledCapabilities: caps,
				Thresholds:          cfg.ResolvedThresholds(),
			})
		}
	}

	gatewayID := ""
	if g != nil && g.overthinkStore != nil {
		gatewayID = g.overthinkStore.Gateway()
	}
	writePlainJSON(w, http.StatusOK, overthinkingCapabilitiesResponse{
		OK:        true,
		GatewayID: gatewayID,
		Now:       time.Now().UnixMilli(),
		Defaults:  thinkingpolicy.DefaultThresholds(),
		Models:    models,
	})
}

func (g *gateway) handleOverthinkingHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	stateDir := ""
	shardDir := ""
	shardFile := ""
	storeOK := false
	var recorded, writeErrors int64
	if g != nil {
		stateDir = strings.TrimSpace(g.stateDir)
		if store := g.overthinkStore; store != nil {
			storeOK = true
			shardDir = store.Dir()
			shardFile = store.Path()
			if stateDir == "" && shardDir != "" {
				// shardDir = <stateDir>/gateway/features/overthinking/shards, 向上回推四级。
				stateDir = filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(shardDir))))
			}
		}
		if stateDir != "" {
			if abs, err := filepath.Abs(stateDir); err == nil {
				stateDir = abs
			}
			if shardDir == "" {
				shardDir = filepath.Join(stateDir, "gateway", "features", overthinkingFeatureID, "shards")
			}
		}
		recorded = atomic.LoadInt64(&g.overthinkRecorded)
		writeErrors = atomic.LoadInt64(&g.overthinkWriteErrors)
	}

	writePlainJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"feature":     overthinkingFeatureID,
		"stateDir":    stateDir,
		"shardDir":    shardDir,
		"shardFile":   shardFile,
		"storeOk":     storeOK,
		"recorded":    recorded,
		"writeErrors": writeErrors,
	})
}
