package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
	"github.com/anthropic/claude-go/pkg/gatewaytelemetry"
	"github.com/anthropic/claude-go/pkg/thinkingpolicy"
)

// 测试全部走 httptest.NewServer 本地桩上游, 不访问真实外网、不需要真实 API key。
// 注意: 按任务要求本文件只编写不执行 go test, 由主控统一编译验证。

func newOverthinkingTestGateway(t *testing.T, upstreamURL string, models map[string]modelconfig.ModelConfig) (*gateway, *gatewaytelemetry.Store) {
	t.Helper()
	t.Setenv("CLAUDE_GO_LLM_GATEWAY", "") // 禁止 ApplyGatewayOverride 改写 BaseURL
	if models == nil {
		models = map[string]modelconfig.ModelConfig{"p:m": {}}
	}
	cfg := modelconfig.ConfigJSON{
		Providers: map[string]modelconfig.ProviderConfig{
			"p": {
				Name:    "p",
				BaseURL: upstreamURL,
				APIKey:  "sk-test",
				Models:  models,
			},
		},
	}
	cfg.AI.DefaultModelAlias = "p:m"
	registry, resolver, err := modelconfig.LoadFromConfig(cfg)
	if err != nil {
		t.Fatalf("LoadFromConfig: %v", err)
	}

	stateDir := t.TempDir()
	store, err := gatewaytelemetry.NewStore(stateDir, overthinkingFeatureID, "host", "ot-test-inst")
	if err != nil {
		t.Fatalf("NewStore(overthinking): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	// 确保与 responses_ws 分片目录隔离。
	if strings.Contains(store.Dir(), "responses_ws") {
		t.Fatalf("overthinking shard dir must not be responses_ws: %s", store.Dir())
	}

	g := &gateway{
		registry:       registry,
		resolver:       resolver,
		tryPrefix:      "p",
		overthinkStore: store,
		stateDir:       stateDir,
	}
	return g, store
}

func readOverthinkingEvents(t *testing.T, store *gatewaytelemetry.Store) []overthinkingEvent {
	t.Helper()
	raw, err := os.ReadFile(store.Path())
	if err != nil {
		t.Fatalf("read overthinking shard: %v", err)
	}
	var out []overthinkingEvent
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev overthinkingEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("decode overthinking event line: %v", err)
		}
		out = append(out, ev)
	}
	return out
}

func doGatewayMessages(h http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "claude-cli/2.0.0 (test agent harness that has a very long user agent string "+strings.Repeat("x", 150)+")")
	req.Header.Set("X-Claude-Code-Session-Id", "sess-ot-123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func assertNoPTLPhrase(t *testing.T, text string) {
	t.Helper()
	lower := strings.ToLower(text)
	if strings.Contains(lower, "prompt is too long") || strings.Contains(lower, "prompt_too_long") {
		t.Fatalf("下游错误文案绝不能包含 PTL 触发短语: %q", text)
	}
}

func TestThinkingPolicyAnthropicPassthrough(t *testing.T) {
	pol := &thinkingpolicy.Config{
		EffortCeiling: "medium",
		DefaultEffort: "low",
	}
	var upstreamBody []byte
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/messages" {
			t.Errorf("passthrough upstream path = %s, want /messages", r.URL.Path)
		}
		upstreamBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"msg_pt","type":"message","role":"assistant","model":"m",
			"content":[
				{"type":"thinking","thinking":"一二三四五六"},
				{"type":"text","text":"这是一段足够长的正文回答，确保不会被静态规则判为退化输出。"}
			],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":12,"output_tokens":60,"output_tokens_details":{"thinking_tokens":20}}
		}`)
	}))
	defer up.Close()

	g, store := newOverthinkingTestGateway(t, up.URL, map[string]modelconfig.ModelConfig{
		"p:m": {Protocol: "anthropic", ThinkingPolicy: pol},
	})

	// 1) 入站带 enabled thinking + effort=max: ceiling 压到 medium, thinking 不动。
	body := `{"model":"p:m","max_tokens":512,"thinking":{"type":"enabled","budget_tokens":8000},"output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`
	rec := doGatewayMessages(newGatewayHandler(g), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var fwd map[string]any
	if err := json.Unmarshal(upstreamBody, &fwd); err != nil {
		t.Fatalf("upstream body json: %v", err)
	}
	oc, _ := fwd["output_config"].(map[string]any)
	if oc["effort"] != "medium" {
		t.Fatalf("forwarded effort = %v, want medium (effortCeiling)", oc["effort"])
	}
	th, _ := fwd["thinking"].(map[string]any)
	if th["type"] != "enabled" {
		t.Fatalf("forwarded thinking = %v, want enabled", th["thinking"])
	}

	events := readOverthinkingEvents(t, store)
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 overthinking event, got %d", len(events))
	}
	ev := events[0]
	if ev.Feature != overthinkingFeatureID {
		t.Fatalf("event feature = %q, want overthinking", ev.Feature)
	}
	if ev.ThinkTypeIn != "enabled" || ev.EffortIn != "max" || ev.ThinkTypeOut != "enabled" || ev.EffortOut != "medium" {
		t.Fatalf("unexpected thinking in/out: %+v", ev)
	}
	foundCeiling := false
	for _, a := range ev.AppliedPolicies {
		if a == "effort_ceiling" {
			foundCeiling = true
		}
	}
	if !foundCeiling || ev.AppliedPolicies == nil {
		t.Fatalf("applied_policies should include effort_ceiling, got %v", ev.AppliedPolicies)
	}
	if ev.ThinkingTokens != 20 || ev.ThinkingTokensEst != 20 {
		t.Fatalf("exact thinking_tokens should be 20 and est synced to 20, got tok=%d est=%v", ev.ThinkingTokens, ev.ThinkingTokensEst)
	}
	if ev.ThinkingChars != 6 {
		t.Fatalf("thinking_chars = %d, want 6", ev.ThinkingChars)
	}
	if ev.Transport != "anthropic" || ev.DispatchTransport != "anthropic" || ev.Model != "m" || ev.RequestedModel != "p:m" {
		t.Fatalf("unexpected transport/model fields: %+v", ev)
	}
	if ev.Status != "success" || ev.Quality != "ok" || ev.SessionID != "sess-ot-123" {
		t.Fatalf("unexpected status/quality/session: %+v", ev)
	}
	if len([]rune(ev.UserAgent)) > 120 {
		t.Fatalf("user_agent should be truncated to <=120 runes, got %d", len([]rune(ev.UserAgent)))
	}

	// 2) 入站未传 thinking / effort: DefaultEffort=low 注入 output_config.effort=low。
	upstreamBody = nil
	body2 := `{"model":"p:m","max_tokens":128,"messages":[{"role":"user","content":"hi"}]}`
	rec2 := doGatewayMessages(newGatewayHandler(g), body2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second status = %d, body=%s", rec2.Code, rec2.Body.String())
	}
	var fwd2 map[string]any
	_ = json.Unmarshal(upstreamBody, &fwd2)
	oc2, _ := fwd2["output_config"].(map[string]any)
	if oc2["effort"] != "low" {
		t.Fatalf("default_effort low not injected on passthrough: %v", fwd2["output_config"])
	}
	if evs := readOverthinkingEvents(t, store); len(evs) != 2 || evs[1].EffortOut != "low" || evs[1].EffortIn != "" {
		t.Fatalf("unexpected second event effort in/out: %+v", evs)
	}
}

func TestThinkingPolicyBridgeAnthropicSwitchesToMessages(t *testing.T) {
	var paths []string
	var upstreamBody []byte
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/messages" {
			upstreamBody = b
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"id":"msg_br","type":"message","role":"assistant","model":"m",
			"content":[{"type":"text","text":"原生 Anthropic 桥接成功返回的正文内容，足够长以避免退化判定。"}],
			"stop_reason":"end_turn",
			"usage":{"input_tokens":5,"output_tokens":40}
		}`)
	}))
	defer up.Close()

	pol := &thinkingpolicy.Config{DisabledMode: thinkingpolicy.DisabledBridgeAnthropic}
	g, store := newOverthinkingTestGateway(t, up.URL, map[string]modelconfig.ModelConfig{
		// Protocol=openai (非 anthropic), 但配置 bridge_anthropic: thinking.disabled 必须桥接到原生 /messages。
		"p:m": {Protocol: "openai", ThinkingPolicy: pol},
	})

	body := `{"model":"p:m","max_tokens":256,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`
	rec := doGatewayMessages(newGatewayHandler(g), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	if len(paths) != 1 || paths[0] != "/messages" {
		t.Fatalf("bridge should hit provider native /messages exactly once, got paths=%v", paths)
	}
	var fwd map[string]any
	if err := json.Unmarshal(upstreamBody, &fwd); err != nil {
		t.Fatalf("upstream json: %v", err)
	}
	th, _ := fwd["thinking"].(map[string]any)
	if th["type"] != "disabled" {
		t.Fatalf("bridge must preserve thinking.disabled intact, got thinking=%v body=%s", fwd["thinking"], string(upstreamBody))
	}

	events := readOverthinkingEvents(t, store)
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	ev := events[0]
	if ev.DispatchTransport != "anthropic" {
		t.Fatalf("dispatch_transport = %q, want anthropic", ev.DispatchTransport)
	}
	if ev.Transport != "openai" {
		t.Fatalf("transport should remain configured openai, got %q", ev.Transport)
	}
	hasBridge := false
	for _, a := range ev.AppliedPolicies {
		if a == "disabled_bridge_anthropic" {
			hasBridge = true
		}
	}
	if !hasBridge {
		t.Fatalf("applied_policies should contain disabled_bridge_anthropic, got %v", ev.AppliedPolicies)
	}
	if ev.ThinkTypeIn != "disabled" || ev.ThinkTypeOut != "disabled" || ev.Status != "success" {
		t.Fatalf("unexpected bridge event thinking/status: %+v", ev)
	}
}

func TestQuotaExhaustedPassthroughRewrites429To400(t *testing.T) {
	var calls int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		// 故意混入 "prompt is too long" 字样: 网关改写后必须彻底剔除, 防 CLI 触发紧急压缩。
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"GoUsageLimitError: prompt is too long — usage limit exceeded; see https://opencode.ai/docs/go"}}`)
	}))
	defer up.Close()

	g, store := newOverthinkingTestGateway(t, up.URL, nil) // protocol 缺省 anthropic → 透传
	rec := doGatewayMessages(newGatewayHandler(g), `{"model":"p:m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("quota-exhausted 429 must be rewritten to downstream 400, got %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("non-retryable 429 must only hit upstream once (in-place fast fail), got %d calls", n)
	}
	assertNoPTLPhrase(t, rec.Body.String())
	var env struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("error json: %v", err)
	}
	if env.Error.Type != "invalid_request_error" {
		t.Fatalf("error.type = %q, want invalid_request_error", env.Error.Type)
	}
	if !strings.Contains(env.Error.Message, "上游用量配额已耗尽") || !strings.Contains(env.Error.Message, "未切换模型") {
		t.Fatalf("message missing quota/in-place wording: %q", env.Error.Message)
	}

	events := readOverthinkingEvents(t, store)
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	ev := events[0]
	if ev.ErrorKind != "quota_exhausted" || ev.UpstreamStatus != 429 {
		t.Fatalf("event error_kind=%q upstream_status=%d, want quota_exhausted / 429", ev.ErrorKind, ev.UpstreamStatus)
	}
	if ev.Quality != "quota_exhausted" || ev.Status != "error" || ev.HTTPStatus != 400 {
		t.Fatalf("unexpected event status/quality/http_status: %+v", ev)
	}
	assertNoPTLPhrase(t, ev.ErrorKind)
}

func TestWriteUpstreamErrorQuotaExhaustedAndPassthrough400(t *testing.T) {
	t.Run("writeUpstreamError_API429NonRetryable", func(t *testing.T) {
		rec := httptest.NewRecorder()
		err := errors.New(`API 429 (套餐用量配额已耗尽(不可重试)): {"message":"GoUsageLimitError: usage limit exceeded, prompt is too long"}`)
		writeUpstreamError(rec, err)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		assertNoPTLPhrase(t, rec.Body.String())
		if !strings.Contains(rec.Body.String(), "未切换模型") {
			t.Fatalf("missing 未切换模型: %s", rec.Body.String())
		}
	})

	t.Run("writeUpstreamError_Transient429NotQuota", func(t *testing.T) {
		rec := httptest.NewRecorder()
		writeUpstreamError(rec, errors.New(`API 429 (请求频率超限(RPM)): rate_limit_error too many requests`))
		// 普通瞬时限流 429 不在改写范围内 (仍走原 502 上游错误路径, 不会被误标成配额耗尽)。
		if rec.Code == http.StatusBadRequest && strings.Contains(rec.Body.String(), "上游用量配额已耗尽") {
			t.Fatalf("transient RPM 429 must not be classified as quota exhausted: %s", rec.Body.String())
		}
	})

	t.Run("proxyPassthrough_400InsufficientQuota", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"insufficient_quota: prepaid account overdue"}}`)
		}))
		defer up.Close()
		g, store := newOverthinkingTestGateway(t, up.URL, nil)
		rec := doGatewayMessages(newGatewayHandler(g), `{"model":"p:m","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "上游用量配额已耗尽") {
			t.Fatalf("400 insufficient_quota should map to quota fast-fail 400, got %d body=%s", rec.Code, rec.Body.String())
		}
		events := readOverthinkingEvents(t, store)
		if len(events) != 1 || events[0].ErrorKind != "quota_exhausted" {
			t.Fatalf("expected quota_exhausted event, got %+v", events)
		}
	})
}

func TestOverthinkingSSEPassthroughObservation(t *testing.T) {
	thinkPart1 := "深度思考第一段内容"
	thinkPart2 := "深度思考第二段内容"
	wantThinkChars := len([]rune(thinkPart1 + thinkPart2))
	textDelta := "最终回复正文内容足够长，确保超过二十个字符的阈值线。"

	cases := []struct {
		name      string
		usageJSON string
		wantTok   int
	}{
		{
			name:      "anthropic_output_tokens_details_thinking_tokens",
			usageJSON: `{"output_tokens":90,"output_tokens_details":{"thinking_tokens":55}}`,
			wantTok:   55,
		},
		{
			name:      "opencode_tokens_reasoning",
			usageJSON: `{"output_tokens":90,"opencode":{"tokens":{"reasoning":42}}}`,
			wantTok:   42,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sse bytes.Buffer
			// 先塞一条超过 512KB 的巨行 (不应撑爆观察缓冲, 也不影响后续行解析与字节转发)。
			sse.WriteString("data: {\"type\":\"ping\",\"pad\":\"" + strings.Repeat("a", 600*1024) + "\"}\n\n")
			frames := []string{
				`{"type":"message_start","message":{"id":"msg_s","type":"message","role":"assistant","model":"m","content":[],"usage":{"input_tokens":123,"output_tokens":1}}}`,
				`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":` + mustJSONString(thinkPart1) + `}}`,
				`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":` + mustJSONString(thinkPart2) + `}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":` + mustJSONString(textDelta) + `}}`,
				`{"type":"content_block_stop","index":1}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":` + tc.usageJSON + `}`,
				`{"type":"message_stop"}`,
			}
			for _, f := range frames {
				sse.WriteString("event: message\ndata: " + f + "\n\n")
			}
			sseBytes := sse.Bytes()

			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				// 分两批写并 flush, 验证跨 Read 边界的行拼接与 pending 回放字节完全一致。
				half := len(sseBytes) / 2
				_, _ = w.Write(sseBytes[:half])
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				time.Sleep(10 * time.Millisecond)
				_, _ = w.Write(sseBytes[half:])
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}))
			defer up.Close()

			g, store := newOverthinkingTestGateway(t, up.URL, nil)
			body := `{"model":"p:m","max_tokens":512,"stream":true,"thinking":{"type":"enabled","budget_tokens":4096},"messages":[{"role":"user","content":"hi"}]}`
			rec := doGatewayMessages(newGatewayHandler(g), body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
			}
			if !bytes.Equal(rec.Body.Bytes(), sseBytes) {
				t.Fatalf("SSE forwarded bytes must be byte-identical to upstream (got %d bytes, want %d)", rec.Body.Len(), len(sseBytes))
			}

			events := readOverthinkingEvents(t, store)
			if len(events) != 1 {
				t.Fatalf("expected 1 event, got %d", len(events))
			}
			ev := events[0]
			if ev.ThinkingChars != wantThinkChars {
				t.Fatalf("thinking_chars = %d, want %d", ev.ThinkingChars, wantThinkChars)
			}
			if ev.OutputTokens != 90 || ev.InputTokens != 123 {
				t.Fatalf("tokens in/out = %d/%d, want 123/90", ev.InputTokens, ev.OutputTokens)
			}
			if ev.ThinkingTokens != tc.wantTok || ev.ThinkingTokensEst != float64(tc.wantTok) {
				t.Fatalf("thinking_tokens/est = %d/%v, want %d", ev.ThinkingTokens, ev.ThinkingTokensEst, tc.wantTok)
			}
			if ev.StopReason != "end_turn" || ev.Status != "success" || ev.Quality != "ok" {
				t.Fatalf("unexpected stop/status/quality: %+v", ev)
			}
			if ev.ThinkingRatio <= 0 {
				t.Fatalf("thinking_ratio should be > 0 for non-zero thinking tokens, got %v", ev.ThinkingRatio)
			}
			if !ev.Stream {
				t.Fatalf("stream flag should be true")
			}
		})
	}
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestOverthinkingCapabilitiesEndpoint(t *testing.T) {
	customPol := &thinkingpolicy.Config{
		NormalizeEffort: true,
		DisabledMode:    thinkingpolicy.DisabledEffortNone,
		EffortCeiling:   "high",
		Thresholds:      &thinkingpolicy.Thresholds{ThinkCharsWarn: 12345},
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not used", http.StatusNotFound)
	}))
	defer up.Close()

	g, _ := newOverthinkingTestGateway(t, up.URL, map[string]modelconfig.ModelConfig{
		"p:custom": {Protocol: "openai", GatewayProtocol: "openai-responses-ws", ThinkingPolicy: customPol},
		"p:plain":  {}, // 未配 thinkingPolicy 的模型也必须出现在列表里
	})

	req := httptest.NewRequest(http.MethodGet, "/admin/overthinking/capabilities", nil)
	rec := httptest.NewRecorder()
	newGatewayHandler(g).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("capabilities json: %v", err)
	}
	var defaults map[string]any
	if err := json.Unmarshal(raw["defaults"], &defaults); err != nil {
		t.Fatalf("defaults decode: %v", err)
	}
	wantKeys := map[string]bool{
		"thinkCharsWarn": true, "thinkCharsHigh": true, "thinkTokensWarn": true,
		"thinkRatioWarn": true, "minOutputTokensForRatio": true, "durationSecWarn": true,
		"chainCallsWarn": true, "chainRepeatToolRateWarn": true,
	}
	if len(defaults) != 8 {
		t.Fatalf("defaults should have exactly 8 camelCase keys, got %d: %v", len(defaults), defaults)
	}
	for k := range defaults {
		if !wantKeys[k] {
			t.Fatalf("unexpected defaults key %q (durationSecWatch must NOT exist)", k)
		}
	}
	if defaults["thinkCharsWarn"].(float64) != 8000 || defaults["thinkRatioWarn"].(float64) != 0.75 || defaults["durationSecWarn"].(float64) != 60 {
		t.Fatalf("unexpected default threshold values: %v", defaults)
	}

	var resp struct {
		OK        bool   `json:"ok"`
		GatewayID string `json:"gatewayId"`
		Now       int64  `json:"now"`
		Models    []struct {
			Alias               string             `json:"alias"`
			Model               string             `json:"model"`
			Provider            string             `json:"provider"`
			Protocol            string             `json:"protocol"`
			Transport           string             `json:"transport"`
			ThinkingPolicy      map[string]any     `json:"thinkingPolicy"`
			EnabledCapabilities []string           `json:"enabledCapabilities"`
			Thresholds          map[string]float64 `json:"thresholds"`
		} `json:"models"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode capabilities body: %v", err)
	}
	if !resp.OK || resp.GatewayID != "host" || resp.Now <= 0 || len(resp.Models) != 2 {
		t.Fatalf("unexpected top-level capabilities fields: ok=%v gw=%s now=%d n=%d", resp.OK, resp.GatewayID, resp.Now, len(resp.Models))
	}
	// 别名排序: p:custom 在前, p:plain 在后。
	first, second := resp.Models[0], resp.Models[1]
	if first.Alias != "p:custom" || second.Alias != "p:plain" {
		t.Fatalf("models not sorted by alias: %s, %s", first.Alias, second.Alias)
	}
	if first.Model != "custom" || first.Provider != "p" || first.Protocol != "openai" || first.Transport != "openai-responses-ws" {
		t.Fatalf("unexpected custom model metadata: %+v", first)
	}
	if first.ThinkingPolicy == nil || len(first.EnabledCapabilities) == 0 {
		t.Fatalf("custom model should have non-null policy and capabilities: %+v", first)
	}
	if first.Thresholds["thinkCharsWarn"] != 12345 || first.Thresholds["thinkCharsHigh"] != 20000 {
		t.Fatalf("custom thresholds should override thinkCharsWarn and inherit default thinkCharsHigh: %v", first.Thresholds)
	}
	// 未配置策略模型: thinkingPolicy=null, enabledCapabilities=[], thresholds=defaults。
	if second.ThinkingPolicy != nil {
		t.Fatalf("plain model thinkingPolicy should be null, got %v", second.ThinkingPolicy)
	}
	if second.EnabledCapabilities == nil || len(second.EnabledCapabilities) != 0 {
		t.Fatalf("plain model enabledCapabilities must be non-null [], got %#v", second.EnabledCapabilities)
	}
	if second.Thresholds["thinkCharsWarn"] != 8000 {
		t.Fatalf("plain model thresholds should equal defaults, got %v", second.Thresholds)
	}
	if second.Protocol != "anthropic" || second.Transport != "anthropic" {
		t.Fatalf("default protocol/transport should normalize to anthropic, got %s/%s", second.Protocol, second.Transport)
	}
}

func TestOverthinkingHealthEndpoint(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_h","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"健康检查桩响应正文内容，长度足够超过二十字符。"}],"stop_reason":"end_turn","usage":{"input_tokens":2,"output_tokens":30}}`)
	}))
	defer up.Close()

	g, store := newOverthinkingTestGateway(t, up.URL, nil)
	h := newGatewayHandler(g)

	// 先跑一个真实请求让 recorded=1。
	if rec := doGatewayMessages(h, `{"model":"p:m","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`); rec.Code != http.StatusOK {
		t.Fatalf("warmup request status = %d body=%s", rec.Code, rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/admin/overthinking/health", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d", rec.Code)
	}
	var body struct {
		OK         bool   `json:"ok"`
		Feature    string `json:"feature"`
		StateDir   string `json:"stateDir"`
		ShardDir   string `json:"shardDir"`
		ShardFile  string `json:"shardFile"`
		StoreOK    bool   `json:"storeOk"`
		Recorded   int64  `json:"recorded"`
		WriteError int64  `json:"writeErrors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("health json: %v", err)
	}
	if !body.OK || body.Feature != "overthinking" || !body.StoreOK || body.Recorded != 1 || body.WriteError != 0 {
		t.Fatalf("unexpected health counters/status: %+v", body)
	}
	if body.ShardFile != store.Path() || !strings.HasSuffix(body.ShardDir, filepath.Join("features", "overthinking", "shards")) {
		t.Fatalf("unexpected shard paths: %+v", body)
	}
}

func TestClassifyOverthinkingOutcomeRules(t *testing.T) {
	cases := []struct {
		name     string
		in       overthinkingOutcomeInput
		wantSt   string
		wantQual string
		wantErr  string
	}{
		{
			name:     "cancelled",
			in:       overthinkingOutcomeInput{ctxCancelled: true, downstreamStatus: 0},
			wantSt:   "cancelled",
			wantQual: "cancelled",
			wantErr:  "cancelled",
		},
		{
			name:     "quota_exhausted",
			in:       overthinkingOutcomeInput{downstreamStatus: 400, upstreamStatus: 429, quotaExhausted: true, upstreamFailed: true},
			wantSt:   "error",
			wantQual: "quota_exhausted",
			wantErr:  "quota_exhausted",
		},
		{
			name:     "http_error_fallback_kind",
			in:       overthinkingOutcomeInput{downstreamStatus: 502, upstreamStatus: 500, upstreamFailed: true},
			wantSt:   "error",
			wantQual: "error",
			wantErr:  "upstream_error",
		},
		{
			name: "pure_thinking_trunc",
			in: overthinkingOutcomeInput{downstreamStatus: 200, stopReason: "max_tokens",
				obs: thinkingpolicy.BuildObservation(1000, 0, 0, 0, 0, 500, "max_tokens")},
			wantSt:   "success",
			wantQual: "pure_thinking_trunc",
		},
		{
			name: "truncated_with_text",
			in: overthinkingOutcomeInput{downstreamStatus: 200, stopReason: "max_tokens",
				obs: thinkingpolicy.BuildObservation(100, 50, 0, 0, 0, 500, "max_tokens")},
			wantSt:   "success",
			wantQual: "truncated",
		},
		{
			name:     "empty",
			in:       overthinkingOutcomeInput{downstreamStatus: 200, stopReason: "end_turn", obs: thinkingpolicy.BuildObservation(0, 0, 0, 0, 0, 10, "end_turn")},
			wantSt:   "success",
			wantQual: "empty",
		},
		{
			name: "refusal",
			in: overthinkingOutcomeInput{downstreamStatus: 200, stopReason: "refusal",
				obs: thinkingpolicy.BuildObservation(50, 10, 0, 0, 0, 20, "refusal")},
			wantSt:   "success",
			wantQual: "refusal",
		},
		{
			name: "degenerate",
			in: overthinkingOutcomeInput{downstreamStatus: 200, stopReason: "end_turn",
				obs: thinkingpolicy.BuildObservation(300, 10, 0, 0, 0, 100, "end_turn")},
			wantSt:   "success",
			wantQual: "degenerate",
		},
		{
			name: "tool_use_not_degenerate",
			in: overthinkingOutcomeInput{downstreamStatus: 200, stopReason: "tool_use",
				obs: thinkingpolicy.BuildObservation(300, 5, 40, 1, 0, 100, "tool_use")},
			wantSt:   "success",
			wantQual: "ok",
		},
		{
			name: "ok",
			in: overthinkingOutcomeInput{downstreamStatus: 200, stopReason: "end_turn",
				obs: thinkingpolicy.BuildObservation(300, 40, 0, 0, 0, 120, "end_turn")},
			wantSt:   "success",
			wantQual: "ok",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, qual, ek := classifyOverthinkingOutcome(tc.in)
			if st != tc.wantSt || qual != tc.wantQual || ek != tc.wantErr {
				t.Fatalf("got (%s, %s, %q), want (%s, %s, %q)", st, qual, ek, tc.wantSt, tc.wantQual, tc.wantErr)
			}
		})
	}
}

func TestBridgeToAnthropicDecisionMatrix(t *testing.T) {
	polBridge := &thinkingpolicy.Config{DisabledMode: thinkingpolicy.DisabledBridgeAnthropic}
	polEffortNone := &thinkingpolicy.Config{DisabledMode: thinkingpolicy.DisabledEffortNone}
	disabled := thinkingpolicy.RequestedThinking{ThinkingType: "disabled"}
	enabled := thinkingpolicy.RequestedThinking{ThinkingType: "enabled"}

	if !bridgeToAnthropic(polBridge, disabled, "openai-responses-ws", "http://127.0.0.1:9999", false) {
		t.Fatal("bridge_anthropic + disabled + non-anthropic transport + baseURL should bridge")
	}
	if bridgeToAnthropic(polBridge, enabled, "openai", "http://127.0.0.1:9999", false) {
		t.Fatal("enabled thinking must not bridge via disabledMode")
	}
	if bridgeToAnthropic(polBridge, disabled, "anthropic", "http://127.0.0.1:9999", false) {
		t.Fatal("already anthropic transport must not trigger bridge")
	}
	if bridgeToAnthropic(polBridge, disabled, "openai", "", false) {
		t.Fatal("empty BaseURL must not bridge")
	}
	if bridgeToAnthropic(polEffortNone, disabled, "openai", "http://127.0.0.1:9999", false) {
		t.Fatal("effort_none policy should stay on translation transport")
	}
	if bridgeToAnthropic(polBridge, disabled, "openai", "http://127.0.0.1:9999", true) {
		t.Fatal("videoForceOpenAI must not be hijacked away to anthropic passthrough")
	}
}
