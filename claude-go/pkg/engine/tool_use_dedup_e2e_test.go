// tool_use_dedup_e2e_test.go —— 上游重复下发同 id tool_use 的端到端回归。
//
// 复现形态: 假上游在同一条 assistant 消息里连发 3 个 id 相同 ("tu_dup") 的
// tool_use 块，模拟 opencode:deepseek-v4.1-flash 经 OpenAI 兼容转换后的实际
// 输出。修复前引擎会执行 3 次工具、在下一轮请求里塞 3 条同 tool_use_id 的
// tool_result；修复后只保留 1 个块、执行 1 次、回填 1 条结果。
package engine

import (
	"context"
	"encoding/json"
	"io"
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

// dupToolUpstream 第一轮发 3 个同 id 的 tool_use，之后回文本收口。
type dupToolUpstream struct {
	srv *httptest.Server

	mu     sync.Mutex
	bodies []string
}

func newDupToolUpstream(t *testing.T) *dupToolUpstream {
	t.Helper()
	u := &dupToolUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		turn := len(u.bodies)
		u.bodies = append(u.bodies, string(raw))
		u.mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		write := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = w.Write([]byte("data: " + string(b) + "\n"))
		}
		write(types.StreamDelta{
			Type:    "message_start",
			Message: &types.APIResponse{ID: "msg_dup", Model: "m", Usage: &types.Usage{InputTokens: 5}},
		})
		if turn == 0 {
			// 三份完全相同的 tool_use 块：同一个 id、同一份入参、不同 index。
			for i := 0; i < 3; i++ {
				write(types.StreamDelta{Type: "content_block_start", Index: i,
					ContentBlock: &types.ContentBlock{Type: types.ContentBlockToolUse, ID: "tu_dup", Name: "dup_tool"}})
				write(types.StreamDelta{Type: "content_block_delta", Index: i,
					Delta: &types.DeltaContent{Type: "input_json_delta", PartialJSON: `{}`}})
				write(types.StreamDelta{Type: "content_block_stop", Index: i})
			}
			write(types.StreamDelta{Type: "message_delta",
				Usage: &types.Usage{OutputTokens: 5},
				Delta: &types.DeltaContent{StopReason: "tool_use"}})
			return
		}
		write(types.StreamDelta{Type: "content_block_start", Index: 0,
			ContentBlock: &types.ContentBlock{Type: types.ContentBlockText}})
		write(types.StreamDelta{Type: "content_block_delta", Index: 0,
			Delta: &types.DeltaContent{Type: "text_delta", Text: "done"}})
		write(types.StreamDelta{Type: "content_block_stop", Index: 0})
		write(types.StreamDelta{Type: "message_delta",
			Usage: &types.Usage{OutputTokens: 5},
			Delta: &types.DeltaContent{StopReason: "end_turn"}})
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *dupToolUpstream) requestBodies() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.bodies...)
}

type dupTool struct{ calls *atomic.Int32 }

func (dupTool) Name() string        { return "dup_tool" }
func (dupTool) Description() string { return "Records how many times it ran." }
func (dupTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}
func (dupTool) IsConcurrencySafe(_ json.RawMessage) bool { return true }
func (dupTool) IsReadOnly(_ json.RawMessage) bool        { return true }
func (dupTool) CheckPermissions(_ json.RawMessage, _ *tool.ToolContext) *types.PermissionResult {
	return nil
}
func (d dupTool) Call(_ context.Context, _ json.RawMessage, _ *tool.ToolContext) (*tool.ToolResult, error) {
	if d.calls != nil {
		d.calls.Add(1)
	}
	return &tool.ToolResult{Content: "dup ok"}, nil
}

// dupJSONUpstream 是 RunIsolated（团队/stage 路径）用的 JSON 假上游：
// 第一轮在同一个 content 数组里回 3 个同 id 的 tool_use。
type dupJSONUpstream struct {
	srv *httptest.Server

	mu     sync.Mutex
	bodies []string
}

func newDupJSONUpstream(t *testing.T) *dupJSONUpstream {
	t.Helper()
	u := &dupJSONUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		turn := len(u.bodies)
		u.bodies = append(u.bodies, string(raw))
		u.mu.Unlock()

		resp := types.APIResponse{
			ID: "msg_dup", Type: "message", Role: "assistant", Model: "m",
			Usage: &types.Usage{InputTokens: 5, OutputTokens: 5},
		}
		if turn == 0 {
			for i := 0; i < 3; i++ {
				resp.Content = append(resp.Content, types.ContentBlock{
					Type: types.ContentBlockToolUse, ID: "tu_dup", Name: "dup_tool",
					Input: json.RawMessage(`{}`),
				})
			}
			resp.StopReason = "tool_use"
		} else {
			resp.Content = []types.ContentBlock{{Type: types.ContentBlockText, Text: "done"}}
			resp.StopReason = "end_turn"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *dupJSONUpstream) requestBodies() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.bodies...)
}

func TestDuplicateToolUseBlocksExecutedOnce(t *testing.T) {
	_, cfg := stateIdentity()
	cfg.MaxTurns = 4

	u := newDupToolUpstream(t)
	var calls atomic.Int32

	reg := tool.NewRegistry()
	reg.Register(dupTool{calls: &calls})

	client := &api.Client{
		BaseURL: u.srv.URL, APIKey: "k", Model: cfg.Model,
		Client: u.srv.Client(), RetryCount: 0,
	}
	e := NewQueryEngine(cfg, client, reg,
		hooks.NewRunner(nil, ""),
		permissions.NewChecker(types.PermissionModeAcceptEdits), nil,
		prompt.NewManager(t.TempDir()))
	e.SetRunStateDir(t.TempDir())

	var finalText strings.Builder
	for msg := range e.SubmitMessage(context.Background(), "跑一个工具") {
		if msg.Type != types.MessageTypeAssistant {
			continue
		}
		for _, b := range msg.Content {
			if b.Type == types.ContentBlockText {
				finalText.WriteString(b.Text)
			}
		}
	}

	if got := calls.Load(); got != 1 {
		t.Fatalf("同 id 重复 tool_use 只应执行 1 次工具, 实际 %d 次", got)
	}
	if got := finalText.String(); !strings.Contains(got, "done") {
		t.Fatalf("最终文本应包含 done, got %q", got)
	}

	bodies := u.requestBodies()
	if len(bodies) < 2 {
		t.Fatalf("应有工具回合 + 收口共 2 次请求, 实际 %d", len(bodies))
	}
	follow := bodies[1]
	if n := strings.Count(follow, `"type":"tool_use","id":"tu_dup"`); n != 1 {
		t.Fatalf("下一轮请求的 assistant 历史里应只有 1 个 tu_dup tool_use, 实际 %d", n)
	}
	if n := strings.Count(follow, `"tool_use_id":"tu_dup"`); n != 1 {
		t.Fatalf("下一轮请求应只有 1 条 tu_dup 的 tool_result, 实际 %d", n)
	}
}

func TestRunIsolatedDeduplicatesDuplicateToolUse(t *testing.T) {
	_, cfg := stateIdentity()
	u := newDupJSONUpstream(t)
	var calls atomic.Int32

	reg := tool.NewRegistry()
	reg.Register(dupTool{calls: &calls})

	client := &api.Client{
		BaseURL: u.srv.URL, APIKey: "k", Model: cfg.Model,
		Client: u.srv.Client(), RetryCount: 0,
	}
	e := NewQueryEngine(cfg, client, reg,
		hooks.NewRunner(nil, ""),
		permissions.NewChecker(types.PermissionModeAcceptEdits), nil,
		prompt.NewManager(t.TempDir()))
	e.SetRunStateDir(t.TempDir())

	out, err := e.RunIsolated(context.Background(), "跑一个工具", IsolatedRunOptions{MaxTurns: 4})
	if err != nil {
		t.Fatalf("RunIsolated 失败: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("同 id 重复 tool_use 只应执行 1 次工具, 实际 %d 次", got)
	}
	if !strings.Contains(out, "done") {
		t.Fatalf("最终文本应包含 done, got %q", out)
	}

	bodies := u.requestBodies()
	if len(bodies) < 2 {
		t.Fatalf("应有工具回合 + 收口共 2 次请求, 实际 %d", len(bodies))
	}
	follow := bodies[1]
	if n := strings.Count(follow, `"type":"tool_use","id":"tu_dup"`); n != 1 {
		t.Fatalf("下一轮请求的 assistant 历史里应只有 1 个 tu_dup tool_use, 实际 %d", n)
	}
	if n := strings.Count(follow, `"tool_use_id":"tu_dup"`); n != 1 {
		t.Fatalf("下一轮请求应只有 1 条 tu_dup 的 tool_result, 实际 %d", n)
	}
}
