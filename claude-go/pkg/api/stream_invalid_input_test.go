package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

// 复现 v1 实测故障链：模型对 plan_next 交图吐出畸形 partial_json (双左花括号)，
// 流式累加器若把非法字节直接塞进 RawMessage，下一轮 messagesToAPI 序列化失败 → content:null → 400。
func TestStreamAccumulatorMalformedToolInputStaysMarshalable(t *testing.T) {
	a := newStreamResponseAccumulator()
	a.add(types.StreamDelta{
		Type:         "content_block_start",
		Index:        0,
		ContentBlock: &types.ContentBlock{Type: types.ContentBlockToolUse, ID: "call_355", Name: "plan_next", Input: json.RawMessage(`{}`)},
	})
	a.add(types.StreamDelta{
		Type:  "content_block_delta",
		Index: 0,
		Delta: &types.DeltaContent{Type: "input_json_delta", PartialJSON: `{{"graph":`},
	})
	a.add(types.StreamDelta{
		Type:  "content_block_delta",
		Index: 0,
		Delta: &types.DeltaContent{Type: "input_json_delta", PartialJSON: `"nodes":[]}}`},
	})
	resp := a.response()
	if len(resp.Content) != 1 {
		t.Fatalf("expected 1 block, got %d", len(resp.Content))
	}
	in := resp.Content[0].Input
	if !json.Valid(in) || !strings.HasPrefix(strings.TrimSpace(string(in)), "{") {
		t.Fatalf("stream tool_use Input must be valid JSON object, got %q", string(in))
	}
	b, err := json.Marshal(resp.Content)
	if err != nil || string(b) == "null" {
		t.Fatalf("marshaling accumulated blocks must succeed, b=%s err=%v", string(b), err)
	}

	// 合法对象参数保持原样，不被改写
	valid := normalizeJSONArgs(`{"nodes":[1]}`)
	if valid != `{"nodes":[1]}` {
		t.Fatalf("valid object args should pass through, got %s", valid)
	}
	// 非对象合法 JSON (如数字/数组/null) 也包装成对象
	for _, raw := range []string{`123`, `[1,2]`, `null`, `""`} {
		got := normalizeJSONArgs(raw)
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(got), &obj); err != nil || obj == nil {
			t.Fatalf("normalizeJSONArgs(%s) must produce JSON object, got %s", raw, got)
		}
	}
}
