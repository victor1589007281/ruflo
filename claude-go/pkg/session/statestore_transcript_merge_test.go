package session

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestTranscriptMessageKey(t *testing.T) {
	ts := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	withUUID := types.Message{Type: types.MessageTypeUser, UUID: "u-1", CreatedAt: ts}
	if got := TranscriptMessageKey(withUUID); got != "u:u-1" {
		t.Fatalf("UUID key = %q, want u:u-1", got)
	}
	// UUID 优先于内容/时间兜底
	sameContentDifferentTime := withUUID
	sameContentDifferentTime.CreatedAt = ts.Add(time.Hour)
	if TranscriptMessageKey(sameContentDifferentTime) != "u:u-1" {
		t.Fatal("UUID 应优先于时间兜底")
	}

	noUUID := types.Message{
		Type: types.MessageTypeAssistant, Model: "m", StopReason: "end_turn", CreatedAt: ts,
		Content: []types.ContentBlock{{Type: types.ContentBlockText, Text: "hi"}},
	}
	k1 := TranscriptMessageKey(noUUID)
	if !strings.HasPrefix(k1, "m:") {
		t.Fatalf("无 UUID 应使用内容/时间兜底键, got %q", k1)
	}
	if k2 := TranscriptMessageKey(noUUID); k2 != k1 {
		t.Fatalf("相同消息兜底键应稳定: %q != %q", k1, k2)
	}
	changed := noUUID
	changed.Content = []types.ContentBlock{{Type: types.ContentBlockText, Text: "hi2"}}
	if TranscriptMessageKey(changed) == k1 {
		t.Fatal("内容不同兜底键应不同")
	}
	changedTime := noUUID
	changedTime.CreatedAt = ts.Add(time.Second)
	if TranscriptMessageKey(changedTime) == k1 {
		t.Fatal("时间不同兜底键应不同")
	}
	// 模型字段不参与兜底键 (跨轨道同一历史 Model 可能为空/不同)
	otherModel := noUUID
	otherModel.Model = "other"
	if TranscriptMessageKey(otherModel) != k1 {
		t.Fatal("兜底键不应受 Model 影响")
	}

	// 两者都缺: 空键, 不参与去重
	if got := TranscriptMessageKey(types.Message{Type: types.MessageTypeUser, Content: []types.ContentBlock{{Type: types.ContentBlockText, Text: "x"}}}); got != "" {
		t.Fatalf("UUID 与 CreatedAt 都缺应返回空键, got %q", got)
	}
}

func TestMergeTranscriptMessagesDedupeOrderAndNoMutation(t *testing.T) {
	ts := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	msg := func(uuid, text string) types.Message {
		return types.Message{
			Type: types.MessageTypeUser, UUID: uuid, CreatedAt: ts,
			Content: []types.ContentBlock{{Type: types.ContentBlockText, Text: text}},
		}
	}
	fallback := types.Message{
		Type: types.MessageTypeAssistant, CreatedAt: ts,
		Content: []types.ContentBlock{{Type: types.ContentBlockText, Text: "fallback"}},
	}
	noKey := types.Message{
		Type:    types.MessageTypeUser,
		Content: []types.ContentBlock{{Type: types.ContentBlockText, Text: "keep-duplicates"}},
	}
	base := []types.Message{msg("u1", "one"), fallback, noKey, noKey}
	extra := []types.Message{msg("u1", "one-dup"), msg("u2", "two"), fallback}
	baseCopy := append([]types.Message(nil), base...)
	extraCopy := append([]types.Message(nil), extra...)

	got := MergeTranscriptMessages(base, extra, []types.Message{msg("u3", "three"), msg("u2", "two-dup")})
	if len(got) != 6 {
		t.Fatalf("合并条数 = %d, want 6: %+v", len(got), got)
	}
	wantUUIDs := []string{"u1", "", "", "", "u2", "u3"}
	for i, m := range got {
		if m.UUID != wantUUIDs[i] {
			t.Fatalf("顺序/去重错误 idx=%d uuid=%q want %q", i, m.UUID, wantUUIDs[i])
		}
	}
	// 首次出现者获胜
	if got[0].Content[0].Text != "one" {
		t.Fatalf("重复 UUID 应保留首次出现正文, got %q", got[0].Content[0].Text)
	}
	// 无键消息不去重 (零 CreatedAt 的重复项都保留)
	noKeyCount := 0
	for _, m := range got {
		if m.Content[0].Text == "keep-duplicates" {
			noKeyCount++
		}
	}
	if noKeyCount != 2 {
		t.Fatalf("无去重键消息应保留 %d 条, got %d", 2, noKeyCount)
	}
	// 不得改动入参
	for i := range base {
		if base[i].UUID != baseCopy[i].UUID || base[i].Content[0].Text != baseCopy[i].Content[0].Text {
			t.Fatal("MergeTranscriptMessages 改写了 base 入参")
		}
	}
	for i := range extra {
		if extra[i].UUID != extraCopy[i].UUID || extra[i].Content[0].Text != extraCopy[i].Content[0].Text {
			t.Fatal("MergeTranscriptMessages 改写了 extras 入参")
		}
	}
	if MergeTranscriptMessages(nil, nil) != nil {
		t.Fatal("全空应返回 nil")
	}
	if got := MergeTranscriptMessages([]types.Message{msg("x", "a")}); len(got) != 1 {
		t.Fatalf("只有 base 也应合并: %+v", got)
	}
}

func TestCloneTranscriptMessagesDeepCopy(t *testing.T) {
	ts := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	orig := []types.Message{
		{
			Type: types.MessageTypeUser, UUID: "u1", CreatedAt: ts,
			Content: []types.ContentBlock{
				{Type: types.ContentBlockText, Text: "hello"},
				{Type: types.ContentBlockImage, Source: &types.MediaSource{Type: "base64", MediaType: "image/png", Data: "AAA"}},
				{Type: types.ContentBlockToolUse, ID: "tu1", Name: "Read", Input: json.RawMessage(`{"path":"a.go"}`)},
			},
		},
	}
	cloned := CloneTranscriptMessages(orig)
	if len(cloned) != 1 || len(cloned[0].Content) != 3 {
		t.Fatalf("克隆结构不符: %+v", cloned)
	}
	// 改克隆体各层不得影响原始
	cloned[0].Content[0].Text = "changed"
	cloned[0].Content[1].Source.Data = "changed-data"
	cloned[0].Content[2].Input[0] = '['
	if orig[0].Content[0].Text != "hello" {
		t.Fatal("Content 切片与原始共享")
	}
	if orig[0].Content[1].Source.Data != "AAA" {
		t.Fatal("MediaSource 指针与原始共享")
	}
	if string(orig[0].Content[2].Input) != `{"path":"a.go"}` {
		t.Fatalf("Input 字节与原始共享: %s", orig[0].Content[2].Input)
	}
	// 反向修改原始也不影响克隆
	orig[0].Content[0].Text = "orig-changed"
	if cloned[0].Content[0].Text != "changed" {
		t.Fatal("克隆与原始共享 Content 块")
	}
	if CloneTranscriptMessages(nil) != nil {
		t.Fatal("nil 输入应返回 nil")
	}
}
