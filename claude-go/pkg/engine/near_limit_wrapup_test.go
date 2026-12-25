package engine

// P1-5 近限收口与默认不切模型测试。全部上游均为本地 httptest.NewServer, 绝不连外部模型 API。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/hooks"
	"github.com/anthropic/claude-go/pkg/permissions"
	"github.com/anthropic/claude-go/pkg/prompt"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

type p15EngineReq struct {
	Model     string
	Flat      string
	ToolCount int
}

type p15SlowTool struct {
	noopTool
	delay time.Duration
}

func (s *p15SlowTool) Name() string { return "slow_noop_tool" }
func (s *p15SlowTool) Call(ctx context.Context, _ json.RawMessage, _ *tool.ToolContext) (*tool.ToolResult, error) {
	select {
	case <-time.After(s.delay):
		return &tool.ToolResult{Content: "slow ok"}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func p15WriteEngineToolUse(w http.ResponseWriter, toolName string) {
	w.Header().Set("Content-Type", "text/event-stream")
	write := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
	}
	write(types.StreamDelta{Type: "message_start", Message: &types.APIResponse{ID: "m1", Model: "m", Usage: &types.Usage{InputTokens: 5}}})
	write(types.StreamDelta{Type: "content_block_start", Index: 0,
		ContentBlock: &types.ContentBlock{Type: types.ContentBlockToolUse, ID: "tu1", Name: toolName}})
	write(types.StreamDelta{Type: "content_block_delta", Index: 0, Delta: &types.DeltaContent{Type: "input_json_delta", PartialJSON: "{}"}})
	write(types.StreamDelta{Type: "content_block_stop", Index: 0})
	write(types.StreamDelta{Type: "message_delta", Usage: &types.Usage{OutputTokens: 5}, Delta: &types.DeltaContent{StopReason: "tool_use"}})
	write(types.StreamDelta{Type: "message_stop"})
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

func p15WriteEngineSSE(w http.ResponseWriter, text string, toolUse bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	write := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = w.Write([]byte("data: " + string(b) + "\n\n"))
	}
	write(types.StreamDelta{Type: "message_start", Message: &types.APIResponse{ID: "m1", Model: "m", Usage: &types.Usage{InputTokens: 5}}})
	if toolUse {
		write(types.StreamDelta{Type: "content_block_start", Index: 0,
			ContentBlock: &types.ContentBlock{Type: types.ContentBlockToolUse, ID: "tu1", Name: "noop_tool"}})
		write(types.StreamDelta{Type: "content_block_delta", Index: 0, Delta: &types.DeltaContent{Type: "input_json_delta", PartialJSON: "{}"}})
		write(types.StreamDelta{Type: "content_block_stop", Index: 0})
		write(types.StreamDelta{Type: "message_delta", Usage: &types.Usage{OutputTokens: 5}, Delta: &types.DeltaContent{StopReason: "tool_use"}})
	} else {
		write(types.StreamDelta{Type: "content_block_start", Index: 0,
			ContentBlock: &types.ContentBlock{Type: types.ContentBlockText}})
		write(types.StreamDelta{Type: "content_block_delta", Index: 0, Delta: &types.DeltaContent{Type: "text_delta", Text: text}})
		write(types.StreamDelta{Type: "content_block_stop", Index: 0})
		write(types.StreamDelta{Type: "message_delta", Usage: &types.Usage{OutputTokens: 5}, Delta: &types.DeltaContent{StopReason: "end_turn"}})
	}
	write(types.StreamDelta{Type: "message_stop"})
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
}

func p15EngineServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, req p15EngineReq)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			Tools []json.RawMessage `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rawMsgs, _ := json.Marshal(body.Messages)
		handler(w, r, p15EngineReq{Model: body.Model, Flat: string(rawMsgs), ToolCount: len(body.Tools)})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newP15QueryEngine(t *testing.T, srv *httptest.Server, cfg *Config, extraTools ...tool.Tool) *QueryEngine {
	t.Helper()
	if cfg.Model == "" {
		cfg.Model = "opencode:deepseek-v4.1-flash"
	}
	if cfg.PermissionMode == "" {
		cfg.PermissionMode = types.PermissionModeAcceptEdits
	}
	reg := tool.NewRegistry()
	reg.Register(noopTool{})
	for _, tl := range extraTools {
		reg.Register(tl)
	}
	client := &api.Client{
		BaseURL: srv.URL, APIKey: "k", Model: cfg.Model,
		Client: srv.Client(), RetryCount: -1, FirstTokenTimeout: 5 * time.Second,
	}
	e := NewQueryEngine(cfg, client, reg,
		hooks.NewRunner(nil, ""),
		permissions.NewChecker(cfg.PermissionMode), nil,
		prompt.NewManager(t.TempDir()))
	e.SetRunStateDir(t.TempDir())
	return e
}

func runP15Engine(ctx context.Context, e *QueryEngine) (string, types.Terminal) {
	var sb strings.Builder
	for msg := range e.SubmitMessage(ctx, "做一份行业调研方案") {
		for _, b := range msg.Content {
			if b.Type == types.ContentBlockText {
				sb.WriteString(b.Text)
			}
		}
	}
	term := e.LastTerminal()
	return sb.String(), term
}

// 1. 默认近限轮数收口: MaxTurns=10, 剩余 2 轮注入收口提醒, 剩余 1 轮撤工具, 最终 completed。
func TestP15EngineDefaultNearLimitTurnWrapUp(t *testing.T) {
	var calls int32
	var sawReminder, sawLast bool
	var lastToolCount int
	srv := p15EngineServer(t, func(w http.ResponseWriter, r *http.Request, req p15EngineReq) {
		n := atomic.AddInt32(&calls, 1)
		if strings.Contains(req.Flat, "【最后一轮】") {
			sawLast = true
		}
		if strings.Contains(req.Flat, "【收口提醒】本次运行只剩 2 轮") {
			sawReminder = true
		}
		if req.ToolCount == 0 || strings.Contains(req.Flat, "【最后一轮】") {
			lastToolCount = req.ToolCount
			p15WriteEngineSSE(w, "# 近限收口调研报告\n已在预算内完成交付。", false)
			return
		}
		_ = n
		p15WriteEngineSSE(w, "", true)
	})

	e := newP15QueryEngine(t, srv, &Config{MaxTurns: 10})
	text, term := runP15Engine(context.Background(), e)
	if term.Reason != "completed" {
		t.Fatalf("近限收口应以 completed 结束, got reason=%q err=%v", term.Reason, term.Error)
	}
	if !strings.Contains(text, "近限收口调研报告") {
		t.Fatalf("应拿到完整报告正文, got %q", text)
	}
	if !sawReminder || !sawLast || lastToolCount != 0 {
		t.Fatalf("应依次触发收口提醒与末轮撤工具: reminder=%v last=%v lastTools=%d", sawReminder, sawLast, lastToolCount)
	}
	if atomic.LoadInt32(&calls) != 10 {
		t.Fatalf("应在第 10 轮完成交付 (共 10 次请求), got %d", calls)
	}
}

// 2. 开关关闭 / 小预算任务不触发默认轮数收口; 显式 FinalizeTurns 优先。
func TestP15EngineNearLimitWrapUpOptOutAndSmallBudget(t *testing.T) {
	cases := []struct {
		name       string
		cfg        Config
		wantReason string
		wantNotice bool
	}{
		{
			name:       "DisableNearLimitWrapUp=true 显式关闭",
			cfg:        Config{MaxTurns: 10, DisableNearLimitWrapUp: true},
			wantReason: "max_turns",
		},
		{
			name:       "小预算 MaxTurns=3 默认不触发轮数收口",
			cfg:        Config{MaxTurns: 3},
			wantReason: "max_turns",
		},
		{
			name:       "显式 FinalizeTurns=3 在小预算 MaxTurns=6 仍生效",
			cfg:        Config{MaxTurns: 6, FinalizeTurns: 3},
			wantReason: "completed",
			wantNotice: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sawNotice bool
			srv := p15EngineServer(t, func(w http.ResponseWriter, r *http.Request, req p15EngineReq) {
				if strings.Contains(req.Flat, "【最后一轮】") || strings.Contains(req.Flat, "【收口提醒】本次运行只剩") {
					sawNotice = true
				}
				if req.ToolCount == 0 || strings.Contains(req.Flat, "【最后一轮】") {
					p15WriteEngineSSE(w, "# 收口报告\nok", false)
					return
				}
				p15WriteEngineSSE(w, "", true)
			})
			e := newP15QueryEngine(t, srv, &tc.cfg)
			_, term := runP15Engine(context.Background(), e)
			if term.Reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", term.Reason, tc.wantReason)
			}
			if sawNotice != tc.wantNotice {
				t.Fatalf("sawNotice = %v, want %v", sawNotice, tc.wantNotice)
			}
		})
	}
}

// 3. 墙钟近限收口: 第 1 轮慢工具消耗大部分预算, 第 2 轮剩余墙钟 ≤ 阈值时撤工具收口 completed。
func TestP15EngineNearLimitWallClockWrapUp(t *testing.T) {
	var sawWallNotice bool
	srv := p15EngineServer(t, func(w http.ResponseWriter, r *http.Request, req p15EngineReq) {
		if strings.Contains(req.Flat, "剩余时间预算") {
			sawWallNotice = true
		}
		if req.ToolCount == 0 {
			p15WriteEngineSSE(w, "# 墙钟收口报告\n基于已有材料完成交付。", false)
			return
		}
		p15WriteEngineToolUse(w, "slow_noop_tool")
	})

	slow := &p15SlowTool{delay: 2300 * time.Millisecond}
	cfg := &Config{
		MaxTurns:               50,
		NearLimitWrapUpWallSec: 2, // 阈值 2s: 慢工具跑 2.3s 后剩余约 3.7s? 用 4.2s 预算确保剩余 < 2s
	}
	e := newP15QueryEngine(t, srv, cfg, slow)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	start := time.Now()
	text, term := runP15Engine(ctx, e)
	elapsed := time.Since(start)
	if term.Reason != "completed" {
		t.Fatalf("墙钟近限收口应以 completed 结束, got reason=%q err=%v (elapsed=%v)", term.Reason, term.Error, elapsed)
	}
	if !sawWallNotice || !strings.Contains(text, "墙钟收口报告") {
		t.Fatalf("应注入墙钟收口提示并产出报告: notice=%v text=%q", sawWallNotice, text)
	}
	if elapsed >= 4*time.Second {
		t.Fatalf("不应耗尽父 ctx deadline: %v", elapsed)
	}

	// 对照: 关闭近限收口开关, 同参数下剩余约 1.7s 时模型继续调慢工具, 直至父 ctx 超时中止。
	sawWallNotice = false
	e2 := newP15QueryEngine(t, srv, &Config{
		MaxTurns: 50, DisableNearLimitWrapUp: true, NearLimitWrapUpWallSec: 2,
	}, slow)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel2()
	_, term2 := runP15Engine(ctx2, e2)
	if term2.Reason == "completed" {
		t.Fatal("关闭近限收口后不应在第 2 轮就主动 completed 收口")
	}
}

// 4. RunIsolated (子代理隔离循环) 不受 queryLoop 默认近限收口影响。
func TestP15RunIsolatedUnaffectedByDefaultWrapUp(t *testing.T) {
	var sawNotice bool
	srv := p15EngineServer(t, func(w http.ResponseWriter, r *http.Request, req p15EngineReq) {
		if strings.Contains(req.Flat, "【最后一轮】") || strings.Contains(req.Flat, "【收口提醒】") || strings.Contains(req.Flat, "剩余时间预算") {
			sawNotice = true
		}
		// 一直要求调工具, 看是否会被注入 queryLoop 的默认收口提示。
		p15WriteEngineSSE(w, "", true)
	})
	e := newP15QueryEngine(t, srv, &Config{MaxTurns: 10, NearLimitWrapUpWallSec: 90})
	_, _ = e.RunIsolated(context.Background(), "子任务", IsolatedRunOptions{MaxTurns: 10})
	if sawNotice {
		t.Fatal("RunIsolated 在未显式传 FinalizeTurns 时不应收到 queryLoop 默认收口提示")
	}
}

// 5. Engine 层默认不把 FallbackModel 用于自动切换 (流式失败与 L8 升级信号均不触发), 模型名始终是主模型。
func TestP15EngineFallbackModelDisabledByDefault(t *testing.T) {
	var mu sync.Mutex
	modelsSeen := []string{}
	srv := p15EngineServer(t, func(w http.ResponseWriter, r *http.Request, req p15EngineReq) {
		mu.Lock()
		modelsSeen = append(modelsSeen, req.Model)
		mu.Unlock()
		if req.Model == "fallback-model" {
			p15WriteEngineSSE(w, "# 备用模型回复\nok", false)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"overloaded_error","message":"primary overloaded"}}`))
	})
	e := newP15QueryEngine(t, srv, &Config{
		MaxTurns: 6, Model: "primary-model",
		FallbackModel: "fallback-model", // 故意配置了 FallbackModel, 但 AutoFallbackEnabled 默认 false
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, term := runP15Engine(ctx, e)
	mu.Lock()
	defer mu.Unlock()
	if len(modelsSeen) == 0 {
		t.Fatal("主模型应已被请求过")
	}
	for _, m := range modelsSeen {
		if m != "primary-model" {
			t.Fatalf("默认 AutoFallbackEnabled=false 时不得切到备用模型, models=%v", modelsSeen)
		}
	}
	if term.Reason == "completed" {
		t.Fatal("主模型持续 503 且默认禁止自动切模型时不应 completed")
	}
}
