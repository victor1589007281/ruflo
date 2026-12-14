// tool_use_dedup.go — 同 id 重复 tool_use 块的归并。
//
// 背景（2026-12 实测 opencode:deepseek-v4.1-flash）: OpenAI 兼容网关在工具
// 下标交错时会把同一个 tool_use 块重复下发 3~7 次（id 相同），随后再补一次
// 空响应。重复块若原样进入 assistant 历史，引擎会为同一个 tool_use_id 生成
// 多条 tool_result，下一轮请求被上游拒绝或退化成空产出，最终表现为
// “产出过短 (< 50 字符)” 的假失败。
//
// 归并策略: 以 id 为键，保留第一次出现的位置；若后续块携带更完整的入参
// （非空且是合法 JSON，或字节更长），用后续块替换保留块。空 id 不参与归并
// —— 没有 id 就无法判定“同一个调用”，宁可保留两条也不误删。
package engine

import (
	"bytes"
	"encoding/json"

	"github.com/anthropic/claude-go/pkg/types"
)

// findToolUseBlockIndex 返回 tool_use 块在 blocks 中的下标。
// id 为空时恒定返回 -1（不参与归并）。
func findToolUseBlockIndex(blocks []types.ContentBlock, id string) int {
	if id == "" {
		return -1
	}
	for i := range blocks {
		b := &blocks[i]
		if b.Type == types.ContentBlockToolUse && b.ID == id {
			return i
		}
	}
	return -1
}

// toolUseInputUsable 判断入参是否值得保留: 非空且是合法 JSON。
// 流式转换器在重复块里可能给出空入参，不能拿它覆盖已有的完整入参。
func toolUseInputUsable(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	return json.Valid(trimmed)
}

// preferToolUseInput 判断 candidate 的入参是否应当替换 current 的。
func preferToolUseInput(candidate, current types.ContentBlock) bool {
	candOK := toolUseInputUsable(candidate.Input)
	curOK := toolUseInputUsable(current.Input)
	if candOK != curOK {
		return candOK
	}
	if !candOK {
		return false
	}
	return len(bytes.TrimSpace(candidate.Input)) > len(bytes.TrimSpace(current.Input))
}

// appendOrMergeToolUse 把 block 并入 toolUseBlocks。
//
// 返回:
//   - out:      归并后的切片（可能原地修改，调用方必须接收返回值）
//   - added:    true 表示这是新块，已追加
//   - replaced: true 表示同 id 已存在，且用 block 替换了保留块的入参
func appendOrMergeToolUse(blocks []types.ContentBlock, block types.ContentBlock) (out []types.ContentBlock, added, replaced bool) {
	prev := findToolUseBlockIndex(blocks, block.ID)
	if prev < 0 {
		return append(blocks, block), true, false
	}
	if preferToolUseInput(block, blocks[prev]) {
		blocks[prev] = block
		return blocks, false, true
	}
	return blocks, false, false
}

// replaceToolUseBlock 用 block 替换 assistantBlocks 中同 id 的 tool_use 块。
// 只替换第一个匹配项；找不到时不做任何事。
func replaceToolUseBlock(blocks []types.ContentBlock, block types.ContentBlock) {
	idx := findToolUseBlockIndex(blocks, block.ID)
	if idx >= 0 {
		blocks[idx] = block
	}
}
