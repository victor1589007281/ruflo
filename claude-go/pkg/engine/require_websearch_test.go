// require_websearch_test.go —— 强制联网取证闸的验收。
//
// 缺陷形态不是"少了一条提示", 而是: 调研阶段的提示词已经写了要联网, 模型却可以
// **一次都不调用** WebSearch/WebFetch 直接收口, 然后在产出里声称"本次运行无
// WebSearch 可用", 把全部外部结论降级成离线记忆。提示词无法区分"没试"与"试了
// 失败", 所以闸门必须在执行层: 第一次收口挡回去一次, 要求真实调用; 只挡一次,
// 网络确实不可用时仍能以"已尝试并失败"的形态交付。
package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/hooks"
	"github.com/anthropic/claude-go/pkg/permissions"
	"github.com/anthropic/claude-go/pkg/prompt"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// gateSSEUpstream 是主循环 (SubmitMessage) 用的假上游。
//
// 必须发 SSE: SubmitMessage 走 StreamMessage, 逐帧读 `data:`。发一整块 JSON 时
// 客户端解析出 0 帧, run 以 model_error 收尾 —— 那时"没有第二次请求"看起来像
// 闸门没生效, 实际是上游没被听懂 (见 budget_gate_terminal_test.go 同一坑)。
type gateSSEUpstream struct {
	srv *httptest.Server

	mu   sync.Mutex
	seen []seenRequest

	toolTurns int    // 前几轮回 tool_use, 之后回文本收尾
	toolName  string // tool_use 的名字
	text      string // 收尾轮文本
}

func newGateSSEUpstream(t *testing.T, toolTurns int) *gateSSEUpstream {
	t.Helper()
	u := &gateSSEUpstream{toolTurns: toolTurns, toolName: "WebSearch", text: "方案已完成"}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)

		var flat strings.Builder
		for _, m := range req.Messages {
			var blocks []struct {
				Type    string          `json:"type"`
				Text    string          `json:"text"`
				Thinking string         `json:"thinking"`
				Content json.RawMessage `json:"content"`
			}
			if json.Unmarshal(m.Content, &blocks) == nil {
				for _, b := range blocks {
					flat.WriteString(b.Text)
					flat.WriteString(b.Thinking)
					if len(b.Content) > 0 {
						flat.Write(b.Content)
					}
				}
			}
		}
		names := make([]string, 0, len(req.Tools))
		for _, t := range req.Tools {
			names = append(names, t.Name)
		}
		seen := seenRequest{Flat: flat.String(), ToolNames: names}

		u.mu.Lock()
		turn := len(u.seen)
		u.seen = append(u.seen, seen)
		u.mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		write := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = w.Write([]byte("data: " + string(b) + "\n"))
		}
		write(types.StreamDelta{
			Type:    "message_start",
			Message: &types.APIResponse{ID: "msg_x", Model: "m",
				Usage: &types.Usage{InputTokens: 5}},
		})
		if turn < u.toolTurns {
			id := "tu" + itoa(turn)
			write(types.StreamDelta{Type: "content_block_start", Index: 0,
				ContentBlock: &types.ContentBlock{Type: types.ContentBlockToolUse, ID: id, Name: u.toolName}})
			write(types.StreamDelta{Type: "content_block_delta", Index: 0,
				Delta: &types.DeltaContent{Type: "input_json_delta", PartialJSON: "{}"}})
			write(types.StreamDelta{Type: "content_block_stop", Index: 0})
			write(types.StreamDelta{Type: "message_delta",
				Usage: &types.Usage{OutputTokens: 5},
				Delta: &types.DeltaContent{StopReason: "tool_use"}})
			return
		}
		write(types.StreamDelta{Type: "content_block_start", Index: 0,
			ContentBlock: &types.ContentBlock{Type: types.ContentBlockText}})
		write(types.StreamDelta{Type: "content_block_delta", Index: 0,
			Delta: &types.DeltaContent{Type: "text_delta", Text: u.text}})
		write(types.StreamDelta{Type: "content_block_stop", Index: 0})
		write(types.StreamDelta{Type: "message_delta",
			Usage: &types.Usage{OutputTokens: 5},
			Delta: &types.DeltaContent{StopReason: "end_turn"}})
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *gateSSEUpstream) requests() []seenRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]seenRequest(nil), u.seen...)
}

func newGateSSEEngine(t *testing.T, u *gateSSEUpstream, cfg *Config, calls *atomic.Int32) *QueryEngine {
	t.Helper()
	reg := tool.NewRegistry()
	reg.Register(noopTool{})
	reg.Register(webSearchStub{calls: calls})
	client := &api.Client{
		BaseURL: u.srv.URL, APIKey: "k", Model: cfg.Model,
		Client: u.srv.Client(), RetryCount: 0,
	}
	e := NewQueryEngine(cfg, client, reg,
		hooks.NewRunner(nil, ""),
		permissions.NewChecker(types.PermissionModeAcceptEdits), nil,
		prompt.NewManager(t.TempDir()))
	e.SetRunStateDir(t.TempDir())
	return e
}

// runRequireWebSearchCase 驱动一轮主循环 (SubmitMessage) 的闸门用例。
func runRequireWebSearchCase(t *testing.T, require bool, toolTurns int) ([]seenRequest, *atomic.Int32) {
	t.Helper()
	_, cfg := stateIdentity()
	cfg.RequireWebSearch = require
	cfg.MaxTurns = 6
	u := newGateSSEUpstream(t, toolTurns)
	var calls atomic.Int32
	e := newGateSSEEngine(t, u, cfg, &calls)

	for range e.SubmitMessage(context.Background(), "做一份调研方案") {
	}
	return u.requests(), &calls
}

func TestRequireWebSearchForcesOneRealAttempt(t *testing.T) {
	reqs, calls := runRequireWebSearchCase(t, true, 0)

	if len(reqs) != 2 {
		t.Fatalf("零联网调用时应被挡回一次 (2 次请求), 实际 %d 次", len(reqs))
	}
	if !strings.Contains(reqs[1].Flat, "【强制联网取证】") {
		t.Fatalf("第二次请求必须带上强制联网提示: %q", reqs[1].Flat)
	}
	if calls.Load() != 0 {
		t.Fatalf("本臂上游不调工具, WebSearch 不应执行: %d", calls.Load())
	}
}

func TestRequireWebSearchOffKeepsSingleTurn(t *testing.T) {
	reqs, _ := runRequireWebSearchCase(t, false, 0)

	if len(reqs) != 1 {
		t.Fatalf("未声明 RequireWebSearch 时应一次收口, 实际 %d 次请求", len(reqs))
	}
	if strings.Contains(reqs[0].Flat, "【强制联网取证】") {
		t.Fatal("未声明时不得注入强制联网提示 (默认行为必须逐字节不变)")
	}
}

func TestRequireWebSearchSatisfiedByRealCall(t *testing.T) {
	reqs, calls := runRequireWebSearchCase(t, true, 1)

	if len(reqs) != 2 {
		t.Fatalf("一次工具回合 + 一次收口, 应有 2 次请求, 实际 %d", len(reqs))
	}
	if calls.Load() != 1 {
		t.Fatalf("WebSearch 应执行 1 次, 实际 %d", calls.Load())
	}
	if strings.Contains(reqs[1].Flat, "【强制联网取证】") {
		t.Fatal("已经真实调用过 WebSearch, 不得再注入强制提示")
	}
}

// RunIsolated 是 CLI 团队/单次 run 的执行路径, 与主循环是两套收口点 ——
// 只接一处的后果是"声明在 workflow 里写着, CLI 跑起来静默不生效"。
//
// 这条走的不是流式客户端, 假上游沿用 JSON 版的 stateUpstreamRun。
func TestRequireWebSearchIsolatedPath(t *testing.T) {
	_, cfg := stateIdentity()
	u := newStateUpstream(t, 0, "方案已完成")
	e := newGateStateJSONEngine(t, u, cfg)

	out, err := e.RunIsolated(context.Background(), "做一份调研方案", IsolatedRunOptions{
		MaxTurns:         6,
		RequireWebSearch: true,
	})
	if err != nil {
		t.Fatalf("RunIsolated 失败: %v", err)
	}
	if out != "方案已完成" {
		t.Fatalf("最终文本应原样返回, got %q", out)
	}
	reqs := u.requests()
	if len(reqs) != 2 {
		t.Fatalf("零联网调用时应被挡回一次 (2 次请求), 实际 %d 次", len(reqs))
	}
	if !strings.Contains(reqs[1].Flat, "【强制联网取证】") {
		t.Fatalf("第二次请求必须带上强制联网提示: %q", reqs[1].Flat)
	}
}

// newGateStateJSONEngine 与 newStateEngine 同构, 但装配 PromptMgr ——
// RunIsolated 之外的收口点也需要它; newStateEngine 因历史原因传 nil。
func newGateStateJSONEngine(t *testing.T, u *stateUpstreamRun, cfg *Config) *QueryEngine {
	t.Helper()
	reg := tool.NewRegistry()
	reg.Register(noopTool{})
	client := &api.Client{
		BaseURL: u.srv.URL, APIKey: "k", Model: cfg.Model,
		Client: u.srv.Client(), RetryCount: 0,
	}
	e := NewQueryEngine(cfg, client, reg,
		hooks.NewRunner(nil, ""),
		permissions.NewChecker(types.PermissionModeAcceptEdits), nil,
		prompt.NewManager(t.TempDir()))
	e.SetRunStateDir(t.TempDir())
	return e
}
