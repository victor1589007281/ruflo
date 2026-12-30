package engine

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/anthropic/claude-go/pkg/tool/builtin"
	"github.com/anthropic/claude-go/pkg/types"
)

type fakeBotBridge struct{}

func (fakeBotBridge) HandleBotTool(ctx context.Context, sessionID, toolName string, args json.RawMessage) (string, error) {
	return "ok", nil
}

func TestBotBridgeToolsHiddenWhenBridgeNil(t *testing.T) {
	// 非并行测试；结束时清理回 nil 防止全局污染后续用例（当前用例前也置 nil 钉住判据）。
	builtin.SetBotBridgeHandler(nil)
	t.Cleanup(func() { builtin.SetBotBridgeHandler(nil) })

	cfg := &Config{}
	all := []types.APITool{
		{Name: "Read"}, {Name: "bot_report_result"}, {Name: "bot_dispatch"}, {Name: "Bash"},
	}
	e := &QueryEngine{Config: cfg}

	if cfg.toolExposed("bot_report_result") {
		t.Fatal("bridge nil 时 bot_report_result 不应可执行")
	}
	got := e.exposedAPITools(all, nil, false, false)
	if len(got) != 2 || got[0].Name != "Read" || got[1].Name != "Bash" {
		t.Fatalf("bridge nil 时广告面不应含 bot_* 工具: %+v", got)
	}

	builtin.SetBotBridgeHandler(fakeBotBridge{})
	if !cfg.toolExposed("bot_report_result") {
		t.Fatal("桥装配后 bot_report_result 应恢复可用")
	}
	got2 := e.exposedAPITools(all, nil, false, false)
	if len(got2) != 4 {
		t.Fatalf("桥装配后应返回全部 4 个工具, got %d", len(got2))
	}
}
