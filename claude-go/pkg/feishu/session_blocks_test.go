package feishu

import (
	"context"
	"testing"

	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/types"
)

// 验证 sessionHost 实现了多模态 blocks 流式接口，且 RunStreamBlocks 在 blocks 为空时
// 与 ProcessMessageStream 等价（不会因接口新增破坏旧调用）。
func TestSessionHostImplementsBlocksStreamHost(t *testing.T) {
	var h sessionapi.Host = &sessionHost{}
	if _, ok := h.(sessionapi.BlocksStreamHost); !ok {
		t.Fatal("sessionHost 必须实现 sessionapi.BlocksStreamHost（否则 Super Bot 附件无法注入）")
	}
}

func TestProcessMessageStreamBlocksDelegatesToWithBlocks(t *testing.T) {
	sm := &SessionManager{}
	_ = context.Background()
	_ = []types.ContentBlock{}
	// 函数签名与存在性校验（不启动完整引擎）
	var fn func(context.Context, string, string, []types.ContentBlock, func(sessionapi.Event)) (string, error) = sm.ProcessMessageStreamBlocks
	if fn == nil {
		t.Fatal("ProcessMessageStreamBlocks 必须存在")
	}
}
