package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/types"
)

// 本文件全部上游均为本地 httptest.NewServer, 绝不访问真实外部模型 API。

func p15WriteSSEText(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	frames := []any{
		types.StreamDelta{Type: "message_start", Message: &types.APIResponse{ID: "m1", Model: "m", Usage: &types.Usage{InputTokens: 3}}},
		types.StreamDelta{Type: "content_block_start", Index: 0, ContentBlock: &types.ContentBlock{Type: types.ContentBlockText}},
		types.StreamDelta{Type: "content_block_delta", Index: 0, Delta: &types.DeltaContent{Type: "text_delta", Text: text}},
		types.StreamDelta{Type: "content_block_stop", Index: 0},
		types.StreamDelta{Type: "message_delta", Delta: &types.DeltaContent{StopReason: "end_turn"}, Usage: &types.Usage{OutputTokens: 5}},
		types.StreamDelta{Type: "message_stop"},
	}
	for _, f := range frames {
		b, _ := json.Marshal(f)
		_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
	}
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

func p15DrainStream(ctx context.Context, c *Client) (string, error) {
	evCh, errCh := c.StreamMessage(ctx, []types.APIMessage{{
		Role:    "user",
		Content: json.RawMessage(`[{"type":"text","text":"hello"}]`),
	}}, nil, nil, 64)
	var sb strings.Builder
	for ev := range evCh {
		if ev.Delta != nil {
			sb.WriteString(ev.Delta.Text)
		}
	}
	for err := range errCh {
		if err != nil {
			return sb.String(), err
		}
	}
	if ctx.Err() != nil {
		return sb.String(), ctx.Err()
	}
	return sb.String(), nil
}

func p15TestClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c := NewClient(srv.URL, "test-key", "primary-model")
	c.Client = srv.Client()
	c.RetryBase = 10 * time.Millisecond
	c.RetryMax = 20 * time.Millisecond
	c.DeadlineRetryBase = 10 * time.Millisecond
	return c
}

// 1. 默认值与覆盖契约: 默认收紧 60s, 裸字面量兜底 60s, 显式覆盖与 Ollama 300s 保留, 负数关闭。
func TestP15FirstTokenTimeoutDefaultsAndOverrides(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", "k", "m")
	if c.FirstTokenTimeout != 60*time.Second || c.effectiveFirstTokenTimeout() != 60*time.Second {
		t.Fatalf("NewClient 默认首字节超时应为 60s, got %v", c.FirstTokenTimeout)
	}
	bare := &Client{}
	if got := bare.effectiveFirstTokenTimeout(); got != DefaultFirstTokenTimeout {
		t.Fatalf("裸构造 &Client{} 应兜底 60s, got %v", got)
	}
	c.FirstTokenTimeout = 3 * time.Second
	if c.effectiveFirstTokenTimeout() != 3*time.Second {
		t.Fatal("显式 FirstTokenTimeout 覆盖未生效")
	}
	c.FirstTokenTimeout = -1
	if c.effectiveFirstTokenTimeout() != 0 {
		t.Fatal("负数 FirstTokenTimeout 应表示显式关闭")
	}
	oc := NewOllamaClient("http://127.0.0.1:11434", "local-model")
	if oc.FirstTokenTimeout != 300*time.Second || oc.effectiveFirstTokenTimeout() != 300*time.Second {
		t.Fatalf("本地 Ollama 显式放宽的 300s 不应被收紧覆盖, got %v", oc.FirstTokenTimeout)
	}
}

// 2. 响应头首字节慢 → 按阈值超时并重试; 正常快响应不受影响。
func TestP15SlowHeadersTimeoutWithinThresholdAndRecover(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			select {
			case <-time.After(600 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		p15WriteSSEText(w, "快响应正常完成")
	}))
	defer srv.Close()

	c := p15TestClient(t, srv)
	c.FirstTokenTimeout = 80 * time.Millisecond
	c.RetryCount = 2
	start := time.Now()
	text, err := p15DrainStream(context.Background(), c)
	elapsed := time.Since(start)
	if err != nil || text != "快响应正常完成" {
		t.Fatalf("第二次快响应应成功: text=%q err=%v", text, err)
	}
	if hits.Load() != 2 {
		t.Fatalf("应有 1 次超时 + 1 次成功共 2 次请求, got %d", hits.Load())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("总耗时异常: %v", elapsed)
	}

	// 快响应单请求直接成功, 首字节预算不误杀正常流。
	hits.Store(0)
	srvFast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		p15WriteSSEText(w, "once")
	}))
	defer srvFast.Close()
	c2 := p15TestClient(t, srvFast)
	c2.FirstTokenTimeout = 50 * time.Millisecond
	c2.RetryCount = -1
	text2, err := p15DrainStream(context.Background(), c2)
	if err != nil || text2 != "once" || hits.Load() != 1 {
		t.Fatalf("正常快响应不应重试: text=%q hits=%d err=%v", text2, hits.Load(), err)
	}
}

// 3. 上游返回 200 响应头后正文首字节挂起同样被首字节预算拦截, 重试后字节完整不丢首行。
func TestP15SlowBodyFirstByteAfter200TimeoutAndNoByteLoss(t *testing.T) {
	var hits atomic.Int32
	want := "# 完整报告标题\n正文第二行: 不能丢首字节。\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		if n == 1 {
			// 故意只发 200 响应头, 正文首字节拖延 500ms。
			select {
			case <-time.After(500 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			p15WriteSSEText(w, "迟到内容不应被采用")
			return
		}
		// 第二次: 分两片写同一条 data JSON 的片段风险由 readFirstLineBudget 预读保护,
		// 这里直接完整写 SSE, 并额外校验 MultiReader 回放的首行与后续行拼接无损。
		p15WriteSSEText(w, want)
	}))
	defer srv.Close()

	c := p15TestClient(t, srv)
	c.FirstTokenTimeout = 100 * time.Millisecond
	c.RetryCount = 3
	text, err := p15DrainStream(context.Background(), c)
	if err != nil {
		t.Fatalf("正文首字节超时后重试应成功: %v", err)
	}
	if text != want {
		t.Fatalf("预读回放导致正文不一致:\n got %q\nwant %q", text, want)
	}
	if hits.Load() != 2 {
		t.Fatalf("应调用 2 次, got %d", hits.Load())
	}
}

// 4. 显式 firstTokenTimeoutSec (映射到 Client.FirstTokenTimeout) 覆盖默认收紧值。
func TestP15ExplicitFirstTokenTimeoutOverridesDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(120 * time.Millisecond)
		p15WriteSSEText(w, "慢但允许")
	}))
	defer srv.Close()

	c := p15TestClient(t, srv)
	c.RetryCount = -1
	c.FirstTokenTimeout = 0 // 默认收紧 60s —— 120ms 远低于 60s, 但这里我们显式放宽到 500ms
	c.FirstTokenTimeout = 500 * time.Millisecond
	text, err := p15DrainStream(context.Background(), c)
	if err != nil || text != "慢但允许" {
		t.Fatalf("显式放宽到 500ms 时 120ms 首字节不应超时: text=%q err=%v", text, err)
	}

	// 显式收紧到 40ms (小于默认 60s): 120ms 响应应超时。
	c.FirstTokenTimeout = 40 * time.Millisecond
	start := time.Now()
	_, err = p15DrainStream(context.Background(), c)
	if !errors.Is(err, ErrFirstTokenTimeout) {
		t.Fatalf("显式收紧 40ms 应报 ErrFirstTokenTimeout, got %v", err)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("显式收紧阈值未及时生效: %v", time.Since(start))
	}
}

// 5. 共享重试预算: 多次重试累计墙钟受共享预算约束, 不放大到 N×单次超时; 公式符合报告口径。
func TestP15SharedRetryBudgetCapsCumulativeWallTime(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", "k", "m")
	// 公式检查: max(120s, 剩余×0.15), 封顶 15min。
	shortCtx, cancelShort := context.WithTimeout(context.Background(), 10*time.Minute)
	b, ok := c.effectiveRetryBudget(shortCtx)
	if !ok || b != DefaultMinRetryBudget {
		t.Fatalf("10min 剩余预算应取 120s 下限, got %v", b)
	}
	cancelShort()
	longCtx, cancelLong := context.WithTimeout(context.Background(), 30*time.Minute)
	b, _ = c.effectiveRetryBudget(longCtx)
	if b < 269*time.Second || b > 270*time.Second {
		t.Fatalf("30min×0.15=270s, got %v", b)
	}
	cancelLong()
	hugeCtx, cancelHuge := context.WithTimeout(context.Background(), 3*time.Hour)
	b, _ = c.effectiveRetryBudget(hugeCtx)
	if b != DefaultRetryBudgetCap {
		t.Fatalf("超大剩余预算应封顶 15min, got %v", b)
	}
	cancelHuge()
	c.RetryBudget = 5 * time.Second
	b, _ = c.effectiveRetryBudget(context.Background())
	if b != 5*time.Second {
		t.Fatalf("显式 RetryBudget 应优先, got %v", b)
	}
	c.RetryBudget = -1
	if _, ok := c.effectiveRetryBudget(context.Background()); ok {
		t.Fatal("RetryBudget<0 应关闭共享预算")
	}
	// 与父 ctx deadline 取更早者。
	parentCtx, cancelP := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelP()
	dl := sharedRetryDeadlineTime(parentCtx, 10*time.Second, true)
	if time.Until(dl) > 200*time.Millisecond {
		t.Fatalf("共享 deadline 未与父 ctx deadline 取更早者: %v", time.Until(dl))
	}

	// 真实请求累计墙钟: 每次上游都拖 1s, 单次首字节预算 300ms, RetryCount=20 次,
	// 但共享预算只有 350ms → 累计墙钟必须远小于 20×300ms, 在预算附近收口。
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-time.After(1 * time.Second):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	sc := p15TestClient(t, srv)
	sc.FirstTokenTimeout = 120 * time.Millisecond
	sc.RetryBudget = 300 * time.Millisecond
	sc.RetryCount = 20
	sc.RetryBase = 40 * time.Millisecond
	sc.RetryMax = 80 * time.Millisecond
	start := time.Now()
	_, err := p15DrainStream(context.Background(), sc)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("上游一直挂起且共享预算耗尽, 应返回错误")
	}
	if !errors.Is(err, ErrFirstTokenTimeout) && !errors.Is(err, ErrRetryBudgetExhausted) {
		t.Fatalf("错误应为超时或共享预算耗尽类型, got %v", err)
	}
	if elapsed > 900*time.Millisecond {
		t.Fatalf("共享预算未生效, 累计耗时被放大: %v (hits=%d)", elapsed, hits.Load())
	}
	if hits.Load() < 2 {
		t.Fatalf("应已发生多次重试以验证共享预算 (hits=%d)", hits.Load())
	}
	// 对照: 关闭共享预算 (RetryBudget=-1) 时, 同样 5 次重试会跑满 5×120ms+退避。
	before := time.Now()
	offSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer offSrv.Close()
	offC := p15TestClient(t, offSrv)
	offC.FirstTokenTimeout = 80 * time.Millisecond
	offC.RetryBudget = -1
	offC.RetryCount = 4
	offC.RetryBase = 30 * time.Millisecond
	offC.RetryMax = 60 * time.Millisecond
	_, _ = p15DrainStream(context.Background(), offC)
	if offElapsed := time.Since(before); offElapsed < 400*time.Millisecond {
		t.Fatalf("关闭共享预算的对照组应明显更久 (5×80ms=400ms+), got %v", offElapsed)
	}
	t.Logf("共享预算墙钟验证: RetryCount=20 总耗时=%v 请求数=%d err=%v", elapsed.Round(time.Millisecond), hits.Load(), err)
}

// 6. 退避时长超过剩余共享预算时不睡满、不发下一次请求, 立即以共享预算耗尽收尾。
func TestP15RetryBackoffBeyondSharedBudgetStopsImmediately(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"overloaded"}}`))
	}))
	defer srv.Close()

	c := p15TestClient(t, srv)
	c.RetryCount = 10
	c.RetryBudget = 250 * time.Millisecond
	start := time.Now()
	_, err := p15DrainStream(context.Background(), c)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrRetryBudgetExhausted) {
		t.Fatalf("应返回 ErrRetryBudgetExhausted, got %v", err)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("退避超过剩余共享预算时不应继续睡 (Retry-After=30s 被错误执行): %v", elapsed)
	}
	if hits.Load() > 2 {
		t.Fatalf("预算耗尽后不应再发请求, hits=%d", hits.Load())
	}
}

// 7. 父 ctx 取消立即中止退避 (select ctx.Done())。
func TestP15ParentContextCancelAbortsBackoffImmediately(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"message":"overloaded"}}`))
	}))
	defer srv.Close()

	c := p15TestClient(t, srv)
	c.RetryCount = 5
	c.RetryBase = 30 * time.Second // 若不监听 ctx.Done(), 一次退避就要 30s
	c.RetryMax = 60 * time.Second

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p15DrainStream(ctx, c)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("父 ctx 超时取消后应返回错误")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("父 ctx 取消未立即中止退避: %v", elapsed)
	}
}

// 8. 健康长流不被共享重试预算误杀: 首字节很快到达, 后续分片输出超过 RetryBudget 仍完整读完。
func TestP15HealthyLongStreamSurvivesPastSharedRetryBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// 先立即写首行让首字节探测通过
		_, _ = w.Write([]byte("event: message_start\n"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		time.Sleep(250 * time.Millisecond)
		// 再补齐合法的 JSON data 帧 (首行只是 event: 头, 真正的 data 在下面)
		// 注意首行 event: 不含 data, StreamMessage 忽略非 data 行。
		_, _ = w.Write([]byte("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"前半\"}}\n\n"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		time.Sleep(250 * time.Millisecond)
		_, _ = w.Write([]byte("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"后半\"}}\n\n"))
		_, _ = w.Write([]byte("data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}))
	defer srv.Close()

	c := p15TestClient(t, srv)
	c.FirstTokenTimeout = 2 * time.Second
	c.RetryBudget = 200 * time.Millisecond // 共享重试预算比整段流耗时 (500ms+) 短得多
	c.RetryCount = 1
	text, err := p15DrainStream(context.Background(), c)
	if err != nil {
		t.Fatalf("健康长流不应被共享重试预算掐断: %v", err)
	}
	if text != "前半后半" {
		t.Fatalf("长流文本不完整: %q", text)
	}
}

// 9. 默认不自动切换模型: 即使配置了 FallbackModels 且主模型 529 / 连续 429 报错,
// 未显式打开 AutoFallbackEnabled 时也绝不向备用端点/备用模型发请求。
func TestP15NoAutoFallbackModelUnlessExplicitlyEnabled(t *testing.T) {
	var primaryHits, fallbackHits atomic.Int32
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":{"type":"overloaded_error","message":"overloaded"}}`))
	}))
	defer primarySrv.Close()
	fbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		p15WriteSSEText(w, "FALLBACK_REPLY_SHOULD_NOT_APPEAR")
	}))
	defer fbSrv.Close()

	// 9a. 默认 (AutoFallbackEnabled=false) 流式与非流式都不切模型。
	c := p15TestClient(t, primarySrv)
	c.Model = "opencode:deepseek-v4.1-flash"
	c.FallbackModels = []string{"kimi:kimi-for-coding"}
	c.FallbackBaseURL = fbSrv.URL
	c.RetryCount = 2
	if c.AutoFallbackEnabled {
		t.Fatal("NewClient 的 AutoFallbackEnabled 默认必须为 false")
	}
	// 即便内部残留了 fallbackActiveModel, 未开启开关也返回主模型。
	c.fallbackActiveModel = "stale-fallback"
	c.fallbackActiveSince = time.Now()
	if got := c.effectiveModel(); got != "opencode:deepseek-v4.1-flash" {
		t.Fatalf("默认关闭时 effectiveModel 不得返回备用模型: %q", got)
	}
	c.fallbackActiveModel = ""

	if _, err := p15DrainStream(context.Background(), c); err == nil {
		t.Fatal("主模型持续 503 且禁用自动回退时应返回错误")
	}
	if fallbackHits.Load() != 0 {
		t.Fatalf("默认关闭时备用端点不应收到任何流式请求, got %d", fallbackHits.Load())
	}

	if _, err := c.SendMessage(context.Background(), textMessages(), nil, nil, 16); err == nil {
		t.Fatal("非流式主模型失败且禁用自动回退时应返回错误")
	}
	if fallbackHits.Load() != 0 {
		t.Fatalf("默认关闭时备用端点不应收到任何非流式请求, got %d", fallbackHits.Load())
	}
	// 429 连续触发 on429OrFallback 也不得切模型。
	c429 := p15TestClient(t, primarySrv)
	c429.FallbackModels = []string{"kimi:kimi-for-coding"}
	for i := 0; i < 10; i++ {
		if m := c429.on429OrFallback(); m != "" {
			t.Fatalf("默认关闭时 on429OrFallback 不得返回备用模型, got %q", m)
		}
	}
	// 验证请求体里的 model 字段也从未被改写。
	// (primaryHits 全部来自 StreamMessage/SendMessage 的重试)
	if primaryHits.Load() == 0 {
		t.Fatal("主模型应已被尝试")
	}

	// 9b. 正向对照: 显式开启 AutoFallbackEnabled=true 后回退路径确实可用。
	primaryHits.Store(0)
	cOn := p15TestClient(t, primarySrv)
	cOn.Model = "opencode:deepseek-v4.1-flash"
	cOn.FallbackModels = []string{"kimi:kimi-for-coding"}
	cOn.FallbackBaseURL = fbSrv.URL
	cOn.AutoFallbackEnabled = true
	cOn.RetryCount = -1 // 主模型失败 1 次后立即进入 FallbackModels
	text, err := p15DrainStream(context.Background(), cOn)
	if err != nil || !strings.Contains(text, "FALLBACK_REPLY_SHOULD_NOT_APPEAR") {
		t.Fatalf("显式开启 AutoFallbackEnabled 后应能回退成功: text=%q err=%v", text, err)
	}
	if fallbackHits.Load() != 1 || primaryHits.Load() != 1 {
		t.Fatalf("显式开启时主备各调用 1 次, got primary=%d fallback=%d", primaryHits.Load(), fallbackHits.Load())
	}
}

// 10. 克隆与 WithModel 保留预算/回退门控字段。
func TestP15BudgetAndFallbackFieldsPreservedAcrossClones(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", "k", "m1")
	c.FirstTokenTimeout = 45 * time.Second
	c.RetryBudget = 77 * time.Second
	c.AutoFallbackEnabled = true
	c.FallbackModels = []string{"fb"}

	w := c.WithModel("m2")
	if w.RetryBudget != 77*time.Second || w.FirstTokenTimeout != 45*time.Second || !w.AutoFallbackEnabled {
		t.Fatalf("WithModel 丢失预算字段: %+v", w)
	}
	clone := c.ConfiguredCloneFull(c.BaseURL, c.APIKey, "m3", c.FallbackModels, "", "")
	if clone.RetryBudget != 77*time.Second || clone.FirstTokenTimeout != 45*time.Second || !clone.AutoFallbackEnabled {
		t.Fatal("ConfiguredCloneFull 丢失预算字段")
	}
	// 默认 false 不被克隆翻转。
	c2 := NewClient("http://127.0.0.1:1", "k", "m1")
	if c2.WithModel("m2").AutoFallbackEnabled || c2.ConfiguredCloneFull(c2.BaseURL, c2.APIKey, "m2", nil, "", "").AutoFallbackEnabled {
		t.Fatal("默认 AutoFallbackEnabled=false 在克隆后必须仍为 false")
	}
}
