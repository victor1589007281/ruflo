package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/thinkingpolicy"
	"github.com/anthropic/claude-go/pkg/types"
)

func TestClassify429UsageLimitWithHTTPSURLNotTPM(t *testing.T) {
	// 回归钉住: 错误体里的 "https://..." 包含子串 "tps"，不能因此误判为 TPM 重试风暴。
	body := `{"type":"error","error":{"type":"GoUsageLimitError","code":"GoUsageLimitError","message":"GoUsageLimitError: Monthly usage limit exceeded. See https://opencode.ai/docs/go"}}`
	if got := Classify429(429, body); got != RateLimitUsageLimit {
		t.Fatalf("Classify429(GoUsageLimitError with https URL) = %v, want RateLimitUsageLimit", got)
	}
	if IsNonRetryable429(429, body) != true || IsQuotaExhaustedBody(429, body) != true {
		t.Fatalf("GoUsageLimitError must be non-retryable quota_exhausted")
	}
	if Classify429(429, body).ShouldRetry() {
		t.Fatalf("RateLimitUsageLimit.ShouldRetry must be false")
	}
	// 兼容字符串匹配 "不可重试"
	if !strings.Contains(RateLimitUsageLimit.String(), "不可重试") {
		t.Fatalf("RateLimitUsageLimit.String() = %s", RateLimitUsageLimit.String())
	}
	// 瞬时限流保持可重试
	for _, b := range []string{
		`{"error":{"message":"concurrency allocated quota exceeded"}}`,
		`{"error":{"message":"BurstRate exceeded"}}`,
		`{"error":{"message":"allocation_quota / tpm exceeded"}}`,
		`{"error":{"message":"Too many requests"}}`,
	} {
		k := Classify429(429, b)
		if !k.ShouldRetry() {
			t.Fatalf("transient 429 %s must remain retryable, got %v", b, k)
		}
	}
	if Classify429(503, "overloaded") != RateLimitOverloaded || RateLimitUnknown != 0 {
		t.Fatalf("existing iota values shifted unexpectedly")
	}
}

func TestDoWithRetryStopsOnQuota429AndReplaysBody(t *testing.T) {
	var hits atomic.Int32
	quotaBody := `{"error":{"code":"GoUsageLimitError","message":"usage limit exceeded https://example.test/tps"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, quotaBody)
	}))
	defer srv.Close()

	p := DefaultGatewayRetryPolicy()
	p.Base = time.Millisecond
	p.Max = 5 * time.Millisecond
	resp, attempts, err := DoWithRetry(context.Background(), srv.Client(), p, func() (*http.Request, error) {
		return http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(`{"model":"m"}`))
	})
	if err != nil {
		t.Fatalf("DoWithRetry err: %v", err)
	}
	defer resp.Body.Close()
	if attempts != 1 || hits.Load() != 1 {
		t.Fatalf("quota 429 must stop at 1 attempt, got attempts=%d hits=%d", attempts, hits.Load())
	}
	gotBody, _ := io.ReadAll(resp.Body)
	if string(gotBody) != quotaBody {
		t.Fatalf("replayed body mismatch: got %q want %q", gotBody, quotaBody)
	}
}

func TestDoWithRetryStillRetriesTransientRPM429(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"Too Many Requests"}}`)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()

	p := DefaultGatewayRetryPolicy()
	p.MaxRetries = 2
	p.Base = time.Millisecond
	p.Max = 5 * time.Millisecond
	resp, attempts, err := DoWithRetry(context.Background(), srv.Client(), p, func() (*http.Request, error) {
		return http.NewRequest(http.MethodPost, srv.URL, strings.NewReader(`{"model":"m"}`))
	})
	if err != nil {
		t.Fatalf("DoWithRetry err: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || attempts != 2 || hits.Load() != 2 {
		t.Fatalf("transient RPM 429 should retry to success: status=%d attempts=%d hits=%d", resp.StatusCode, attempts, hits.Load())
	}
}

func TestAnthropicToResponsesThinkingPolicy(t *testing.T) {
	thDisabled, _ := json.Marshal(map[string]any{"type": "disabled"})
	thEnabled4096, _ := json.Marshal(map[string]any{"type": "enabled", "budget_tokens": 4096})
	ocXHigh, _ := json.Marshal(map[string]any{"effort": "xhigh"})

	// 1) nil policy: 保持历史行为 —— DeepSeek thinking.disabled 省略 reasoning
	rNil, err := anthropicToResponses(types.APIRequest{Model: "deepseek-v4.1-flash", Thinking: thDisabled}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rNil.Reasoning != nil {
		t.Fatalf("nil policy must keep legacy DeepSeek omit, got %+v", rNil.Reasoning)
	}

	// 2) effort_none + normalizeEffort + budgetEffort + ceiling
	p := &thinkingpolicy.Config{
		DisabledMode:    thinkingpolicy.DisabledEffortNone,
		NormalizeEffort: true,
		BudgetEffort:    true,
		EffortCeiling:   "high",
		OpenAIThinking:  "",
	}
	rDis, err := anthropicToResponses(types.APIRequest{Model: "deepseek-v4.1-flash", Thinking: thDisabled}, true, p)
	if err != nil {
		t.Fatal(err)
	}
	if rDis.Reasoning == nil || rDis.Reasoning.Effort != "none" {
		t.Fatalf("effort_none policy must produce reasoning.effort=none on DeepSeek, got %+v", rDis.Reasoning)
	}

	rBudget, err := anthropicToResponses(types.APIRequest{Model: "deepseek-v4.1-flash", Thinking: thEnabled4096}, false, p)
	if err != nil {
		t.Fatal(err)
	}
	if rBudget.Reasoning == nil || rBudget.Reasoning.Effort != "low" {
		t.Fatalf("budgetEffort 4096 should map to low, got %+v", rBudget.Reasoning)
	}

	rCeil, err := anthropicToResponses(types.APIRequest{Model: "deepseek-v4.1-flash", OutputConfig: ocXHigh}, false, p)
	if err != nil {
		t.Fatal(err)
	}
	if rCeil.Reasoning == nil || rCeil.Reasoning.Effort != "high" {
		t.Fatalf("effortCeiling high must cap xhigh to high, got %+v", rCeil.Reasoning)
	}

	// 3) buildOpenAIResponsesRequest 透传序列化到 wire JSON
	c := NewClient("http://127.0.0.1:1/v1", "k", "deepseek-v4.1-flash")
	c.Protocol = ProtocolOpenAIResponses
	c.ThinkingPolicy = p
	_, body, err := c.buildOpenAIResponsesRequest(types.APIRequest{
		Model: "deepseek-v4.1-flash", MaxTokens: 1024, Thinking: thDisabled,
		Messages: textMessages(),
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	reasoning, _ := wire["reasoning"].(map[string]any)
	if reasoning == nil || reasoning["effort"] != "none" {
		t.Fatalf("wire reasoning.effort want none, got %v (body=%s)", wire["reasoning"], body)
	}
}

func TestBuildOpenAIRequestThinkingAtomicSwitch(t *testing.T) {
	thEnabled, _ := json.Marshal(map[string]any{"type": "enabled", "budget_tokens": 2048})
	req := types.APIRequest{Model: "m", MaxTokens: 128, Thinking: thEnabled}

	cOff := NewClient("http://127.0.0.1:1/v1", "k", "m")
	oreqOff, _, err := cOff.buildOpenAIRequest(req, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(oreqOff.Thinking) != 0 || oreqOff.ReasoningEffort != "" {
		t.Fatalf("openaiThinking off must not emit thinking/reasoning_effort, got %+v", oreqOff)
	}

	cOn := NewClient("http://127.0.0.1:1/v1", "k", "m")
	cOn.ThinkingPolicy = &thinkingpolicy.Config{
		OpenAIThinking: thinkingpolicy.OpenAIThinkingBoth,
		BudgetLowMax:   4096,
		BudgetHighMax:  24576,
	}
	oreqOn, body, err := cOn.buildOpenAIRequest(req, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(oreqOn.Thinking) == 0 || oreqOn.ReasoningEffort != "low" {
		t.Fatalf("openaiThinking both should emit thinking + budget effort low, got thinking=%s effort=%s", oreqOn.Thinking, oreqOn.ReasoningEffort)
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatal(err)
	}
	if raw["reasoning_effort"] != "low" || raw["thinking"] == nil {
		t.Fatalf("openai wire JSON missing thinking/reasoning_effort: %s", body)
	}
}

func TestUsageUnmarshalThinkingTokensSources(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{`{"input_tokens":10,"output_tokens":50,"output_tokens_details":{"thinking_tokens":33}}`, 33},
		{`{"input_tokens":10,"output_tokens":50,"output_tokens_details":{"reasoning_tokens":21}}`, 21},
		{`{"input_tokens":10,"output_tokens":50,"opencode":{"tokens":{"reasoning":12}}}`, 12},
		{`{"input_tokens":10,"output_tokens":50,"thinking_tokens":7}`, 7},
	}
	for _, tc := range cases {
		var u types.Usage
		if err := json.Unmarshal([]byte(tc.in), &u); err != nil {
			t.Fatal(err)
		}
		if u.ThinkingTokens != tc.want {
			t.Fatalf("Usage.UnmarshalJSON(%s).ThinkingTokens = %d, want %d", tc.in, u.ThinkingTokens, tc.want)
		}
	}
}

func TestStreamMessageThinkingObservationAndQuotaFastFail(t *testing.T) {
	// A. 流式思考观测写入 LLMCallRecord（含 thinking_duration_ms 非负、纯思考截断判定）
	srvOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		frames := []string{
			`{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","content":[],"model":"m","usage":{"input_tokens":10,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"让我先认真想一想这个问题的所有边界条件"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"，再想一想备用方案是否更稳妥一些呢"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":1200,"output_tokens_details":{"thinking_tokens":1200}}}`,
			`{"type":"message_stop"}`,
		}
		for _, f := range frames {
			_, _ = io.WriteString(w, "data: "+f+"\n\n")
		}
	}))
	defer srvOK.Close()

	c := NewClient(srvOK.URL, "k", "m")
	c.Client = srvOK.Client()
	c.RetryCount = 0
	got := make(chan LLMCallRecord, 4)
	c.OnLLMMetrics = func(rec LLMCallRecord) { got <- rec }

	ev, errc := c.StreamMessage(context.Background(), textMessages(), nil, nil, 1200)
	for range ev {
	}
	for err := range errc {
		if err != nil {
			t.Fatalf("stream unexpected err: %v", err)
		}
	}
	select {
	case rec := <-got:
		if rec.ThinkingChars == 0 || rec.ThinkingTokens != 1200 {
			t.Fatalf("thinking observation missing: chars=%d tokens=%d", rec.ThinkingChars, rec.ThinkingTokens)
		}
		if !rec.PureThinkingTruncation {
			t.Fatalf("PureThinkingTruncation must be true for max_tokens with thinking-only")
		}
		if rec.AppliedThinkingPolicies == nil {
			t.Fatalf("AppliedThinkingPolicies should be non-nil slice")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for LLMCallRecord")
	}

	// B. 429 GoUsageLimitError 在 api.Client 内原地快速失败，绝不重试也不触发 fallback
	var hits atomic.Int32
	srv429 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"code":"GoUsageLimitError","message":"GoUsageLimitError: usage limit exceeded, https://opencode.ai/go"}}`)
	}))
	defer srv429.Close()

	cq := NewClient(srv429.URL, "k", "m")
	cq.Client = srv429.Client()
	cq.RetryCount = 4
	cq.RetryBase = time.Millisecond
	cq.RetryMax = 5 * time.Millisecond
	cq.AutoFallbackEnabled = false
	gotQ := make(chan LLMCallRecord, 8)
	cq.OnLLMMetrics = func(rec LLMCallRecord) { gotQ <- rec }

	_, err := cq.SendMessage(context.Background(), textMessages(), nil, nil, 64)
	if err == nil {
		t.Fatal("expected error on quota 429")
	}
	if !strings.Contains(err.Error(), "不可重试") {
		t.Fatalf("error message should say non-retryable, got: %v", err)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("quota 429 must hit upstream exactly once (no retry storm), got %d hits", n)
	}
	close(gotQ)
	foundQuotaRec := false
	for rec := range gotQ {
		if rec.Status == "error" && rec.ErrorKind == "quota_exhausted" {
			foundQuotaRec = true
			if rec.HTTPStatus != 429 {
				t.Fatalf("quota error record HTTPStatus = %d, want 429", rec.HTTPStatus)
			}
		}
	}
	if !foundQuotaRec {
		t.Fatalf("expected emitted LLMCallRecord with Status=error ErrorKind=quota_exhausted")
	}
}
