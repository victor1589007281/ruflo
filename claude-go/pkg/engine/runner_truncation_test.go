package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

// TestRunIsolatedContinuesTruncatedOutput 钉住"截断后自动续写"。
//
// 线上形态 (2026-12-05 / 12-07 deck 日报工单): 上游把输出按 max_tokens 砍断,
// exit code 仍是 0, 交付物在句子/字段中间停住, 报告契约校验失败 → 整单 blocked。
// 修复前 RunIsolated 完全不看 StopReason, "被截断"与"模型自己收尾"在账本上
// 长得一模一样, 事后连是否截断都无从判断。
//
// 这条用例同时钉三件事:
//  1. 截断轮之后会再要一轮 (而不是直接把半截当最终答案);
//  2. 最终文本是"前半段 + 后半段", 不是只剩后半段;
//  3. 续写轮工具面被撤掉, 且请求里带续写指令 —— 否则模型容易把"继续"
//     理解成"再去搜"。
func TestRunIsolatedContinuesTruncatedOutput(t *testing.T) {
	u := newStateUpstream(t, 0, "")
	u.custom = func(turn int, req seenRequest) *types.APIResponse {
		if turn == 0 {
			return &types.APIResponse{
				ID: "msg_cut", Type: "message", Role: "assistant", Model: "fake-model",
				Content:    []types.ContentBlock{{Type: types.ContentBlockText, Text: "前半段："}},
				StopReason: "max_tokens",
				Usage:      &types.Usage{InputTokens: 5, OutputTokens: 5},
			}
		}
		return &types.APIResponse{
			ID: "msg_rest", Type: "message", Role: "assistant", Model: "fake-model",
			Content:    []types.ContentBlock{{Type: types.ContentBlockText, Text: "后半段。"}},
			StopReason: "end_turn",
			Usage:      &types.Usage{InputTokens: 5, OutputTokens: 5},
		}
	}
	id, cfg := stateIdentity()
	e := newStateEngine(t, u, cfg, t.TempDir())

	got, err := e.RunIsolated(context.Background(), "写报告", IsolatedRunOptions{MaxTurns: 6, Stage: id.Stage})
	if err != nil {
		t.Fatalf("RunIsolated: %v", err)
	}
	if want := "前半段：后半段。"; got != want {
		t.Fatalf("最终文本 = %q, want %q (续写必须接在断点之后, 不能只留后半段)", got, want)
	}

	reqs := u.requests()
	if len(reqs) < 2 {
		t.Fatalf("截断后没有再要一轮: %d 次请求", len(reqs))
	}
	if !strings.Contains(reqs[1].Flat, "【续写】") {
		t.Error("续写轮请求里没有续写指令")
	}
	if len(reqs[1].ToolNames) != 0 {
		t.Errorf("续写轮仍然带着工具 %v —— 模型会把继续理解成再搜一次", reqs[1].ToolNames)
	}

	// run 级用量里必须能看到"这次被截断过", 否则 deck 侧依旧无法归因。
	usage, ok := e.RunUsageSnapshot()
	if !ok || usage.TruncatedCalls != 1 || usage.StopReasons["max_tokens"] != 1 {
		t.Fatalf("usage=%+v ok=%v, 截断没有被记账", usage, ok)
	}
}
